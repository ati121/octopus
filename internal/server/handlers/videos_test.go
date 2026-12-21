package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bestruirui/octopus/internal/conf"
	"github.com/bestruirui/octopus/internal/db"
	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/bestruirui/octopus/internal/redact"
	"github.com/bestruirui/octopus/internal/relay/balancer"
	"github.com/bestruirui/octopus/internal/server/middleware"
	"github.com/bestruirui/octopus/internal/server/router"
	"github.com/bestruirui/octopus/internal/transformer/outbound"
	"github.com/bestruirui/octopus/internal/utils/iolimit"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/tidwall/gjson"
)

// RegisterAll consumes the registry. Reuse the engine for repeated test runs.
var videoEngine = sync.OnceValues(func() (*gin.Engine, error) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(middleware.Cors())
	return r, router.RegisterAll(r)
})

type videoFixture struct {
	engine       *gin.Engine
	dbPath       string
	owner, other model.APIKey
	channel      model.Channel
}

func (f *videoFixture) open(t *testing.T) {
	t.Helper()
	balancer.Reset()
	if err := db.InitDB("sqlite", f.dbPath, false); err != nil {
		t.Fatal(err)
	}
	if err := op.InitCache(); err != nil {
		t.Fatal(err)
	}
}

func setupVideos(t *testing.T, upstream http.HandlerFunc, kind outbound.OutboundType) *videoFixture {
	t.Helper()
	server := httptest.NewServer(upstream)
	t.Cleanup(server.Close)
	engine, err := videoEngine()
	if err != nil {
		t.Fatal(err)
	}
	f := &videoFixture{engine: engine, dbPath: filepath.Join(t.TempDir(), "video.db")}
	f.open(t)
	t.Cleanup(func() { balancer.Reset(); _ = db.Close() })
	ctx := t.Context()
	for name, k := range map[string]*model.APIKey{"owner": &f.owner, "other": &f.other} {
		*k = model.APIKey{Name: name, APIKey: "sk-" + conf.APP_NAME + "-video-test-" + name, Enabled: true, SupportedModels: "movie"}
		if err := op.APIKeyCreate(k, ctx); err != nil {
			t.Fatal(err)
		}
	}
	params := `{"quality":"high","note":"private-term"}`
	f.channel = model.Channel{Name: "video-test", Type: kind, Model: "video-native", Enabled: true, RoundRobin: true,
		BaseUrls: []model.BaseUrl{{URL: server.URL + "/v1"}}, ParamOverride: &params,
		CustomHeader: []model.CustomHeader{{HeaderKey: "OpenAI-Project", HeaderValue: "configured"}},
		Keys:         []model.ChannelKey{{Enabled: true, ChannelKey: "first"}, {Enabled: true, ChannelKey: "second"}},
	}
	if err := op.ChannelCreate(&f.channel, ctx); err != nil {
		t.Fatal(err)
	}
	g := model.Group{Name: "movie", Mode: model.GroupModeFailover}
	if err := op.GroupCreate(&g, ctx); err != nil {
		t.Fatal(err)
	}
	if err := op.GroupItemAdd(&model.GroupItem{GroupID: g.ID, ChannelID: f.channel.ID, ModelName: f.channel.Model, Priority: 1, Weight: 1}, ctx); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *videoFixture) request(t *testing.T, caller model.APIKey, method, path, body string, headers http.Header, want int) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if headers != nil {
		req.Header = headers.Clone()
	}
	if caller.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+caller.APIKey)
	}
	if body != "" && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("OpenAI-Project", "caller")
	req.Header.Set("Cookie", "test=client")
	rec := httptest.NewRecorder()
	f.engine.ServeHTTP(rec, req)
	if rec.Code != want {
		t.Fatalf("%s %s: got %d, want %d: %s", method, path, rec.Code, want, rec.Body.String())
	}
	return rec
}

const videoBody = `{"model":"movie","prompt":"sunset","seconds":8,"size":"1280x720","input_reference":["a.png","b.png"],"generate_audio":true,"seed":9007199254740993,"extra_body":{"ratio":"16:9"}}`

func videoLogEvent(t *testing.T, events <-chan model.RelayLog) model.RelayLog {
	t.Helper()
	select {
	case entry := <-events:
		return entry
	default:
		t.Fatal("missing video log event")
		return model.RelayLog{}
	}
}

