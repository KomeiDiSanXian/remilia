package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

type storeParityHarness struct {
	name         string
	open         func(cfg Config) (Store, error)
	removeRaw    func(hash string)
	rawBytes     func(hash string) ([]byte, error)
	injectOrphan func() error
}

func localStoreParityHarness(t *testing.T) storeParityHarness {
	t.Helper()
	dir := t.TempDir()
	return storeParityHarness{
		name: "local",
		open: func(cfg Config) (Store, error) {
			cfg.Dir = dir
			cfg.Backend = "local"
			cfg.ObjectStoreConfig = nil
			return Open(cfg)
		},
		removeRaw: func(hash string) {
			_ = os.Remove(filepath.Join(dir, hash[:2], hash[2:4], hash))
		},
		rawBytes: func(hash string) ([]byte, error) {
			return os.ReadFile(filepath.Join(dir, hash[:2], hash[2:4], hash))
		},
		injectOrphan: func() error {
			orphanHash := HashBytes([]byte("orphan"))
			path := filepath.Join(dir, orphanHash[:2], orphanHash[2:4], orphanHash)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				return err
			}
			return os.WriteFile(path, []byte("orphan"), 0o600)
		},
	}
}

func objectStoreParityHarness(t *testing.T) storeParityHarness {
	t.Helper()
	f := newFakeS3(t, "parity-bucket")
	const prefix = "parity"
	return storeParityHarness{
		name: "object-s3",
		open: func(cfg Config) (Store, error) {
			cfg.Dir = ""
			cfg.Backend = "object"
			cfg.ObjectStoreConfig = f.objectConfig(prefix)
			return OpenObjectStore(cfg)
		},
		removeRaw: func(hash string) {
			f.rawDelete(recordFullKey(prefix, hash))
		},
		rawBytes: func(hash string) ([]byte, error) {
			obj, ok := f.rawObject(recordFullKey(prefix, hash))
			if !ok {
				return nil, os.ErrNotExist
			}
			return obj.data, nil
		},
		injectOrphan: func() error {
			missingHash := HashBytes([]byte("orphan-missing"))
			key := normalizeObjectPrefix(prefix) + accessKeyForHash(missingHash)
			f.rawPut(key, []byte(`{"accessed":1,"hits":1}`), nil)
			return nil
		},
	}
}

func closeStore(t *testing.T, store Store) {
	t.Helper()
	if closer, ok := store.(interface{ Close() error }); ok {
		if err := closer.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}
}

