package media

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newTestStore(t *testing.T, cfg Config) *FileStore {
	t.Helper()
	if cfg.Dir == "" {
		cfg.Dir = t.TempDir()
	}
	store, err := Open(cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestStorePutGetStatDelete(t *testing.T) {
	store := newTestStore(t, Config{})
	ctx := context.Background()
	data := []byte("hello media")
	ref, err := store.Put(ctx, data, Meta{MIME: "text/plain", Name: "a.txt"})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if ref.Hash != HashBytes(data) || ref.Size != int64(len(data)) || ref.MIME != "text/plain" || ref.Name != "a.txt" {
		t.Fatalf("unexpected ref: %+v", ref)
	}
	got, err := store.Get(ctx, ref)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("Get = %q", got)
	}
	entry, err := store.Stat(ctx, ref)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if entry.Hash != ref.Hash || entry.Hits == 0 {
		t.Fatalf("unexpected entry: %+v", entry)
	}
	rc, err := store.Open(ctx, ref)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	opened, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	_ = rc.Close()
	if !bytes.Equal(opened, data) {
		t.Fatalf("Open = %q", opened)
	}
	if err := store.Delete(ctx, ref); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := store.Get(ctx, ref); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after delete = %v", err)
	}
	stats := store.Stats()
	if stats.Entries != 0 || stats.Bytes != 0 || stats.Hits == 0 || stats.Misses == 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
}

func TestStoreDeduplicatesSameBytes(t *testing.T) {
	store := newTestStore(t, Config{})
	ctx := context.Background()
	data := []byte("same image bytes")
	first, err := store.Put(ctx, data, Meta{MIME: "image/png", Name: "a.png"})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	second, err := store.Put(ctx, data, Meta{MIME: "image/png", Name: "b.png"})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if first.Hash != second.Hash {
		t.Fatalf("hash = %q vs %q", first.Hash, second.Hash)
	}
	stats := store.Stats()
	if stats.Entries != 1 || stats.Bytes != int64(len(data)) {
		t.Fatalf("duplicate bytes created extra entries: %+v", stats)
	}
	entry, err := store.Stat(ctx, first)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if entry.Name != "b.png" {
		t.Fatalf("metadata not refreshed: %+v", entry)
	}
}

func TestStoreSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	data := []byte("persistent bytes")
	store, err := Open(Config{Dir: dir, MaxBytes: 1 << 20, TTL: time.Hour})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ref, err := store.Put(ctx, data, Meta{MIME: "image/jpeg", Name: "p.jpg"})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := Open(Config{Dir: dir, MaxBytes: 1 << 20, TTL: time.Hour})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	got, err := reopened.Get(ctx, ref)
	if err != nil {
		t.Fatalf("Get after restart: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("Get after restart = %q", got)
	}
	stats := reopened.Stats()
	if stats.Entries != 1 || stats.Bytes != int64(len(data)) {
		t.Fatalf("restart stats = %+v", stats)
	}
}

func TestStoreEvictsLRUBySize(t *testing.T) {
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	store := newTestStore(t, Config{
		MaxBytes: 10,
		Now:      func() time.Time { return clock },
	})
	ctx := context.Background()
	first, err := store.Put(ctx, []byte("aaaa"), Meta{})
	if err != nil {
		t.Fatalf("Put first: %v", err)
	}
	clock = clock.Add(time.Minute)
	second, err := store.Put(ctx, []byte("bbbb"), Meta{})
	if err != nil {
		t.Fatalf("Put second: %v", err)
	}
	clock = clock.Add(time.Minute)
	third, err := store.Put(ctx, []byte("cccc"), Meta{})
	if err != nil {
		t.Fatalf("Put third: %v", err)
	}
	if _, err := store.Get(ctx, first); !errors.Is(err, ErrNotFound) {
		t.Fatalf("oldest entry should be evicted, Get = %v", err)
	}
	for _, ref := range []Ref{second, third} {
		if _, err := store.Get(ctx, ref); err != nil {
			t.Fatalf("Get %s: %v", ref.Hash, err)
		}
	}
	stats := store.Stats()
	if stats.Entries != 2 || stats.Bytes != 8 || stats.Evictions == 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
}

func TestStoreEvictsByEntryLimit(t *testing.T) {
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	store := newTestStore(t, Config{
		MaxEntries: 2,
		Now:        func() time.Time { return clock },
	})
	ctx := context.Background()
	var refs []Ref
	for _, value := range []string{"one", "two", "three"} {
		ref, err := store.Put(ctx, []byte(value), Meta{})
		if err != nil {
			t.Fatalf("Put %s: %v", value, err)
		}
		refs = append(refs, ref)
		clock = clock.Add(time.Minute)
	}
	if stats := store.Stats(); stats.Entries != 2 {
		t.Fatalf("entries = %d, want 2", stats.Entries)
	}
	if _, err := store.Get(ctx, refs[0]); !errors.Is(err, ErrNotFound) {
		t.Fatalf("first entry should be evicted, Get = %v", err)
	}
}

