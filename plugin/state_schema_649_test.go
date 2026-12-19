package plugin

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func TestDescriptorStateMigrateHookContract649(t *testing.T) {
	ctx := context.Background()
	base := state.NewMemory()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	// 物理记录位于 plugin/<name>/<namespace>（默认作用域）。
	oldV1 := []byte(`{"schema_version":1,"value":"old-v1"}`)
	legacyV0 := []byte(`{"value":"legacy-v0"}`)
	futureV3 := []byte(`{"schema_version":3,"value":"future"}`)
	corrupt := []byte(`{broken`)
	if err := base.Put(ctx, "plugin/schema/items", "old", oldV1); err != nil {
		t.Fatal(err)
	}
	if err := base.Put(ctx, "plugin/schema/items", "legacy", legacyV0); err != nil {
		t.Fatal(err)
	}
	if err := base.Put(ctx, "plugin/schema/items", "future", futureV3); err != nil {
		t.Fatal(err)
	}
	if err := base.Put(ctx, "plugin/schema/items", "corrupt", corrupt); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: func() Manifest {
				m := testNamespaceManifest("schema", SourceNative, IsolationInProc)
				m.StateSchemaVersion = 2
				return m
			}(),
			MigrateState: func(_ context.Context, req StateMigration) ([]byte, error) {
				calls.Add(1)
				var payload map[string]any
				if err := jsonx.Unmarshal(req.Raw, &payload); err != nil {
					return nil, err
				}
				if req.FromVersion == 1 {
					payload["value"] = "migrated-from-v1"
				}
				payload["schema_version"] = req.ToVersion
				return jsonx.Marshal(payload)
			},
			Setup: func(pctx *Context) (any, error) {
				got, err := pctx.State.Get(ctx, "items", "old")
				if err != nil {
					return nil, err
				}
				if !strings.Contains(string(got), `"schema_version":2`) || !strings.Contains(string(got), "migrated-from-v1") {
					t.Errorf("migrated v1 record = %s", got)
				}
				// 迁移后物理记录已用 CAS 写回，再次读取不重复迁移。
				if physical, err := base.Get(ctx, "plugin/schema/items", "old"); err != nil || string(physical) != string(got) {
					t.Errorf("physical migrated v1 = (%s, %v), want %s", physical, err, got)
				}
				got, err = pctx.State.Get(ctx, "items", "legacy")
				if err != nil {
					return nil, err
				}
				if !strings.Contains(string(got), `"schema_version":2`) || !strings.Contains(string(got), "legacy-v0") {
					t.Errorf("migrated legacy record = %s", got)
				}
				if _, err := pctx.State.Get(ctx, "items", "future"); !errors.Is(err, ErrStateSchemaIncompatible) {
					t.Errorf("future Get err = %v, want ErrStateSchemaIncompatible", err)
				}
				if physical, _ := base.Get(ctx, "plugin/schema/items", "future"); string(physical) != string(futureV3) {
					t.Errorf("future record modified: %s", physical)
				}
				if _, err := pctx.State.Get(ctx, "items", "corrupt"); !errors.Is(err, ErrStateSchemaCorrupt) {
					t.Errorf("corrupt Get err = %v, want ErrStateSchemaCorrupt", err)
				}
				if physical, _ := base.Get(ctx, "plugin/schema/items", "corrupt"); string(physical) != string(corrupt) {
					t.Errorf("corrupt record modified: %s", physical)
				}
				// 写入必须带当前 schema_version；旧/未来版本被拒绝且不覆盖原值。
				if err := pctx.State.Put(ctx, "items", "write-old", []byte(`{"schema_version":1,"value":"old"}`)); !errors.Is(err, ErrStateSchemaIncompatible) {
					t.Errorf("Put old schema err = %v, want ErrStateSchemaIncompatible", err)
				}
				if err := pctx.State.Put(ctx, "items", "write-missing", []byte(`{"value":"missing"}`)); !errors.Is(err, ErrStateSchemaIncompatible) {
					t.Errorf("Put missing schema err = %v, want ErrStateSchemaIncompatible", err)
				}
				valid := []byte(`{"schema_version":2,"value":"current"}`)
				if err := pctx.State.Put(ctx, "items", "write-current", valid); err != nil {
					t.Errorf("Put current schema: %v", err)
				}
				if _, err := pctx.State.CAS(ctx, "items", "write-current", valid, []byte(`{"schema_version":3,"value":"future"}`)); !errors.Is(err, ErrStateSchemaIncompatible) {
					t.Errorf("CAS future schema err = %v, want ErrStateSchemaIncompatible", err)
				}
				if raw, _ := base.Get(ctx, "plugin/schema/items", "write-current"); string(raw) != string(valid) {
					t.Errorf("CAS rejected write changed record: %s", raw)
				}
				return "schema", nil
			},
		}
	}); err != nil {
		t.Fatal(err)
	}
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg, State: base})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = h.Stop(ctx) }()
	if calls.Load() < 2 {
		t.Fatalf("migration hook calls = %d, want >=2 (v1+legacy)", calls.Load())
	}
	// 再次读取已迁移记录不触发钩子。
	before := calls.Load()
	pctx := h.contextFor(ctx, "schema")
	if _, err := pctx.State.Get(ctx, "items", "old"); err != nil {
		t.Fatalf("second Get old: %v", err)
	}
	if calls.Load() != before {
		t.Fatalf("migration hook called again for current record: before=%d after=%d", before, calls.Load())
	}
}