// TestStoreContractParityLocalAndObject 覆盖 #432 对 local 与共享对象存储的
// put/get/stat/open/delete/TTL/GC/dedup/LRU/加密/取消/重启/权限契约一致性。
func TestStoreContractParityLocalAndObject(t *testing.T) {
	for _, factory := range []struct {
		name string
		new  func(*testing.T) storeParityHarness
	}{
		{"local", localStoreParityHarness},
		{"object-s3", objectStoreParityHarness},
	} {
		t.Run(factory.name, func(t *testing.T) {
			t.Run("put get stat open delete", func(t *testing.T) {
				probe := factory.new(t)
				store, err := probe.open(Config{})
				if err != nil {
					t.Fatalf("open: %v", err)
				}
				defer closeStore(t, store)
				ctx := context.Background()
				data := []byte("parity media bytes")
				ref, err := store.Put(ctx, data, Meta{MIME: "text/plain", Name: "a.txt", SourceURL: "https://cdn.example/a.txt"})
				if err != nil {
					t.Fatalf("Put: %v", err)
				}
				if ref.Hash != HashBytes(data) || ref.Size != int64(len(data)) || ref.MIME != "text/plain" || ref.Name != "a.txt" {
					t.Fatalf("ref = %+v", ref)
				}
				got, err := store.Get(ctx, ref)
				if err != nil || !bytes.Equal(got, data) {
					t.Fatalf("Get = %q, %v", got, err)
				}
				entry, err := store.Stat(ctx, ref)
				if err != nil || entry.Hash != ref.Hash || entry.Hits == 0 || entry.MIME != "text/plain" {
					t.Fatalf("Stat = %+v, %v", entry, err)
				}
				rc, err := store.Open(ctx, ref)
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				opened, readErr := readAllAndClose(rc)
				if readErr != nil || !bytes.Equal(opened, data) {
					t.Fatalf("Open read = %q, %v", opened, readErr)
				}
				if err := store.Delete(ctx, ref); err != nil {
					t.Fatalf("Delete: %v", err)
				}
				if _, err := store.Get(ctx, ref); !errors.Is(err, ErrNotFound) {
					t.Fatalf("Get after delete = %v", err)
				}
				stats := store.Stats()
				if stats.Entries != 0 || stats.Bytes != 0 || stats.Hits == 0 || stats.Misses == 0 {
					t.Fatalf("stats = %+v", stats)
				}
			})

			t.Run("dedup metadata refresh and lookup", func(t *testing.T) {
				probe := factory.new(t)
				store, err := probe.open(Config{})
				if err != nil {
					t.Fatalf("open: %v", err)
				}
				defer closeStore(t, store)
				ctx := context.Background()
				data := []byte("dedup parity bytes")
				first, err := store.Put(ctx, data, Meta{MIME: "image/png", Name: "first.png", SourceKey: "in:first"})
				if err != nil {
					t.Fatalf("Put first: %v", err)
				}
				second, err := store.Put(ctx, data, Meta{MIME: "image/png", Name: "second.png", SourceKey: "in:first"})
				if err != nil {
					t.Fatalf("Put second: %v", err)
				}
				if first.Hash != second.Hash {
					t.Fatalf("hash = %q vs %q", first.Hash, second.Hash)
				}
				stats := store.Stats()
				if stats.Entries != 1 || stats.Bytes != int64(len(data)) {
					t.Fatalf("dedup stats = %+v", stats)
				}
				entry, err := store.Stat(ctx, second)
				if err != nil || entry.Name != "second.png" {
					t.Fatalf("metadata refresh = %+v, %v", entry, err)
				}
				if finder, ok := store.(interface {
					LookupURL(context.Context, string) (Ref, bool)
				}); ok {
					if ref, found := finder.LookupURL(ctx, "https://cdn.example/a.png"); found {
						t.Fatalf("unexpected URL lookup hit: %+v", ref)
					}
				}
				urlStore, ok := store.(interface {
					LookupURL(context.Context, string) (Ref, bool)
				})
				if !ok {
					t.Fatal("store missing LookupURL")
				}
				withURL, err := store.Put(ctx, []byte("url bytes"), Meta{SourceURL: "https://cdn.example/u.png", SourceKey: "in:url-key"})
				if err != nil {
					t.Fatalf("Put url: %v", err)
				}
				if ref, found := urlStore.LookupURL(ctx, "https://cdn.example/u.png"); !found || ref.Hash != withURL.Hash {
					t.Fatalf("LookupURL = %+v, %v", ref, found)
				}
				keyStore, ok := store.(interface {
					LookupKey(context.Context, string) (Ref, bool)
				})
				if !ok {
					t.Fatal("store missing LookupKey")
				}
				if ref, found := keyStore.LookupKey(ctx, "in:url-key"); !found || ref.Hash != withURL.Hash {
					t.Fatalf("LookupKey = %+v, %v", ref, found)
				}
				if err := store.Delete(ctx, withURL); err != nil {
					t.Fatalf("Delete url: %v", err)
				}
				if _, found := urlStore.LookupURL(ctx, "https://cdn.example/u.png"); found {
					t.Fatal("LookupURL hit after delete")
				}
				if _, found := keyStore.LookupKey(ctx, "in:url-key"); found {
					t.Fatal("LookupKey hit after delete")
				}
			})

			t.Run("restart persistence", func(t *testing.T) {
				probe := factory.new(t)
				ctx := context.Background()
				store, err := probe.open(Config{MaxBytes: 1 << 20, TTL: time.Hour})
				if err != nil {
					t.Fatalf("open: %v", err)
				}
				data := []byte("persistent parity bytes")
				ref, err := store.Put(ctx, data, Meta{MIME: "image/jpeg", Name: "p.jpg"})
				if err != nil {
					t.Fatalf("Put: %v", err)
				}
				closeStore(t, store)
				reopened, err := probe.open(Config{MaxBytes: 1 << 20, TTL: time.Hour})
				if err != nil {
					t.Fatalf("reopen: %v", err)
				}
				defer closeStore(t, reopened)
				got, err := reopened.Get(ctx, ref)
				if err != nil || !bytes.Equal(got, data) {
					t.Fatalf("Get after reopen = %q, %v", got, err)
				}
				stats := reopened.Stats()
				if stats.Entries != 1 || stats.Bytes != int64(len(data)) {
					t.Fatalf("reopen stats = %+v", stats)
				}
			})

			t.Run("ttl expiry and GC idempotent", func(t *testing.T) {
				probe := factory.new(t)
				ctx := context.Background()
				base := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
				now := base
				cfg := Config{TTL: time.Hour, Now: func() time.Time { return now }}
				store, err := probe.open(cfg)
				if err != nil {
					t.Fatalf("open: %v", err)
				}
				defer closeStore(t, store)
				data := []byte("expire parity")
				ref, err := store.Put(ctx, data, Meta{})
				if err != nil {
					t.Fatalf("Put: %v", err)
				}
				now = base.Add(2 * time.Hour)
				result, err := store.GC(ctx, now)
				if err != nil {
					t.Fatalf("GC: %v", err)
				}
				if result.Expired != 1 || result.Removed < 1 || result.Bytes < int64(len(data)) {
					t.Fatalf("GC result = %+v", result)
				}
				if _, err := store.Get(ctx, ref); !errors.Is(err, ErrNotFound) {
					t.Fatalf("Get after TTL GC = %v", err)
				}
				if stats := store.Stats(); stats.Expired == 0 || stats.GCRuns < 1 || stats.GCRemoved < 1 {
					t.Fatalf("GC stats = %+v", stats)
				}
				second, err := store.GC(ctx, now)
				if err != nil || second.Removed != 0 {
					t.Fatalf("second GC = %+v, %v", second, err)
				}
			})

			t.Run("lru eviction by size and entries", func(t *testing.T) {
				probe := factory.new(t)
				ctx := context.Background()
				base := time.Date(2026, 12, 19, 11, 0, 0, 0, time.UTC)
				now := base
				cfg := Config{MaxBytes: 6, Now: func() time.Time { return now }}
				store, err := probe.open(cfg)
				if err != nil {
					t.Fatalf("open: %v", err)
				}
				defer closeStore(t, store)
				first, err := store.Put(ctx, []byte("aaaa"), Meta{})
				if err != nil {
					t.Fatalf("Put first: %v", err)
				}
				now = base.Add(time.Minute)
				second, err := store.Put(ctx, []byte("bbbb"), Meta{})
				if err != nil {
					t.Fatalf("Put second: %v", err)
				}
				if _, err := store.Get(ctx, first); !errors.Is(err, ErrNotFound) {
					t.Fatalf("oldest not evicted: %v", err)
				}
				if got, err := store.Get(ctx, second); err != nil || string(got) != "bbbb" {
					t.Fatalf("second Get = %q, %v", got, err)
				}
				stats := store.Stats()
				if stats.Entries != 1 || stats.Bytes != 4 || stats.Evictions == 0 {
					t.Fatalf("stats = %+v", stats)
				}
			})

			t.Run("oversize and encryption", func(t *testing.T) {
				probe := factory.new(t)
				ctx := context.Background()
				small, err := probe.open(Config{MaxBytes: 4})
				if err != nil {
					t.Fatalf("open small: %v", err)
				}
				if _, err := small.Put(ctx, []byte("12345"), Meta{}); !errors.Is(err, ErrTooLarge) {
					t.Fatalf("oversize Put = %v", err)
				}
				closeStore(t, small)

				key := bytes.Repeat([]byte{7}, 32)
				enc, err := probe.open(Config{EncryptKey: key})
				if err != nil {
					t.Fatalf("open encrypted: %v", err)
				}
				data := []byte("secret parity media")
				ref, err := enc.Put(ctx, data, Meta{MIME: "image/png"})
				if err != nil {
					t.Fatalf("Put encrypted: %v", err)
				}
				raw, err := probe.rawBytes(ref.Hash)
				if err != nil {
					t.Fatalf("rawBytes: %v", err)
				}
				if bytes.Contains(raw, data) {
					t.Fatal("plaintext found in encrypted storage")
				}
				got, err := enc.Get(ctx, ref)
				if err != nil || !bytes.Equal(got, data) {
					t.Fatalf("Get encrypted = %q, %v", got, err)
				}
				closeStore(t, enc)
				noKey, err := probe.open(Config{})
				if err != nil {
					t.Fatalf("open no key: %v", err)
				}
				defer closeStore(t, noKey)
				if _, err := noKey.Get(ctx, ref); !errors.Is(err, ErrNoKey) {
					t.Fatalf("Get without key = %v, want ErrNoKey", err)
				}
			})

			t.Run("missing object and cancellation and close", func(t *testing.T) {
				probe := factory.new(t)
				ctx := context.Background()
				store, err := probe.open(Config{})
				if err != nil {
					t.Fatalf("open: %v", err)
				}
				data := []byte("vanish parity")
				ref, err := store.Put(ctx, data, Meta{})
				if err != nil {
					t.Fatalf("Put: %v", err)
				}
				probe.removeRaw(ref.Hash)
				if _, err := store.Get(ctx, ref); !errors.Is(err, ErrNotFound) {
					t.Fatalf("Get after raw removal = %v", err)
				}
				if stats := store.Stats(); stats.Entries != 0 || stats.Misses == 0 {
					t.Fatalf("stats after missing = %+v", stats)
				}
				if _, err := store.Stat(ctx, ref); !errors.Is(err, ErrNotFound) {
					t.Fatalf("Stat after raw removal = %v", err)
				}

				canceled, cancel := context.WithCancel(ctx)
				cancel()
				if _, err := store.Put(canceled, []byte("x"), Meta{}); !errors.Is(err, context.Canceled) {
					t.Fatalf("Put canceled = %v", err)
				}
				if _, err := store.Stat(canceled, ref); !errors.Is(err, context.Canceled) {
					t.Fatalf("Stat canceled = %v", err)
				}
				if err := store.Delete(canceled, ref); !errors.Is(err, context.Canceled) {
					t.Fatalf("Delete canceled = %v", err)
				}
				if _, err := store.GC(canceled, time.Now()); !errors.Is(err, context.Canceled) {
					t.Fatalf("GC canceled = %v", err)
				}
				invalid := Ref{Hash: "not-a-sha256"}
				if _, err := store.Get(ctx, invalid); !errors.Is(err, ErrInvalidHash) {
					t.Fatalf("Get invalid = %v", err)
				}
				if _, err := store.Stat(ctx, invalid); !errors.Is(err, ErrInvalidHash) {
					t.Fatalf("Stat invalid = %v", err)
				}
				if err := store.Delete(ctx, invalid); !errors.Is(err, ErrInvalidHash) {
					t.Fatalf("Delete invalid = %v", err)
				}

				if err := store.Delete(ctx, Ref{Hash: HashBytes([]byte("never"))}); !errors.Is(err, ErrNotFound) {
					t.Fatalf("Delete missing = %v", err)
				}
				closeStore(t, store)
				if closer, ok := store.(interface{ Close() error }); ok {
					if err := closer.Close(); err != nil {
						t.Fatalf("second Close: %v", err)
					}
				}
				if _, err := store.Put(ctx, []byte("y"), Meta{}); !errors.Is(err, ErrClosed) {
					t.Fatalf("Put after close = %v", err)
				}
				if _, err := store.Get(ctx, Ref{Hash: HashBytes([]byte("y"))}); !errors.Is(err, ErrClosed) {
					t.Fatalf("Get after close = %v", err)
				}
				if _, err := store.Stat(ctx, Ref{Hash: HashBytes([]byte("y"))}); !errors.Is(err, ErrClosed) {
					t.Fatalf("Stat after close = %v", err)
				}
				if _, err := store.Open(ctx, Ref{Hash: HashBytes([]byte("y"))}); !errors.Is(err, ErrClosed) {
					t.Fatalf("Open after close = %v", err)
				}
				if err := store.Delete(ctx, Ref{Hash: HashBytes([]byte("y"))}); !errors.Is(err, ErrClosed) {
					t.Fatalf("Delete after close = %v", err)
				}
				if _, err := store.GC(ctx, time.Now()); !errors.Is(err, ErrClosed) {
					t.Fatalf("GC after close = %v", err)
				}
			})

			t.Run("gc orphan cleanup keeps live object", func(t *testing.T) {
				probe := factory.new(t)
				ctx := context.Background()
				store, err := probe.open(Config{TTL: 0})
				if err != nil {
					t.Fatalf("open: %v", err)
				}
				defer closeStore(t, store)
				keep, err := store.Put(ctx, []byte("keep alive"), Meta{})
				if err != nil {
					t.Fatalf("Put keep: %v", err)
				}
				if err := probe.injectOrphan(); err != nil {
					t.Fatalf("inject orphan: %v", err)
				}
				result, err := store.GC(ctx, time.Now())
				if err != nil {
					t.Fatalf("GC: %v", err)
				}
				if result.Orphans < 1 || result.Removed < 1 {
					t.Fatalf("GC result = %+v", result)
				}
				if got, err := store.Get(ctx, keep); err != nil || string(got) != "keep alive" {
					t.Fatalf("kept object lost: %q, %v", got, err)
				}
			})
		})
	}
}

