package sitesync

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	dbpkg "github.com/bestruirui/octopus/internal/db"
	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
)

func TestSiteMaskedTokenMatchesIgnoresOptionalSKPrefix(t *testing.T) {
	tests := []struct {
		name      string
		fullToken string
		masked    string
	}{
		{name: "full has sk prefix", fullToken: "sk-yzFyREALREALOTkb", masked: "yzFy**********OTkb"},
		{name: "masked has sk prefix", fullToken: "yzFyREALREALOTkb", masked: "sk-yzFy**********OTkb"},
		{name: "both have sk prefix", fullToken: "sk-yzFyREALREALOTkb", masked: "sk-yzFy**********OTkb"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !siteMaskedTokenMatches(tt.fullToken, tt.masked) {
				t.Fatalf("expected %q to match %q", tt.fullToken, tt.masked)
			}
		})
	}
}

func TestApplyPersistedRouteStateGuessesLegacyUnknownRoute(t *testing.T) {
	legacyPayload := model.SiteModelRouteMetadata{
		Source:                 "/api/pricing",
		RouteSupported:         false,
		SupportedEndpointTypes: []string{"/vendor/embeddings"},
		UnsupportedReason:      "site reports endpoint types outside current supported route buckets",
	}.Marshal()
	existing := &model.SiteModel{
		ModelName:       "vendor-embedding-x",
		RouteType:       model.SiteModelRouteTypeUnknown,
		RouteSource:     model.SiteModelRouteSourceSyncInferred,
		RouteRawPayload: legacyPayload,
	}
	item := &model.SiteModel{ModelName: "vendor-embedding-x"}

	applyPersistedRouteState(item, existing, time.Unix(1711929600, 0))

	if item.RouteType != model.SiteModelRouteTypeOpenAIEmbedding {
		t.Fatalf("expected legacy unknown route to be guessed as %q, got %q", model.SiteModelRouteTypeOpenAIEmbedding, item.RouteType)
	}
	metadata, ok := model.ParseSiteModelRouteMetadata(item.RouteRawPayload)
	if !ok {
		t.Fatalf("expected guessed route metadata to parse")
	}
	if !metadata.RouteSupported || !metadata.RouteGuessed {
		t.Fatalf("expected guessed route metadata to mark supported name guess, got %+v", metadata)
	}
	if metadata.RouteType != model.SiteModelRouteTypeOpenAIEmbedding {
		t.Fatalf("expected guessed metadata route type %q, got %q", model.SiteModelRouteTypeOpenAIEmbedding, metadata.RouteType)
	}
}

func TestApplyPersistedRouteStateKeepsManualOverrideUntouched(t *testing.T) {
	existing := &model.SiteModel{
		ModelName:      "vendor-embedding-x",
		RouteType:      model.SiteModelRouteTypeOpenAIChat,
		RouteSource:    model.SiteModelRouteSourceManualOverride,
		ManualOverride: true,
	}
	item := &model.SiteModel{ModelName: "vendor-embedding-x"}

	applyPersistedRouteState(item, existing, time.Unix(1711929600, 0))

	if item.RouteType != model.SiteModelRouteTypeOpenAIChat {
		t.Fatalf("expected manual override route to be preserved, got %q", item.RouteType)
	}
	if !item.ManualOverride {
		t.Fatalf("expected manual override flag to be preserved")
	}
}

func TestMergePersistedSiteTokensPreservesManualFullTokenWhenIncomingIsMasked(t *testing.T) {
	now := time.Unix(1711929600, 0)
	existing := []model.SiteToken{{
		ID:            41,
		SiteAccountID: 9,
		Name:          "primary",
		Token:         "sk-yzFyREALREALOTkb",
		GroupKey:      model.SiteDefaultGroupKey,
		GroupName:     model.SiteDefaultGroupName,
		Enabled:       true,
		ValueStatus:   model.SiteTokenValueStatusReady,
		Source:        "manual",
	}}
	incoming := []model.SiteToken{{
		Name:        "primary",
		Token:       "yzFy**********OTkb",
		GroupKey:    model.SiteDefaultGroupKey,
		GroupName:   model.SiteDefaultGroupName,
		Enabled:     true,
		ValueStatus: model.SiteTokenValueStatusMaskedPending,
		Source:      "sync",
	}}

	merged, _ := mergePersistedSiteTokens(9, existing, incoming, now)
	if len(merged) != 1 {
		t.Fatalf("expected exactly one merged token, got %+v", merged)
	}
	if merged[0].Token != "sk-yzFyREALREALOTkb" {
		t.Fatalf("expected merged token to keep full manual value, got %q", merged[0].Token)
	}
	if merged[0].ValueStatus != model.SiteTokenValueStatusReady {
		t.Fatalf("expected merged token to remain ready, got %q", merged[0].ValueStatus)
	}
	if !merged[0].Enabled {
		t.Fatalf("expected merged token to remain enabled")
	}
}

func TestMergePersistedSiteTokensTreatsOptionalSKPrefixAsSameReadyToken(t *testing.T) {
	now := time.Unix(1711929600, 0)
	existing := []model.SiteToken{{
		ID:            7,
		SiteAccountID: 9,
		Name:          "primary",
		Token:         "sk-abc123",
		GroupKey:      model.SiteDefaultGroupKey,
		GroupName:     model.SiteDefaultGroupName,
		Enabled:       true,
		ValueStatus:   model.SiteTokenValueStatusReady,
		Source:        "manual",
	}}
	incoming := []model.SiteToken{{
		Name:      "primary",
		Token:     "abc123",
		GroupKey:  model.SiteDefaultGroupKey,
		GroupName: model.SiteDefaultGroupName,
		Enabled:   true,
		Source:    "sync",
	}}

	merged, _ := mergePersistedSiteTokens(9, existing, incoming, now)
	if len(merged) != 1 {
		t.Fatalf("expected exactly one merged token, got %+v", merged)
	}
	if merged[0].Token != "sk-abc123" {
		t.Fatalf("expected merged token to preserve stored full token format, got %q", merged[0].Token)
	}
	if merged[0].ValueStatus != model.SiteTokenValueStatusReady {
		t.Fatalf("expected merged token to remain ready, got %q", merged[0].ValueStatus)
	}
}

