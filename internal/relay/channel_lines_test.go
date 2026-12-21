package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/bestruirui/octopus/internal/transformer/inbound"
	"github.com/bestruirui/octopus/internal/transformer/outbound"
	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
)

func requestLine(t *testing.T, stream bool) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	body := fmt.Sprintf(`{"model":"alias","input":"hello","stream":%t}`, stream)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	Handler(inbound.InboundTypeOpenAIResponse, c)
	return rec
}

func TestChannelLinesFallbackAndSettings(t *testing.T) {
	var received atomic.Int32
	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Add(1)
		body, _ := io.ReadAll(r.Body)
		if r.Method != "POST" || r.URL.Path != "/backup/v1/responses" || r.Header.Get("Authorization") != "Bearer test" || !strings.Contains(string(body), "hello") {
			t.Errorf("incorrect backup request: %s %s", r.Method, r.URL.Path)
		}
		const response = `{"id":"resp_line","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}`
		if strings.Contains(string(body), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, `data: {"type":"response.output_text.delta","delta":"ok"}`+"\n\n"+`data: {"type":"response.completed","response":`+response+"}\n\n")
		} else {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, response)
		}
	}))
	defer backup.Close()
	badTLS := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("untrusted certificate accepted") }))
	defer badTLS.Close()
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	ch := setupResponsesReasoningRoute(t, closed.URL)
	urls := []model.BaseUrl{{URL: closed.URL + "/v1", Delay: 1_000}, {URL: badTLS.URL}, {URL: backup.URL + "/backup/v1"}}
	update := func(req model.ChannelUpdateRequest) *model.Channel {
		req.ID = ch.ID
		saved, err := op.ChannelUpdate(&req, t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return saved
	}
	off := update(model.ChannelUpdateRequest{BaseUrls: &urls})
	if off.URLFailover || off.GetBaseUrl() != urls[0].URL || requestLine(t, false).Code == 200 || received.Load() != 0 {
		t.Fatal("disabled channel left the primary")
	}
	on := update(model.ChannelUpdateRequest{URLFailover: new(true)})
	for _, stream := range []bool{true, false} {
		resp := requestLine(t, stream)
		if resp.Code != 200 || !strings.Contains(resp.Body.String(), "ok") || on.GetBaseUrl() != urls[2].URL {
			t.Fatalf("stream=%t: line=%d status=%d %s", stream, on.Lines.Current().Index, resp.Code, resp.Body)
		}
	}
	if received.Load() != 2 {
		t.Fatalf("submissions: %d", received.Load())
	}
	logs, err := op.RelayLogList(t.Context(), nil, nil, nil, 1, 2)
	if err != nil || len(logs) != 2 || logs[0].Network != nil || logs[1].Network == nil || len(logs[1].Attempts) != 1 {
		t.Fatalf("expected a non-streaming log followed by a streaming log: %d entries, %v", len(logs), err)
	}
	if h := logs[1].Attempts[0].HTTP; h == nil || h.LineIndex == nil || *h.LineIndex != 2 {
		t.Fatalf("expected the actual second backup, got %+v", h)
	}
	same := update(model.ChannelUpdateRequest{UpstreamKeepAlive: new(true)})
	list, _ := op.ChannelList(t.Context())
	if same.Lines != on.Lines || list[0].ActiveURLIndex != 2 || len(list[0].BaseUrls) != 3 {
		t.Fatal("unrelated edit or list lost failover state")
	}
	if _, err := op.ChannelUpdate(&model.ChannelUpdateRequest{ID: ch.ID, BaseUrls: new(urls[:1])}, t.Context()); err == nil {
		t.Fatal("accepted a missing backup")
	}
	if _, err := op.ChannelUpdate(&model.ChannelUpdateRequest{ID: ch.ID, KeysToAdd: []model.ChannelKeyAddRequest{{Enabled: true, ChannelKey: "extra"}}}, t.Context()); err == nil {
		t.Fatal("accepted multiple enabled keys")
	}
	disabled := update(model.ChannelUpdateRequest{URLFailover: new(false)})
	if disabled.Lines != nil || disabled.GetBaseUrl() != urls[0].URL || len(disabled.BaseUrls) != 3 || len(disabled.Keys) != 1 {
		t.Fatal("turning off did not restore primary or failed validation was not rolled back")
	}
	if update(model.ChannelUpdateRequest{URLFailover: new(true)}).GetBaseUrl() != urls[0].URL {
		t.Fatal("stale runtime state survived disabling")
	}
}

