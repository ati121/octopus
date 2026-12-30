package relay

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/bestruirui/octopus/internal/server/resp"
	"github.com/bestruirui/octopus/internal/utils/iolimit"
	"github.com/gin-gonic/gin"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

type videoMetadata struct {
	ID        string `json:"id"`
	ExpiresAt int64  `json:"expires_at"`
	Deleted   *bool  `json:"deleted"`
}

func readVideoMetadata(res *http.Response) ([]byte, error) {
	limit := iolimit.MetadataResponseMaxBytes()
	if res.StatusCode >= 400 {
		limit = iolimit.DefaultErrorBodyMaxBytes
	}
	data, err := iolimit.ReadAll(res.Body, limit)
	if err != nil {
		return nil, errors.New("cannot read video upstream response")
	}
	return data, nil
}

func copyVideoHeaders(dst, src http.Header, names ...string) {
	for _, name := range names {
		if value := src.Get(name); value != "" {
			dst.Set(name, value)
		}
	}
}

func writeVideoMetadata(c *gin.Context, res *http.Response, data []byte) {
	copyVideoHeaders(c.Writer.Header(), res.Header, "Retry-After", "X-Request-ID")
	c.Header("Cache-Control", "private, no-store")
	if len(data) == 0 {
		c.Status(res.StatusCode)
		c.Writer.WriteHeaderNow()
		return
	}
	if !json.Valid(data) {
		resp.Error(c, res.StatusCode, "invalid video upstream response")
		return
	}
	c.Data(res.StatusCode, "application/json", data)
}

func originalVideoRoute(ctx context.Context, task *model.VideoTask) *videoRoute {
	ch, err := op.VideoTaskChannel(ctx, task)
	if err != nil || !videoChannel(ch) {
		return nil
	}
	for _, key := range ch.Keys {
		if key.ID != task.ChannelKeyID || !key.Enabled || key.ChannelKey == "" {
			continue
		}
		for _, base := range ch.BaseUrls {
			route := newVideoRoute(ch, key, strings.TrimSpace(base.URL), task.UpstreamModel)
			if route.fingerprint() == task.RouteHash {
				return &route
			}
		}
	}
	return nil
}

func videoError(c *gin.Context, code int, message string) {
	if c.Request.Method == http.MethodHead {
		c.Status(code)
		return
	}
	resp.Error(c, code, message)
}

func VideoTask(c *gin.Context)    { relayVideoTask(c, false) }
func VideoContent(c *gin.Context) { relayVideoTask(c, true) }

func relayVideoTask(c *gin.Context, content bool) {
	ctx := c.Request.Context()
	id := c.Param("video_id")
	if !videoTaskID.MatchString(id) {
		videoError(c, 400, "invalid video id")
		return
	}
	task, err := op.VideoTaskGet(ctx, c.GetInt("api_key_id"), id)
	if err != nil {
		videoError(c, 500, "cannot read video binding")
		return
	}
	if task == nil || !apiKeyAllowsModel(c.GetString("supported_models"), c.GetString("model_list_mode"), task.RequestModel) {
		videoError(c, 404, "video not found")
		return
	}
	route := originalVideoRoute(ctx, task)
	if route == nil {
		videoError(c, 503, "original video channel or account unavailable")
		return
	}
	// Metadata must finish within the configured timeout. For large files the
	// same interval limits idle time, not the duration of an active transfer.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	timeout := time.Duration(relayRequestTimeoutSeconds()) * time.Second
	timer := time.AfterFunc(timeout, cancel)
	defer timer.Stop()
	wire, err := route.taskRequest(ctx, c.Request, id, content)
	if err != nil {
		videoError(c, 502, "cannot construct video task request")
		return
	}
	res, err := route.send(ctx, wire)
	if err != nil {
		videoError(c, 502, "video upstream request failed")
		return
	}
	defer res.Body.Close()
	if content && (res.StatusCode < 400 || c.Request.Method == http.MethodHead) {
		streamVideoContent(c, res, timeout, func() { timer.Reset(timeout) })
		return
	}
	// Error responses, including 416, are bounded just like task metadata.
	if content {
		copyVideoHeaders(c.Writer.Header(), res.Header, "Content-Range", "Accept-Ranges")
	}
	data, err := readVideoMetadata(res)
	if err != nil {
		videoError(c, 502, err.Error())
		return
	}
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		var job videoMetadata
		deleting := c.Request.Method == http.MethodDelete
		if !deleting || res.StatusCode != http.StatusNoContent {
			if json.Unmarshal(data, &job) != nil || (job.ID != id && !(deleting && job.ID == "" && job.Deleted != nil)) {
				videoError(c, 502, "invalid video task response")
				return
			}
		}
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		deleted := deleting && (res.StatusCode == http.StatusNoContent || job.Deleted != nil && *job.Deleted)
		if deleted {
			err = op.VideoTaskDelete(saveCtx, task.ID)
		} else if job.ExpiresAt > 0 && job.ExpiresAt != task.ExpiresAt {
			err = op.VideoTaskSetExpiry(saveCtx, task.ID, job.ExpiresAt)
		}
		if deleted {
			videoLogs.observe(task, id, videoObservation{status: "deleted"}, "")
		} else if !deleting {
			videoLogs.observe(task, id, observeVideo(data), res.Header.Get("Retry-After"))
		}
		if err != nil {
			videoError(c, 500, "cannot update video binding")
			return
		}
	} else if !content && c.Request.Method == http.MethodGet && res.Header.Get("Retry-After") != "" {
		videoLogs.observe(task, id, videoObservation{}, res.Header.Get("Retry-After"))
	}
	writeVideoMetadata(c, res, data)
}

