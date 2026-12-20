package op

import (
	"archive/zip"
	"bytes"
	"io/fs"
	"testing"

	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/transformer/outbound"
)

func TestRedactSettingsAtomicSaveAndBackup(t *testing.T) {
	ctx := setupBackupTestDB(t)
	if err := settingRefreshCache(ctx); err != nil {
		t.Fatal(err)
	}
	key, err := SettingGetString(model.SettingKeyRedactHMACKey)
	if err != nil || key == "" {
		t.Fatal("missing internal key")
	}
	enable := model.Setting{Key: model.SettingKeyRedactEnabled, Value: "true"}
	invalid := model.Setting{Key: model.SettingKeyRedactRules, Value: `[{"kind":"ID","pattern":"("}]`}
	internal := model.Setting{Key: model.SettingKeyRedactHMACKey, Value: "ignored-on-import"}
	for _, bad := range []model.Setting{invalid, internal, enable} {
		if err := SaveRedactSettings(ctx, []model.Setting{enable, bad}); err == nil {
			t.Fatalf("accepted invalid batch for %s", bad.Key)
		}
		if redactConfigPtr.Load().enabled {
			t.Fatal("invalid batch published")
		}
	}
	if _, err := DBImportIncremental(ctx, &model.DBDump{Settings: []model.Setting{enable, invalid}}); err == nil {
		t.Fatal("invalid import accepted")
	}
	if err := settingRefreshCache(ctx); err != nil {
		t.Fatal(err)
	}
	if on, err := SettingGetBool(enable.Key); err != nil || on {
		t.Fatal("invalid batch partially persisted")
	}
	if _, err := DBImportIncremental(ctx, &model.DBDump{Settings: []model.Setting{enable, internal}}); err != nil {
		t.Fatal(err)
	}
	if err := settingRefreshCache(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := SettingGetString(internal.Key); err != nil || got != key || !redactConfigPtr.Load().enabled {
		t.Fatal("backup import did not preserve local key and import public settings")
	}
	var buf bytes.Buffer
	if err := DBExportZip(ctx, &buf, false, false); err != nil {
		t.Fatal(err)
	}
	archive, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	data, err := fs.ReadFile(archive, "settings.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte(enable.Key)) || bytes.Contains(data, []byte(internal.Key)) || bytes.Contains(data, []byte(key)) {
		t.Fatal("unexpected settings in ZIP backup")
	}
}

func TestRedactPolicyPrecedenceAndAPIKeyRefresh(t *testing.T) {
	ctx := setupBackupTestDB(t)
	if err := settingRefreshCache(ctx); err != nil {
		t.Fatal(err)
	}
	if err := SaveRedactSettings(ctx, []model.Setting{
		{Key: model.SettingKeyRedactEnabled, Value: "false"},
		{Key: model.SettingKeyRedactSecrets, Value: "false"},
		{Key: model.SettingKeyRedactPlaceholderNote, Value: "false"},
	}); err != nil {
		t.Fatal(err)
	}
	k := model.APIKey{Name: "privacy-test", APIKey: "local-policy-fixture", Enabled: true, RedactMode: "off"}
	if err := APIKeyCreate(&k, ctx); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"off", "on", ""} {
		k.RedactMode = mode
		if err := APIKeyUpdate(&k, ctx); err != nil {
			t.Fatal(err)
		}
		if err := apiKeyRefreshCache(ctx); err != nil {
			t.Fatal(err)
		}
		got, err := APIKeyGetByAPIKey(k.APIKey, ctx)
		if err != nil || got.RedactMode != mode {
			t.Fatalf("cached mode = %q, want %q (%v)", got.RedactMode, mode, err)
		}
		for ch, want := range map[model.ChannelRedactMode]bool{"on": true, "off": false, "inherit": mode == "on"} {
			on, opts, note := RedactEffectiveOptions(ch, got.RedactMode)
			if on != want || opts.Secrets != want || note {
				t.Fatalf("channel=%q key=%q: enabled=%v secrets=%v note=%v", ch, mode, on, opts.Secrets, note)
			}
		}
	}
}

