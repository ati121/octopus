package relay

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/bestruirui/octopus/internal/helper"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/bestruirui/octopus/internal/redact"
	"github.com/bestruirui/octopus/internal/transformer/axon"
	"github.com/bestruirui/octopus/internal/utils/iolimit"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	axonpipeline "github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
)

func (ra *relayAttempt) runPipeline(ctx context.Context, out *axon.Outbound, executor axonpipeline.Executor) (int, error) {
	// HTTP fallback after a pre-content WS failure starts a new collection.
	ra.responseCollected.Store(false)
	ra.metrics.ResetAttemptResponse()
	ra.deferredStreamPayload = nil
	native, err := out.PrepareRequest(ctx, ra.internalRequest)
	if err != nil {
		return 0, err
	}
	redactOn, redactOpts, injectNote := ra.redactDecision()
	var vault *redact.Vault
	if redactOn {
		vault = op.NewRedactVault()
		if ra.metrics.logVault == nil && len(ra.metrics.RawRequest) > 0 {
			ra.metrics.scrubLog(redactOpts)
		}
		if native.Image != nil && native.Image.Prompt != "" {
			image := *native.Image
			masked, hits, maskErr := redact.MaskText(vault, image.Prompt, redactOpts)
			_, blocked := redact.IsBlocked(maskErr)
			ra.metrics.Redaction = buildLogRedaction(hits, blocked)
			if maskErr != nil {
				return redactionHTTPStatus(maskErr), maskErr
			}
			image.Prompt = masked
			native.Image = &image
		}
	}
	in := ra.inAdapter.(*axon.Inbound)
	execution, err := axon.Execute(ctx, in.Transformer, out, native, executor, maxRawStreamBufferSize, func(ctx context.Context, wire *httpclient.Request) (*httpclient.Request, error) {
		if ra.channel != nil {
			ra.copyHeaders(&http.Request{Header: wire.Headers})
			if err := ra.applyParamOverrideToWire(wire); err != nil {
				return nil, err
			}
			if redactOn {
				if err := ra.applyOutboundRedaction(wire, vault, redactOpts, injectNote); err != nil {
					return nil, err
				}
			}
		}
		if finalizer, ok := out.Transformer.(interface {
			FinalizeTransportRequest(*httpclient.Request) *httpclient.Request
		}); ok {
			wire = finalizer.FinalizeTransportRequest(wire)
		}
		return wire, nil
	})
	in.SetCollector(execution.Collect)
	if err != nil {
		if status := redactionHTTPStatus(err); status != 0 {
			return status, err
		}
		ra.collectResponse()
		if timeoutErr := ra.firstTokenTimeoutIfNeeded(ctx, err); timeoutErr != nil {
			return 0, timeoutErr
		}
		var responseErr *llm.ResponseError
		if errors.As(err, &responseErr) {
			if ra.internalRequest.Stream != nil && *ra.internalRequest.Stream && ctx.Err() == nil {
				failure, renderErr := in.Transformer.TransformStream(ctx, streams.MapErr(streams.SliceStream([]*llm.Response{{}}), func(*llm.Response) (*llm.Response, error) { return nil, responseErr }))
				if renderErr == nil {
					var body bytes.Buffer
					for failure.Next() {
						_ = axon.WriteEvent(&body, failure.Current())
					}
					if failure.Err() == nil {
						ra.deferredStreamPayload = body.Bytes()
					}
					_ = failure.Close()
				}
			}
			return normalizeUpstreamStatusCode(responseErr.StatusCode, responseErr.Error()), err
		}
		return 0, err
	}
	if execution.Result.Stream {
		copyProxyResponseHeaders(ra.getStreamWriter().Header(), httpclient.GetResponseHeaders(execution.Result.EventStream))
		err = ra.writePipelineStream(ctx, execution.Result.EventStream, vault)
		ra.collectResponse()
		if isClientCancellation(ctx, err) && streamResponseCompleted(ra.metrics.InternalResponse) {
			err = nil
		}
		return http.StatusOK, err
	}
	ra.collectResponse()
	result := execution.Result.Response
	body := result.Body
	if redactOn && len(body) > 0 {
		var put map[string]int
		var miss int
		body, put, miss = redact.RestoreJSON(vault, body)
		totalRestored := 0
		for _, c := range put {
			totalRestored += c
		}
		if ra.metrics != nil {
			ra.metrics.RecordRedactionRestore(totalRestored, miss)
		}
	}
	copyProxyResponseHeaders(ra.c.Writer.Header(), result.Headers)
	ra.c.Data(result.StatusCode, result.Headers.Get("Content-Type"), body)
	return result.StatusCode, nil
}

