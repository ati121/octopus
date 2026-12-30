package relay

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/gin-gonic/gin"
)

func TestVideoBlockedDownloadCanRetry(t *testing.T) {
	var posts, downloads atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			posts.Add(1)
			io.WriteString(w, `{"id":"movie.1","status":"completed"}`)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		if downloads.Add(1) == 1 {
			block := make([]byte, 32768)
			for r.Context().Err() == nil {
				if _, err := w.Write(block); err != nil {
					return
				}
			}
			return
		}
		io.WriteString(w, "movie")
	}))
	defer up.Close()
	setupResponsesReasoningRoute(t, up.URL)
	owner := model.APIKey{Name: "owner", APIKey: "caller", Enabled: true, SupportedModels: "alias"}
	if err := op.APIKeyCreate(&owner, t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := op.SettingSetInt(model.SettingKeyRelayRequestTimeout, 1); err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("api_key_id", owner.ID) })
	r.POST("/v1/videos", CreateVideo)
	done := make(chan struct{}, 2)
	r.GET("/v1/videos/:video_id/content", func(c *gin.Context) { VideoContent(c); done <- struct{}{} })
	req := httptest.NewRequest("POST", "/v1/videos", strings.NewReader(`{"model":"alias","prompt":"test"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("create %d: %s", rec.Code, rec.Body.String())
	}
	srv := httptest.NewServer(r)
	defer srv.Close()
	url := srv.URL + "/v1/videos/movie.1/content"
	res, err := srv.Client().Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatal(res.Status)
	}
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("downstream write did not time out")
	}
	again, err := srv.Client().Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Body.Close()
	data, err := io.ReadAll(again.Body)
	if err != nil || string(data) != "movie" || posts.Load() != 1 || downloads.Load() != 2 {
		t.Fatalf("retry=%q err=%v posts=%d downloads=%d", data, err, posts.Load(), downloads.Load())
	}
}
