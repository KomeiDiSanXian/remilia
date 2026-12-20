package pkgmgr

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func TestPkgmgrRuntimeStateSchemaRefusesIncompatibleUpdateAndRollback649(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)
	reg := env.newRegistry()
	m1 := testManifest("weather", "1.0.0", "")
	reg.addSigned(env.key, m1, nil, "", minimalWasm("schema-1.0"), minimalWasm("schema-1.0"), nil, "stable")
	mgr := env.manager()
	if _, err := mgr.Install(ctx, InstallRequest{Name: "weather"}); err != nil {
		t.Fatalf("install schema0 1.0: %v", err)
	}
	state, err := LoadState(env.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	rec, ok := state.activeRecord("weather")
	if !ok || rec.Data.StateSchemaVersion != 0 {
		t.Fatalf("active schema version = %+v, want 0", rec)
	}
	entries := configExternalPlugins(t, env.configPath)
	if len(entries) != 1 || entries[0].StateSchemaVersion != 0 {
		t.Fatalf("external_plugins state_schema_version = %+v, want 0", entries)
	}
	m2 := testManifest("weather", "1.1.0", "")
	reg.addSigned(env.key, m2, nil, "", minimalWasm("schema-1.1"), minimalWasm("schema-1.1"), nil, "stable")
	if _, err := mgr.Update(ctx, UpdateRequest{Name: "weather"}); err != nil {
		t.Fatalf("update schema0 1.1: %v", err)
	}
	state, err = LoadState(env.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	rec, ok = state.activeRecord("weather")
	if !ok || rec.Data.Version != "1.1.0" || rec.Data.StateSchemaVersion != 0 {
		t.Fatalf("active after update = %+v, want 1.1.0 schema0", rec)
	}
	if len(rec.History) < 1 || rec.History[0].StateSchemaVersion != 0 || rec.History[0].Previous == nil || rec.History[0].Previous.Version != "1.0.0" {
		t.Fatalf("update snapshot state schema = %+v, want previous 1.0.0 schema0", rec.History)
	}
	if _, err := mgr.Rollback(ctx, "weather"); err != nil {
		t.Fatalf("rollback same schema0: %v", err)
	}
	state, err = LoadState(env.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	rec, ok = state.activeRecord("weather")
	if !ok || rec.Data.Version != "1.0.0" || rec.Data.StateSchemaVersion != 0 {
		t.Fatalf("rollback active = %+v, want 1.0.0 schema0", rec)
	}

	// #679：包管理器自身状态 schema 0（缺失 schema）不再兼容；未来版本拒绝。
	if _, err := ParseState([]byte(`{"schema":0,"plugins":[]}`)); !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "missing state schema") {
		t.Fatalf("ParseState schema 0 err = %v, want ErrInvalidConfig missing state schema", err)
	}
	if _, err := ParseState([]byte(`{"schema":99,"plugins":[]}`)); !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "unsupported state schema") {
		t.Fatalf("ParseState future err = %v, want ErrInvalidConfig unsupported state schema", err)
	}

	// 模拟 #676 之前已安装的 legacy 记录（活动 schema=2，目标快照 schema=0）：
	// 回滚与升级都必须在写任何文件前被运行时状态 schema 守卫拒绝。
	envLegacy := newTestEnv(t)
	regLegacy := envLegacy.newRegistry()
	l1 := testManifest("legacy", "1.0.0", "")
	regLegacy.addSigned(envLegacy.key, l1, nil, "", minimalWasm("legacy-1.0"), minimalWasm("legacy-1.0"), nil, "stable")
	mgrLegacy := envLegacy.manager()
	if _, err := mgrLegacy.Install(ctx, InstallRequest{Name: "legacy"}); err != nil {
		t.Fatalf("install legacy baseline: %v", err)
	}
	l2 := testManifest("legacy", "1.1.0", "")
	regLegacy.addSigned(envLegacy.key, l2, nil, "", minimalWasm("legacy-1.1"), minimalWasm("legacy-1.1"), nil, "stable")
	legacyState, err := LoadState(envLegacy.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	active, ok := legacyState.activeRecord("legacy")
	if !ok {
		t.Fatal("legacy active record missing")
	}
	active.Data.StateSchemaVersion = 2
	legacyState.NextSnapshotID++
	previous := cloneRecordData(active.Data)
	previous.StateSchemaVersion = 0
	previous.Version = "0.9.0"
	active.History = []Snapshot{{
		ID:                 legacyState.NextSnapshotID,
		Operation:          "install",
		Previous:           previous,
		StateSchemaVersion: 0,
	}}
	stateBytes, err := MarshalState(legacyState)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, statePath(envLegacy.stateDir), stateBytes)
	beforeLegacy := readTestFile(t, statePath(envLegacy.stateDir))

	if _, err := mgrLegacy.Rollback(ctx, "legacy"); !errors.Is(err, ErrRuntimeStateIncompatible) ||
		!strings.Contains(err.Error(), "current=2") || !strings.Contains(err.Error(), "rollback_target=0") {
		t.Fatalf("rollback legacy schema2->0 err = %v, want ErrRuntimeStateIncompatible current=2 rollback_target=0", err)
	}
	if after := readTestFile(t, statePath(envLegacy.stateDir)); !bytes.Equal(beforeLegacy, after) {
		t.Fatalf("rejected rollback modified state file:\nbefore=%s\nafter=%s", beforeLegacy, after)
	}
	if _, err := mgrLegacy.Update(ctx, UpdateRequest{Name: "legacy"}); !errors.Is(err, ErrRuntimeStateIncompatible) {
		t.Fatalf("update legacy schema2->0 err = %v, want ErrRuntimeStateIncompatible", err)
	}
	if after := readTestFile(t, statePath(envLegacy.stateDir)); !bytes.Equal(beforeLegacy, after) {
		t.Fatalf("rejected update modified state file:\nbefore=%s\nafter=%s", beforeLegacy, after)
	}
	afterLegacy, err := LoadState(envLegacy.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	stillActive, ok := afterLegacy.activeRecord("legacy")
	if !ok || stillActive.Data.Version != "1.0.0" || stillActive.Data.StateSchemaVersion != 2 {
		t.Fatalf("legacy active changed after rejected operations: %+v", stillActive)
	}
}

var _ = plugin.APIVersion
