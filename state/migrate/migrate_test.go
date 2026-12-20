package migrate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/encrypted"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/redisstore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

type backendFactory struct {
	name string
	new  func(t *testing.T) state.Store
}

func backendFactories(t *testing.T) []backendFactory {
	t.Helper()
	factories := []backendFactory{
		{name: "memory", new: func(t *testing.T) state.Store {
			return state.NewMemory()
		}},
		{name: "file", new: func(t *testing.T) state.Store {
			store, err := filestore.Open(filestore.Config{Dir: filepath.Join(t.TempDir(), "state")})
			if err != nil {
				t.Fatalf("open filestore: %v", err)
			}
			return store
		}},
		{name: "sqlite", new: func(t *testing.T) state.Store {
			store, err := sqlitestore.Open(sqlitestore.Config{Path: filepath.Join(t.TempDir(), "state.db")})
			if err != nil {
				t.Fatalf("open sqlitestore: %v", err)
			}
			t.Cleanup(func() { _ = store.Close() })
			return store
		}},
	}
	if raw := os.Getenv("REDIS_URL"); raw != "" {
		factories = append(factories, backendFactory{name: "redis", new: func(t *testing.T) state.Store {
			opt, err := redis.ParseURL(raw)
			if err != nil {
				t.Fatalf("parse REDIS_URL: %v", err)
			}
			client := redis.NewClient(opt)
			prefix := "migrate-" + testutil.UniqueName(t, "") + ":"
			store, err := redisstore.Open(context.Background(), redisstore.Config{Client: client, Prefix: prefix})
			if err != nil {
				_ = client.Close()
				t.Fatalf("open redisstore: %v", err)
			}
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				iter := client.Scan(ctx, 0, escapePrefix(prefix)+"*", 128).Iterator()
				var keys []string
				for key := range iter.Vals(ctx) {
					keys = append(keys, key)
				}
				if len(keys) > 0 {
					_ = client.Del(ctx, keys...).Err()
				}
				_ = client.Close()
			})
			return store
		}})
	} else {
		t.Log("REDIS_URL not set; Redis state migration pairs skipped (explicit local skip)")
	}
	return factories
}

func escapePrefix(prefix string) string {
	var b strings.Builder
	for i := 0; i < len(prefix); i++ {
		switch prefix[i] {
		case '*', '?', '[', ']', '\\':
			b.WriteByte('\\')
		}
		b.WriteByte(prefix[i])
	}
	return b.String()
}

func seedSource(t *testing.T, store state.Store) (expiry time.Time, checksum string) {
	t.Helper()
	ctx := context.Background()
	expiry = time.Now().Add(time.Hour).UTC().Truncate(time.Millisecond)
	fsmValue := []byte(`{"schema_version":1,"value":"值-1"}`)
	if err := store.Put(ctx, "default/onebot/10001/fsm", "会话-键", fsmValue, state.WithTTL(time.Hour)); err != nil {
		t.Fatalf("Put fsm TTL: %v", err)
	}
	if err := store.Put(ctx, "default/onebot/10001/misc", "empty", nil); err != nil {
		t.Fatalf("Put empty: %v", err)
	}
	if err := store.Put(ctx, "default/onebot/10001/permission", "user:10001", []byte("owner")); err != nil {
		t.Fatalf("Put permission: %v", err)
	}
	if err := store.Put(ctx, "other/tenant/bot/acl", "user:7", []byte(`{"deny":true}`)); err != nil {
		t.Fatalf("Put other account acl: %v", err)
	}
	entries, err := state.SnapshotAll(ctx, store)
	if err != nil {
		t.Fatalf("SnapshotAll source: %v", err)
	}
	return expiry, state.ChecksumEntries(entries)
}

