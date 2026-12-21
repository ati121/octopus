package relay

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/bestruirui/octopus/internal/helper"
	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/bestruirui/octopus/internal/redact"
	"github.com/bestruirui/octopus/internal/transformer/inbound"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/tidwall/gjson"
)

func TestZstdRequest(t *testing.T) {
	decoder, err := zstd.NewReader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer decoder.Close()
	for _, tc := range []struct {
		name, method, contentType, encoding string
		size                                int
		compress                            bool
	}{
		{"below threshold", "POST", "application/json", "", 32767, false},
		{"at threshold", "POST", "application/json; charset=utf-8", "", 32768, true},
		{"JSON subtype", "POST", "application/vnd.api+json", "", 65536, true},
		{"non JSON", "POST", "application/octet-stream", "", 65536, false},
		{"form", "POST", "multipart/form-data; boundary=abc", "", 65536, false},
		{"encoded", "POST", "application/json", "gzip", 65536, false},
		{"explicit identity", "POST", "application/json", "identity", 65536, false},
		{"non POST", "GET", "application/json", "", 65536, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const empty = `{"input":""}`
			body := []byte(`{"input":"` + strings.Repeat("x", tc.size-len(empty)) + `"}`)
			req := &httpclient.Request{Method: tc.method, ContentType: tc.contentType, Body: body, Headers: make(http.Header)}
			req.Headers.Set("Content-Length", strconv.Itoa(tc.size))
			if tc.encoding != "" {
				req.Headers.Set("Content-Encoding", tc.encoding)
			}
			wire := zstdRequest(req)
			if !tc.compress {
				if wire != req || wire.Headers.Get("Content-Encoding") != tc.encoding || !bytes.Equal(wire.Body, body) {
					t.Fatal("unexpected change to skipped request")
				}
				return
			}
			if wire.Headers.Get("Content-Encoding") != "zstd" || len(wire.Body) >= tc.size || wire.Headers.Get("Content-Length") != "" {
				t.Fatalf("unexpected compressed headers or size: %v, %d", wire.Headers, len(wire.Body))
			}
			if req.Headers.Get("Content-Encoding") != "" || req.Headers.Get("Content-Length") == "" || !bytes.Equal(req.Body, body) {
				t.Fatal("compression changed the original request")
			}
			decoded, err := decoder.DecodeAll(wire.Body, nil)
			if err != nil || !bytes.Equal(decoded, body) {
				t.Fatalf("request did not round trip: %v", err)
			}
		})
	}
}

func TestHandlerRequestZstd(t *testing.T) {
	decoder, err := zstd.NewReader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer decoder.Close()
	type requestStats struct {
		encoding      string
		before, after int64
	}
	requests := make(chan requestStats, 1)
	probes := make(chan struct{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			probes <- struct{}{}
			w.WriteHeader(204)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || int64(len(body)) != r.ContentLength {
			t.Errorf("read %d of %d bytes: %v", len(body), r.ContentLength, err)
		}
		encoding := r.Header.Get("Content-Encoding")
		if encoding == "zstd" {
			body, err = decoder.DecodeAll(body, nil)
			if err != nil {
				t.Error(err)
			}
		}
		select {
		case requests <- requestStats{encoding, int64(len(body)), r.ContentLength}:
		default:
			t.Error("received duplicate request")
		}
		payload := gjson.ParseBytes(body)
		if payload.Get("model").String() != "upstream" || payload.Get("max_output_tokens").Int() != 23 ||
			!redact.HasPlaceholder(payload.Get("input").Raw) || bytes.Contains(body, []byte("private-term")) {
			t.Error("lost routing, parameter override or redaction")
		}
		const response = `{"id":"resp_1","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}`
		if payload.Get("stream").Bool() {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, `data: {"type":"response.output_text.delta","delta":"ok"}`+"\n\n"+`data: {"type":"response.completed","response":`+response+"}\n\n")
		} else {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, response)
		}
	}))
	defer server.Close()
	ch := setupResponsesReasoningRoute(t, server.URL)
	defer helper.WarmUpstreams(t.Context(), nil)
	if err := op.SettingSetString(model.SettingKeyRedactWords, `["private-term"]`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		enabled  *bool
		stream   bool
		encoding string
	}{
		{"default off", nil, true, ""},
		{"stream", new(true), true, "zstd"},
		{"omitted preserves setting", nil, false, "zstd"},
		{"turn off", new(false), false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			updated, err := op.ChannelUpdate(&model.ChannelUpdateRequest{
				ID: ch.ID, RequestZstd: tc.enabled, UpstreamKeepAlive: tc.enabled, RedactMode: new(model.ChannelRedactModeOn), ParamOverride: new(`{"max_output_tokens":23}`),
			}, t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if updated.UpstreamKeepAlive != (tc.encoding == "zstd") {
				t.Fatal("keep-alive setting was not preserved")
			}
			if tc.enabled != nil && *tc.enabled {
				client, err := helper.ChannelHTTPClientWithContext(t.Context(), updated)
				if err != nil {
					t.Fatal(err)
				}
				client.CloseIdleConnections()
				helper.WarmUpstreams(t.Context(), []model.Channel{*updated})
				if len(probes) != 1 {
					t.Fatal("expected a single prewarmed connection")
				}
			}
			body := `{"model":"alias","input":"private-term ` + strings.Repeat("message ", 8192) + `","stream":` + strconv.FormatBool(tc.stream) + `}`
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			Handler(inbound.InboundTypeOpenAIResponse, c)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok"`) || rec.Header().Get("Content-Encoding") != "" || len(requests) != 1 {
				t.Fatalf("unexpected response: %d %s", rec.Code, rec.Body)
			}
			wire := <-requests
			if wire.encoding != tc.encoding {
				t.Fatalf("Content-Encoding = %q, want %q", wire.encoding, tc.encoding)
			}
			logs, err := op.RelayLogList(t.Context(), nil, nil, nil, 1, 1)
			if err != nil || len(logs) != 1 {
				t.Fatalf("expected request log: %v", err)
			}
			assertNetworkDiagnostics(t, logs[0], tc.stream)
			if !tc.stream {
				return
			}
			trace := logs[0].Attempts[0].HTTP
			if trace.Protocol != "HTTP/1.1" || trace.AcquireMs == nil || trace.Reused == nil || trace.WriteMs == nil || trace.WaitMs == nil || trace.FirstFlushMs == nil {
				t.Fatalf("missing or unexpected HTTP phases: %+v", trace)
			}
			if trace.RelayToWriteMs == nil || *trace.RelayToWriteMs < *trace.AcquireMs+*trace.WriteMs || *trace.RelayToWriteMs > int64(logs[0].UseTime) {
				t.Fatalf("invalid time from relay start to local write completion: %+v", trace)
			}
			if trace.RequestBytes != wire.after || tc.encoding == "zstd" && (trace.ZstdOriginalBytes != wire.before || !*trace.Reused || trace.TCPMs != nil) || tc.encoding == "" && trace.ZstdOriginalBytes != 0 {
				t.Fatalf("trace %+v does not match upstream %+v", trace, wire)
			}
		})
	}
}
