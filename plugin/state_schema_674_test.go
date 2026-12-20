package plugin

// 回归 #674：对应缺陷的确定性回归测试。

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/redisstore"
)

func stateBackendCases674(t *testing.T) []stateBackendCase {
	t.Helper()
	cases := stateBackendCases()
	cases = append(cases, stateBackendCase{"redis", func(t *testing.T) state.Store {
		raw := os.Getenv("REDIS_URL")
		if raw == "" {
			t.Skip("REDIS_URL not set; skipping Redis plugin state guard test (explicit local skip)")
		}
		opt, err := redis.ParseURL(raw)
		if err != nil {
			t.Fatalf("parse REDIS_URL: %v", err)
		}
		client := redis.NewClient(opt)
		prefix := "plugin-guard-674-" + testutil.UniqueName(t, "") + ":"
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			iter := client.Scan(ctx, 0, escapeRedisPattern674(prefix)+"*", 128).Iterator()
			var keys []string
			for key := range iter.Vals(ctx) {
				keys = append(keys, key)
			}
			if len(keys) > 0 {
				_ = client.Del(ctx, keys...).Err()
			}
			_ = client.Close()
		})
		store, err := redisstore.Open(context.Background(), redisstore.Config{Client: client, Prefix: prefix})
		if err != nil {
			t.Fatalf("redisstore.Open: %v", err)
		}
		return store
	}})
	return cases
}