func (route videoRoute) taskRequest(ctx context.Context, req *http.Request, id string, content bool) (*httpclient.Request, error) {
	out, err := openai.NewOutboundTransformer(route.base, route.key.ChannelKey)
	if err != nil {
		return nil, err
	}
	tasks, ok := out.(transformer.VideoTaskOutbound)
	if !ok {
		return nil, errors.New("video tasks unsupported")
	}
	var wire *httpclient.Request
	if req.Method == http.MethodDelete {
		wire, err = tasks.BuildDeleteVideoTaskRequest(ctx, id)
	} else {
		wire, err = tasks.BuildGetVideoTaskRequest(ctx, id)
	}
	if err != nil {
		return nil, err
	}
	route.applyEndpointPath(wire, id)
	if !content {
		return wire, nil
	}
	wire.URL += "/content"
	wire.Method = req.Method
	if variant := req.URL.Query().Get("variant"); variant != "" {
		wire.Query = url.Values{"variant": {variant}}
	}
	wire.Headers.Set("Accept", "*/*")
	wire.Headers.Set("Accept-Encoding", "identity")
	copyVideoHeaders(wire.Headers, req.Header, "Range", "If-Range", "If-None-Match", "If-Match", "If-Modified-Since", "If-Unmodified-Since")
	return wire, nil
}

func streamVideoContent(c *gin.Context, res *http.Response, timeout time.Duration, onProgress func()) {
	// Canceling the upstream request cannot unblock a stalled client write.
	controller := http.NewResponseController(c.Writer)
	_ = controller.SetWriteDeadline(time.Now().Add(timeout))
	copyVideoHeaders(c.Writer.Header(), res.Header,
		"Content-Type", "Content-Length", "Content-Encoding", "Content-Disposition", "Content-Range",
		"Accept-Ranges", "ETag", "Last-Modified", "Retry-After", "X-Request-ID")
	c.Header("Cache-Control", "private, no-store")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Content-Security-Policy", "sandbox")
	c.Status(res.StatusCode)
	c.Writer.WriteHeaderNow()
	_ = controller.SetWriteDeadline(time.Time{})
	if c.Request.Method == http.MethodHead || res.StatusCode == http.StatusNotModified || res.StatusCode == http.StatusNoContent {
		return
	}
	// Flush each block even on a slow upstream. Never accumulate a whole MP4
	// or append a JSON error after the response has started.
	onProgress()
	buf := make([]byte, 32*1024)
	for {
		n, err := res.Body.Read(buf)
		if n > 0 {
			onProgress()
			_ = controller.SetWriteDeadline(time.Now().Add(timeout))
			if _, writeErr := c.Writer.Write(buf[:n]); writeErr != nil {
				return
			}
			c.Writer.Flush()
			_ = controller.SetWriteDeadline(time.Time{})
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				// A normal return would finish a chunked download with a valid
				// end marker. Abort the write so clients can detect truncation.
				_ = controller.SetWriteDeadline(time.Now())
				_ = c.Error(errors.New("video download interrupted"))
			}
			return
		}
	}
}