func TestVideoFailoverBindsActualNode(t *testing.T) {
	var creates, queries atomic.Int32
	f := setupVideos(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/videos":
			creates.Add(1)
			w.WriteHeader(http.StatusAccepted)
			io.WriteString(w, `{"id":"backup-task","status":"queued"}`)
		case "GET /v1/videos/backup-task":
			queries.Add(1)
			io.WriteString(w, `{"id":"backup-task","status":"completed"}`)
		default:
			t.Error("unexpected video request")
		}
	}, outbound.OutboundTypeOpenAIChat)
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	ch, err := op.ChannelUpdate(&model.ChannelUpdateRequest{
		ID: f.channel.ID, URLFailover: new(true), BaseUrls: &[]model.BaseUrl{{URL: closed.URL}, f.channel.BaseUrls[0]},
		KeysToUpdate: []model.ChannelKeyUpdateRequest{{ID: f.channel.Keys[1].ID, Enabled: new(false)}},
	}, t.Context())
	if err != nil {
		t.Fatal(err)
	}
	f.request(t, f.owner, "POST", "/v1/videos", videoBody, nil, 202)
	if ch.Lines.Current().Index != 1 {
		t.Fatal("expected video submission to use standby")
	}
	for i := 1; i <= 3; i++ {
		ch.Lines.Probe(0, time.Now().Add(time.Duration(i)*time.Minute), func() bool { return true })
	}
	f.request(t, f.owner, "GET", "/v1/videos/backup-task", "", nil, 200)
	if ch.Lines.Current().Index != 0 || creates.Load() != 1 || queries.Load() != 1 {
		t.Fatal("task was lost or replayed on failback")
	}
}

func TestVideoLogFollowsGeneration(t *testing.T) {
	const path = "/v1/videos/private.video-1"
	var submissions, queries atomic.Int32
	f := setupVideos(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/videos":
			submissions.Add(1)
			w.WriteHeader(202)
			io.WriteString(w, `{"id":"private.video-1","status":"queued","created_at":1797792362}`)
		case "GET " + path:
			switch queries.Add(1) {
			case 1:
				w.WriteHeader(503)
			case 2:
				io.WriteString(w, `{"id":"wrong","status":"completed"}`)
			case 3:
				io.WriteString(w, `{"id":"private.video-1","status":"in_progress","progress":64}`)
			case 4:
				io.WriteString(w, `{"id":"private.video-1","status":"queued","progress":10}`)
			case 5:
				io.WriteString(w, `{"id":"private.video-1","status":"completed","completed_at":1797792660,"url":"https://example.invalid/signed"}`)
			default:
				io.WriteString(w, `{"id":"private.video-1","status":"in_progress"}`)
			}
		case "GET " + path + "/content":
			io.WriteString(w, "video")
		default:
			t.Error("unexpected upstream call")
		}
	}, outbound.OutboundTypeOpenAIChat)
	before := op.RelayLogInFlightLen()
	stats := op.StatsAPIKeyGet(f.owner.ID)
	events := op.RelayLogSubscribeWithContent(false)
	defer op.RelayLogUnsubscribe(events)
	f.request(t, f.owner, "POST", "/v1/videos", videoBody, nil, 202)
	start, queued := videoLogEvent(t, events), videoLogEvent(t, events)
	if !start.Processing || !queued.Processing || queued.Success || queued.ID != start.ID || queued.Video == nil || queued.Video.Status != "queued" || op.RelayLogInFlightLen() != before+1 {
		t.Fatalf("POST finalized too early: %+v", queued)
	}
	if err := op.RelayLogClear(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.request(t, f.other, "GET", path, "", nil, 404)
	for _, code := range []int{503, 502, 200, 200} {
		f.request(t, f.owner, "GET", path, "", nil, code)
	}
	progress := videoLogEvent(t, events)
	if !progress.Processing || progress.ID != queued.ID || progress.Video.Status != "in_progress" || progress.Video.Progress != 64 || len(events) != 0 {
		t.Fatalf("unexpected progress event: %+v", progress)
	}
	f.request(t, f.owner, "GET", path, "", nil, 200)
	done := videoLogEvent(t, events)
	if done.Processing || !done.Success || done.ID != queued.ID || done.Video.Status != "completed" || done.Video.Estimated || done.UseTime != 298000 || done.Video.SubmissionMs != queued.Video.SubmissionMs {
		t.Fatalf("unexpected completion: %+v", done)
	}
	f.request(t, f.owner, "GET", path, "", nil, 200)
	f.request(t, f.owner, "GET", path+"/content", "", nil, 200)
	if len(events) != 0 || submissions.Load() != 1 || op.RelayLogInFlightLen() != before || op.StatsAPIKeyGet(f.owner.ID).RequestSuccess != stats.RequestSuccess+1 {
		t.Fatal("query/download reopened the task or counted a second request")
	}
	detail, err := op.RelayLogGet(t.Context(), done.ID)
	if err != nil || detail.Processing || detail.UseTime != 298000 || len(detail.Attempts) != 1 || detail.RequestAPIKeyName != "owner" || detail.ChannelId != f.channel.ID || detail.Video.Status != "completed" {
		t.Fatalf("unexpected log detail: %+v %v", detail, err)
	}
	data, _ := json.Marshal(detail)
	for _, secret := range []string{"private.video-1", "sunset", "signed", "a.png"} {
		if bytes.Contains(data, []byte(secret)) {
			t.Fatalf("log contains private field %q", secret)
		}
	}
}

