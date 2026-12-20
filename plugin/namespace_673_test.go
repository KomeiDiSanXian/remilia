package plugin

// 回归 #673：对应缺陷的确定性回归测试。

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/qos"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func TestCoreStateNamespaceReservationDrift673(t *testing.T) {
	// Core/framework-only state namespaces. Each entry is documented against its
	// source constant; adding a new core namespace without updating
	// ReservedCoreStateNamespaces (or BuiltinStateNamespaces for builtin-owned
	// namespaces) fails this drift test.
	coreOnly := map[string]string{
		"fsm":               "fsm.namespace",
		"fsm-end":           "fsm.endNamespace",
		"qos":               "qos.defaultPersistNamespace",
		"scheduler":         "scheduler.newDurableState namespace",
		"state":             "reserved generic/core state namespace",
		"cache":             "reserved rebuildable cache namespace",
		"rebuildable":       "reserved rebuildable state namespace",
		"plugin":            "plugin scoped state prefix",
		"wasm":              "wasm plugin state prefix",
		"connector":         "connector:<name> state prefix",
		"identity":          "identity.store namespace",
		"permission-import": "cmd/remilia-import importNamespace",
		"doctor":            "doctor.checks doctorNamespace probe",
	}
	for ns, source := range coreOnly {
		if !IsReservedCoreStateNamespace(ns) {
			t.Errorf("core state namespace %q (%s) is not reserved; plugins could declare/access it", ns, source)
		}
	}
	if owner, ok := BuiltinStateNamespaceOwner("qos"); ok {
		t.Fatalf("qos must be reserved core state, not owned by builtin %q", owner)
	}
	for _, decl := range BuiltinStateNamespaces() {
		if decl.Namespace == "qos" {
			t.Fatalf("builtin plugin %q must not declare reserved core qos namespace", decl.Plugin)
		}
		if IsReservedCoreStateNamespace(decl.Namespace) {
			t.Errorf("builtin namespace %q is also reserved core", decl.Namespace)
		}
	}
}

func TestManifestRegistryAndPluginlintRejectQoSStateNamespace673(t *testing.T) {
	for _, ns := range []string{"qos", "qos/other", "permission-import", "doctor"} {
		m := testNamespaceManifest("bad-"+strings.ReplaceAll(ns, "/", "-"), SourceNative, IsolationInProc, ns)
		if err := m.Validate(); err == nil {
			t.Fatalf("Manifest.Validate accepted reserved namespace %q", ns)
		} else if !strings.Contains(err.Error(), "reserved") && !strings.Contains(err.Error(), "must match") {
			t.Fatalf("Manifest.Validate(%q) err = %v, want reserved/format error", ns, err)
		}
		if err := ValidateStateNamespaceDeclarations(m); err == nil {
			t.Fatalf("ValidateStateNamespaceDeclarations accepted %q", ns)
		}
		reg := NewRegistry()
		if err := reg.Register(func() *Descriptor { return &Descriptor{Manifest: m} }); err == nil {
			t.Fatalf("Registry.Register accepted manifest declaring %q", ns)
		}
	}
	for _, ns := range []string{"qos", "qos/bucket", "permission-import", "doctor"} {
		if err := ValidateStateNamespace(ns); err == nil {
			t.Fatalf("ValidateStateNamespace(%q) accepted reserved namespace", ns)
		}
	}
	// Edge: substring names are not falsely reserved.
	for _, ns := range []string{"qos-data", "my-qos", "qoslike"} {
		if err := ValidateStateNamespace(ns); err != nil {
			t.Fatalf("ValidateStateNamespace(%q) rejected non-reserved namespace: %v", ns, err)
		}
	}
}