func checkDestinationSemantics(t *testing.T, dst state.Store, wantChecksum string) {
	t.Helper()
	ctx := context.Background()
	entries, err := state.SnapshotAll(ctx, dst)
	if err != nil {
		t.Fatalf("SnapshotAll dest: %v", err)
	}
	if len(entries) != 4 {
		t.Fatalf("dest entries = %d, want 4: %+v", len(entries), entries)
	}
	if state.ChecksumEntries(entries) != wantChecksum {
		t.Fatalf("dest checksum mismatch: got %s want %s", state.ChecksumEntries(entries), wantChecksum)
	}
	fsmValue := `{"schema_version":1,"value":"值-1"}`
	if got, err := dst.Get(ctx, "default/onebot/10001/fsm", "会话-键"); err != nil || string(got) != fsmValue {
		t.Fatalf("unicode Get = (%q, %v)", got, err)
	}
	if got, err := dst.Get(ctx, "default/onebot/10001/misc", "empty"); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("empty Get = (%#v, %v), want non-nil empty", got, err)
	}
	list, err := dst.List(ctx, "default/onebot/10001/misc", "", 1)
	if err != nil || len(list) != 1 || list[0].Key != "empty" {
		t.Fatalf("List limit/order = (%+v, %v)", list, err)
	}
	// CAS / DeleteIf 语义在目标后端保持一致。
	if ok, err := dst.CAS(ctx, "default/onebot/10001/permission", "user:10001", []byte("wrong"), []byte("x")); err != nil || ok {
		t.Fatalf("CAS mismatch = (%v, %v), want false,nil", ok, err)
	}
	if ok, err := dst.CAS(ctx, "default/onebot/10001/permission", "user:10001", []byte("owner"), []byte("admin")); err != nil || !ok {
		t.Fatalf("CAS = (%v, %v), want true,nil", ok, err)
	}
	if ok, err := state.DeleteIf(ctx, dst, "default/onebot/10001/permission", "user:10001", []byte("admin")); err != nil || !ok {
		t.Fatalf("DeleteIf = (%v, %v), want true,nil", ok, err)
	}
	for _, entry := range entries {
		if entry.Key == "会话-键" && entry.ExpiresAt == nil {
			t.Fatal("migrated TTL key lost expiry metadata")
		}
		if entry.Key == "empty" && entry.ExpiresAt != nil {
			t.Fatal("permanent key gained TTL")
		}
	}
}

func TestMigrateAllBackendPairsPreserveSemanticsAndIdempotency(t *testing.T) {
	factories := backendFactories(t)
	for _, srcF := range factories {
		for _, dstF := range factories {
			t.Run(srcF.name+"-to-"+dstF.name, func(t *testing.T) {
				ctx := context.Background()
				src := srcF.new(t)
				dst := dstF.new(t)
				_, sourceChecksum := seedSource(t, src)
				result, err := Run(ctx, src, dst, Options{})
				if err != nil {
					t.Fatalf("Run: %v", err)
				}
				if !result.Verified || result.SourceRecords != 4 || result.Checksum != sourceChecksum || result.AlreadyMigrated {
					t.Fatalf("result = %+v, want verified 4 records checksum %s", result, sourceChecksum)
				}
				// 源数据保持不变。
				srcEntries, err := state.SnapshotAll(ctx, src)
				if err != nil || state.ChecksumEntries(srcEntries) != sourceChecksum {
					t.Fatalf("source changed after migration: %v", err)
				}
				// 幂等重跑：no-op 且报告 verified。
				again, err := Run(ctx, src, dst, Options{})
				if err != nil {
					t.Fatalf("rerun: %v", err)
				}
				if !again.AlreadyMigrated || !again.Verified || again.RecordsWritten != 0 || again.RecordsSkipped != 4 {
					t.Fatalf("rerun result = %+v, want AlreadyMigrated Verified skipped=4", again)
				}
				checkDestinationSemantics(t, dst, sourceChecksum)
			})
		}
	}
}

