package plugin

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/encrypted"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/redisstore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
	"path/filepath"
)

func TestManifestAndRegistryRejectWASMStateSchemaVersion676(t *testing.T) {
	wasm := testNamespaceManifest("external", SourceWASM, IsolationSandbox)
	wasm.StateSchemaVersion = 0
	if err := wasm.Validate(); err != nil {
		t.Fatalf("WASM state_schema_version=0 rejected: %v", err)
	}
	for _, version := range []int{1, 2, 99} {
		m := wasm
		m.StateSchemaVersion = version
		err := m.Validate()
		if !errors.Is(err, ErrStateSchemaMigrationUnsupported) || !strings.Contains(err.Error(), "state_schema_version") {
			t.Fatalf("WASM state_schema_version=%d Validate err = %v, want ErrStateSchemaMigrationUnsupported", version, err)
		}
		// Registry.Register 必须在写入注册表/namespace 前拒绝。
		reg := NewRegistry()
		regErr := reg.Register(func() *Descriptor { return &Descriptor{Manifest: m} })
		if !errors.Is(regErr, ErrStateSchemaMigrationUnsupported) || len(reg.Names()) != 0 {
			t.Fatalf("Register WASM schema=%d err = %v names=%v, want sentinel and empty registry", version, regErr, reg.Names())
		}
		// Verify 先校验 Manifest，再走信任策略；同样必须返回 sentinel。
		verifyErr := reg.Verify(&Descriptor{Manifest: m}, []byte("artifact"))
		if !errors.Is(verifyErr, ErrStateSchemaMigrationUnsupported) {
			t.Fatalf("Verify WASM schema=%d err = %v, want ErrStateSchemaMigrationUnsupported", version, verifyErr)
		}
	}
	negative := wasm
	negative.StateSchemaVersion = -1
	if err := negative.Validate(); err == nil || errors.Is(err, ErrStateSchemaMigrationUnsupported) || !strings.Contains(err.Error(), ">= 0") {
		t.Fatalf("WASM negative schema err = %v, want >= 0 validation", err)
	}

	// 内置/原生 Go 插件继续支持版本化状态与迁移钩子（#649 契约不变）。
	for _, source := range []SourceKind{SourceBuiltin, SourceNative} {
		m := testNamespaceManifest("native", source, IsolationInProc)
		m.StateSchemaVersion = 2
		if err := m.Validate(); err != nil {
			t.Fatalf("%s state_schema_version=2 rejected: %v", source, err)
		}
		reg := NewRegistry()
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest:     m,
				MigrateState: func(context.Context, StateMigration) ([]byte, error) { return nil, nil },
			}
		}); err != nil {
			t.Fatalf("Register %s schema=2 with MigrateState: %v", source, err)
		}
	}
}

func backendCases676(t *testing.T) []struct {
	name string
	open func(*testing.T) state.Store
} {
	t.Helper()
	ring, err := envelope.NewKeyring("k1", envelope.Key{ID: "k1", Material: []byte(strings.Repeat("k", 32))})
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	return []struct {
		name string
		open func(*testing.T) state.Store
	}{
		{"memory", func(*testing.T) state.Store { return state.NewMemory() }},
		{"file", func(t *testing.T) state.Store {
			s, err := filestore.Open(filestore.Config{Dir: filepath.Join(t.TempDir(), "state")})
			if err != nil {
				t.Fatalf("filestore.Open: %v", err)
			}
			return s
		}},
		{"sqlite", func(t *testing.T) state.Store {
			s, err := sqlitestore.Open(sqlitestore.Config{Path: filepath.Join(t.TempDir(), "state.db")})
			if err != nil {
				t.Fatalf("sqlitestore.Open: %v", err)
			}
			t.Cleanup(func() { _ = s.Close() })
			return s
		}},
		{"encrypted", func(t *testing.T) state.Store {
			s, err := encrypted.New(state.NewMemory(), encrypted.Config{Scope: "acct", Keyring: ring, AllowLegacyPlaintext: false})
			if err != nil {
				t.Fatalf("encrypted.New: %v", err)
			}
			return s
		}},
		{"redis", func(t *testing.T) state.Store {
			raw := strings.TrimSpace(os.Getenv("REDIS_URL"))
			if raw == "" {
				t.Skip("REDIS_URL not set; skipping Redis plugin state schema integration test")
			}
			opt, err := redis.ParseURL(raw)
			if err != nil {
				t.Fatalf("redis.ParseURL: %v", err)
			}
			client := redis.NewClient(opt)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := client.Ping(ctx).Err(); err != nil {
				t.Fatalf("redis Ping: %v", err)
			}
			prefix := testutil.UniqueName(t, "plugin676-state-") + ":"
			store, err := redisstore.Open(context.Background(), redisstore.Config{Client: client, Prefix: prefix})
			if err != nil {
				_ = client.Close()
				t.Fatalf("redisstore.Open: %v", err)
			}
			t.Cleanup(func() {
				cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cleanupCancel()
				iter := client.Scan(cleanupCtx, 0, prefix+"*", 256).Iterator()
				var keys []string
				for key := range iter.Vals(cleanupCtx) {
					keys = append(keys, key)
				}
				if len(keys) > 0 {
					_ = client.Del(cleanupCtx, keys...).Err()
				}
				_ = store.Close()
				_ = client.Close()
			})
			return store
		}},
	}
}