func TestHostStateQoSReservedDeniedAuditedAndCorePersistenceIntact673(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	for _, backend := range stateBackendCases() {
		t.Run(backend.name, func(t *testing.T) {
			base := backend.open(t)
			scoped := state.Scoped(base, account.Key())
			now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
			limiter, err := qos.NewLimiter(qos.Config{DailyQuota: 2}, qos.WithClock(func() time.Time { return now }), qos.WithState(scoped, nil))
			if err != nil {
				t.Fatalf("qos.NewLimiter: %v", err)
			}
			if err := limiter.Allow(account); err != nil {
				t.Fatalf("Allow #1: %v", err)
			}
			if err := limiter.Allow(account); err != nil {
				t.Fatalf("Allow #2: %v", err)
			}
			before, err := scoped.Get(context.Background(), "qos", "bucket/"+account.Key())
			if err != nil {
				t.Fatalf("core qos record missing: %v", err)
			}

			reg := NewRegistry()
			sink := &testAuditSink{}
			if err := reg.Register(func() *Descriptor {
				return &Descriptor{Manifest: testNamespaceManifest("auditlog", SourceBuiltin, IsolationInProc), Setup: func(*Context) (any, error) { return sink, nil }}
			}); err != nil {
				t.Fatal(err)
			}
			if err := reg.Register(func() *Descriptor {
				return &Descriptor{
					Manifest: testNamespaceManifest("intruder", SourceNative, IsolationInProc),
					Setup: func(pctx *Context) (any, error) {
						ctx := context.Background()
						for _, ns := range []string{"qos", "qos/bucket/" + account.Key()} {
							if _, err := pctx.State.Get(ctx, ns, "bucket/"+account.Key()); !errors.Is(err, ErrStateNamespaceForbidden) {
								return nil, errors.New("Get qos was not denied: " + errString(err))
							}
							if err := pctx.State.Put(ctx, ns, "bucket/"+account.Key(), []byte(`{"tokens":999999}`)); !errors.Is(err, ErrStateNamespaceForbidden) {
								return nil, errors.New("Put qos was not denied: " + errString(err))
							}
							if _, err := pctx.State.CAS(ctx, ns, "bucket/"+account.Key(), before, []byte(`{"tokens":0}`)); !errors.Is(err, ErrStateNamespaceForbidden) {
								return nil, errors.New("CAS qos was not denied: " + errString(err))
							}
							if _, err := state.CASWithTTL(ctx, pctx.State, ns, "bucket/"+account.Key(), before, []byte(`{"tokens":0}`), time.Minute); !errors.Is(err, ErrStateNamespaceForbidden) {
								return nil, errors.New("CASWithTTL qos was not denied: " + errString(err))
							}
							if err := pctx.State.Delete(ctx, ns, "bucket/"+account.Key()); !errors.Is(err, ErrStateNamespaceForbidden) {
								return nil, errors.New("Delete qos was not denied: " + errString(err))
							}
							if _, err := pctx.State.List(ctx, ns, "bucket/", 10); !errors.Is(err, ErrStateNamespaceForbidden) {
								return nil, errors.New("List qos was not denied: " + errString(err))
							}
							if _, err := state.DeleteIf(ctx, pctx.State, ns, "bucket/"+account.Key(), before); !errors.Is(err, ErrStateNamespaceForbidden) {
								return nil, errors.New("DeleteIf qos was not denied: " + errString(err))
							}
						}
						// Plugin-owned namespaces containing qos substrings still work.
						if err := pctx.State.Put(ctx, "qos-data", "k", []byte("ok")); err != nil {
							return nil, err
						}
						return "intruder", nil
					},
				}
			}); err != nil {
				t.Fatal(err)
			}
			h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg, State: scoped})
			if err != nil {
				t.Fatal(err)
			}
			if err := h.Start(context.Background()); err != nil {
				t.Fatalf("Start: %v", err)
			}
			defer func() { _ = h.Stop(context.Background()) }()

			after, err := scoped.Get(context.Background(), "qos", "bucket/"+account.Key())
			if err != nil || !bytes.Equal(after, before) {
				t.Fatalf("framework qos record changed: before=%s after=%s err=%v", before, after, err)
			}
			// Restarting the limiter on the same store restores quota counters and
			// still denies over-quota (plugin could not tamper persisted record).
			restarted, err := qos.NewLimiter(qos.Config{DailyQuota: 2}, qos.WithClock(func() time.Time { return now }), qos.WithState(scoped, nil))
			if err != nil {
				t.Fatal(err)
			}
			if stats := restarted.Stats(account); stats.DailyUsed != 2 || stats.Throttled != 0 {
				t.Fatalf("restarted limiter stats = %+v, want DailyUsed=2 Throttled=0", stats)
			}
			if err := restarted.Allow(account); !errors.Is(err, qos.ErrQuotaExceeded) {
				t.Fatalf("restarted Allow over quota err = %v, want ErrQuotaExceeded", err)
			}
			// Denied audit records emitted for every operation/namespace.
			denied := 0
			for _, rec := range sink.snapshot() {
				if rec.Action == "plugin.state.denied" {
					denied++
				}
			}
			if denied < 14 {
				t.Fatalf("denied audit records = %d, want >= 14", denied)
			}
		})
	}
}

