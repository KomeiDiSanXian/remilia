package media

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newObjectLookupStore572(t *testing.T, f *fakeS3, prefix string, tweak func(*Config)) *ObjectStore {
	t.Helper()
	cache := newObjectTestCache(t, f, prefix, tweak)
	store, ok := cache.Store.(*ObjectStore)
	if !ok {
		t.Fatalf("Store type = %T, want *ObjectStore", cache.Store)
	}
	return store
}

// TestObjectStoreSharedLookupIndexLifecycle572 覆盖 #572：
// 共享 URL/来源键索引的条件删除、确定性改指向与元数据更新不误删其他存活 hash。
func TestObjectStoreSharedLookupIndexLifecycle572(t *testing.T) {
	ctx := context.Background()
	const (
		urlValue = "https://cdn.example/shared-572.png"
		keyValue = "in:shared-572"
		urlV     = "https://cdn.example/moved-572.png"
		keyV     = "in:moved-572"
	)
	dataA := []byte("shared-index-content-A-572")
	dataB := []byte("shared-index-content-B-572")
	metaShared := Meta{MIME: "image/png", Name: "shared.png", SourceURL: urlValue, SourceKey: keyValue}

	t.Run("delete unrelated hash keeps live index", func(t *testing.T) {
		f := newFakeS3(t, "media-bucket")
		store := newObjectLookupStore572(t, f, "shared572a", func(c *Config) { c.TTL = 0 })
		refA, err := store.Put(ctx, dataA, metaShared)
		if err != nil {
			t.Fatalf("Put A: %v", err)
		}
		refB, err := store.Put(ctx, dataB, metaShared)
		if err != nil {
			t.Fatalf("Put B: %v", err)
		}
		if refA.Hash == refB.Hash {
			t.Fatal("test requires distinct hashes")
		}
		if got, ok := store.LookupURL(ctx, urlValue); !ok || got.Hash != refB.Hash {
			t.Fatalf("LookupURL before delete = %+v/%v, want B", got, ok)
		}
		if got, ok := store.LookupKey(ctx, keyValue); !ok || got.Hash != refB.Hash {
			t.Fatalf("LookupKey before delete = %+v/%v, want B", got, ok)
		}
		if err := store.Delete(ctx, refA); err != nil {
			t.Fatalf("Delete A: %v", err)
		}
		if got, ok := store.LookupURL(ctx, urlValue); !ok || got.Hash != refB.Hash {
			t.Fatalf("LookupURL after Delete A = %+v/%v, want live B", got, ok)
		}
		if got, ok := store.LookupKey(ctx, keyValue); !ok || got.Hash != refB.Hash {
			t.Fatalf("LookupKey after Delete A = %+v/%v, want live B", got, ok)
		}
		if got, err := store.Get(ctx, refB); err != nil || string(got) != string(dataB) {
			t.Fatalf("Get B after Delete A = %q, %v", got, err)
		}
	})

	t.Run("delete index owner repoints to peer then cleans last", func(t *testing.T) {
		f := newFakeS3(t, "media-bucket")
		store := newObjectLookupStore572(t, f, "shared572b", func(c *Config) { c.TTL = 0 })
		refA, err := store.Put(ctx, dataA, metaShared)
		if err != nil {
			t.Fatalf("Put A: %v", err)
		}
		refB, err := store.Put(ctx, dataB, metaShared)
		if err != nil {
			t.Fatalf("Put B: %v", err)
		}
		// 索引最后指向 B（较新的 Put）。
		if err := store.Delete(ctx, refB); err != nil {
			t.Fatalf("Delete B: %v", err)
		}
		if got, ok := store.LookupURL(ctx, urlValue); !ok || got.Hash != refA.Hash {
			t.Fatalf("LookupURL after deleting index owner = %+v/%v, want A", got, ok)
		}
		if got, ok := store.LookupKey(ctx, keyValue); !ok || got.Hash != refA.Hash {
			t.Fatalf("LookupKey after deleting index owner = %+v/%v, want A", got, ok)
		}
		if err := store.Delete(ctx, refA); err != nil {
			t.Fatalf("Delete A: %v", err)
		}
		if got, ok := store.LookupURL(ctx, urlValue); ok {
			t.Fatalf("LookupURL after deleting last owner = %+v, want miss", got)
		}
		if got, ok := store.LookupKey(ctx, keyValue); ok {
			t.Fatalf("LookupKey after deleting last owner = %+v, want miss", got)
		}
		if hash, _, found, err := store.readLookupIndexHash(ctx, lookupIndexKey("url", urlValue)); err != nil || found {
			t.Fatalf("url index after last delete = hash %q found=%v err=%v, want absent", hash, found, err)
		}
		if hash, _, found, err := store.readLookupIndexHash(ctx, lookupIndexKey("source", keyValue)); err != nil || found {
			t.Fatalf("source index after last delete = hash %q found=%v err=%v, want absent", hash, found, err)
		}
	})

	t.Run("metadata update preserves peer and repoints old owner", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			putPeerFirst bool
		}{
			{name: "preserve peer index when peer owns old key", putPeerFirst: false},
			{name: "repoint to peer when updated hash owns old key", putPeerFirst: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newFakeS3(t, "media-bucket")
				store := newObjectLookupStore572(t, f, "shared572c", func(c *Config) { c.TTL = 0 })
				var refA, refB Ref
				var err error
				if tc.putPeerFirst {
					refB, err = store.Put(ctx, dataB, metaShared)
					if err != nil {
						t.Fatalf("Put B: %v", err)
					}
					refA, err = store.Put(ctx, dataA, metaShared)
					if err != nil {
						t.Fatalf("Put A: %v", err)
					}
				} else {
					refA, err = store.Put(ctx, dataA, metaShared)
					if err != nil {
						t.Fatalf("Put A: %v", err)
					}
					refB, err = store.Put(ctx, dataB, metaShared)
					if err != nil {
						t.Fatalf("Put B: %v", err)
					}
				}
				if _, err := store.Put(ctx, dataA, Meta{
					MIME: "image/png", Name: "moved.png", SourceURL: urlV, SourceKey: keyV,
				}); err != nil {
					t.Fatalf("Put A metadata update: %v", err)
				}
				if got, ok := store.LookupURL(ctx, urlValue); !ok || got.Hash != refB.Hash {
					t.Fatalf("LookupURL(old url) = %+v/%v, want peer B %s", got, ok, refB.Hash)
				}
				if got, ok := store.LookupKey(ctx, keyValue); !ok || got.Hash != refB.Hash {
					t.Fatalf("LookupKey(old key) = %+v/%v, want peer B %s", got, ok, refB.Hash)
				}
				if got, ok := store.LookupURL(ctx, urlV); !ok || got.Hash != refA.Hash {
					t.Fatalf("LookupURL(new url) = %+v/%v, want A %s", got, ok, refA.Hash)
				}
				if got, ok := store.LookupKey(ctx, keyV); !ok || got.Hash != refA.Hash {
					t.Fatalf("LookupKey(new key) = %+v/%v, want A %s", got, ok, refA.Hash)
				}
			})
		}
	})

	t.Run("repeated metadata updates and empty source fields", func(t *testing.T) {
		f := newFakeS3(t, "media-bucket")
		store := newObjectLookupStore572(t, f, "shared572d", func(c *Config) { c.TTL = 0 })
		plain, err := store.Put(ctx, []byte("no-source"), Meta{})
		if err != nil {
			t.Fatalf("Put plain: %v", err)
		}
		refA, err := store.Put(ctx, dataA, Meta{SourceURL: urlValue})
		if err != nil {
			t.Fatalf("Put A url only: %v", err)
		}
		refB, err := store.Put(ctx, dataB, Meta{SourceKey: keyValue})
		if err != nil {
			t.Fatalf("Put B key only: %v", err)
		}
		if err := store.Delete(ctx, refA); err != nil {
			t.Fatalf("Delete A: %v", err)
		}
		if _, ok := store.LookupURL(ctx, urlValue); ok {
			t.Fatal("URL lookup survived deleting only owner")
		}
		if got, ok := store.LookupKey(ctx, keyValue); !ok || got.Hash != refB.Hash {
			t.Fatalf("source key lookup affected by unrelated delete: %+v/%v", got, ok)
		}
		if _, err := store.Get(ctx, plain); err != nil {
			t.Fatalf("plain entry affected: %v", err)
		}
	})

	t.Run("GC expiry repoints to live peer and cleans orphan", func(t *testing.T) {
		f := newFakeS3(t, "media-bucket")
		base := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
		clock := base
		f.setNow(func() time.Time { return clock })
		store := newObjectLookupStore572(t, f, "gc572a", func(c *Config) {
			c.TTL = time.Hour
			c.Now = func() time.Time { return clock }
		})
		refB, err := store.Put(ctx, dataB, metaShared)
		if err != nil {
			t.Fatalf("Put B: %v", err)
		}
		clock = base.Add(10 * time.Minute)
		refA, err := store.Put(ctx, dataA, metaShared)
		if err != nil {
			t.Fatalf("Put A: %v", err)
		}
		clock = base.Add(20 * time.Minute)
		// 重新 Put B 保持 Created=base，但把索引覆盖为 B。
		if _, err := store.Put(ctx, dataB, metaShared); err != nil {
			t.Fatalf("re-Put B: %v", err)
		}
		if got, ok := store.LookupURL(ctx, urlValue); !ok || got.Hash != refB.Hash {
			t.Fatalf("index before GC = %+v/%v, want B", got, ok)
		}
		clock = base.Add(time.Hour + time.Minute)
		result, err := store.GC(ctx, clock)
		if err != nil {
			t.Fatalf("GC: %v", err)
		}
		if result.Expired != 1 || result.Orphans < 2 {
			t.Fatalf("GC result = %+v, want B expired and two indexes repointed", result)
		}
		if _, err := store.Get(ctx, refB); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expired B still readable: %v", err)
		}
		if got, ok := store.LookupURL(ctx, urlValue); !ok || got.Hash != refA.Hash {
			t.Fatalf("LookupURL after GC = %+v/%v, want live A", got, ok)
		}
		if got, ok := store.LookupKey(ctx, keyValue); !ok || got.Hash != refA.Hash {
			t.Fatalf("LookupKey after GC = %+v/%v, want live A", got, ok)
		}
		if got, err := store.Get(ctx, refA); err != nil || string(got) != string(dataA) {
			t.Fatalf("Get A after GC = %q, %v", got, err)
		}
		second, err := store.GC(ctx, clock)
		if err != nil || second.Removed != 0 || second.Orphans != 0 {
			t.Fatalf("second GC = %+v, %v; want idempotent", second, err)
		}
		if err := store.Delete(ctx, refA); err != nil {
			t.Fatalf("Delete A: %v", err)
		}
		if _, ok := store.LookupURL(ctx, urlValue); ok {
			t.Fatal("LookupURL survived last owner delete")
		}
		if _, ok := store.LookupKey(ctx, keyValue); ok {
			t.Fatal("LookupKey survived last owner delete")
		}
	})
}

