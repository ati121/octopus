package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestFetchModelUsesCustomModelListPath(t *testing.T) {
	const path = "/catalog/v1/models?kind=all&tag=a%2Bb&tag=c%2Fd"
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.RequestURI != path {
			t.Errorf("unexpected model list request: %s %s", request.Method, request.RequestURI)
		}
		if request.Header.Get("Authorization") != "Bearer fixture" || request.Header.Get("X-Tenant") != "catalog" {
			t.Error("missing channel credentials or custom header")
		}
		_, _ = response.Write([]byte(`{"data":[{"id":"chat"},{"id":"image","kind":"image"}]}`))
	}))
	defer server.Close()
	body := fmt.Sprintf(`{
		"type":0, "base_urls":[{"url":%q}], "model_list_path":"  %s  ", "endpoint_path":"/chat/completions",
		"keys":[{"enabled":true,"channel_key":"fixture"}], "match_regex":"^image$",
		"custom_header":[{"header_key":"X-Tenant","header_value":"catalog"}]
	}`, server.URL+"/gateway/v1", path)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/v1/channel/fetch-model", strings.NewReader(body))
	fetchModel(ctx)
	var result struct {
		Data []string `json:"data"`
	}
	if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &result) != nil || !slices.Equal(result.Data, []string{"image"}) {
		t.Fatalf("unexpected model list response: %d %s", recorder.Code, recorder.Body.String())
	}
}

func TestChannelRejectsInvalidModelListPath(t *testing.T) {
	for name, handler := range map[string]gin.HandlerFunc{"create": createChannel, "update": updateChannel, "fetch-model": fetchModel} {
		for _, path := range []string{"models", "https://other.example/v1/models", "//other.example", `/\other.example`, "/%2fother.example", "/models#part", "/models?q=%zz"} {
			body := fmt.Sprintf(`{"id":1,"model_list_path":%q}`, path)
			recorder := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(recorder)
			ctx.Request = httptest.NewRequest(http.MethodPost, "/api/v1/channel/"+name, strings.NewReader(body))
			handler(ctx)
			if recorder.Code != http.StatusBadRequest {
				t.Errorf("%s returned %d for %q, want 400", name, recorder.Code, path)
			}
		}
	}
}
