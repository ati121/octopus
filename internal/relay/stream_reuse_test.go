package relay

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/bestruirui/octopus/internal/transformer/inbound"
	"github.com/bestruirui/octopus/internal/transformer/outbound"
	"github.com/gin-gonic/gin"
)

// Responses can complete as soon as Chat sends finish_reason and usage. The
// [DONE] frame or the HTTP chunk terminator may arrive in a later packet.
func TestStreamReuseAfterDelayedTail(t *testing.T) {
	for _, tc := range []struct {
		name     string
		lateDone bool
		failover bool
	}{
		{"late-done", true, true},
		{"late-http-end", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peers := make(chan string, 2)
			release := make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" || r.Proto != "HTTP/1.1" {
					t.Errorf("unexpected upstream: %s %s", r.URL.Path, r.Proto)
				}
				io.Copy(io.Discard, r.Body)
				peers <- r.RemoteAddr
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
				io.WriteString(w, `data: {"id":"chat-1","object":"chat.completion.chunk","model":"upstream","choices":[{"index":0,"delta":{"content":"ok"}}]}

data: {"id":"chat-1","object":"chat.completion.chunk","model":"upstream","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":300,"completion_tokens":5,"total_tokens":305}}

`)
				if !tc.lateDone {
					io.WriteString(w, "data: [DONE]\n\n")
				}
				w.(http.Flusher).Flush()
				select {
				case <-release:
				case <-r.Context().Done():
					return
				case <-time.After(2 * time.Second):
					t.Error("client response waited for the upstream tail")
				}
				if tc.lateDone {
					io.WriteString(w, "data: [DONE]\n\n")
				}
			}))
			defer upstream.Close()
			ch := setupResponsesReasoningRoute(t, upstream.URL)
			urls := append(ch.BaseUrls, model.BaseUrl{URL: "http://127.0.0.1:1/v1"})
			types := model.ChannelModelTypes{"upstream": outbound.OutboundTypeOpenAIChat}
			if _, err := op.ChannelUpdate(&model.ChannelUpdateRequest{ID: ch.ID, ModelTypes: &types, URLFailover: &tc.failover, BaseUrls: &urls}, t.Context()); err != nil {
				t.Fatal(err)
			}

			idle := make(chan error, 1)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{PutIdleConn: func(err error) { idle <- err }})
			rr := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rr)
			c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"alias","input":"hello","stream":true}`))
			c.Request.Header.Set("Content-Type", "application/json")
			Handler(inbound.InboundTypeOpenAIResponse, c)
			cancel() // net/http cancels the incoming request when ServeHTTP returns.
			if rr.Code != 200 || !strings.Contains(rr.Body.String(), "response.completed") {
				t.Fatalf("response not completed before tail: %d %s", rr.Code, rr.Body)
			}
			time.Sleep(80 * time.Millisecond) // exceed net/http's 50 ms early-close window
			close(release)
			select {
			case err := <-idle:
				if err != nil {
					t.Fatalf("returning connection to pool: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("delayed stream tail prevented HTTP connection reuse")
			}
			if next := requestLine(t, true); next.Code != 200 || len(peers) != 2 || <-peers != <-peers {
				t.Fatal("expected exactly two completed requests on one connection")
			}
			logs, err := op.RelayLogList(t.Context(), nil, nil, nil, 1, 2)
			if err != nil || len(logs) != 2 {
				t.Fatalf("logs: %d, %v", len(logs), err)
			}
			for i, entry := range logs {
				assertNetworkDiagnostics(t, entry, true)
				if h := entry.Attempts[0].HTTP; h.Reused == nil || *h.Reused != (i == 0) || entry.OutputTokens != 5 {
					t.Fatalf("unexpected reuse or usage: %+v, tokens %d", h, entry.OutputTokens)
				}
			}
		})
	}
}

// A response that either never stops sending data or blocks until canceled.
type tailFixture struct {
	response http.Response
	ctx      context.Context
	stall    bool
	reads    int
	bytes    int
	closes   int
}

func (f *tailFixture) RoundTrip(req *http.Request) (*http.Response, error) {
	f.ctx = req.Context()
	f.response.Body = f
	return &f.response, nil
}

func (f *tailFixture) Read(p []byte) (int, error) {
	f.reads++
	if f.stall {
		<-f.ctx.Done()
		return 0, context.Cause(f.ctx)
	}
	f.bytes += len(p)
	return len(p), nil
}

func (f *tailFixture) Close() error { f.closes++; return nil }

func TestStreamReuseLimits(t *testing.T) {
	for _, tc := range []struct {
		name      string
		protocol  int
		status    int
		mediaType string
		closeConn bool
		completed bool
		wantBytes int
	}{
		{"long-tail", 1, 200, "text/event-stream", false, true, streamTailLimit},
		{"provider-error", 1, 200, "text/event-stream", false, false, 0},
		{"http-error", 1, 503, "text/event-stream", false, true, 0},
		{"connection-close", 1, 200, "text/event-stream", true, true, 0},
		{"http2", 2, 200, "text/event-stream", false, true, 0},
		{"non-sse", 1, 200, "application/json", false, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := &tailFixture{response: http.Response{
					ProtoMajor: tc.protocol, StatusCode: tc.status, Close: tc.closeConn,
					Header: http.Header{"Content-Type": {tc.mediaType}},
				}}
				tr := &streamTransport{base: f}
				res, err := tr.RoundTrip(httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil))
				if err != nil {
					t.Fatal(err)
				}
				res.Body.Close()
				res.Body.Close()
				tr.finish(tc.completed)
				synctest.Wait()
				if f.closes != 1 || f.bytes != tc.wantBytes || f.ctx.Err() == nil {
					t.Fatalf("closes=%d bytes=%d context=%v", f.closes, f.bytes, f.ctx.Err())
				}
			})
		})
	}
}

func TestStreamReuseStalledRead(t *testing.T) {
	for _, mode := range []string{"client-cancel", "writer-close", "tail-timeout"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				f := &tailFixture{stall: true, response: http.Response{
					ProtoMajor: 1, StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}},
				}}
				tr := &streamTransport{base: f}
				res, err := tr.RoundTrip(httptest.NewRequestWithContext(ctx, http.MethodPost, "/", nil))
				if err != nil {
					t.Fatal(err)
				}
				if mode == "tail-timeout" {
					res.Body.Close()
					tr.finish(true)
					cancel() // normal handler cleanup must not interrupt the tail
					time.Sleep(streamTailTimeout - time.Nanosecond)
					synctest.Wait()
					if f.ctx.Err() != nil || f.closes != 0 {
						t.Fatal("tail canceled before its deadline")
					}
					time.Sleep(time.Nanosecond)
				} else {
					go res.Body.Read(make([]byte, 1))
					synctest.Wait()
					if mode == "client-cancel" {
						cancel()
						synctest.Wait()
						if f.ctx.Err() == nil {
							t.Fatal("upstream did not receive cancellation")
						}
					}
					res.Body.Close()
					tr.finish(false)
				}
				synctest.Wait()
				if f.reads != 1 || f.closes != 1 || f.ctx.Err() == nil {
					t.Fatalf("reads=%d closes=%d context=%v", f.reads, f.closes, f.ctx.Err())
				}
			})
		})
	}
}