func TestMergePersistedSiteTokensPreservesLocalDisabledStateForReadyToken(t *testing.T) {
	now := time.Unix(1711929600, 0)
	existing := []model.SiteToken{{
		ID:            8,
		SiteAccountID: 9,
		Name:          "primary",
		Token:         "sk-local-disabled",
		GroupKey:      model.SiteDefaultGroupKey,
		GroupName:     model.SiteDefaultGroupName,
		Enabled:       false,
		ValueStatus:   model.SiteTokenValueStatusReady,
		Source:        "manual",
	}}
	incoming := []model.SiteToken{{
		Name:      "primary",
		Token:     "sk-local-disabled",
		GroupKey:  model.SiteDefaultGroupKey,
		GroupName: model.SiteDefaultGroupName,
		Enabled:   true,
		Source:    "sync",
	}}

	merged, _ := mergePersistedSiteTokens(9, existing, incoming, now)
	if len(merged) != 1 {
		t.Fatalf("expected exactly one merged token, got %+v", merged)
	}
	if merged[0].Enabled {
		t.Fatalf("expected local disabled state to be preserved, got enabled token: %+v", merged[0])
	}
}

func TestMergePersistedSiteTokensPreservesLocalEnabledStateWhenIncomingDisabled(t *testing.T) {
	now := time.Unix(1711929600, 0)
	existing := []model.SiteToken{{
		ID:            9,
		SiteAccountID: 9,
		Name:          "primary",
		Token:         "sk-local-enabled",
		GroupKey:      model.SiteDefaultGroupKey,
		GroupName:     model.SiteDefaultGroupName,
		Enabled:       true,
		ValueStatus:   model.SiteTokenValueStatusReady,
		Source:        "sync",
	}}
	incoming := []model.SiteToken{{
		Name:      "primary",
		Token:     "sk-local-enabled",
		GroupKey:  model.SiteDefaultGroupKey,
		GroupName: model.SiteDefaultGroupName,
		Enabled:   false,
		Source:    "sync",
	}}

	merged, _ := mergePersistedSiteTokens(9, existing, incoming, now)
	if len(merged) != 1 {
		t.Fatalf("expected exactly one merged token, got %+v", merged)
	}
	if !merged[0].Enabled {
		t.Fatalf("expected local enabled state to be preserved, got disabled token: %+v", merged[0])
	}
}

func TestMergePersistedSiteTokensKeepsMaskedPendingWhenMatchIsAmbiguous(t *testing.T) {
	now := time.Unix(1711929600, 0)
	existing := []model.SiteToken{
		{
			ID:            1,
			SiteAccountID: 9,
			Name:          "alpha",
			Token:         "sk-yzFyONEOTkb",
			GroupKey:      model.SiteDefaultGroupKey,
			GroupName:     model.SiteDefaultGroupName,
			Enabled:       true,
			ValueStatus:   model.SiteTokenValueStatusReady,
			Source:        "manual",
		},
		{
			ID:            2,
			SiteAccountID: 9,
			Name:          "beta",
			Token:         "sk-yzFyTWOOTkb",
			GroupKey:      model.SiteDefaultGroupKey,
			GroupName:     model.SiteDefaultGroupName,
			Enabled:       true,
			ValueStatus:   model.SiteTokenValueStatusReady,
			Source:        "manual",
		},
	}
	incoming := []model.SiteToken{{
		Name:        "",
		Token:       "yzFy**********OTkb",
		GroupKey:    model.SiteDefaultGroupKey,
		GroupName:   model.SiteDefaultGroupName,
		Enabled:     true,
		ValueStatus: model.SiteTokenValueStatusMaskedPending,
		Source:      "sync",
	}}

	merged, _ := mergePersistedSiteTokens(9, existing, incoming, now)
	if len(merged) != 3 {
		t.Fatalf("expected masked pending token plus two preserved manual tokens, got %+v", merged)
	}
	maskedCount := 0
	for _, item := range merged {
		if item.Token == "yzFy**********OTkb" {
			maskedCount++
			if item.ValueStatus != model.SiteTokenValueStatusMaskedPending {
				t.Fatalf("expected ambiguous incoming token to remain masked_pending, got %+v", item)
			}
			if item.Enabled {
				t.Fatalf("expected ambiguous masked_pending token to stay disabled")
			}
		}
	}
	if maskedCount != 1 {
		t.Fatalf("expected exactly one preserved masked_pending token, got %+v", merged)
	}
}

func TestMergePersistedSiteTokensDemotesReadyTokenWhenMaskedPatternMismatches(t *testing.T) {
	now := time.Unix(1711929600, 0)
	existing := []model.SiteToken{{
		ID:            5,
		SiteAccountID: 9,
		Name:          "primary",
		Token:         "sk-different-full-token",
		GroupKey:      model.SiteDefaultGroupKey,
		GroupName:     model.SiteDefaultGroupName,
		Enabled:       true,
		ValueStatus:   model.SiteTokenValueStatusReady,
		Source:        "manual",
	}}
	incoming := []model.SiteToken{{
		Name:        "primary",
		Token:       "yzFy**********OTkb",
		GroupKey:    model.SiteDefaultGroupKey,
		GroupName:   model.SiteDefaultGroupName,
		Enabled:     true,
		ValueStatus: model.SiteTokenValueStatusMaskedPending,
		Source:      "sync",
	}}

	merged, _ := mergePersistedSiteTokens(9, existing, incoming, now)
	if len(merged) != 1 {
		t.Fatalf("expected exactly one merged token, got %+v", merged)
	}
	if merged[0].Token != "yzFy**********OTkb" {
		t.Fatalf("expected stale ready token to be replaced by incoming masked value, got %q", merged[0].Token)
	}
	if merged[0].ValueStatus != model.SiteTokenValueStatusMaskedPending {
		t.Fatalf("expected merged token to be demoted to masked_pending, got %q", merged[0].ValueStatus)
	}
	if merged[0].Enabled {
		t.Fatalf("expected demoted token to be disabled until the user re-fills it")
	}
}

