package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/bestruirui/octopus/internal/helper"
	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/bestruirui/octopus/internal/redact"
	"github.com/bestruirui/octopus/internal/relay/balancer"
	"github.com/bestruirui/octopus/internal/server/resp"
	"github.com/bestruirui/octopus/internal/transformer/axon"
	transformerModel "github.com/bestruirui/octopus/internal/transformer/model"
	"github.com/bestruirui/octopus/internal/transformer/outbound"
	"github.com/bestruirui/octopus/internal/utils/iolimit"
	"github.com/gin-gonic/gin"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

// AxonHub appends the ID directly to the upstream path. Only one segment is valid.
var videoTaskID = regexp.MustCompile(`^[a-zA-Z0-9_~-][a-zA-Z0-9_.:~-]{0,511}$`)

type videoRoute struct {
	channel     *model.Channel
	key         model.ChannelKey
	base, model string
	headers     http.Header
}

func videoChannel(ch *model.Channel) bool {
	return ch != nil && ch.Enabled && (ch.Type == outbound.OutboundTypeOpenAIChat || ch.Type == outbound.OutboundTypeOpenAIResponse)
}

func newVideoRoute(ch *model.Channel, key model.ChannelKey, base, upstreamModel string) videoRoute {
	// Only configured headers may select an upstream account. In particular,
	// never forward the caller's cookies, API key, project or organization.
	req := &http.Request{Header: make(http.Header)}
	setUpstreamHeaders(req, op.UpstreamGlobalHeaders())
	setUpstreamHeaders(req, op.UpstreamModelHeadersFor(upstreamModel))
	setUpstreamHeaders(req, ch.CustomHeader)
	req.Header.Del("Content-Type")
	return videoRoute{channel: ch, key: key, base: base, model: upstreamModel, headers: req.Header}
}

func (route videoRoute) fingerprint() string {
	// Include the value as well as its row ID: keys can be rotated in place.
	h := sha256.New()
	_ = json.NewEncoder(h).Encode([]any{route.base, route.channel.EndpointPath, route.key.ChannelKey, route.headers})
	return hex.EncodeToString(h.Sum(nil))
}

// AxonHub's video builders currently ignore EndpointPath. A custom path names
// the collection; use it for every operation without auto-inserting /v1.
func (route videoRoute) applyEndpointPath(wire *httpclient.Request, id string) {
	base, raw := strings.CutSuffix(route.base, "##")
	switch {
	case raw:
		wire.URL = base
	case route.channel.EndpointPath != "":
		wire.URL = transformer.NormalizeBaseURL(base, "") + route.channel.EndpointPath
	default:
		return
	}
	if id != "" {
		wire.URL = strings.TrimRight(wire.URL, "/") + "/" + id
	}
}

// Video downloads may be active long after the response headers arrive.
type videoUpstreamBody struct {
	io.ReadCloser
	finish func()
}

func (b *videoUpstreamBody) Close() error {
	defer b.finish()
	return b.ReadCloser.Close()
}

func (route videoRoute) send(ctx context.Context, wire *httpclient.Request) (*http.Response, error) {
	if route.channel.RequestZstd && len(route.headers.Values("Content-Encoding")) == 0 {
		ctx, wire = prepareZstd(ctx, wire)
	}
	req, err := axon.HTTPRequest(ctx, wire)
	if err != nil {
		return nil, errors.New("invalid video upstream request")
	}
	for name, values := range route.headers {
		req.Header[name] = values
	}
	if req.Method == http.MethodPost {
		// Even configured idempotency headers must not cause a transport replay.
		req.GetBody = nil
	}
	client, err := helper.ChannelHTTPClientWithContext(ctx, route.channel)
	if err != nil {
		return nil, errors.New("video upstream client unavailable")
	}
	managed := *client
	// Do not replay a generation POST or send configured credentials to a redirect target.
	managed.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	finish := helper.TrackUpstream(client, route.base, route.channel.UpstreamKeepAlive)
	res, err := managed.Do(req)
	if err != nil {
		finish()
		if cause := context.Cause(ctx); cause != nil {
			return nil, cause
		}
		return nil, errors.New("video upstream request failed")
	}
	res.Body = &videoUpstreamBody{ReadCloser: res.Body, finish: sync.OnceFunc(finish)}
	if res.StatusCode >= 300 && res.StatusCode < 400 && !(res.StatusCode == http.StatusNotModified && (req.Method == http.MethodGet || req.Method == http.MethodHead)) {
		res.Body.Close()
		return nil, errors.New("unexpected video upstream redirect")
	}
	return res, nil
}