func escapeRedisPattern674(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '*', '?', '[', ']', '\\':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func snapshotEntries674(t *testing.T, base state.Store) map[string]state.Entry {
	t.Helper()
	entries, err := state.SnapshotAll(context.Background(), base)
	if err != nil {
		t.Fatalf("SnapshotAll: %v", err)
	}
	out := make(map[string]state.Entry, len(entries))
	for _, entry := range entries {
		out[entry.Namespace+"\x00"+entry.Key] = entry.Clone()
	}
	return out
}

func assertEntryPreserved674(t *testing.T, label string, before, after state.Entry) {
	t.Helper()
	if !bytes.Equal(before.Value, after.Value) {
		t.Fatalf("%s bytes changed: before=%q after=%q", label, before.Value, after.Value)
	}
	beforeExp := before.ExpiresAt != nil
	afterExp := after.ExpiresAt != nil
	if beforeExp != afterExp {
		t.Fatalf("%s TTL presence changed: before=%v after=%v", label, beforeExp, afterExp)
	}
	if beforeExp && !before.ExpiresAt.Equal(*after.ExpiresAt) {
		// Redis TTL 以毫秒精度和相对剩余时间恢复绝对过期时间，两次只读快照之间
		// 会有亚毫秒级漂移；允许 1s 容差仍能捕获 TTL 被清除或重设为原始时长。
		delta := before.ExpiresAt.Sub(*after.ExpiresAt)
		if delta < -time.Second || delta > time.Second {
			t.Fatalf("%s TTL changed: before=%v after=%v", label, *before.ExpiresAt, *after.ExpiresAt)
		}
	}
}

func TestPluginStateFutureVersionWriteGuardsBackendMatrix674(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	ctx := context.Background()
	futureV3 := []byte(`{"schema_version":3,"value":"future"}`)
	corrupt := []byte(`{broken`)
	legacy := []byte(`{"value":"legacy-v0"}`)
	current := []byte(`{"schema_version":2,"value":"current"}`)
	current2 := []byte(`{"schema_version":2,"value":"current-2"}`)
	physicalNS := "plugin/guard674/items"

	for _, backend := range stateBackendCases674(t) {
		t.Run(backend.name, func(t *testing.T) {
			base := backend.open(t)
			seed := func(key string, value []byte, ttl time.Duration) {
				var opts []state.Opt
				if ttl > 0 {
					opts = append(opts, state.WithTTL(ttl))
				}
				if err := base.Put(ctx, physicalNS, key, value, opts...); err != nil {
					t.Fatalf("seed %s: %v", key, err)
				}
			}
			seed("future-key", futureV3, time.Hour)
			seed("corrupt-key", corrupt, time.Hour)
			seed("legacy-write", legacy, time.Hour)
			seed("legacy-delete", legacy, 0)
			seed("legacy-cas", legacy, 0)
			seed("legacy-deleteif", legacy, 0)
			before := snapshotEntries674(t, base)

			var setupErrs []string
			expectErr := func(op string, err error, want error) {
				if !errors.Is(err, want) {
					setupErrs = append(setupErrs, op+": err="+errString(err)+" want "+want.Error())
				}
			}
			reg := NewRegistry()
			if err := reg.Register(func() *Descriptor {
				return &Descriptor{
					Manifest: func() Manifest {
						m := testNamespaceManifest("guard674", SourceNative, IsolationInProc)
						m.StateSchemaVersion = 2
						return m
					}(),
					Setup: func(pctx *Context) (any, error) {
						// Future-version record: every Get/List/mutation operation must fail typed.
						_, err := pctx.State.Get(ctx, "items", "future-key")
						expectErr("Get future", err, ErrStateSchemaIncompatible)
						_, err = pctx.State.List(ctx, "items", "future-key", 0)
						expectErr("List future", err, ErrStateSchemaIncompatible)
						expectErr("Put over future", pctx.State.Put(ctx, "items", "future-key", current), ErrStateSchemaIncompatible)
						_, err = pctx.State.CAS(ctx, "items", "future-key", futureV3, current)
						expectErr("CAS future old=future", err, ErrStateSchemaIncompatible)
						_, err = pctx.State.CAS(ctx, "items", "future-key", nil, current)
						expectErr("CAS future old=nil", err, ErrStateSchemaIncompatible)
						_, err = state.CASWithTTL(ctx, pctx.State, "items", "future-key", futureV3, current, time.Minute)
						expectErr("CASWithTTL future old=future", err, ErrStateSchemaIncompatible)
						_, err = state.CASWithTTL(ctx, pctx.State, "items", "future-key", nil, current, time.Minute)
						expectErr("CASWithTTL future old=nil", err, ErrStateSchemaIncompatible)
						expectErr("Delete future", pctx.State.Delete(ctx, "items", "future-key"), ErrStateSchemaIncompatible)
						_, err = state.DeleteIf(ctx, pctx.State, "items", "future-key", futureV3)
						expectErr("DeleteIf future old=future", err, ErrStateSchemaIncompatible)
						_, err = state.DeleteIf(ctx, pctx.State, "items", "future-key", current)
						expectErr("DeleteIf future old=current", err, ErrStateSchemaIncompatible)

						// Corrupt existing records are preserved and fail typed.
						_, err = pctx.State.Get(ctx, "items", "corrupt-key")
						expectErr("Get corrupt", err, ErrStateSchemaCorrupt)
						expectErr("Put over corrupt", pctx.State.Put(ctx, "items", "corrupt-key", current), ErrStateSchemaCorrupt)
						_, err = pctx.State.CAS(ctx, "items", "corrupt-key", corrupt, current)
						expectErr("CAS corrupt", err, ErrStateSchemaCorrupt)
						expectErr("Delete corrupt", pctx.State.Delete(ctx, "items", "corrupt-key"), ErrStateSchemaCorrupt)
						_, err = state.DeleteIf(ctx, pctx.State, "items", "corrupt-key", corrupt)
						expectErr("DeleteIf corrupt", err, ErrStateSchemaCorrupt)

						// Current/N and legacy paths keep working.
						if err := pctx.State.Put(ctx, "items", "new-current", current); err != nil {
							setupErrs = append(setupErrs, "Put new current: "+errString(err))
						}
						if ok, err := pctx.State.CAS(ctx, "items", "new-current", current, current2); err != nil || !ok {
							setupErrs = append(setupErrs, "CAS current ok="+boolString(ok)+" err="+errString(err))
						}
						if ok, err := state.CASWithTTL(ctx, pctx.State, "items", "new-current", current2, current, time.Minute); err != nil || !ok {
							setupErrs = append(setupErrs, "CASWithTTL current ok="+boolString(ok)+" err="+errString(err))
						}
						if ok, err := state.DeleteIf(ctx, pctx.State, "items", "new-current", current); err != nil || !ok {
							setupErrs = append(setupErrs, "DeleteIf current ok="+boolString(ok)+" err="+errString(err))
						}
						if err := pctx.State.Put(ctx, "items", "delete-me", current); err != nil {
							setupErrs = append(setupErrs, "Put delete-me: "+errString(err))
						}
						if err := pctx.State.Delete(ctx, "items", "delete-me"); err != nil {
							setupErrs = append(setupErrs, "Delete current: "+errString(err))
						}
						if err := pctx.State.Delete(ctx, "items", "missing-key"); err != nil {
							setupErrs = append(setupErrs, "Delete missing: "+errString(err))
						}
						// Wrong schema writes still rejected.
						expectErr("Put wrong schema", pctx.State.Put(ctx, "items", "wrong", []byte(`{"schema_version":1}`)), ErrStateSchemaIncompatible)
						_, err = pctx.State.CAS(ctx, "items", "wrong", nil, []byte(`{"schema_version":3}`))
						expectErr("CAS future new", err, ErrStateSchemaIncompatible)

						// Legacy 0 paths: Put overwrite, CAS migration, DeleteIf, Delete.
						if err := pctx.State.Put(ctx, "items", "legacy-write", current); err != nil {
							setupErrs = append(setupErrs, "Put legacy: "+errString(err))
						}
						if ok, err := pctx.State.CAS(ctx, "items", "legacy-cas", legacy, current); err != nil || !ok {
							setupErrs = append(setupErrs, "CAS legacy migration ok="+boolString(ok)+" err="+errString(err))
						}
						if ok, err := state.DeleteIf(ctx, pctx.State, "items", "legacy-deleteif", legacy); err != nil || !ok {
							setupErrs = append(setupErrs, "DeleteIf legacy ok="+boolString(ok)+" err="+errString(err))
						}
						if err := pctx.State.Delete(ctx, "items", "legacy-delete"); err != nil {
							setupErrs = append(setupErrs, "Delete legacy: "+errString(err))
						}
						return "guard674", nil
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
			if len(setupErrs) > 0 {
				t.Fatalf("guard failures:\n%s", strings.Join(setupErrs, "\n"))
			}
			after := snapshotEntries674(t, base)
			for _, key := range []string{"future-key", "corrupt-key"} {
				id := physicalNS + "\x00" + key
				b, ok := before[id]
				if !ok {
					t.Fatalf("missing before snapshot for %s", key)
				}
				a, ok := after[id]
				if !ok {
					t.Fatalf("%s disappeared after denied mutations", key)
				}
				assertEntryPreserved674(t, key, b, a)
			}
			// Legacy/current mutations succeeded as expected.
			if got, err := base.Get(ctx, physicalNS, "legacy-write"); err != nil || string(got) != string(current) {
				t.Fatalf("legacy-write = (%q, %v), want overwritten current", got, err)
			}
			if got, err := base.Get(ctx, physicalNS, "legacy-cas"); err != nil || string(got) != string(current) {
				t.Fatalf("legacy-cas = (%q, %v), want migrated current", got, err)
			}
			for _, key := range []string{"legacy-delete", "legacy-deleteif", "new-current", "delete-me"} {
				if _, err := base.Get(ctx, physicalNS, key); !errors.Is(err, state.ErrNotFound) {
					t.Fatalf("%s still present after delete: %v", key, err)
				}
			}
		})
	}
}

func TestPluginStateUnversionedSchemaZeroKeepsRawBehavior674(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	ctx := context.Background()
	physicalNS := "plugin/raw674/items"
	for _, backend := range stateBackendCases674(t) {
		t.Run(backend.name, func(t *testing.T) {
			base := backend.open(t)
			if err := base.Put(ctx, physicalNS, "future-put", []byte(`{"schema_version":99,"v":"future"}`)); err != nil {
				t.Fatal(err)
			}
			if err := base.Put(ctx, physicalNS, "future-delete", []byte(`{"schema_version":99,"v":"future"}`)); err != nil {
				t.Fatal(err)
			}
			reg := NewRegistry()
			if err := reg.Register(func() *Descriptor {
				return &Descriptor{
					Manifest: testNamespaceManifest("raw674", SourceNative, IsolationInProc),
					Setup: func(pctx *Context) (any, error) {
						if err := pctx.State.Put(ctx, "items", "future-put", []byte(`{"raw":"older-binary"}`)); err != nil {
							return nil, err
						}
						if err := pctx.State.Delete(ctx, "items", "future-delete"); err != nil {
							return nil, err
						}
						return "raw674", nil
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
			if got, err := base.Get(ctx, physicalNS, "future-put"); err != nil || string(got) != `{"raw":"older-binary"}` {
				t.Fatalf("unversioned Put = (%q, %v), want raw overwrite", got, err)
			}
			if _, err := base.Get(ctx, physicalNS, "future-delete"); !errors.Is(err, state.ErrNotFound) {
				t.Fatalf("unversioned Delete left record: %v", err)
			}
		})
	}
}

func boolString(v bool) string {
	if v {
		return "true"
	}
	return "false"
}