func TestPluginStateSchemaLegacyCurrentFutureCorruptAcrossBackends676(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	for _, backend := range backendCases676(t) {
		t.Run(backend.name, func(t *testing.T) {
			base := backend.open(t)
			legacyV0 := []byte(`{"value":"legacy-v0"}`)
			oldV1 := []byte(`{"schema_version":1,"value":"old-v1"}`)
			currentV2 := []byte(`{"schema_version":2,"value":"current-v2"}`)
			futureV3 := []byte(`{"schema_version":3,"value":"future-v3"}`)
			corrupt := []byte(`{broken`)
			for key, value := range map[string][]byte{
				"legacy": legacyV0, "old": oldV1, "current": currentV2, "future": futureV3, "corrupt": corrupt,
			} {
				if err := base.Put(ctx, "plugin/schema/items", key, value); err != nil {
					t.Fatalf("seed %s: %v", key, err)
				}
			}

			var calls atomic.Int32
			reg := NewRegistry()
			if err := reg.Register(func() *Descriptor {
				m := testNamespaceManifest("schema", SourceNative, IsolationInProc)
				m.StateSchemaVersion = 2
				return &Descriptor{
					Manifest: m,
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
						old, err := pctx.State.Get(ctx, "items", "old")
						if err != nil || !strings.Contains(string(old), `"schema_version":2`) || !strings.Contains(string(old), "migrated-from-v1") {
							return nil, errors.New("old v1 record migration failed: " + string(old) + " err=" + errString(err))
						}
						legacy, err := pctx.State.Get(ctx, "items", "legacy")
						if err != nil || !strings.Contains(string(legacy), `"schema_version":2`) || !strings.Contains(string(legacy), "legacy-v0") {
							return nil, errors.New("legacy v0 record migration failed: " + string(legacy) + " err=" + errString(err))
						}
						current, err := pctx.State.Get(ctx, "items", "current")
						if err != nil || string(current) != string(currentV2) {
							return nil, errors.New("current record read changed: " + string(current) + " err=" + errString(err))
						}
						if _, err := pctx.State.Get(ctx, "items", "future"); !errors.Is(err, ErrStateSchemaIncompatible) {
							return nil, errors.New("future record err = " + errString(err) + ", want ErrStateSchemaIncompatible")
						}
						if raw, getErr := base.Get(ctx, "plugin/schema/items", "future"); getErr != nil || string(raw) != string(futureV3) {
							return nil, errors.New("future record bytes changed: " + string(raw))
						}
						if _, err := pctx.State.Get(ctx, "items", "corrupt"); !errors.Is(err, ErrStateSchemaCorrupt) {
							return nil, errors.New("corrupt record err = " + errString(err) + ", want ErrStateSchemaCorrupt")
						}
						if raw, getErr := base.Get(ctx, "plugin/schema/items", "corrupt"); getErr != nil || string(raw) != string(corrupt) {
							return nil, errors.New("corrupt record bytes changed: " + string(raw))
						}
						if err := pctx.State.Put(ctx, "items", "write-old", []byte(`{"schema_version":1}`)); !errors.Is(err, ErrStateSchemaIncompatible) {
							return nil, errors.New("Put old schema err = " + errString(err))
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
				t.Fatalf("migration calls = %d, want >= 2 (old v1 + legacy v0)", calls.Load())
			}
			// 迁移结果已通过 CAS 写回，第二次读取不再触发钩子。
			before := calls.Load()
			pctx := h.contextFor(ctx, "schema")
			got, err := pctx.State.Get(ctx, "items", "old")
			if err != nil || !strings.Contains(string(got), "migrated-from-v1") {
				t.Fatalf("second Get old = (%s, %v)", got, err)
			}
			if calls.Load() != before {
				t.Fatalf("migration hook invoked again for current record: before=%d after=%d", before, calls.Load())
			}
		})
	}
}