func TestPersistSyncSnapshotPreservesGroupProjectionDisabled(t *testing.T) {
	ctx := setupProjectTestDB(t)
	_, account := createProjectionFixture(t, ctx)

	vipGroup := model.SiteUserGroup{SiteAccountID: account.ID, GroupKey: "vip", Name: "VIP", ProjectionDisabled: true}
	if err := dbpkg.GetDB().WithContext(ctx).Create(&vipGroup).Error; err != nil {
		t.Fatalf("create vip group failed: %v", err)
	}

	snapshot := &syncSnapshot{
		accessToken: account.AccessToken,
		groups: []model.SiteUserGroup{
			{GroupKey: "vip", Name: "VIP Renamed"},
		},
		tokens: []model.SiteToken{
			{Name: "vip", Token: "key-vip", GroupKey: "vip", GroupName: "VIP", Enabled: true, Source: "sync"},
		},
		status:  model.SiteExecutionStatusSuccess,
		message: "ok",
	}

	if err := persistSyncSnapshot(ctx, account.ID, snapshot); err != nil {
		t.Fatalf("persistSyncSnapshot returned error: %v", err)
	}

	var reloaded model.SiteUserGroup
	if err := dbpkg.GetDB().WithContext(ctx).Where("site_account_id = ? AND group_key = ?", account.ID, "vip").First(&reloaded).Error; err != nil {
		t.Fatalf("query reloaded group failed: %v", err)
	}
	if !reloaded.ProjectionDisabled {
		t.Fatalf("expected projection_disabled to be preserved")
	}
	if reloaded.Name != "VIP Renamed" {
		t.Fatalf("expected synced group metadata to be updated, got %q", reloaded.Name)
	}
}

// 分组模型正则筛选是持久规则：同步既要保留正则原文，也要用它重算新同步下来的模型，
// 否则上游新增的模型会绕过筛选被自动启用。
func TestPersistSyncSnapshotPreservesAndAppliesGroupModelFilter(t *testing.T) {
	ctx := setupProjectTestDB(t)
	_, account := createProjectionFixture(t, ctx)

	existingGroup := model.SiteUserGroup{
		SiteAccountID:    account.ID,
		GroupKey:         model.SiteDefaultGroupKey,
		Name:             model.SiteDefaultGroupName,
		ModelFilterRegex: "^claude-",
	}
	if err := dbpkg.GetDB().WithContext(ctx).Create(&existingGroup).Error; err != nil {
		t.Fatalf("create default group failed: %v", err)
	}

	snapshot := &syncSnapshot{
		accessToken: account.AccessToken,
		groups: []model.SiteUserGroup{
			{GroupKey: model.SiteDefaultGroupKey, Name: model.SiteDefaultGroupName},
		},
		tokens: []model.SiteToken{
			{Name: "primary", Token: "key-primary", GroupKey: model.SiteDefaultGroupKey, GroupName: model.SiteDefaultGroupName, Enabled: true, Source: "sync"},
		},
		models: []model.SiteModel{
			{GroupKey: model.SiteDefaultGroupKey, ModelName: "claude-opus-5", Source: "sync", RouteType: model.SiteModelRouteTypeAnthropic, RouteSource: model.SiteModelRouteSourceSyncInferred},
			{GroupKey: model.SiteDefaultGroupKey, ModelName: "gpt-4.1", Source: "sync", RouteType: model.SiteModelRouteTypeOpenAIChat, RouteSource: model.SiteModelRouteSourceSyncInferred},
		},
		groupResults: []siteGroupSyncResult{
			{GroupKey: model.SiteDefaultGroupKey, GroupName: model.SiteDefaultGroupName, HasKey: true, Status: siteGroupSyncStatusSynced, Authoritative: true, ModelCount: 2, Message: "同步到 2 个模型"},
		},
		status:  model.SiteExecutionStatusSuccess,
		message: "ok",
	}

	if err := persistSyncSnapshot(ctx, account.ID, snapshot); err != nil {
		t.Fatalf("persistSyncSnapshot returned error: %v", err)
	}

	var reloadedGroup model.SiteUserGroup
	if err := dbpkg.GetDB().WithContext(ctx).Where("site_account_id = ? AND group_key = ?", account.ID, model.SiteDefaultGroupKey).First(&reloadedGroup).Error; err != nil {
		t.Fatalf("query reloaded group failed: %v", err)
	}
	if reloadedGroup.ModelFilterRegex != "^claude-" {
		t.Fatalf("expected model filter regex to be preserved, got %q", reloadedGroup.ModelFilterRegex)
	}

	var models []model.SiteModel
	if err := dbpkg.GetDB().WithContext(ctx).Where("site_account_id = ?", account.ID).Order("model_name ASC").Find(&models).Error; err != nil {
		t.Fatalf("query models failed: %v", err)
	}
	disabledByName := make(map[string]bool, len(models))
	for _, item := range models {
		disabledByName[item.ModelName] = item.Disabled
	}
	if disabledByName["claude-opus-5"] {
		t.Fatalf("model matching the filter must stay enabled")
	}
	if !disabledByName["gpt-4.1"] {
		t.Fatalf("model not matching the filter must be auto-disabled")
	}
}

// 没有配置正则的分组必须完全不受影响：手动停用的模型不能被每轮同步重新启用。
func TestPersistSyncSnapshotWithoutFilterKeepsManualDisabledState(t *testing.T) {
	testManualDisabledState(t, false)
}

func TestPersistSyncSnapshotAfterBackup(t *testing.T) {
	testManualDisabledState(t, true)
}