func TestVideoLogSeparatesOwnersAndStopsOnFailureOrDelete(t *testing.T) {
	f := setupVideos(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "POST":
			io.WriteString(w, `{"id":"shared","status":"queued"}`)
		case "GET":
			io.WriteString(w, `{"id":"shared","status":"failed","error":{"message":"private prompt"}}`)
		case "DELETE":
			w.WriteHeader(204)
		}
	}, outbound.OutboundTypeOpenAIResponse)
	events := op.RelayLogSubscribe()
	defer op.RelayLogUnsubscribe(events)
	for _, caller := range []model.APIKey{f.owner, f.other} {
		f.request(t, caller, "POST", "/v1/videos", videoBody, nil, 200)
	}
	videoLogEvent(t, events)
	first := videoLogEvent(t, events)
	videoLogEvent(t, events)
	second := videoLogEvent(t, events)
	f.request(t, f.other, "GET", "/v1/videos/shared", "", nil, 200)
	f.request(t, f.owner, "DELETE", "/v1/videos/shared", "", nil, 204)
	failed, deleted := videoLogEvent(t, events), videoLogEvent(t, events)
	if first.ID == second.ID || second.ID != failed.ID || first.ID != deleted.ID || failed.Video.Status != "failed" || deleted.Video.Status != "deleted" {
		t.Fatalf("wrong video binding: %+v %+v", failed, deleted)
	}
	for _, entry := range []model.RelayLog{failed, deleted} {
		if entry.Processing || entry.Success || entry.Error == "" || strings.Contains(entry.Error+entry.ResponseContent, "private prompt") {
			t.Fatalf("invalid failed log: %+v", entry)
		}
	}
}

