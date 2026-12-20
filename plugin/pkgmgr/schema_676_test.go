package pkgmgr

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func writeUserPluginStateMarker676(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "plugin-state.bin")
	writeTestFile(t, path, []byte(`{"schema_version":1,"value":"must-survive-rejected-artifact"}`))
	return path
}

func TestPkgmgrRejectsUnsupportedWASMStateSchema676(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)
	reg := env.newRegistry()
	bad := testManifest("weather", "1.0.0", "")
	bad.StateSchemaVersion = 1
	reg.addSigned(env.key, bad, nil, "", minimalWasm("schema-bad-1.0"), minimalWasm("schema-bad-1.0"), nil, "stable")
	mgr := env.manager()
	marker := writeUserPluginStateMarker676(t, filepath.Join(env.root, "state-user"))
	beforeMarker := readTestFile(t, marker)

	_, err := mgr.Install(ctx, InstallRequest{Name: "weather"})
	if !errors.Is(err, ErrIntegrity) || !errors.Is(err, plugin.ErrStateSchemaMigrationUnsupported) ||
		!strings.Contains(err.Error(), "state_schema_version") {
		t.Fatalf("Install signed WASM schema=1 err = %v, want ErrIntegrity+ErrStateSchemaMigrationUnsupported", err)
	}
	state, err := LoadState(env.stateDir)
	if err != nil {
		t.Fatalf("LoadState after rejected install: %v", err)
	}
	if len(state.Plugins) != 0 {
		t.Fatalf("rejected install wrote package state: %+v", state.Plugins)
	}
	if entries := configExternalPlugins(t, env.configPath); len(entries) != 0 {
		t.Fatalf("rejected install wrote external_plugins: %+v", entries)
	}
	if _, err := os.Stat(ManagedArtifactPath(env.installDir, "weather")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected install wrote artifact: %v", err)
	}
	if after := readTestFile(t, marker); !bytes.Equal(beforeMarker, after) {
		t.Fatalf("rejected install modified user plugin state: before=%s after=%s", beforeMarker, after)
	}

	// 有效 schema=0 的安装/更新/回滚可工作；向 schema>0 的升级/回滚目标必须在
	// 任何元数据/制品/状态写入前被拒绝。
	env2 := newTestEnv(t)
	reg2 := env2.newRegistry()
	v1 := testManifest("feed", "1.0.0", "")
	reg2.addSigned(env2.key, v1, nil, "", minimalWasm("feed-1.0"), minimalWasm("feed-1.0"), nil, "stable")
	mgr2 := env2.manager()
	marker2 := writeUserPluginStateMarker676(t, filepath.Join(env2.root, "state-user"))
	beforeMarker2 := readTestFile(t, marker2)
	if _, err := mgr2.Install(ctx, InstallRequest{Name: "feed"}); err != nil {
		t.Fatalf("install schema0 1.0: %v", err)
	}
	v11 := testManifest("feed", "1.1.0", "")
	reg2.addSigned(env2.key, v11, nil, "", minimalWasm("feed-1.1"), minimalWasm("feed-1.1"), nil, "stable")
	if _, err := mgr2.Update(ctx, UpdateRequest{Name: "feed"}); err != nil {
		t.Fatalf("update schema0 1.1: %v", err)
	}
	badTarget := testManifest("feed", "1.2.0", "")
	badTarget.StateSchemaVersion = 2
	reg2.addSigned(env2.key, badTarget, nil, "", minimalWasm("feed-1.2"), minimalWasm("feed-1.2"), nil, "stable")

	paths := []string{
		env2.configPath,
		env2.lockPath,
		statePath(env2.stateDir),
		ManagedArtifactPath(env2.installDir, "feed"),
		ManagedManifestPath(env2.installDir, "feed"),
	}
	snapshot := make(map[string][]byte, len(paths))
	for _, path := range paths {
		snapshot[path] = readTestFile(t, path)
	}
	if _, err := mgr2.Update(ctx, UpdateRequest{Name: "feed"}); !errors.Is(err, ErrIntegrity) ||
		!errors.Is(err, plugin.ErrStateSchemaMigrationUnsupported) ||
		!strings.Contains(err.Error(), "state_schema_version") {
		t.Fatalf("update to signed WASM schema=2 err = %v, want ErrIntegrity+ErrStateSchemaMigrationUnsupported", err)
	}
	for _, path := range paths {
		if after := readTestFile(t, path); !bytes.Equal(snapshot[path], after) {
			t.Fatalf("rejected schema-increasing update modified %s:\nbefore=%s\nafter=%s", path, snapshot[path], after)
		}
	}
	if after := readTestFile(t, marker2); !bytes.Equal(beforeMarker2, after) {
		t.Fatalf("rejected update modified user plugin state: before=%s after=%s", beforeMarker2, after)
	}
	st, err := LoadState(env2.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	active, ok := st.activeRecord("feed")
	if !ok || active.Data.Version != "1.1.0" || active.Data.StateSchemaVersion != 0 {
		t.Fatalf("active after rejected update = %+v, want 1.1.0 schema0", active)
	}
	if _, err := mgr2.Rollback(ctx, "feed"); err != nil {
		t.Fatalf("rollback schema0: %v", err)
	}
	st, err = LoadState(env2.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	active, ok = st.activeRecord("feed")
	if !ok || active.Data.Version != "1.0.0" || active.Data.StateSchemaVersion != 0 {
		t.Fatalf("active after rollback = %+v, want 1.0.0 schema0", active)
	}
	if entries := configExternalPlugins(t, env2.configPath); len(entries) != 1 || entries[0].StateSchemaVersion != 0 {
		t.Fatalf("config entry after rollback = %+v, want schema0", entries)
	}
}

func TestPkgmgrRegistryManifestStateSchemaMatrix676(t *testing.T) {
	base := testManifest("weather", "1.0.0", "")
	valid, err := jsonx.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseRegistryManifest(valid, "weather", "1.0.0"); err != nil {
		t.Fatalf("schema0 signed manifest rejected: %v", err)
	}
	for _, version := range []int{1, 2, 99} {
		m := base
		m.StateSchemaVersion = version
		raw, err := jsonx.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		_, err = parseRegistryManifest(raw, "weather", "1.0.0")
		if !errors.Is(err, ErrIntegrity) || !errors.Is(err, plugin.ErrStateSchemaMigrationUnsupported) ||
			!strings.Contains(err.Error(), "state_schema_version") {
			t.Fatalf("parseRegistryManifest(schema=%d) err = %v, want ErrIntegrity+ErrStateSchemaMigrationUnsupported", version, err)
		}
	}
	neg := base
	neg.StateSchemaVersion = -1
	raw, err := jsonx.Marshal(neg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseRegistryManifest(raw, "weather", "1.0.0"); !errors.Is(err, ErrIntegrity) || !strings.Contains(err.Error(), ">= 0") {
		t.Fatalf("parseRegistryManifest(schema=-1) err = %v, want ErrIntegrity >= 0", err)
	}
}