func testManualDisabledState(t *testing.T, restore bool) {
	ctx := setupProjectTestDB(t)
	_, account := createProjectionFixture(t, ctx)

	existing := model.SiteModel{
		SiteAccountID: account.ID,
		GroupKey:      model.SiteDefaultGroupKey,
		ModelName:     "gpt-4.1",
		Source:        "sync",
		RouteType:     model.SiteModelRouteTypeOpenAIChat,
		RouteSource:   model.SiteModelRouteSourceSyncInferred,
		Disabled:      true,
	}
	if err := dbpkg.GetDB().WithContext(ctx).Create(&existing).Error; err != nil {
		t.Fatalf("create existing model failed: %v", err)
	}
	seedSiteModelDisabledOverride(t, ctx, account.ID, model.SiteDefaultGroupKey, "gpt-4.1", true)
	if restore {
		dump, err := op.DBExportAll(ctx, false, false)
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(dump)
		if err != nil {
			t.Fatal(err)
		}
		var restored model.DBDump
		if err := json.Unmarshal(data, &restored); err != nil {
			t.Fatal(err)
		}
		ctx = setupProjectTestDB(t)
		if _, err := op.DBImportIncremental(ctx, &restored); err != nil {
			t.Fatal(err)
		}
		var row model.SiteModel
		if err := dbpkg.GetDB().Where("model_name = ?", "gpt-4.1").First(&row).Error; err != nil {
			t.Fatal(err)
		}
		account.ID = row.SiteAccountID
	}

	snapshot := &syncSnapshot{
		accessToken: account.AccessToken,
		groups: []model.SiteUserGroup{
			{GroupKey: model.SiteDefaultGroupKey, Name: model.SiteDefaultGroupName},
		},
		tokens: []model.SiteToken{
			{Name: "primary", Token: "key-primary", GroupKey: model.SiteDefaultGroupKey, GroupName: model.SiteDefaultGroupName, Enabled: true, Source: "sync"},
		},
		models: []model.SiteModel{
			{GroupKey: model.SiteDefaultGroupKey, ModelName: "gpt-4.1", Source: "sync", RouteType: model.SiteModelRouteTypeOpenAIChat, RouteSource: model.SiteModelRouteSourceSyncInferred},
		},
		groupResults: []siteGroupSyncResult{
			{GroupKey: model.SiteDefaultGroupKey, GroupName: model.SiteDefaultGroupName, HasKey: true, Status: siteGroupSyncStatusSynced, Authoritative: true, ModelCount: 1, Message: "同步到 1 个模型"},
		},
		status:  model.SiteExecutionStatusSuccess,
		message: "ok",
	}

	if err := persistSyncSnapshot(ctx, account.ID, snapshot); err != nil {
		t.Fatalf("persistSyncSnapshot returned error: %v", err)
	}

	var reloaded model.SiteModel
	if err := dbpkg.GetDB().WithContext(ctx).Where("site_account_id = ? AND model_name = ?", account.ID, "gpt-4.1").First(&reloaded).Error; err != nil {
		t.Fatalf("query reloaded model failed: %v", err)
	}
	if !reloaded.Disabled {
		t.Fatalf("manual disabled state must survive a sync when the group has no filter")
	}
}

// seedSiteModelDisabledOverride 写入一条用户表态，模拟用户在页面上手动停用/启用模型。
func seedSiteModelDisabledOverride(t *testing.T, ctx context.Context, accountID int, groupKey string, modelName string, disabled bool) {
	t.Helper()
	row := model.SiteModelStateOverride{
		SiteAccountID: accountID,
		GroupKey:      model.NormalizeSiteGroupKey(groupKey),
		ModelName:     modelName,
		Disabled:      disabled,
		UpdatedAt:     time.Now(),
	}
	if err := dbpkg.GetDB().WithContext(ctx).Create(&row).Error; err != nil {
		t.Fatalf("create site model override failed: %v", err)
	}
}

func loadSiteModelDisabled(t *testing.T, ctx context.Context, accountID int, groupKey string, modelName string) (bool, bool) {
	t.Helper()
	var rows []model.SiteModel
	if err := dbpkg.GetDB().WithContext(ctx).
		Where("site_account_id = ? AND group_key = ? AND model_name = ?", accountID, model.NormalizeSiteGroupKey(groupKey), modelName).
		Find(&rows).Error; err != nil {
		t.Fatalf("query site model failed: %v", err)
	}
	if len(rows) == 0 {
		return false, false
	}
	return rows[0].Disabled, true
}

// 上游少返回一个模型只是一轮抖动。停用意图存在 override 表里，与会被删掉重建的模型行
// 解耦，所以模型缺席一轮再回来时必须仍然是停用的。
func TestPersistSyncSnapshotKeepsDisabledAcrossMissingRound(t *testing.T) {
	ctx := setupProjectTestDB(t)
	_, account := createProjectionFixture(t, ctx)

	syncRound := func(modelNames ...string) {
		models := make([]model.SiteModel, 0, len(modelNames))
		for _, name := range modelNames {
			models = append(models, model.SiteModel{GroupKey: model.SiteDefaultGroupKey, ModelName: name, Source: "sync", RouteType: model.SiteModelRouteTypeOpenAIChat, RouteSource: model.SiteModelRouteSourceSyncInferred})
		}
		snapshot := &syncSnapshot{
			accessToken: account.AccessToken,
			groups:      []model.SiteUserGroup{{GroupKey: model.SiteDefaultGroupKey, Name: model.SiteDefaultGroupName}},
			tokens:      []model.SiteToken{{Name: "primary", Token: "key-primary", GroupKey: model.SiteDefaultGroupKey, GroupName: model.SiteDefaultGroupName, Enabled: true, Source: "sync"}},
			models:      models,
			groupResults: []siteGroupSyncResult{
				{GroupKey: model.SiteDefaultGroupKey, GroupName: model.SiteDefaultGroupName, HasKey: true, Status: siteGroupSyncStatusSynced, Authoritative: true, ModelCount: len(models)},
			},
			status:  model.SiteExecutionStatusSuccess,
			message: "ok",
		}
		if err := persistSyncSnapshot(ctx, account.ID, snapshot); err != nil {
			t.Fatalf("persistSyncSnapshot returned error: %v", err)
		}
	}

	syncRound("gpt-4.1", "claude-opus-5")
	if err := op.SiteModelDisabledUpdate(account.ID, model.SiteDefaultGroupKey, "gpt-4.1", true, ctx); err != nil {
		t.Fatalf("SiteModelDisabledUpdate failed: %v", err)
	}
	if disabled, ok := loadSiteModelDisabled(t, ctx, account.ID, model.SiteDefaultGroupKey, "gpt-4.1"); !ok || !disabled {
		t.Fatalf("expected gpt-4.1 to be disabled right after the manual toggle")
	}

	// 上游这一轮漏掉了 gpt-4.1：该分组是权威结果，模型行会被删除。
	syncRound("claude-opus-5")
	if _, ok := loadSiteModelDisabled(t, ctx, account.ID, model.SiteDefaultGroupKey, "gpt-4.1"); ok {
		t.Fatalf("expected gpt-4.1 row to be dropped while upstream omits it")
	}

	// 模型回来了，停用意图必须还在。
	syncRound("gpt-4.1", "claude-opus-5")
	disabled, ok := loadSiteModelDisabled(t, ctx, account.ID, model.SiteDefaultGroupKey, "gpt-4.1")
	if !ok {
		t.Fatalf("expected gpt-4.1 row to come back")
	}
	if !disabled {
		t.Fatalf("manual disabled state must survive a round where upstream omitted the model")
	}
	if otherDisabled, ok := loadSiteModelDisabled(t, ctx, account.ID, model.SiteDefaultGroupKey, "claude-opus-5"); !ok || otherDisabled {
		t.Fatalf("models without an override must stay enabled")
	}
}