func TestVideoLifecycle(t *testing.T) {
	const path = "/v1/videos/video_123"
	const content = path + "/content"
	var calls atomic.Int32
	var account atomic.Value
	expires := time.Now().Add(time.Hour).Unix()
	f := setupVideos(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		auth := r.Header.Get("Authorization")
		if auth != "Bearer first" && auth != "Bearer second" || r.Header.Get("OpenAI-Project") != "configured" || r.Header.Get("Cookie") != "" {
			t.Error("incorrect upstream identity")
		}
		if r.Method != "POST" && account.Load() != auth {
			t.Error("task switched upstream accounts")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/videos":
			account.Store(auth)
			b, _ := io.ReadAll(r.Body)
			for k, want := range map[string]string{
				"model": `"video-native"`, "prompt": `"sunset"`, "seconds": `8`, "size": `"1280x720"`,
				"quality": `"high"`, "generate_audio": `true`, "extra_body.ratio": `"16:9"`,
				"input_reference": `["a.png","b.png"]`, "seed": `9007199254740993`,
			} {
				if got := gjson.GetBytes(b, k).Raw; got != want {
					t.Errorf("%s=%s, want %s", k, got, want)
				}
			}
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(202)
			io.WriteString(w, `{"id":"video_123","status":"queued","provider_extra":42}`)
		case "GET " + path:
			fmt.Fprintf(w, `{"id":"video_123","status":"completed","expires_at":%d}`, expires)
		case "HEAD " + content:
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Length", "10")
			w.Header().Set("Accept-Ranges", "bytes")
		case "GET " + content:
			if r.URL.RawQuery != "variant=video" || r.Header.Get("If-Range") != `"v1"` {
				t.Error("lost variant or condition")
			}
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("ETag", `"v1"`)
			w.Header().Set("Content-Disposition", `attachment; filename=movie.mp4`)
			http.ServeContent(w, r, "movie.mp4", time.Time{}, strings.NewReader("0123456789"))
		case "DELETE " + path:
			io.WriteString(w, `{"id":"video_123","deleted":true}`)
		default:
			t.Errorf("unexpected upstream request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}, outbound.OutboundTypeOpenAIResponse)
	for _, route := range [][2]string{{"POST", "/v1/videos"}, {"GET", path}, {"DELETE", path}, {"HEAD", content}, {"GET", content}} {
		f.request(t, model.APIKey{}, route[0], route[1], "", nil, 401)
	}
	rec := f.request(t, f.owner, "POST", "/v1/videos", videoBody, nil, 202)
	if rec.Header().Get("Retry-After") != "3" || gjson.Get(rec.Body.String(), "provider_extra").Int() != 42 {
		t.Fatal("create metadata lost")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	f.open(t)
	ctx := t.Context()
	for _, route := range [][2]string{{"GET", path}, {"DELETE", path}, {"GET", content}, {"HEAD", content}} {
		f.request(t, f.other, route[0], route[1], "", nil, 404)
	}
	f.owner.ModelListMode = "deny"
	if err := op.APIKeyUpdate(&f.owner, ctx); err != nil {
		t.Fatal(err)
	}
	f.request(t, f.owner, "GET", path, "", nil, 404)
	f.request(t, f.owner, "GET", content, "", nil, 404)
	f.request(t, f.owner, "POST", "/v1/videos", videoBody, nil, 400)
	if calls.Load() != 1 {
		t.Fatal("unauthorized operation reached upstream")
	}
	f.owner.ModelListMode = "allow"
	if err := op.APIKeyUpdate(&f.owner, ctx); err != nil {
		t.Fatal(err)
	}
	alt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("task moved to faster address")
		w.WriteHeader(500)
	}))
	defer alt.Close()
	bases := []model.BaseUrl{{URL: alt.URL}, {URL: f.channel.BaseUrls[0].URL, Delay: 100}}
	if _, err := op.ChannelUpdate(&model.ChannelUpdateRequest{ID: f.channel.ID, BaseUrls: &bases}, ctx); err != nil {
		t.Fatal(err)
	}
	rec = f.request(t, f.owner, "GET", path, "", nil, 200)
	task, err := op.VideoTaskGet(ctx, f.owner.ID, "video_123")
	if err != nil || task == nil || task.ExpiresAt != expires || task.ChannelKeyID == 0 || task.TaskIDHash == "video_123" || gjson.Get(rec.Body.String(), "status").String() != "completed" {
		t.Fatalf("invalid persisted task: %v", err)
	}
	const origin = "https://video.example"
	if err := op.SettingSetString(model.SettingKeyCORSAllowOrigins, origin); err != nil {
		t.Fatal(err)
	}
	preflight := http.Header{"Origin": {origin}, "Access-Control-Request-Method": {"HEAD"}, "Access-Control-Request-Headers": {"Authorization, Range, If-Range"}}
	rec = f.request(t, model.APIKey{}, "OPTIONS", content, "", preflight, 204)
	allowed := strings.ToLower(rec.Header().Get("Access-Control-Allow-Headers"))
	if !strings.Contains(rec.Header().Get("Access-Control-Allow-Methods"), "HEAD") || !strings.Contains(allowed, "authorization") || !strings.Contains(allowed, "if-range") {
		t.Errorf("incomplete CORS preflight: %s", allowed)
	}
	rec = f.request(t, f.owner, "HEAD", content, "", http.Header{"Origin": {origin}}, 200)
	if !strings.Contains(rec.Header().Get("Access-Control-Expose-Headers"), "Content-Range") {
		t.Error("range headers not exposed")
	}
	if rec.Body.Len() != 0 || rec.Header().Get("Content-Length") != "10" || rec.Header().Get("Accept-Ranges") != "bytes" {
		t.Fatal("invalid HEAD")
	}
	h := http.Header{"Range": {"bytes=2-4"}, "If-Range": {`"v1"`}}
	rec = f.request(t, f.owner, "GET", content+"?variant=video&ignored=1", "", h, 206)
	if rec.Body.String() != "234" || rec.Header().Get("Content-Range") != "bytes 2-4/10" || rec.Header().Get("Content-Type") != "video/mp4" || rec.Header().Get("Content-Disposition") == "" {
		t.Fatal("invalid partial response")
	}
	h.Set("Range", "bytes=42-")
	rec = f.request(t, f.owner, "GET", content+"?variant=video", "", h, 416)
	if rec.Header().Get("Content-Range") != "bytes */10" {
		t.Fatal("missing unsatisfied range")
	}
	f.request(t, f.owner, "DELETE", path, "", nil, 200)
	f.request(t, f.owner, "GET", path, "", nil, 404)
	if calls.Load() != 6 {
		t.Fatalf("got %d requests", calls.Load())
	}
}

func TestVideoRequestZstd(t *testing.T) {
	var calls atomic.Int32
	prompt := strings.Repeat("ocean waves ", 4096)
	f := setupVideos(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Content-Encoding") != "zstd" || r.ContentLength >= int64(len(prompt)) {
			t.Error("expected compressed video JSON")
		}
		decoder, err := zstd.NewReader(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		defer decoder.Close()
		body, err := io.ReadAll(decoder)
		if err != nil || gjson.GetBytes(body, "prompt").String() != prompt || gjson.GetBytes(body, "quality").String() != "high" {
			t.Errorf("invalid video payload: %v", err)
		}
		io.WriteString(w, `{"id":"video_zstd","status":"completed"}`)
	}, outbound.OutboundTypeOpenAIChat)
	if _, err := op.ChannelUpdate(&model.ChannelUpdateRequest{ID: f.channel.ID, RequestZstd: new(true)}, t.Context()); err != nil {
		t.Fatal(err)
	}
	f.request(t, f.owner, "POST", "/v1/videos", strings.Replace(videoBody, "sunset", prompt, 1), nil, 200)
	if calls.Load() != 1 {
		t.Fatal("expected a single video submission")
	}
	logs, err := op.RelayLogList(t.Context(), nil, nil, nil, 1, 1)
	if err != nil || len(logs) != 1 || len(logs[0].Attempts) != 1 {
		t.Fatalf("expected a single logged submission: %v", err)
	}
	if entry := logs[0]; entry.Video == nil || entry.Video.Status != "completed" || entry.Network != nil || entry.Attempts[0].HTTP != nil {
		t.Fatalf("expected video status without chat network diagnostics: %+v", entry)
	}
}

