// issue906_regression_test.go 覆盖 #906 的媒体缓存完整性缺陷回归：
// 1) ObjectStore 瞬时错误不得删除本地条目/镜像；确认 ErrNotFound 只清理本地元数据；
// 2) 以 RMEDIAC1/RMEDIAC2（及转义前缀）开头的明文可无损往返；
// 3) 本地明文读取校验 sha256，损坏时隔离并尝试从镜像恢复。
package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// issue906Mirror 是带故障注入与调用计数的可控对象后端（仅测试外部边界）。
type issue906Mirror struct {
	mu      sync.Mutex
	objects map[string][]byte
	getErr  error
	gets    int
	deletes int
}

func newIssue906Mirror(t *testing.T) *issue906Mirror {
	t.Helper()
	return &issue906Mirror{objects: make(map[string][]byte)}
}

func (b *issue906Mirror) Put(_ context.Context, ref Ref, data []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.objects[ref.Hash] = append([]byte(nil), data...)
	return nil
}

func (b *issue906Mirror) Get(_ context.Context, ref Ref) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.gets++
	if b.getErr != nil {
		return nil, b.getErr
	}
	data, ok := b.objects[ref.Hash]
	if !ok {
		return nil, ErrNotFound
	}
	return append([]byte(nil), data...), nil
}

func (b *issue906Mirror) Delete(_ context.Context, ref Ref) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.deletes++
	delete(b.objects, ref.Hash)
	return nil
}

func (b *issue906Mirror) setGetErr(err error) {
	b.mu.Lock()
	b.getErr = err
	b.mu.Unlock()
}

func (b *issue906Mirror) snapshot(hash string) ([]byte, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	data, ok := b.objects[hash]
	return append([]byte(nil), data...), ok
}

func (b *issue906Mirror) counts() (gets, deletes int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.gets, b.deletes
}

func issue906RawLocal(t *testing.T, store *FileStore, hash string) []byte {
	t.Helper()
	raw, err := os.ReadFile(mustObjectPath907(t, store, hash))
	if err != nil {
		t.Fatalf("read local raw: %v", err)
	}
	return raw
}

func issue906RawObject(t *testing.T, f *fakeS3, prefix, hash string) []byte {
	t.Helper()
	obj, ok := f.rawObject(recordFullKey(prefix, hash))
	if !ok {
		t.Fatalf("object record %s missing", hash)
	}
	_, body, err := decodeObjectRecord(obj.data)
	if err != nil {
		t.Fatalf("decode object record: %v", err)
	}
	return body
}

func issue906ReadAll(rc io.ReadCloser, err error) ([]byte, error) {
	if err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(rc)
	closeErr := rc.Close()
	if readErr != nil {
		return nil, readErr
	}
	return data, closeErr
}

