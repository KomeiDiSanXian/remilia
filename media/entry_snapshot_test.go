package media

import (
	"context"
	"sort"
	"testing"
)

func TestEntrySnapshotReturnsSortedCopies(t *testing.T) {
	store := newTestStore(t, Config{})
	ctx := context.Background()
	for _, data := range [][]byte{[]byte("alpha"), []byte("beta"), []byte("gamma")} {
		if _, err := store.Put(ctx, data, Meta{MIME: "text/plain"}); err != nil {
			t.Fatalf("Put: %v", err)
		}
	}
	snapshot := store.EntrySnapshot()
	if len(snapshot) != 3 {
		t.Fatalf("snapshot entries = %d, want 3", len(snapshot))
	}
	if !sort.SliceIsSorted(snapshot, func(i, j int) bool { return snapshot[i].Hash < snapshot[j].Hash }) {
		t.Fatalf("snapshot not sorted by hash: %+v", snapshot)
	}
	// 返回副本：修改快照不得影响 store。
	snapshot[0].Name = "mutated"
	again := store.EntrySnapshot()
	for _, entry := range again {
		if entry.Name == "mutated" {
			t.Fatal("EntrySnapshot returned shared mutable state")
		}
	}
	// Cache 包装委托到 Store（nil 安全）。
	var nilCache *Cache
	if got := nilCache.EntrySnapshot(); got != nil {
		t.Fatalf("nil cache snapshot = %+v", got)
	}
	cache := &Cache{Store: store}
	if got := cache.EntrySnapshot(); len(got) != 3 {
		t.Fatalf("cache snapshot entries = %d", len(got))
	}
}
