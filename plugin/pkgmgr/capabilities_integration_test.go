package pkgmgr

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

// TestCapabilitiesAndOperatorConfigPreservedAcrossLifecycle 验证 #424 与 #427 的集成：
// 签名 manifest 中的 capabilities 会写入 external_plugins 并参与运行期 manifest 哈希；
// 安装/更新/移除回滚不会丢失 operator 维护的 config_schema/limits/http 字段与注释。
func TestCapabilitiesAndOperatorConfigPreservedAcrossLifecycle(t *testing.T) {
	env := newTestEnv(t)
	reg := env.newRegistry()
	wasmV1 := minimalWasm("cap-v1")
	wasmV2 := minimalWasm("cap-v2")
	m1 := testManifest("capplugin", "1.0.0", "account")
	m1.Capabilities = []plugin.Capability{plugin.CapabilityState, plugin.CapabilityConfig}
	m2 := testManifest("capplugin", "2.0.0", "account")
	m2.Capabilities = []plugin.Capability{plugin.CapabilityState, plugin.CapabilityHTTP}
	reg.addSigned(env.key, m1, nil, artifactRef("capplugin", "1.0.0", "plugin.wasm"), wasmV1, wasmV1, nil, "stable")

	mgr := env.manager()
	ctx := context.Background()
	if _, err := mgr.Install(ctx, InstallRequest{Name: "capplugin"}); err != nil {
		t.Fatalf("Install v1: %v", err)
	}
	entries := configExternalPlugins(t, env.configPath)
	if len(entries) != 1 || !slices.Equal(entries[0].Capabilities, []string{"state", "config"}) {
		t.Fatalf("installed entry = %+v, want capabilities [state config]", entries)
	}
	lock, err := trust.LoadLockfile(env.lockPath)
	if err != nil {
		t.Fatalf("LoadLockfile: %v", err)
	}
	lockV1, ok := lock.Entry("capplugin")
	if !ok {
		t.Fatal("v1 lock entry missing")
	}
	runtimeHashV1, err := trust.HashManifest(RuntimeManifest(entries[0]))
	if err != nil {
		t.Fatalf("HashManifest runtime v1: %v", err)
	}
	if runtimeHashV1 != lockV1.ManifestSHA256 {
		t.Fatalf("runtime manifest hash v1 = %s, want lock %s", runtimeHashV1, lockV1.ManifestSHA256)
	}

	// 模拟 operator 在配置中维护外部插件专属字段与注释，包管理器更新/回滚必须保留。
	entry := entries[0]
	entry.Extra = map[string]any{
		"config_schema": []any{map[string]any{"key": "greeting", "type": "string", "required": true}},
		"limits":        map[string]any{"memory_limit_pages": 128, "call_timeout": "2s"},
		"http":          map[string]any{"allowed_hosts": []any{"api.example.com"}},
	}
	raw := strings.Replace(string(readTestFile(t, env.configPath)), "external_plugins:", "# operator comment\nexternal_plugins:", 1)
	rawBytes, err := editExternalPlugins([]byte(raw), "capplugin", &entry)
	if err != nil {
		t.Fatalf("add operator fields: %v", err)
	}
	if err := os.WriteFile(env.configPath, rawBytes, 0o600); err != nil {
		t.Fatalf("WriteFile config: %v", err)
	}
	entries = configExternalPlugins(t, env.configPath)
	if len(entries) != 1 || entries[0].Extra["limits"] == nil || entries[0].Extra["http"] == nil || entries[0].Extra["config_schema"] == nil {
		t.Fatalf("operator fields not preserved by edit: %+v", entries)
	}

	reg.addSigned(env.key, m2, nil, artifactRef("capplugin", "2.0.0", "plugin.wasm"), wasmV2, wasmV2, nil, "stable")
	updated, err := mgr.Update(ctx, UpdateRequest{Name: "capplugin"})
	if err != nil || len(updated) != 1 || updated[0].Version != "2.0.0" {
		t.Fatalf("Update v2 = %+v err=%v", updated, err)
	}
	entries = configExternalPlugins(t, env.configPath)
	if len(entries) != 1 || !slices.Equal(entries[0].Capabilities, []string{"state", "http"}) {
		t.Fatalf("updated entry = %+v, want capabilities [state http]", entries)
	}
	if entries[0].Extra["limits"] == nil || entries[0].Extra["http"] == nil || entries[0].Extra["config_schema"] == nil {
		t.Fatalf("update dropped operator fields: %+v", entries[0].Extra)
	}
	if rawAfterUpdate := string(readTestFile(t, env.configPath)); !strings.Contains(rawAfterUpdate, "# operator comment") {
		t.Fatalf("update dropped config comment:\n%s", rawAfterUpdate)
	}
	lock, err = trust.LoadLockfile(env.lockPath)
	if err != nil {
		t.Fatalf("LoadLockfile v2: %v", err)
	}
	lockV2, ok := lock.Entry("capplugin")
	if !ok {
		t.Fatal("v2 lock entry missing")
	}
	runtimeHashV2, err := trust.HashManifest(RuntimeManifest(entries[0]))
	if err != nil {
		t.Fatalf("HashManifest runtime v2: %v", err)
	}
	if runtimeHashV2 != lockV2.ManifestSHA256 {
		t.Fatalf("runtime manifest hash v2 = %s, want lock %s", runtimeHashV2, lockV2.ManifestSHA256)
	}
	if report, err := mgr.Verify(ctx, VerifyRequest{}); err != nil || !report.OK {
		t.Fatalf("Verify after update = %+v err=%v", report, err)
	}

	if _, err := mgr.Remove(ctx, "capplugin"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if entries := configExternalPlugins(t, env.configPath); len(entries) != 0 {
		t.Fatalf("remove left entries: %+v", entries)
	}
	rolled, err := mgr.Rollback(ctx, "capplugin")
	if err != nil || rolled.Version != "2.0.0" {
		t.Fatalf("Rollback remove = %+v err=%v", rolled, err)
	}
	entries = configExternalPlugins(t, env.configPath)
	if len(entries) != 1 || !slices.Equal(entries[0].Capabilities, []string{"state", "http"}) ||
		entries[0].Extra["limits"] == nil || entries[0].Extra["http"] == nil || entries[0].Extra["config_schema"] == nil {
		t.Fatalf("rollback remove entry = %+v extra=%+v", entries, entries[0].Extra)
	}
	if report, err := mgr.Verify(ctx, VerifyRequest{}); err != nil || !report.OK {
		t.Fatalf("Verify after rollback remove = %+v err=%v", report, err)
	}

	rolled, err = mgr.Rollback(ctx, "capplugin")
	if err != nil || rolled.Version != "1.0.0" {
		t.Fatalf("Rollback update = %+v err=%v", rolled, err)
	}
	entries = configExternalPlugins(t, env.configPath)
	if len(entries) != 1 || !slices.Equal(entries[0].Capabilities, []string{"state", "config"}) ||
		entries[0].Extra["limits"] == nil || entries[0].Extra["http"] == nil || entries[0].Extra["config_schema"] == nil {
		t.Fatalf("rollback update entry = %+v extra=%+v", entries, entries[0].Extra)
	}
	if rawAfterRollback := string(readTestFile(t, env.configPath)); !strings.Contains(rawAfterRollback, "# operator comment") {
		t.Fatalf("rollback dropped config comment:\n%s", rawAfterRollback)
	}
	lock, err = trust.LoadLockfile(env.lockPath)
	if err != nil {
		t.Fatalf("LoadLockfile after rollback: %v", err)
	}
	lockV1Again, ok := lock.Entry("capplugin")
	if !ok || lockV1Again.ManifestSHA256 != lockV1.ManifestSHA256 {
		t.Fatalf("rollback lock = %+v ok=%v, want v1 %s", lockV1Again, ok, lockV1.ManifestSHA256)
	}
	if report, err := mgr.Verify(ctx, VerifyRequest{}); err != nil || !report.OK {
		t.Fatalf("Verify after rollback update = %+v err=%v", report, err)
	}
}

// TestRollbackRejectsTamperedSnapshotCapabilities 验证快照中的 capabilities 必须与
// 签名 manifest 一致；篡改 state.json 不能借回滚降级或绕过能力授权（#424/#427）。
func TestRollbackRejectsTamperedSnapshotCapabilities(t *testing.T) {
	env := newTestEnv(t)
	reg := env.newRegistry()
	wasmV1 := minimalWasm("cap-tamper-v1")
	wasmV2 := minimalWasm("cap-tamper-v2")
	m1 := testManifest("tamperplugin", "1.0.0", "account")
	m1.Capabilities = []plugin.Capability{plugin.CapabilityState}
	m2 := testManifest("tamperplugin", "2.0.0", "account")
	m2.Capabilities = []plugin.Capability{plugin.CapabilityState, plugin.CapabilityHTTP}
	reg.addSigned(env.key, m1, nil, artifactRef("tamperplugin", "1.0.0", "plugin.wasm"), wasmV1, wasmV1, nil, "stable")
	mgr := env.manager()
	ctx := context.Background()
	if _, err := mgr.Install(ctx, InstallRequest{Name: "tamperplugin"}); err != nil {
		t.Fatalf("Install v1: %v", err)
	}
	reg.addSigned(env.key, m2, nil, artifactRef("tamperplugin", "2.0.0", "plugin.wasm"), wasmV2, wasmV2, nil, "stable")
	if updated, err := mgr.Update(ctx, UpdateRequest{Name: "tamperplugin"}); err != nil || len(updated) != 1 || updated[0].Version != "2.0.0" {
		t.Fatalf("Update v2 = %+v err=%v", updated, err)
	}
	originalState := readTestFile(t, statePath(env.stateDir))
	state, err := LoadState(env.stateDir)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if len(state.Plugins) != 1 || len(state.Plugins[0].History) == 0 || state.Plugins[0].History[0].ConfigEntry == nil {
		t.Fatalf("unexpected state history: %+v", state.Plugins)
	}
	state.Plugins[0].History[0].ConfigEntry.Capabilities = []string{"state", "http"}
	tampered, err := MarshalState(state)
	if err != nil {
		t.Fatalf("MarshalState: %v", err)
	}
	if err := os.WriteFile(statePath(env.stateDir), tampered, 0o600); err != nil {
		t.Fatalf("write tampered state: %v", err)
	}
	if _, err := mgr.Rollback(ctx, "tamperplugin"); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("tampered rollback err = %v, want ErrIntegrity", err)
	}
	if err := os.WriteFile(statePath(env.stateDir), originalState, 0o600); err != nil {
		t.Fatalf("restore state: %v", err)
	}
	rolled, err := mgr.Rollback(ctx, "tamperplugin")
	if err != nil || rolled.Version != "1.0.0" {
		t.Fatalf("clean rollback = %+v err=%v", rolled, err)
	}
}