func TestMediaIssue906TransientBackendErrorPreservesEntryAndMirror(t *testing.T) {
	ctx := context.Background()
	data := []byte("mirror transient failure payload")

	t.Run("Get wraps transient error and preserves entry mirror", func(t *testing.T) {
		mirror := newIssue906Mirror(t)
		dir := t.TempDir()
		store := newTestStore(t, Config{Dir: dir, ObjectStore: mirror})
		ref, err := store.Put(ctx, data, Meta{MIME: "image/png", Name: "keep.png", SourceKey: "in:keep"})
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		raw := issue906RawLocal(t, store, ref.Hash)
		if err := os.Remove(mustObjectPath907(t, store, ref.Hash)); err != nil {
			t.Fatalf("remove local: %v", err)
		}
		beforeEntry, err := store.Stat(ctx, ref)
		if err != nil {
			t.Fatalf("Stat before: %v", err)
		}
		transient := fmt.Errorf("mirror timeout: %w", ErrBackendTimeout)
		mirror.setGetErr(transient)

		got, err := store.Get(ctx, ref)
		if err == nil || got != nil {
			t.Fatalf("Get with transient mirror = %q, %v; want wrapped error", got, err)
		}
		if !errors.Is(err, ErrBackendTimeout) || !errors.Is(err, transient) {
			t.Fatalf("Get transient err = %v, want wrapped ErrBackendTimeout", err)
		}
		if errors.Is(err, ErrNotFound) {
			t.Fatalf("transient mirror error misclassified as ErrNotFound: %v", err)
		}
		gets, deletes := mirror.counts()
		if gets != 1 || deletes != 0 {
			t.Fatalf("mirror calls gets=%d deletes=%d, want 1/0", gets, deletes)
		}
		if mirrored, ok := mirror.snapshot(ref.Hash); !ok || !bytes.Equal(mirrored, raw) {
			t.Fatalf("mirror object lost/changed on transient error: ok=%t", ok)
		}
		stats := store.Stats()
		if stats.Entries != 1 || stats.Bytes != int64(len(data)) {
			t.Fatalf("transient error altered entry stats: %+v", stats)
		}
		if persisted := readPersistedIndex(t, dir); len(persisted.Entries) != 1 {
			t.Fatalf("transient error removed persisted entry: %+v", persisted.Entries)
		}
		afterEntry, err := store.Stat(ctx, ref)
		if err != nil {
			t.Fatalf("Stat after transient: %v", err)
		}
		if afterEntry.MIME != beforeEntry.MIME || afterEntry.Name != beforeEntry.Name ||
			afterEntry.SourceKey != beforeEntry.SourceKey || afterEntry.Created != beforeEntry.Created ||
			afterEntry.Expires != beforeEntry.Expires {
			t.Fatalf("transient error changed metadata: before=%+v after=%+v", beforeEntry, afterEntry)
		}

		// 恢复后重试成功并原子恢复本地对象，无需重新 Put/下载。
		mirror.setGetErr(nil)
		got, err = store.Get(ctx, Ref{Hash: "sha256:" + ref.Hash})
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("retry Get after transient = %q, %v", got, err)
		}
		if restored := issue906RawLocal(t, store, ref.Hash); !bytes.Equal(restored, raw) {
			t.Fatalf("local object not restored to original raw bytes")
		}
		gets, deletes = mirror.counts()
		if gets != 2 || deletes != 0 {
			t.Fatalf("mirror calls after retry gets=%d deletes=%d, want 2/0", gets, deletes)
		}
		if stats := store.Stats(); stats.Entries != 1 || stats.Bytes != int64(len(data)) {
			t.Fatalf("retry altered stats: %+v", stats)
		}
	})

	t.Run("Open wraps transient error and preserves entry mirror", func(t *testing.T) {
		mirror := newIssue906Mirror(t)
		store := newTestStore(t, Config{Dir: t.TempDir(), ObjectStore: mirror})
		ref, err := store.Put(ctx, data, Meta{MIME: "text/plain", Name: "open.bin"})
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		raw := issue906RawLocal(t, store, ref.Hash)
		if err := os.Remove(mustObjectPath907(t, store, ref.Hash)); err != nil {
			t.Fatalf("remove local: %v", err)
		}
		mirror.setGetErr(fmt.Errorf("temporary outage: %w", ErrBackendUnavailable))
		rc, err := store.Open(ctx, ref)
		if err == nil || rc != nil {
			if rc != nil {
				_ = rc.Close()
			}
			t.Fatalf("Open with transient mirror = %v, want wrapped error", err)
		}
		if !errors.Is(err, ErrBackendUnavailable) || errors.Is(err, ErrNotFound) {
			t.Fatalf("Open transient err = %v, want wrapped ErrBackendUnavailable", err)
		}
		gets, deletes := mirror.counts()
		if gets != 1 || deletes != 0 {
			t.Fatalf("Open mirror calls gets=%d deletes=%d, want 1/0", gets, deletes)
		}
		if stats := store.Stats(); stats.Entries != 1 || stats.Bytes != int64(len(data)) {
			t.Fatalf("Open transient altered stats: %+v", stats)
		}
		if mirrored, ok := mirror.snapshot(ref.Hash); !ok || !bytes.Equal(mirrored, raw) {
			t.Fatal("Open transient deleted mirror object")
		}
		mirror.setGetErr(nil)
		opened, err := issue906ReadAll(store.Open(ctx, ref))
		if err != nil || !bytes.Equal(opened, data) {
			t.Fatalf("retry Open after transient = %q, %v", opened, err)
		}
	})

	t.Run("confirmed not found removes metadata without backend delete", func(t *testing.T) {
		mirror := newIssue906Mirror(t)
		dir := t.TempDir()
		store := newTestStore(t, Config{Dir: dir, ObjectStore: mirror})
		ref, err := store.Put(ctx, data, Meta{MIME: "image/png", Name: "gone.png"})
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		raw := issue906RawLocal(t, store, ref.Hash)
		if err := os.Remove(mustObjectPath907(t, store, ref.Hash)); err != nil {
			t.Fatalf("remove local: %v", err)
		}
		// 模拟镜像物理上仍有健康对象但 Get 明确返回 not found（例如外部可见性/driver 报缺）。
		mirror.setGetErr(fmt.Errorf("mirror says missing: %w", ErrNotFound))
		if _, err := store.Get(ctx, ref); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Get confirmed missing = %v, want ErrNotFound", err)
		}
		gets, deletes := mirror.counts()
		if gets != 1 || deletes != 0 {
			t.Fatalf("confirmed missing mirror calls gets=%d deletes=%d, want 1/0", gets, deletes)
		}
		if mirrored, ok := mirror.snapshot(ref.Hash); !ok || !bytes.Equal(mirrored, raw) {
			t.Fatal("read path deleted healthy mirror on confirmed not found")
		}
		stats := store.Stats()
		if stats.Entries != 0 || stats.Bytes != 0 {
			t.Fatalf("confirmed missing did not remove metadata: %+v", stats)
		}
		if persisted := readPersistedIndex(t, dir); len(persisted.Entries) != 0 {
			t.Fatalf("confirmed missing did not persist metadata removal: %+v", persisted.Entries)
		}
	})

	t.Run("read TTL expiry preserves mirror while GC deletes explicitly", func(t *testing.T) {
		mirror := newIssue906Mirror(t)
		now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
		store := newTestStore(t, Config{
			Dir:         t.TempDir(),
			TTL:         time.Hour,
			Now:         func() time.Time { return now },
			ObjectStore: mirror,
		})
		ref, err := store.Put(ctx, data, Meta{MIME: "text/plain"})
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		raw := issue906RawLocal(t, store, ref.Hash)
		now = now.Add(2 * time.Hour)
		if _, err := store.Get(ctx, ref); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Get expired = %v, want ErrNotFound", err)
		}
		gets, deletes := mirror.counts()
		if gets != 0 || deletes != 0 {
			t.Fatalf("read expiry mirror calls gets=%d deletes=%d, want 0/0", gets, deletes)
		}
		if mirrored, ok := mirror.snapshot(ref.Hash); !ok || !bytes.Equal(mirrored, raw) {
			t.Fatal("read TTL expiry deleted mirror object")
		}
		if stats := store.Stats(); stats.Entries != 0 || stats.Bytes != 0 {
			t.Fatalf("read TTL expiry did not remove metadata: %+v", stats)
		}

		// 显式 GC 仍负责镜像清理（写/维护路径语义不变）。
		ref2, err := store.Put(ctx, []byte("gc deletes mirror"), Meta{})
		if err != nil {
			t.Fatalf("Put second: %v", err)
		}
		now = now.Add(2 * time.Hour)
		result, err := store.GC(ctx, now)
		if err != nil {
			t.Fatalf("GC: %v", err)
		}
		if result.Expired != 1 || result.Removed != 1 {
			t.Fatalf("GC result = %+v", result)
		}
		if _, ok := mirror.snapshot(ref2.Hash); ok {
			t.Fatal("explicit GC did not delete expired mirror object")
		}
		_, deletes = mirror.counts()
		if deletes != 1 {
			t.Fatalf("GC backend deletes = %d, want 1", deletes)
		}
	})

	t.Run("reopen keeps entry when mirror configured and restores missing local", func(t *testing.T) {
		mirror := newIssue906Mirror(t)
		dir := t.TempDir()
		now := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
		cfg := Config{Dir: dir, TTL: time.Hour, Now: func() time.Time { return now }, ObjectStore: mirror}
		store, err := Open(cfg)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		ref, err := store.Put(ctx, data, Meta{MIME: "image/png", Name: "reopen.png"})
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		raw := issue906RawLocal(t, store, ref.Hash)
		before, err := store.Stat(ctx, ref)
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		if err := store.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := os.Remove(mustObjectPath907(t, store, ref.Hash)); err != nil {
			t.Fatalf("remove local: %v", err)
		}
		reopened, err := Open(cfg)
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		t.Cleanup(func() { _ = reopened.Close() })
		if stats := reopened.Stats(); stats.Entries != 1 || stats.Bytes != int64(len(data)) {
			t.Fatalf("reopen with mirror dropped local-missing entry: %+v", stats)
		}
		got, err := reopened.Get(ctx, ref)
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("Get after reopen = %q, %v", got, err)
		}
		gets, deletes := mirror.counts()
		if gets != 1 || deletes != 0 {
			t.Fatalf("reopen restore mirror calls gets=%d deletes=%d, want 1/0", gets, deletes)
		}
		if restored := issue906RawLocal(t, reopened, ref.Hash); !bytes.Equal(restored, raw) {
			t.Fatal("reopen did not restore local raw bytes from mirror")
		}
		after, err := reopened.Stat(ctx, ref)
		if err != nil {
			t.Fatalf("Stat after restore: %v", err)
		}
		if after.MIME != before.MIME || after.Name != before.Name ||
			!after.Created.Equal(before.Created) || !after.Expires.Equal(before.Expires) {
			t.Fatalf("metadata changed across restore: before=%+v after=%+v", before, after)
		}
	})
}

