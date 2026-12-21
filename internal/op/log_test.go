package op

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/transformer/outbound"
)

func resetRelayLogStateForTest() {
	relayLogRecentLock.Lock()
	relayLogRecent = make([]model.RelayLog, 0, relayLogRecentMaxSize)
	relayLogRecentLock.Unlock()

	relayLogInFlightLock.Lock()
	relayLogInFlight = make(map[int64]model.RelayLog)
	relayLogInFlightLock.Unlock()

	relayLogStreamTokensLock.Lock()
	relayLogStreamTokens = make(map[string]time.Time)
	relayLogStreamTokensLock.Unlock()
}

func TestLightLogListAndStreamKeepHTTPWithoutContent(t *testing.T) {
	resetRelayLogStateForTest()
	t.Cleanup(resetRelayLogStateForTest)
	stream := RelayLogSubscribeWithContent(false)
	defer RelayLogUnsubscribe(stream)
	entry := model.RelayLog{
		RequestContent: "request", RequestPreview: "preview", RequestPreviewGap: 2, ResponseContent: "response",
		Redaction: &model.RelayLogRedaction{MaskedCount: 1, Hits: []model.RelayLogRedactionHit{{Kind: "test"}}},
		Attempts: []model.ChannelAttempt{
			{Status: model.AttemptSkipped},
			{Status: model.AttemptFailed, HTTP: &model.UpstreamHTTP{Reused: new(false), WriteMs: new(int64(0))}},
			{Status: model.AttemptSuccess, HTTP: &model.UpstreamHTTP{
				Protocol: "HTTP/2.0", LineIndex: new(1), Reused: new(true), WriteMs: new(int64(68)), WaitMs: new(int64(3310)),
				RequestBytes: 140 * 1024, ZstdOriginalBytes: 376 * 1024,
			}},
		},
	}
	entry.ID = RelayLogStart(entry)
	started := <-stream
	if err := RelayLogUpdate(t.Context(), entry); err != nil {
		t.Fatal(err)
	}
	list, err := RelayLogListWithFilter(t.Context(), RelayLogListFilter{Limit: 10})
	if err != nil || len(list.Logs) != 1 {
		t.Fatalf("light list: %v, %d entries", err, len(list.Logs))
	}
	for _, light := range []model.RelayLog{started, <-stream, list.Logs[0]} {
		if light.Network == nil || light.Network.Score != 5 || light.Network.HTTPAttempts != 2 {
			t.Fatalf("missing network summary: %+v", light.Network)
		}
		if light.RequestContent != "" || light.RequestPreview != "" || light.RequestPreviewGap != 0 || light.ResponseContent != "" ||
			light.Redaction == nil || light.Redaction.MaskedCount != 1 || len(light.Redaction.Hits) > 0 {
			t.Fatal("light log must omit bodies, preview and redaction hits")
		}
		if len(light.Attempts) != 3 || light.Attempts[0].HTTP != nil || light.Attempts[2].HTTP == nil {
			t.Fatalf("unexpected attempts: %+v", light.Attempts)
		}
		b, err := json.Marshal(light.Attempts[1].HTTP)
		if err != nil || string(b) != `{"reused":false,"write_ms":0}` {
			t.Fatalf("missing phases and zero values must remain distinct: %s, %v", b, err)
		}
		if h := light.Attempts[2].HTTP; h.WaitMs == nil || *h.WaitMs != 3310 || h.RequestBytes != 140*1024 || h.ZstdOriginalBytes != 376*1024 {
			t.Fatalf("missing response timing or compression details: %+v", h)
		}
		if index := light.Attempts[2].HTTP.LineIndex; index == nil || *index != 1 {
			t.Fatal("light log lost the backup line")
		}
	}
	detail, err := RelayLogGet(t.Context(), entry.ID)
	if err != nil || detail == nil || detail.RequestContent != "request" || detail.RequestPreview != "preview" || detail.ResponseContent != "response" ||
		detail.Redaction == nil || len(detail.Redaction.Hits) != 1 || len(detail.Attempts) != 3 || detail.Attempts[2].HTTP == nil {
		t.Fatalf("light snapshots changed detail: %+v, %v", detail, err)
	}
}