// 分组被判 empty 时会清空该分组的历史模型（会话模型列表兜底一次抖动就会触发），
// 恢复后停用意图同样必须存活。
func TestPersistSyncSnapshotKeepsDisabledAcrossEmptyGroup(t *testing.T) {
	ctx := setupProjectTestDB(t)
	_, account := createProjectionFixture(t, ctx)

	vipGroup := model.SiteUserGroup{SiteAccountID: account.ID, GroupKey: "vip", Name: "VIP"}
	if err := dbpkg.GetDB().WithContext(ctx).Create(&vipGroup).Error; err != nil {
		t.Fatalf("create vip group failed: %v", err)
	}
	vipToken := model.SiteToken{SiteAccountID: account.ID, Name: "vip", Token: "key-vip", GroupKey: "vip", GroupName: "VIP", Enabled: true}
	if err := dbpkg.GetDB().WithContext(ctx).Create(&vipToken).Error; err != nil {
		t.Fatalf("create vip token failed: %v", err)
	}

	syncRound := func(vipModels ...string) {
		models := []model.SiteModel{
			{GroupKey: model.SiteDefaultGroupKey, ModelName: "gpt-4.1", Source: "sync_fallback", RouteType: model.SiteModelRouteTypeOpenAIChat, RouteSource: model.SiteModelRouteSourceSyncInferred},
		}
		for _, name := range vipModels {
			models = append(models, model.SiteModel{GroupKey: "vip", ModelName: name, Source: "sync_fallback", RouteType: model.SiteModelRouteTypeOpenAIChat, RouteSource: model.SiteModelRouteSourceSyncInferred})
		}
		vipResult := siteGroupSyncResult{GroupKey: "vip", GroupName: "VIP", HasKey: true, Status: siteGroupSyncStatusSynced, Authoritative: true, ModelCount: len(vipModels)}
		if len(vipModels) == 0 {
			vipResult.Status = siteGroupSyncStatusEmpty
			vipResult.Message = "上游当前没有可用模型，已清空该分组历史模型"
		}
		snapshot := &syncSnapshot{
			accessToken: account.AccessToken,
			groups: []model.SiteUserGroup{
				{GroupKey: model.SiteDefaultGroupKey, Name: model.SiteDefaultGroupName},
				{GroupKey: "vip", Name: "VIP"},
			},
			tokens: []model.SiteToken{
				{Name: "primary", Token: "key-primary", GroupKey: model.SiteDefaultGroupKey, GroupName: model.SiteDefaultGroupName, Enabled: true, Source: "sync"},
				{Name: "vip", Token: "key-vip", GroupKey: "vip", GroupName: "VIP", Enabled: true, Source: "sync"},
			},
			models: models,
			groupResults: []siteGroupSyncResult{
				{GroupKey: model.SiteDefaultGroupKey, GroupName: model.SiteDefaultGroupName, HasKey: true, Status: siteGroupSyncStatusSynced, Authoritative: true, ModelCount: 1},
				vipResult,
			},
			status:  model.SiteExecutionStatusSuccess,
			message: "ok",
		}
		if err := persistSyncSnapshot(ctx, account.ID, snapshot); err != nil {
			t.Fatalf("persistSyncSnapshot returned error: %v", err)
		}
	}

	syncRound("claude-opus-5")
	if err := op.SiteModelDisabledUpdate(account.ID, "vip", "claude-opus-5", true, ctx); err != nil {
		t.Fatalf("SiteModelDisabledUpdate failed: %v", err)
	}

	syncRound()
	if _, ok := loadSiteModelDisabled(t, ctx, account.ID, "vip", "claude-opus-5"); ok {
		t.Fatalf("expected the empty vip group to be cleared")
	}

	syncRound("claude-opus-5")
	disabled, ok := loadSiteModelDisabled(t, ctx, account.ID, "vip", "claude-opus-5")
	if !ok {
		t.Fatalf("expected claude-opus-5 to come back")
	}
	if !disabled {
		t.Fatalf("manual disabled state must survive an empty round for the group")
	}
}

// 分组正则是批量默认值，用户的手动开关是逐个例外，因此表态必须压过正则的两个方向。
func TestPersistSyncSnapshotOverrideBeatsGroupFilter(t *testing.T) {
	ctx := setupProjectTestDB(t)
	_, account := createProjectionFixture(t, ctx)

	group := model.SiteUserGroup{
		SiteAccountID:    account.ID,
		GroupKey:         model.SiteDefaultGroupKey,
		Name:             model.SiteDefaultGroupName,
		ModelFilterRegex: "^claude-",
	}
	if err := dbpkg.GetDB().WithContext(ctx).Create(&group).Error; err != nil {
		t.Fatalf("create group failed: %v", err)
	}
	// claude-opus-5 命中正则但被用户手动停用；gpt-4.1 未命中正则但被用户显式启用。
	seedSiteModelDisabledOverride(t, ctx, account.ID, model.SiteDefaultGroupKey, "claude-opus-5", true)
	seedSiteModelDisabledOverride(t, ctx, account.ID, model.SiteDefaultGroupKey, "gpt-4.1", false)

	snapshot := &syncSnapshot{
		accessToken: account.AccessToken,
		groups:      []model.SiteUserGroup{{GroupKey: model.SiteDefaultGroupKey, Name: model.SiteDefaultGroupName}},
		tokens:      []model.SiteToken{{Name: "primary", Token: "key-primary", GroupKey: model.SiteDefaultGroupKey, GroupName: model.SiteDefaultGroupName, Enabled: true, Source: "sync"}},
		models: []model.SiteModel{
			{GroupKey: model.SiteDefaultGroupKey, ModelName: "claude-opus-5", Source: "sync", RouteType: model.SiteModelRouteTypeOpenAIChat, RouteSource: model.SiteModelRouteSourceSyncInferred},
			{GroupKey: model.SiteDefaultGroupKey, ModelName: "gpt-4.1", Source: "sync", RouteType: model.SiteModelRouteTypeOpenAIChat, RouteSource: model.SiteModelRouteSourceSyncInferred},
			{GroupKey: model.SiteDefaultGroupKey, ModelName: "deepseek-v4", Source: "sync", RouteType: model.SiteModelRouteTypeOpenAIChat, RouteSource: model.SiteModelRouteSourceSyncInferred},
		},
		groupResults: []siteGroupSyncResult{
			{GroupKey: model.SiteDefaultGroupKey, GroupName: model.SiteDefaultGroupName, HasKey: true, Status: siteGroupSyncStatusSynced, Authoritative: true, ModelCount: 3},
		},
		status:  model.SiteExecutionStatusSuccess,
		message: "ok",
	}
	if err := persistSyncSnapshot(ctx, account.ID, snapshot); err != nil {
		t.Fatalf("persistSyncSnapshot returned error: %v", err)
	}

	if disabled, ok := loadSiteModelDisabled(t, ctx, account.ID, model.SiteDefaultGroupKey, "claude-opus-5"); !ok || !disabled {
		t.Fatalf("manual disable must beat a matching group filter")
	}
	if disabled, ok := loadSiteModelDisabled(t, ctx, account.ID, model.SiteDefaultGroupKey, "gpt-4.1"); !ok || disabled {
		t.Fatalf("manual enable must beat a non-matching group filter")
	}
	// 没有表态的模型仍然按正则走。
	if disabled, ok := loadSiteModelDisabled(t, ctx, account.ID, model.SiteDefaultGroupKey, "deepseek-v4"); !ok || !disabled {
		t.Fatalf("models without an override must still follow the group filter")
	}
}