func TestMediaIssue906LocalHashVerificationAndHeal(t *testing.T) {
	ctx := context.Background()
	data := []byte("verified local media bytes")
	corrupt := []byte("corrupted local media bytes with different hash")

	readVia := func(name string, store Store, ref Ref) ([]byte, error) {
		t.Helper()
		if name == "Open" {
			return issue906ReadAll(store.Open(ctx, ref))
		}
		return store.Get(ctx, ref)
	}

	for _, op := range []string{"Get", "Open"} {
		t.Run(op+" heals corrupt local from mirror and preserves metadata", func(t *testing.T) {
			mirror := newIssue906Mirror(t)
			dir := t.TempDir()
			now := time.Date(2026, 12, 20, 2, 0, 0, 0, time.UTC)
			store := newTestStore(t, Config{Dir: dir, TTL: time.Hour, Now: func() time.Time { return now }, ObjectStore: mirror})
			ref, err := store.Put(ctx, data, Meta{MIME: "image/png", Name: "heal.png", SourceURL: "https://cdn.example/heal.png"})
			if err != nil {
				t.Fatalf("Put: %v", err)
			}
			raw := issue906RawLocal(t, store, ref.Hash)
			before, err := store.Stat(ctx, ref)
			if err != nil {
				t.Fatalf("Stat before: %v", err)
			}
			if err := os.WriteFile(mustObjectPath907(t, store, ref.Hash), corrupt, 0o600); err != nil {
				t.Fatalf("corrupt local: %v", err)
			}
			indexBefore, err := os.ReadFile(filepath.Join(dir, indexFileName))
			if err != nil {
				t.Fatalf("read index before heal: %v", err)
			}

			got, err := readVia(op, store, ref)
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("%s corrupt local = %q, %v; want healed data", op, got, err)
			}
			gets, deletes := mirror.counts()
			if gets != 1 || deletes != 0 {
				t.Fatalf("%s heal mirror calls gets=%d deletes=%d, want 1/0", op, gets, deletes)
			}
			if healed := issue906RawLocal(t, store, ref.Hash); !bytes.Equal(healed, raw) {
				t.Fatalf("%s did not heal local object bytes", op)
			}
			after, err := store.Stat(ctx, ref)
			if err != nil {
				t.Fatalf("Stat after: %v", err)
			}
			if after.MIME != before.MIME || after.Name != before.Name || after.SourceURL != before.SourceURL ||
				!after.Created.Equal(before.Created) || !after.Expires.Equal(before.Expires) || after.Size != before.Size {
				t.Fatalf("%s heal changed metadata: before=%+v after=%+v", op, before, after)
			}
			stats := store.Stats()
			if stats.Entries != 1 || stats.Bytes != int64(len(data)) {
				t.Fatalf("%s heal stats = %+v", op, stats)
			}
			indexAfterHeal, err := os.ReadFile(filepath.Join(dir, indexFileName))
			if err != nil {
				t.Fatalf("read index after heal: %v", err)
			}
			if !bytes.Equal(indexBefore, indexAfterHeal) {
				t.Fatalf("%s heal rewrote index.json during read path", op)
			}

			// 健康本地读取不再访问镜像。
			now = now.Add(time.Minute)
			if got, err := readVia(op, store, ref); err != nil || !bytes.Equal(got, data) {
				t.Fatalf("%s healthy read = %q, %v", op, got, err)
			}
			gets, _ = mirror.counts()
			if gets != 1 {
				t.Fatalf("%s healthy local read consulted mirror: gets=%d", op, gets)
			}
		})

		t.Run(op+" corrupt local without mirror is not served and is evicted", func(t *testing.T) {
			dir := t.TempDir()
			store := newTestStore(t, Config{Dir: dir})
			ref, err := store.Put(ctx, data, Meta{MIME: "text/plain", Name: "plain.txt"})
			if err != nil {
				t.Fatalf("Put: %v", err)
			}
			if err := os.WriteFile(mustObjectPath907(t, store, ref.Hash), corrupt, 0o600); err != nil {
				t.Fatalf("corrupt local: %v", err)
			}
			got, err := readVia(op, store, ref)
			if err == nil || got != nil {
				t.Fatalf("%s corrupt local without mirror = %q, %v; want ErrCorrupt", op, got, err)
			}
			if !errors.Is(err, ErrCorrupt) || errors.Is(err, ErrNotFound) {
				t.Fatalf("%s corrupt local err = %v, want ErrCorrupt", op, err)
			}
			if _, statErr := os.Stat(mustObjectPath907(t, store, ref.Hash)); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("%s corrupt local file not quarantined: %v", op, statErr)
			}
			stats := store.Stats()
			if stats.Entries != 0 || stats.Bytes != 0 {
				t.Fatalf("%s corrupt local stats = %+v", op, stats)
			}
			if persisted := readPersistedIndex(t, dir); len(persisted.Entries) != 0 {
				t.Fatalf("%s corrupt local removal not persisted: %+v", op, persisted.Entries)
			}
			if _, err := readVia(op, store, ref); !errors.Is(err, ErrNotFound) {
				t.Fatalf("%s after corrupt quarantine = %v, want ErrNotFound", op, err)
			}
		})

		t.Run(op+" corrupt local with confirmed missing mirror evicts without backend delete", func(t *testing.T) {
			mirror := newIssue906Mirror(t)
			dir := t.TempDir()
			store := newTestStore(t, Config{Dir: dir, ObjectStore: mirror})
			ref, err := store.Put(ctx, data, Meta{MIME: "image/png", Name: "corrupt-missing.png"})
			if err != nil {
				t.Fatalf("Put: %v", err)
			}
			raw := issue906RawLocal(t, store, ref.Hash)
			if err := os.WriteFile(mustObjectPath907(t, store, ref.Hash), corrupt, 0o600); err != nil {
				t.Fatalf("corrupt local: %v", err)
			}
			mirror.setGetErr(fmt.Errorf("mirror missing: %w", ErrNotFound))
			got, err := readVia(op, store, ref)
			if err == nil || got != nil {
				t.Fatalf("%s corrupt local with missing mirror = %q, %v; want ErrCorrupt", op, got, err)
			}
			if !errors.Is(err, ErrCorrupt) {
				t.Fatalf("%s corrupt local missing mirror err = %v, want ErrCorrupt", op, err)
			}
			gets, deletes := mirror.counts()
			if gets != 1 || deletes != 0 {
				t.Fatalf("%s corrupt missing mirror calls gets=%d deletes=%d, want 1/0", op, gets, deletes)
			}
			if mirrored, ok := mirror.snapshot(ref.Hash); !ok || !bytes.Equal(mirrored, raw) {
				t.Fatal("corrupt local missing mirror deleted healthy mirror object")
			}
			if stats := store.Stats(); stats.Entries != 0 || stats.Bytes != 0 {
				t.Fatalf("%s corrupt missing mirror stats = %+v", op, stats)
			}
			if persisted := readPersistedIndex(t, dir); len(persisted.Entries) != 0 {
				t.Fatalf("%s corrupt missing mirror removal not persisted: %+v", op, persisted.Entries)
			}
		})

		t.Run(op+" corrupt local with transient mirror preserves entry and mirror", func(t *testing.T) {
			mirror := newIssue906Mirror(t)
			dir := t.TempDir()
			store := newTestStore(t, Config{Dir: dir, ObjectStore: mirror})
			ref, err := store.Put(ctx, data, Meta{MIME: "image/png", Name: "corrupt-transient.png"})
			if err != nil {
				t.Fatalf("Put: %v", err)
			}
			raw := issue906RawLocal(t, store, ref.Hash)
			if err := os.WriteFile(mustObjectPath907(t, store, ref.Hash), corrupt, 0o600); err != nil {
				t.Fatalf("corrupt local: %v", err)
			}
			transient := fmt.Errorf("mirror unavailable: %w", ErrBackendUnavailable)
			mirror.setGetErr(transient)
			got, err := readVia(op, store, ref)
			if err == nil || got != nil {
				t.Fatalf("%s corrupt local with transient mirror = %q, %v; want error", op, got, err)
			}
			if !errors.Is(err, ErrCorrupt) || !errors.Is(err, ErrBackendUnavailable) || errors.Is(err, ErrNotFound) {
				t.Fatalf("%s corrupt local transient err = %v, want joined ErrCorrupt+ErrBackendUnavailable", op, err)
			}
			gets, deletes := mirror.counts()
			if gets != 1 || deletes != 0 {
				t.Fatalf("%s corrupt local transient mirror calls gets=%d deletes=%d, want 1/0", op, gets, deletes)
			}
			if mirrored, ok := mirror.snapshot(ref.Hash); !ok || !bytes.Equal(mirrored, raw) {
				t.Fatal("corrupt local transient deleted mirror object")
			}
			stats := store.Stats()
			if stats.Entries != 1 || stats.Bytes != int64(len(data)) {
				t.Fatalf("%s corrupt transient altered entry: %+v", op, stats)
			}
			if _, statErr := os.Stat(mustObjectPath907(t, store, ref.Hash)); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("%s corrupt local file not quarantined: %v", op, statErr)
			}
			mirror.setGetErr(nil)
			got, err = readVia(op, store, ref)
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("%s retry heal = %q, %v", op, got, err)
			}
			if healed := issue906RawLocal(t, store, ref.Hash); !bytes.Equal(healed, raw) {
				t.Fatalf("%s retry did not heal local bytes", op)
			}
		})
	}

	t.Run("encrypted local hash mismatch heals while auth failure stays typed", func(t *testing.T) {
		key := bytes.Repeat([]byte{0x42}, 32)
		mirror := newIssue906Mirror(t)
		store := newTestStore(t, Config{Dir: t.TempDir(), EncryptKey: key, ObjectStore: mirror})
		refA, err := store.Put(ctx, []byte("encrypted content A"), Meta{MIME: "text/plain", Name: "a.txt"})
		if err != nil {
			t.Fatalf("Put A: %v", err)
		}
		refB, err := store.Put(ctx, []byte("encrypted content B"), Meta{MIME: "text/plain", Name: "b.txt"})
		if err != nil {
			t.Fatalf("Put B: %v", err)
		}
		rawA := issue906RawLocal(t, store, refA.Hash)
		rawB := issue906RawLocal(t, store, refB.Hash)
		// 用另一份合法密文覆盖 A 的本地文件：解密成功但明文 hash 不符。
		if err := os.WriteFile(mustObjectPath907(t, store, refA.Hash), rawB, 0o600); err != nil {
			t.Fatalf("overwrite A with B ciphertext: %v", err)
		}
		got, err := store.Get(ctx, refA)
		if err != nil || string(got) != "encrypted content A" {
			t.Fatalf("Get encrypted hash mismatch = %q, %v; want healed A", got, err)
		}
		gets, deletes := mirror.counts()
		if gets != 1 || deletes != 0 {
			t.Fatalf("encrypted heal mirror calls gets=%d deletes=%d, want 1/0", gets, deletes)
		}
		if healed := issue906RawLocal(t, store, refA.Hash); !bytes.Equal(healed, rawA) {
			t.Fatal("encrypted local object not healed")
		}

		// 密文认证损坏（非 hash 校验阶段）仍返回 typed ErrWrongKey 且不删除条目。
		rawCorrupt := append([]byte(nil), rawA...)
		rawCorrupt[len(rawCorrupt)-1] ^= 0xff
		if err := os.WriteFile(mustObjectPath907(t, store, refA.Hash), rawCorrupt, 0o600); err != nil {
			t.Fatalf("corrupt ciphertext: %v", err)
		}
		if _, err := store.Get(ctx, refA); !errors.Is(err, ErrWrongKey) {
			t.Fatalf("Get corrupt ciphertext = %v, want ErrWrongKey", err)
		}
		if stats := store.Stats(); stats.Entries != 2 {
			t.Fatalf("invalid ciphertext altered entries: %+v", stats)
		}
	})

	t.Run("healthy local reads verify without mirror or index rewrite", func(t *testing.T) {
		mirror := newIssue906Mirror(t)
		dir := t.TempDir()
		store := newTestStore(t, Config{Dir: dir, ObjectStore: mirror})
		ref, err := store.Put(ctx, data, Meta{MIME: "image/png", Name: "healthy.png"})
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		indexPath := filepath.Join(dir, indexFileName)
		indexBefore, err := os.ReadFile(indexPath)
		if err != nil {
			t.Fatalf("read index: %v", err)
		}
		infoBefore, err := os.Stat(indexPath)
		if err != nil {
			t.Fatalf("stat index: %v", err)
		}
		if got, err := store.Get(ctx, ref); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("Get healthy = %q, %v", got, err)
		}
		opened, err := issue906ReadAll(store.Open(ctx, ref))
		if err != nil || !bytes.Equal(opened, data) {
			t.Fatalf("Open healthy = %q, %v", opened, err)
		}
		gets, deletes := mirror.counts()
		if gets != 0 || deletes != 0 {
			t.Fatalf("healthy local reads consulted mirror: gets=%d deletes=%d", gets, deletes)
		}
		indexAfter, err := os.ReadFile(indexPath)
		if err != nil {
			t.Fatalf("read index after: %v", err)
		}
		infoAfter, err := os.Stat(indexPath)
		if err != nil {
			t.Fatalf("stat index after: %v", err)
		}
		if !bytes.Equal(indexBefore, indexAfter) || !infoBefore.ModTime().Equal(infoAfter.ModTime()) {
			t.Fatal("healthy local reads rewrote index")
		}
	})

	t.Run("concurrent reads and writes heal once and remain race clean", func(t *testing.T) {
		mirror := newIssue906Mirror(t)
		store := newTestStore(t, Config{Dir: t.TempDir(), ObjectStore: mirror})
		ref, err := store.Put(ctx, data, Meta{MIME: "image/png", Name: "concurrent.png"})
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		raw := issue906RawLocal(t, store, ref.Hash)
		if err := os.WriteFile(mustObjectPath907(t, store, ref.Hash), corrupt, 0o600); err != nil {
			t.Fatalf("corrupt local: %v", err)
		}
		const readers = 4
		start := make(chan struct{})
		var wg sync.WaitGroup
		errCh := make(chan error, readers+2)
		for i := range readers {
			wg.Go(func() {
				<-start
				if i%2 == 0 {
					got, err := store.Get(ctx, ref)
					if err != nil || !bytes.Equal(got, data) {
						errCh <- fmt.Errorf("reader %d Get = %q, %v", i, got, err)
					}
					return
				}
				got, err := issue906ReadAll(store.Open(ctx, ref))
				if err != nil || !bytes.Equal(got, data) {
					errCh <- fmt.Errorf("reader %d Open = %q, %v", i, got, err)
				}
			})
		}
		wg.Go(func() {
			<-start
			if _, err := store.Put(ctx, data, Meta{}); err != nil {
				errCh <- fmt.Errorf("concurrent Put: %w", err)
			}
		})
		wg.Go(func() {
			<-start
			if _, err := store.GC(ctx, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)); err != nil {
				errCh <- fmt.Errorf("concurrent GC: %w", err)
			}
		})
		close(start)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
		stats := store.Stats()
		if stats.Entries != 1 || stats.Bytes != int64(len(data)) {
			t.Fatalf("concurrent heal stats = %+v", stats)
		}
		if healed := issue906RawLocal(t, store, ref.Hash); !bytes.Equal(healed, raw) {
			t.Fatal("concurrent heal did not restore local bytes")
		}
		gets, deletes := mirror.counts()
		if gets != 1 || deletes != 0 {
			t.Fatalf("concurrent heal mirror calls gets=%d deletes=%d, want 1/0", gets, deletes)
		}
	})
}

