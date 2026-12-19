package plugin

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/encrypted"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

func testNamespaceManifest(name string, source SourceKind, isolation Isolation, namespaces ...string) Manifest {
	return Manifest{
		APIVersion: APIVersion, Name: name, Version: "1.0.0",
		Scope: ScopeAccount, Source: source, Isolation: isolation,
		StateNamespaces: namespaces,
	}
}

func TestManifestAndRegistryStateNamespaceOwnership650(t *testing.T) {
	valid := testNamespaceManifest("ok", SourceBuiltin, IsolationInProc, "okstate")
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid namespace manifest rejected: %v", err)
	}
	badCases := []struct {
		name string
		edit func(*Manifest)
	}{
		{"empty", func(m *Manifest) { m.StateNamespaces = []string{""} }},
		{"invalid chars", func(m *Manifest) { m.StateNamespaces = []string{"Bad/Name"} }},
		{"reserved core", func(m *Manifest) { m.StateNamespaces = []string{"fsm"} }},
		{"reserved plugin prefix", func(m *Manifest) { m.StateNamespaces = []string{"wasm"} }},
		{"duplicate", func(m *Manifest) { m.StateNamespaces = []string{"dup", "dup"} }},
		{"rebuildable duplicate", func(m *Manifest) {
			m.StateNamespaces = []string{"dup"}
			m.RebuildableStateNamespaces = []string{"dup"}
		}},
		{"reserved builtin other", func(m *Manifest) { m.StateNamespaces = []string{"permission"} }},
		{"reserved builtin wrong source", func(m *Manifest) {
			m.Name = "permission"
			m.Source = SourceNative
			m.StateNamespaces = []string{"permission"}
		}},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			m := valid
			tc.edit(&m)
			if err := m.Validate(); err == nil {
				t.Fatalf("Manifest.Validate accepted invalid namespace declaration: %+v", m)
			}
		})
	}

	reg := NewRegistry()
	register := func(m Manifest) error {
		return reg.Register(func() *Descriptor { return &Descriptor{Manifest: m} })
	}
	if err := register(testNamespaceManifest("one", SourceNative, IsolationInProc, "shared-ns")); err != nil {
		t.Fatal(err)
	}
	err := register(testNamespaceManifest("two", SourceNative, IsolationInProc, "shared-ns"))
	if err == nil || !strings.Contains(err.Error(), "already owned") {
		t.Fatalf("duplicate namespace registration err = %v, want owned error", err)
	}
	if owner, ok := reg.StateNamespaceOwner("shared-ns"); !ok || owner != "one" {
		t.Fatalf("owner = %q/%v, want one", owner, ok)
	}
	if err := register(testNamespaceManifest("permission", SourceBuiltin, IsolationInProc, "permission")); err != nil {
		t.Fatalf("builtin owner namespace rejected: %v", err)
	}
}

type testAuditSink struct {
	mu      sync.Mutex
	records []AuditRecord
}

func (s *testAuditSink) Audit(rec AuditRecord) error {
	s.mu.Lock()
	s.records = append(s.records, rec)
	s.mu.Unlock()
	return nil
}

func (s *testAuditSink) snapshot() []AuditRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]AuditRecord(nil), s.records...)
}

type stateBackendCase struct {
	name string
	open func(t *testing.T) state.Store
}

func stateBackendCases() []stateBackendCase {
	return []stateBackendCase{
		{"memory", func(t *testing.T) state.Store { return state.NewMemory() }},
		{"file", func(t *testing.T) state.Store {
			s, err := filestore.Open(filestore.Config{Dir: filepath.Join(t.TempDir(), "state")})
			if err != nil {
				t.Fatal(err)
			}
			return s
		}},
		{"sqlite", func(t *testing.T) state.Store {
			s, err := sqlitestore.Open(sqlitestore.Config{Path: filepath.Join(t.TempDir(), "state.db")})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			return s
		}},
		{"encrypted", func(t *testing.T) state.Store {
			ring, err := envelope.NewKeyring("k1", envelope.Key{ID: "k1", Material: []byte(strings.Repeat("k", 32))})
			if err != nil {
				t.Fatal(err)
			}
			s, err := encrypted.New(state.NewMemory(), encrypted.Config{Scope: "acct", Keyring: ring, AllowLegacyPlaintext: false})
			if err != nil {
				t.Fatal(err)
			}
			return s
		}},
	}
}

