package relay

import (
	"bytes"
	"fmt"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/bestruirui/octopus/internal/redact"
	"github.com/bestruirui/octopus/internal/transformer/outbound"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func TestAxonHubImagesHandlers(t *testing.T) {
	testAxonHubImagesHandlers(t, false)
}

func TestRedactImagesHandlers(t *testing.T) {
	testAxonHubImagesHandlers(t, true)
}

func TestImagesHandlerUpstreamErrors(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := setupRelayTestDB(t)
	const rejection = "GPT 生图内容审核未通过（今日明确违规 2/15 次，满 15 次将自动暂停至次日 00:00）：生成的图片可能违反了关于与第三方内容相似性的防护限制，请调整提示词或参考图后重试。"
	for _, tc := range []struct {
		name, contentType, body string
		status                  int
		message, retryAfter     string
	}{
		{"moderation", "application/json", `{"error":{"message":"` + rejection + `","type":"invalid_request_error","code":"content_policy_violation","param":"prompt","request_id":"req_123"},"debug":"private-data"}`, 400, rejection, ""},
		{"limited", "application/json", `{"error":{"message":"稍后再试","type":"rate_limit_error"}}`, 429, "稍后再试", "12"},
		{"message", "application/json", `{"message":"不支持该尺寸","debug":"private-data"}`, 422, "不支持该尺寸", ""},
		{"string", "application/json", `{"error":"图片太大"}`, 413, "图片太大", ""},
		{"plain", "text/plain; charset=utf-8", "上游暂时繁忙\n", 503, "上游暂时繁忙", "12"},
		{"html", "text/html", "<html>private-data</html>", 502, "Bad Gateway", ""},
		{"unknown", "text/plain", `{"debug":"private-data"}`, 500, "Internal Server Error", ""},
		{"echo", "application/json", `{"error":{"message":"Invalid key: upstream-key","code":"upstream-key"}}`, 401, "Invalid key: [REDACTED]", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", tc.contentType)
				w.Header().Set("Retry-After", "12")
				w.Header().Set("Set-Cookie", "private-data")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			channel := &model.Channel{Name: "internal-" + tc.name, Type: outbound.OutboundTypeOpenAIChat, Enabled: true, Model: "image-native", BaseUrls: []model.BaseUrl{{URL: server.URL + "/v1"}}, Keys: []model.ChannelKey{{Enabled: true, ChannelKey: "upstream-key"}}}
			if err := op.ChannelCreate(channel, ctx); err != nil {
				t.Fatal(err)
			}
			createSystemOneTestGroup(t, tc.name, channel.ID, channel.Model)
			rec := serveImageGeneration(tc.name)
			body := rec.Body.String()
			if calls.Load() != 1 || rec.Code != tc.status || gjson.Get(body, "code").Int() != int64(tc.status) ||
				gjson.Get(body, "message").String() != tc.message || gjson.Get(body, "error.message").String() != tc.message {
				t.Fatalf("calls=%d, status=%d, body=%s", calls.Load(), rec.Code, body)
			}
			if tc.name == "moderation" && (gjson.Get(body, "error.type").String() != "invalid_request_error" ||
				gjson.Get(body, "error.code").String() != "content_policy_violation" || gjson.Get(body, "error.param").String() != "prompt" || gjson.Get(body, "error.request_id").String() != "req_123") {
				t.Fatalf("missing upstream fields: %s", body)
			}
			if strings.Contains(body, channel.Name) || strings.Contains(body, "upstream-key") || strings.Contains(body, "private-data") ||
				rec.Header().Get("Set-Cookie") != "" || rec.Header().Get("Retry-After") != tc.retryAfter {
				t.Fatalf("unexpected public error: %v %s", rec.Header(), body)
			}
			logs, err := op.RelayLogList(ctx, nil, nil, nil, 1, 1)
			if err != nil || len(logs) != 1 || logs[0].Success || logs[0].RequestModelName != tc.name ||
				!strings.Contains(logs[0].Error, tc.message) || strings.Contains(logs[0].Error, "upstream-key") ||
				len(logs[0].Attempts) != 1 || strings.Contains(logs[0].Attempts[0].Msg, "upstream-key") {
				t.Fatalf("unexpected image error log: %+v, err=%v", logs, err)
			}
		})
	}
}