func TestVideoMultipartRedaction(t *testing.T) {
	var calls atomic.Int32
	images := [][]byte{bytes.Repeat([]byte{0x89, 0x50, 0x00, 0xff}, 10000), []byte("private-term\x00\xff")}
	f := setupVideos(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Content-Encoding") != "" {
			t.Error("multipart request was encoded")
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Error(err)
			return
		}
		defer r.MultipartForm.RemoveAll()
		if r.FormValue("model") != "video-native" || r.FormValue("quality") != "high" || r.FormValue("seconds") != "12" || strings.Join(r.MultipartForm.Value["tag"], ",") != "a,b" {
			t.Error("multipart parameters lost")
		}
		for _, field := range []string{"prompt", "note"} {
			if v := r.FormValue(field); !redact.HasPlaceholder(v) || strings.Contains(v, "private-term") {
				t.Errorf("unmasked %s", field)
			}
		}
		files := r.MultipartForm.File["input_reference"]
		if len(files) != len(images) {
			t.Errorf("got %d files", len(files))
			return
		}
		for i, file := range files {
			stream, err := file.Open()
			if err != nil {
				t.Error(err)
				return
			}
			data, err := io.ReadAll(stream)
			stream.Close()
			if err != nil || !bytes.Equal(data, images[i]) || file.Filename != fmt.Sprintf("%d.png", i) {
				t.Errorf("reference %d changed", i)
			}
		}
		json.NewEncoder(w).Encode(map[string]string{"id": "video_form", "prompt": r.FormValue("prompt"), "url": "https://example.invalid/private-url"})
	}, outbound.OutboundTypeOpenAIChat)
	if _, err := op.ChannelUpdate(&model.ChannelUpdateRequest{ID: f.channel.ID, RequestZstd: new(true)}, t.Context()); err != nil {
		t.Fatal(err)
	}
	f.owner.RedactMode = "on"
	if err := op.APIKeyUpdate(&f.owner, t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := op.SettingSetString(model.SettingKeyRedactWords, `["private-term"]`); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	mw := multipart.NewWriter(&b)
	for _, kv := range [][2]string{{"model", "movie"}, {"prompt", "film private-term"}, {"tag", "a"}, {"seconds", "12"}, {"tag", "b"}, {"quality", "low"}} {
		if err := mw.WriteField(kv[0], kv[1]); err != nil {
			t.Fatal(err)
		}
	}
	for i, img := range images {
		file, err := mw.CreateFormFile("input_reference", fmt.Sprintf("%d.png", i))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write(img); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	h := http.Header{"Content-Type": {mw.FormDataContentType()}}
	rec := f.request(t, f.owner, "POST", "/v1/videos", b.String(), h, 200)
	if gjson.Get(rec.Body.String(), "prompt").String() != "film private-term" {
		t.Fatal("creation response not restored")
	}
	logs, err := op.RelayLogListWithFilter(t.Context(), op.RelayLogListFilter{Limit: 1, IncludeContent: true})
	if err != nil || len(logs.Logs) != 1 {
		t.Fatalf("missing relay log: %v", err)
	}
	entry := logs.Logs[0]
	logged := entry.RequestContent + entry.RequestPreview + entry.ResponseContent
	if entry.Redaction == nil || entry.Redaction.RestoredCount != 1 || strings.Contains(logged, "private-term") || strings.Contains(logged, "private-url") || strings.Contains(logged, "input_reference") {
		t.Fatal("unsafe video log or missing redaction stats")
	}
	if err := op.SettingSetString(model.SettingKeyRedactActions, `{"TERM":"block"}`); err != nil {
		t.Fatal(err)
	}
	f.request(t, f.owner, "POST", "/v1/videos", b.String(), h, 400)
	f.request(t, f.owner, "POST", "/v1/videos", videoBody, nil, 400) // only the override contains the blocked word
	if calls.Load() != 1 {
		t.Fatal("blocked video reached upstream")
	}
}

func TestVideoStreamingAndCancellation(t *testing.T) {
	cancelled := make(chan struct{})
	f := setupVideos(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			io.WriteString(w, `{"id":"streaming"}`)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		io.WriteString(w, "first bytes")
		w.(http.Flusher).Flush()
		// The client must receive the first chunk before the video ends.
		select {
		case <-r.Context().Done():
			close(cancelled)
		case <-time.After(10 * time.Second):
			t.Error("download was not cancelled")
		}
	}, outbound.OutboundTypeOpenAIChat)
	f.request(t, f.owner, "POST", "/v1/videos", videoBody, nil, 200)
	res := f.download(t, "streaming")
	buf := make([]byte, len("first bytes"))
	_, err := io.ReadFull(res.Body, buf)
	res.Body.Close()
	if err != nil || string(buf) != "first bytes" || res.StatusCode != 200 {
		t.Fatalf("missing first bytes: %d %v", res.StatusCode, err)
	}
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream still sending after client disconnect")
	}
}

