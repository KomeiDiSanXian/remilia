package app

// Regression tests for #918: environment expansion must run on parsed YAML
// scalar nodes, preserving $VAR/${VAR} semantics while keeping YAML
// metacharacters/newlines exact and preventing structure/key injection.

import (
	"os"
	"strings"
	"testing"
)

func envConfig918(tokenLine string) string {
	return `logging:
  level: info
  format: text
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot:
      listen: "127.0.0.1:8080"
      token: ` + tokenLine + "\n"
}

func unsetEnv918(t *testing.T, name string) {
	t.Helper()
	old, existed := os.LookupEnv(name)
	if err := os.Unsetenv(name); err != nil {
		t.Fatalf("Unsetenv(%s): %v", name, err)
	}
	t.Cleanup(func() {
		if existed {
			_ = os.Setenv(name, old)
			return
		}
		_ = os.Unsetenv(name)
	})
}

func TestParseConfig918EnvScalarMetacharactersStayExact(t *testing.T) {
	const envName = "REMILIA918_VALUE"
	values := []string{
		"group #ops",
		"abc: def",
		`quoted "double" and 'single'`,
		`back\slash\nliteral`,
		"line1\nline2\nline3",
		" leading and trailing ",
		"unicode-中文-🚀",
		"yaml: [injected]\naccounts: []",
		"\n  injected: true\n",
		"#leading-comment",
		"---\nfoo: bar",
	}
	for _, value := range values {
		t.Run(strings.ReplaceAll(value, "\n", `\n`), func(t *testing.T) {
			t.Setenv(envName, value)
			forms := map[string]string{
				"unquoted-${}":       "${" + envName + "} # trailing comment",
				"unquoted-$":         "$" + envName,
				"double-quoted-${}":  `"${` + envName + `}"`,
				"single-quoted-${}":  `'${` + envName + `}'`,
				"double-with-prefix": `"prefix-${` + envName + `}-suffix"`,
			}
			for name, form := range forms {
				t.Run(name, func(t *testing.T) {
					cfg, err := ParseConfig([]byte(envConfig918(form)))
					if err != nil {
						t.Fatalf("ParseConfig(%s): %v", name, err)
					}
					if len(cfg.Accounts) != 1 || cfg.Logging.Level != "info" {
						t.Fatalf("config structure changed: accounts=%d logging=%q", len(cfg.Accounts), cfg.Logging.Level)
					}
					want := value
					if name == "double-with-prefix" {
						want = "prefix-" + value + "-suffix"
					}
					if got := cfg.Accounts[0].OneBot.Token; got != want {
						t.Fatalf("token = %q, want exact %q", got, want)
					}
				})
			}
		})
	}
}

func TestParseConfig918EnvMissingAndEmptyExpandToEmptyScalar(t *testing.T) {
	const missingName = "REMILIA918_DEFINITELY_MISSING_VAR_918"
	unsetEnv918(t, missingName)
	const emptyName = "REMILIA918_EMPTY_VALUE"
	t.Setenv(emptyName, "")

	for _, name := range []string{missingName, emptyName} {
		t.Run(name, func(t *testing.T) {
			for _, form := range []string{"${" + name + "}", "$" + name, `"${` + name + `}"`} {
				cfg, err := ParseConfig([]byte(envConfig918(form)))
				if err != nil {
					t.Fatalf("ParseConfig(%q): %v", form, err)
				}
				if got := cfg.Accounts[0].OneBot.Token; got != "" {
					t.Fatalf("token = %q, want empty string", got)
				}
			}
		})
	}
}

func TestParseConfig918EnvPreservesSinglePassAndTypeResolution(t *testing.T) {
	const (
		outer = "REMILIA918_OUTER"
		inner = "REMILIA918_INNER"
		burst = "REMILIA918_BURST"
		rate  = "REMILIA918_RATE"
		flag  = "REMILIA918_FLAG"
		key   = "REMILIA918_KEY"
	)
	t.Setenv(outer, "$"+inner)
	t.Setenv(inner, "must-not-be-recursively-expanded")
	cfg, err := ParseConfig([]byte(envConfig918("${" + outer + "}")))
	if err != nil {
		t.Fatalf("ParseConfig outer: %v", err)
	}
	if got := cfg.Accounts[0].OneBot.Token; got != "$"+inner {
		t.Fatalf("token = %q, want single-pass %q", got, "$"+inner)
	}

	// 未加引号的普通标量仍按原 YAML 解析器语义解析数字/布尔值。
	t.Setenv(burst, "7")
	t.Setenv(rate, "2.5")
	t.Setenv(flag, "true")
	t.Setenv(key, "level")
	typed := `logging:
  $` + key + `: info
  add_source: ${` + flag + `}
qos:
  burst: ${` + burst + `}
  per_second: ${` + rate + `}
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot:
      listen: "127.0.0.1:8080"
`
	typedCfg, err := ParseConfig([]byte(typed))
	if err != nil {
		t.Fatalf("ParseConfig typed: %v", err)
	}
	if typedCfg.QoS.Burst != 7 || typedCfg.QoS.PerSecond != 2.5 || !typedCfg.Logging.AddSource {
		t.Fatalf("typed env scalars = burst=%d rate=%v add_source=%v", typedCfg.QoS.Burst, typedCfg.QoS.PerSecond, typedCfg.Logging.AddSource)
	}
	if typedCfg.Logging.Level != "info" {
		t.Fatalf("env mapping key did not expand: logging.level=%q", typedCfg.Logging.Level)
	}
}

func TestParseConfig918EnvAnchorAliasExpandedOnce(t *testing.T) {
	const (
		anchorEnv = "REMILIA918_ANCHOR"
		innerEnv  = "REMILIA918_ANCHOR_INNER"
	)
	t.Setenv(anchorEnv, "$"+innerEnv+"-a # b: c\nline2")
	t.Setenv(innerEnv, "DO-NOT-RESCAN")
	body := `accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot:
      listen: "127.0.0.1:8080"
      token: &tok ${` + anchorEnv + `}
  - tenant: default
    platform: onebot
    account: "10002"
    onebot:
      listen: "127.0.0.1:8081"
      token: *tok
`
	cfg, err := ParseConfig([]byte(body))
	if err != nil {
		t.Fatalf("ParseConfig anchor/alias: %v", err)
	}
	want := "$" + innerEnv + "-a # b: c\nline2"
	for i, acct := range cfg.Accounts {
		if got := acct.OneBot.Token; got != want {
			t.Fatalf("accounts[%d].onebot.token = %q, want %q", i, got, want)
		}
	}
}

func TestCollectConfigSecretsFromYAML918EnvMetacharacters(t *testing.T) {
	const (
		envName = "REMILIA918_SECRET"
		secret  = "secret # value: with\nnewline"
	)
	t.Setenv(envName, secret)
	raw := []byte(envConfig918("${" + envName + "}"))
	secrets := CollectConfigSecretsFromYAML(raw)
	if !containsString(secrets, secret) {
		t.Fatalf("CollectConfigSecretsFromYAML missing env secret %q: %v", secret, secrets)
	}
}
