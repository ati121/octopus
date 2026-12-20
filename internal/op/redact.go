package op

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/bestruirui/octopus/internal/db"
	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/redact"
	"github.com/bestruirui/octopus/internal/utils/log"
)

type redactConfigSnapshot struct {
	key             []byte
	enabled         bool
	placeholderNote bool
	opts            redact.Options
}

var (
	redactConfigMu  sync.Mutex
	redactConfigPtr atomic.Pointer[redactConfigSnapshot]
)

func init() {
	redactConfigPtr.Store(&redactConfigSnapshot{
		enabled:         false,
		placeholderNote: true,
		opts:            redact.Options{Secrets: true},
	})
}

// NewRedactVault shares only the key. A response may resolve mappings created
// for its own outbound attempt, never those of another request or preview.
func NewRedactVault() *redact.Vault {
	return redact.NewVault(redactConfigPtr.Load().key)
}

func loadOrInitRedactHMACKey() []byte {
	raw, err := SettingGetString(model.SettingKeyRedactHMACKey)
	if err == nil && strings.TrimSpace(raw) != "" {
		if decoded, decErr := base64.RawURLEncoding.DecodeString(strings.TrimSpace(raw)); decErr == nil && len(decoded) >= 16 {
			return decoded
		}
		return []byte(raw)
	}
	buf := make([]byte, 32)
	if _, rErr := rand.Read(buf); rErr != nil {
		return nil
	}
	encoded := base64.RawURLEncoding.EncodeToString(buf)
	if _, exists := settingCache.Get(model.SettingKeyRedactHMACKey); exists {
		if setErr := SettingSetString(model.SettingKeyRedactHMACKey, encoded); setErr != nil {
			log.Warnf("failed to persist redact HMAC key: %v", setErr)
		}
	}
	return buf
}

func isRedactSettingKey(key model.SettingKey) bool {
	switch key {
	case model.SettingKeyRedactEnabled,
		model.SettingKeyRedactSecrets,
		model.SettingKeyRedactPersonal,
		model.SettingKeyRedactKinds,
		model.SettingKeyRedactWords,
		model.SettingKeyRedactWordsAnyCase,
		model.SettingKeyRedactWordsWhole,
		model.SettingKeyRedactRules,
		model.SettingKeyRedactAllow,
		model.SettingKeyRedactActions,
		model.SettingKeyRedactPlaceholderNote:
		return true
	default:
		return false
	}
}

// SaveRedactSettings validates the entire form before one database upsert and
// publishes one complete configuration to concurrent relay requests.
func SaveRedactSettings(ctx context.Context, settings []model.Setting) error {
	if len(settings) == 0 {
		return fmt.Errorf("empty redaction settings")
	}
	seen := make(map[model.SettingKey]bool)
	for _, s := range settings {
		if !isRedactSettingKey(s.Key) || seen[s.Key] {
			return fmt.Errorf("invalid or duplicate redaction setting: %s", s.Key)
		}
		seen[s.Key] = true
	}
	redactConfigMu.Lock()
	defer redactConfigMu.Unlock()
	if _, err := createUpsertSettings(db.GetDB().WithContext(ctx), settings); err != nil {
		return err
	}
	for _, s := range settings {
		settingCache.Set(s.Key, s.Value)
	}
	loadRedactSettingsLocked()
	return nil
}

func loadRedactSettingsLocked() {
	enabled, _ := SettingGetBool(model.SettingKeyRedactEnabled)
	secrets, err := SettingGetBool(model.SettingKeyRedactSecrets)
	if err != nil {
		secrets = true
	}
	personal, _ := SettingGetBool(model.SettingKeyRedactPersonal)
	wordsAnyCase, _ := SettingGetBool(model.SettingKeyRedactWordsAnyCase)
	wordsWhole, _ := SettingGetBool(model.SettingKeyRedactWordsWhole)
	note, err := SettingGetBool(model.SettingKeyRedactPlaceholderNote)
	if err != nil {
		note = true
	}

	var kinds map[string]bool
	if raw, err := SettingGetString(model.SettingKeyRedactKinds); err == nil && raw != "" {
		_ = json.Unmarshal([]byte(raw), &kinds)
	}
	var words []string
	if raw, err := SettingGetString(model.SettingKeyRedactWords); err == nil && raw != "" {
		_ = json.Unmarshal([]byte(raw), &words)
	}
	var rules []redact.CustomRule
	if raw, err := SettingGetString(model.SettingKeyRedactRules); err == nil && raw != "" {
		_ = json.Unmarshal([]byte(raw), &rules)
	}
	var allow []string
	if raw, err := SettingGetString(model.SettingKeyRedactAllow); err == nil && raw != "" {
		_ = json.Unmarshal([]byte(raw), &allow)
	}
	var actions map[string]string
	if raw, err := SettingGetString(model.SettingKeyRedactActions); err == nil && raw != "" {
		_ = json.Unmarshal([]byte(raw), &actions)
	}

	redactConfigPtr.Store(&redactConfigSnapshot{
		key:             loadOrInitRedactHMACKey(),
		enabled:         enabled,
		placeholderNote: note,
		opts: redact.Options{
			Secrets:      secrets,
			Personal:     personal,
			Kinds:        kinds,
			Words:        words,
			WordsAnyCase: wordsAnyCase,
			WordsWhole:   wordsWhole,
			Rules:        rules,
			Allow:        allow,
			Actions:      actions,
		},
	})
}