func TestChannelLinesLogSurvivesFailbackDuringRequest(t *testing.T) {
	const stream = `data: {"type":"response.output_text.delta","delta":"ok"}

data: {"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","output":[]}}

`
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, stream)
	}))
	defer primary.Close()
	ch := setupResponsesReasoningRoute(t, primary.URL)
	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The primary recovers before the backup even returns its headers.
		active, err := op.ChannelGet(ch.ID, r.Context())
		if err != nil {
			t.Error(err)
			return
		}
		now := time.Now()
		for i := 1; i <= 3; i++ {
			active.Lines.Probe(0, now.Add(time.Duration(i)*time.Minute), func() bool { return true })
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, stream)
	}))
	defer backup.Close()
	urls := append(ch.BaseUrls, model.BaseUrl{URL: backup.URL + "/v1"})
	active, err := op.ChannelUpdate(&model.ChannelUpdateRequest{ID: ch.ID, URLFailover: new(true), BaseUrls: &urls}, t.Context())
	if err != nil {
		t.Fatal(err)
	}
	active.Lines.Failed(active.Lines.Current(), time.Now())
	for range 2 {
		if rec := requestLine(t, true); rec.Code != http.StatusOK || active.Lines.Current().Index != 0 {
			t.Fatalf("expected recovery to primary, got %d: %s", rec.Code, rec.Body)
		}
	}
	logs, err := op.RelayLogList(t.Context(), nil, nil, nil, 1, 2)
	if err != nil || len(logs) != 2 {
		t.Fatalf("logs: %v, %v", logs, err)
	}
	for want, entry := range logs { // newest first: primary, then backup 1
		if len(entry.Attempts) != 1 || entry.Network == nil {
			t.Fatalf("missing network trace: %+v", entry)
		}
		if h := entry.Attempts[0].HTTP; h == nil || h.LineIndex == nil || *h.LineIndex != want {
			t.Fatalf("expected recorded line %d, got %+v", want, h)
		}
	}
}