func TestPersistSyncSnapshotReplacesOnlyAuthoritativeGroups(t *testing.T) {
	ctx := setupProjectTestDB(t)
	_, account := createProjectionFixture(t, ctx)

	vipGroup := model.SiteUserGroup{SiteAccountID: account.ID, GroupKey: "vip", Name: "VIP"}
	if err := dbpkg.GetDB().WithContext(ctx).Create(&vipGroup).Error; err != nil {
		t.Fatalf("create vip group failed: %v", err)
	}
	vipToken := model.SiteToken{SiteAccountID: account.ID, Name: "vip", Token: "key-vip", GroupKey: "vip", GroupName: "VIP", Enabled: true}
	if err := dbpkg.GetDB().WithContext(ctx).Create(&vipToken).Error; err != nil {
		t.Fatalf("create vip token failed: %v", err)
	}
	vipModel := model.SiteModel{SiteAccountID: account.ID, GroupKey: "vip", ModelName: "gpt-4o-vip-old", Source: "sync", RouteType: model.SiteModelRouteTypeOpenAIChat, RouteSource: model.SiteModelRouteSourceSyncInferred}
	if err := dbpkg.GetDB().WithContext(ctx).Create(&vipModel).Error; err != nil {
		t.Fatalf("create vip model failed: %v", err)
	}

	snapshot := &syncSnapshot{
		accessToken: account.AccessToken,
		groups: []model.SiteUserGroup{
			{GroupKey: model.SiteDefaultGroupKey, Name: model.SiteDefaultGroupName},
			{GroupKey: "vip", Name: "VIP"},
		},
		tokens: []model.SiteToken{
			{Name: "primary", Token: "key-primary-new", GroupKey: model.SiteDefaultGroupKey, GroupName: model.SiteDefaultGroupName, Enabled: true, Source: "sync"},
			{Name: "vip", Token: "key-vip-new", GroupKey: "vip", GroupName: "VIP", Enabled: true, Source: "sync"},
		},
		models: []model.SiteModel{
			{GroupKey: model.SiteDefaultGroupKey, ModelName: "gpt-4.1", Source: "sync", RouteType: model.SiteModelRouteTypeOpenAIChat, RouteSource: model.SiteModelRouteSourceSyncInferred},
		},
		groupResults: []siteGroupSyncResult{
			{GroupKey: model.SiteDefaultGroupKey, GroupName: model.SiteDefaultGroupName, HasKey: true, Status: siteGroupSyncStatusSynced, Authoritative: true, ModelCount: 1, Message: "同步到 1 个模型"},
			{GroupKey: "vip", GroupName: "VIP", HasKey: true, Status: siteGroupSyncStatusFailed, Authoritative: false, Message: "unauthorized"},
		},
		status:  model.SiteExecutionStatusPartial,
		message: "部分分组同步完成：更新 1 个分组，保留 1 个分组的历史投影",
	}

	if err := persistSyncSnapshot(ctx, account.ID, snapshot); err != nil {
		t.Fatalf("persistSyncSnapshot returned error: %v", err)
	}

	var models []model.SiteModel
	if err := dbpkg.GetDB().WithContext(ctx).Where("site_account_id = ?", account.ID).Order("group_key ASC, model_name ASC").Find(&models).Error; err != nil {
		t.Fatalf("query models failed: %v", err)
	}
	if len(models) != 2 {
		t.Fatalf("expected one refreshed default model and one preserved vip model, got %+v", models)
	}
	modelsByGroup := make(map[string][]string)
	for _, item := range models {
		modelsByGroup[item.GroupKey] = append(modelsByGroup[item.GroupKey], item.ModelName)
	}
	if len(modelsByGroup[model.SiteDefaultGroupKey]) != 1 || modelsByGroup[model.SiteDefaultGroupKey][0] != "gpt-4.1" {
		t.Fatalf("expected default group to be fully replaced, got %+v", modelsByGroup)
	}
	if len(modelsByGroup["vip"]) != 1 || modelsByGroup["vip"][0] != "gpt-4o-vip-old" {
		t.Fatalf("expected vip group to keep historical model, got %+v", modelsByGroup)
	}

	reloaded, err := op.SiteAccountGet(account.ID, context.Background())
	if err != nil {
		t.Fatalf("SiteAccountGet failed: %v", err)
	}
	if reloaded.LastSyncStatus != model.SiteExecutionStatusPartial {
		t.Fatalf("expected partial last_sync_status, got %q", reloaded.LastSyncStatus)
	}
	if reloaded.LastSyncMessage != snapshot.message {
		t.Fatalf("expected last_sync_message %q, got %q", snapshot.message, reloaded.LastSyncMessage)
	}

	var vipReloaded model.SiteUserGroup
	if err := dbpkg.GetDB().WithContext(ctx).Where("site_account_id = ? AND group_key = ?", account.ID, "vip").First(&vipReloaded).Error; err != nil {
		t.Fatalf("query vip group failed: %v", err)
	}
	if vipReloaded.ProjectionSuspended {
		t.Fatalf("expected failed vip group projection to keep historical projection active")
	}
	if vipReloaded.ModelSyncStatus != model.SiteGroupModelSyncStatusFailed {
		t.Fatalf("expected failed vip model sync status, got %q", vipReloaded.ModelSyncStatus)
	}
	if vipReloaded.ModelSyncFailureCount != 1 {
		t.Fatalf("expected vip failure count 1, got %d", vipReloaded.ModelSyncFailureCount)
	}
}