func TestImagesHandlerOnlyReturnsFinalAttempt(t *testing.T) {
	ctx := setupRelayTestDB(t)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.Header.Get("Authorization") {
		case "Bearer first-key":
			w.Header().Set("Retry-After", "20")
			w.WriteHeader(429)
			_, _ = io.WriteString(w, `{"error":{"message":"earlier failure"}}`)
		case "Bearer second-key":
			w.WriteHeader(400)
			_, _ = io.WriteString(w, `{"error":{"message":"final rejection"}}`)
		case "Bearer success-key":
			_, _ = io.WriteString(w, `{"created":1,"data":[{"b64_json":"aGVsbG8="}]}`)
		default:
			t.Error("unexpected upstream attempt")
		}
	}))
	defer server.Close()
	for _, last := range []string{"second", "success"} {
		group := &model.Group{Name: "image-" + last, Mode: model.GroupModeFailover}
		if err := op.GroupCreate(group, ctx); err != nil {
			t.Fatal(err)
		}
		for i, name := range []string{"first", last} {
			ch := &model.Channel{
				Name: group.Name + "-" + name, Type: outbound.OutboundTypeOpenAIChat, Enabled: true, Model: "image-native",
				BaseUrls: []model.BaseUrl{{URL: server.URL + "/v1"}}, Keys: []model.ChannelKey{{Enabled: true, ChannelKey: name + "-key"}},
			}
			if err := op.ChannelCreate(ch, ctx); err != nil {
				t.Fatal(err)
			}
			if err := op.GroupItemAdd(&model.GroupItem{GroupID: group.ID, ChannelID: ch.ID, ModelName: ch.Model, Priority: i + 1, Weight: 1}, ctx); err != nil {
				t.Fatal(err)
			}
		}
		rec := serveImageGeneration(group.Name)
		body := rec.Body.String()
		if calls.Swap(0) != 2 || strings.Contains(body, "earlier failure") || rec.Header().Get("Retry-After") != "" {
			t.Fatalf("unexpected attempts or stale response: %v %s", rec.Header(), body)
		}
		if last == "success" {
			if rec.Code != 200 || gjson.Get(body, "data.0.b64_json").String() != "aGVsbG8=" {
				t.Fatalf("lost successful image: %d %s", rec.Code, body)
			}
		} else if rec.Code != 400 || gjson.Get(body, "error.message").String() != "final rejection" {
			t.Fatalf("lost final rejection: %d %s", rec.Code, body)
		}
	}
}

func serveImageGeneration(groupName string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"`+groupName+`","prompt":"tree"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	ImagesHandler("/images/generations", c)
	return rec
}

func testAxonHubImagesHandlers(t *testing.T, enabled bool) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	ctx := setupRelayTestDB(t)
	wantPrompt := "tree"
	if enabled {
		if err := op.SettingSetString(model.SettingKeyRedactWords, `["tree"]`); err != nil {
			t.Fatal(err)
		}
		wantPrompt = op.NewRedactVault().Placeholder("TERM", "", "tree", true)
	}
	var pngData bytes.Buffer
	if err := png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	for _, endpoint := range []string{"/images/generations", "/images/edits", "/images/variations"} {
		t.Run(endpoint, func(t *testing.T) {
			called := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called++
				if r.URL.Path != "/v1"+endpoint || r.Header.Get("Authorization") != "Bearer upstream-key" {
					t.Errorf("invalid image routing/auth: %s", r.URL.Path)
				}
				var prompt string
				if endpoint == "/images/generations" {
					body, _ := io.ReadAll(r.Body)
					prompt = gjson.GetBytes(body, "prompt").String()
					if gjson.GetBytes(body, "model").String() != "image-native" {
						t.Errorf("image input lost: %s", body)
					}
				} else {
					if err := r.ParseMultipartForm(1 << 20); err != nil {
						t.Error(err)
						return
					}
					defer r.MultipartForm.RemoveAll()
					prompt = r.FormValue("prompt")
					if r.FormValue("model") != "image-native" {
						t.Error("routed model lost")
					}
					file, _, err := r.FormFile("image")
					if err != nil {
						t.Error(err)
						return
					}
					body, _ := io.ReadAll(file)
					_ = file.Close()
					if !bytes.Equal(body, pngData.Bytes()) {
						t.Error("image data lost")
					}
				}
				if endpoint != "/images/variations" && prompt != wantPrompt {
					t.Errorf("unexpected wire prompt: %q", prompt)
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"created":1,"data":[{"b64_json":"aGVsbG8=","revised_prompt":%q}],"usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}}`, prompt)
			}))
			defer server.Close()
			groupName := "axon-" + strings.TrimPrefix(endpoint, "/images/")
			channel := &model.Channel{Name: groupName, Type: outbound.OutboundTypeOpenAIChat, Enabled: true, Model: "image-native", BaseUrls: []model.BaseUrl{{URL: server.URL + "/v1"}}, Keys: []model.ChannelKey{{Enabled: true, ChannelKey: "upstream-key"}}}
			if enabled {
				channel.RedactMode = model.ChannelRedactModeOn
			}
			if err := op.ChannelCreate(channel, ctx); err != nil {
				t.Fatal(err)
			}
			createSystemOneTestGroup(t, groupName, channel.ID, "image-native")
			body := []byte(`{"model":"` + groupName + `","prompt":"tree"}`)
			contentType := "application/json"
			if endpoint != "/images/generations" {
				var b bytes.Buffer
				mw := multipart.NewWriter(&b)
				_ = mw.WriteField("model", groupName)
				if endpoint == "/images/edits" {
					_ = mw.WriteField("prompt", "tree")
				}
				f, err := mw.CreatePart(textproto.MIMEHeader{"Content-Disposition": {`form-data; name="image"; filename="test.png"`}, "Content-Type": {"image/png"}})
				if err != nil {
					t.Fatal(err)
				}
				_, _ = f.Write(pngData.Bytes())
				_ = mw.Close()
				body = b.Bytes()
				contentType = mw.FormDataContentType()
			}
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest("POST", "/v1"+endpoint, bytes.NewReader(body))
			c.Request.Header.Set("Content-Type", contentType)
			c.Request.Header.Set("Authorization", "Bearer client-key")
			ImagesHandler(endpoint, c)
			if enabled && endpoint != "/images/variations" {
				if gjson.GetBytes(recorder.Body.Bytes(), "data.0.revised_prompt").String() != "tree" {
					t.Errorf("revised prompt not restored: %s", recorder.Body.String())
				}
				assertRedactedRelayLog(t, ctx, groupName, "tree")
			}
			if called != 1 || recorder.Code != 200 || gjson.GetBytes(recorder.Body.Bytes(), "data.0.b64_json").String() != "aGVsbG8=" {
				t.Fatalf("images failed: calls=%d status=%d body=%s", called, recorder.Code, recorder.Body.String())
			}
			logs, err := op.RelayLogList(ctx, nil, nil, nil, 1, 20)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range logs {
				if entry.RequestModelName == groupName {
					if !entry.Success || entry.InputTokens != 2 || entry.OutputTokens != 3 {
						t.Errorf("image usage lost: %+v", entry)
					}
					assertNetworkDiagnostics(t, entry, false)
					return
				}
			}
			t.Fatal("missing image log")
		})
	}
}