func TestDescriptorStateSchemaMissingHookAndRegistryValidation649(t *testing.T) {
	ctx := context.Background()
	base := state.NewMemory()
	if err := base.Put(ctx, "plugin/nohook/items", "old", []byte(`{"schema_version":1}`)); err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: func() Manifest {
				m := testNamespaceManifest("nohook", SourceNative, IsolationInProc)
				m.StateSchemaVersion = 2
				return m
			}(),
			Setup: func(pctx *Context) (any, error) {
				if _, err := pctx.State.Get(ctx, "items", "old"); !errors.Is(err, ErrStateSchemaIncompatible) {
					return nil, errors.New("old record without hook was not rejected: " + errString(err))
				}
				if raw, _ := base.Get(ctx, "plugin/nohook/items", "old"); string(raw) != `{"schema_version":1}` {
					return nil, errors.New("old record bytes changed: " + string(raw))
				}
				return "ok", nil
			},
		}
	}); err != nil {
		t.Fatal(err)
	}
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg, State: base})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = h.Stop(ctx) }()

	bad := NewRegistry()
	err = bad.Register(func() *Descriptor {
		return &Descriptor{
			Manifest:     testNamespaceManifest("bad", SourceNative, IsolationInProc),
			MigrateState: func(context.Context, StateMigration) ([]byte, error) { return nil, nil },
		}
	})
	if err == nil || !strings.Contains(err.Error(), "migrate_state hook requires manifest state_schema_version > 0") {
		t.Fatalf("Register hook without schema err = %v", err)
	}
}

func TestPluginStateMigrationConcurrentReadsCAS649(t *testing.T) {
	ctx := context.Background()
	base := state.NewMemory()
	if err := base.Put(ctx, "plugin/race/items", "k", []byte(`{"schema_version":1,"v":1}`)); err != nil {
		t.Fatal(err)
	}
	var migrations atomic.Int32
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: func() Manifest {
				m := testNamespaceManifest("race", SourceNative, IsolationInProc)
				m.StateSchemaVersion = 2
				return m
			}(),
			MigrateState: func(_ context.Context, req StateMigration) ([]byte, error) {
				migrations.Add(1)
				var payload map[string]any
				if err := jsonx.Unmarshal(req.Raw, &payload); err != nil {
					return nil, err
				}
				payload["schema_version"] = req.ToVersion
				payload["v"] = 2
				return jsonx.Marshal(payload)
			},
			Setup: func(pctx *Context) (any, error) {
				const readers = 8
				var wg sync.WaitGroup
				start := make(chan struct{})
				results := make([]string, readers)
				errs := make([]error, readers)
				for i := range readers {
					wg.Add(1)
					go func(i int) {
						defer wg.Done()
						<-start
						raw, err := pctx.State.Get(ctx, "items", "k")
						results[i], errs[i] = string(raw), err
					}(i)
				}
				close(start)
				wg.Wait()
				for i := range readers {
					if errs[i] != nil || results[i] != `{"schema_version":2,"v":2}` {
						return nil, errors.New("concurrent migrated read failed: " + errString(errs[i]) + " raw=" + results[i])
					}
				}
				return "race", nil
			},
		}
	}); err != nil {
		t.Fatal(err)
	}
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg, State: base})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Stop(ctx) }()
	if raw, _ := base.Get(ctx, "plugin/race/items", "k"); string(raw) != `{"schema_version":2,"v":2}` {
		t.Fatalf("physical record after concurrent migration = %s", raw)
	}
	if migrations.Load() == 0 {
		t.Fatal("migration hook never invoked")
	}
}
