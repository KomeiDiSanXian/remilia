package wasm

// 回归 #915：WASM 宿主观察记录/配置快照/错误/日志/审计的 secret 脱敏。

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func jsonEscapedContent915(t *testing.T, value string) string {
	t.Helper()
	data, err := jsonx.Marshal(value)
	if err != nil {
		t.Fatalf("marshal secret: %v", err)
	}
	if len(data) < 2 {
		t.Fatalf("unexpected JSON string %q", data)
	}
	return string(data[1 : len(data)-1])
}

func assertNoSecret915(t *testing.T, label, text string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		if strings.Contains(text, secret) {
			t.Fatalf("%s leaked secret %q: %s", label, secret, text)
		}
		if escaped := jsonEscapedContent915(t, secret); escaped != secret && strings.Contains(text, escaped) {
			t.Fatalf("%s leaked JSON-escaped secret %q: %s", label, escaped, text)
		}
	}
}

func TestHostCallObserverRedactsConfigAndPayloadSecrets915(t *testing.T) {
	const (
		cfgSecret       = "cfg-secret-\"quoted\"-915"
		heuristicSecret = "heuristic-secret-915"
		httpSecret      = "http-secret-915"
	)
	ctx := context.Background()
	store := state.NewMemory()
	putReq, err := jsonx.Marshal(map[string]any{
		"op":        "put",
		"namespace": "demo",
		"key":       "k",
		"value":     cfgSecret,
	})
	if err != nil {
		t.Fatalf("marshal put request: %v", err)
	}
	auditReq, err := jsonx.Marshal(map[string]any{
		"action":  "plugin.probe",
		"content": "content " + heuristicSecret,
		"user_id": "u1",
		"chat_id": "c1",
		"meta":    map[string]any{"token": cfgSecret},
	})
	if err != nil {
		t.Fatalf("marshal audit request: %v", err)
	}
	path, layouts := writeHostCallFixture(t, fixtureOptions{logText: "log " + cfgSecret},
		hostCallSpec{Function: HostConfig, Request: `{}`},
		hostCallSpec{Function: HostState, Request: string(putReq)},
		hostCallSpec{Function: HostState, Request: `{"op":"get","namespace":"demo","key":"k"}`},
		hostCallSpec{Function: HostAudit, Request: string(auditReq)},
	)
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	var observed []HostCall
	var audits []plugin.AuditRecord
	p, err := New(ctx, path, manifestWithCapabilities("observer-915", plugin.ScopeAccount,
		plugin.CapabilityConfig, plugin.CapabilityState, plugin.CapabilityAudit), Options{
		Logger: logger,
		State:  store,
		Audit:  func(rec plugin.AuditRecord) { audits = append(audits, rec) },
		ConfigSchema: []plugin.ConfigField{
			{Key: "api_token", Type: plugin.ConfigTypeSecret},
			{Key: "mode", Type: plugin.ConfigTypeString},
		},
		Config: map[string]any{
			"api_token":       cfgSecret,
			"mode":            "safe",
			"service_token":   heuristicSecret,
			"unrelated_plain": "visible",
		},
		HTTPPolicy: HTTPPolicy{Secrets: map[string]string{"api_key": httpSecret}},
		HostCallObserver: func(call HostCall) {
			observed = append(observed, call)
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })

	// 直接调用 handleConfig 也不得返回真实 secret（不只依赖响应层脱敏）。
	directConfig, herr := p.handleConfig(ctx, []byte(`{}`))
	if herr != nil {
		t.Fatalf("handleConfig: %v", herr)
	}
	directJSON, err := jsonx.Marshal(directConfig)
	if err != nil {
		t.Fatalf("marshal direct config: %v", err)
	}
	assertNoSecret915(t, "handleConfig result", string(directJSON), cfgSecret, heuristicSecret, httpSecret)
	if !strings.Contains(string(directJSON), `"api_token":"[REDACTED]"`) || !strings.Contains(string(directJSON), `"unrelated_plain":"visible"`) {
		t.Fatalf("direct config redaction = %s", directJSON)
	}
	if bytes.Contains(p.configJSON, []byte(cfgSecret)) || bytes.Contains(p.configJSON, []byte(heuristicSecret)) {
		t.Fatalf("config snapshot leaked secret: %s", p.configJSON)
	}

	if _, err := p.Handle(ctx, testEvent()); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(observed) != len(layouts)+2 { // host_now + host_log + 能力调用
		t.Fatalf("observed calls = %d, want %d: %+v", len(observed), len(layouts)+2, observed)
	}
	for _, call := range observed {
		assertNoSecret915(t, "observer request", call.Request, cfgSecret, heuristicSecret, httpSecret)
		assertNoSecret915(t, "observer response", call.Response, cfgSecret, heuristicSecret, httpSecret)
		assertNoSecret915(t, "observer error", call.Error, cfgSecret, heuristicSecret, httpSecret)
	}

	configOut := readHostCallOutcome(t, p, layouts[0])
	configResult := requireOutcomeOK(t, configOut)
	if configResult["api_token"] != "[REDACTED]" || configResult["mode"] != "safe" ||
		configResult["service_token"] != "[REDACTED]" || configResult["unrelated_plain"] != "visible" {
		t.Fatalf("guest config result = %+v", configResult)
	}
	assertNoSecret915(t, "guest config raw", string(configOut.Raw), cfgSecret, heuristicSecret, httpSecret)

	stateGet := readHostCallOutcome(t, p, layouts[2])
	stateResult := requireOutcomeOK(t, stateGet)
	if stateResult["value"] != "[REDACTED]" {
		t.Fatalf("guest state get = %+v, want redacted secret", stateResult)
	}
	assertNoSecret915(t, "guest state raw", string(stateGet.Raw), cfgSecret, heuristicSecret, httpSecret)
	assertNoSecret915(t, "state observer response", observed[4].Response, cfgSecret, heuristicSecret, httpSecret)

	if len(audits) != 1 {
		t.Fatalf("audits = %+v, want 1", audits)
	}
	auditJSON, err := jsonx.Marshal(audits[0])
	if err != nil {
		t.Fatalf("marshal audit: %v", err)
	}
	assertNoSecret915(t, "audit record", string(auditJSON), cfgSecret, heuristicSecret, httpSecret)
	assertNoSecret915(t, "logs", logs.String(), cfgSecret, heuristicSecret, httpSecret)
}

type secretErrorGetStore915 struct {
	state.Store
	secret string
}

func (s *secretErrorGetStore915) Get(context.Context, string, string) ([]byte, error) {
	return nil, errors.New("backend failed while reading " + s.secret)
}

func TestHostCallObserverRedactsErrorSecrets915(t *testing.T) {
	const secret = "error-secret-\"quoted\"-915"
	path, layouts := writeHostCallFixture(t, fixtureOptions{}, hostCallSpec{
		Function: HostState,
		Request:  `{"op":"get","namespace":"demo","key":"k"}`,
	})
	var observed []HostCall
	p, err := New(context.Background(), path,
		manifestWithCapabilities("observer-error-915", plugin.ScopeAccount, plugin.CapabilityState),
		Options{
			State: &secretErrorGetStore915{Store: state.NewMemory(), secret: secret},
			ConfigSchema: []plugin.ConfigField{
				{Key: "api_token", Type: plugin.ConfigTypeSecret},
			},
			Config: map[string]any{"api_token": secret},
			HostCallObserver: func(call HostCall) {
				observed = append(observed, call)
			},
		})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	if _, err := p.Handle(context.Background(), testEvent()); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	out := readHostCallOutcome(t, p, layouts[0])
	herr := requireOutcomeError(t, out, HostStatusInternal, HostErrState)
	assertNoSecret915(t, "guest error message", herr.Message, secret)
	assertNoSecret915(t, "guest error raw", string(out.Raw), secret)
	if len(observed) != 3 {
		t.Fatalf("observed = %d, want host_now/log/state", len(observed))
	}
	for _, call := range observed {
		assertNoSecret915(t, "observed error", call.Error, secret)
		assertNoSecret915(t, "observed response", call.Response, secret)
		assertNoSecret915(t, "observed request", call.Request, secret)
	}
}
