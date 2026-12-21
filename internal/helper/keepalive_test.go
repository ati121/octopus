package helper

import (
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bestruirui/octopus/internal/model"
)

func TestWarmUpstreams(t *testing.T) {
	var heads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(204)
			return
		}
		heads.Add(1)
		if r.Method != http.MethodHead || r.RequestURI != "/" || r.ContentLength > 0 || r.Header.Get("Authorization") != "" || r.Header.Get("X-Test") != "" || r.Header.Get("Cookie") != "" {
			t.Error("probe must be an anonymous HEAD / without channel data")
		}
		w.Header().Set("Location", "/do-not-follow")
		w.WriteHeader(http.StatusFound)
	}))
	defer server.Close()
	ctx := t.Context()
	ch := model.Channel{Enabled: true, BaseUrls: []model.BaseUrl{{URL: server.URL + "/v1"}}, Keys: []model.ChannelKey{{Enabled: true, ChannelKey: "fixture"}}, CustomHeader: []model.CustomHeader{{HeaderKey: "X-Test", HeaderValue: "private"}}}
	WarmUpstreams(ctx, []model.Channel{ch})
	ch.Enabled, ch.UpstreamKeepAlive = false, true
	WarmUpstreams(ctx, []model.Channel{ch})
	if heads.Load() != 0 {
		t.Fatal("probed disabled channel or default-off setting")
	}
	ch.Enabled = true
	other := ch
	other.BaseUrls = []model.BaseUrl{{URL: strings.Replace(server.URL, "://", "://user:private@", 1) + "/secret?key=private##"}}
	WarmUpstreams(ctx, []model.Channel{other, ch})
	WarmUpstreams(ctx, []model.Channel{ch})
	if heads.Load() != 1 {
		t.Fatalf("expected one probe, got %d", heads.Load())
	}
	client, err := ChannelHTTPClientWithContext(ctx, &ch)
	if err != nil {
		t.Fatal(err)
	}
	var reused atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(c httptrace.GotConnInfo) { reused.Store(c.Reused) }})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/v1/responses", nil)
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if !reused.Load() {
		t.Fatal("model call did not reuse the probe connection")
	}
	finish := TrackUpstream(client, server.URL+"/another-route", false)
	upstreamTarget{client, server.URL + "/"}.warm(ctx, time.Now().Add(time.Hour))
	finish()
	if heads.Load() != 1 {
		t.Fatal("probed during a request on another channel sharing this connection")
	}
	WarmUpstreams(ctx, nil)
	if len(upstreamPool.entries) > 0 {
		t.Fatal("stale routes retained after disabling keep-alive")
	}
	if upstreamOrigin("https://Example.com:443/v1") != "https://example.com/" || upstreamOrigin("http://[::1]:80/v1") != "http://[::1]/" {
		t.Fatal("explicit default ports must not duplicate probes")
	}
	for _, base := range []string{"", "/v1", "file:///tmp", "ftp://invalid", "http://:80", "https://%"} {
		if upstreamOrigin(base) != "" {
			t.Errorf("accepted invalid target %q", base)
		}
	}
}

func TestUpstreamActivityAndBackoff(t *testing.T) {
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 2 {
			w.WriteHeader(http.StatusTooManyRequests)
		} else {
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer s.Close()
	ctx := t.Context()
	defer WarmUpstreams(ctx, nil)
	k := upstreamTarget{s.Client(), s.URL + "/"}
	finish := TrackUpstream(k.client, s.URL+"/v1", true)
	k.warm(ctx, time.Now().Add(time.Hour))
	finish()
	now := time.Now()
	k.warm(ctx, now.Add(40*time.Second))
	if calls.Load() != 0 {
		t.Fatal("probe raced a busy or recently used connection")
	}
	for _, tc := range []struct{ after, want int }{{46, 1}, {100, 1}, {136, 2}, {315, 2}, {316, 3}, {361, 4}} {
		k.warm(ctx, now.Add(time.Duration(tc.after)*time.Second))
		if int(calls.Load()) != tc.want {
			t.Fatalf("at %ds: %d probes, want %d", tc.after, calls.Load(), tc.want)
		}
	}
}
