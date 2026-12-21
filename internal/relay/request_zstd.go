package relay

import (
	"context"
	"mime"
	"net/http"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
)

const requestZstdThreshold = 32 << 10

var requestZstdEncoders sync.Pool

// Compress only the HTTP copy, after provider finalization. The original JSON
// remains available to response transformers, replay and subsequent attempts.
func zstdRequest(req *httpclient.Request) *httpclient.Request {
	if req.Method != http.MethodPost || len(req.Body) < requestZstdThreshold || len(req.Headers.Values("Content-Encoding")) != 0 {
		return req
	}
	contentType := req.ContentType
	if contentType == "" {
		contentType = req.Headers.Get("Content-Type")
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil || (mediaType != "application/json" && !strings.HasSuffix(mediaType, "+json")) {
		return req
	}

	encoder, _ := requestZstdEncoders.Get().(*zstd.Encoder)
	if encoder == nil {
		encoder, err = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1))
		if err != nil {
			return req
		}
	}
	body := encoder.EncodeAll(req.Body, nil)
	requestZstdEncoders.Put(encoder)
	if len(body) >= len(req.Body) {
		return req
	}

	wire := *req
	wire.Body = body
	wire.Headers = req.Headers.Clone()
	if wire.Headers == nil {
		wire.Headers = make(http.Header)
	}
	wire.Headers.Del("Content-Length") // net/http derives the length from the compressed bytes.
	wire.Headers.Set("Content-Encoding", "zstd")
	return &wire
}

type zstdHTTPExecutor struct{ pipeline.Executor }

type zstdOriginalSize struct{}

func prepareZstd(ctx context.Context, req *httpclient.Request) (context.Context, *httpclient.Request) {
	wire := zstdRequest(req)
	if wire != req {
		ctx = context.WithValue(ctx, zstdOriginalSize{}, int64(len(req.Body)))
	}
	return ctx, wire
}

func (e zstdHTTPExecutor) Do(ctx context.Context, req *httpclient.Request) (*httpclient.Response, error) {
	resp, err := e.Executor.Do(prepareZstd(ctx, req))
	if resp != nil {
		resp.Request = req
	}
	return resp, err
}

func (e zstdHTTPExecutor) DoStream(ctx context.Context, req *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	return e.Executor.DoStream(prepareZstd(ctx, req))
}
