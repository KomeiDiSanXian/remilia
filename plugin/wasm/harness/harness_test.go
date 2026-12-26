package harness_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/leaktest"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/scaffold"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm/harness"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm/sdk"
)

func manifestFor(name string, caps ...plugin.Capability) plugin.Manifest {
	var m plugin.Manifest
	m.APIVersion = "v2"
	m.Name = name
	m.Version = "1.0.0"
	m.Scope = plugin.ScopeAccount
	m.Source = plugin.SourceWASM
	m.Isolation = plugin.IsolationSandbox
	m.Capabilities = caps
	return m
}

func writeModule(t *testing.T, mod sdk.Module) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "plugin.wasm")
	if err := sdk.WriteModule(path, mod); err != nil {
		t.Fatalf("WriteModule: %v", err)
	}
	return path
}

func TestSessionDeterministicClockIDsStateAndNoNetwork(t *testing.T) {
	path := writeModule(t, sdk.Module{
		Name: "probe",
		HostCalls: []sdk.HostCall{
			sdk.NowCall(),
			sdk.ConfigCall(),
			sdk.StatePut("kv", "counter", "1"),
			sdk.HTTPCall(`{"method":"GET","url":"https://example.com/ping"}`),
			sdk.LogCall(1, "secret-log-value-425"),
		},
		Effects: []sdk.Effect{sdk.TextEffect("pong")},
	})
	schema := []plugin.ConfigField{
		{Key: "greeting", Type: plugin.ConfigTypeString, Default: "hello"},
		{Key: "api_token", Type: plugin.ConfigTypeSecret, Default: "secret-config-value-425"},
	}
	opts := harness.Options{
		Manifest:     manifestFor("probe", plugin.CapabilityConfig, plugin.CapabilityState, plugin.CapabilityHTTP),
		ArtifactPath: path,
		ConfigSchema: schema,
		Seed:         42,
		HTTPPolicy: wasm.HTTPPolicy{
			AllowedHosts:   []string{"example.com"},
			AllowedSchemes: []string{"https"},
			AllowedMethods: []string{"GET"},
		},
		CallTimeout: 2 * time.Second,
	}
	first, err := harness.NewSession(context.Background(), opts)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = first.Close() }()
	second, err := harness.NewSession(context.Background(), opts)
	if err != nil {
		t.Fatalf("NewSession second: %v", err)
	}
	defer func() { _ = second.Close() }()
	if first.Now().Format(time.RFC3339) != harness.DefaultStartTime {
		t.Fatalf("default clock = %s, want %s", first.Now().Format(time.RFC3339), harness.DefaultStartTime)
	}
	ev1 := first.MockPlatform().Event(event.KindGroupMessage, "ping")
	ev2 := second.MockPlatform().Event(event.KindGroupMessage, "ping")
	if ev1.ID != ev2.ID || ev1.NativeID != ev2.NativeID || ev1.DedupKey != ev2.DedupKey || !ev1.OccurredAt.Equal(ev2.OccurredAt) {
		t.Fatalf("deterministic events differ: %+v vs %+v", ev1, ev2)
	}
	res, err := first.ProcessEvent(context.Background(), ev1)
	if err != nil {
		t.Fatalf("ProcessEvent: %v", err)
	}
	if len(res.Effects) != 1 || res.Effects[0].Message.Segments[0].Text != "pong" {
		t.Fatalf("effects = %+v", res.Effects)
	}
	if len(res.HostCalls) != 5 {
		t.Fatalf("host calls = %d, want 5: %+v", len(res.HostCalls), res.HostCalls)
	}
	// 确定性时钟：host_now 返回 2026-01-01T00:00:00Z 的 Unix 毫秒。
	if res.HostCalls[0].Function != wasm.HostNow || res.HostCalls[0].Response != "1767225600000" {
		t.Fatalf("host_now = %+v", res.HostCalls[0])
	}
	if err := first.Advance(1500 * time.Millisecond); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	res, err = first.ProcessEvent(context.Background(), ev1)
	if err != nil {
		t.Fatalf("ProcessEvent advanced: %v", err)
	}
	if res.HostCalls[0].Response != "1767225601500" {
		t.Fatalf("advanced host_now = %+v, want deterministic +1500ms", res.HostCalls[0])
	}
	// 配置读取包含校验后的默认值；secret 不会出现在日志/宿主调用错误中。
	configCall := findHostCall(res.HostCalls, wasm.HostConfig)
	if configCall == nil || !configCall.OK || !strings.Contains(configCall.Response, `"greeting":"hello"`) {
		t.Fatalf("config call = %+v", configCall)
	}
	if strings.Contains(res.HostCalls[4].Request, "secret-config-value-425") {
		t.Fatalf("secret config value leaked into log observation: %+v", res.HostCalls[4])
	}
	// 默认 harness HTTP 客户端禁止网络；即使策略允许 host 也必须返回确定性错误。
	httpCall := findHostCall(res.HostCalls, wasm.HostHTTP)
	if httpCall == nil || httpCall.OK || httpCall.ErrorCode != wasm.HostErrUnavailable ||
		!strings.Contains(httpCall.Error, harness.ErrNetworkDisabled.Error()) {
		t.Fatalf("http call = %+v, want default-deny network error", httpCall)
	}
	// 状态快照使用 guest 可见 namespace，并只包含本账号/插件前缀。
	if len(res.State) != 1 || res.State[0].Namespace != "kv" || res.State[0].Key != "counter" || res.State[0].Value != "1" {
		t.Fatalf("state = %+v", res.State)
	}
	// 不同账号/插件隔离：第二会话看不到第一会话的状态，种子状态也只属于目标账号。
	otherAccount := identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "20001"}
	opts2 := opts
	opts2.Account = &otherAccount
	other, err := harness.NewSession(context.Background(), opts2)
	if err != nil {
		t.Fatalf("NewSession other: %v", err)
	}
	defer func() { _ = other.Close() }()
	if err := other.SeedState(context.Background(), []harness.StateEntry{{Namespace: "kv", Key: "seed", Value: "other"}}); err != nil {
		t.Fatalf("SeedState: %v", err)
	}
	otherRes, err := other.ProcessEvent(context.Background(), other.MockPlatform().Event(event.KindGroupMessage, "ping"))
	if err != nil {
		t.Fatalf("ProcessEvent other: %v", err)
	}
	if len(otherRes.State) != 2 {
		t.Fatalf("other state = %+v, want only seeded + own mutation", otherRes.State)
	}
	// 状态在会话内应可持久（同一 guest 再次读取快照仍保留写入）。
	res2, err := first.ProcessEvent(context.Background(), ev1)
	if err != nil {
		t.Fatalf("ProcessEvent second: %v", err)
	}
	if len(res2.State) != 1 || res2.State[0].Value != "1" {
		t.Fatalf("state after second event = %+v", res2.State)
	}
}