func selectVideoRoute(ctx context.Context, iter *balancer.Iterator) *videoRoute {
	for iter.Next() {
		item := iter.Item()
		ch, err := op.ChannelGetForModel(item.ChannelID, item.ModelName, ctx)
		if err != nil || !videoChannel(ch) || ch.GetBaseUrl() == "" {
			iter.Skip(item.ChannelID, 0, "", "video channel unavailable")
			continue
		}
		opts := model.ChannelKeySelectOptions{PreferredKeyID: iter.StickyKeyID(), ExcludeKeyIDs: make(map[int]struct{})}
		for {
			key := ch.GetChannelKey(opts)
			if key.ChannelKey == "" {
				if len(opts.ExcludeKeyIDs) == 0 {
					iter.Skip(ch.ID, 0, ch.Name, "no available key")
				}
				break
			}
			if !iter.SkipCircuitBreak(ch.ID, key.ID, ch.Name) {
				route := newVideoRoute(ch, key, ch.GetBaseUrl(), item.ModelName)
				return &route
			}
			opts.ExcludeKeyIDs[key.ID] = struct{}{}
		}
	}
	return nil
}

func CreateVideo(c *gin.Context) {
	ctx := c.Request.Context()
	body, err := iolimit.ReadRequestBody(c.Writer, c.Request, iolimit.RequestBodyMaxBytes())
	if err != nil {
		if iolimit.IsTooLarge(err) {
			resp.Error(c, http.StatusRequestEntityTooLarge, "video request too large")
		} else {
			resp.Error(c, http.StatusBadRequest, "invalid video request body")
		}
		return
	}
	input, err := axon.ParseVideo(ctx, c.GetHeader("Content-Type"), body)
	if err != nil {
		resp.Error(c, http.StatusBadRequest, "invalid video request: expected model and prompt in JSON or multipart form data")
		return
	}
	alias, owner := input.Native.Model, c.GetInt("api_key_id")
	if !apiKeyAllowsModel(c.GetString("supported_models"), c.GetString("model_list_mode"), alias) {
		resp.ErrorWithCode(c, http.StatusBadRequest, CodeRelayModelNotSupported, "model not supported")
		return
	}
	group, err := op.GroupGetEnabledMap(alias, ctx)
	if err != nil {
		resp.ErrorWithCode(c, http.StatusNotFound, CodeRelayModelNotFound, "model not found")
		return
	}
	iter := balancer.NewIterator(group, owner, alias)
	route := selectVideoRoute(ctx, iter)
	if route == nil {
		resp.ErrorWithCode(c, http.StatusServiceUnavailable, CodeRelayNoAvailableChannel, "no available video channel")
		return
	}
	// Keep uploads, prompts and signed result URLs out of relay logs.
	summary := []byte(fmt.Sprintf(`{"object":"video","size_bytes":%d}`, len(body)))
	metrics := NewRelayMetrics(owner, alias, summary, nil, c.Request.UserAgent())
	metrics.ActualModel = route.model
	metrics.StartLog(ctx)
	defer metrics.FinalizeIfUnsaved(ctx, errors.New("video request interrupted"))
	ch, key := route.channel, route.key
	span := iter.StartAttempt(ch.ID, key.ID, ch.Name, metrics.StartTime)
	// An accepted job can incur a charge even if reading its response fails.
	// Select a healthy route up front, then submit exactly once.
	submission, status, err := route.create(c, input, metrics)
	local := redact.IsFailClosed(err) || status == http.StatusInternalServerError && !c.Writer.Written()
	switch {
	case err == nil:
		span.End(model.AttemptSuccess, status, "")
		balancer.RecordSuccess(ch.ID, key.ID, route.model)
		balancer.SetSticky(owner, alias, ch.ID, key.ID)
	case isClientCancellation(ctx, err):
		span.End(model.AttemptCanceled, statusClientClosedRequest, clientCanceledMessage)
		metrics.SaveWithChannelStats(ctx, false, err, iter.Attempts(), false)
		return
	default:
		span.End(model.AttemptFailed, status, err.Error())
		if !local && (status >= 500 || status == http.StatusTooManyRequests) {
			balancer.RecordFailure(ch.ID, key.ID, route.model, circuitFailureKind(group.RetryEnabled, status))
		}
		if !c.Writer.Written() {
			resp.Error(c, status, err.Error())
		}
	}
	if !local {
		key.StatusCode, key.LastUseTimeStamp = status, time.Now().Unix()
		_ = op.ChannelKeyUpdate(key)
	}
	if err != nil {
		metrics.SaveWithChannelStats(ctx, false, err, iter.Attempts(), !local)
		return
	}
	// Register before returning the ID: a client can query immediately after POST.
	entry := metrics.recordRequest(ctx, true, nil, iter.Attempts(), true)
	videoLogs.start(submission, entry)
	writeVideoMetadata(c, submission.response, submission.data)
}