func TestChannelLinesNeverSwitchOnResponseOrLostReply(t *testing.T) {
	var primaryCalls, standbyCalls atomic.Int32
	codes := []int{401, 403, 429, 500, 502, 503, 504, 0}
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(primaryCalls.Add(1)) - 1
		if i >= len(codes) || codes[i] == 0 {
			io.Copy(io.Discard, r.Body)
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(codes[i])
		io.WriteString(w, `{"error":{"message":"fixture"}}`)
	}))
	defer primary.Close()
	standby := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { standbyCalls.Add(1) }))
	defer standby.Close()
	ch := setupResponsesReasoningRoute(t, primary.URL)
	ch, err := op.ChannelUpdate(&model.ChannelUpdateRequest{ID: ch.ID, URLFailover: new(true), BaseUrls: &[]model.BaseUrl{{URL: primary.URL}, {URL: standby.URL}}}, t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for i, code := range codes {
		if code == 0 {
			group, err := op.GroupGetEnabledMap("alias", t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := op.GroupUpdate(&model.GroupUpdateRequest{ID: group.ID, RetryEnabled: new(true), MaxRetries: new(3)}, t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		requestLine(t, false)
		if ch.Lines.Current().Index != 0 || standbyCalls.Load() != 0 || int(primaryCalls.Load()) != i+1 {
			t.Fatalf("%d: primary=%d backup=%d", code, primaryCalls.Load(), standbyCalls.Load())
		}
	}
}

func TestChannelLinesTimeoutAndCancellation(t *testing.T) {
	var dials int
	_, err, failed := tryLine(t.Context(), "", time.Minute, func(ctx context.Context, _ string) (int, error) {
		trace := httptrace.ContextClientTrace(ctx)
		trace.GetConn("same-node")
		dials++
		if dials == 1 {
			return 0, errWSDialTimeout
		}
		trace.GotConn(httptrace.GotConnInfo{})
		return 200, nil
	})
	if err != nil || failed || dials != 2 {
		t.Fatal("the first pre-connect WS library deadline ended the line budget")
	}
	_, _, dnsFailed := tryLine(t.Context(), "", time.Minute, func(ctx context.Context, _ string) (int, error) {
		trace := httptrace.ContextClientTrace(ctx)
		trace.GetConn("unavailable.invalid")
		err := errors.New("lookup failed")
		trace.DNSDone(httptrace.DNSDoneInfo{Err: err})
		return 0, err
	})
	if !dnsFailed {
		t.Fatal("DNS failure should enable standby")
	}
	_, err, failed = tryLine(t.Context(), "", time.Millisecond, func(ctx context.Context, _ string) (int, error) {
		httptrace.ContextClientTrace(ctx).GetConn("host")
		<-ctx.Done()
		return 0, ctx.Err()
	})
	if !failed || !errors.Is(err, errLineTimeout) {
		t.Fatalf("connect timeout: failed=%t err=%v", failed, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, _, failed = tryLine(ctx, "", time.Minute, func(ctx context.Context, _ string) (int, error) {
		trace := httptrace.ContextClientTrace(ctx)
		trace.GetConn("host")
		cancel()
		trace.DNSDone(httptrace.DNSDoneInfo{Err: ctx.Err()})
		return 0, ctx.Err()
	})
	if failed {
		t.Fatal("client cancellation counted as a node outage")
	}
	_, err, failed = tryLine(t.Context(), "", time.Millisecond, func(ctx context.Context, _ string) (int, error) {
		b := responseBudget(ctx, 5*time.Millisecond, errFirstTokenTimeout, false)
		defer b.close()
		trace := httptrace.ContextClientTrace(b.ctx)
		trace.GetConn("host")
		trace.GotConn(httptrace.GotConnInfo{Reused: true})
		<-b.ctx.Done()
		return 0, context.Cause(b.ctx)
	})
	if failed || !errors.Is(err, errFirstTokenTimeout) || !errors.Is(err, errSubmitted) {
		t.Fatalf("post-connect timeout: failed=%t err=%v", failed, err)
	}
}

func TestChannelLinesFreshWebSocket(t *testing.T) {
	ctx := setupRelayTestDB(t)
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	var frames atomic.Int32
	standby := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		for turn := range 3 {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			frames.Add(1)
			if turn > 0 && !strings.Contains(string(data), `"previous_response_id":"resp_live"`) {
				t.Error("continuation lost its anchor")
			}
			if turn == 2 {
				return // lost reply on an established socket
			}
			for _, msg := range []string{
				`{"type":"response.created","response":{"id":"resp_live","object":"response","status":"in_progress","output":[]}}`,
				`{"type":"response.output_text.delta","delta":"ok"}`,
				`{"type":"response.completed","response":{"id":"resp_live","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}}`,
			} {
				if err := conn.Write(r.Context(), websocket.MessageText, []byte(msg)); err != nil {
					t.Error(err)
					return
				}
			}
		}
	}))
	defer standby.Close()
	ra, _ := newOpenAIResponsesPassthroughAttempt(&notifyStreamWriter{header: http.Header{}})
	ra.channel = &model.Channel{Name: "ws", Type: outbound.OutboundTypeOpenAIResponse, Enabled: true, URLFailover: true,
		BaseUrls: []model.BaseUrl{{URL: closed.URL + "/v1"}, {URL: standby.URL + "/v1"}},
		Keys:     []model.ChannelKey{{Enabled: true, ChannelKey: "test"}}}
	if err := op.ChannelCreate(ra.channel, ctx); err != nil {
		t.Fatal(err)
	}
	ra.usedKey = ra.channel.Keys[0]
	ra.wsSessionID = "session-one"
	status, err := ra.forwardViaWS(ctx)
	if err != nil || status != http.StatusOK || frames.Load() != 1 || ra.channel.Lines.Current().Index != 1 {
		t.Fatalf("WS: status %d, frames %d, index %d, err %v", status, frames.Load(), ra.channel.Lines.Current().Index, err)
	}
	for i := 1; i <= 3; i++ {
		ra.channel.Lines.Probe(0, time.Now().Add(time.Duration(i)*time.Minute), func() bool { return true })
	}
	continuation, _ := newOpenAIResponsesPassthroughAttempt(&notifyStreamWriter{header: http.Header{}})
	continuation.channel, continuation.usedKey = ra.channel, ra.usedKey
	continuation.internalRequest.PreviousResponseID = new("resp_live")
	continuation.wsPrevious = cloneWSConversationState(&wsConversationState{ChannelID: ra.channel.ID, ChannelKeyID: ra.usedKey.ID, WSBase: ra.wsBase, WSSessionID: ra.wsSessionID})
	status, err = continuation.forwardViaWS(ctx)
	if err != nil || status != 200 || frames.Load() != 2 || ra.channel.Lines.Current().Index != 0 {
		t.Fatalf("WS continuation left its node on failback: status=%d frames=%d err=%v", status, frames.Load(), err)
	}
	lost, _ := newOpenAIResponsesPassthroughAttempt(&notifyStreamWriter{header: http.Header{}})
	lost.channel, lost.usedKey, lost.wsPrevious = ra.channel, ra.usedKey, continuation.wsPrevious
	lost.internalRequest.PreviousResponseID = new("resp_live")
	_, err = lost.forwardViaWS(ctx)
	if !errors.Is(err, errSubmitted) || frames.Load() != 3 || ra.channel.Lines.Current().Index != 0 {
		t.Fatalf("lost WS reply must not be replayed: frames=%d err=%v", frames.Load(), err)
	}
}

func TestChannelLinesLostImageReplyDoesNotResubmit(t *testing.T) {
	ctx := setupRelayTestDB(t)
	var calls atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.Copy(io.Discard, r.Body)
		conn, _, _ := w.(http.Hijacker).Hijack()
		conn.Close()
	}))
	defer sink.Close()
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	group := &model.Group{Name: "photo", Mode: model.GroupModeFailover}
	if err := op.GroupCreate(group, ctx); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		ch := &model.Channel{Name: fmt.Sprintf("image-%d", i), Enabled: true, Type: outbound.OutboundTypeOpenAIChat,
			URLFailover: true, BaseUrls: []model.BaseUrl{{URL: dead.URL}, {URL: sink.URL + "/v1"}},
			Model: "image-native", Keys: []model.ChannelKey{{Enabled: true, ChannelKey: "test"}}}
		if err := op.ChannelCreate(ch, ctx); err != nil {
			t.Fatal(err)
		}
		if err := op.GroupItemAdd(&model.GroupItem{GroupID: group.ID, ChannelID: ch.ID, ModelName: ch.Model, Priority: i + 1, Weight: 1}, ctx); err != nil {
			t.Fatal(err)
		}
	}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest("POST", "/v1/images/generations", strings.NewReader(`{"model":"photo","prompt":"tree"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	ImagesHandler("/images/generations", c)
	if rec.Code < 400 || calls.Load() != 1 {
		t.Fatalf("image status=%d calls=%d", rec.Code, calls.Load())
	}
}

func TestChannelLinesProxyResponseIsNotAnOutage(t *testing.T) {
	var calls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Hostname() != "100.64.0.1" || r.Method != http.MethodPost {
			t.Errorf("unexpected proxy target: %s %s", r.Method, r.URL.Hostname())
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		io.WriteString(w, `{"error":{"message":"unavailable"}}`)
	}))
	defer proxy.Close()
	ch := setupResponsesReasoningRoute(t, "http://100.64.0.1:3425")
	urls := append(ch.BaseUrls, model.BaseUrl{URL: "https://standby.example/v1"})
	ch, err := op.ChannelUpdate(&model.ChannelUpdateRequest{ID: ch.ID, BaseUrls: &urls, URLFailover: new(true),
		ProxyMode: new(model.ProxyUsageModeCustom), ProxyURL: &proxy.URL}, t.Context())
	if err != nil {
		t.Fatal(err)
	}
	requestLine(t, false)
	if calls.Load() != 1 || ch.Lines.Current().Index != 0 {
		t.Fatalf("HTTP 502 changed route: count=%d line=%d", calls.Load(), ch.Lines.Current().Index)
	}
}