func TestRelayLogNetworkSummaryUsesConnectionPhasesNotModelWait(t *testing.T) {
	reused := true
	write := int64(8)
	wait := int64(30_000)
	full := model.RelayLog{Attempts: []model.ChannelAttempt{{HTTP: &model.UpstreamHTTP{
		Reused:  &reused,
		WriteMs: &write,
		WaitMs:  &wait,
	}}}}

	fillRelayLogNetworkSummary(&full)
	if full.Network == nil || full.Network.Score != 5 {
		t.Fatalf("model wait time must not reduce a healthy connection: %+v", full.Network)
	}

	fresh := false
	acquire := int64(5)
	full.Attempts = append(full.Attempts, model.ChannelAttempt{HTTP: &model.UpstreamHTTP{
		Reused:    &fresh,
		AcquireMs: &acquire,
		TCPMs:     new(int64(5)),
		WriteMs:   new(int64(17)),
		WaitMs:    new(int64(2465)),
	}})
	fillRelayLogNetworkSummary(&full)
	if full.Network == nil || full.Network.Score != 5 || full.Network.HTTPAttempts != 2 {
		t.Fatalf("fast new connection should remain green: %+v", full.Network)
	}
	acquire = 350
	fillRelayLogNetworkSummary(&full)
	if full.Network == nil || full.Network.Score != 3 || full.Network.HTTPAttempts != 2 {
		t.Fatalf("slow acquisition should produce a yellow summary: %+v", full.Network)
	}
	acquire = 1200
	fillRelayLogNetworkSummary(&full)
	if full.Network == nil || full.Network.Score != 1 {
		t.Fatalf("very slow acquisition should produce a red summary: %+v", full.Network)
	}
	acquire = 5

	full.Attempts[1].HTTP.WriteMs = nil
	fillRelayLogNetworkSummary(&full)
	if full.Network == nil || full.Network.Score != 1 {
		t.Fatalf("incomplete request write should produce a red summary: %+v", full.Network)
	}
}

func TestRelayLogAddBoundsLargeContentAsJSON(t *testing.T) {
	resetRelayLogStateForTest()
	t.Cleanup(resetRelayLogStateForTest)

	largeContent := strings.Repeat("x", 128*1024)
	if err := RelayLogAdd(context.Background(), model.RelayLog{
		RequestContent:  largeContent,
		ResponseContent: largeContent,
	}); err != nil {
		t.Fatalf("add relay log: %v", err)
	}

	relayLogRecentLock.RLock()
	got := relayLogRecent[0]
	relayLogRecentLock.RUnlock()
	for _, content := range []string{got.RequestContent, got.ResponseContent} {
		if len(content) > relayLogContentMaxBytes {
			t.Fatalf("retained log content is %d bytes, limit is %d", len(content), relayLogContentMaxBytes)
		}
		var value relayLogTruncatedContent
		if err := json.Unmarshal([]byte(content), &value); err != nil {
			t.Fatalf("truncated log content is not valid JSON: %v", err)
		}
		if !value.Truncated || value.OriginalBytes != len(largeContent) || value.Preview == "" {
			t.Fatalf("unexpected truncated content metadata: %+v", value)
		}
	}
}

func TestRelayLogRequestPreviewIsAvailableInDetailsOnly(t *testing.T) {
	resetRelayLogStateForTest()
	t.Cleanup(resetRelayLogStateForTest)

	const requestPreview = "latest user input"
	id := RelayLogStart(model.RelayLog{RequestPreview: requestPreview})
	detail, err := RelayLogGet(context.Background(), id)
	if err != nil {
		t.Fatalf("get active relay log: %v", err)
	}
	if detail.RequestPreview != requestPreview {
		t.Fatalf("active detail preview = %q, want %q", detail.RequestPreview, requestPreview)
	}

	list, err := RelayLogListWithFilter(context.Background(), RelayLogListFilter{Limit: 10, IncludeContent: false})
	if err != nil {
		t.Fatalf("list light relay logs: %v", err)
	}
	if len(list.Logs) != 1 || list.Logs[0].RequestPreview != "" {
		t.Fatalf("light list should omit request preview: %+v", list.Logs)
	}
}

func TestRelayLogRequestPreviewIsBoundedOnWrite(t *testing.T) {
	resetRelayLogStateForTest()
	t.Cleanup(resetRelayLogStateForTest)

	requestPreview := "first" + strings.Repeat("🙂", RelayLogRequestPreviewMaxBytes) + "last"
	id := RelayLogStart(model.RelayLog{RequestPreview: requestPreview})
	detail, err := RelayLogGet(context.Background(), id)
	if err != nil {
		t.Fatalf("get active relay log: %v", err)
	}
	if len(detail.RequestPreview) > RelayLogRequestPreviewMaxBytes || !utf8.ValidString(detail.RequestPreview) ||
		detail.RequestPreviewGap != strings.Index(detail.RequestPreview, "\n\n...[truncated]\n\n") || !strings.HasPrefix(detail.RequestPreview, "first") || !strings.HasSuffix(detail.RequestPreview, "last") {
		t.Fatalf("request preview is not bounded valid UTF-8: bytes=%d", len(detail.RequestPreview))
	}
}