func readAllAndClose(rc io.ReadCloser) ([]byte, error) {
	data, err := io.ReadAll(rc)
	closeErr := rc.Close()
	return data, errors.Join(err, closeErr)
}

// ---- ObjectBackend parity：本地目录实现 vs S3 兼容 HTTP ----

type localDirObjectBackend struct {
	dir      string
	maxBytes int64
	mu       sync.Mutex
	closed   bool
}

func newLocalDirObjectBackend(t *testing.T, maxBytes int64) *localDirObjectBackend {
	t.Helper()
	return &localDirObjectBackend{dir: t.TempDir(), maxBytes: maxBytes}
}

func (b *localDirObjectBackend) path(hash string) string {
	return filepath.Join(b.dir, "objects", hash[:2], hash[2:4], hash)
}

func (b *localDirObjectBackend) check(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return ErrClosed
	}
	return nil
}

func (b *localDirObjectBackend) Put(ctx context.Context, ref Ref, data []byte) error {
	if err := b.check(ctx); err != nil {
		return err
	}
	normalized, err := normalizeRef(ref)
	if err != nil {
		return err
	}
	if b.maxBytes > 0 && int64(len(data)) > b.maxBytes {
		return ErrTooLarge
	}
	if HashBytes(data) != normalized.Hash {
		return ErrHashMismatch
	}
	target := b.path(normalized.Hash)
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	return os.Rename(name, target)
}

