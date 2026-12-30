package relay

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/bestruirui/octopus/internal/transformer/outbound"
)

func TestVideoLogFallbackOnlyQueriesOriginalRoute(t *testing.T) {
	ctx := setupRelayTestDB(t)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/custom/videos/job.1" || r.Header.Get("Authorization") != "Bearer original" {
			t.Error("unexpected fallback request")
		}
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "90")
			w.WriteHeader(429)
			return
		}
		io.WriteString(w, `{"id":"job.1","status":"completed","created_at":1797792362,"completed_at":1797792660}`)
	}))
	defer server.Close()
	owner := model.APIKey{Name: "owner", APIKey: "caller", Enabled: true, SupportedModels: "movie"}
	if err := op.APIKeyCreate(&owner, ctx); err != nil {
		t.Fatal(err)
	}
	ch := model.Channel{Name: "video", Type: outbound.OutboundTypeOpenAIChat, Enabled: true,
		BaseUrls: []model.BaseUrl{{URL: server.URL}}, EndpointPath: "/custom/videos",
		Keys: []model.ChannelKey{{ChannelKey: "original", Enabled: true}}}
	if err := op.ChannelCreate(&ch, ctx); err != nil {
		t.Fatal(err)
	}
	route := newVideoRoute(&ch, ch.Keys[0], server.URL, "upstream")
	task := model.VideoTask{APIKeyID: owner.ID, RequestModel: "movie", UpstreamModel: route.model,
		ChannelID: ch.ID, ChannelKeyID: ch.Keys[0].ID, RouteHash: route.fingerprint()}
	if err := op.VideoTaskCreate(ctx, "job.1", &task); err != nil {
		t.Fatal(err)
	}
	tracker := videoLogTracker{jobs: make(map[videoLogKey]*videoLog)}
	entry := model.RelayLog{ID: op.RelayLogStart(model.RelayLog{}), UseTime: 1439}
	tracker.start(&videoSubmission{task: task, id: "job.1", data: []byte(`{"status":"queued"}`), response: &http.Response{}}, entry)
	key := videoLogKey{task.ID, owner.ID, "job.1"}
	tracker.observe(&task, key.id, videoObservation{status: "in_progress", progress: 32}, "")
	if len(tracker.due(time.Now().Add(5*time.Second))) != 0 || len(tracker.due(time.Now().Add(20*time.Second))) != 1 {
		t.Fatal("client activity did not defer fallback")
	}
	owner.ModelListMode = "deny"
	if err := op.APIKeyUpdate(&owner, ctx); err != nil {
		t.Fatal(err)
	}
	tracker.poll(key)
	if calls.Load() != 0 {
		t.Fatal("fallback ignored owner policy")
	}
	owner.ModelListMode = "allow"
	if err := op.APIKeyUpdate(&owner, ctx); err != nil {
		t.Fatal(err)
	}
	tracker.poll(key)
	// A client GET that started before the 429 can still arrive after it.
	tracker.observe(&task, key.id, videoObservation{status: "in_progress", progress: 33}, "")
	tracker.observe(&task, key.id, videoObservation{}, "20")
	if len(tracker.due(time.Now().Add(time.Minute))) != 0 || len(tracker.due(time.Now().Add(95*time.Second))) != 1 {
		t.Fatal("fallback ignored rate-limit delay")
	}
	tracker.poll(key)
	got, err := op.RelayLogGet(ctx, entry.ID)
	if err != nil || calls.Load() != 2 || len(tracker.jobs) != 0 || got.Processing || !got.Success || got.UseTime != 298000 || got.Video.SubmissionMs != 1439 {
		t.Fatalf("fallback did not complete the original log: %+v err=%v calls=%d", got, err, calls.Load())
	}
}

func TestVideoLogTerminalStates(t *testing.T) {
	for _, tc := range []struct {
		data string
		want string
	}{
		{`{"status":"completed"}`, "completed"},
		{`{"status":"cancelled"}`, "canceled"},
		{`{"status":"in_progress","expires_at":1}`, "expired"},
		{`{"status":"private-unknown-state","progress":100}`, "unconfirmed"},
		{`{"status":"in_progress","progress":100}`, "unconfirmed"},
	} {
		tracker := videoLogTracker{jobs: make(map[videoLogKey]*videoLog)}
		entry := model.RelayLog{ID: op.RelayLogStart(model.RelayLog{}), UseTime: 1234}
		tracker.start(&videoSubmission{data: []byte(tc.data), response: &http.Response{}}, entry)
		if tc.want == "unconfirmed" {
			if len(tracker.jobs) != 1 {
				t.Fatal("progress alone should not complete a video")
			}
			tracker.due(time.Now().Add(videoTrackLimit + time.Second))
		}
		got, err := op.RelayLogGet(t.Context(), entry.ID)
		if err != nil || got.Processing || got.Video.Status != tc.want || got.Success != (tc.want == "completed") || !got.Video.Estimated || got.UseTime < 1234 || len(tracker.jobs) != 0 {
			t.Errorf("%s: %+v, %v", tc.want, got, err)
		}
	}
}

func TestVideoDuration(t *testing.T) {
	for _, tc := range []struct {
		start, end int64
		want       int
		estimated  bool
	}{
		{1797792362, 1797792660, 298000, false},
		{1797792362345, 1797792660123, 297778, false},
		{0, 1797792660, 4000, true},
		{1797792660, 1797792362, 4000, true},
		{1797792362, 1797792660123, 4000, true},
	} {
		if got, est := videoDuration(tc.start, tc.end, 4000); got != tc.want || est != tc.estimated {
			t.Errorf("%d..%d: got %d, estimated=%t", tc.start, tc.end, got, est)
		}
	}
}