func TestFillRelayLogProtocolsCoversOrdinaryChannelsAndAttempts(t *testing.T) {
	const chatChannelID = 991101
	const responseChannelID = 991102
	channelCache.Set(chatChannelID, model.Channel{ID: chatChannelID, Name: "chat-channel", Type: outbound.OutboundTypeOpenAIChat})
	channelCache.Set(responseChannelID, model.Channel{ID: responseChannelID, Name: "response-channel", Type: outbound.OutboundTypeOpenAIResponse})
	t.Cleanup(func() {
		channelCache.Del(chatChannelID)
		channelCache.Del(responseChannelID)
	})

	relayLog := model.RelayLog{
		ChannelId: responseChannelID,
		Attempts: []model.ChannelAttempt{
			{ChannelID: chatChannelID, ChannelName: "chat-channel", Status: model.AttemptFailed},
			{ChannelID: responseChannelID, ChannelName: "response-channel", Status: model.AttemptSuccess},
		},
	}
	fillRelayLogProtocols(&relayLog)

	if relayLog.Protocol != "Response" {
		t.Fatalf("expected final protocol Response, got %q", relayLog.Protocol)
	}
	if relayLog.Attempts[0].Protocol != "Chat" || relayLog.Attempts[1].Protocol != "Response" {
		t.Fatalf("unexpected attempt protocols: %#v", relayLog.Attempts)
	}
}

func TestFillRelayLogProtocolsUsesModelType(t *testing.T) {
	const channelID = 991103
	channelCache.Set(channelID, model.Channel{
		ID:         channelID,
		Name:       "mixed-channel",
		Type:       outbound.OutboundTypeOpenAIChat,
		ModelTypes: model.ChannelModelTypes{"claude-sonnet": outbound.OutboundTypeAnthropic},
	})
	t.Cleanup(func() {
		channelCache.Del(channelID)
	})

	relayLog := model.RelayLog{
		ChannelId:       channelID,
		ActualModelName: "claude-sonnet",
		Attempts: []model.ChannelAttempt{
			{ChannelID: channelID, ChannelName: "mixed-channel", ModelName: "gpt-4o", Status: model.AttemptFailed},
			{ChannelID: channelID, ChannelName: "mixed-channel", ModelName: "claude-sonnet", Status: model.AttemptSuccess},
		},
	}
	fillRelayLogProtocols(&relayLog)

	if relayLog.Protocol != "Anthropic" {
		t.Fatalf("expected final protocol Anthropic, got %q", relayLog.Protocol)
	}
	if relayLog.Attempts[0].Protocol != "Chat" || relayLog.Attempts[1].Protocol != "Anthropic" {
		t.Fatalf("unexpected attempt protocols: %#v", relayLog.Attempts)
	}
}

func TestRelayLogStreamTokenExpires(t *testing.T) {
	resetRelayLogStateForTest()
	relayLogStreamTokensLock.Lock()
	relayLogStreamTokens["expired"] = time.Now().Add(-time.Second)
	relayLogStreamTokensLock.Unlock()
	if RelayLogStreamTokenVerify("expired") {
		t.Fatal("expired stream token should be rejected")
	}
}

func TestRelayLogStreamTokenStoreIsBounded(t *testing.T) {
	resetRelayLogStateForTest()
	for range relayLogStreamTokenMaxEntries + 10 {
		if _, err := RelayLogStreamTokenCreate(); err != nil {
			t.Fatalf("create stream token: %v", err)
		}
	}
	relayLogStreamTokensLock.RLock()
	count := len(relayLogStreamTokens)
	relayLogStreamTokensLock.RUnlock()
	if count > relayLogStreamTokenMaxEntries {
		t.Fatalf("stream token store exceeded limit: %d", count)
	}
}