func (ra *relayAttempt) writePipelineStream(ctx context.Context, events streams.Stream[*httpclient.StreamEvent], vault *redact.Vault) error {
	ra.heartbeat.Hand()
	writer := ra.getStreamWriter()
	writer.Header().Set("Content-Type", "text/event-stream")
	writer.Header().Set("Cache-Control", "no-cache")
	writer.Header().Set("X-Accel-Buffering", "no")
	var restorer *redact.StreamRestorer
	if vault.HasEntries() {
		restorer = redact.NewStreamRestorer(vault)
		defer func() {
			if ra.metrics != nil {
				ra.metrics.RecordRedactionRestore(restorer.Stats())
			}
		}()
	}
	writeOne := func(ev *httpclient.StreamEvent) error {
		var err error
		if direct, ok := writer.(interface {
			WriteEvent(*httpclient.StreamEvent) error
		}); ok {
			err = direct.WriteEvent(ev)
		} else {
			err = axon.WriteEvent(writer, ev)
		}
		if err != nil {
			return err
		}
		writer.Flush()
		if !ra.streamPayloadWritten.Swap(true) {
			now := time.Now()
			if ra.span != nil {
				ra.span.MarkFirstFlush(now)
			}
			ra.metrics.SetFirstTokenTime(now)
			ra.stopFirstTokenTimer()
		}
		return nil
	}
	type result struct {
		event *httpclient.StreamEvent
		err   error
		done  bool
	}
	reads := make(chan result, 1)
	readCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	defer func() { cancel(); _ = events.Close(); <-done }()
	go func() {
		defer close(done)
		defer close(reads)
		for events.Next() {
			select {
			case reads <- result{event: events.Current()}:
			case <-readCtx.Done():
				return
			}
		}
		select {
		case reads <- result{err: events.Err(), done: true}:
		case <-readCtx.Done():
		}
	}()
	ticker, heartbeat := newStreamHeartbeatTicker()
	if ticker != nil {
		defer ticker.Stop()
	}
	flushRestorer := func() error {
		if restorer == nil {
			return nil
		}
		for _, pendingEv := range restorer.Finish() {
			if err := writeOne(pendingEv); err != nil {
				return err
			}
		}
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			return contextError(ctx)
		case <-heartbeat:
			if err := writeSSEHeartbeat(writer); err != nil {
				return err
			}
		case r, ok := <-reads:
			if !ok {
				return flushRestorer()
			}
			if r.done {
				if flushErr := flushRestorer(); flushErr != nil && r.err == nil {
					return flushErr
				}
				return r.err
			}
			if r.event == nil {
				continue
			}
			toEmit := []*httpclient.StreamEvent{r.event}
			if restorer != nil {
				toEmit = restorer.ProcessEvent(r.event)
			}
			if len(toEmit) == 0 {
				continue
			}
			write := func() (bool, error) {
				for _, ev := range toEmit {
					if err := writeOne(ev); err != nil {
						return false, err
					}
				}
				return true, nil
			}
			var err error
			if boundary, ok := events.(streams.DeliveryBoundary); ok {
				err = boundary.Deliver(ctx, write)
			} else {
				_, err = write()
			}
			if err != nil {
				return err
			}
		}
	}
}

func (ra *relayAttempt) pipelineHTTP(ctx context.Context) (int, error) {
	return withChannelLines(ctx, ra.channel, ra.pipelineHTTPAt)
}

func (ra *relayAttempt) pipelineHTTPAt(ctx context.Context, base string) (status int, err error) {
	out := ra.outAdapter.(*axon.Outbound)
	if err := out.Configure(base, ra.usedKey.ChannelKey); err != nil {
		return 0, err
	}
	client, err := helper.ChannelHTTPClientWithContext(ctx, ra.channel)
	if err != nil {
		return 0, err
	}
	defer helper.TrackUpstream(client, base, ra.channel.UpstreamKeepAlive)()
	managedClient := *client
	if ra.channel.Lines != nil {
		managedClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	ctx = ra.upstreamBudget(ctx, false)
	defer ra.closeFirstTokenBudget()
	// Use the client's streaming intent, even if an attempt fails before its
	// first event. Image endpoints can share the same upstream chat channel.
	req := ra.internalRequest
	if req.Stream != nil && *req.Stream && req.IsChatRequest() && req.Image == nil {
		stream := &streamTransport{base: tracedTransport{base: transport, span: ra.span}}
		transport = stream
		defer func() {
			completed := status == http.StatusOK && err == nil && ctx.Err() == nil &&
				streamResponseCompleted(ra.metrics.InternalResponse)
			stream.finish(completed)
		}()
	}
	managedClient.Transport = observedTransport{base: transport, ra: ra}
	var executor axonpipeline.Executor = httpclient.NewHttpClientWithClient(&managedClient)
	if ra.channel.RequestZstd {
		executor = zstdHTTPExecutor{executor}
	}
	return ra.runPipeline(ctx, out, executor)
}

// Preserve retry-after as management metadata without parsing provider bodies.
type observedTransport struct {
	base http.RoundTripper
	ra   *relayAttempt
}

func (t observedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.ra.channel.Lines != nil && req.Method == http.MethodPost {
		// An idempotency header must not enable a transport replay of a generation.
		req.GetBody = nil
	}
	if req.Header.Get("User-Agent") == "axonhub/1.0" {
		req.Header.Set("User-Agent", "")
	}
	response, err := t.base.RoundTrip(req)
	if response != nil {
		t.ra.retryAfter = parseRetryAfter(response.Header.Get("Retry-After"))
		if response.StatusCode < 400 && !strings.Contains(strings.ToLower(response.Header.Get("Content-Type")), "text/event-stream") {
			response.Body = &boundedResponseBody{ReadCloser: response.Body, remaining: iolimit.UpstreamResponseMaxBytes(), limit: iolimit.UpstreamResponseMaxBytes()}
		}
	}
	return response, err
}

type boundedResponseBody struct {
	io.ReadCloser
	remaining, limit int64
}

func (b *boundedResponseBody) Read(p []byte) (int, error) {
	if int64(len(p)) > b.remaining+1 {
		p = p[:b.remaining+1]
	}
	n, err := b.ReadCloser.Read(p)
	b.remaining -= int64(n)
	if b.remaining < 0 {
		return 0, &iolimit.TooLargeError{Limit: b.limit}
	}
	return n, err
}
