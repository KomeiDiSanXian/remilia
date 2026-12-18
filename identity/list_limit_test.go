package identity

import (
	"context"
	"fmt"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// TestGraphListLimitAppliedAfterFiltering 覆盖 #401：limit 必须在忽略损坏
// 记录和其他租户记录之后应用，排序靠前的坏记录不能让合法用户返回不足。
func TestGraphListLimitAppliedAfterFiltering(t *testing.T) {
	ctx := context.Background()
	base := state.NewMemory()
	g := NewStoreGraph(base, "t")
	const scopedNamespace = tenantScopePrefix + "t/" + namespace

	// 以排序最靠前的 key 放入损坏记录与跨租户记录，随后创建两个合法用户。
	if err := base.Put(ctx, scopedNamespace, userKey("000-corrupt"), []byte("{bad-json")); err != nil {
		t.Fatalf("seed corrupt user: %v", err)
	}
	if err := base.Put(ctx, scopedNamespace, userKey("001-foreign"), []byte(`{"id":"001-foreign","tenant":"other","links":[]}`)); err != nil {
		t.Fatalf("seed foreign user: %v", err)
	}
	mustLink(t, g, "t", "", testLink("qq", "10001", "first"))
	mustLink(t, g, "t", "", testLink("qq", "10001", "second"))

	limited, err := g.List(ctx, "t", 1)
	if err != nil {
		t.Fatalf("List(limit=1): %v", err)
	}
	if len(limited) != 1 {
		t.Fatalf("List(limit=1) returned %d users (%+v), want 1 after filtering corrupt/foreign", len(limited), limited)
	}
	all, err := g.List(ctx, "t", 0)
	if err != nil {
		t.Fatalf("List(all): %v", err)
	}
	if len(all) < 2 {
		t.Fatalf("List(all) = %d users, want >=2", len(all))
	}
	for i := 1; i < len(all); i++ {
		if all[i-1].ID > all[i].ID {
			t.Fatalf("List not sorted by ID: %v", []string{all[i-1].ID, all[i].ID})
		}
	}
	if limited[0].ID != all[0].ID {
		t.Fatalf("List(limit=1) = %q, want smallest valid id %q", limited[0].ID, all[0].ID)
	}
	limitedTwo, err := g.List(ctx, "t", 2)
	if err != nil || len(limitedTwo) != 2 || limitedTwo[0].ID != all[0].ID || limitedTwo[1].ID != all[1].ID {
		t.Fatalf("List(limit=2) = %+v err=%v, want first two %q/%q", limitedTwo, err, all[0].ID, all[1].ID)
	}
}

func TestGraphListLimitLargerThanValidCountAndInvalidTenant(t *testing.T) {
	ctx := context.Background()
	base := state.NewMemory()
	g := NewStoreGraph(base, "t")
	const scopedNamespace = tenantScopePrefix + "t/" + namespace
	for i := range 3 {
		if err := base.Put(ctx, scopedNamespace, userKey(fmt.Sprintf("000-corrupt-%d", i)), []byte("{bad")); err != nil {
			t.Fatalf("seed corrupt: %v", err)
		}
	}
	mustLink(t, g, "t", "", testLink("qq", "10001", "only"))
	users, err := g.List(ctx, "t", 10)
	if err != nil || len(users) != 1 {
		t.Fatalf("List(limit=10) = (%+v, %v), want 1 valid", users, err)
	}
	if _, err := g.List(ctx, "other", 1); err == nil {
		t.Fatal("List with mismatched tenant should fail")
	}
}
