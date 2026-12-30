package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bestruirui/octopus/internal/db"
	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/gin-gonic/gin"
)

func TestChannelSyncOutcomes(t *testing.T) {
	if err := db.InitDB("sqlite", filepath.Join(t.TempDir(), "sync.db"), false); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := op.InitCache(); err != nil {
		t.Fatal(err)
	}
	check := func(status, succeeded, failed int) {
		t.Helper()
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/channel/sync", nil)
		syncChannel(c)
		var body struct {
			Data map[string]int `json:"data"`
		}
		if w.Code != status || json.Unmarshal(w.Body.Bytes(), &body) != nil || (status == 200 && (len(body.Data) != 2 || body.Data["succeeded"] != succeeded || body.Data["failed"] != failed)) {
			t.Fatalf("want %d (%d/%d), got %d %s", status, succeeded, failed, w.Code, w.Body.String())
		}
	}
	check(200, 0, 0)
	var recoverUpstream atomic.Bool
	var conflict atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bad" && !recoverUpstream.Load() {
			if conflict.CompareAndSwap(0, -1) {
				recorder := httptest.NewRecorder()
				ctx, _ := gin.CreateTestContext(recorder)
				ctx.Request = httptest.NewRequest(http.MethodPost, "/api/v1/channel/sync", nil)
				syncChannel(ctx)
				conflict.Store(int32(recorder.Code))
			}
			w.WriteHeader(503)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"new"}]}`))
	}))
	defer s.Close()
	for i, path := range []string{"/bad", "/good"} {
		ch := &model.Channel{Name: path, AutoSync: true, Enabled: true, Model: "old", ModelListPath: path, BaseUrls: []model.BaseUrl{{URL: s.URL + "/v1"}}, Keys: []model.ChannelKey{{Enabled: true, ChannelKey: "fixture"}}}
		if err := op.ChannelCreate(ch, t.Context()); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			check(502, 0, 1)
			if conflict.Load() != http.StatusConflict {
				t.Fatalf("concurrent sync status=%d", conflict.Load())
			}
		}
	}
	check(200, 1, 1)
	recoverUpstream.Store(true)
	check(200, 2, 0)
}

func TestChannelFailoverRejectsExtraKeysAndBadURLs(t *testing.T) {
	if err := db.InitDB("sqlite", filepath.Join(t.TempDir(), "lines.db"), false); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := op.InitCache(); err != nil {
		t.Fatal(err)
	}
	ch := &model.Channel{Name: "ordinary", Enabled: true, Keys: []model.ChannelKey{{Enabled: true, ChannelKey: "test"}}}
	if err := op.ChannelCreate(ch, t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ action, fields string }{
		{"create", `"keys":[{"channel_key":"a"},{"channel_key":"b"}]`},
		{"create", `"keys":[{"channel_key":"a"}],"round_robin":true`},
		{"update", `"round_robin":true`},
		{"update", `"keys_to_add":[{"channel_key":"another"}]`},
		{"update", `"url_failover":true`},
		{"update", `"url_failover":true,"base_urls":[{"url":"https://EXAMPLE.com/"},{"url":"https://example.com:443"}]`},
		{"update", `"url_failover":true,"base_urls":[{"url":"https://a.example"},{"url":"http://b.example:70000"}]`},
	} {
		body := fmt.Sprintf(`{"id":%d,%s}`, ch.ID, tc.fields)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/channel/"+tc.action, strings.NewReader(body))
		if tc.action == "create" {
			createChannel(c)
		} else {
			updateChannel(c)
		}
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s %s: expected 400, got %d", tc.action, tc.fields, w.Code)
		}
	}
	var saved model.Channel
	if err := db.GetDB().Preload("Keys").First(&saved, ch.ID).Error; err != nil || saved.URLFailover || len(saved.Keys) != 1 || len(saved.BaseUrls) != 0 {
		t.Fatalf("invalid edits reached storage: %v", err)
	}
}

type channelURLTestResponse struct {
	Data struct {
		Success    bool   `json:"success"`
		DurationMS *int64 `json:"duration_ms"`
		Timeout    bool   `json:"timeout"`
		Reason     string `json:"reason"`
	} `json:"data"`
}

func runChannelURLTest(t *testing.T, ctx context.Context, body string) channelURLTestResponse {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/channel/test-url", strings.NewReader(body))
	c.Request.Header.Set("Authorization", "Bearer admin-fixture")
	c.Request.AddCookie(&http.Cookie{Name: "test", Value: "fixture"})
	testChannelURL(c)
	var result channelURLTestResponse
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || strings.Contains(w.Body.String(), "fixture") {
		t.Fatalf("unexpected test response: %d %s", w.Code, w.Body.String())
	}
	return result
}

func TestChannelURLMeasuresOnlySelectedAddress(t *testing.T) {
	// A local proxy answers the HEAD directly. No tailnet or model is contacted.
	const target = "http://100.64.0.17:3425/v1"
	for _, status := range []int{200, 302, 401, 405, 503} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var calls atomic.Int32
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) != 1 || r.Method != http.MethodHead || r.RequestURI != target || r.ContentLength > 0 {
					t.Errorf("unexpected probe: %s %s", r.Method, r.RequestURI)
				}
				for _, header := range []string{"Authorization", "Cookie", "X-Api-Key", "X-Test"} {
					if r.Header.Get(header) != "" {
						t.Errorf("unexpected header: %s", header)
					}
				}
				if status == http.StatusFound {
					w.Header().Set("Location", "/should-not-be-followed")
				}
				w.WriteHeader(status)
			}))
			defer proxy.Close()
			body := fmt.Sprintf(`{"url":%q,"proxy_mode":"custom","proxy_url":%q,"keys":[{"channel_key":"fixture"}],"custom_header":[{"header_key":"X-Test","header_value":"fixture"}]}`, target, proxy.URL)
			got := runChannelURLTest(t, t.Context(), body).Data
			if !got.Success || got.DurationMS == nil || *got.DurationMS < 0 || calls.Load() != 1 {
				t.Fatalf("expected one measured response, got %+v, calls=%d", got, calls.Load())
			}
		})
	}
}

func TestChannelURLRejectsInvalidTargetsAndTimesOut(t *testing.T) {
	local := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("direct probe reached a loopback address")
	}))
	defer local.Close()
	for _, addr := range []string{"bad", "http://", "ftp://example.com", "http://%zz", "http://fixture@example.com/v1", local.URL, "http://[::1]/", "http://169.254.169.254/"} {
		got := runChannelURLTest(t, t.Context(), fmt.Sprintf(`{"url":%q}`, addr)).Data
		if got.Success || got.DurationMS != nil || got.Timeout {
			t.Errorf("unexpected result for %q: %+v", addr, got)
		}
	}
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	got := runChannelURLTest(t, ctx, `{"url":"http://192.0.2.1/v1"}`).Data
	if !got.Timeout || got.Success || got.DurationMS != nil {
		t.Fatalf("expected timeout without delay, got %+v", got)
	}
}

func TestChannelURLPrivateOptIn(t *testing.T) {
	// The local proxy handles the whole request; no LAN address is dialed.
	const target = "http://10.10.10.2:3425/v1"
	var calls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodHead || r.RequestURI != target || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Errorf("unexpected request: %s %s", r.Method, r.RequestURI)
		}
		w.Header().Set("Location", "http://127.0.0.1/")
		w.WriteHeader(http.StatusFound)
	}))
	defer proxy.Close()
	for _, tc := range []struct {
		option string
		wantOK bool
	}{
		{"", false},
		{`,"allow_private_test":true`, true},
		{`,"allow_private_test":false`, false},
	} {
		body := fmt.Sprintf(`{"url":%q,"proxy_mode":"custom","proxy_url":%q%s}`, target, proxy.URL, tc.option)
		got := runChannelURLTest(t, t.Context(), body).Data
		if tc.wantOK {
			if !got.Success || got.DurationMS == nil || got.Reason != "" {
				t.Fatalf("opted-in address: %+v", got)
			}
		} else if got.Success || got.DurationMS != nil || got.Timeout || got.Reason != "private" {
			t.Fatalf("private test without opt-in: %+v", got)
		}
	}
	for _, target := range []string{"127.0.0.1", "[::1]", "[::ffff:127.0.0.1]", "0.0.0.0", "169.254.169.254", "100.100.100.200", "[fd00:ec2::254]", "[fd20:ce::254]", "[fe80::1]", "224.0.0.1"} {
		body := fmt.Sprintf(`{"url":"http://%s/v1","proxy_mode":"custom","proxy_url":%q,"allow_private_test":true}`, target, proxy.URL)
		if got := runChannelURLTest(t, t.Context(), body).Data; got.Success || got.DurationMS != nil || got.Reason != "blocked" {
			t.Fatalf("protected address %s: %+v", target, got)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("expected one authorized HEAD, got %d", calls.Load())
	}
}

func TestFetchModelUsesCustomModelListPath(t *testing.T) {
	const path = "/catalog/v1/models?kind=all&tag=a%2Bb&tag=c%2Fd"
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.RequestURI != path {
			t.Errorf("unexpected model list request: %s %s", request.Method, request.RequestURI)
		}
		if request.Header.Get("Authorization") != "Bearer fixture" || request.Header.Get("X-Tenant") != "catalog" {
			t.Error("missing channel credentials or custom header")
		}
		_, _ = response.Write([]byte(`{"data":[{"id":"chat"},{"id":"image","kind":"image"}]}`))
	}))
	defer server.Close()
	body := fmt.Sprintf(`{
		"type":0, "base_urls":[{"url":%q}], "model_list_path":"  %s  ", "endpoint_path":"/chat/completions",
		"keys":[{"enabled":true,"channel_key":"fixture"}], "match_regex":"^image$",
		"custom_header":[{"header_key":"X-Tenant","header_value":"catalog"}]
	}`, server.URL+"/gateway/v1", path)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/v1/channel/fetch-model", strings.NewReader(body))
	fetchModel(ctx)
	var result struct {
		Data []string `json:"data"`
	}
	if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &result) != nil || !slices.Equal(result.Data, []string{"image"}) {
		t.Fatalf("unexpected model list response: %d %s", recorder.Code, recorder.Body.String())
	}
}

func TestChannelRejectsInvalidModelListPath(t *testing.T) {
	for name, handler := range map[string]gin.HandlerFunc{"create": createChannel, "update": updateChannel, "fetch-model": fetchModel} {
		for _, path := range []string{"models", "https://other.example/v1/models", "//other.example", `/\other.example`, "/%2fother.example", "/models#part", "/models?q=%zz"} {
			body := fmt.Sprintf(`{"id":1,"model_list_path":%q}`, path)
			recorder := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(recorder)
			ctx.Request = httptest.NewRequest(http.MethodPost, "/api/v1/channel/"+name, strings.NewReader(body))
			handler(ctx)
			if recorder.Code != http.StatusBadRequest {
				t.Errorf("%s returned %d for %q, want 400", name, recorder.Code, path)
			}
		}
	}
}