func TestPersistSyncSnapshotEmptySuspendsWithoutAdvancingSuccessTime(t *testing.T) {
	ctx := setupProjectTestDB(t)
	_, account := createProjectionFixture(t, ctx)

	previousSuccess := time.Unix(1700000000, 0)
	group := model.SiteUserGroup{
		SiteAccountID:          account.ID,
		GroupKey:               model.SiteDefaultGroupKey,
		Name:                   model.SiteDefaultGroupName,
		ModelSyncStatus:        model.SiteGroupModelSyncStatusSynced,
		LastModelSyncSuccessAt: &previousSuccess,
	}
	if err := dbpkg.GetDB().WithContext(ctx).Create(&group).Error; err != nil {
		t.Fatalf("create group failed: %v", err)
	}

	snapshot := &syncSnapshot{
		accessToken: account.AccessToken,
		groups:      []model.SiteUserGroup{{GroupKey: model.SiteDefaultGroupKey, Name: model.SiteDefaultGroupName}},
		tokens:      []model.SiteToken{{Name: "primary", Token: "key-primary", GroupKey: model.SiteDefaultGroupKey, GroupName: model.SiteDefaultGroupName, Enabled: true, Source: "sync"}},
		groupResults: []siteGroupSyncResult{
			{GroupKey: model.SiteDefaultGroupKey, GroupName: model.SiteDefaultGroupName, HasKey: true, Status: siteGroupSyncStatusEmpty, Authoritative: true, Message: "上游当前没有可用模型"},
		},
		status:  model.SiteExecutionStatusSuccess,
		message: "上游当前无可用模型，已清空历史模型",
	}
	if err := persistSyncSnapshot(ctx, account.ID, snapshot); err != nil {
		t.Fatalf("persistSyncSnapshot returned error: %v", err)
	}

	var reloaded model.SiteUserGroup
	if err := dbpkg.GetDB().WithContext(ctx).Where("site_account_id = ? AND group_key = ?", account.ID, model.SiteDefaultGroupKey).First(&reloaded).Error; err != nil {
		t.Fatalf("query reloaded group failed: %v", err)
	}
	if !reloaded.ProjectionSuspended {
		t.Fatalf("expected empty group projection to be suspended")
	}
	if reloaded.LastModelSyncSuccessAt == nil || !reloaded.LastModelSyncSuccessAt.Equal(previousSuccess) {
		t.Fatalf("expected empty sync to preserve last success time %v, got %v", previousSuccess, reloaded.LastModelSyncSuccessAt)
	}
}

// TestMergePersistedSiteTokensDemotesRevokedManualToken 复现“上游换了密钥、多次同步
// 却仍留着失效手动密钥导致健康检查 401”的问题：当上游成功枚举了该分组的密钥、但某个
// 手动密钥不在其中时，应把它降级为 masked_pending 并禁用，同时回报到 revoked 列表。
// TestMergePersistedSiteTokensRemovesRevokedManualToken 复现“上游换了密钥后旧的手动密钥
// 已失效”的情况：上游成功枚举该分组、但旧手动密钥已不在其中，同步应把它从库里移除
// （而不是降级保留一个会卡住回填校验的脱敏值），并回报供同步结果提示。分组内本轮 sync
// 带回的有效新密钥保持可用。
func TestMergePersistedSiteTokensRemovesRevokedManualToken(t *testing.T) {
	now := time.Unix(1711929600, 0)
	existing := []model.SiteToken{{
		ID:            70,
		SiteAccountID: 9,
		Name:          "GROK",
		Token:         "sk-8uvkkS5iTsstb5LBhlErROVOKED7KrZ",
		GroupKey:      "grok",
		GroupName:     "Grok 4.5 独立账号分组",
		Enabled:       true,
		ValueStatus:   model.SiteTokenValueStatusReady,
		Source:        "manual",
	}}
	incoming := []model.SiteToken{{
		Name:      "grok",
		Token:     "sk-XiZiMKurIp4HQvmAlMRSXFRESHNEWZEHL",
		GroupKey:  "grok",
		GroupName: "Grok 4.5 独立账号分组",
		Enabled:   true,
		Source:    "sync",
	}}

	merged, revoked := mergePersistedSiteTokens(9, existing, incoming, now)
	if len(revoked) != 1 {
		t.Fatalf("expected exactly one revoked manual token, got %+v", revoked)
	}
	if revoked[0].Name != "GROK" {
		t.Fatalf("expected revoked token to be the manual GROK key, got %q", revoked[0].Name)
	}

	for i := range merged {
		if merged[i].Name == "GROK" {
			t.Fatalf("expected revoked manual token to be removed, still present: %+v", merged[i])
		}
	}
	if len(merged) != 1 {
		t.Fatalf("expected only the valid sync key to remain, got %+v", merged)
	}
	if merged[0].Token != "sk-XiZiMKurIp4HQvmAlMRSXFRESHNEWZEHL" {
		t.Fatalf("expected the valid sync key to remain usable, got %q", merged[0].Token)
	}
	if merged[0].ValueStatus != model.SiteTokenValueStatusReady || !merged[0].Enabled {
		t.Fatalf("expected the remaining key to stay ready and enabled, got %+v", merged[0])
	}
}