func TestHostStateNamespaceIsolationMatrix650(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	for _, backend := range stateBackendCases() {
		t.Run(backend.name, func(t *testing.T) {
			base := backend.open(t)
			reg := NewRegistry()
			sink := &testAuditSink{}
			if err := reg.Register(func() *Descriptor {
				return &Descriptor{
					Manifest: testNamespaceManifest("auditlog", SourceBuiltin, IsolationInProc),
					Setup:    func(*Context) (any, error) { return sink, nil },
				}
			}); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"plugin-a", "plugin-b"} {
				if err := reg.Register(func() *Descriptor {
					return &Descriptor{
						Manifest: testNamespaceManifest(name, SourceNative, IsolationInProc),
						Setup: func(pctx *Context) (any, error) {
							if err := pctx.State.Put(context.Background(), "shared", "k", []byte(name)); err != nil {
								return nil, err
							}
							if _, err := pctx.State.Get(context.Background(), "fsm", "core"); !errors.Is(err, ErrStateNamespaceForbidden) {
								return nil, errors.New("core namespace access was not denied: " + errString(err))
							}
							if _, err := pctx.State.Get(context.Background(), "plugin/plugin-b/shared", "k"); !errors.Is(err, ErrStateNamespaceForbidden) {
								return nil, errors.New("cross-plugin path access was not denied: " + errString(err))
							}
							return name, nil
						},
					}
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := reg.Register(func() *Descriptor {
				return &Descriptor{
					Manifest: testNamespaceManifest("permission", SourceBuiltin, IsolationInProc, "permission"),
					Setup: func(pctx *Context) (any, error) {
						if err := pctx.State.Put(context.Background(), "permission", "user:1", []byte("owner")); err != nil {
							return nil, err
						}
						return "permission", nil
					},
				}
			}); err != nil {
				t.Fatal(err)
			}
			// 非 owner 插件访问 permission 必须失败。
			if err := reg.Register(func() *Descriptor {
				return &Descriptor{
					Manifest: testNamespaceManifest("intruder", SourceNative, IsolationInProc),
					Setup: func(pctx *Context) (any, error) {
						if _, err := pctx.State.Get(context.Background(), "permission", "user:1"); !errors.Is(err, ErrStateNamespaceForbidden) {
							return nil, errors.New("permission namespace was not denied: " + errString(err))
						}
						return "intruder", nil
					},
				}
			}); err != nil {
				t.Fatal(err)
			}
			h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg, State: base})
			if err != nil {
				t.Fatal(err)
			}
			if err := h.Start(context.Background()); err != nil {
				t.Fatalf("Start: %v", err)
			}
			defer func() { _ = h.Stop(context.Background()) }()

			// 两个插件的同名逻辑 namespace 物理隔离。
			aRaw, err := base.Get(context.Background(), "plugin/plugin-a/shared", "k")
			if err != nil || string(aRaw) != "plugin-a" {
				t.Fatalf("plugin-a state = (%q, %v)", aRaw, err)
			}
			bRaw, err := base.Get(context.Background(), "plugin/plugin-b/shared", "k")
			if err != nil || string(bRaw) != "plugin-b" {
				t.Fatalf("plugin-b state = (%q, %v)", bRaw, err)
			}
			// 内置 permission 保留原有物理 namespace 数据，核心 fsm 未被写入。
			permRaw, err := base.Get(context.Background(), "permission", "user:1")
			if err != nil || string(permRaw) != "owner" {
				t.Fatalf("permission legacy state = (%q, %v)", permRaw, err)
			}
			if _, err := base.Get(context.Background(), "fsm", "core"); !errors.Is(err, state.ErrNotFound) {
				t.Fatalf("core fsm namespace touched: %v", err)
			}
			// 拒绝访问产生审计记录。
			records := sink.snapshot()
			var denied int
			for _, rec := range records {
				if rec.Action == "plugin.state.denied" {
					denied++
				}
			}
			if denied < 3 {
				t.Fatalf("denied audit records = %d, want >=3 (%+v)", denied, records)
			}
		})
	}
}

func TestHostWASMScopedStateParity650(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	base := state.NewMemory()
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testNamespaceManifest("guest", SourceWASM, IsolationSandbox),
			Setup: func(pctx *Context) (any, error) {
				allowed := state.Scoped(pctx.State, "wasm/"+account.Key()+"/guest")
				if err := allowed.Put(context.Background(), "data", "k", []byte("v")); err != nil {
					return nil, err
				}
				if _, err := pctx.State.Get(context.Background(), "other", "k"); !errors.Is(err, ErrStateNamespaceForbidden) {
					return nil, errors.New("wasm state outside scoped prefix was not denied: " + errString(err))
				}
				return "guest", nil
			},
		}
	}); err != nil {
		t.Fatal(err)
	}
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg, State: base})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Stop(context.Background()) }()
	raw, err := base.Get(context.Background(), "wasm/"+account.Key()+"/guest/data", "k")
	if err != nil || string(raw) != "v" {
		t.Fatalf("wasm scoped state = (%q, %v)", raw, err)
	}
}

func errString(err error) string {
	if err == nil {
		return "<nil>"
	}
	return err.Error()
}