func TestVideoInterruptedDownload(t *testing.T) {
	f := setupVideos(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			io.WriteString(w, `{"id":"interrupted"}`)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		io.WriteString(w, "partial")
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler) // end an upstream chunked response without the final chunk
	}, outbound.OutboundTypeOpenAIChat)
	f.request(t, f.owner, "POST", "/v1/videos", videoBody, nil, 200)
	res := f.download(t, "interrupted")
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if string(data) != "partial" || err != io.ErrUnexpectedEOF {
		t.Fatalf("truncated download: data=%q err=%v", data, err)
	}
}

func (f *videoFixture) download(t *testing.T, id string) *http.Response {
	t.Helper()
	server := httptest.NewServer(f.engine)
	t.Cleanup(server.Close)
	client := server.Client()
	client.Timeout = 5 * time.Second
	req, err := http.NewRequestWithContext(t.Context(), "GET", server.URL+"/v1/videos/"+id+"/content", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+f.owner.APIKey)
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestVideoCreateTimeout(t *testing.T) {
	var calls atomic.Int32
	f := setupVideos(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
			t.Error("video submission did not time out")
		}
	}, outbound.OutboundTypeOpenAIChat)
	if err := op.SettingSetInt(model.SettingKeyRelayRequestTimeout, 1); err != nil {
		t.Fatal(err)
	}
	f.request(t, f.owner, "POST", "/v1/videos", videoBody, nil, 502)
	if calls.Load() != 1 {
		t.Fatal("timed out video submission was replayed")
	}
}

func TestVideoAccountBinding(t *testing.T) {
	var calls atomic.Int32
	f := setupVideos(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.WriteString(w, `{"id":"same_id","status":"queued"}`)
	}, outbound.OutboundTypeOpenAIChat)
	ctx := t.Context()
	f.request(t, f.owner, "POST", "/v1/videos", videoBody, nil, 200)
	orig, err := op.VideoTaskGet(ctx, f.owner.ID, "same_id")
	if err != nil || orig == nil {
		t.Fatalf("missing binding: %v", err)
	}
	f.request(t, f.owner, "POST", "/v1/videos", videoBody, nil, 500)
	f.request(t, f.other, "POST", "/v1/videos", videoBody, nil, 200)
	stored, err := op.VideoTaskGet(ctx, f.owner.ID, "same_id")
	if err != nil || stored == nil || stored.ID != orig.ID || stored.RouteHash != orig.RouteHash {
		t.Fatal("original binding replaced")
	}
	update := func(req model.ChannelUpdateRequest) {
		t.Helper()
		req.ID = f.channel.ID
		if _, err := op.ChannelUpdate(&req, ctx); err != nil {
			t.Fatal(err)
		}
	}
	off, on := false, true
	update(model.ChannelUpdateRequest{Enabled: &off})
	f.request(t, f.owner, "GET", "/v1/videos/same_id", "", nil, 503)
	update(model.ChannelUpdateRequest{Enabled: &on, KeysToUpdate: []model.ChannelKeyUpdateRequest{{ID: orig.ChannelKeyID, Enabled: &off}}})
	f.request(t, f.owner, "DELETE", "/v1/videos/same_id", "", nil, 503)
	changed := "replacement"
	update(model.ChannelUpdateRequest{KeysToUpdate: []model.ChannelKeyUpdateRequest{{ID: orig.ChannelKeyID, Enabled: &on, ChannelKey: &changed}}})
	f.request(t, f.owner, "GET", "/v1/videos/same_id/content", "", nil, 503)
	if calls.Load() != 3 {
		t.Fatalf("unexpected re-submission or account switch: %d calls", calls.Load())
	}
	if err := op.VideoTaskSetExpiry(ctx, orig.ID, time.Now().Unix()-1); err != nil {
		t.Fatal(err)
	}
	f.request(t, f.owner, "GET", "/v1/videos/same_id", "", nil, 404)
	if err := op.VideoTaskCleanup(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	var remaining []model.VideoTask
	if err := db.GetDB().Find(&remaining).Error; err != nil || len(remaining) != 1 || remaining[0].APIKeyID != f.other.ID {
		t.Fatalf("incorrect expiry cleanup: %v", err)
	}
	if err := op.APIKeyDelete(f.other.ID, ctx); err != nil {
		t.Fatal(err)
	}
	if err := op.VideoTaskCleanup(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := db.GetDB().Find(&remaining).Error; err != nil || len(remaining) != 0 {
		t.Fatalf("orphan binding survived cleanup: %v", err)
	}
}

func TestVideoManagedAvailability(t *testing.T) {
	const path = "/v1/videos/managed"
	var calls atomic.Int32
	f := setupVideos(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.WriteString(w, `{"id":"managed"}`)
	}, outbound.OutboundTypeOpenAIResponse)
	ctx := t.Context()
	site := model.Site{Name: "video-site", Platform: model.SitePlatformNewAPI, BaseURL: "https://example.invalid", Enabled: true}
	if err := op.SiteCreate(&site, ctx); err != nil {
		t.Fatal(err)
	}
	account := model.SiteAccount{SiteID: site.ID, Name: "video", CredentialType: model.SiteCredentialTypeAccessToken, AccessToken: "fixture", Enabled: true}
	if err := op.SiteAccountCreate(&account, ctx); err != nil {
		t.Fatal(err)
	}
	binding := model.SiteChannelBinding{SiteID: site.ID, SiteAccountID: account.ID, GroupKey: model.SiteDefaultGroupKey, ChannelID: f.channel.ID}
	if err := db.GetDB().WithContext(ctx).Create(&binding).Error; err != nil {
		t.Fatal(err)
	}
	f.request(t, f.owner, "POST", "/v1/videos", videoBody, nil, 200)
	checkDisabled := func() {
		t.Helper()
		f.request(t, f.owner, "POST", "/v1/videos", videoBody, nil, 503)
		f.request(t, f.owner, "GET", path, "", nil, 503)
		f.request(t, f.owner, "DELETE", path, "", nil, 503)
		f.request(t, f.owner, "GET", path+"/content", "", nil, 503)
		f.request(t, f.owner, "HEAD", path+"/content", "", nil, 503)
		if calls.Load() != 1 {
			t.Fatal("disabled site or account reached upstream")
		}
	}
	if err := op.SiteAccountEnabled(account.ID, false, ctx); err != nil {
		t.Fatal(err)
	}
	checkDisabled()
	if err := op.SiteEnabled(site.ID, false, ctx); err != nil {
		t.Fatal(err)
	}
	if err := op.SiteAccountEnabled(account.ID, true, ctx); err != nil {
		t.Fatal(err)
	}
	checkDisabled()
	if err := op.SiteEnabled(site.ID, true, ctx); err != nil {
		t.Fatal(err)
	}
	f.request(t, f.owner, "GET", path, "", nil, 200)
}

