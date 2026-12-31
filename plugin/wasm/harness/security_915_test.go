package harness_test

// 回归 #915：harness RunResult/CLI JSON 不泄露配置与 HTTP secret，配置轮换后更新脱敏。

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm/harness"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm/sdk"
)

func harnessSecretLeakCheck915(t *testing.T, label, text string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		if strings.Contains(text, secret) {
			t.Fatalf("%s leaked secret %q: %s", label, secret, text)
		}
		encoded, err := jsonx.Marshal(secret)
		if err != nil || len(encoded) < 2 {
			continue
		}
		escaped := string(encoded[1 : len(encoded)-1])
		if escaped != secret && strings.Contains(text, escaped) {
			t.Fatalf("%s leaked JSON-escaped secret %q: %s", label, escaped, text)
		}
	}
}

func TestHarnessRunResultRedactsSecrets915(t *testing.T) {
	const (
		secret     = "harness-secret-\"quoted\"-915"
		heuristic  = "harness-heuristic-secret-915"
		httpSecret = "harness-http-secret-915"
	)
	path := writeModule(t, sdk.Module{
		Name: "redact-915",
		HostCalls: []sdk.HostCall{
			sdk.ConfigCall(),
			sdk.StatePut("kv", "token", secret),
			sdk.AuditCall(fmt.Sprintf(`{"action":"probe","content":%q,"meta":{"token":%q}}`, heuristic, secret)),
			sdk.LogCall(1, "log "+secret),
		},
		Effects: []sdk.Effect{sdk.TextEffect("pong " + secret)},
	})
	schema := []plugin.ConfigField{
		{Key: "api_token", Type: plugin.ConfigTypeSecret},
		{Key: "service_token", Type: plugin.ConfigTypeString},
		{Key: "mode", Type: plugin.ConfigTypeString, Default: "safe"},
	}
	sess, err := harness.NewSession(context.Background(), harness.Options{
		Manifest:     manifestFor("redact-915", plugin.CapabilityConfig, plugin.CapabilityState, plugin.CapabilityAudit),
		ArtifactPath: path,
		ConfigSchema: schema,
		Config:       map[string]any{"api_token": secret, "service_token": heuristic},
		HTTPPolicy: wasm.HTTPPolicy{
			Secrets: map[string]string{"api_key": httpSecret},
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close() }()

	res, err := sess.ProcessEvent(context.Background(), sess.MockPlatform().Event(event.KindGroupMessage, "ping"))
	if err != nil {
		t.Fatalf("ProcessEvent: %v", err)
	}
	rawResult, err := jsonx.Marshal(res)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	harnessSecretLeakCheck915(t, "RunResult JSON", string(rawResult), secret, heuristic, httpSecret)
	for i, call := range res.HostCalls {
		harnessSecretLeakCheck915(t, fmt.Sprintf("HostCalls[%d]", i), call.Request+call.Response+call.Error, secret, heuristic, httpSecret)
	}
	configCall := findHostCall(res.HostCalls, wasm.HostConfig)
	if configCall == nil || !configCall.OK {
		t.Fatalf("config call = %+v", configCall)
	}
	if !strings.Contains(configCall.Response, `"api_token":"[REDACTED]"`) ||
		!strings.Contains(configCall.Response, `"service_token":"[REDACTED]"`) ||
		!strings.Contains(configCall.Response, `"mode":"safe"`) {
		t.Fatalf("config call response = %+v", configCall)
	}
	if len(res.State) != 1 || res.State[0].Key != "token" || res.State[0].Value != "[REDACTED]" {
		t.Fatalf("state snapshot = %+v, want redacted secret value", res.State)
	}
	if len(res.Effects) != 1 || len(res.Effects[0].Message.Segments) != 1 ||
		res.Effects[0].Message.Segments[0].Text != "pong [REDACTED]" {
		t.Fatalf("effects = %+v, want redacted effect text", res.Effects)
	}
	if len(res.Audits) != 1 {
		t.Fatalf("audits = %+v", res.Audits)
	}
	auditRaw, err := jsonx.Marshal(res.Audits[0])
	if err != nil {
		t.Fatalf("marshal audit: %v", err)
	}
	harnessSecretLeakCheck915(t, "audit", string(auditRaw), secret, heuristic, httpSecret)
}

func TestHarnessSecretRotationUpdatesRedaction915(t *testing.T) {
	const (
		oldSecret = "old-secret-\"v1\"-915"
		newSecret = "new-secret-\"v2\"-915"
	)
	path := writeModule(t, sdk.Module{
		Name:      "rotate-915",
		HostCalls: []sdk.HostCall{sdk.ConfigCall()},
		Effects:   []sdk.Effect{sdk.TextEffect("pong")},
	})
	schema := []plugin.ConfigField{
		{Key: "api_token", Type: plugin.ConfigTypeSecret},
		{Key: "mode", Type: plugin.ConfigTypeString, Default: "safe"},
	}
	sess, err := harness.NewSession(context.Background(), harness.Options{
		Manifest:     manifestFor("rotate-915", plugin.CapabilityConfig),
		ArtifactPath: path,
		ConfigSchema: schema,
		Config:       map[string]any{"api_token": oldSecret},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close() }()
	run := func(wantSecret string) {
		t.Helper()
		res, err := sess.ProcessEvent(context.Background(), sess.MockPlatform().Event(event.KindGroupMessage, "ping"))
		if err != nil {
			t.Fatalf("ProcessEvent: %v", err)
		}
		raw, err := jsonx.Marshal(res)
		if err != nil {
			t.Fatalf("marshal result: %v", err)
		}
		harnessSecretLeakCheck915(t, "run result", string(raw), oldSecret, newSecret)
		configCall := findHostCall(res.HostCalls, wasm.HostConfig)
		if configCall == nil || !configCall.OK || !strings.Contains(configCall.Response, `"api_token":"[REDACTED]"`) {
			t.Fatalf("config call = %+v, want redacted api_token", configCall)
		}
		harnessSecretLeakCheck915(t, "config observation", configCall.Response, wantSecret)
	}
	run(oldSecret)
	if err := sess.ReloadConfig(context.Background(), map[string]any{"api_token": newSecret, "mode": "fast"}); err != nil {
		t.Fatalf("ReloadConfig: %v", err)
	}
	run(newSecret)
	// 失败 reload 保留旧配置与旧 secret 脱敏。
	if err := sess.ReloadConfig(context.Background(), map[string]any{"api_token": newSecret, "mode": "bad", "extra": true}); err == nil {
		t.Fatal("ReloadConfig accepted invalid config")
	}
	run(newSecret)
}
