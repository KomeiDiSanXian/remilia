package pkgmgr

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func TestPkgmgrRuntimeStateSchemaRefusesIncompatibleUpdateAndRollback649(t *testing.T) {
	env := newTestEnv(t)
	reg := env.newRegistry()
	m1 := testManifest("weather", "1.0.0", "")
	m1.StateSchemaVersion = 1
	reg.addSigned(env.key, m1, nil, "", minimalWasm("schema-1.0"), minimalWasm("schema-1.0"), nil, "stable")
	mgr := env.manager()
	if _, err := mgr.Install(context.Background(), InstallRequest{Name: "weather"}); err != nil {
		t.Fatalf("install schema1: %v", err)
	}
	m2 := testManifest("weather", "1.1.0", "")
	m2.StateSchemaVersion = 2
	reg.addSigned(env.key, m2, nil, "", minimalWasm("schema-1.1"), minimalWasm("schema-1.1"), nil, "stable")
	if _, err := mgr.Update(context.Background(), UpdateRequest{Name: "weather"}); err != nil {
		t.Fatalf("update schema2: %v", err)
	}
	state, err := LoadState(env.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	rec, ok := state.activeRecord("weather")
	if !ok || rec.Data.StateSchemaVersion != 2 {
		t.Fatalf("active schema version = %+v, want 2", rec)
	}
	if len(rec.History) < 1 || rec.History[0].StateSchemaVersion != 1 || rec.History[0].Previous == nil || rec.History[0].Previous.StateSchemaVersion != 1 {
		t.Fatalf("update snapshot state schema = %+v, want previous schema 1", rec.History)
	}
	entries := configExternalPlugins(t, env.configPath)
	if len(entries) != 1 || entries[0].StateSchemaVersion != 2 {
		t.Fatalf("external_plugins state_schema_version = %+v, want 2", entries)
	}
	before, err := LoadState(env.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	// 回滚目标 manifest schema=1，而当前已安装/可能已写入 schema=2 状态：显式拒绝。
	if _, err := mgr.Rollback(context.Background(), "weather"); !errors.Is(err, ErrRuntimeStateIncompatible) {
		t.Fatalf("rollback schema2->1 err = %v, want ErrRuntimeStateIncompatible", err)
	}
	after, err := LoadState(env.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	active, _ := after.activeRecord("weather")
	if active.Data.Version != rec.Data.Version || active.Data.StateSchemaVersion != 2 {
		t.Fatalf("rejected rollback modified active state: %+v", active.Data)
	}
	_ = before

	// 版本更高的目标 manifest 如果声明更低的 state schema（降级）也必须拒绝。
	m3 := testManifest("weather", "1.2.0", "")
	m3.StateSchemaVersion = 1
	reg.addSigned(env.key, m3, nil, "", minimalWasm("schema-1.2"), minimalWasm("schema-1.2"), nil, "stable")
	if _, err := mgr.Update(context.Background(), UpdateRequest{Name: "weather"}); !errors.Is(err, ErrRuntimeStateIncompatible) {
		t.Fatalf("update to lower state schema err = %v, want ErrRuntimeStateIncompatible", err)
	}
	// 包管理器自身状态也遵循 legacy schema 0 可读、写回升级；未来版本拒绝。
	legacy, err := ParseState([]byte(`{"schema":0,"plugins":[]}`))
	if err != nil || legacy.Schema != StateSchema {
		t.Fatalf("ParseState legacy = (%+v, %v), want migrated schema 1", legacy, err)
	}
	if _, err := ParseState([]byte(`{"schema":99,"plugins":[]}`)); !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "unsupported state schema") {
		t.Fatalf("ParseState future err = %v, want ErrInvalidConfig unsupported state schema", err)
	}
	// 兼容 schema 的回滚仍可工作，并保留目标 runtime state schema 版本。
	if _, err := mgr.Rollback(context.Background(), "weather"); !errors.Is(err, ErrRuntimeStateIncompatible) {
		t.Fatalf("rollback target schema1 err = %v, want ErrRuntimeStateIncompatible", err)
	}
	// Install 一个全新的 plugin 以覆盖同 schema 升级/回滚。
	env2 := newTestEnv(t)
	reg2 := env2.newRegistry()
	a1 := testManifest("same", "1.0.0", "")
	a1.StateSchemaVersion = 2
	reg2.addSigned(env2.key, a1, nil, "", minimalWasm("same-1.0"), minimalWasm("same-1.0"), nil, "stable")
	mgr2 := env2.manager()
	if _, err := mgr2.Install(context.Background(), InstallRequest{Name: "same"}); err != nil {
		t.Fatalf("install same-schema 1.0: %v", err)
	}
	a2 := testManifest("same", "1.1.0", "")
	a2.StateSchemaVersion = 2
	reg2.addSigned(env2.key, a2, nil, "", minimalWasm("same-1.1"), minimalWasm("same-1.1"), nil, "stable")
	if _, err := mgr2.Update(context.Background(), UpdateRequest{Name: "same"}); err != nil {
		t.Fatalf("update same-schema 1.1: %v", err)
	}
	if _, err := mgr2.Rollback(context.Background(), "same"); err != nil {
		t.Fatalf("rollback compatible state schema: %v", err)
	}
	st2, err := LoadState(env2.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	active2, ok := st2.activeRecord("same")
	if !ok || active2.Data.Version != "1.0.0" || active2.Data.StateSchemaVersion != 2 {
		t.Fatalf("rollback active = %+v, want version 1.0.0 schema 2", active2)
	}
}

var _ = plugin.APIVersion
