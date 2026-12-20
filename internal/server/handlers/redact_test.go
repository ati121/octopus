package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bestruirui/octopus/internal/db"
	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/gin-gonic/gin"
)

func TestSetSettingRejectsRedactHMACKey(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/setting/set", strings.NewReader(`{"key":"`+string(model.SettingKeyRedactHMACKey)+`","value":"abc"}`))
	setSetting(c)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for redact_hmac_key write, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestRedactPreviewHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// Valid preview with sample secret
	secret := "sk-" + "proj-handlertestsecret1234567890"
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/setting/redact-preview", strings.NewReader(`{"text":"key=`+secret+`"}`))
	redactPreview(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Data struct {
			Masked string `json:"masked"`
			Hits   []any  `json:"hits"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if strings.Contains(payload.Data.Masked, secret) || len(payload.Data.Hits) != 1 {
		t.Fatalf("unexpected preview payload: %+v", payload.Data)
	}

	// Invalid custom regex rule -> 400
	rec = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/setting/redact-preview", strings.NewReader(`{"text":"hi","rules":[{"kind":"BAD","pattern":"[unclosed"}]}`))
	redactPreview(c)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid regex rule, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestAPIKeyRedactModeUpdate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	if err := db.InitDB("sqlite", filepath.Join(t.TempDir(), "redact.db"), false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	key := model.APIKey{Name: "before", APIKey: "test-redact-mode", Enabled: true, RedactMode: "on"}
	if err := op.APIKeyCreate(&key, t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ field, want string }{
		{``, "on"},
		{`,"redact_mode":"off"`, "off"},
		{``, "off"},
		{`,"redact_mode":"inherit"`, ""},
		{`,"redact_mode":"on"`, "on"},
		{`,"redact_mode":""`, ""},
	} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		body := fmt.Sprintf(`{"id":%d,"name":"after","enabled":true%s}`, key.ID, tc.field)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/apikey/update", strings.NewReader(body))
		updateAPIKey(c)
		got, err := op.APIKeyGet(key.ID, t.Context())
		if rec.Code != http.StatusOK || err != nil || got.Name != "after" || got.RedactMode != tc.want {
			t.Fatalf("field %q: status %d, mode %q, want %q (%v)", tc.field, rec.Code, got.RedactMode, tc.want, err)
		}
	}
}

func TestChannelAndAPIKeyRejectInvalidRedactMode(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for name, fn := range map[string]gin.HandlerFunc{
		"channel-create": createChannel,
		"channel-update": updateChannel,
	} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/channel/"+name, strings.NewReader(`{"id":1,"name":"ch","redact_mode":"invalid"}`))
		fn(c)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s expected 400 for invalid redact_mode, got %d %s", name, rec.Code, rec.Body.String())
		}
	}

	for name, fn := range map[string]gin.HandlerFunc{
		"apikey-create": createAPIKey,
		"apikey-update": updateAPIKey,
	} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/apikey/"+name, strings.NewReader(`{"id":1,"name":"k","redact_mode":"bogus"}`))
		fn(c)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s expected 400 for invalid redact_mode, got %d %s", name, rec.Code, rec.Body.String())
		}
	}
}