// TestObjectStoreSharedLookupIndexConcurrency572 覆盖共享键上的并发 Put/Delete/GC：
// 条件删除 412 重试、同 hash 重建恢复索引、阻塞 Put 与 Delete 交错不留下悬空索引。
func TestObjectStoreSharedLookupIndexConcurrency572(t *testing.T) {
	ctx := context.Background()
	const (
		urlValue = "https://cdn.example/concurrent-572.png"
		keyValue = "in:concurrent-572"
	)
	dataA := []byte("concurrent-shared-A-572")
	dataB := []byte("concurrent-shared-B-572")
	metaShared := Meta{MIME: "image/png", Name: "c.png", SourceURL: urlValue, SourceKey: keyValue}

	t.Run("delete precondition conflict leaves live peer index", func(t *testing.T) {
		f := newFakeS3(t, "media-bucket")
		store := newObjectLookupStore572(t, f, "race572a", func(c *Config) { c.TTL = 0 })
		refA, err := store.Put(ctx, dataA, metaShared)
		if err != nil {
			t.Fatalf("Put A: %v", err)
		}
		refB := Ref{Hash: HashBytes(dataB)}
		fullLookupURL := normalizeObjectPrefix("race572a") + lookupIndexKey("url", urlValue)
		var fired atomic.Bool
		putErrCh := make(chan error, 1)
		f.setBeforeDelete(func(key string) {
			if key != fullLookupURL || !fired.CompareAndSwap(false, true) {
				return
			}
			_, putErr := store.Put(ctx, dataB, metaShared)
			putErrCh <- putErr
		})
		if err := store.Delete(ctx, refA); err != nil {
			t.Fatalf("Delete A: %v", err)
		}
		f.setBeforeDelete(nil)
		if !fired.Load() {
			t.Fatal("lookup index delete hook did not fire")
		}
		if err := <-putErrCh; err != nil {
			t.Fatalf("concurrent Put B: %v", err)
		}
		if got, ok := store.LookupURL(ctx, urlValue); !ok || got.Hash != refB.Hash {
			t.Fatalf("LookupURL after precondition conflict = %+v/%v, want B", got, ok)
		}
		if got, ok := store.LookupKey(ctx, keyValue); !ok || got.Hash != refB.Hash {
			t.Fatalf("LookupKey after precondition conflict = %+v/%v, want B", got, ok)
		}
	})

	t.Run("delete racing same hash recreate preserves live index", func(t *testing.T) {
		f := newFakeS3(t, "media-bucket")
		store := newObjectLookupStore572(t, f, "race572b", func(c *Config) { c.TTL = 0 })
		refA, err := store.Put(ctx, dataA, metaShared)
		if err != nil {
			t.Fatalf("Put A: %v", err)
		}
		fullLookupURL := normalizeObjectPrefix("race572b") + lookupIndexKey("url", urlValue)
		var fired atomic.Bool
		putErrCh := make(chan error, 1)
		f.setBeforeDelete(func(key string) {
			if key != fullLookupURL || !fired.CompareAndSwap(false, true) {
				return
			}
			_, putErr := store.Put(ctx, dataA, metaShared)
			putErrCh <- putErr
		})
		if err := store.Delete(ctx, refA); err != nil {
			t.Fatalf("Delete A: %v", err)
		}
		f.setBeforeDelete(nil)
		if !fired.Load() {
			t.Fatal("lookup index delete hook did not fire")
		}
		if err := <-putErrCh; err != nil {
			t.Fatalf("concurrent Put A: %v", err)
		}
		if got, ok := store.LookupURL(ctx, urlValue); !ok || got.Hash != refA.Hash {
			t.Fatalf("LookupURL after same-hash recreate = %+v/%v, want A", got, ok)
		}
		if got, ok := store.LookupKey(ctx, keyValue); !ok || got.Hash != refA.Hash {
			t.Fatalf("LookupKey after same-hash recreate = %+v/%v, want A", got, ok)
		}
		if got, err := store.Get(ctx, refA); err != nil || string(got) != string(dataA) {
			t.Fatalf("Get A after same-hash recreate = %q, %v", got, err)
		}
	})

	t.Run("blocked put racing delete leaves no dangling index", func(t *testing.T) {
		f := newFakeS3(t, "media-bucket")
		store := newObjectLookupStore572(t, f, "race572c", func(c *Config) { c.TTL = 0 })
		refA := Ref{Hash: HashBytes(dataA)}
		fullLookupURL := normalizeObjectPrefix("race572c") + lookupIndexKey("url", urlValue)
		blocked := make(chan struct{})
		release := make(chan struct{})
		var paused atomic.Bool
		f.setBeforeStorePut(func(key string) int {
			if key == fullLookupURL && paused.CompareAndSwap(false, true) {
				close(blocked)
				<-release
			}
			return 0
		})
		putResult := make(chan error, 1)
		go func() {
			_, putErr := store.Put(ctx, dataA, metaShared)
			putResult <- putErr
		}()
		select {
		case <-blocked:
		case <-time.After(5 * time.Second):
			t.Fatal("Put did not reach lookup index write (deadlock guard)")
		}
		if err := store.Delete(ctx, refA); err != nil {
			t.Fatalf("Delete while Put blocked: %v", err)
		}
		close(release)
		select {
		case err := <-putResult:
			if err != nil {
				t.Fatalf("blocked Put: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Put did not finish (deadlock guard)")
		}
		f.setBeforeStorePut(nil)
		if got, ok := store.LookupURL(ctx, urlValue); ok {
			t.Fatalf("dangling URL index after Put/Delete race: %+v", got)
		}
		if got, ok := store.LookupKey(ctx, keyValue); ok {
			t.Fatalf("dangling source index after Put/Delete race: %+v", got)
		}
		if hash, _, found, err := store.readLookupIndexHash(ctx, lookupIndexKey("url", urlValue)); err != nil || found {
			t.Fatalf("raw url index after race = hash %q found=%v err=%v, want absent", hash, found, err)
		}
	})

	t.Run("GC delete racing same hash recreate preserves live index", func(t *testing.T) {
		f := newFakeS3(t, "media-bucket")
		base := time.Date(2026, 12, 19, 2, 0, 0, 0, time.UTC)
		clock := base
		f.setNow(func() time.Time { return clock })
		store := newObjectLookupStore572(t, f, "race572d", func(c *Config) {
			c.TTL = time.Hour
			c.Now = func() time.Time { return clock }
		})
		refA, err := store.Put(ctx, dataA, metaShared)
		if err != nil {
			t.Fatalf("Put A: %v", err)
		}
		clock = base.Add(2 * time.Hour)
		fullLookupURL := normalizeObjectPrefix("race572d") + lookupIndexKey("url", urlValue)
		var fired atomic.Bool
		putErrCh := make(chan error, 1)
		f.setBeforeDelete(func(key string) {
			if key != fullLookupURL || !fired.CompareAndSwap(false, true) {
				return
			}
			_, putErr := store.Put(ctx, dataA, metaShared)
			putErrCh <- putErr
		})
		if _, err := store.GC(ctx, clock); err != nil {
			t.Fatalf("GC: %v", err)
		}
		f.setBeforeDelete(nil)
		if !fired.Load() {
			t.Fatal("GC lookup index delete hook did not fire")
		}
		if err := <-putErrCh; err != nil {
			t.Fatalf("concurrent Put A during GC: %v", err)
		}
		if got, ok := store.LookupURL(ctx, urlValue); !ok || got.Hash != refA.Hash {
			t.Fatalf("LookupURL after GC recreate race = %+v/%v, want A", got, ok)
		}
		if got, ok := store.LookupKey(ctx, keyValue); !ok || got.Hash != refA.Hash {
			t.Fatalf("LookupKey after GC recreate race = %+v/%v, want A", got, ok)
		}
		if got, err := store.Get(ctx, refA); err != nil || string(got) != string(dataA) {
			t.Fatalf("Get A after GC recreate race = %q, %v", got, err)
		}
	})

	t.Run("concurrent puts and deletes converge to live matching index", func(t *testing.T) {
		f := newFakeS3(t, "media-bucket")
		store := newObjectLookupStore572(t, f, "race572e", func(c *Config) { c.TTL = 0 })
		refA, err := store.Put(ctx, dataA, metaShared)
		if err != nil {
			t.Fatalf("Put A: %v", err)
		}
		refB, err := store.Put(ctx, dataB, metaShared)
		if err != nil {
			t.Fatalf("Put B: %v", err)
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		errs := make(chan error, 3)
		wg.Add(3)
		go func() {
			defer wg.Done()
			<-start
			errs <- store.Delete(ctx, refA)
		}()
		go func() {
			defer wg.Done()
			<-start
			errs <- store.Delete(ctx, refB)
		}()
		go func() {
			defer wg.Done()
			<-start
			_, putErr := store.Put(ctx, dataA, metaShared)
			errs <- putErr
		}()
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil && !errors.Is(err, ErrNotFound) {
				t.Fatalf("concurrent operation: %v", err)
			}
		}
		// 最终记录可能只剩 A（Put A 重建）或都不存在；索引必须指向存活对象或为空。
		got, ok := store.LookupURL(ctx, urlValue)
		if ok {
			if _, err := store.Get(ctx, got); err != nil {
				t.Fatalf("URL index points to non-live object %+v: %v", got, err)
			}
		}
		if gotKey, okKey := store.LookupKey(ctx, keyValue); okKey {
			if gotKey.Hash != got.Hash && ok {
				t.Fatalf("URL/key indexes diverge: %+v vs %+v", got, gotKey)
			}
			if _, err := store.Get(ctx, gotKey); err != nil {
				t.Fatalf("source index points to non-live object %+v: %v", gotKey, err)
			}
			if gotKey.Hash != refA.Hash {
				t.Fatalf("source index = %+v, want only possible live hash %s", gotKey, refA.Hash)
			}
		}
	})
}

// TestStoreSharedLookupKeysParity572 验证 local 与 object-s3 在共享 URL/来源键的
// Put/Delete/元数据更新语义上保持一致（#572）。
func TestStoreSharedLookupKeysParity572(t *testing.T) {
	const (
		urlValue = "https://cdn.example/parity-572.png"
		keyValue = "in:parity-572"
		urlV     = "https://cdn.example/parity-moved-572.png"
		keyV     = "in:parity-moved-572"
	)
	dataA := []byte("parity-shared-A-572")
	dataB := []byte("parity-shared-B-572")
	metaShared := Meta{MIME: "image/png", Name: "p.png", SourceURL: urlValue, SourceKey: keyValue}
	for _, factory := range []struct {
		name string
		new  func(*testing.T) storeParityHarness
	}{
		{"local", localStoreParityHarness},
		{"object-s3", objectStoreParityHarness},
	} {
		t.Run(factory.name, func(t *testing.T) {
			probe := factory.new(t)
			base := time.Date(2026, 12, 19, 6, 0, 0, 0, time.UTC)
			now := base
			store, err := probe.open(Config{TTL: 0, Now: func() time.Time { return now }})
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer closeStore(t, store)
			ctx := context.Background()
			lookupURL := func(t *testing.T, rawURL string) (Ref, bool) {
				t.Helper()
				finder, ok := store.(interface {
					LookupURL(context.Context, string) (Ref, bool)
				})
				if !ok {
					t.Fatal("store missing LookupURL")
				}
				return finder.LookupURL(ctx, rawURL)
			}
			lookupKey := func(t *testing.T, key string) (Ref, bool) {
				t.Helper()
				finder, ok := store.(interface {
					LookupKey(context.Context, string) (Ref, bool)
				})
				if !ok {
					t.Fatal("store missing LookupKey")
				}
				return finder.LookupKey(ctx, key)
			}
			refA, err := store.Put(ctx, dataA, metaShared)
			if err != nil {
				t.Fatalf("Put A: %v", err)
			}
			now = now.Add(time.Second)
			refB, err := store.Put(ctx, dataB, metaShared)
			if err != nil {
				t.Fatalf("Put B: %v", err)
			}
			// 两个 hash 共享同一 URL/来源键时，local 以条目遍历返回任一存活匹配项，
			// object 索引指向较新的 B；两者都必须是当前存活的匹配对象。
			if got, ok := lookupURL(t, urlValue); !ok || (got.Hash != refA.Hash && got.Hash != refB.Hash) {
				t.Fatalf("LookupURL initial = %+v/%v, want live A or B", got, ok)
			}
			if err := store.Delete(ctx, refA); err != nil {
				t.Fatalf("Delete A: %v", err)
			}
			if got, ok := lookupURL(t, urlValue); !ok || got.Hash != refB.Hash {
				t.Fatalf("LookupURL after Delete A = %+v/%v, want B", got, ok)
			}
			if got, ok := lookupKey(t, keyValue); !ok || got.Hash != refB.Hash {
				t.Fatalf("LookupKey after Delete A = %+v/%v, want B", got, ok)
			}
			now = now.Add(time.Second)
			if _, err := store.Put(ctx, dataA, Meta{
				MIME: "image/png", Name: "moved.png", SourceURL: urlV, SourceKey: keyV,
			}); err != nil {
				t.Fatalf("re-Put A metadata: %v", err)
			}
			if got, ok := lookupURL(t, urlValue); !ok || got.Hash != refB.Hash {
				t.Fatalf("LookupURL old after update = %+v/%v, want B", got, ok)
			}
			if got, ok := lookupKey(t, keyValue); !ok || got.Hash != refB.Hash {
				t.Fatalf("LookupKey old after update = %+v/%v, want B", got, ok)
			}
			if got, ok := lookupURL(t, urlV); !ok || got.Hash != refA.Hash {
				t.Fatalf("LookupURL new after update = %+v/%v, want A", got, ok)
			}
			if got, ok := lookupKey(t, keyV); !ok || got.Hash != refA.Hash {
				t.Fatalf("LookupKey new after update = %+v/%v, want A", got, ok)
			}
			if err := store.Delete(ctx, refB); err != nil {
				t.Fatalf("Delete B: %v", err)
			}
			if _, ok := lookupURL(t, urlValue); ok {
				t.Fatal("LookupURL old survived deleting last owner")
			}
			if _, ok := lookupKey(t, keyValue); ok {
				t.Fatal("LookupKey old survived deleting last owner")
			}
			if err := store.Delete(ctx, refA); err != nil {
				t.Fatalf("Delete A final: %v", err)
			}
			if _, ok := lookupURL(t, urlV); ok {
				t.Fatal("LookupURL moved survived deleting last owner")
			}
			if _, ok := lookupKey(t, keyV); ok {
				t.Fatal("LookupKey moved survived deleting last owner")
			}
		})
	}
}