func findHostCall(calls []wasm.HostCall, fn string) *wasm.HostCall {
	for i := range calls {
		if calls[i].Function == fn {
			return &calls[i]
		}
	}
	return nil
}

func TestSessionConfigSecretErrorsRedactedAndReloadPreservesState(t *testing.T) {
	path := writeModule(t, sdk.Module{
		Name:      "reload",
		HostCalls: []sdk.HostCall{sdk.ConfigCall(), sdk.StatePut("kv", "persisted", "yes")},
		Effects:   []sdk.Effect{sdk.TextEffect("v1")},
	})
	var m plugin.Manifest
	m.APIVersion = "v2"
	m.Name = "reload"
	m.Version = "1.0.0"
	m.Scope = plugin.ScopeAccount
	m.Source = plugin.SourceWASM
	m.Isolation = plugin.IsolationSandbox
	m.Capabilities = []plugin.Capability{plugin.CapabilityConfig, plugin.CapabilityState}
	schema := []plugin.ConfigField{
		{Key: "token", Type: plugin.ConfigTypeSecret, Pattern: `^tok-[0-9]+$`, Required: true},
		{Key: "mode", Type: plugin.ConfigTypeString, Enum: []string{"a", "b"}, Default: "a"},
	}
	secret := "tok-invalid-secret-425"
	_, err := harness.NewSession(context.Background(), harness.Options{
		Manifest: m, ArtifactPath: path, ConfigSchema: schema,
		Config: map[string]any{"token": secret},
	})
	if err == nil || !strings.Contains(err.Error(), `config key "token"`) || strings.Contains(err.Error(), secret) {
		t.Fatalf("NewSession invalid secret config err = %v", err)
	}
	sess, err := harness.NewSession(context.Background(), harness.Options{
		Manifest: m, ArtifactPath: path, ConfigSchema: schema,
		Config: map[string]any{"token": "tok-1"},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close() }()
	ev := sess.MockPlatform().Event(event.KindGroupMessage, "ping")
	res, err := sess.ProcessEvent(context.Background(), ev)
	if err != nil {
		t.Fatalf("ProcessEvent: %v", err)
	}
	if len(res.State) != 1 || res.State[0].Value != "yes" {
		t.Fatalf("state = %+v", res.State)
	}
	// 无效配置 reload 失败并保留旧配置/旧 guest/旧状态。
	err = sess.ReloadConfig(context.Background(), map[string]any{"token": "tok-2", "mode": "bad"})
	if err == nil || !strings.Contains(err.Error(), `config key "mode"`) {
		t.Fatalf("ReloadConfig invalid err = %v", err)
	}
	res, err = sess.ProcessEvent(context.Background(), ev)
	if err != nil {
		t.Fatalf("ProcessEvent after failed reload: %v", err)
	}
	if len(res.State) != 1 || res.State[0].Value != "yes" {
		t.Fatalf("state lost after failed reload: %+v", res.State)
	}
	// 有效配置 reload 切换配置且保留状态；invalid artifact 保留旧实例。
	if err := sess.ReloadConfig(context.Background(), map[string]any{"token": "tok-2", "mode": "b"}); err != nil {
		t.Fatalf("ReloadConfig valid: %v", err)
	}
	res, err = sess.ProcessEvent(context.Background(), ev)
	if err != nil {
		t.Fatalf("ProcessEvent after config reload: %v", err)
	}
	configCall := findHostCall(res.HostCalls, wasm.HostConfig)
	if configCall == nil || !strings.Contains(configCall.Response, `"mode":"b"`) {
		t.Fatalf("config after reload = %+v", configCall)
	}
	if len(res.State) != 1 || res.State[0].Value != "yes" {
		t.Fatalf("state lost after config reload: %+v", res.State)
	}
	if err := sess.ReloadArtifact(context.Background(), filepath.Join(t.TempDir(), "missing.wasm"), m, nil); err == nil {
		t.Fatal("ReloadArtifact accepted missing artifact")
	}
	res, err = sess.ProcessEvent(context.Background(), ev)
	if err != nil {
		t.Fatalf("ProcessEvent after failed artifact reload: %v", err)
	}
	if len(res.Effects) != 1 || res.Effects[0].Message.Segments[0].Text != "v1" {
		t.Fatalf("old guest lost after failed artifact reload: %+v", res.Effects)
	}
}

func TestFixtureAssertionsAndActionableDiffs(t *testing.T) {
	path := writeModule(t, sdk.Module{
		Name: "fixture",
		HostCalls: []sdk.HostCall{
			sdk.ConfigCall(),
			sdk.StatePut("kv", "last", "ping"),
		},
		Effects: []sdk.Effect{sdk.TextEffect("pong")},
	})
	base := harness.Options{
		Manifest:     manifestFor("fixture", plugin.CapabilityConfig, plugin.CapabilityState),
		ArtifactPath: path,
		ConfigSchema: []plugin.ConfigField{{Key: "greeting", Type: plugin.ConfigTypeString, Default: "hello"}},
		Seed:         7,
	}
	effects := []map[string]any{{
		"action": "send",
		"message": map[string]any{
			"segments": []any{map[string]any{"type": "text", "text": "pong"}},
		},
	}}
	hostCalls := []map[string]any{
		{"function": "host_config", "ok": true, "response": map[string]any{"ok": true, "result": map[string]any{"greeting": "hello"}}},
		{"function": "host_state", "ok": true, "response": map[string]any{"ok": true, "result": map[string]any{"stored": true}}},
	}
	pass := harness.Fixture{
		Schema: 1,
		Name:   "pass",
		Event:  &harness.FixtureEvent{Kind: "group_message", Text: "ping"},
		Expect: harness.FixtureExpectation{
			Effects:           &effects,
			HostCalls:         &hostCalls,
			CapabilityDenials: &[]map[string]any{},
			State:             &[]harness.StateEntry{{Namespace: "kv", Key: "last", Value: "ping"}},
		},
	}
	result, err := harness.RunFixture(context.Background(), base, pass)
	if err != nil || !result.Passed {
		t.Fatalf("pass fixture = %+v, err=%v", result, err)
	}

	// 故意破坏效果期望 → 路径化 diff。
	brokenEffects := []map[string]any{{
		"action": "send",
		"message": map[string]any{
			"segments": []any{map[string]any{"type": "text", "text": "expected-pong"}},
		},
	}}
	broken := pass
	broken.Name = "broken effect"
	broken.Expect.Effects = &brokenEffects
	result, err = harness.RunFixture(context.Background(), base, broken)
	if err != nil {
		t.Fatalf("RunFixture broken effect err: %v", err)
	}
	if result.Passed {
		t.Fatal("broken effect fixture unexpectedly passed")
	}
	text := harness.FormatDiffs(result.Diffs)
	if !strings.Contains(text, "effects[0].message.segments[0].text") || !strings.Contains(text, `"expected-pong"`) || !strings.Contains(text, `"pong"`) {
		t.Fatalf("broken effect diffs = %s", text)
	}

	// 故意错误声明宿主调用顺序/结果 → diff。
	badCalls := []map[string]any{{"function": "host_state", "ok": true}}
	brokenCalls := pass
	brokenCalls.Name = "broken calls"
	brokenCalls.Expect.HostCalls = &badCalls
	result, _ = harness.RunFixture(context.Background(), base, brokenCalls)
	if result.Passed {
		t.Fatal("broken host_calls fixture unexpectedly passed")
	}
	if !strings.Contains(harness.FormatDiffs(result.Diffs), "host_calls") {
		t.Fatalf("broken calls diffs = %v", result.Diffs)
	}

	// 状态多余/缺失 → 严格比较失败。
	extraState := []harness.StateEntry{{Namespace: "kv", Key: "last", Value: "ping"}, {Namespace: "kv", Key: "extra", Value: "x"}}
	brokenState := pass
	brokenState.Name = "broken state"
	brokenState.Expect.State = &extraState
	result, _ = harness.RunFixture(context.Background(), base, brokenState)
	if result.Passed || !strings.Contains(harness.FormatDiffs(result.Diffs), "state") {
		t.Fatalf("broken state result = %+v", result)
	}

	// 能力拒绝：期望无拒绝但实际拒绝 → 失败；期望拒绝但能力已授予 → 失败。
	configOnly := []string{string(plugin.CapabilityConfig)}
	deniedFixture := harness.Fixture{
		Schema:       1,
		Name:         "denied",
		Capabilities: &configOnly,
		Event:        &harness.FixtureEvent{Kind: "group_message", Text: "ping"},
		Expect: harness.FixtureExpectation{
			Effects:           &effects,
			CapabilityDenials: &[]map[string]any{{"capability": "state", "function": "host_state"}},
			HostCalls: &[]map[string]any{
				{"function": "host_config", "ok": true},
				{"function": "host_state", "ok": false, "status": 2, "error_code": "capability_denied"},
			},
			State: &[]harness.StateEntry{},
		},
	}
	result, err = harness.RunFixture(context.Background(), base, deniedFixture)
	if err != nil || !result.Passed {
		t.Fatalf("expected denied fixture = %+v, err=%v", result, err)
	}
	// 授予 state 却仍期望 denial → 缺失 denial 必须被抓住。
	noOverride := deniedFixture
	noOverride.Capabilities = nil
	noOverride.Name = "denial expected without override"
	result, _ = harness.RunFixture(context.Background(), base, noOverride)
	if result.Passed || !strings.Contains(harness.FormatDiffs(result.Diffs), "capability_denials") {
		t.Fatalf("missing denial diff = %+v", result)
	}
	// 能力被拒绝但 fixture 期望没有拒绝/成功调用 → 失败。
	noDenialExpect := deniedFixture
	noDenialExpect.Name = "denial ignored"
	noDenialExpect.Expect.CapabilityDenials = &[]map[string]any{}
	result, _ = harness.RunFixture(context.Background(), base, noDenialExpect)
	if result.Passed || !strings.Contains(harness.FormatDiffs(result.Diffs), "capability_denials") {
		t.Fatalf("unexpected denial diff = %+v", result)
	}
}

func TestLoadFixturesValidationAndDuplicateNames(t *testing.T) {
	dir := t.TempDir()
	writeFixtureFile := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeFixtureFile("a.json", `{"schema":1,"name":"dup","event":{"text":"a"},"expect":{}}`)
	writeFixtureFile("b.json", `{"schema":1,"name":"dup","event":{"text":"b"},"expect":{}}`)
	if _, err := harness.LoadFixtures(dir); err == nil || !strings.Contains(err.Error(), "duplicate fixture name") {
		t.Fatalf("duplicate fixture err = %v", err)
	}
	dir2 := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir2, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("a.json", `{"schema":2,"name":"bad","event":{"text":"a"},"expect":{}}`)
	if _, err := harness.LoadFixtures(dir2); err == nil || !strings.Contains(err.Error(), "unsupported schema") {
		t.Fatalf("schema err = %v", err)
	}
	write("a.json", `{"schema":1,"name":"missing-event","expect":{}}`)
	if _, err := harness.LoadFixtures(dir2); err == nil || !strings.Contains(err.Error(), "event is required") {
		t.Fatalf("missing event err = %v", err)
	}
	write("a.json", `{"schema":1,"name":"bad-cap","capabilities":["network"],"event":{"text":"a"},"expect":{}}`)
	if _, err := harness.LoadFixtures(dir2); err == nil || !strings.Contains(err.Error(), "invalid capability") {
		t.Fatalf("bad capability err = %v", err)
	}
	write("a.json", `{"schema":1,"name":"ok","event":{"text":"a"},"expect":{}}`)
	fixtures, err := harness.LoadFixtures(dir2)
	if err != nil || len(fixtures) != 1 || fixtures[0].Name != "ok" {
		t.Fatalf("fixtures = %+v, err=%v", fixtures, err)
	}
	if got := harness.FilterFixtures(fixtures, []string{"missing"}); len(got) != 0 {
		t.Fatalf("filter mismatch = %+v", got)
	}
	if got := harness.FilterFixtures(fixtures, []string{"ok"}); len(got) != 1 {
		t.Fatalf("filter exact = %+v", got)
	}
}

func TestRunFixturesParallelIsolationAndCancellation(t *testing.T) {
	path := writeModule(t, sdk.Module{
		Name:      "parallel",
		HostCalls: []sdk.HostCall{sdk.StatePut("kv", "k", "v")},
		Effects:   []sdk.Effect{sdk.TextEffect("pong")},
	})
	base := harness.Options{
		Manifest:     manifestFor("parallel", plugin.CapabilityState),
		ArtifactPath: path,
		Seed:         3,
	}
	diffs := make([]harness.Diff, 0)
	_ = diffs
	var fixtures []harness.Fixture
	effects := []map[string]any{{
		"action":  "send",
		"message": map[string]any{"segments": []any{map[string]any{"type": "text", "text": "pong"}}},
	}}
	for i := range 8 {
		seedEntry := harness.StateEntry{Namespace: "init", Key: "id", Value: string(rune('a' + i))}
		fixtures = append(fixtures, harness.Fixture{
			Schema: 1,
			Name:   "fixture-" + string(rune('a'+i)),
			Event:  &harness.FixtureEvent{Kind: "group_message", Text: "ping", NativeID: "msg-" + string(rune('a'+i))},
			State:  []harness.StateEntry{seedEntry},
			Expect: harness.FixtureExpectation{
				Effects: &effects,
				State: &[]harness.StateEntry{
					{Namespace: "init", Key: "id", Value: seedEntry.Value},
					{Namespace: "kv", Key: "k", Value: "v"},
				},
			},
		})
	}
	results := harness.RunFixtures(context.Background(), base, fixtures, 4)
	if len(results) != len(fixtures) {
		t.Fatalf("results = %d, want %d", len(results), len(fixtures))
	}
	for i, result := range results {
		if result.Name != fixtures[i].Name {
			t.Fatalf("result order[%d] = %s, want %s", i, result.Name, fixtures[i].Name)
		}
		if !result.Passed {
			t.Fatalf("fixture %s failed: %s", result.Name, harness.FormatDiffs(result.Diffs))
		}
	}
	// 取消 context 后仍返回每个 fixture 的失败结果，不挂起。
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	canceled := harness.RunFixtures(ctx, base, fixtures, 2)
	if len(canceled) != len(fixtures) {
		t.Fatalf("canceled results = %d", len(canceled))
	}
	for _, result := range canceled {
		if result.Passed || result.Error == "" {
			t.Fatalf("canceled fixture = %+v, want failed with error", result)
		}
	}
}

type manualWatcher struct {
	changes chan struct{}
	closed  chan struct{}
	once    sync.Once
}

func newManualWatcher() *manualWatcher {
	return &manualWatcher{changes: make(chan struct{}, 4), closed: make(chan struct{})}
}

func (m *manualWatcher) Changes() <-chan struct{} { return m.changes }

func (m *manualWatcher) Close() error {
	m.once.Do(func() { close(m.closed) })
	return nil
}

func (m *manualWatcher) Trigger() {
	select {
	case m.changes <- struct{}{}:
	default:
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	return root
}

func generateProject(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if _, err := scaffold.Generate(dir, scaffold.Options{Name: name, SDKPath: repoRoot(t)}); err != nil {
		t.Fatalf("scaffold.Generate: %v", err)
	}
	return dir
}

func TestDevSessionHotReloadSourceConfigRecoveryAndCleanup(t *testing.T) {
	leaktest.Check(t)
	dir := generateProject(t, "dev-demo")
	tempBase := t.TempDir()
	watcher := newManualWatcher()
	dev, err := harness.NewDevSession(context.Background(), harness.DevOptions{
		Dir:         dir,
		TempBaseDir: tempBase,
		Watcher:     watcher,
		Seed:        5,
	})
	if err != nil {
		t.Fatalf("NewDevSession: %v", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = dev.Close()
		}
	}()
	watchCtx := t.Context()
	if err := dev.StartWatcher(watchCtx); err != nil {
		t.Fatalf("StartWatcher: %v", err)
	}
	spec := harness.FixtureEvent{Kind: "group_message", Text: "ping"}
	res, err := dev.ProcessEventSpec(context.Background(), spec)
	if err != nil {
		t.Fatalf("ProcessEventSpec: %v", err)
	}
	if got := effectText(res); got != "pong" {
		t.Fatalf("initial effect = %q, want pong", got)
	}
	configCall := findHostCall(res.HostCalls, wasm.HostConfig)
	if configCall == nil || !strings.Contains(configCall.Response, `"greeting":"hello"`) {
		t.Fatalf("initial config call = %+v", configCall)
	}
	if len(res.State) != 1 || res.State[0].Key != "last_event" || res.State[0].Value != "ping" {
		t.Fatalf("initial state = %+v", res.State)
	}

	// 源码变更 → 重新构建并热替换 guest，保留状态与确定性时钟；不需要重建 DevSession。
	pluginPath := filepath.Join(dir, "plugin.go")
	source, err := os.ReadFile(pluginPath)
	if err != nil {
		t.Fatal(err)
	}
	updated := strings.Replace(string(source), `sdk.TextEffect("pong")`, `sdk.TextEffect("pong-v2")`, 1)
	if updated == string(source) {
		t.Fatal("failed to mutate plugin.go")
	}
	if err := os.WriteFile(pluginPath, []byte(updated), 0o644); err != nil {
		t.Fatal(err)
	}
	reload, err := dev.Reload(context.Background())
	if err != nil {
		t.Fatalf("Reload source: %v", err)
	}
	if !reload.Changed || !reload.SourceRebuilt {
		t.Fatalf("source reload result = %+v", reload)
	}
	res, err = dev.ProcessEventSpec(context.Background(), spec)
	if err != nil {
		t.Fatalf("ProcessEventSpec after source reload: %v", err)
	}
	if got := effectText(res); got != "pong-v2" {
		t.Fatalf("effect after source reload = %q, want pong-v2", got)
	}
	if len(res.State) != 1 || res.State[0].Value != "ping" {
		t.Fatalf("state lost across source reload: %+v", res.State)
	}

	// 配置变更 → 重新校验并应用，guest 的 host_config 结果反映新值。
	configPath := filepath.Join(dir, "config.yaml")
	configData, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	configData = []byte(strings.Replace(string(configData), "greeting: hello", "greeting: hi", 1))
	if err := os.WriteFile(configPath, configData, 0o644); err != nil {
		t.Fatal(err)
	}
	reload, err = dev.Reload(context.Background())
	if err != nil {
		t.Fatalf("Reload config: %v", err)
	}
	if !reload.Changed || !reload.ConfigReloaded {
		t.Fatalf("config reload result = %+v", reload)
	}
	res, err = dev.ProcessEventSpec(context.Background(), spec)
	if err != nil {
		t.Fatalf("ProcessEventSpec after config reload: %v", err)
	}
	configCall = findHostCall(res.HostCalls, wasm.HostConfig)
	if configCall == nil || !strings.Contains(configCall.Response, `"greeting":"hi"`) {
		t.Fatalf("config call after reload = %+v", configCall)
	}

	// 无效配置 → 报错并保留旧 guest/旧配置/旧状态。
	if err := os.WriteFile(configPath, []byte("mode: invalid-mode\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := dev.Reload(context.Background()); err == nil || !strings.Contains(err.Error(), "mode") {
		t.Fatalf("invalid config reload err = %v", err)
	}
	res, err = dev.ProcessEventSpec(context.Background(), spec)
	if err != nil {
		t.Fatalf("ProcessEventSpec after failed config reload: %v", err)
	}
	if got := effectText(res); got != "pong-v2" {
		t.Fatalf("old guest lost after failed config reload: %q", got)
	}
	configCall = findHostCall(res.HostCalls, wasm.HostConfig)
	if configCall == nil || !strings.Contains(configCall.Response, `"greeting":"hi"`) {
		t.Fatalf("old config lost after failed config reload: %+v", configCall)
	}
	if len(res.State) != 1 || res.State[0].Value != "ping" {
		t.Fatalf("state lost after failed config reload: %+v", res.State)
	}

	// 损坏的源码构建失败 → 保留旧实例与状态。
	if err := os.WriteFile(pluginPath, []byte("package main\nfunc main( {\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := dev.Reload(context.Background()); err == nil {
		t.Fatal("broken source reload unexpectedly succeeded")
	}
	res, err = dev.ProcessEventSpec(context.Background(), spec)
	if err != nil {
		t.Fatalf("ProcessEventSpec after broken build: %v", err)
	}
	if got := effectText(res); got != "pong-v2" {
		t.Fatalf("old guest lost after broken build: %q", got)
	}
	if len(res.State) != 1 || res.State[0].Value != "ping" {
		t.Fatalf("state lost after broken build: %+v", res.State)
	}

	// 修复配置与源码 → 再次重载成功并可继续处理。
	validConfig, err := os.ReadFile(filepath.Join(dir, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	_ = validConfig
	if err := os.WriteFile(configPath, []byte("greeting: hi\nmode: echo\nmax_reply_chars: 64\nstate_namespace: dev-demo\ntags: [demo]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pluginPath, []byte(strings.Replace(updated, "pong-v2", "pong-v3", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := dev.Reload(context.Background()); err != nil {
		t.Fatalf("Reload fixed source: %v", err)
	}
	res, err = dev.ProcessEventSpec(context.Background(), spec)
	if err != nil || effectText(res) != "pong-v3" {
		t.Fatalf("after fix effect=%q err=%v", effectText(res), err)
	}

	// 清理：watcher 关闭、临时目录删除、重复 Close 幂等。
	if err := dev.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	closed = true
	if err := dev.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	select {
	case <-watcher.closed:
	default:
		t.Fatal("watcher was not closed")
	}
	entries, err := os.ReadDir(tempBase)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("dev temp directory not cleaned: %+v", entries)
	}
	if _, err := dev.ProcessEventSpec(context.Background(), spec); !errors.Is(err, wasm.ErrClosed) {
		t.Fatalf("ProcessEvent after close = %v, want ErrClosed", err)
	}
}

func TestDevSessionWatcherTriggersReloadAndCancellation(t *testing.T) {
	leaktest.Check(t)
	dir := generateProject(t, "watch-demo")
	watcher := newManualWatcher()
	reloads := make(chan harness.ReloadResult, 4)
	reloadErrs := make(chan error, 4)
	dev, err := harness.NewDevSession(context.Background(), harness.DevOptions{
		Dir:         dir,
		TempBaseDir: t.TempDir(),
		Watcher:     watcher,
		Seed:        6,
		OnReload: func(result harness.ReloadResult, err error) {
			if err != nil {
				reloadErrs <- err
				return
			}
			reloads <- result
		},
	})
	if err != nil {
		t.Fatalf("NewDevSession: %v", err)
	}
	watchCtx, cancel := context.WithCancel(context.Background())
	if err := dev.StartWatcher(watchCtx); err != nil {
		t.Fatalf("StartWatcher: %v", err)
	}
	if err := dev.StartWatcher(watchCtx); err == nil {
		t.Fatal("second StartWatcher accepted")
	}
	pluginPath := filepath.Join(dir, "plugin.go")
	source, err := os.ReadFile(pluginPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pluginPath, []byte(strings.Replace(string(source), `sdk.TextEffect("pong")`, `sdk.TextEffect("watch-pong")`, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	watcher.Trigger()
	select {
	case result := <-reloads:
		if !result.Changed || !result.SourceRebuilt {
			t.Fatalf("watcher reload result = %+v", result)
		}
	case err := <-reloadErrs:
		t.Fatalf("watcher reload error: %v", err)
	// #729：watcher Reload 内部执行真实 go build 子进程（真实时间边界）；
	// 5s 守卫在 Windows -race 全量并发下会偶发超时，使用宽裕死锁保护。
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for watcher reload")
	}
	res, err := dev.ProcessEventSpec(context.Background(), harness.FixtureEvent{Kind: "group_message", Text: "ping"})
	if err != nil || effectText(res) != "watch-pong" {
		t.Fatalf("effect after watcher reload = %q err=%v", effectText(res), err)
	}
	// 取消 ctx 必须停止 watcher；Close 等待 goroutine 退出且不泄漏。
	cancel()
	if err := dev.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-watcher.closed:
	default:
		t.Fatal("watcher not closed on cancellation")
	}
}

func TestProjectTestRunnerCatchesBrokenGuestAndDeniedCapability(t *testing.T) {
	dir := generateProject(t, "runner-demo")
	report, err := harness.RunProjectTests(context.Background(), harness.ProjectTestOptions{
		Dir:         dir,
		TempBaseDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("RunProjectTests: %v", err)
	}
	if report.Failed != 0 || report.Passed != 2 {
		t.Fatalf("baseline report = %+v", report)
	}

	// 故意破坏 guest 效果 → fixture 测试失败并给出路径化 diff。
	pluginPath := filepath.Join(dir, "plugin.go")
	source, err := os.ReadFile(pluginPath)
	if err != nil {
		t.Fatal(err)
	}
	broken := strings.Replace(string(source), `sdk.TextEffect("pong")`, `sdk.TextEffect("broken-pong")`, 1)
	if broken == string(source) {
		t.Fatal("failed to mutate plugin.go")
	}
	if err := os.WriteFile(pluginPath, []byte(broken), 0o644); err != nil {
		t.Fatal(err)
	}
	report, err = harness.RunProjectTests(context.Background(), harness.ProjectTestOptions{
		Dir:         dir,
		TempBaseDir: t.TempDir(),
		Filters:     []string{"ping emits pong"},
	})
	if err != nil {
		t.Fatalf("RunProjectTests broken: %v", err)
	}
	if report.Failed != 1 || len(report.Fixtures) != 1 || report.Fixtures[0].Passed {
		t.Fatalf("broken report = %+v", report)
	}
	diffText := harness.FormatDiffs(report.Fixtures[0].Diffs)
	if !strings.Contains(diffText, "effects[0].message.segments[0].text") || !strings.Contains(diffText, "broken-pong") {
		t.Fatalf("broken effect diff = %s", diffText)
	}
	// 恢复源码后复测绿。
	if err := os.WriteFile(pluginPath, source, 0o644); err != nil {
		t.Fatal(err)
	}
	report, err = harness.RunProjectTests(context.Background(), harness.ProjectTestOptions{
		Dir:         dir,
		TempBaseDir: t.TempDir(),
		Filters:     []string{"state capability denial"},
	})
	if err != nil || report.Failed != 0 || report.Passed != 1 {
		t.Fatalf("restored denied report = %+v err=%v", report, err)
	}

	// 故意让 fixture 不再覆盖 capabilities（manifest 授予 state）→ 期望的 denial 消失，测试必须失败。
	fixturePath := filepath.Join(dir, "fixtures", "state_denied.json")
	rawFixture, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatal(err)
	}
	var fx map[string]any
	if err := jsonx.Unmarshal(rawFixture, &fx); err != nil {
		t.Fatal(err)
	}
	delete(fx, "capabilities")
	updatedFixture, err := jsonx.MarshalIndent(fx)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixturePath, append(updatedFixture, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	report, err = harness.RunProjectTests(context.Background(), harness.ProjectTestOptions{
		Dir:         dir,
		TempBaseDir: t.TempDir(),
		Filters:     []string{"state capability denial"},
	})
	if err != nil {
		t.Fatalf("RunProjectTests missing denial: %v", err)
	}
	if report.Failed != 1 || report.Fixtures[0].Passed {
		t.Fatalf("missing denial report = %+v", report)
	}
	if text := harness.FormatDiffs(report.Fixtures[0].Diffs); !strings.Contains(text, "capability_denials") {
		t.Fatalf("missing denial diff = %s", text)
	}
}

func TestCheckedInWasmSamplePluginFixturesPass(t *testing.T) {
	dir := filepath.Join(repoRoot(t), "examples", "wasm", "echo")
	report, err := harness.RunProjectTests(context.Background(), harness.ProjectTestOptions{
		Dir:         dir,
		TempBaseDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("RunProjectTests examples/wasm/echo: %v", err)
	}
	if report.Project != "echo" || report.Failed != 0 || report.Passed != 2 {
		t.Fatalf("sample plugin report = %+v", report)
	}
}

func TestDevSessionRepeatedReloadCyclesStayBounded(t *testing.T) {
	leaktest.Check(t)
	dir := generateProject(t, "cycle-demo")
	tempBase := t.TempDir()
	dev, err := harness.NewDevSession(context.Background(), harness.DevOptions{
		Dir:         dir,
		TempBaseDir: tempBase,
		Seed:        9,
	})
	if err != nil {
		t.Fatalf("NewDevSession: %v", err)
	}
	pluginPath := filepath.Join(dir, "plugin.go")
	original, err := os.ReadFile(pluginPath)
	if err != nil {
		t.Fatal(err)
	}
	source := string(original)
	currentEffect := "pong"
	spec := harness.FixtureEvent{Kind: "group_message", Text: "ping"}
	for i := range 6 {
		next := "cycle-pong-" + string(rune('a'+i))
		updated := strings.Replace(source, `sdk.TextEffect("`+currentEffect+`")`, `sdk.TextEffect("`+next+`")`, 1)
		if updated == source {
			t.Fatal("failed to mutate plugin.go")
		}
		if err := os.WriteFile(pluginPath, []byte(updated), 0o644); err != nil {
			t.Fatal(err)
		}
		reload, err := dev.Reload(context.Background())
		if err != nil || !reload.Changed || !reload.SourceRebuilt {
			t.Fatalf("cycle %d reload = %+v err=%v", i, reload, err)
		}
		res, err := dev.ProcessEventSpec(context.Background(), spec)
		if err != nil || effectText(res) != next {
			t.Fatalf("cycle %d effect = %q err=%v", i, effectText(res), err)
		}
		// 临时构建目录中只保留当前活动 artifact（旧 artifact 在切换成功后删除）。
		entries, err := os.ReadDir(tempBase)
		if err != nil || len(entries) != 1 || !entries[0].IsDir() {
			t.Fatalf("cycle %d temp base entries = %+v err=%v", i, entries, err)
		}
		files, err := os.ReadDir(filepath.Join(tempBase, entries[0].Name()))
		if err != nil {
			t.Fatal(err)
		}
		wasmFiles := 0
		for _, file := range files {
			if strings.HasSuffix(file.Name(), ".wasm") {
				wasmFiles++
			}
		}
		if wasmFiles > 1 {
			t.Fatalf("cycle %d retained %d wasm artifacts, want <=1", i, wasmFiles)
		}
		source = updated
		currentEffect = next
	}
	if err := dev.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	entries, err := os.ReadDir(tempBase)
	if err != nil || len(entries) != 0 {
		t.Fatalf("temp base not cleaned after close: %+v err=%v", entries, err)
	}
}

func TestPollingWatcherCloseLeavesNoGoroutines(t *testing.T) {
	leaktest.Check(t)
	watcher := harness.NewPollingWatcher(time.Hour, func() (string, error) { return "stable", nil })
	if err := watcher.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := watcher.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func effectText(res harness.RunResult) string {
	if len(res.Effects) == 0 || len(res.Effects[0].Message.Segments) == 0 {
		return ""
	}
	return res.Effects[0].Message.Segments[0].Text
}