func TestVideoCustomEndpoint(t *testing.T) {
	t.Run("unversioned", func(t *testing.T) { testVideoEndpoint(t, "/gateway/", "/v2/movies", "/gateway/v2/movies") })
	t.Run("versioned", func(t *testing.T) { testVideoEndpoint(t, "/v1", "/movies", "/v1/movies") })
}

func testVideoEndpoint(t *testing.T, basePath, endpoint, collection string) {
	const path = "/v1/videos/custom_id"
	const input = `{"model":"movie","content":[{"type":"text","text":"dawn"},{"type":"image_url","image_url":{"url":"https://example.invalid/a.png"}}],"seconds":"8"}`
	f := setupVideos(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST " + collection:
			data, err := io.ReadAll(r.Body)
			content := gjson.GetBytes(data, "content")
			if err != nil || !reflect.DeepEqual(content.Value(), gjson.Get(input, "content").Value()) || gjson.GetBytes(data, "seconds").Raw != `"8"` {
				t.Errorf("structured content or string duration changed: %s", data)
			}
			io.WriteString(w, `{"id":"custom_id","status":"queued"}`)
		case "GET " + collection + "/custom_id":
			io.WriteString(w, `{"id":"custom_id","status":"completed"}`)
		case "HEAD " + collection + "/custom_id/content":
			w.Header().Set("Content-Length", "50")
		case "GET " + collection + "/custom_id/content":
			if r.URL.Query().Get("variant") != "thumbnail" || r.Header.Get("If-None-Match") != `"v1"` {
				t.Error("lost thumbnail request or condition")
			}
			w.Header().Set("ETag", `"v1"`)
			w.WriteHeader(http.StatusNotModified)
		case "DELETE " + collection + "/custom_id":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected upstream path: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}, outbound.OutboundTypeOpenAIChat)
	ctx := t.Context()
	bases := []model.BaseUrl{{URL: strings.TrimSuffix(f.channel.GetBaseUrl(), "/v1") + basePath}}
	setPath := func(endpoint string) {
		t.Helper()
		if _, err := op.ChannelUpdate(&model.ChannelUpdateRequest{ID: f.channel.ID, BaseUrls: &bases, EndpointPath: &endpoint}, ctx); err != nil {
			t.Fatal(err)
		}
	}
	setPath(endpoint)
	f.request(t, f.owner, "POST", "/v1/videos", input, nil, 200)
	setPath("/changed")
	f.request(t, f.owner, "GET", path, "", nil, 503)
	setPath(endpoint)
	group, err := op.GroupGetEnabledMap("movie", ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := op.GroupDel(group.ID, ctx); err != nil {
		t.Fatal(err)
	}
	f.request(t, f.owner, "GET", path, "", nil, 200)
	f.request(t, f.owner, "HEAD", path+"/content", "", nil, 200)
	rec := f.request(t, f.owner, "GET", path+"/content?variant=thumbnail", "", http.Header{"If-None-Match": {`"v1"`}}, 304)
	if rec.Body.Len() != 0 || rec.Header().Get("ETag") != `"v1"` {
		t.Error("invalid conditional response")
	}
	f.request(t, f.owner, "DELETE", path, "", nil, 204)
}

