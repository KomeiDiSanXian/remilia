package app

import (
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/control"
)

const preReleaseLegacyConfig679 = `
admin:
  listen: "127.0.0.1:8090"
  token: "legacy-admin-token-679"
plugins:
  lang:
    enabled: false
accounts:
  - tenant: default
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:0"}
`

const modernConfig679 = `
admin:
  listen: "127.0.0.1:8090"
  tokens:
    - {name: owner, token: "modern-owner-token-679", role: owner}
plugins:
  i18n:
    enabled: false
accounts:
  - tenant: default
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:0"}
`

// #679：v2.0 前从未发布的 plugins.lang / admin.token 别名已移除；
// --check/启动/热加载统一由 ParseConfig/ValidatePluginNames 返回可操作错误。
func TestPreReleaseConfigAliasesRemoved679(t *testing.T) {
	if _, err := ParseConfig([]byte(preReleaseLegacyConfig679)); err == nil {
		t.Fatal("legacy pre-release config accepted")
	} else if !strings.Contains(err.Error(), "token") {
		t.Fatalf("admin.token error = %v, want unknown field token", err)
	}

	adminOnly := strings.Replace(preReleaseLegacyConfig679, "plugins:\n  lang:\n    enabled: false\n", "", 1)
	if _, err := ParseConfig([]byte(adminOnly)); err == nil || !strings.Contains(err.Error(), "token") {
		t.Fatalf("admin.token ParseConfig error = %v, want unknown field token", err)
	}
	langOnly := strings.Replace(preReleaseLegacyConfig679, `  token: "legacy-admin-token-679"`+"\n", "", 1)
	if _, err := ParseConfig([]byte(langOnly)); err == nil || !strings.Contains(err.Error(), "plugins.lang was removed before v2.0") ||
		!strings.Contains(err.Error(), "plugins.i18n") {
		t.Fatalf("plugins.lang ParseConfig error = %v, want migration guidance", err)
	}
	lookup := &Config{Plugins: map[string]map[string]any{"lang": {"enabled": false}}}
	if err := lookup.ValidatePluginNames([]string{"i18n"}); err == nil || !strings.Contains(err.Error(), "plugins.i18n") {
		t.Fatalf("plugins.lang ValidatePluginNames error = %v, want migration guidance", err)
	}
	if err := lookup.ValidatePluginNames([]string{"lang", "i18n"}); err == nil {
		t.Fatal("plugins.lang accepted even when manifest registry has lang")
	}

	cfg, err := ParseConfig([]byte(modernConfig679))
	if err != nil {
		t.Fatalf("ParseConfig modern: %v", err)
	}
	if len(cfg.Admin.Tokens) != 1 || cfg.Admin.Tokens[0].Token != "modern-owner-token-679" {
		t.Fatalf("admin.tokens = %+v", cfg.Admin.Tokens)
	}
	rules, err := cfg.AdminTokenRules()
	if err != nil || len(rules) != 1 || rules[0].Name != "owner" || rules[0].Role != control.RoleOwner {
		t.Fatalf("AdminTokenRules = %+v, %v", rules, err)
	}
	if got := cfg.AdminPrimaryToken(); got != "modern-owner-token-679" {
		t.Fatalf("AdminPrimaryToken = %q", got)
	}
	if got := cfg.AdminOperatorToken(); got != "modern-owner-token-679" {
		t.Fatalf("AdminOperatorToken = %q", got)
	}
	if got := cfg.AdminViewerToken(); got != "modern-owner-token-679" {
		t.Fatalf("AdminViewerToken = %q", got)
	}
	if _, ok := cfg.Plugins["i18n"]; !ok {
		t.Fatalf("plugins.i18n missing: %+v", cfg.Plugins)
	}
}