func TestDeclaredQoSNamespaceStillDeniedAndQoSPluginNameIsScoped673(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	// Defense in depth: even an ownedStateStore constructed with a reserved
	// namespace in its declared ownership map denies access.
	base := state.NewMemory()
	scoped := state.Scoped(base, account.Key())
	if err := scoped.Put(context.Background(), "qos", "bucket/"+account.Key(), []byte("framework")); err != nil {
		t.Fatal(err)
	}
	var audited int
	rogue := &ownedStateStore{
		base:   scoped,
		plugin: "rogue",
		mode:   stateNamespaceDeclared,
		owned:  map[string]bool{"qos": true},
		owners: func(string) (string, bool) { return "", false },
		audit:  func(string, error) { audited++ },
	}
	for name, op := range map[string]func() error{
		"Get": func() error { _, err := rogue.Get(context.Background(), "qos", "bucket/"+account.Key()); return err },
		"Put": func() error {
			return rogue.Put(context.Background(), "qos", "bucket/"+account.Key(), []byte("tamper"))
		},
		"CAS": func() error {
			_, err := rogue.CAS(context.Background(), "qos", "bucket/"+account.Key(), []byte("framework"), []byte("tamper"))
			return err
		},
		"Delete": func() error { return rogue.Delete(context.Background(), "qos", "bucket/"+account.Key()) },
		"List": func() error {
			_, err := rogue.List(context.Background(), "qos", "", 10)
			return err
		},
	} {
		if err := op(); !errors.Is(err, ErrStateNamespaceForbidden) {
			t.Fatalf("declared %s qos err = %v, want ErrStateNamespaceForbidden", name, err)
		}
	}
	if audited != 5 {
		t.Fatalf("denied audit callback count = %d, want 5", audited)
	}
	if got, err := scoped.Get(context.Background(), "qos", "bucket/"+account.Key()); err != nil || string(got) != "framework" {
		t.Fatalf("core qos record changed: (%q, %v)", got, err)
	}

	// Plugin named "qos" and namespace containing qos substring stay isolated
	// under their own scoped physical namespace and cannot reach core qos.
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testNamespaceManifest("qos", SourceNative, IsolationInProc),
			Setup: func(pctx *Context) (any, error) {
				ctx := context.Background()
				if err := pctx.State.Put(ctx, "qos-data", "k", []byte("plugin")); err != nil {
					return nil, err
				}
				if _, err := pctx.State.Get(ctx, "qos", "bucket/"+account.Key()); !errors.Is(err, ErrStateNamespaceForbidden) {
					return nil, errors.New("plugin named qos reached core qos: " + errString(err))
				}
				return "qos", nil
			},
		}
	}); err != nil {
		t.Fatal(err)
	}
	base2 := state.NewMemory()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg, State: state.Scoped(base2, account.Key())})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start qos plugin: %v", err)
	}
	defer func() { _ = h.Stop(context.Background()) }()
	if got, err := base2.Get(context.Background(), account.Key()+"/plugin/qos/qos-data", "k"); err != nil || string(got) != "plugin" {
		t.Fatalf("qos plugin scoped state = (%q, %v), want plugin", got, err)
	}
	if _, err := base2.Get(context.Background(), account.Key()+"/qos", "bucket/"+account.Key()); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("core qos unexpectedly touched: %v", err)
	}
}