func TestRedactChannelSettingsIndependentAfterReload(t *testing.T) {
	ctx := setupBackupTestDB(t)
	if err := settingRefreshCache(ctx); err != nil {
		t.Fatal(err)
	}
	a := model.Channel{Name: "manual-a", Enabled: true}
	b := model.Channel{Name: "manual-b", Enabled: true, RedactMode: model.ChannelRedactModeOff}
	for _, ch := range []*model.Channel{&a, &b} {
		if err := ChannelCreate(ch, ctx); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want model.ChannelRedactMode) {
		t.Helper()
		if err := channelRefreshCache(ctx); err != nil {
			t.Fatal(err)
		}
		for id, mode := range map[int]model.ChannelRedactMode{a.ID: want, b.ID: model.ChannelRedactModeOff} {
			ch, err := ChannelGetForModel(id, "demo", ctx)
			if err != nil {
				t.Fatal(err)
			}
			if ch.RedactMode != mode {
				t.Fatalf("channel %d: mode %q, want %q", id, ch.RedactMode, mode)
			}
		}
	}
	check(model.ChannelRedactModeInherit)
	for _, mode := range []model.ChannelRedactMode{model.ChannelRedactModeOn, model.ChannelRedactModeInherit} {
		if _, err := ChannelUpdate(&model.ChannelUpdateRequest{ID: a.ID, RedactMode: &mode}, ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := ChannelUpdate(&model.ChannelUpdateRequest{ID: a.ID, SkipHealthProbe: new(true)}, ctx); err != nil {
			t.Fatal(err)
		}
		check(mode)
	}
}

func TestRedactSettingsHiddenHMACAndPreviewDryRun(t *testing.T) {
	ctx := setupBackupTestDB(t)
	if err := settingRefreshCache(ctx); err != nil {
		t.Fatalf("settingRefreshCache: %v", err)
	}
	if key, err := SettingGetString(model.SettingKeyRedactHMACKey); err != nil || key == "" {
		t.Fatal("missing internal redaction key")
	}

	// SettingList must never expose redact_hmac_key.
	list, err := SettingList(ctx)
	if err != nil {
		t.Fatalf("SettingList: %v", err)
	}
	for _, s := range list {
		if s.Key == model.SettingKeyRedactHMACKey {
			t.Fatalf("redact_hmac_key must not be exposed by SettingList")
		}
	}

	// DBExportAll must never export redact_hmac_key.
	dump, err := DBExportAll(ctx, false, false)
	if err != nil {
		t.Fatalf("DBExportAll: %v", err)
	}
	for _, s := range dump.Settings {
		if s.Key == model.SettingKeyRedactHMACKey {
			t.Fatalf("redact_hmac_key must not be exported in DB dump")
		}
	}

	// Preview and relay use the same key but never share mappings.
	secret := "sk-" + "proj-previewonlysecret1234567890"
	res := RedactPreview(RedactPreviewRequest{Text: "token=" + secret})
	if len(res.Hits) != 1 || res.Masked == "token="+secret {
		t.Fatalf("unexpected preview result: %+v", res)
	}
	v := NewRedactVault()
	if v.HasEntries() || v.Placeholder("API_KEY", "", secret, false) != res.Hits[0].Placeholder {
		t.Fatal("preview must be isolated and deterministic")
	}
	if _, ok := NewRedactVault().Lookup(res.Hits[0].Placeholder); ok {
		t.Fatal("another request resolved a previous mapping")
	}

	// Channel RedactMode create & update persistence
	ch := &model.Channel{
		Name:       "redact-ch",
		Type:       outbound.OutboundTypeOpenAIChat,
		Enabled:    true,
		RedactMode: model.ChannelRedactModeOn,
		BaseUrls:   []model.BaseUrl{{URL: "https://example.com/v1"}},
		Keys:       []model.ChannelKey{{Enabled: true, ChannelKey: "k"}},
	}
	if err := ChannelCreate(ch, ctx); err != nil {
		t.Fatalf("ChannelCreate: %v", err)
	}
	got, err := ChannelGet(ch.ID, ctx)
	if err != nil || got.RedactMode != model.ChannelRedactModeOn {
		t.Fatalf("ChannelGet RedactMode=%q err=%v", got.RedactMode, err)
	}
	off := model.ChannelRedactModeOff
	updated, err := ChannelUpdate(&model.ChannelUpdateRequest{ID: ch.ID, RedactMode: &off}, ctx)
	if err != nil || updated.RedactMode != model.ChannelRedactModeOff {
		t.Fatalf("ChannelUpdate RedactMode=%q err=%v", updated.RedactMode, err)
	}
}