func TestMediaIssue906MagicPrefixedPlaintextRoundTrip(t *testing.T) {
	ctx := context.Background()
	key := testKey(64)
	ring := mustRing(t, "k1", EncryptionKey{ID: "k1", Material: key})
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	payloads := []struct {
		name string
		data []byte
	}{
		{"empty", []byte{}},
		{"ordinary", []byte("ordinary media bytes")},
		{"exact-rmmediac1", []byte("RMEDIAC1")},
		{"rmmediac1-prefixed", join([]byte("RMEDIAC1"), []byte(" payload bytes"))},
		{"exact-rmmediac2", []byte("RMEDIAC2")},
		{"rmmediac2-prefixed", join([]byte("RMEDIAC2"), []byte{0, 1, 2, 3, 4, 5, 6, 7, 8})},
		{"escape-prefix", join([]byte("RMEDIAP1"), []byte(" payload bytes"))},
	}
	modes := []struct {
		name      string
		tweak     func(*Config)
		encrypted bool
		prefix    []byte
	}{
		{"plaintext-disabled", nil, false, nil},
		{"legacy-enabled", func(c *Config) { c.EncryptKey = key }, true, encryptMagic},
		{"keyring-enabled", func(c *Config) { c.Keyring = ring }, true, encryptMagicV2},
	}
	reserved := func(data []byte) bool {
		return bytes.HasPrefix(data, encryptMagic) ||
			bytes.HasPrefix(data, encryptMagicV2) ||
			bytes.HasPrefix(data, plaintextEscapeMagic)
	}

	checkStore := func(t *testing.T, store Store, rawPayload func() []byte, mode struct {
		name      string
		tweak     func(*Config)
		encrypted bool
		prefix    []byte
	}, payload struct {
		name string
		data []byte
	}) {
		t.Helper()
		ref, err := store.Put(ctx, payload.data, Meta{MIME: "application/octet-stream", Name: payload.name + ".bin"})
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		if ref.Hash != HashBytes(payload.data) || ref.Size != int64(len(payload.data)) {
			t.Fatalf("ref = %+v, want hash/size of original payload", ref)
		}
		raw := rawPayload()
		if mode.encrypted {
			if !bytes.HasPrefix(raw, mode.prefix) {
				t.Fatalf("encrypted raw prefix = %q, want %q", raw[:min(8, len(raw))], mode.prefix)
			}
		} else if reserved(payload.data) {
			if !bytes.HasPrefix(raw, plaintextEscapeMagic) {
				t.Fatalf("plaintext magic payload raw = %q, want escaped prefix %q", raw[:min(8, len(raw))], plaintextEscapeMagic)
			}
			if bytes.Equal(raw, payload.data) {
				t.Fatal("plaintext magic payload stored unescaped/ambiguous")
			}
		} else if !bytes.Equal(raw, payload.data) {
			t.Fatalf("plaintext raw changed: got %q want %q", raw, payload.data)
		}

		got, err := store.Get(ctx, ref)
		if err != nil || !bytes.Equal(got, payload.data) {
			t.Fatalf("Get = %q, %v; want %q", got, err, payload.data)
		}
		prefixed := Ref{Hash: "sha256:" + ref.Hash}
		got, err = store.Get(ctx, prefixed)
		if err != nil || !bytes.Equal(got, payload.data) {
			t.Fatalf("Get with sha256 prefix = %q, %v", got, err)
		}
		opened, err := issue906ReadAll(store.Open(ctx, prefixed))
		if err != nil || !bytes.Equal(opened, payload.data) {
			t.Fatalf("Open = %q, %v; want %q", opened, err, payload.data)
		}
		entry, err := store.Stat(ctx, prefixed)
		if err != nil || entry.Hash != ref.Hash || entry.MIME != "application/octet-stream" || entry.Name != payload.name+".bin" {
			t.Fatalf("Stat = %+v, %v", entry, err)
		}
		reporter, ok := store.(KeyReporter)
		if !ok {
			t.Fatal("store does not implement KeyReporter")
		}
		report, err := reporter.KeyReport(ctx)
		if err != nil {
			t.Fatalf("KeyReport: %v", err)
		}
		if report.Scanned != 1 {
			t.Fatalf("KeyReport = %+v, want 1 scanned", report)
		}
		if mode.encrypted {
			if report.Plaintext != 0 || report.OldKeyObjects != 0 || report.Scanned != 1 {
				t.Fatalf("encrypted KeyReport = %+v", report)
			}
		} else if report.Plaintext != 1 || report.OldKeyObjects != 0 || report.LegacyFormat != 0 {
			t.Fatalf("plaintext KeyReport = %+v", report)
		}
	}

	for _, mode := range modes {
		for _, payload := range payloads {
			t.Run("local/"+mode.name+"/"+payload.name, func(t *testing.T) {
				cfg := Config{Dir: t.TempDir()}
				if mode.tweak != nil {
					mode.tweak(&cfg)
				}
				store := newTestStore(t, cfg)
				checkStore(t, store, func() []byte { return issue906RawLocal(t, store, HashBytes(payload.data)) }, mode, payload)
			})
		}
	}

	f := newFakeS3(t, "media-bucket")
	for mi, mode := range modes {
		modeIdx := mi
		for pi, payload := range payloads {
			prefix := fmt.Sprintf("issue906-%d-%d", modeIdx, pi)
			t.Run("object/"+mode.name+"/"+payload.name, func(t *testing.T) {
				cfgTweak := func(c *Config) {
					c.MaxBytes = 1 << 20
					c.TTL = time.Hour
					if mode.tweak != nil {
						mode.tweak(c)
					}
				}
				cache := newObjectTestCache(t, f, prefix, cfgTweak)
				checkStore(t, cache.Store, func() []byte { return issue906RawObject(t, f, prefix, HashBytes(payload.data)) }, mode, payload)
			})
		}
	}

	t.Run("encrypted magic payload without key returns ErrNoKey", func(t *testing.T) {
		secret := join([]byte("RMEDIAC1"), []byte(" encrypted magic payload"))
		for _, mode := range modes[1:] {
			dir := t.TempDir()
			cfg := Config{Dir: dir}
			mode.tweak(&cfg)
			store, err := Open(cfg)
			if err != nil {
				t.Fatalf("Open encrypted: %v", err)
			}
			ref, err := store.Put(ctx, secret, Meta{})
			if err != nil {
				t.Fatalf("Put encrypted: %v", err)
			}
			if err := store.Close(); err != nil {
				t.Fatalf("Close encrypted: %v", err)
			}
			noKey, err := Open(Config{Dir: dir})
			if err != nil {
				t.Fatalf("Open no-key: %v", err)
			}
			if _, err := noKey.Get(ctx, ref); !errors.Is(err, ErrNoKey) {
				t.Fatalf("%s no-key Get = %v, want ErrNoKey", mode.name, err)
			}
			if _, err := noKey.Open(ctx, ref); !errors.Is(err, ErrNoKey) {
				t.Fatalf("%s no-key Open = %v, want ErrNoKey", mode.name, err)
			}
			_ = noKey.Close()
		}
	})
}