func TestRelayLogLightSubscriptionKeepsContentInDetailsAndFullStream(t *testing.T) {
	resetRelayLogStateForTest()
	t.Cleanup(resetRelayLogStateForTest)
	full := RelayLogSubscribe()
	defer RelayLogUnsubscribe(full)
	light := RelayLogSubscribeWithContent(false)
	defer RelayLogUnsubscribe(light)

	entry := model.RelayLog{ID: 123, RequestContent: "request", RequestPreview: "本轮输入", ResponseContent: "answer", Success: true}
	if err := RelayLogAdd(nil, entry); err != nil {
		t.Fatal(err)
	}
	if event := <-light; event.ID != entry.ID || !event.Success || event.RequestContent != "" || event.RequestPreview != "" || event.ResponseContent != "" {
		t.Fatalf("unexpected lightweight event: %+v", event)
	}
	detail, err := RelayLogGet(nil, entry.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, got := range []model.RelayLog{<-full, *detail} {
		if got.ID != entry.ID || got.RequestContent != entry.RequestContent || got.RequestPreview != entry.RequestPreview || got.ResponseContent != entry.ResponseContent {
			t.Fatalf("missing content: %+v", got)
		}
	}
}

func TestRelayLogStartAndUpdateReuseID(t *testing.T) {
	resetRelayLogStateForTest()
	events := RelayLogSubscribe()
	defer RelayLogUnsubscribe(events)

	id := RelayLogStart(model.RelayLog{Time: 100, RequestModelName: "gpt-test"})
	startedEvent := <-events
	if startedEvent.ID != id || !startedEvent.Processing {
		t.Fatalf("expected processing stream event, got %+v", startedEvent)
	}
	listed, err := RelayLogListWithFilter(nil, RelayLogListFilter{Page: 1, PageSize: 10, IncludeContent: true, WithTotal: true})
	if err != nil || len(listed.Logs) != 1 || listed.Logs[0].ID != id || !listed.Logs[0].Processing {
		t.Fatalf("expected active relay log in list, result=%+v err=%v", listed, err)
	}

	if err := RelayLogUpdate(nil, model.RelayLog{ID: id, Time: 100, RequestModelName: "gpt-test", Success: true, UseTime: 123}); err != nil {
		t.Fatalf("RelayLogUpdate failed: %v", err)
	}
	completedEvent := <-events
	if completedEvent.ID != id || completedEvent.Processing || !completedEvent.Success {
		t.Fatalf("expected completed stream event for same ID, got %+v", completedEvent)
	}
	if RelayLogInFlightLen() != 0 {
		t.Fatal("completed relay log remained in flight")
	}
}

func TestRelayLogListFiltersInMemoryAndKeepsContentOnDetail(t *testing.T) {
	resetRelayLogStateForTest()
	rows := []model.RelayLog{
		{ID: 101, Time: 101, RequestModelName: "gpt-visible", RequestAPIKeyName: "key-a", ChannelId: 1, ChannelName: "primary", ActualModelName: "gpt-visible", RequestContent: "hidden-needle", ResponseContent: "hidden-response", Success: true},
		{ID: 102, Time: 102, RequestModelName: "claude", RequestAPIKeyName: "key-b", ChannelId: 1, ChannelName: "secondary", ActualModelName: "claude", Error: "visible failure", RequestContent: "plain", Success: false},
	}
	for _, row := range rows {
		if err := RelayLogAdd(nil, row); err != nil {
			t.Fatalf("RelayLogAdd failed: %v", err)
		}
	}

	result, err := RelayLogListWithFilter(nil, RelayLogListFilter{Page: 1, PageSize: 10, WithTotal: true})
	if err != nil || result.Total != 2 || len(result.Logs) != 2 {
		t.Fatalf("unexpected list result: %+v err=%v", result, err)
	}
	for _, item := range result.Logs {
		if item.RequestContent != "" || item.ResponseContent != "" {
			t.Fatalf("expected list to omit content fields by default, got %+v", item)
		}
	}

	contentResult, err := RelayLogListWithFilter(nil, RelayLogListFilter{Keyword: "hidden-needle", KeywordScope: RelayLogKeywordScopeContent, StartTime: intPtr(0), EndTime: intPtr(200), Page: 1, PageSize: 10, WithTotal: true, IncludeContent: true})
	if err != nil || contentResult.Total != 1 || len(contentResult.Logs) != 1 || contentResult.Logs[0].ID != 101 {
		t.Fatalf("content keyword did not find expected row: %+v err=%v", contentResult, err)
	}
	got, err := RelayLogGet(nil, 101)
	if err != nil || got.RequestContent != "hidden-needle" || got.ResponseContent != "hidden-response" {
		t.Fatalf("detail did not retain full content: %+v err=%v", got, err)
	}
}

func intPtr(v int) *int { return &v }

func TestRelayLogListContainsKeywordRequiresMinLength(t *testing.T) {
	resetRelayLogStateForTest()
	_, err := RelayLogListWithFilter(nil, RelayLogListFilter{Keyword: "ab", KeywordMode: RelayLogKeywordModeContains, Page: 1, PageSize: 10})
	if !errors.Is(err, ErrRelayLogContainsKeywordTooShort) {
		t.Fatalf("expected ErrRelayLogContainsKeywordTooShort, got %v", err)
	}
}

func TestRelayLogListCursorReturnsNextCursorWithoutTotal(t *testing.T) {
	resetRelayLogStateForTest()
	for _, row := range []model.RelayLog{
		{ID: 201, Time: 201, RequestModelName: "a", Success: true},
		{ID: 202, Time: 202, RequestModelName: "b", Success: true},
		{ID: 203, Time: 203, RequestModelName: "c", Success: true},
	} {
		_ = RelayLogAdd(nil, row)
	}
	first, err := RelayLogListWithFilter(nil, RelayLogListFilter{Limit: 2})
	if err != nil || first.Total != 0 || !first.HasMore || first.NextCursor == nil || len(first.Logs) != 2 || first.Logs[0].ID != 203 || first.Logs[1].ID != 202 {
		t.Fatalf("unexpected first cursor page: %+v err=%v", first, err)
	}
	second, err := RelayLogListWithFilter(nil, RelayLogListFilter{Limit: 2, BeforeTime: &first.NextCursor.Time, BeforeID: &first.NextCursor.ID})
	if err != nil || second.HasMore || second.NextCursor != nil || len(second.Logs) != 1 || second.Logs[0].ID != 201 {
		t.Fatalf("unexpected second cursor page: %+v err=%v", second, err)
	}
}

func TestRelayLogRetainsJustFinishedVideoAfterBusyPeriod(t *testing.T) {
	resetRelayLogStateForTest()
	t.Cleanup(resetRelayLogStateForTest)
	id := RelayLogStart(model.RelayLog{Time: 1, Video: &model.RelayLogVideo{Status: "queued"}})
	for i := range relayLogRecentMaxSize {
		_ = RelayLogAdd(nil, model.RelayLog{ID: int64(i + 1), Time: int64(i + 2), Success: true})
	}
	_ = RelayLogUpdate(nil, model.RelayLog{ID: id, Time: 1, Success: true, Video: &model.RelayLogVideo{Status: "completed"}})
	entry, err := RelayLogGet(nil, id)
	if err != nil || entry.Processing || !entry.Success || len(relayLogRecent) != relayLogRecentMaxSize {
		t.Fatalf("video evicted on completion: %+v, %v", entry, err)
	}
}

func TestRelayLogClearKeepsActiveAndCapsCompleted(t *testing.T) {
	resetRelayLogStateForTest()
	activeID := RelayLogStart(model.RelayLog{Time: 1, RequestModelName: "active"})
	for i := 0; i < relayLogRecentMaxSize+10; i++ {
		_ = RelayLogAdd(nil, model.RelayLog{ID: int64(1000 + i), Time: int64(1000 + i), Success: true})
	}
	// 直接查内存：列表接口单页最多 100 条，撑不到 relayLogRecentMaxSize。
	relayLogRecentLock.RLock()
	completed := 0
	for _, entry := range relayLogRecent {
		if !entry.Processing {
			completed++
		}
	}
	total := len(relayLogRecent)
	relayLogRecentLock.RUnlock()
	if completed != relayLogRecentMaxSize || total != relayLogRecentMaxSize+1 {
		t.Fatalf("expected %d completed plus 1 active, got completed=%d total=%d", relayLogRecentMaxSize, completed, total)
	}
	if _, err := RelayLogGet(nil, activeID); err != nil {
		t.Fatalf("active log was evicted: %v", err)
	}
	if err := RelayLogClear(nil); err != nil {
		t.Fatalf("RelayLogClear failed: %v", err)
	}
	cleared, err := RelayLogListWithFilter(nil, RelayLogListFilter{Limit: 100})
	if err != nil || len(cleared.Logs) != 1 || cleared.Logs[0].ID != activeID || !cleared.Logs[0].Processing {
		t.Fatalf("clear should preserve active request, got %+v err=%v", cleared, err)
	}
}
