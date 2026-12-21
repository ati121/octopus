package relay

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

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
	encodings := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || int64(len(body)) != r.ContentLength {
			t.Errorf("read %d of %d bytes: %v", len(body), r.ContentLength, err)
		}
		encoding := r.Header.Get("Content-Encoding")
		select {
		case encodings <- encoding:
		default:
			t.Error("received duplicate request")
		}
		if encoding == "zstd" {
			body, err = decoder.DecodeAll(body, nil)
			if err != nil {
				t.Error(err)
			}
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
			_, err := op.ChannelUpdate(&model.ChannelUpdateRequest{
				ID: ch.ID, RequestZstd: tc.enabled, RedactMode: new(model.ChannelRedactModeOn), ParamOverride: new(`{"max_output_tokens":23}`),
			}, t.Context())
			if err != nil {
				t.Fatal(err)
			}
			body := `{"model":"alias","input":"private-term ` + strings.Repeat("message ", 8192) + `","stream":` + strconv.FormatBool(tc.stream) + `}`
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			Handler(inbound.InboundTypeOpenAIResponse, c)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok"`) || rec.Header().Get("Content-Encoding") != "" || len(encodings) != 1 {
				t.Fatalf("unexpected response: %d %s", rec.Code, rec.Body)
			}
			if encoding := <-encodings; encoding != tc.encoding {
				t.Fatalf("Content-Encoding = %q, want %q", encoding, tc.encoding)
			}
		})
	}
}