func TestMediaIssue906LegacyRawMagicPlaintextStillReadable(t *testing.T) {
	ctx := context.Background()
	key := testKey(66)
	ring := mustRing(t, "k1", EncryptionKey{ID: "k1", Material: key})
	rawPayloads := [][]byte{
		[]byte("RMEDIAC1"),
		append([]byte("RMEDIAC1"), []byte(" legacy unescaped plaintext")...),
		append([]byte("RMEDIAC2"), []byte(" legacy unescaped plaintext")...),
		append([]byte("RMEDIAP1"), []byte(" legacy escape-like plaintext")...),
	}
	configs := []struct {
		name  string
		tweak func(*Config)
	}{
		{"plaintext", nil},
		{"legacy-key", func(c *Config) { c.EncryptKey = key }},
		{"keyring", func(c *Config) { c.Keyring = ring }},
	}
	for _, cfgCase := range configs {
		t.Run(cfgCase.name, func(t *testing.T) {
			dir := t.TempDir()
			cfg := Config{Dir: dir}
			if cfgCase.tweak != nil {
				cfgCase.tweak(&cfg)
			}
			store := newTestStore(t, cfg)
			for _, raw := range rawPayloads {
				// 模拟修复前已落盘：Put 生成本条索引后，把本地对象替换为未转义的原始明文字节。
				ref, err := store.Put(ctx, raw, Meta{Name: "legacy.bin"})
				if err != nil {
					t.Fatalf("Put: %v", err)
				}
				path := mustObjectPath907(t, store, ref.Hash)
				if err := os.WriteFile(path, raw, 0o600); err != nil {
					t.Fatalf("write legacy raw: %v", err)
				}
				got, err := store.Get(ctx, ref)
				if err != nil || !bytes.Equal(got, raw) {
					t.Fatalf("legacy Get = %q, %v; want raw payload", got, err)
				}
				opened, err := issue906ReadAll(store.Open(ctx, ref))
				if err != nil || !bytes.Equal(opened, raw) {
					t.Fatalf("legacy Open = %q, %v; want raw payload", opened, err)
				}
				// 重启后仍可读取旧原始字节。
				if err := store.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
				reopened, err := Open(cfg)
				if err != nil {
					t.Fatalf("reopen: %v", err)
				}
				got, err = reopened.Get(ctx, ref)
				if err != nil || !bytes.Equal(got, raw) {
					t.Fatalf("legacy Get after reopen = %q, %v", got, err)
				}
				store = reopened
			}
			_ = store.Close()
		})
	}

	t.Run("object record legacy raw plaintext fallback", func(t *testing.T) {
		ctx := context.Background()
		f := newFakeS3(t, "media-bucket")
		cache := newObjectTestCache(t, f, "legacy906", func(c *Config) {
			c.MaxBytes = 1 << 20
			c.TTL = time.Hour
		})
		raw := append([]byte("RMEDIAC2"), []byte(" legacy object plaintext")...)
		ref, err := cache.Store.Put(ctx, raw, Meta{Name: "legacy-object.bin"})
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		key := recordFullKey("legacy906", ref.Hash)
		obj, ok := f.rawObject(key)
		if !ok {
			t.Fatal("stored record missing")
		}
		entry, _, err := decodeObjectRecord(obj.data)
		if err != nil {
			t.Fatalf("decode record: %v", err)
		}
		legacyBody, legacyMeta, err := encodeObjectRecord(entry, raw)
		if err != nil {
			t.Fatalf("encode legacy record: %v", err)
		}
		f.rawPut(key, legacyBody, legacyMeta)
		got, err := cache.Store.Get(ctx, ref)
		if err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("legacy object Get = %q, %v; want raw payload", got, err)
		}
		opened, err := issue906ReadAll(cache.Store.Open(ctx, ref))
		if err != nil || !bytes.Equal(opened, raw) {
			t.Fatalf("legacy object Open = %q, %v; want raw payload", opened, err)
		}
	})
}

