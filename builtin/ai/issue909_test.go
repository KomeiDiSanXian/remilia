package ai

// #909: builtin AI 插件 MCP 脱敏器的敏感名称/长度策略与 JSON 转义秘密回归测试。

import (
	"net/url"
	"strings"
	"testing"
)

func issue909LowerPercentForTest(text string) string {
	raw := []byte(text)
	for i := 0; i+2 < len(raw); i++ {
		if raw[i] != '%' {
			continue
		}
		for k := i + 1; k <= i+2; k++ {
			if raw[k] >= 'A' && raw[k] <= 'F' {
				raw[k] = raw[k] - 'A' + 'a'
			}
		}
		i += 2
	}
	return string(raw)
}

func issue909URLVariantFormsForTest(secret string) []string {
	query := url.QueryEscape(secret)
	query20 := strings.ReplaceAll(query, "+", "%20")
	path := url.PathEscape(secret)
	raw := []string{
		query,
		query20,
		path,
		strings.ReplaceAll(query, "%2F", "/"),
		strings.ReplaceAll(query20, "%2F", "/"),
		strings.ReplaceAll(path, "%2F", "/"),
	}
	seen := make(map[string]bool)
	out := make([]string, 0, len(raw)*2)
	for _, variant := range raw {
		for _, form := range []string{variant, issue909LowerPercentForTest(variant)} {
			if form == "" || seen[form] {
				continue
			}
			seen[form] = true
			out = append(out, form)
		}
	}
	return out
}

func TestAIMCPRedactorSensitiveNamesLengthAndEncoding909(t *testing.T) {
	const (
		headerSecret   = "HEADER-SECRET-909"
		apiKeySecret   = "header-api-key-909"
		envSecret      = "env-token-909"
		argSecret      = "ARG SECRET/909+<&>"
		eqSecret       = "eq-secret-909"
		querySecret    = "QUERY SECRET/909+<&>"
		explicitSecret = "EXPLICIT-ENV-SECRET-437"
		longExtra      = "long-non-sensitive-value-909"
		specialSecret  = "line1\nline2\"quoted\""
		urlHeader      = "HEADER SECRET/909+<&>"
		urlEnv         = "ENV SECRET/909+<&>"
	)
	cfg, err := loadConfig(map[string]any{
		"provider": "echo",
		"mcp": map[string]any{"servers": []any{
			map[string]any{
				"name": "http",
				"url":  "https://mcp.example.invalid/rpc?access_token=" + url.QueryEscape(querySecret),
				"headers": map[string]any{
					"Authorization": "Bearer " + headerSecret,
					"X-Api-Key":     apiKeySecret,
					"X-Version":     "1",
					"X-Mode":        "prod",
					"X-Long-Note":   longExtra,
					"X-Url-Token":   urlHeader,
					"X-Max-Tokens":  "100",
				},
			},
			map[string]any{
				"name":      "local",
				"transport": "stdio",
				"command":   "helper",
				"env": map[string]any{
					"API_TOKEN":         envSecret,
					"URL_TOKEN":         urlEnv,
					"MODE":              "debug",
					"MCP_TEST_EXPLICIT": explicitSecret,
					"SPECIAL_TOKEN":     specialSecret,
					"MAX_TOKENS":        "100",
				},
				"args": []any{"--api-key", argSecret, "--token=" + eqSecret},
			},
		}},
	})
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	redactor := newSecretRedactor(cfg)

	normal := "version 1.2 is ready; mode=prod debug max_tokens 100"
	if got := redactor.redact(normal); got != normal {
		t.Fatalf("short non-sensitive values corrupted normal text: got %q, want %q", got, normal)
	}
	if got := redactor.redact("extra " + longExtra); strings.Contains(got, longExtra) || !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("long non-sensitive value not redacted: %q", got)
	}
	payload := strings.Join([]string{
		"Authorization: Bearer " + headerSecret,
		"header " + apiKeySecret + " env " + envSecret + " query " + querySecret,
		"args " + argSecret + " eq " + eqSecret + " explicit " + explicitSecret,
	}, "\n")
	redacted := redactor.redact(payload)
	for _, secret := range []string{headerSecret, apiKeySecret, envSecret, querySecret, argSecret, eqSecret, explicitSecret} {
		if strings.Contains(redacted, secret) {
			t.Fatalf("redactor leaked %q: %q", secret, redacted)
		}
	}
	if !strings.Contains(redacted, "[REDACTED]") {
		t.Fatalf("redacted payload missing marker: %q", redacted)
	}
	if got := redactor.redact("raw " + specialSecret); strings.Contains(got, "line2") || !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("raw special-character secret leaked: %q", got)
	}
	if got := redactor.redact(`{"field":"line1\nline2\"quoted\""}`); strings.Contains(got, "line2") || !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("JSON-escaped special-character secret leaked: %q", got)
	}
	for _, secret := range []string{urlHeader, urlEnv, argSecret, querySecret} {
		for _, variant := range issue909URLVariantFormsForTest(secret) {
			if got := redactor.redact("prefix " + variant + " suffix"); strings.Contains(got, variant) || !strings.Contains(got, "[REDACTED]") {
				t.Fatalf("URL/query-escaped secret variant leaked for %q: %q", secret, got)
			}
		}
	}
	for _, variant := range []string{
		strings.NewReplacer("<", `\u003c`, ">", `\u003e`, "&", `\u0026`).Replace(urlHeader),
		strings.NewReplacer("<", `\u003C`, ">", `\u003E`, "&", `\u0026`).Replace(urlHeader),
	} {
		if got := redactor.redact(`{"field":"` + variant + `"}`); strings.Contains(got, `\u003`) || strings.Contains(got, `\u0026`) ||
			!strings.Contains(got, "[REDACTED]") {
			t.Fatalf("HTML-JSON escaped header secret leaked: %q", got)
		}
	}
}