func TestStoreGCExpiresTTL(t *testing.T) {
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	store := newTestStore(t, Config{
		TTL: time.Hour,
		Now: func() time.Time { return clock },
	})
	ctx := context.Background()
	ref, err := store.Put(ctx, []byte("expire me"), Meta{})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	clock = clock.Add(2 * time.Hour)
	result, err := store.GC(ctx, clock)
	if err != nil {
		t.Fatalf("GC: %v", err)
	}
	if result.Removed != 1 || result.Expired != 1 {
		t.Fatalf("GC result = %+v", result)
	}
	if _, err := store.Get(ctx, ref); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after GC = %v", err)
	}
	if _, err := os.Stat(mustObjectPath907(t, store, ref.Hash)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("object file still exists: %v", err)
	}
	if stats := store.Stats(); stats.Entries != 0 || stats.Bytes != 0 || stats.Expired == 0 {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestStoreGCEnforcesLimitsAfterConfigChange(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	store, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for _, value := range []string{"one", "two", "three"} {
		if _, err := store.Put(ctx, []byte(value), Meta{}); err != nil {
			t.Fatalf("Put %s: %v", value, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := Open(Config{Dir: dir, MaxEntries: 2})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	if stats := reopened.Stats(); stats.Entries != 3 {
		t.Fatalf("entries before GC = %d", stats.Entries)
	}
	result, err := reopened.GC(ctx, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("GC: %v", err)
	}
	if result.Evicted != 1 {
		t.Fatalf("evicted = %d, want 1", result.Evicted)
	}
	if stats := reopened.Stats(); stats.Entries != 2 || stats.Evictions == 0 {
		t.Fatalf("stats after GC = %+v", stats)
	}
}

func TestStoreRejectsOversizeObject(t *testing.T) {
	store := newTestStore(t, Config{MaxBytes: 4})
	if _, err := store.Put(context.Background(), []byte("12345"), Meta{}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Put oversize = %v", err)
	}
}

func TestStoreEncryptedRoundTrip(t *testing.T) {
	key := bytes.Repeat([]byte{7}, 32)
	dir := t.TempDir()
	data := []byte("secret image bytes")
	store, err := Open(Config{Dir: dir, EncryptKey: key})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ctx := context.Background()
	ref, err := store.Put(ctx, data, Meta{MIME: "image/png"})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	raw, err := os.ReadFile(mustObjectPath907(t, store, ref.Hash))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if bytes.Contains(raw, data) {
		t.Fatal("plaintext bytes found in encrypted object")
	}
	if !bytes.HasPrefix(raw, encryptMagic) {
		t.Fatalf("missing encryption magic: %q", raw[:min(8, len(raw))])
	}
	got, err := store.Get(ctx, ref)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("Get = %q", got)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := Open(Config{Dir: dir, EncryptKey: key})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if got, err := reopened.Get(ctx, ref); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("Get after restart = %q, %v", got, err)
	}
	_ = reopened.Close()
	noKey, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("open without key: %v", err)
	}
	defer noKey.Close()
	if _, err := noKey.Get(ctx, ref); !errors.Is(err, ErrNoKey) {
		t.Fatalf("Get without key = %v", err)
	}
	if _, err := noKey.Open(ctx, ref); !errors.Is(err, ErrNoKey) {
		t.Fatalf("Open without key = %v", err)
	}
}

func TestStoreRebuildsCorruptIndex(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	store, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ref, err := store.Put(ctx, []byte("rebuild me"), Meta{MIME: "text/plain"})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, indexFileName), []byte("{not json"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	reopened, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	got, err := reopened.Get(ctx, ref)
	if err != nil {
		t.Fatalf("Get after rebuild: %v", err)
	}
	if string(got) != "rebuild me" {
		t.Fatalf("Get = %q", got)
	}
	matches, err := filepath.Glob(filepath.Join(dir, indexFileName+".corrupt-*"))
	if err != nil {
		t.Fatalf("Glob: %v", err)
	}
	if len(matches) != 1 {
		t.Fatalf("corrupt index backup = %v", matches)
	}
}

func TestStoreGCRemovesOrphans(t *testing.T) {
	store := newTestStore(t, Config{})
	ctx := context.Background()
	orphan := mustObjectPath907(t, store, HashBytes([]byte("orphan")))
	if err := os.MkdirAll(filepath.Dir(orphan), 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(orphan, []byte("orphan"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	result, err := store.GC(ctx, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("GC: %v", err)
	}
	if result.Orphans != 1 || result.Removed != 1 {
		t.Fatalf("GC result = %+v", result)
	}
	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan still exists: %v", err)
	}
}

type memoryBackend struct {
	objects map[string][]byte
	deletes int
}

func (b *memoryBackend) Put(_ context.Context, ref Ref, data []byte) error {
	if b.objects == nil {
		b.objects = make(map[string][]byte)
	}
	b.objects[ref.Hash] = append([]byte(nil), data...)
	return nil
}

func (b *memoryBackend) Get(_ context.Context, ref Ref) ([]byte, error) {
	data, ok := b.objects[ref.Hash]
	if !ok {
		return nil, ErrNotFound
	}
	return append([]byte(nil), data...), nil
}

func (b *memoryBackend) Delete(_ context.Context, ref Ref) error {
	delete(b.objects, ref.Hash)
	b.deletes++
	return nil
}

func TestStoreObjectBackendRestoresLocalObject(t *testing.T) {
	backend := &memoryBackend{}
	store := newTestStore(t, Config{ObjectStore: backend})
	ctx := context.Background()
	data := []byte("object store bytes")
	ref, err := store.Put(ctx, data, Meta{})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if _, ok := backend.objects[ref.Hash]; !ok {
		t.Fatal("object not mirrored to backend")
	}
	if err := os.Remove(mustObjectPath907(t, store, ref.Hash)); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	got, err := store.Get(ctx, ref)
	if err != nil {
		t.Fatalf("Get fallback: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("Get fallback = %q", got)
	}
	if _, err := os.Stat(mustObjectPath907(t, store, ref.Hash)); err != nil {
		t.Fatalf("local object not restored: %v", err)
	}
	if err := store.Delete(ctx, ref); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if backend.deletes == 0 {
		t.Fatal("backend delete not called")
	}
}