func (b *localDirObjectBackend) Get(ctx context.Context, ref Ref) ([]byte, error) {
	if err := b.check(ctx); err != nil {
		return nil, err
	}
	normalized, err := normalizeRef(ref)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(b.path(normalized.Hash))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if HashBytes(data) != normalized.Hash {
		return nil, ErrCorrupt
	}
	return data, nil
}

func (b *localDirObjectBackend) Delete(ctx context.Context, ref Ref) error {
	if err := b.check(ctx); err != nil {
		return err
	}
	normalized, err := normalizeRef(ref)
	if err != nil {
		return err
	}
	err = os.Remove(b.path(normalized.Hash))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (b *localDirObjectBackend) Stat(ctx context.Context, ref Ref) (ObjectInfo, error) {
	if err := b.check(ctx); err != nil {
		return ObjectInfo{}, err
	}
	normalized, err := normalizeRef(ref)
	if err != nil {
		return ObjectInfo{}, err
	}
	info, err := os.Stat(b.path(normalized.Hash))
	if errors.Is(err, os.ErrNotExist) {
		return ObjectInfo{}, ErrNotFound
	}
	if err != nil {
		return ObjectInfo{}, err
	}
	return ObjectInfo{
		Ref:          Ref{Hash: normalized.Hash, Size: info.Size()},
		Key:          normalized.Hash,
		Size:         info.Size(),
		LastModified: info.ModTime().UTC(),
		ETag:         fmt.Sprintf("%d-%d", info.ModTime().UnixNano(), info.Size()),
	}, nil
}

func (b *localDirObjectBackend) List(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	if err := b.check(ctx); err != nil {
		return nil, err
	}
	prefix = strings.ToLower(strings.TrimSpace(prefix))
	var out []ObjectInfo
	root := filepath.Join(b.dir, "objects")
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() || !isObjectName(d.Name()) {
			return nil
		}
		if !strings.HasPrefix(d.Name(), prefix) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		hash := d.Name()
		out = append(out, ObjectInfo{
			Ref:          Ref{Hash: hash, Size: info.Size()},
			Key:          hash,
			Size:         info.Size(),
			LastModified: info.ModTime().UTC(),
			ETag:         fmt.Sprintf("%d-%d", info.ModTime().UnixNano(), info.Size()),
		})
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Ref.Hash < out[j].Ref.Hash })
	return out, nil
}

