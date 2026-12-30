package handlers

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bestruirui/octopus/internal/db"
	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/bestruirui/octopus/internal/relay"
	"github.com/gin-gonic/gin"
)

func TestBackupPendingStats(t *testing.T) {
	tmp := t.TempDir()
	for _, key := range []string{"TMP", "TEMP", "TMPDIR"} {
		t.Setenv(key, tmp)
	}
	if db.GetDB() != nil {
		_ = db.Close()
	}
	if err := db.InitDB("sqlite", filepath.Join(t.TempDir(), "backup.db"), false); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := op.InitCache(); err != nil {
		t.Fatal(err)
	}
	call := func(url, body string, handler gin.HandlerFunc, status int) []byte {
		t.Helper()
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		method := "GET"
		if body != "" {
			method = "POST"
		}
		c.Request = httptest.NewRequest(method, url, bytes.NewBufferString(body))
		c.Request.Header.Set("Content-Type", "application/json")
		handler(c)
		if w.Code != status {
			t.Fatalf("%s: status %d, want %d", url, w.Code, status)
		}
		return w.Body.Bytes()
	}
	record := func() {
		m := &relay.RelayMetrics{StartTime: time.Now(), APIKeyID: 1, Stats: model.StatsMetrics{InputToken: 17, OutputToken: 3}}
		m.SaveWithChannelStats(context.Background(), true, nil, nil, false)
	}
	check := func(rows []model.StatsTotal, n int64) {
		t.Helper()
		if len(rows) != 1 || rows[0].RequestSuccess != n || rows[0].InputToken != 17*n || rows[0].OutputToken != 3*n {
			t.Fatalf("want %d completed requests, got %+v", n, rows)
		}
	}
	record()
	call("/import", `{"version":1,"settings":[{"key":"stats_save_interval","value":"12"}]}`, importDB, 200)
	check([]model.StatsTotal{op.StatsTotalGet()}, 1)
	var dump model.DBDump
	if err := json.Unmarshal(call("/export?include_stats=true", "", exportDB, 200), &dump); err != nil {
		t.Fatal(err)
	}
	check(dump.StatsTotal, 1)
	record()
	data := call("/export?include_stats=true&format=zip", "", exportDB, 200)
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	r, err := z.Open("stats_total.json")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var rows []model.StatsTotal
	if err := json.NewDecoder(r).Decode(&rows); err != nil {
		t.Fatal(err)
	}
	check(rows, 2)
	if err := op.InitCache(); err != nil {
		t.Fatal(err)
	}
	check([]model.StatsTotal{op.StatsTotalGet()}, 2)
	// 与缓存的计数不同，恢复后立即导出不应被旧缓存覆盖。
	restore, err := json.Marshal(dump)
	if err != nil {
		t.Fatal(err)
	}
	call("/import", string(restore), importDB, 200)
	check([]model.StatsTotal{op.StatsTotalGet()}, 1)
	var exported model.DBDump
	if err := json.Unmarshal(call("/export?include_stats=true", "", exportDB, 200), &exported); err != nil {
		t.Fatal(err)
	}
	check(exported.StatsTotal, 1)
	call("/set", `{"key":"stats_save_interval","value":"1.5"}`, setSetting, 400)
	if err := db.GetDB().Migrator().DropTable(&model.StatsTotal{}); err != nil {
		t.Fatal(err)
	}
	call("/export?include_stats=true&format=zip", "", exportDB, 500)
	call("/export?include_stats=true", "", exportDB, 500)
	if files, err := os.ReadDir(tmp); err != nil || len(files) != 0 {
		t.Fatalf("leftover stats archives: %v, err=%v", files, err)
	}
}