type videoSubmission struct {
	task     model.VideoTask
	id       string
	response *http.Response
	data     []byte
}

func (route videoRoute) create(c *gin.Context, input *axon.VideoInput, metrics *RelayMetrics) (*videoSubmission, int, error) {
	var submission *videoSubmission
	status, err := withChannelLines(c.Request.Context(), route.channel, func(ctx context.Context, base string) (int, error) {
		route.base = base
		var status int
		var err error
		submission, status, err = route.createAt(ctx, c, input, metrics)
		return status, err
	})
	if err != nil && status == 0 {
		status = http.StatusBadGateway
	}
	return submission, status, err
}

func (route videoRoute) createAt(ctx context.Context, c *gin.Context, input *axon.VideoInput, metrics *RelayMetrics) (*videoSubmission, int, error) {
	timeout := time.Duration(relayRequestTimeoutSeconds()) * time.Second
	if route.channel.Lines != nil {
		budget := responseBudget(ctx, timeout, errRequestTimeout, false)
		defer budget.close()
		ctx = budget.ctx
	} else {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, timeout, errRequestTimeout)
		defer cancel()
	}
	out, err := openai.NewOutboundTransformer(route.base, route.key.ChannelKey)
	if err != nil {
		return nil, 500, errors.New("invalid video channel")
	}
	wire, err := input.CreateRequest(ctx, out, route.model)
	if err != nil {
		return nil, 500, errors.New("cannot construct video request")
	}
	route.applyEndpointPath(wire, "")
	view := &transformerModel.InternalLLMRequest{Request: *input.Native}
	view.Model = route.model
	attempt := &relayAttempt{
		relayRequest: &relayRequest{
			ctx: ctx, internalRequest: view, metrics: metrics,
			apiKeyRedactMode: c.GetString("redact_mode"),
		},
		channel: route.channel,
	}
	if err := attempt.applyParamOverrideToWire(wire); err != nil {
		return nil, 500, errors.New("cannot apply video parameters")
	}
	var vault *redact.Vault
	if enabled, opts, _ := attempt.redactDecision(); enabled {
		vault = op.NewRedactVault()
		if err := attempt.applyOutboundRedaction(wire, vault, opts, false); err != nil {
			return nil, redactionHTTPStatus(err), err
		}
	}
	if err := input.EncodeMultipart(wire); err != nil {
		return nil, 500, errors.New("cannot encode video form")
	}
	res, err := route.send(ctx, wire)
	if err != nil {
		return nil, 502, err
	}
	defer res.Body.Close()
	data, err := readVideoMetadata(res)
	if err != nil {
		return nil, 502, err
	}
	if vault != nil {
		restored, counts, unresolved := redact.RestoreJSON(vault, data)
		total := 0
		for _, n := range counts {
			total += n
		}
		metrics.RecordRedactionRestore(total, unresolved)
		data = restored
	}
	if res.StatusCode >= 400 {
		writeVideoMetadata(c, res, data)
		return nil, res.StatusCode, fmt.Errorf("video upstream returned HTTP %d", res.StatusCode)
	}
	var job videoMetadata
	if json.Unmarshal(data, &job) != nil || !videoTaskID.MatchString(job.ID) {
		return nil, 502, errors.New("invalid video task response")
	}
	// Finish the binding even when the client disconnects after acceptance.
	saveCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	task := model.VideoTask{
		APIKeyID: metrics.APIKeyID, RequestModel: metrics.RequestModel, UpstreamModel: route.model,
		ChannelID: route.channel.ID, ChannelKeyID: route.key.ID, RouteHash: route.fingerprint(), ExpiresAt: job.ExpiresAt,
	}
	if err := op.VideoTaskCreate(saveCtx, job.ID, &task); err != nil {
		return nil, 500, errors.New("video may already have been created; could not save task binding")
	}
	return &videoSubmission{task: task, id: job.ID, response: res, data: data}, res.StatusCode, nil
}