// RedactEffectiveOptions resolves the effective redaction policy for a single
// outbound attempt.
//
// Precedence: Channel (on/off) > API Key (on/off) > Global redact_enabled.
// When forced on by Channel or API Key while all individual rule toggles are
// disabled, Secrets masking is enabled by default so forced redaction is never
// silently a no-op.
func RedactEffectiveOptions(channelMode model.ChannelRedactMode, apiKeyMode string) (enabled bool, opts redact.Options, injectNote bool) {
	snap := redactConfigPtr.Load()
	if snap == nil {
		return false, redact.Options{}, false
	}

	forced := false
	switch channelMode.Normalize() {
	case model.ChannelRedactModeOff:
		return false, redact.Options{}, false
	case model.ChannelRedactModeOn:
		enabled = true
		forced = true
	default:
		switch strings.ToLower(strings.TrimSpace(apiKeyMode)) {
		case "off":
			return false, redact.Options{}, false
		case "on":
			enabled = true
			forced = true
		default:
			enabled = snap.enabled
		}
	}
	if !enabled {
		return false, redact.Options{}, false
	}

	opts = snap.opts
	if forced && !opts.Active() {
		opts.Secrets = true
	}
	if !opts.Active() {
		return false, redact.Options{}, false
	}
	return true, opts, snap.placeholderNote
}

// RedactLogOptions protects the log before routing, including retries and
// cancellation. A channel override takes priority even if the caller opts out.
func RedactLogOptions(group model.Group, apiKeyMode string) (redact.Options, bool) {
	for _, item := range group.Items {
		ch, ok := channelCache.Get(item.ChannelID)
		if !ok || !ch.Enabled {
			continue
		}
		if enabled, opts, _ := RedactEffectiveOptions(ch.RedactMode, apiKeyMode); enabled {
			return opts.ForLog(), true
		}
	}
	return redact.Options{}, false
}

// RedactPreviewRequest is the payload for POST /api/v1/setting/redact-preview.
type RedactPreviewRequest struct {
	Text         string              `json:"text"`
	Secrets      *bool               `json:"secrets,omitempty"`
	Personal     *bool               `json:"personal,omitempty"`
	Kinds        map[string]bool     `json:"kinds,omitempty"`
	Words        []string            `json:"words,omitempty"`
	WordsAnyCase *bool               `json:"words_any_case,omitempty"`
	WordsWhole   *bool               `json:"words_whole,omitempty"`
	Rules        []redact.CustomRule `json:"rules,omitempty"`
	Allow        []string            `json:"allow,omitempty"`
	Actions      map[string]string   `json:"actions,omitempty"`
}

// RedactPreviewResponse is the dry-run result returned to the Settings UI.
type RedactPreviewResponse struct {
	Masked  string       `json:"masked"`
	Hits    []redact.Hit `json:"hits"`
	Blocked bool         `json:"blocked"`
	Global  bool         `json:"global_enabled"`
}

// RedactPreview runs a side-effect-free dry-run preview against sample text.
func RedactPreview(req RedactPreviewRequest) RedactPreviewResponse {
	snap := redactConfigPtr.Load()
	opts := redact.Options{Secrets: true}
	globalOn := false
	if snap != nil {
		opts = snap.opts
		globalOn = snap.enabled
	}
	if req.Secrets != nil {
		opts.Secrets = *req.Secrets
	}
	if req.Personal != nil {
		opts.Personal = *req.Personal
	}
	if req.Kinds != nil {
		opts.Kinds = req.Kinds
	}
	if req.Words != nil {
		opts.Words = req.Words
	}
	if req.WordsAnyCase != nil {
		opts.WordsAnyCase = *req.WordsAnyCase
	}
	if req.WordsWhole != nil {
		opts.WordsWhole = *req.WordsWhole
	}
	if req.Rules != nil {
		opts.Rules = req.Rules
	}
	if req.Allow != nil {
		opts.Allow = req.Allow
	}
	if req.Actions != nil {
		opts.Actions = req.Actions
	}
	opts.DryRun = true
	masked, hits, err := redact.MaskText(NewRedactVault(), req.Text, opts)
	_, blocked := redact.IsBlocked(err)
	if hits == nil {
		hits = []redact.Hit{}
	}
	return RedactPreviewResponse{
		Masked:  masked,
		Hits:    redact.AggregateHits(hits),
		Blocked: blocked,
		Global:  globalOn,
	}
}
