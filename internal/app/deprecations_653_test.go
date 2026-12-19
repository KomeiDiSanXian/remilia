package app

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

const legacyDeprecationConfig653 = `
admin:
  listen: "127.0.0.1:8090"
  token: "legacy-admin-token-653"
plugins:
  lang:
    enabled: false
accounts:
  - tenant: default
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:0"}
`

const modernDeprecationConfig653 = `
admin:
  listen: "127.0.0.1:8090"
  tokens:
    - {name: owner, token: "modern-owner-token-653", role: owner}
plugins:
  i18n:
    enabled: false
accounts:
  - tenant: default
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:0"}
`

func TestConfigDeprecationWarningsLegacyAliases653(t *testing.T) {
	cfg, err := ParseConfig([]byte(legacyDeprecationConfig653))
	if err != nil {
		t.Fatalf("ParseConfig legacy aliases: %v", err)
	}
	// 兼容别名仍然生效。
	if cfg.Admin.Token != "legacy-admin-token-653" {
		t.Fatalf("admin.token not preserved: %q", cfg.Admin.Token)
	}
	if _, ok := cfg.Plugins["lang"]; ok {
		t.Fatal("plugins.lang should be normalized to plugins.i18n")
	}
	if enabled, ok := cfg.Plugins["i18n"]["enabled"]; !ok || enabled != false {
		t.Fatalf("plugins.i18n after alias = %+v", cfg.Plugins["i18n"])
	}

	warnings := cfg.DeprecationWarnings()
	if len(warnings) != 2 {
		t.Fatalf("deprecation warnings = %+v, want 2", warnings)
	}
	if warnings[0].Code != "plugins.lang" || warnings[0].Path != "plugins.lang" || warnings[0].Removal != DeprecatedPluginsLangRemoval {
		t.Fatalf("plugins.lang warning = %+v", warnings[0])
	}
	if warnings[1].Code != "admin.token" || warnings[1].Path != "admin.token" || warnings[1].Removal != DeprecatedAdminTokenRemoval {
		t.Fatalf("admin.token warning = %+v", warnings[1])
	}
	for _, warning := range warnings {
		if !strings.Contains(warning.Message, "legacy") || warning.Message == "" {
			t.Fatalf("warning missing actionable message: %+v", warning)
		}
	}

	var buf bytes.Buffer
	if n := WriteDeprecationWarnings(&buf, cfg); n != 2 {
		t.Fatalf("WriteDeprecationWarnings count = %d, want 2", n)
	}
	out := buf.String()
	if strings.Count(out, "[warn] config: deprecated") != 2 {
		t.Fatalf("warning output = %q", out)
	}
	if !strings.Contains(out, DeprecatedPluginsLangRemoval) || !strings.Contains(out, DeprecatedAdminTokenRemoval) {
		t.Fatalf("warning output missing removal window: %q", out)
	}
	if strings.Contains(out, "legacy-admin-token-653") {
		t.Fatalf("warning output leaked admin token: %q", out)
	}

	// 同一配置重复解析保持相同的两条警告（幂等、不重复累积）。
	cfgAgain, err := ParseConfig([]byte(legacyDeprecationConfig653))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfgAgain.DeprecationWarnings()) != 2 || len(cfgAgain.DeprecationWarningLines()) != 2 {
		t.Fatalf("reparsed warnings = %+v", cfgAgain.DeprecationWarnings())
	}

	// 现代配置不产生任何弃用告警。
	modern, err := ParseConfig([]byte(modernDeprecationConfig653))
	if err != nil {
		t.Fatalf("ParseConfig modern: %v", err)
	}
	if warnings := modern.DeprecationWarnings(); len(warnings) != 0 {
		t.Fatalf("modern config warned: %+v", warnings)
	}
	if n := WriteDeprecationWarnings(&buf, modern); n != 0 {
		t.Fatalf("modern warnings written = %d", n)
	}
}

func TestConfigDeprecationWarningsLogAndOnlyMatchingAlias653(t *testing.T) {
	cfg, err := ParseConfig([]byte(legacyDeprecationConfig653))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	cfg.LogDeprecationWarnings(logger)
	logged := buf.String()
	if strings.Count(logged, "config: deprecated") != 2 {
		t.Fatalf("startup log warnings = %q, want 2", logged)
	}
	if !strings.Contains(logged, "plugins.lang") || !strings.Contains(logged, "admin.token") {
		t.Fatalf("startup log missing paths: %q", logged)
	}
	if strings.Contains(logged, "legacy-admin-token-653") {
		t.Fatalf("startup log leaked token: %q", logged)
	}

	// 只命中其中一个旧键时只告警一条；有效 admin.tokens 不触发 admin.token。
	onlyLang, err := ParseConfig([]byte(`
plugins:
  lang: {enabled: false}
accounts:
  - tenant: default
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:0"}
`))
	if err != nil {
		t.Fatal(err)
	}
	if warnings := onlyLang.DeprecationWarnings(); len(warnings) != 1 || warnings[0].Code != "plugins.lang" {
		t.Fatalf("only lang warnings = %+v", warnings)
	}
	onlyToken, err := ParseConfig([]byte(`
admin:
  listen: "127.0.0.1:8090"
  token: "legacy-only-token"
accounts:
  - tenant: default
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:0"}
`))
	if err != nil {
		t.Fatal(err)
	}
	if warnings := onlyToken.DeprecationWarnings(); len(warnings) != 1 || warnings[0].Code != "admin.token" {
		t.Fatalf("only token warnings = %+v", warnings)
	}
}