func TestMergePersistedSiteTokensRemovesRevokedMaskedPendingManualToken(t *testing.T) {
	now := time.Unix(1711929600, 0)
	existing := []model.SiteToken{
		{
			ID:            70,
			SiteAccountID: 9,
			Name:          "GROK",
			Token:         "8uvk••••••••••7KrZ",
			GroupKey:      "Grok 4.5 独立账号分组",
			GroupName:     "Grok 4.5 独立账号分组",
			Enabled:       false,
			ValueStatus:   model.SiteTokenValueStatusMaskedPending,
			Source:        "manual",
		},
		{
			ID:            71,
			SiteAccountID: 9,
			Name:          "grok",
			Token:         "sk-XiZiMKurIp4HQvmAlMRSXFRESHNEWZEHL",
			GroupKey:      "Grok 4.5 独立账号分组",
			GroupName:     "Grok 4.5 独立账号分组",
			Enabled:       true,
			ValueStatus:   model.SiteTokenValueStatusReady,
			Source:        "sync",
		},
	}
	incoming := []model.SiteToken{{
		Name:        "grok",
		Token:       "XiZi**********ZEHL",
		GroupKey:    "Grok 4.5 独立账号分组",
		GroupName:   "Grok 4.5 独立账号分组",
		Enabled:     true,
		ValueStatus: model.SiteTokenValueStatusMaskedPending,
		Source:      "sync",
	}}

	merged, revoked := mergePersistedSiteTokens(9, existing, incoming, now)
	if len(revoked) != 1 || revoked[0].Name != "GROK" {
		t.Fatalf("expected stale masked manual token to be revoked, got %+v", revoked)
	}
	if len(merged) != 1 {
		t.Fatalf("expected only the current full token to remain, got %+v", merged)
	}
	if merged[0].Token != "sk-XiZiMKurIp4HQvmAlMRSXFRESHNEWZEHL" {
		t.Fatalf("expected current full token to remain usable, got %q", merged[0].Token)
	}
	if merged[0].ValueStatus != model.SiteTokenValueStatusReady || !merged[0].Enabled {
		t.Fatalf("expected current token to stay ready and enabled, got %+v", merged[0])
	}
}

// TestMergePersistedSiteTokensKeepsMatchingManualToken 确认手动密钥仍与上游对得上时
// （上游以掩码形式返回同一个密钥）不会被误降级。
func TestMergePersistedSiteTokensKeepsMatchingManualToken(t *testing.T) {
	now := time.Unix(1711929600, 0)
	existing := []model.SiteToken{{
		ID:            71,
		SiteAccountID: 9,
		Name:          "grok",
		Token:         "sk-XiZiMKurIp4HQvmAlMRSXFRESHNEWZEHL",
		GroupKey:      "grok",
		GroupName:     "Grok 4.5 独立账号分组",
		Enabled:       true,
		ValueStatus:   model.SiteTokenValueStatusReady,
		Source:        "manual",
	}}
	incoming := []model.SiteToken{{
		Name:        "grok",
		Token:       "XiZi**********ZEHL",
		GroupKey:    "grok",
		GroupName:   "Grok 4.5 独立账号分组",
		Enabled:     true,
		ValueStatus: model.SiteTokenValueStatusMaskedPending,
		Source:      "sync",
	}}

	merged, revoked := mergePersistedSiteTokens(9, existing, incoming, now)
	if len(revoked) != 0 {
		t.Fatalf("expected no revoked tokens when manual key still matches upstream, got %+v", revoked)
	}
	if len(merged) != 1 {
		t.Fatalf("expected exactly one merged token, got %+v", merged)
	}
	if merged[0].Token != "sk-XiZiMKurIp4HQvmAlMRSXFRESHNEWZEHL" {
		t.Fatalf("expected matching manual token to keep its full value, got %q", merged[0].Token)
	}
	if merged[0].ValueStatus != model.SiteTokenValueStatusReady {
		t.Fatalf("expected matching manual token to remain ready, got %q", merged[0].ValueStatus)
	}
}

// 站点同步是“整体删除后重建”Token 行的，重建走 Create，于是用户手动停用的密钥会被 GORM
// 的零值顶替重新写成启用，再经下一次投影传导到托管渠道的 Key 上。合并层本身是清白的
// （mergeReadyIncomingSiteToken 会把 existing.Enabled 抄给 incoming），丢掉停用状态的只有
// 落库那一步。
func TestPersistSyncSnapshotKeepsManuallyDisabledToken(t *testing.T) {
	ctx := setupProjectTestDB(t)
	_, account := createProjectionFixture(t, ctx)

	// 用户在界面上把 backup 这把密钥关掉。
	if err := dbpkg.GetDB().WithContext(ctx).
		Model(&model.SiteToken{}).
		Where("site_account_id = ? AND token = ?", account.ID, "key-backup").
		Update("enabled", false).Error; err != nil {
		t.Fatalf("disable backup token failed: %v", err)
	}

	// 上游照旧把两把密钥都报成启用状态。
	snapshot := &syncSnapshot{
		accessToken: account.AccessToken,
		groups: []model.SiteUserGroup{
			{GroupKey: model.SiteDefaultGroupKey, Name: model.SiteDefaultGroupName},
		},
		tokens: []model.SiteToken{
			{Name: "primary", Token: "key-primary", GroupKey: model.SiteDefaultGroupKey, GroupName: model.SiteDefaultGroupName, Enabled: true, Source: "sync"},
			{Name: "backup", Token: "key-backup", GroupKey: model.SiteDefaultGroupKey, GroupName: model.SiteDefaultGroupName, Enabled: true, Source: "sync"},
		},
		status:  model.SiteExecutionStatusSuccess,
		message: "ok",
	}

	if err := persistSyncSnapshot(ctx, account.ID, snapshot); err != nil {
		t.Fatalf("persistSyncSnapshot returned error: %v", err)
	}

	var reloaded []model.SiteToken
	if err := dbpkg.GetDB().WithContext(ctx).
		Where("site_account_id = ?", account.ID).
		Find(&reloaded).Error; err != nil {
		t.Fatalf("query reloaded tokens failed: %v", err)
	}
	if len(reloaded) != 2 {
		t.Fatalf("expected two tokens after sync, got %+v", reloaded)
	}
	for _, token := range reloaded {
		switch token.Token {
		case "key-primary":
			if !token.Enabled {
				t.Fatalf("启用的密钥被同步改成了停用: %+v", token)
			}
		case "key-backup":
			if token.Enabled {
				t.Fatalf("同步把用户手动停用的密钥重新启用了: %+v", token)
			}
		default:
			t.Fatalf("unexpected token after sync: %+v", token)
		}
	}
}
