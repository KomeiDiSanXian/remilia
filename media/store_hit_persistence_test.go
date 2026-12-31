// store_hit_persistence_test.go 覆盖 #896：FileStore 读命中只更新内存访问统计，
// 不在读路径重写/fsync 索引；结构变更与 Close 同步落盘累计元数据。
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

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func readPersistedIndex(t *testing.T, dir string) indexFile {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, indexFileName))
	if err != nil {
		t.Fatalf("read index: %v", err)
	}
	var idx indexFile
	if err := jsonx.Unmarshal(raw, &idx); err != nil {
		t.Fatalf("decode index: %v", err)
	}
	return idx
}

func readIndexBytesAndModTime(t *testing.T, dir string) ([]byte, time.Time) {
	t.Helper()
	path := filepath.Join(dir, indexFileName)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat index: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read index: %v", err)
	}
	return raw, info.ModTime()
}

func assertNoIndexTempFiles(t *testing.T, dir string) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, ".index-*"))
	if err != nil {
		t.Fatalf("glob index temp files: %v", err)
	}
	if len(matches) != 0 {
		t.Fatalf("unexpected index temp files: %v", matches)
	}
}

func TestFileStoreReadHitsDoNotRewriteIndex896(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	now := base
	store, err := Open(Config{Dir: dir, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	data := []byte("read-hit-index-896")
	ref, err := store.Put(ctx, data, Meta{MIME: "text/plain", Name: "hit.txt"})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if idx := readPersistedIndex(t, dir); idx.Entries[ref.Hash].Hits != 0 {
		t.Fatalf("Put persisted unexpected hits: %+v", idx.Entries[ref.Hash])
	}
	initialBytes, initialMod := readIndexBytesAndModTime(t, dir)
	assertIndexUnchanged := func(step string) {
		t.Helper()
		raw, mod := readIndexBytesAndModTime(t, dir)
		if !bytes.Equal(raw, initialBytes) {
			t.Fatalf("%s rewrote index.json:\n before=%s\n after=%s", step, initialBytes, raw)
		}
		if !mod.Equal(initialMod) {
			t.Fatalf("%s changed index.json mtime: before=%s after=%s", step, initialMod, mod)
		}
		assertNoIndexTempFiles(t, dir)
	}

	now = base.Add(time.Minute)
	got, err := store.Get(ctx, ref)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("Get = %q, %v", got, err)
	}
	assertIndexUnchanged("Get")

	now = base.Add(2 * time.Minute)
	entry, err := store.Stat(ctx, ref)
	if err != nil || entry.Hits != 2 {
		t.Fatalf("Stat = %+v, %v", entry, err)
	}
	assertIndexUnchanged("Stat")

	now = base.Add(3 * time.Minute)
	rc, err := store.Open(ctx, ref)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	opened, err := io.ReadAll(rc)
	if closeErr := rc.Close(); err == nil {
		err = closeErr
	}
	if err != nil || !bytes.Equal(opened, data) {
		t.Fatalf("Open read = %q, %v", opened, err)
	}
	assertIndexUnchanged("Open")

	snapshot := store.EntrySnapshot()
	if len(snapshot) != 1 || snapshot[0].Hits != 3 || !snapshot[0].Accessed.Equal(now) {
		t.Fatalf("in-memory snapshot = %+v, want hits=3 accessed=%s", snapshot, now)
	}
	if stats := store.Stats(); stats.Hits != 3 {
		t.Fatalf("Stats.Hits = %d, want 3", stats.Hits)
	}
}

func TestFileStoreHitFlushOnCloseAndReopen896(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 12, 19, 13, 0, 0, 0, time.UTC)
	now := base
	store, err := Open(Config{Dir: dir, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	data := []byte("close-flush-896")
	ref, err := store.Put(ctx, data, Meta{MIME: "image/png", Name: "flush.png"})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}

	now = base.Add(time.Minute)
	if _, err := store.Get(ctx, ref); err != nil {
		t.Fatalf("Get: %v", err)
	}
	now = base.Add(2 * time.Minute)
	if _, err := store.Stat(ctx, ref); err != nil {
		t.Fatalf("Stat: %v", err)
	}
	now = base.Add(3 * time.Minute)
	rc, err := store.Open(ctx, ref)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	lastAccess := now
	_, err = io.ReadAll(rc)
	if closeErr := rc.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatalf("Open read: %v", err)
	}

	snapshot := store.EntrySnapshot()
	if len(snapshot) != 1 || snapshot[0].Hits != 3 || !snapshot[0].Accessed.Equal(lastAccess) {
		t.Fatalf("before Close snapshot = %+v", snapshot)
	}
	persisted := readPersistedIndex(t, dir)
	entry := persisted.Entries[ref.Hash]
	if entry.Hits != 0 || !entry.Accessed.Equal(base) {
		t.Fatalf("reads unexpectedly persisted hit metadata before Close: %+v", entry)
	}

	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := Open(Config{Dir: dir, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	snapshot = reopened.EntrySnapshot()
	if len(snapshot) != 1 {
		t.Fatalf("reopened snapshot entries = %d, want 1", len(snapshot))
	}
	entry = snapshot[0]
	if entry.Hits != 3 || !entry.Accessed.Equal(lastAccess) {
		t.Fatalf("reopened hit metadata = %+v, want hits=3 accessed=%s", entry, lastAccess)
	}
	if entry.MIME != "image/png" || entry.Name != "flush.png" || !entry.Created.Equal(base) {
		t.Fatalf("reopened structural metadata = %+v", entry)
	}
}

func TestFileStoreLRUPromotionPersistsOnStructuralWrite896(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC)
	now := base
	store, err := Open(Config{Dir: dir, MaxEntries: 2, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	first, err := store.Put(ctx, []byte("lru-a"), Meta{})
	if err != nil {
		t.Fatalf("Put first: %v", err)
	}
	now = base.Add(time.Minute)
	second, err := store.Put(ctx, []byte("lru-b"), Meta{})
	if err != nil {
		t.Fatalf("Put second: %v", err)
	}
	now = base.Add(2 * time.Minute)
	if _, err := store.Get(ctx, first); err != nil {
		t.Fatalf("Get first: %v", err)
	}
	promotedAt := now
	persisted := readPersistedIndex(t, dir)
	if !persisted.Entries[first.Hash].Accessed.Equal(base) {
		t.Fatalf("hit rewrote persisted Accessed before structural write: %+v", persisted.Entries[first.Hash])
	}

	now = base.Add(3 * time.Minute)
	third, err := store.Put(ctx, []byte("lru-c"), Meta{})
	if err != nil {
		t.Fatalf("Put third: %v", err)
	}
	verify := func(label string, entries []Entry) {
		t.Helper()
		byHash := make(map[string]Entry, len(entries))
		for _, entry := range entries {
			byHash[entry.Hash] = entry
		}
		if len(byHash) != 2 {
			t.Fatalf("%s entries = %+v, want 2", label, entries)
		}
		if _, ok := byHash[second.Hash]; ok {
			t.Fatalf("%s kept unpromoted LRU victim %s", label, second.Hash)
		}
		keptFirst, ok := byHash[first.Hash]
		if !ok {
			t.Fatalf("%s evicted promoted entry %s", label, first.Hash)
		}
		if keptFirst.Hits != 1 || !keptFirst.Accessed.Equal(promotedAt) {
			t.Fatalf("%s promoted entry = %+v, want hits=1 accessed=%s", label, keptFirst, promotedAt)
		}
		if _, ok := byHash[third.Hash]; !ok {
			t.Fatalf("%s missing new entry %s", label, third.Hash)
		}
	}
	verify("before Close", store.EntrySnapshot())
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := Open(Config{Dir: dir, MaxEntries: 2, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	verify("after reopen", reopened.EntrySnapshot())
}

func TestFileStoreLazyExpiredCleanupPersistsImmediately896(t *testing.T) {
	cases := []struct {
		name string
		call func(context.Context, *FileStore, Ref) error
	}{
		{"Get", func(ctx context.Context, store *FileStore, ref Ref) error {
			_, err := store.Get(ctx, ref)
			return err
		}},
		{"Stat", func(ctx context.Context, store *FileStore, ref Ref) error {
			_, err := store.Stat(ctx, ref)
			return err
		}},
		{"Open", func(ctx context.Context, store *FileStore, ref Ref) error {
			rc, err := store.Open(ctx, ref)
			if err == nil {
				_ = rc.Close()
			}
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			base := time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC)
			now := base
			store, err := Open(Config{Dir: dir, TTL: time.Hour, Now: func() time.Time { return now }})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			t.Cleanup(func() { _ = store.Close() })
			ctx := context.Background()
			ref, err := store.Put(ctx, []byte("expired-cleanup-896"), Meta{})
			if err != nil {
				t.Fatalf("Put: %v", err)
			}
			now = base.Add(2 * time.Hour)
			if err := tc.call(ctx, store, ref); !errors.Is(err, ErrNotFound) {
				t.Fatalf("%s expired err = %v, want ErrNotFound", tc.name, err)
			}
			persisted := readPersistedIndex(t, dir)
			if _, ok := persisted.Entries[ref.Hash]; ok || len(persisted.Entries) != 0 {
				t.Fatalf("%s did not persist expired cleanup immediately: %+v", tc.name, persisted.Entries)
			}
			if _, err := os.Stat(mustObjectPath907(t, store, ref.Hash)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s expired object still exists: %v", tc.name, err)
			}
			if err := store.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			reopened, err := Open(Config{Dir: dir, TTL: time.Hour, Now: func() time.Time { return now }})
			if err != nil {
				t.Fatalf("reopen: %v", err)
			}
			t.Cleanup(func() { _ = reopened.Close() })
			if stats := reopened.Stats(); stats.Entries != 0 || stats.Bytes != 0 {
				t.Fatalf("reopened stats after expired cleanup = %+v", stats)
			}
		})
	}
}

func TestFileStoreReadHitSucceedsWhenIndexCannotBeRewritten896(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 12, 19, 16, 0, 0, 0, time.UTC)
	now := base
	store, err := Open(Config{Dir: dir, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	data := []byte("blocked-index-hit-896")
	ref, err := store.Put(ctx, data, Meta{MIME: "text/plain", Name: "blocked.txt"})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	indexPath := filepath.Join(dir, indexFileName)
	if err := os.Remove(indexPath); err != nil {
		t.Fatalf("remove index: %v", err)
	}
	// 用目录占据 index.json 路径，使临时文件 rename 替换索引必然失败（跨平台）。
	if err := os.Mkdir(indexPath, 0o700); err != nil {
		t.Fatalf("mkdir index blocker: %v", err)
	}
	if err := store.persistLocked(); err == nil {
		t.Fatal("test setup: structural index rewrite unexpectedly succeeded")
	}
	assertNoIndexTempFiles(t, dir)

	now = base.Add(time.Minute)
	if got, err := store.Get(ctx, ref); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("Get with blocked index = %q, %v", got, err)
	}
	now = base.Add(2 * time.Minute)
	if entry, err := store.Stat(ctx, ref); err != nil || entry.Hits != 2 {
		t.Fatalf("Stat with blocked index = %+v, %v", entry, err)
	}
	now = base.Add(3 * time.Minute)
	rc, err := store.Open(ctx, ref)
	if err != nil {
		t.Fatalf("Open with blocked index: %v", err)
	}
	opened, err := io.ReadAll(rc)
	if closeErr := rc.Close(); err == nil {
		err = closeErr
	}
	if err != nil || !bytes.Equal(opened, data) {
		t.Fatalf("Open read with blocked index = %q, %v", opened, err)
	}
	snapshot := store.EntrySnapshot()
	if len(snapshot) != 1 || snapshot[0].Hits != 3 || !snapshot[0].Accessed.Equal(now) {
		t.Fatalf("in-memory snapshot with blocked index = %+v", snapshot)
	}
	if _, err := store.GC(ctx, now); err == nil {
		t.Fatal("structural GC with blocked index unexpectedly succeeded")
	}
}

func TestFileStoreStructuralMutationsPersistImmediately896(t *testing.T) {
	t.Run("put metadata update flushes hits and delete", func(t *testing.T) {
		dir := t.TempDir()
		base := time.Date(2026, 12, 19, 17, 0, 0, 0, time.UTC)
		now := base
		store, err := Open(Config{Dir: dir, Now: func() time.Time { return now }})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		ctx := context.Background()
		data := []byte("structural-persist-896")
		ref, err := store.Put(ctx, data, Meta{MIME: "text/plain", Name: "first.txt"})
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		if entry := readPersistedIndex(t, dir).Entries[ref.Hash]; entry.Name != "first.txt" || entry.Hits != 0 {
			t.Fatalf("initial persisted entry = %+v", entry)
		}
		now = base.Add(time.Minute)
		if _, err := store.Get(ctx, ref); err != nil {
			t.Fatalf("Get: %v", err)
		}
		updatedAt := base.Add(2 * time.Minute)
		now = updatedAt
		if _, err := store.Put(ctx, data, Meta{MIME: "image/png", Name: "second.png"}); err != nil {
			t.Fatalf("metadata Put: %v", err)
		}
		entry := readPersistedIndex(t, dir).Entries[ref.Hash]
		if entry.MIME != "image/png" || entry.Name != "second.png" || entry.Hits != 1 || !entry.Accessed.Equal(updatedAt) {
			t.Fatalf("metadata update not persisted synchronously: %+v", entry)
		}
		if err := store.Delete(ctx, ref); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if persisted := readPersistedIndex(t, dir); len(persisted.Entries) != 0 {
			t.Fatalf("Delete not persisted synchronously: %+v", persisted.Entries)
		}
	})

	t.Run("gc removal", func(t *testing.T) {
		dir := t.TempDir()
		base := time.Date(2026, 12, 19, 18, 0, 0, 0, time.UTC)
		now := base
		store, err := Open(Config{Dir: dir, TTL: time.Hour, Now: func() time.Time { return now }})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		ctx := context.Background()
		ref, err := store.Put(ctx, []byte("gc-persist-896"), Meta{})
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		now = base.Add(2 * time.Hour)
		result, err := store.GC(ctx, now)
		if err != nil {
			t.Fatalf("GC: %v", err)
		}
		if result.Expired != 1 || result.Removed != 1 {
			t.Fatalf("GC result = %+v", result)
		}
		if persisted := readPersistedIndex(t, dir); len(persisted.Entries) != 0 {
			t.Fatalf("GC removal not persisted synchronously: %+v", persisted.Entries)
		}
		if _, err := os.Stat(mustObjectPath907(t, store, ref.Hash)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("GC object still exists: %v", err)
		}
	})

	t.Run("repair rebuild", func(t *testing.T) {
		dir := t.TempDir()
		data := []byte("repair-persist-896")
		hash := HashBytes(data)
		writeShardObject(t, dir, hash, data)
		if err := os.WriteFile(filepath.Join(dir, indexFileName), []byte("{broken"), 0o600); err != nil {
			t.Fatalf("WriteFile corrupt index: %v", err)
		}
		store, err := Open(Config{Dir: dir})
		if err != nil {
			t.Fatalf("Open repair: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		persisted := readPersistedIndex(t, dir)
		if _, ok := persisted.Entries[hash]; !ok || len(persisted.Entries) != 1 {
			t.Fatalf("repaired index not persisted synchronously: %+v", persisted.Entries)
		}
	})
}

func TestFileStoreUnflushedHitsLostOnSimulatedCrash896(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 12, 19, 19, 0, 0, 0, time.UTC)
	now := base
	store, err := Open(Config{Dir: dir, TTL: time.Hour, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	data := []byte("crash-keeps-object-896")
	ref, err := store.Put(ctx, data, Meta{MIME: "image/png", Name: "durable.png"})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	now = base.Add(time.Minute)
	if _, err := store.Get(ctx, ref); err != nil {
		t.Fatalf("Get: %v", err)
	}
	// 不 Close 原 store，直接从磁盘索引重开，模拟进程在命中元数据落盘前崩溃。
	reopened, err := Open(Config{Dir: dir, TTL: time.Hour, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("reopen after simulated crash: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	snapshot := reopened.EntrySnapshot()
	if len(snapshot) != 1 {
		t.Fatalf("reopened entries = %d, want 1", len(snapshot))
	}
	entry := snapshot[0]
	if entry.Hits != 0 || !entry.Accessed.Equal(base) {
		t.Fatalf("unflushed hit unexpectedly persisted: %+v", entry)
	}
	if entry.MIME != "image/png" || entry.Name != "durable.png" || !entry.Expires.Equal(base.Add(time.Hour)) {
		t.Fatalf("structural metadata lost across crash: %+v", entry)
	}
	if got, err := reopened.Get(ctx, ref); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("Get after simulated crash = %q, %v", got, err)
	}
}

func TestFileStoreConcurrentReadHitsAndStructuralWrites896(t *testing.T) {
	dir := t.TempDir()
	fixed := time.Date(2026, 12, 19, 20, 0, 0, 0, time.UTC)
	store, err := Open(Config{Dir: dir, Now: func() time.Time { return fixed }})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	data := []byte("concurrent-read-hit-896")
	ref, err := store.Put(ctx, data, Meta{MIME: "text/plain", Name: "initial.txt"})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}

	const readers = 4
	const iterations = 10
	const writerRounds = 5
	start := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var errs []error
	report := func(format string, args ...any) {
		mu.Lock()
		errs = append(errs, fmt.Errorf(format, args...))
		mu.Unlock()
	}

	wg.Add(readers)
	for range readers {
		go func() {
			defer wg.Done()
			<-start
			for range iterations {
				got, err := store.Get(ctx, ref)
				if err != nil {
					report("Get: %v", err)
					return
				}
				if !bytes.Equal(got, data) {
					report("Get = %q, want %q", got, data)
					return
				}
				if _, err := store.Stat(ctx, ref); err != nil {
					report("Stat: %v", err)
					return
				}
				rc, err := store.Open(ctx, ref)
				if err != nil {
					report("Open: %v", err)
					return
				}
				opened, readErr := io.ReadAll(rc)
				closeErr := rc.Close()
				if readErr != nil || closeErr != nil {
					report("Open read/close: %v/%v", readErr, closeErr)
					return
				}
				if !bytes.Equal(opened, data) {
					report("Open = %q, want %q", opened, data)
					return
				}
			}
		}()
	}
	wg.Go(func() {
		<-start
		for i := range writerRounds {
			if _, err := store.Put(ctx, data, Meta{MIME: "text/plain", Name: fmt.Sprintf("round-%d.txt", i)}); err != nil {
				report("Put round %d: %v", i, err)
				return
			}
			if _, err := store.GC(ctx, fixed); err != nil {
				report("GC round %d: %v", i, err)
				return
			}
		}
	})
	close(start)
	wg.Wait()
	if len(errs) != 0 {
		t.Fatalf("concurrent operations failed: %v", errs)
	}

	wantHits := uint64(readers * iterations * 3)
	if stats := store.Stats(); stats.Hits != wantHits {
		t.Fatalf("Stats.Hits = %d, want %d", stats.Hits, wantHits)
	}
	snapshot := store.EntrySnapshot()
	if len(snapshot) != 1 || snapshot[0].Hits != wantHits {
		t.Fatalf("snapshot = %+v, want hits=%d", snapshot, wantHits)
	}
	if snapshot[0].Name != fmt.Sprintf("round-%d.txt", writerRounds-1) {
		t.Fatalf("final metadata name = %q", snapshot[0].Name)
	}
	if err := store.Delete(ctx, ref); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if persisted := readPersistedIndex(t, dir); len(persisted.Entries) != 0 {
		t.Fatalf("persisted entries after Delete = %+v", persisted.Entries)
	}
}