func TestMediaIssue906RekeyEscapedMagicPlaintextLocalAndObject(t *testing.T) {
	ctx := context.Background()
	k1 := testKey(71)
	k2 := testKey(72)
	ring2 := mustRing(t, "k2", EncryptionKey{ID: "k1", Material: k1}, EncryptionKey{ID: "k2", Material: k2})
	f := newFakeS3(t, "media-bucket")
	now := time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC)
	payload := append([]byte("RMEDIAC2"), []byte(" magic plaintext to rekey")...)

	type harness struct {
		name string
		open func(t *testing.T, tweak func(*Config)) *Cache
		raw  func(t *testing.T, hash string) []byte
	}
	dir := t.TempDir()
	harnesses := []harness{
		{
			name: "local",
			open: func(t *testing.T, tweak func(*Config)) *Cache {
				cfg := Config{Dir: dir, MaxBytes: 1 << 20, MaxEntries: 10, TTL: time.Hour, Now: func() time.Time { return now }}
				if tweak != nil {
					tweak(&cfg)
				}
				cache, err := NewCache(cfg)
				if err != nil {
					t.Fatalf("NewCache local: %v", err)
				}
				t.Cleanup(func() { _ = cache.Close() })
				return cache
			},
			raw: func(t *testing.T, hash string) []byte {
				return issue906RawLocal(t, &FileStore{cfg: Config{Dir: dir}}, hash)
			},
		},
		{
			name: "object",
			open: func(t *testing.T, tweak func(*Config)) *Cache {
				cfg := Config{
					Backend: "object", MaxBytes: 1 << 20, MaxEntries: 10, TTL: time.Hour,
					ObjectStoreConfig: f.objectConfig("rekey906"),
					Now:               func() time.Time { return now },
				}
				if tweak != nil {
					tweak(&cfg)
				}
				cache, err := NewCache(cfg)
				if err != nil {
					t.Fatalf("NewCache object: %v", err)
				}
				t.Cleanup(func() { _ = cache.Close() })
				return cache
			},
			raw: func(t *testing.T, hash string) []byte {
				return issue906RawObject(t, f, "rekey906", hash)
			},
		},
	}

	for _, h := range harnesses {
		t.Run(h.name, func(t *testing.T) {
			plainCache := h.open(t, nil)
			ref, err := plainCache.Store.Put(ctx, payload, Meta{MIME: "application/octet-stream", Name: "magic.bin"})
			if err != nil {
				t.Fatalf("Put plaintext: %v", err)
			}
			beforeRaw := h.raw(t, ref.Hash)
			if !bytes.HasPrefix(beforeRaw, plaintextEscapeMagic) {
				t.Fatalf("plaintext magic raw not escaped: %q", beforeRaw[:min(8, len(beforeRaw))])
			}
			entryBefore, err := plainCache.Store.Stat(ctx, ref)
			if err != nil {
				t.Fatalf("Stat before: %v", err)
			}
			if err := plainCache.Close(); err != nil {
				t.Fatalf("Close plain: %v", err)
			}

			rot := h.open(t, func(c *Config) { c.Keyring = ring2 })
			got, err := rot.Store.Get(ctx, ref)
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("Get escaped plaintext with keyring = %q, %v", got, err)
			}
			report, err := rot.KeyReport(ctx)
			if err != nil || report.Plaintext != 1 || report.Scanned != 1 || report.OldKeyObjects != 0 {
				t.Fatalf("KeyReport before rekey = %+v, %v", report, err)
			}
			dry, err := rot.Rekey(ctx, RekeyOptions{DryRun: true})
			if err != nil {
				t.Fatalf("dry Rekey: %v", err)
			}
			if dry.Migrated != 1 || dry.PlaintextMigrated != 1 || dry.Failed != 0 {
				t.Fatalf("dry Rekey report = %+v", dry)
			}
			if afterDry := h.raw(t, ref.Hash); !bytes.Equal(afterDry, beforeRaw) {
				t.Fatal("dry-run rekey modified object")
			}
			applied, err := rot.Rekey(ctx, RekeyOptions{})
			if err != nil {
				t.Fatalf("Rekey apply: %v", err)
			}
			if applied.Migrated != 1 || applied.PlaintextMigrated != 1 || applied.OldKeyObjects != 0 || applied.Failed != 0 {
				t.Fatalf("applied Rekey report = %+v", applied)
			}
			afterRaw := h.raw(t, ref.Hash)
			if !bytes.HasPrefix(afterRaw, encryptMagicV2) || bytes.Contains(afterRaw, payload) {
				t.Fatalf("rekeyed raw not RMEDIAC2 ciphertext: %q", afterRaw[:min(16, len(afterRaw))])
			}
			got, err = rot.Store.Get(ctx, ref)
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("Get after rekey = %q, %v", got, err)
			}
			entryAfter, err := rot.Store.Stat(ctx, ref)
			if err != nil {
				t.Fatalf("Stat after rekey: %v", err)
			}
			if entryAfter.MIME != entryBefore.MIME || entryAfter.Name != entryBefore.Name ||
				!entryAfter.Created.Equal(entryBefore.Created) || !entryAfter.Expires.Equal(entryBefore.Expires) ||
				entryAfter.Size != entryBefore.Size {
				t.Fatalf("rekey changed metadata: before=%+v after=%+v", entryBefore, entryAfter)
			}
			rerun, err := rot.Rekey(ctx, RekeyOptions{})
			if err != nil || rerun.Migrated != 0 || rerun.AlreadyActive != 1 || rerun.OldKeyObjects != 0 {
				t.Fatalf("rerun Rekey = %+v, %v", rerun, err)
			}
			finalReport, err := rot.KeyReport(ctx)
			if err != nil || finalReport.Plaintext != 0 || finalReport.ByKeyID["k2"] != 1 || finalReport.OldKeyObjects != 0 {
				t.Fatalf("final KeyReport = %+v, %v", finalReport, err)
			}
			_ = rot.Close()

			activeOnly := h.open(t, func(c *Config) { c.Keyring = k2OnlyRing(t, k2) })
			got, err = activeOnly.Store.Get(ctx, ref)
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("active-only Get after rekey = %q, %v", got, err)
			}
			_ = activeOnly.Close()
		})
	}
}