func TestAxonHubCompactHandler(t *testing.T) {
	testAxonHubCompactHandler(t, false)
}

func TestRedactCompactHandler(t *testing.T) {
	testAxonHubCompactHandler(t, true)
}

func testAxonHubCompactHandler(t *testing.T, enabled bool) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	ctx := setupRelayTestDB(t)
	wantPreview := "hello"
	if enabled {
		if err := op.SettingSetString(model.SettingKeyRedactWords, `["hello"]`); err != nil {
			t.Fatal(err)
		}
		wantPreview = op.NewRedactVault().Placeholder("TERM", "", "hello", true)
	}
	called := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called++
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/v1/responses/compact" || r.Header.Get("Authorization") != "Bearer upstream-key" || gjson.GetBytes(body, "model").String() != "compact-native" {
			t.Errorf("compact routing/auth failed: %s %s", r.URL.Path, body)
		}
		w.Header().Set("Content-Type", "application/json")
		if enabled && (!redact.HasPlaceholder(gjson.GetBytes(body, "input").Raw) || !bytes.Contains(body, []byte(wantPreview)) || bytes.Contains(body, []byte("hello"))) {
			t.Errorf("unexpected compact input: %s", body)
		}
		fmt.Fprintf(w, `{"id":"cmp_1","object":"response.compaction","created_at":1,"output":[{"type":"compaction","id":"item_1","encrypted_content":"test-encrypted"},{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}],"usage":{"input_tokens":7,"output_tokens":2,"total_tokens":9}}`, wantPreview)
	}))
	defer server.Close()
	channel := &model.Channel{Name: "axon-compact", Type: outbound.OutboundTypeOpenAIResponse, Enabled: true, Model: "compact-native", BaseUrls: []model.BaseUrl{{URL: server.URL + "/v1"}}, Keys: []model.ChannelKey{{Enabled: true, ChannelKey: "upstream-key"}}}
	if err := op.ChannelCreate(channel, ctx); err != nil {
		t.Fatal(err)
	}
	createSystemOneTestGroup(t, "axon-compact", channel.ID, "compact-native")
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest("POST", "/v1/responses/compact", strings.NewReader(`{"model":"axon-compact","input":[{"type":"message","role":"user","content":"hello"}]}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set("Authorization", "Bearer client-key")
	c.Request.Header.Set("User-Agent", "hermes-agent/0.4.0")
	if enabled {
		c.Set("redact_mode", "on")
	}
	HandleResponsesCompact(c)
	if enabled {
		if !strings.Contains(gjson.GetBytes(recorder.Body.Bytes(), "output.1").Raw, "hello") {
			t.Errorf("compact text not restored: %s", recorder.Body.String())
		}
		assertRedactedRelayLog(t, ctx, "axon-compact", "hello")
	}
	if called != 1 || recorder.Code != 200 || gjson.GetBytes(recorder.Body.Bytes(), "output.0.encrypted_content").String() != "test-encrypted" {
		t.Fatalf("compact failed: calls=%d status=%d body=%s", called, recorder.Code, recorder.Body.String())
	}
	logs, err := op.RelayLogList(ctx, nil, nil, nil, 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) == 0 || logs[0].RequestModelName != "axon-compact" || !logs[0].Success || logs[0].InputTokens != 7 || logs[0].OutputTokens != 2 || logs[0].ActualModelName != "compact-native" {
		t.Fatalf("compact metrics lost: %+v", logs)
	}
	if logs[0].RequestPreview != wantPreview {
		t.Fatalf("compact preview = %q, want %q", logs[0].RequestPreview, wantPreview)
	}
	if logs[0].RequestClientIcon != "hermes" {
		t.Fatalf("compact client icon = %q, want hermes", logs[0].RequestClientIcon)
	}
	assertNetworkDiagnostics(t, logs[0], false)
}
