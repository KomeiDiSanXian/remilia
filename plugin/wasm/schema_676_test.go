package wasm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/encrypted"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/redisstore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

func TestWasmRejectsUnsupportedStateSchemaBeforeLoad676(t *testing.T) {
	base := testManifest("external")
	base.StateSchemaVersion = 0
	if err := validateManifest(base); err != nil {
		t.Fatalf("schema0 WASM manifest rejected: %v", err)
	}
	for _, version := range []int{1, 2, 99} {
		m := base
		m.StateSchemaVersion = version
		err := validateManifest(m)
		if !errors.Is(err, ErrInvalidManifest) || !errors.Is(err, plugin.ErrStateSchemaMigrationUnsupported) ||
			!strings.Contains(err.Error(), "state_schema_version") {
			t.Fatalf("validateManifest(schema=%d) err = %v, want ErrInvalidManifest+ErrStateSchemaMigrationUnsupported", version, err)
		}
		// Factory/New/Load 必须在读取模块文件/实例化 guest 前拒绝。
		missing := filepath.Join(t.TempDir(), "missing.wasm")
		for name, call := range map[string]func() error{
			"Factory": func() error { _, err := Factory(missing, m, Options{}); return err },
			"Load":    func() error { _, err := Load(missing, m, Options{}); return err },
			"New":     func() error { _, err := New(context.Background(), missing, m, Options{}); return err },
		} {
			if err := call(); !errors.Is(err, ErrInvalidManifest) || !errors.Is(err, plugin.ErrStateSchemaMigrationUnsupported) ||
				!strings.Contains(err.Error(), "state_schema_version") || strings.Contains(err.Error(), "stat module") {
				t.Fatalf("%s(schema=%d) err = %v, want early state_schema_version rejection before stat", name, version, err)
			}
		}
	}
	negative := base
	negative.StateSchemaVersion = -1
	if err := validateManifest(negative); err == nil || errors.Is(err, plugin.ErrStateSchemaMigrationUnsupported) || !strings.Contains(err.Error(), ">= 0") {
		t.Fatalf("validateManifest(schema=-1) err = %v, want >= 0 validation", err)
	}
}

func wasmBackendCases676(t *testing.T) []struct {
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
				t.Skip("REDIS_URL not set; skipping Redis WASM state schema integration test")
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
			prefix := testutil.UniqueName(t, "wasm676-state-") + ":"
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

func TestWasmStateSchemaZeroBindingsPreserveLegacyCurrentFutureCorruptBytes676(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "1"}
	records := map[string]string{
		"legacy":  `{"value":"legacy-v0"}`,
		"old":     `{"schema_version":1,"value":"old-v1"}`,
		"current": `{"schema_version":1,"value":"current-v1"}`,
		"future":  `{"schema_version":99,"value":"future-v99"}`,
		"corrupt": `{broken`,
	}
	keys := []string{"legacy", "old", "current", "future", "corrupt"}
	calls := make([]hostCallSpec, 0, len(keys))
	for _, key := range keys {
		calls = append(calls, hostCallSpec{
			Function: HostState,
			Request:  `{"op":"get","namespace":"data","key":"` + key + `"}`,
		})
	}
	calls = append(calls, hostCallSpec{
		Function: HostState,
		Request:  `{"op":"put","namespace":"data","key":"written","value":"raw-schema-zero"}`,
	})

	for _, backend := range wasmBackendCases676(t) {
		t.Run(backend.name, func(t *testing.T) {
			base := backend.open(t)
			physicalNS := "wasm/" + account.Key() + "/schema-zero/data"
			for key, value := range records {
				if err := base.Put(ctx, physicalNS, key, []byte(value)); err != nil {
					t.Fatalf("seed %s: %v", key, err)
				}
			}
			path, layouts := writeHostCallFixture(t, fixtureOptions{}, calls...)
			manifest := manifestWithCapabilities("schema-zero", plugin.ScopeAccount, plugin.CapabilityState)
			manifest.StateSchemaVersion = 0
			p, err := New(ctx, path, manifest, Options{State: base, Account: &account})
			if err != nil {
				t.Fatalf("New schema0 WASM: %v", err)
			}
			defer func() { _ = p.Close() }()
			if _, err := p.Handle(ctx, testEvent()); err != nil {
				t.Fatalf("Handle: %v", err)
			}
			for i, key := range keys {
				result := requireOutcomeOK(t, readHostCallOutcome(t, p, layouts[i]))
				if got, _ := result["value"].(string); got != records[key] {
					t.Fatalf("schema0 guest get %s = %q, want preserved raw %q", key, got, records[key])
				}
				raw, err := base.Get(ctx, physicalNS, key)
				if err != nil || string(raw) != records[key] {
					t.Fatalf("physical record %s modified: (%q, %v), want %q", key, raw, err, records[key])
				}
			}
			requireOutcomeOK(t, readHostCallOutcome(t, p, layouts[len(keys)]))
			written, err := base.Get(ctx, physicalNS, "written")
			if err != nil || string(written) != "raw-schema-zero" {
				t.Fatalf("schema0 put physical = (%q, %v), want raw-schema-zero", written, err)
			}
		})
	}
}