func TestMigrateTTLBoundaryWithFakeClock(t *testing.T) {
	base := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	now := base
	src := state.NewMemoryWithClock(func() time.Time { return now })
	dst := state.NewMemoryWithClock(func() time.Time { return now })
	ctx := context.Background()
	if err := src.Put(ctx, "acct/fsm", "session", []byte(`{"schema_version":1,"value":"s"}`), state.WithTTL(10*time.Minute)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if _, err := Run(ctx, src, dst, Options{Now: func() time.Time { return now }}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	entries, err := dst.ExportNamespace(ctx, "acct/fsm")
	if err != nil || len(entries) != 1 || entries[0].ExpiresAt == nil || !entries[0].ExpiresAt.Equal(base.Add(10*time.Minute)) {
		t.Fatalf("TTL not preserved exactly: (%+v, %v)", entries, err)
	}
	now = base.Add(10 * time.Minute)
	if _, err := dst.Get(ctx, "acct/fsm", "session"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("expired migrated key = %v, want ErrNotFound", err)
	}
	namespaces, err := dst.ListNamespaces(ctx)
	if err != nil || len(namespaces) != 0 {
		t.Fatalf("expired namespace still listed: (%v, %v)", namespaces, err)
	}
}

func TestMigrateConflictsFailClosedWithoutDroppingOrLeakingValues(t *testing.T) {
	ctx := context.Background()
	src := state.NewMemory()
	dst := state.NewMemory()
	const sentinel = "conflict-secret-VALUE-428"
	sourceValue := []byte(`{"schema_version":1,"value":"source-value"}`)
	sentinelValue := []byte(`{"schema_version":1,"value":"` + sentinel + `"}`)
	sameValue := []byte(`{"schema_version":1,"value":"same-value"}`)
	extraValue := []byte(`{"schema_version":1,"value":"extra-value"}`)
	if err := src.Put(ctx, "acct/fsm", "diff", sourceValue); err != nil {
		t.Fatal(err)
	}
	if err := src.Put(ctx, "acct/fsm", "ttlclass", sameValue, state.WithTTL(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := dst.Put(ctx, "acct/fsm", "diff", sentinelValue); err != nil {
		t.Fatal(err)
	}
	if err := dst.Put(ctx, "acct/fsm", "ttlclass", sameValue); err != nil {
		t.Fatal(err)
	}
	if err := dst.Put(ctx, "acct/fsm", "extra", extraValue); err != nil {
		t.Fatal(err)
	}
	beforeDst, err := state.SnapshotAll(ctx, dst)
	if err != nil {
		t.Fatal(err)
	}
	beforeDstChecksum := state.ChecksumEntries(beforeDst)

	result, err := Run(ctx, src, dst, Options{})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("Run error = %v, want ErrConflict (result=%+v)", err, result)
	}
	var ce *ConflictError
	if !errors.As(err, &ce) {
		t.Fatalf("error type = %T, want *ConflictError", err)
	}
	if len(ce.Conflicts) != 3 {
		t.Fatalf("conflicts = %+v, want 3 (diff, ttlclass, extra)", ce.Conflicts)
	}
	if strings.Contains(err.Error(), sentinel) || strings.Contains(err.Error(), "source-value") || strings.Contains(err.Error(), "extra-value") {
		t.Fatalf("conflict error leaked values: %v", err)
	}
	afterDst, err := state.SnapshotAll(ctx, dst)
	if err != nil || state.ChecksumEntries(afterDst) != beforeDstChecksum {
		t.Fatalf("conflict mutated destination: %v", err)
	}
}

func TestMigratePartialResumeInterruptedFailureAndStoreErrors(t *testing.T) {
	ctx := context.Background()
	src := state.NewMemory()
	valueA := []byte(`{"schema_version":1,"value":"1"}`)
	valueB := []byte(`{"schema_version":1,"value":"2"}`)
	if err := src.Put(ctx, "acct/fsm", "a", valueA); err != nil {
		t.Fatal(err)
	}
	if err := src.Put(ctx, "acct/fsm", "b", valueB, state.WithTTL(time.Hour)); err != nil {
		t.Fatal(err)
	}
	// 目标已有源子集（相同值且 TTL class 一致），代表中断后的部分迁移。
	dst := state.NewMemory()
	if err := dst.Put(ctx, "acct/fsm", "a", valueA); err != nil {
		t.Fatal(err)
	}
	injected := errors.New("injected interruption before commit")
	if _, err := Run(ctx, src, dst, Options{beforeCommit: func(context.Context) error { return injected }}); !errors.Is(err, injected) {
		t.Fatalf("interrupted Run error = %v, want injected", err)
	}
	before, _ := state.SnapshotAll(ctx, dst)
	if len(before) != 1 || before[0].Key != "a" {
		t.Fatalf("destination changed before commit: %+v", before)
	}
	// 重跑成功并原子替换；再次运行幂等。
	if result, err := Run(ctx, src, dst, Options{}); err != nil || !result.Verified || result.RecordsWritten == 0 {
		t.Fatalf("resume Run = (%+v, %v)", result, err)
	}
	again, err := Run(ctx, src, dst, Options{})
	if err != nil || !again.AlreadyMigrated || !again.Verified {
		t.Fatalf("idempotent Run = (%+v, %v)", again, err)
	}

	// 取消上下文：不得修改目标。
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	dst2 := state.NewMemory()
	if err := dst2.Put(ctx, "acct/fsm", "a", valueA); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(canceled, src, dst2, Options{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Run error = %v, want context.Canceled", err)
	}
	snap, _ := state.SnapshotAll(ctx, dst2)
	if len(snap) != 1 || snap[0].Key != "a" {
		t.Fatalf("canceled Run mutated destination: %+v", snap)
	}

	// 源/目标存储错误必须清理失败且不破坏旧目标。
	failingDst := &faultStore{base: state.NewMemory(), failReplace: errors.New("disk full")}
	if err := failingDst.base.Put(ctx, "acct/fsm", "a", valueA); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(ctx, src, failingDst, Options{}); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("dest replace error = %v, want disk full", err)
	}
	got, err := failingDst.base.Get(ctx, "acct/fsm", "a")
	if err != nil || string(got) != string(valueA) {
		t.Fatalf("old destination lost after ReplaceScope failure: (%q, %v), want %q", got, err, valueA)
	}
	failingSrc := &faultStore{base: state.NewMemory(), failNamespaces: errors.New("source io")}
	if _, err := Run(ctx, failingSrc, state.NewMemory(), Options{}); err == nil || !strings.Contains(err.Error(), "source io") {
		t.Fatalf("source export error = %v, want source io", err)
	}
	// 未实现 Replacer 的目标明确失败。
	if _, err := Run(ctx, src, &storeOnly{Store: state.NewMemory()}, Options{}); !errors.Is(err, state.ErrUnsupportedOperation) {
		t.Fatalf("non-replacer destination error = %v, want ErrUnsupportedOperation", err)
	}
}

func TestMigrateEncryptedStoreReencryptsAndPreservesPlaintextSemantics(t *testing.T) {
	ctx := context.Background()
	ring, err := envelope.NewKeyring("k1", envelope.Key{ID: "k1", Material: bytes.Repeat([]byte{0x55}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	innerDst := state.NewMemory()
	encDst, err := encrypted.New(innerDst, encrypted.Config{Scope: "acct/key", Keyring: ring, AllowLegacyPlaintext: true})
	if err != nil {
		t.Fatal(err)
	}
	src := state.NewMemory()
	secretValue := []byte(`{"schema_version":1,"value":"secret-source"}`)
	if err := src.Put(ctx, "acct/fsm", "k", secretValue); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(ctx, src, encDst, Options{}); err != nil {
		t.Fatalf("migrate plaintext->encrypted: %v", err)
	}
	raw, err := innerDst.Get(ctx, "acct/fsm", "k")
	if err != nil || !envelope.IsSealed(raw) || bytes.Contains(raw, []byte("secret-source")) {
		t.Fatalf("inner dest not encrypted: %q, %v", raw, err)
	}
	if got, err := encDst.Get(ctx, "acct/fsm", "k"); err != nil || string(got) != string(secretValue) {
		t.Fatalf("encrypted dst Get = (%q, %v)", got, err)
	}
	plainDst := state.NewMemory()
	if _, err := Run(ctx, encDst, plainDst, Options{}); err != nil {
		t.Fatalf("migrate encrypted->plaintext: %v", err)
	}
	if got, err := plainDst.Get(ctx, "acct/fsm", "k"); err != nil || string(got) != string(secretValue) {
		t.Fatalf("plain dst Get = (%q, %v)", got, err)
	}
	// 严格策略下加密 wrapper 遇到历史明文记录必须失败，不静默导出。
	legacyInner := state.NewMemory()
	if err := legacyInner.Put(ctx, "acct/fsm", "old", []byte(`{"schema_version":1,"value":"legacy"}`)); err != nil {
		t.Fatal(err)
	}
	strict, err := encrypted.New(legacyInner, encrypted.Config{Scope: "acct/key", Keyring: ring, AllowLegacyPlaintext: false})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Run(ctx, strict, state.NewMemory(), Options{}); !errors.Is(err, envelope.ErrPlaintext) {
		t.Fatalf("strict encrypted source error = %v, want ErrPlaintext", err)
	}
}

func TestMigrateConcurrentSameSourceDestinationRemainsAtomic(t *testing.T) {
	ctx := context.Background()
	src := state.NewMemory()
	for i := range 20 {
		if err := src.Put(ctx, "acct/fsm", fmt.Sprintf("k-%02d", i), []byte(fmt.Sprintf(`{"schema_version":1,"value":"v-%02d"}`, i))); err != nil {
			t.Fatalf("Put: %v", err)
		}
	}
	srcEntries, err := state.SnapshotAll(ctx, src)
	if err != nil {
		t.Fatalf("SnapshotAll: %v", err)
	}
	srcChecksum := state.ChecksumEntries(srcEntries)
	dst := state.NewMemory()
	start := make(chan struct{})
	type outcome struct {
		result Result
		err    error
	}
	results := make(chan outcome, 2)
	for range 2 {
		go func() {
			<-start
			result, err := Run(ctx, src, dst, Options{})
			results <- outcome{result: result, err: err}
		}()
	}
	close(start)
	for i := range 2 {
		got := <-results
		if got.err != nil {
			t.Fatalf("concurrent Run %d: %v", i, got.err)
		}
		if !got.result.Verified {
			t.Fatalf("concurrent Run %d not verified: %+v", i, got.result)
		}
	}
	destEntries, err := state.SnapshotAll(ctx, dst)
	if err != nil {
		t.Fatalf("SnapshotAll dest: %v", err)
	}
	if len(destEntries) != 20 || state.ChecksumEntries(destEntries) != srcChecksum {
		t.Fatalf("concurrent destination mismatch: count=%d checksum=%s want 20/%s",
			len(destEntries), state.ChecksumEntries(destEntries), srcChecksum)
	}
}

func TestMigrateScopePrefixesSharedStoreSemantics(t *testing.T) {
	ctx := context.Background()
	src := state.NewMemory()
	if err := src.Put(ctx, "a/fsm", "k", []byte("va")); err != nil {
		t.Fatal(err)
	}
	if err := src.Put(ctx, "b/fsm", "k", []byte("vb")); err != nil {
		t.Fatal(err)
	}
	dst := state.NewMemory()
	if err := dst.Put(ctx, "z/other", "keep", []byte("z")); err != nil {
		t.Fatal(err)
	}
	result, err := Run(ctx, src, dst, Options{SourcePrefix: "a/", DestinationPrefix: "a/"})
	if err != nil || !result.Verified || result.SourceRecords != 1 {
		t.Fatalf("scoped Run = (%+v, %v)", result, err)
	}
	if got, err := dst.Get(ctx, "a/fsm", "k"); err != nil || string(got) != "va" {
		t.Fatalf("scoped dest value = (%q, %v)", got, err)
	}
	if _, err := dst.Get(ctx, "b/fsm", "k"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("out-of-scope namespace migrated: %v", err)
	}
	if got, err := dst.Get(ctx, "z/other", "keep"); err != nil || string(got) != "z" {
		t.Fatalf("destination outside scope changed: (%q, %v)", got, err)
	}
}

func TestMigrateRedisUnsupportedKeyReportsAndPreservesDestination(t *testing.T) {
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		t.Skip("REDIS_URL not set; skipping Redis unsupported-key migration test")
	}
	ctx := context.Background()
	opt, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatalf("parse REDIS_URL: %v", err)
	}
	client := redis.NewClient(opt)
	t.Cleanup(func() { _ = client.Close() })
	srcPrefix := "migrate-unsupported-src-" + testutil.UniqueName(t, "") + ":"
	dstPrefix := "migrate-unsupported-dst-" + testutil.UniqueName(t, "") + ":"
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for _, prefix := range []string{srcPrefix, dstPrefix} {
			iter := client.Scan(cleanupCtx, 0, escapePrefix(prefix)+"*", 128).Iterator()
			var keys []string
			for key := range iter.Vals(cleanupCtx) {
				keys = append(keys, key)
			}
			if len(keys) > 0 {
				_ = client.Del(cleanupCtx, keys...).Err()
			}
		}
	})
	src, err := redisstore.Open(ctx, redisstore.Config{Client: client, Prefix: srcPrefix})
	if err != nil {
		t.Fatalf("open src redis: %v", err)
	}
	dst, err := redisstore.Open(ctx, redisstore.Config{Client: client, Prefix: dstPrefix})
	if err != nil {
		t.Fatalf("open dst redis: %v", err)
	}
	if err := dst.Put(ctx, "a/fsm", "keep", []byte("v")); err != nil {
		t.Fatalf("seed dst: %v", err)
	}
	if err := client.Set(ctx, srcPrefix+"malformed-no-colon", "x", 0).Err(); err != nil {
		t.Fatalf("seed malformed key: %v", err)
	}
	if _, err := Run(ctx, src, dst, Options{}); !errors.Is(err, state.ErrUnsupportedKey) {
		t.Fatalf("Run malformed source key = %v, want ErrUnsupportedKey", err)
	}
	if got, err := dst.Get(ctx, "a/fsm", "keep"); err != nil || string(got) != "v" {
		t.Fatalf("destination changed after source key error: (%q, %v)", got, err)
	}
}

// TestMigrateConnectorNamespacePreservedAcrossBackends 是 #535 回归：connector:<name>
// 含冒号 namespace 与含冒号 key 在所有后端对（含 Redis，需 REDIS_URL）之间迁移后
// 仍可按原始 namespace/key 读取，校验和一致且重跑幂等。
func TestMigrateConnectorNamespacePreservedAcrossBackends(t *testing.T) {
	factories := backendFactories(t)
	for _, srcF := range factories {
		for _, dstF := range factories {
			t.Run(srcF.name+"-to-"+dstF.name, func(t *testing.T) {
				ctx := context.Background()
				src := srcF.new(t)
				dst := dstF.new(t)
				const (
					connectorNS = "default/onebot/10001/connector:feed"
					nestedNS    = "default/onebot/10001/connector:feed:state"
					plainNS     = "default/onebot/10001/fsm"
				)
				values := map[string]map[string][]byte{
					connectorNS: {"cursor": []byte(`{"schema_version":1,"etag":"feed"}`)},
					nestedNS:    {"k:1": []byte("value:" + nestedNS + ":k:1")},
					plainNS:     {"user:1": []byte(`{"schema_version":1,"value":"plain"}`)},
				}
				for ns, keys := range values {
					for key, value := range keys {
						if err := src.Put(ctx, ns, key, value); err != nil {
							t.Fatalf("seed Put %s/%s: %v", ns, key, err)
						}
					}
				}
				wantEntries, err := state.SnapshotAll(ctx, src)
				if err != nil {
					t.Fatalf("snapshot source: %v", err)
				}
				wantChecksum := state.ChecksumEntries(wantEntries)
				result, err := Run(ctx, src, dst, Options{})
				if err != nil {
					t.Fatalf("Run: %v", err)
				}
				if !result.Verified || result.SourceRecords != 3 || result.Checksum != wantChecksum {
					t.Fatalf("result = %+v, want verified 3 checksum %s", result, wantChecksum)
				}
				for ns, keys := range values {
					for key, want := range keys {
						got, err := dst.Get(ctx, ns, key)
						if err != nil || !bytes.Equal(got, want) {
							t.Fatalf("destination Get(%q,%q) = (%q, %v), want %q", ns, key, got, err, want)
						}
					}
				}
				destEntries, err := state.SnapshotAll(ctx, dst)
				if err != nil {
					t.Fatalf("destination SnapshotAll: %v", err)
				}
				foundConnector := false
				for _, entry := range destEntries {
					if entry.Namespace == connectorNS {
						foundConnector = true
					}
					if entry.Namespace == "default/onebot/10001/connector" {
						t.Fatalf("connector namespace was split/mangled in destination: %+v", destEntries)
					}
				}
				if !foundConnector {
					t.Fatalf("destination entries = %+v, missing namespace %q", destEntries, connectorNS)
				}
				again, err := Run(ctx, src, dst, Options{})
				if err != nil || !again.AlreadyMigrated || !again.Verified || again.RecordsSkipped != 3 {
					t.Fatalf("idempotent rerun = (%+v, %v)", again, err)
				}
			})
		}
	}
}

// TestMigrateVerificationFailsOnDestinationMismatch 证明提交后校验在目标丢记录、
// 改值或改变 TTL 语义时返回 ErrVerification，绝不报告 verified=true（#535）。
func TestMigrateVerificationFailsOnDestinationMismatch(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name      string
		now       func() time.Time
		seedTTL   bool
		transform func([]state.Entry) []state.Entry
	}{
		{
			name: "dropped_record",
			transform: func(in []state.Entry) []state.Entry {
				return in[:len(in)-1]
			},
		},
		{
			name: "changed_value",
			transform: func(in []state.Entry) []state.Entry {
				out := make([]state.Entry, len(in))
				for i, e := range in {
					out[i] = e.Clone()
				}
				out[0].Value = []byte("corrupted-after-write")
				return out
			},
		},
		{
			name:    "ttl_class_changed",
			seedTTL: true,
			transform: func(in []state.Entry) []state.Entry {
				out := make([]state.Entry, len(in))
				for i, e := range in {
					out[i] = e.Clone()
					out[i].ExpiresAt = nil
				}
				return out
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := state.NewMemory()
			var opts []state.Opt
			if tc.seedTTL {
				opts = append(opts, state.WithTTL(time.Hour))
			}
			if err := src.Put(ctx, "default/onebot/10001/connector:feed", "cursor", []byte(`{"schema_version":1,"value":"v1"}`), opts...); err != nil {
				t.Fatalf("seed Put 1: %v", err)
			}
			if err := src.Put(ctx, "default/onebot/10001/fsm", "k", []byte(`{"schema_version":1,"value":"v2"}`)); err != nil {
				t.Fatalf("seed Put 2: %v", err)
			}
			dst := &faultStore{base: state.NewMemory(), mutateReplace: tc.transform}
			result, err := Run(ctx, src, dst, Options{})
			if !errors.Is(err, ErrVerification) {
				t.Fatalf("Run result=%+v error=%v, want ErrVerification", result, err)
			}
			if result.Verified {
				t.Fatalf("mismatched migration reported Verified=true: %+v", result)
			}
		})
	}
}

type faultStore struct {
	base           state.Store
	failNamespaces error
	failReplace    error
	mutateReplace  func([]state.Entry) []state.Entry
}

func (f *faultStore) Get(ctx context.Context, ns, key string) ([]byte, error) {
	return f.base.Get(ctx, ns, key)
}
func (f *faultStore) Put(ctx context.Context, ns, key string, value []byte, opts ...state.Opt) error {
	return f.base.Put(ctx, ns, key, value, opts...)
}
func (f *faultStore) CAS(ctx context.Context, ns, key string, old, new []byte) (bool, error) {
	return f.base.CAS(ctx, ns, key, old, new)
}
func (f *faultStore) Delete(ctx context.Context, ns, key string) error {
	return f.base.Delete(ctx, ns, key)
}
func (f *faultStore) List(ctx context.Context, ns, prefix string, limit int) ([]state.KV, error) {
	return f.base.List(ctx, ns, prefix, limit)
}
func (f *faultStore) ListNamespaces(ctx context.Context) ([]string, error) {
	if f.failNamespaces != nil {
		return nil, f.failNamespaces
	}
	return f.base.(state.Exporter).ListNamespaces(ctx)
}
func (f *faultStore) ExportNamespace(ctx context.Context, ns string) ([]state.Entry, error) {
	return f.base.(state.Exporter).ExportNamespace(ctx, ns)
}
func (f *faultStore) ReplaceScope(ctx context.Context, prefix string, entries []state.Entry) error {
	if f.failReplace != nil {
		return f.failReplace
	}
	if f.mutateReplace != nil {
		entries = f.mutateReplace(entries)
	}
	return f.base.(state.Replacer).ReplaceScope(ctx, prefix, entries)
}

type storeOnly struct{ state.Store }