func TestVideoSizeLimits(t *testing.T) {
	t.Setenv(iolimit.EnvRequestBodyMaxMB, "1")
	t.Setenv(iolimit.EnvMetadataResponseMaxMB, "1")
	large := strings.Repeat("x", 1<<20+1)
	var creates atomic.Int32
	f := setupVideos(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST":
			creates.Add(1)
			io.WriteString(w, `{"id":"large"}`)
		case strings.HasSuffix(r.URL.Path, "/content"):
			w.Header().Set("Content-Type", "video/mp4")
			io.WriteString(w, large)
		default:
			fmt.Fprintf(w, `{"id":"large","extra":%q}`, large)
		}
	}, outbound.OutboundTypeOpenAIResponse)
	f.request(t, f.owner, "POST", "/v1/videos", large, nil, 413)
	f.request(t, f.owner, "POST", "/v1/videos", videoBody, nil, 200)
	f.request(t, f.owner, "GET", "/v1/videos/large", "", nil, 502)
	rec := f.request(t, f.owner, "GET", "/v1/videos/large/content", "", nil, 200)
	if creates.Load() != 1 || rec.Body.String() != large {
		t.Fatal("wrong size limit for upload or video content")
	}
}

func TestVideoDownloadIdleTimeout(t *testing.T) {
	f := setupVideos(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			io.WriteString(w, `{"id":"slow"}`)
			return
		}
		if r.Method == "HEAD" {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
				t.Error("upstream with no headers did not time out")
			}
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		ticker := time.NewTicker(300 * time.Millisecond)
		defer ticker.Stop()
		for i := 0; i < 5; i++ {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				io.WriteString(w, "chunk")
				w.(http.Flusher).Flush()
			}
		}
	}, outbound.OutboundTypeOpenAIChat)
	if err := op.SettingSetInt(model.SettingKeyRelayRequestTimeout, 1); err != nil {
		t.Fatal(err)
	}
	f.request(t, f.owner, "POST", "/v1/videos", videoBody, nil, 200)
	rec := f.request(t, f.owner, "GET", "/v1/videos/slow/content", "", nil, 200)
	if rec.Body.String() != strings.Repeat("chunk", 5) {
		t.Fatal("active download was cut short")
	}
	f.request(t, f.owner, "HEAD", "/v1/videos/slow/content", "", nil, 502)
}

func TestVideoDeleteConfirmation(t *testing.T) {
	var deletes atomic.Int32
	f := setupVideos(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			io.WriteString(w, `{"id":"job"}`)
			return
		}
		if r.Method == "GET" {
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(409)
			io.WriteString(w, `{"error":{"code":"not_ready"}}`)
			return
		}
		switch deletes.Add(1) {
		case 1:
			io.WriteString(w, `{"id":"other","deleted":true}`)
		case 2:
			io.WriteString(w, `{"deleted":false}`)
		case 3:
			w.WriteHeader(204)
		default:
			t.Error("deleted task reached upstream")
		}
	}, outbound.OutboundTypeOpenAIResponse)
	f.request(t, f.owner, "POST", "/v1/videos", videoBody, nil, 200)
	rec := f.request(t, f.owner, "GET", "/v1/videos/job/content", "", nil, 409)
	if rec.Header().Get("Retry-After") != "5" || gjson.Get(rec.Body.String(), "error.code").String() != "not_ready" {
		t.Error("video error metadata lost")
	}
	for _, code := range []int{502, 200, 204, 404} {
		f.request(t, f.owner, "DELETE", "/v1/videos/job", "", nil, code)
	}
}

func TestVideoFailuresNoReplay(t *testing.T) {
	var calls atomic.Int32
	f := setupVideos(t, func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(503)
			io.WriteString(w, `{"error":{"message":"busy"}}`)
		case 2:
			io.WriteString(w, `{"status":"queued"}`)
		case 3:
			io.WriteString(w, `{"id":"invalid/id"}`)
		case 4:
			http.Redirect(w, r, "/another-submit", http.StatusTemporaryRedirect)
		default:
			t.Error("repeated POST")
		}
	}, outbound.OutboundTypeOpenAIChat)
	for _, body := range []string{`{`, `null`, `{"model":"movie"}`, `{"prompt":"film"}`, `{"model":"movie","prompt":" "}`} {
		f.request(t, f.owner, "POST", "/v1/videos", body, nil, 400)
	}
	f.request(t, f.owner, "POST", "/v1/videos", "broken", http.Header{"Content-Type": {"multipart/form-data"}}, 400)
	f.request(t, f.owner, "GET", "/v1/videos/..", "", nil, 400)
	if calls.Load() != 0 {
		t.Fatal("invalid request reached upstream")
	}
	for i, code := range []int{503, 502, 502, 502} {
		rec := f.request(t, f.owner, "POST", "/v1/videos", videoBody, nil, code)
		if i == 0 && (rec.Header().Get("Retry-After") != "2" || gjson.Get(rec.Body.String(), "error.message").String() != "busy") {
			t.Fatal("upstream error lost")
		}
		if int(calls.Load()) != i+1 {
			t.Fatalf("submission %d replayed", i)
		}
	}
}
