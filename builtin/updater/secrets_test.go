package updater

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGitHubClientAPITokenSecretHeaderValidationAndRedaction(t *testing.T) {
	const token = "UPDATER-API-TOKEN-SENTINEL-429"
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if r.URL.Path == "/error" || strings.HasPrefix(r.URL.RawQuery, "fail=1") {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("server echoed " + token))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"tag_name":"remilia-v2.9.0","draft":false,"prerelease":false,"assets":[]}]`))
	}))
	t.Cleanup(srv.Close)

	client := newGitHubClientWithToken(srv.URL, "KomeiDiSanXian/remilia", false, token)
	releases, err := client.listReleases(context.Background())
	if err != nil || len(releases) != 1 {
		t.Fatalf("listReleases = (%d, %v)", len(releases), err)
	}
	if gotAuth != "Bearer "+token {
		t.Fatalf("Authorization header = %q, want Bearer token", gotAuth)
	}

	// 配置解析接受 token 并拒绝换行注入。
	cfg, err := loadConfig(map[string]any{"api_token": token})
	if err != nil || cfg.apiToken != token {
		t.Fatalf("loadConfig api_token = (%q, %v)", cfg.apiToken, err)
	}
	if _, err := loadConfig(map[string]any{"api_token": "line1\nline2"}); err == nil {
		t.Fatal("api_token with newline accepted")
	}

	// 服务端错误正文若回显 token，客户端错误文本仍脱敏。
	bad := newGitHubClientWithToken(srv.URL+"?fail=1", "KomeiDiSanXian/remilia", false, token)
	_, err = bad.listReleases(context.Background())
	if err == nil {
		t.Fatal("expected HTTP error")
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("GitHub API error leaked api_token: %v", err)
	}
}