func TestMediaIssue906S3BackendMirrorEscapedPlaintext(t *testing.T) {
	ctx := context.Background()
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	payloads := []struct {
		name string
		data []byte
	}{
		{"rmmediac1", join([]byte("RMEDIAC1"), []byte(" s3 mirror payload"))},
		{"rmmediac2", join([]byte("RMEDIAC2"), []byte(" s3 mirror payload"))},
		{"rmmediap1", join([]byte("RMEDIAP1"), []byte(" s3 mirror payload"))},
	}

	f := newFakeS3(t, "media-bucket")
	for i, payload := range payloads {
		prefix := fmt.Sprintf("s3mirror906%d", i)
		t.Run("escaped mirror/"+payload.name, func(t *testing.T) {
			cfg := f.objectConfig(prefix)
			// 精确 max_bytes 边界：原始内容长度等于上限，转义后多 8 字节前缀。
			cfg.MaxBytes = int64(len(payload.data))
			backend, err := NewS3Backend(*cfg)
			if err != nil {
				t.Fatalf("NewS3Backend: %v", err)
			}
			t.Cleanup(func() { _ = backend.Close() })
			dir := t.TempDir()
			store := newTestStore(t, Config{
				Dir:         dir,
				MaxBytes:    int64(len(payload.data)),
				MaxEntries:  10,
				ObjectStore: backend,
				TTL:         time.Hour,
			})
			ref, err := store.Put(ctx, payload.data, Meta{MIME: "application/octet-stream", Name: payload.name + ".bin"})
			if err != nil {
				t.Fatalf("Put magic-prefixed plaintext with S3 mirror: %v", err)
			}
			if ref.Hash != HashBytes(payload.data) || ref.Size != int64(len(payload.data)) {
				t.Fatalf("ref = %+v, want original hash/size", ref)
			}
			wantRaw := join(plaintextEscapeMagic, payload.data)
			if localRaw := issue906RawLocal(t, store, ref.Hash); !bytes.Equal(localRaw, wantRaw) {
				t.Fatalf("local raw = %q, want escaped %q", localRaw, wantRaw)
			}
			key := prefix + "/" + contentObjectKey(ref.Hash)
			mirrorObj, ok := f.rawObject(key)
			if !ok {
				t.Fatal("S3 mirror object missing")
			}
			if !bytes.Equal(mirrorObj.data, wantRaw) {
				t.Fatalf("S3 mirror raw = %q, want escaped plaintext", mirrorObj.data)
			}
			// S3Backend.Get 校验 RMEDIAP1 解转义后的 hash 并返回 at-rest 字节。
			mirrored, err := backend.Get(ctx, Ref{Hash: "sha256:" + ref.Hash})
			if err != nil || !bytes.Equal(mirrored, wantRaw) {
				t.Fatalf("S3 mirror Get = %q, %v; want escaped raw", mirrored, err)
			}
			// S3Backend.Put 对已存在 escaped 对象幂等且校验解转义 hash。
			if err := backend.Put(ctx, Ref{Hash: ref.Hash}, wantRaw); err != nil {
				t.Fatalf("S3 mirror idempotent escaped Put: %v", err)
			}
			if err := backend.Put(ctx, Ref{Hash: HashBytes([]byte("wrong"))}, wantRaw); !errors.Is(err, ErrHashMismatch) {
				t.Fatalf("S3 mirror escaped Put wrong hash = %v, want ErrHashMismatch", err)
			}
			// 转义后超过 max_bytes 允许的 +8 开销时必须拒绝。
			tooBigPlain := append(append([]byte(nil), payload.data...), 'x')
			tooBigEscaped := join(plaintextEscapeMagic, tooBigPlain)
			if err := backend.Put(ctx, Ref{Hash: HashBytes(tooBigPlain)}, tooBigEscaped); !errors.Is(err, ErrTooLarge) {
				t.Fatalf("S3 mirror oversize escaped Put = %v, want ErrTooLarge", err)
			}

			got, err := store.Get(ctx, ref)
			if err != nil || !bytes.Equal(got, payload.data) {
				t.Fatalf("Get = %q, %v; want original payload", got, err)
			}
			opened, err := issue906ReadAll(store.Open(ctx, ref))
			if err != nil || !bytes.Equal(opened, payload.data) {
				t.Fatalf("Open = %q, %v; want original payload", opened, err)
			}

			// 本地删除后从真实 S3Backend 镜像恢复（不重新 Put）。
			if err := os.Remove(mustObjectPath907(t, store, ref.Hash)); err != nil {
				t.Fatalf("remove local: %v", err)
			}
			got, err = store.Get(ctx, ref)
			if err != nil || !bytes.Equal(got, payload.data) {
				t.Fatalf("Get after local delete = %q, %v; want mirror restore", got, err)
			}
			if restored := issue906RawLocal(t, store, ref.Hash); !bytes.Equal(restored, wantRaw) {
				t.Fatalf("local not restored from S3 mirror: %q", restored)
			}
			opened, err = issue906ReadAll(store.Open(ctx, ref))
			if err != nil || !bytes.Equal(opened, payload.data) {
				t.Fatalf("Open after restore = %q, %v", opened, err)
			}

			// 篡改 S3 中的 escaped 明文字节：校验失败返回 ErrCorrupt，不误当密文。
			corruptEscaped := join(plaintextEscapeMagic, []byte("tampered S3 plaintext"))
			f.rawPut(key, corruptEscaped, nil)
			if _, err := backend.Get(ctx, ref); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("S3 mirror corrupt escaped Get = %v, want ErrCorrupt", err)
			}
		})
	}

	t.Run("legacy raw magic plaintext on S3 mirror", func(t *testing.T) {
		f2 := newFakeS3(t, "media-bucket")
		cfg := f2.objectConfig("s3legacy906")
		cfg.MaxBytes = 1 << 20
		backend, err := NewS3Backend(*cfg)
		if err != nil {
			t.Fatalf("NewS3Backend: %v", err)
		}
		t.Cleanup(func() { _ = backend.Close() })
		store := newTestStore(t, Config{Dir: t.TempDir(), MaxBytes: 1 << 20, ObjectStore: backend})
		rawPayloads := [][]byte{
			join([]byte("RMEDIAC1"), []byte(" legacy raw S3 mirror plaintext")),
			join([]byte("RMEDIAC2"), []byte(" legacy raw S3 mirror plaintext")),
		}
		for _, rawPayload := range rawPayloads {
			ref, err := store.Put(ctx, rawPayload, Meta{MIME: "text/plain", Name: "legacy-s3.bin"})
			if err != nil {
				t.Fatalf("Put: %v", err)
			}
			// 模拟修复前镜像中未转义的魔数前缀明文（S3Backend 对 RMEDIAC1/2 按密文跳过 hash）。
			if err := backend.Put(ctx, ref, rawPayload); err != nil {
				t.Fatalf("seed legacy raw S3 mirror object: %v", err)
			}
			mirrored, err := backend.Get(ctx, ref)
			if err != nil || !bytes.Equal(mirrored, rawPayload) {
				t.Fatalf("legacy raw S3 mirror Get = %q, %v", mirrored, err)
			}
			if err := os.Remove(mustObjectPath907(t, store, ref.Hash)); err != nil {
				t.Fatalf("remove local: %v", err)
			}
			got, err := store.Get(ctx, ref)
			if err != nil || !bytes.Equal(got, rawPayload) {
				t.Fatalf("Get legacy raw S3 mirror restore = %q, %v", got, err)
			}
			if restored := issue906RawLocal(t, store, ref.Hash); !bytes.Equal(restored, rawPayload) {
				t.Fatalf("local not restored with legacy raw bytes: %q", restored)
			}
			opened, err := issue906ReadAll(store.Open(ctx, ref))
			if err != nil || !bytes.Equal(opened, rawPayload) {
				t.Fatalf("Open legacy raw S3 mirror = %q, %v", opened, err)
			}
		}
	})
}

func k2OnlyRing(t *testing.T, k2 []byte) *Keyring {
	t.Helper()
	ring, err := NewKeyring("k2", EncryptionKey{ID: "k2", Material: k2})
	if err != nil {
		t.Fatalf("NewKeyring k2: %v", err)
	}
	return ring
}
