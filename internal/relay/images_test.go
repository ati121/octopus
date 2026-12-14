package relay

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/bestruirui/octopus/internal/relay/bodycache"
)

func TestBuildImagesRequestContentForLogOmitsInlineImageData(t *testing.T) {
	imageData := strings.Repeat("a", 4096)
	requestBody := `{"prompt":"draw a small boat","image":"data:image/png;base64,` + imageData + `"}`
	cache, err := bodycache.New(io.NopCloser(strings.NewReader(requestBody)))
	if err != nil {
		t.Fatalf("cache images body: %v", err)
	}
	defer cache.Close()

	content := buildImagesRequestContentForLog(false, "gpt-image-2", "draw a small boat", "application/json", cache)
	var logged map[string]any
	if err := json.Unmarshal([]byte(content), &logged); err != nil {
		t.Fatalf("image request log is not valid JSON: %v", err)
	}
	if logged["model"] != "gpt-image-2" || logged["prompt"] != "draw a small boat" || logged["size_bytes"] != float64(len(requestBody)) {
		t.Fatalf("image request summary is missing expected fields: %+v", logged)
	}
	if strings.Contains(content, imageData) {
		t.Fatal("image request log contains inline image data")
	}
}

func TestImagesRelayMetricsLogLifecycle(t *testing.T) {
	ctx := setupRelayTestDB(t)
	key := model.APIKey{Name: "image-key", APIKey: "test-image-client-metadata", Enabled: true}
	if err := op.APIKeyCreate(&key, ctx); err != nil {
		t.Fatal(err)
	}
	events := op.RelayLogSubscribe()
	defer op.RelayLogUnsubscribe(events)

	metrics := newImagesRelayMetrics(key.ID, "gpt-image-2", "OpenViking/0.1.0")
	metrics.RequestContent = `{"model":"gpt-image-2"}`
	metrics.StartLog(ctx)

	started := receiveRelayLogEvent(t, events)
	if metrics.LogID == 0 || started.ID != metrics.LogID {
		t.Fatalf("expected started log ID %d, got %d", metrics.LogID, started.ID)
	}
	if !started.Processing || started.RequestModelName != "gpt-image-2" {
		t.Fatalf("expected processing image log, got %+v", started)
	}

	metrics.ActualModel = "gpt-image-2-1k"
	metrics.SetFirstTokenTime(metrics.StartTime.Add(100 * time.Millisecond))
	progress := receiveRelayLogEvent(t, events)
	metrics.ResponseContent = `{"stream":false}`
	metrics.saveLog(ctx, true, nil, time.Second, []model.ChannelAttempt{{
		ChannelID:   121,
		ChannelName: "image-channel",
		ModelName:   "gpt-image-2-1k",
		AttemptNum:  1,
		Status:      model.AttemptSuccess,
	}}, 121, "image-channel")

	completed := receiveRelayLogEvent(t, events)
	if completed.ID != started.ID {
		t.Fatalf("expected completed log to reuse ID %d, got %d", started.ID, completed.ID)
	}
	if completed.Processing || !completed.Success {
		t.Fatalf("expected successful completed image log, got %+v", completed)
	}
	if completed.ChannelId != 121 || completed.ActualModelName != "gpt-image-2-1k" {
		t.Fatalf("unexpected completed image log metadata: %+v", completed)
	}
	listed, err := op.RelayLogListWithFilter(ctx, op.RelayLogListFilter{Keyword: "image-key", KeywordMode: op.RelayLogKeywordModeExact})
	if err != nil || len(listed.Logs) != 1 {
		t.Fatalf("list image log: logs=%d err=%v", len(listed.Logs), err)
	}
	detail, err := op.RelayLogGet(ctx, metrics.LogID)
	if err != nil {
		t.Fatal(err)
	}
	for index, entry := range []model.RelayLog{started, progress, completed, listed.Logs[0], *detail} {
		if entry.ID != metrics.LogID || entry.RequestClientIcon != "openviking" || entry.RequestAPIKeyName != "image-key" {
			t.Fatalf("snapshot %d lost image client metadata: %+v", index, entry)
		}
	}
}

func receiveRelayLogEvent(t *testing.T, events <-chan model.RelayLog) model.RelayLog {
	t.Helper()
	select {
	case event := <-events:
		return event
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for relay log event")
		return model.RelayLog{}
	}
}
