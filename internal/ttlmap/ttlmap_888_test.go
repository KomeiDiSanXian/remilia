package ttlmap

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

// 回归 #888：容量已满时更新已存在的 key 不得淘汰其它条目。
func TestCachePutExistingKeyAtCapacityDoesNotEvictOthers888(t *testing.T) {
	now := time.Unix(1700000000, 0)
	c := New(time.Minute, 3, func() time.Time { return now })
	c.Put("a", "va")
	now = now.Add(10 * time.Second)
	c.Put("b", "vb")
	now = now.Add(10 * time.Second)
	c.Put("c", "vc")
	now = now.Add(10 * time.Second)

	// 更新已存在的 b（a 最早到期）：不得淘汰 a，b 值刷新。
	c.Put("b", "vb2")
	if got := c.Len(); got != 3 {
		t.Fatalf("Len after updating existing key at capacity = %d, want 3", got)
	}
	for key, want := range map[string]string{"a": "va", "b": "vb2", "c": "vc"} {
		if got := c.Get(key); got != want {
			t.Fatalf("Get(%s) = %q, want %q", key, got, want)
		}
	}

	// 容量仍满时写入新 key 才淘汰最早到期项（a），其它条目保持不变。
	now = now.Add(10 * time.Second)
	c.Put("d", "vd")
	if got := c.Len(); got != 3 {
		t.Fatalf("Len after new key at capacity = %d, want 3", got)
	}
	if got := c.Get("a"); got != "" {
		t.Fatalf("Get(a) after new key at capacity = %q, want empty (evicted)", got)
	}
	for key, want := range map[string]string{"b": "vb2", "c": "vc", "d": "vd"} {
		if got := c.Get(key); got != want {
			t.Fatalf("Get(%s) = %q, want %q", key, got, want)
		}
	}
}

// 回归 #888：更新已存在 key 必须刷新 TTL，且过期 key 在容量满时被更新不会
// 影响未过期条目。
func TestCachePutExistingKeyRefreshesExpiryAndKeepsLiveEntry888(t *testing.T) {
	now := time.Unix(1700000000, 0)
	c := New(time.Minute, 2, func() time.Time { return now })
	c.Put("k", "v1")
	now = now.Add(40 * time.Second)
	c.Put("k", "v2") // 过期时间刷新到 now+60s
	now = now.Add(30 * time.Second)
	if got := c.Get("k"); got != "v2" {
		t.Fatalf("Get(k) after refresh = %q, want v2", got)
	}
	now = now.Add(31 * time.Second)
	if got := c.Get("k"); got != "" {
		t.Fatalf("Get(k) after refreshed expiry = %q, want empty", got)
	}

	// 满容缓存里有一个已过期 key 和一个未过期 key，更新过期 key 不得淘汰 live。
	now = time.Unix(1700000000, 0)
	c2 := New(10*time.Second, 2, func() time.Time { return now })
	c2.Put("stale", "old")
	now = now.Add(5 * time.Second)
	c2.Put("live", "keep")
	now = now.Add(6 * time.Second) // stale 过期，live 仍有效
	c2.Put("stale", "new")
	if got := c2.Get("live"); got != "keep" {
		t.Fatalf("Get(live) after refreshing expired key at capacity = %q, want keep", got)
	}
	if got := c2.Get("stale"); got != "new" {
		t.Fatalf("Get(stale) = %q, want new", got)
	}
	if got := c2.Len(); got != 2 {
		t.Fatalf("Len = %d, want 2", got)
	}
}

// 回归 #888：并发更新满容缓存中已有的不同 key 不丢失条目且 race clean。
func TestCacheConcurrentPutExistingKeysAtCapacity888(t *testing.T) {
	fixed := time.Unix(1700000000, 0)
	c := New(time.Minute, 4, func() time.Time { return fixed })
	keys := []string{"a", "b", "c", "d"}
	for _, key := range keys {
		c.Put(key, key+"-0")
	}

	const iterations = 50
	start := make(chan struct{})
	errs := make(chan error, len(keys)*2)
	var wg sync.WaitGroup
	for _, key := range keys {
		wg.Go(func() {
			<-start
			for i := range iterations {
				c.Put(key, fmt.Sprintf("%s-%d", key, i+1))
			}
			errs <- nil
		})
		wg.Go(func() {
			<-start
			for range iterations {
				if got := c.Get(key); got == "" {
					errs <- fmt.Errorf("existing key %s disappeared at capacity", key)
					return
				}
			}
			errs <- nil
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := c.Len(); got != len(keys) {
		t.Fatalf("Len = %d, want %d", got, len(keys))
	}
	for _, key := range keys {
		want := fmt.Sprintf("%s-%d", key, iterations)
		if got := c.Get(key); got != want {
			t.Fatalf("Get(%s) = %q, want %q", key, got, want)
		}
	}
}