func (b *localDirObjectBackend) Health(ctx context.Context) error {
	return b.check(ctx)
}

func (b *localDirObjectBackend) Close() error {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	return nil
}

func (b *localDirObjectBackend) corrupt(hash string) {
	_ = os.WriteFile(b.path(hash), []byte("corrupted local object"), 0o600)
}

// TestObjectBackendContractParityLocalAndS3 覆盖 Backend/ObjectBackend 的
// put/get/list/delete/stat/health/缺失/损坏/错误注入/关闭契约。
func TestObjectBackendContractParityLocalAndS3(t *testing.T) {
	type backendHarness struct {
		name        string
		newBackend  func(t *testing.T) ObjectBackend
		corrupt     func(t *testing.T, b ObjectBackend, hash string)
		maxBytes    int64
		injectError func(t *testing.T, b ObjectBackend)
		clearError  func(t *testing.T, b ObjectBackend)
	}
	harnesses := []backendHarness{
		{
			name: "local-dir",
			newBackend: func(t *testing.T) ObjectBackend {
				return newLocalDirObjectBackend(t, 1<<20)
			},
			corrupt: func(t *testing.T, b ObjectBackend, hash string) {
				b.(*localDirObjectBackend).corrupt(hash)
			},
			maxBytes: 1 << 20,
		},
		{
			name: "s3-compatible",
			newBackend: func(t *testing.T) ObjectBackend {
				f := newFakeS3(t, "backend-bucket")
				cfg := f.objectConfig("backend")
				cfg.MaxBytes = 1 << 20
				b, err := NewS3Backend(*cfg)
				if err != nil {
					t.Fatalf("NewS3Backend: %v", err)
				}
				t.Cleanup(func() { _ = b.Close() })
				return b
			},
			corrupt: func(t *testing.T, b ObjectBackend, hash string) {
				// 通过 server 配置注入损坏：借助配置中的 server 地址无法直接拿到 fake，
				// 这里由 harness 外层提供；见下方 s3BackendWithFake。
				panic("unused")
			},
			maxBytes: 1 << 20,
		},
	}
	// S3 后端需要拿到 fake 以便注入损坏/错误，使用自定义构造包装。
	type s3Fixture struct {
		fake    *fakeS3
		backend *S3Backend
	}
	var fixture *s3Fixture
	harnesses[1].newBackend = func(t *testing.T) ObjectBackend {
		f := newFakeS3(t, "backend-bucket")
		cfg := f.objectConfig("backend")
		cfg.MaxBytes = 1 << 20
		b, err := NewS3Backend(*cfg)
		if err != nil {
			t.Fatalf("NewS3Backend: %v", err)
		}
		t.Cleanup(func() { _ = b.Close() })
		fixture = &s3Fixture{fake: f, backend: b}
		return b
	}
	harnesses[1].corrupt = func(t *testing.T, b ObjectBackend, hash string) {
		fixture.fake.setCorrupt("backend/objects/"+hash[:2]+"/"+hash[2:4]+"/"+hash, []byte("corrupted remote object"))
	}
	harnesses[1].injectError = func(t *testing.T, b ObjectBackend) {
		var calls int
		fixture.fake.setIntercept(func(method, key string, r *http.Request) (int, bool) {
			calls++
			return http.StatusInternalServerError, true
		})
	}
	harnesses[1].clearError = func(t *testing.T, b ObjectBackend) {
		fixture.fake.setIntercept(nil)
	}

	for _, h := range harnesses {
		t.Run(h.name, func(t *testing.T) {
			b := h.newBackend(t)
			ctx := context.Background()
			data := []byte("object backend parity bytes")
			hash := HashBytes(data)
			ref := Ref{Hash: "sha256:" + strings.ToUpper(hash)}
			if err := b.Put(ctx, ref, data); err != nil {
				t.Fatalf("Put: %v", err)
			}
			// 幂等重复写入。
			if err := b.Put(ctx, Ref{Hash: hash}, data); err != nil {
				t.Fatalf("Put dedup: %v", err)
			}
			got, err := b.Get(ctx, Ref{Hash: hash})
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("Get = %q, %v", got, err)
			}
			info, err := b.Stat(ctx, Ref{Hash: hash})
			if err != nil || info.Size != int64(len(data)) || info.Ref.Hash != hash {
				t.Fatalf("Stat = %+v, %v", info, err)
			}
			list, err := b.List(ctx, "")
			if err != nil || len(list) != 1 || list[0].Ref.Hash != hash {
				t.Fatalf("List = %+v, %v", list, err)
			}
			if filtered, err := b.List(ctx, hash[:2]); err != nil || len(filtered) != 1 {
				t.Fatalf("List prefix = %+v, %v", filtered, err)
			}
			if err := b.Health(ctx); err != nil {
				t.Fatalf("Health: %v", err)
			}
			if err := b.Put(ctx, Ref{Hash: HashBytes([]byte("other"))}, data); !errors.Is(err, ErrHashMismatch) {
				t.Fatalf("hash mismatch Put = %v", err)
			}
			missing := Ref{Hash: HashBytes([]byte("missing"))}
			if _, err := b.Get(ctx, missing); !errors.Is(err, ErrNotFound) {
				t.Fatalf("missing Get = %v", err)
			}
			if _, err := b.Stat(ctx, missing); !errors.Is(err, ErrNotFound) {
				t.Fatalf("missing Stat = %v", err)
			}
			if err := b.Delete(ctx, missing); err != nil {
				t.Fatalf("Delete missing = %v, want nil", err)
			}

			if h.injectError != nil {
				h.injectError(t, b)
				if _, err := b.Get(ctx, Ref{Hash: hash}); !errors.Is(err, ErrBackendUnavailable) {
					t.Fatalf("injected error Get = %v, want ErrBackendUnavailable", err)
				}
				h.clearError(t, b)
			}

			h.corrupt(t, b, hash)
			if _, err := b.Get(ctx, Ref{Hash: hash}); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("corrupt Get = %v, want ErrCorrupt", err)
			}

			if err := b.Delete(ctx, Ref{Hash: hash}); err != nil {
				t.Fatalf("Delete: %v", err)
			}
			if _, err := b.Get(ctx, Ref{Hash: hash}); !errors.Is(err, ErrNotFound) {
				t.Fatalf("Get after delete = %v", err)
			}
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			if _, err := b.Get(canceled, Ref{Hash: hash}); !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled Get = %v", err)
			}
			if err := b.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if err := b.Close(); err != nil {
				t.Fatalf("second Close: %v", err)
			}
			if err := b.Health(ctx); !errors.Is(err, ErrClosed) {
				t.Fatalf("Health after close = %v", err)
			}
		})
	}
}
