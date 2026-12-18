package identity

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

func testLink(platform, account, uid string) Link {
	return Link{Platform: platform, Account: account, UID: uid, LinkedBy: "tester"}
}

func mustLink(t *testing.T, g Graph, tenant, userID string, link Link) User {
	t.Helper()
	user, err := g.Link(context.Background(), tenant, userID, link)
	if err != nil {
		t.Fatalf("Link(%s): %v", link.Key(), err)
	}
	return user
}

func TestGraphLinkResolveUnlink(t *testing.T) {
	ctx := context.Background()
	g := NewStoreGraph(state.NewMemory(), "t")
	qq := testLink("qq", "10001", "111")
	tg := testLink("telegram", "bot", "222")

	user := mustLink(t, g, "t", "", qq)
	if !IsUserID(user.ID) {
		t.Fatalf("user id = %q, want %s prefix", user.ID, UserIDPrefix)
	}
	if len(user.Links) != 1 || !user.Links[0].SameIdentity(qq) {
		t.Fatalf("links = %+v", user.Links)
	}
	resolved, ok, err := g.Resolve(ctx, "t", qq.Platform, qq.Account, qq.UID)
	if err != nil || !ok || resolved.ID != user.ID {
		t.Fatalf("Resolve = (%+v, %v, %v)", resolved, ok, err)
	}

	user = mustLink(t, g, "t", user.ID, tg)
	if len(user.Links) != 2 {
		t.Fatalf("links after second Link = %+v", user.Links)
	}
	// 同一平台身份重复关联是幂等的。
	user = mustLink(t, g, "t", user.ID, qq)
	if len(user.Links) != 2 {
		t.Fatalf("idempotent Link changed links = %+v", user.Links)
	}
	if list, err := g.List(ctx, "t", 0); err != nil || len(list) != 1 {
		t.Fatalf("List = (%+v, %v)", list, err)
	}

	user, err = g.Unlink(ctx, "t", user.ID, tg)
	if err != nil || len(user.Links) != 1 {
		t.Fatalf("Unlink = (%+v, %v)", user, err)
	}
	if _, ok, err := g.Resolve(ctx, "t", tg.Platform, tg.Account, tg.UID); err != nil || ok {
		t.Fatalf("unlinked link still resolves: ok=%v err=%v", ok, err)
	}
	if _, err := g.Unlink(ctx, "t", user.ID, tg); !errors.Is(err, ErrLinkNotFound) {
		t.Fatalf("second Unlink err = %v, want ErrLinkNotFound", err)
	}
	if got, ok, err := g.Get(ctx, "t", user.ID); err != nil || !ok || len(got.Links) != 1 {
		t.Fatalf("Get after unlink = (%+v, %v, %v)", got, ok, err)
	}
}

func TestGraphTenantIsolation(t *testing.T) {
	ctx := context.Background()
	hub := NewHub(state.NewMemory())
	ga, gb := hub.Graph("tenant-a"), hub.Graph("tenant-b")
	shared := testLink("qq", "10001", "111")

	userA := mustLink(t, ga, "tenant-a", "", shared)
	userB := mustLink(t, gb, "tenant-b", "", shared)
	if userA.ID == userB.ID {
		t.Fatal("same platform identity must not resolve across tenants")
	}
	if list, err := ga.List(ctx, "tenant-a", 0); err != nil || len(list) != 1 || list[0].ID != userA.ID {
		t.Fatalf("tenant-a List = (%+v, %v)", list, err)
	}
	if _, _, err := ga.Resolve(ctx, "tenant-b", shared.Platform, shared.Account, shared.UID); !errors.Is(err, ErrTenantMismatch) {
		t.Fatalf("cross-tenant Resolve err = %v, want ErrTenantMismatch", err)
	}
	if _, ok, err := ga.Get(ctx, "tenant-a", userB.ID); err != nil || ok {
		t.Fatalf("tenant-a graph returned tenant-b user: ok=%v err=%v", ok, err)
	}

	accountA := AccountRef{Tenant: "tenant-a", Platform: "qq", Account: "10001"}
	accountB := AccountRef{Tenant: "tenant-b", Platform: "qq", Account: "10001"}
	if got, ok := hub.ResolveUser(ctx, accountA, "111"); !ok || got != userA.ID {
		t.Fatalf("ResolveUser tenant-a = (%q, %v)", got, ok)
	}
	if got, ok := hub.ResolveUser(ctx, accountB, "111"); !ok || got != userB.ID {
		t.Fatalf("ResolveUser tenant-b = (%q, %v)", got, ok)
	}
	if _, ok := hub.ResolveUser(ctx, accountA, "missing"); ok {
		t.Fatal("unknown uid resolved")
	}
	if _, ok := hub.ResolveUser(ctx, AccountRef{}, "111"); ok {
		t.Fatal("invalid account resolved")
	}
	if _, ok := Disabled().ResolveUser(ctx, accountA, "111"); ok {
		t.Fatal("disabled manager resolved a user")
	}
	if _, err := Disabled().Graph("t").Link(ctx, "t", "", shared); !errors.Is(err, ErrDisabled) {
		t.Fatalf("disabled Link err = %v", err)
	}
}

func TestGraphLinkConflict(t *testing.T) {
	ctx := context.Background()
	g := NewStoreGraph(state.NewMemory(), "t")
	shared := testLink("qq", "10001", "111")
	first := mustLink(t, g, "t", "", shared)
	second := mustLink(t, g, "t", "", testLink("telegram", "bot", "222"))

	if _, err := g.Link(ctx, "t", second.ID, shared); !errors.Is(err, ErrLinkConflict) {
		t.Fatalf("conflicting Link err = %v, want ErrLinkConflict", err)
	}
	if _, err := g.Link(ctx, "t", "", shared); !errors.Is(err, ErrLinkConflict) {
		t.Fatalf("create with existing link err = %v, want ErrLinkConflict", err)
	}
	// 冲突不得改变任一主体：没有静默合并。
	gotFirst, _, err := g.Get(ctx, "t", first.ID)
	if err != nil || len(gotFirst.Links) != 1 {
		t.Fatalf("first user after conflict = (%+v, %v)", gotFirst, err)
	}
	gotSecond, _, err := g.Get(ctx, "t", second.ID)
	if err != nil || len(gotSecond.Links) != 1 || gotSecond.Links[0].SameIdentity(shared) {
		t.Fatalf("second user after conflict = (%+v, %v)", gotSecond, err)
	}
}

func TestGraphConcurrentLink(t *testing.T) {
	ctx := context.Background()
	g := NewStoreGraph(state.NewMemory(), "t")
	user := mustLink(t, g, "t", "", testLink("qq", "10001", "seed"))

	const workers = 32
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			link := testLink("telegram", fmt.Sprintf("bot-%d", i), fmt.Sprintf("uid-%d", i))
			if _, err := g.Link(ctx, "t", user.ID, link); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Link: %v", err)
	}
	got, ok, err := g.Get(ctx, "t", user.ID)
	if err != nil || !ok {
		t.Fatalf("Get = (%+v, %v, %v)", got, ok, err)
	}
	if len(got.Links) != workers+1 {
		t.Fatalf("links = %d, want %d", len(got.Links), workers+1)
	}
	for i := range workers {
		link := testLink("telegram", fmt.Sprintf("bot-%d", i), fmt.Sprintf("uid-%d", i))
		resolved, ok, err := g.Resolve(ctx, "t", link.Platform, link.Account, link.UID)
		if err != nil || !ok || resolved.ID != user.ID {
			t.Fatalf("Resolve(worker %d) = (%+v, %v, %v)", i, resolved, ok, err)
		}
	}
}

func TestGraphConcurrentContestedLink(t *testing.T) {
	ctx := context.Background()
	g := NewStoreGraph(state.NewMemory(), "t")
	const workers = 8
	targets := make([]User, workers)
	for i := range workers {
		targets[i] = mustLink(t, g, "t", "", testLink("telegram", fmt.Sprintf("bot-%d", i), "owner"))
	}
	contested := testLink("qq", "10001", "111")

	var wg sync.WaitGroup
	results := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := g.Link(ctx, "t", targets[i].ID, contested)
			results <- err
		}(i)
	}
	wg.Wait()
	close(results)

	successes := 0
	for err := range results {
		switch {
		case err == nil:
			successes++
		case errors.Is(err, ErrLinkConflict):
		default:
			t.Fatalf("unexpected err: %v", err)
		}
	}
	if successes != 1 {
		t.Fatalf("successful links = %d, want exactly 1", successes)
	}
	resolved, ok, err := g.Resolve(ctx, "t", contested.Platform, contested.Account, contested.UID)
	if err != nil || !ok {
		t.Fatalf("contested Resolve = (%+v, %v, %v)", resolved, ok, err)
	}
	owned := 0
	for _, target := range targets {
		got, _, err := g.Get(ctx, "t", target.ID)
		if err != nil {
			t.Fatalf("Get(%s): %v", target.ID, err)
		}
		for _, link := range got.Links {
			if link.SameIdentity(contested) {
				owned++
			}
		}
	}
	if owned != 1 || resolved.ID != ownerOf(t, g, targets, contested) {
		t.Fatalf("contested link owned %d times, resolved=%s", owned, resolved.ID)
	}
}

func ownerOf(t *testing.T, g Graph, targets []User, link Link) string {
	t.Helper()
	for _, target := range targets {
		user, _, err := g.Get(context.Background(), "t", target.ID)
		if err != nil {
			t.Fatalf("Get(%s): %v", target.ID, err)
		}
		if hasLink(user.Links, link) {
			return user.ID
		}
	}
	return ""
}

func TestGraphPersistenceAcrossReopen(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "identity")
	first, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore.Open first: %v", err)
	}
	user := mustLink(t, NewHub(first).Graph("t"), "t", "", testLink("qq", "10001", "111"))

	// filestore 无长驻句柄/Close；重新打开同一目录验证持久化恢复。
	second, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore.Open second: %v", err)
	}
	hub := NewHub(second)
	resolved, ok, err := hub.Graph("t").Resolve(ctx, "t", "qq", "10001", "111")
	if err != nil || !ok || resolved.ID != user.ID {
		t.Fatalf("Resolve after reopen = (%+v, %v, %v)", resolved, ok, err)
	}
	if got, ok := hub.ResolveUser(ctx, AccountRef{Tenant: "t", Platform: "qq", Account: "10001"}, "111"); !ok || got != user.ID {
		t.Fatalf("ResolveUser after reopen = (%q, %v)", got, ok)
	}
}

func TestGraphEraseOnlyRemovesGraph(t *testing.T) {
	ctx := context.Background()
	base := state.NewMemory()
	g := NewStoreGraph(base, "t")
	user := mustLink(t, g, "t", "", testLink("qq", "10001", "111"))
	user = mustLink(t, g, "t", user.ID, testLink("telegram", "bot", "222"))
	if err := base.Put(ctx, "permission", "user:111", []byte(`["admin"]`)); err != nil {
		t.Fatalf("Put platform state: %v", err)
	}

	if err := g.Erase(ctx, "t", user.ID); err != nil {
		t.Fatalf("Erase: %v", err)
	}
	if _, ok, err := g.Get(ctx, "t", user.ID); err != nil || ok {
		t.Fatalf("Get after erase = (ok=%v, err=%v)", ok, err)
	}
	for _, link := range user.Links {
		if _, ok, err := g.Resolve(ctx, "t", link.Platform, link.Account, link.UID); err != nil || ok {
			t.Fatalf("Resolve(%s) after erase = (ok=%v, err=%v)", link.Key(), ok, err)
		}
	}
	if list, err := g.List(ctx, "t", 0); err != nil || len(list) != 0 {
		t.Fatalf("List after erase = (%+v, %v)", list, err)
	}
	links, err := g.store.List(ctx, namespace, "link:", 0)
	if err != nil || len(links) != 0 {
		t.Fatalf("reverse indexes after erase = (%+v, %v)", links, err)
	}
	if raw, err := base.Get(ctx, "permission", "user:111"); err != nil || string(raw) != `["admin"]` {
		t.Fatalf("platform-local state was changed: %q, %v", raw, err)
	}
	if err := g.Erase(ctx, "t", user.ID); err != nil {
		t.Fatalf("second Erase: %v", err)
	}
}

func TestGraphBind(t *testing.T) {
	ctx := context.Background()
	g := NewStoreGraph(state.NewMemory(), "t")
	target := mustLink(t, g, "t", "", testLink("qq", "10001", "111"))
	source := mustLink(t, g, "t", "", testLink("telegram", "bot", "222"))
	sourceLink := testLink("discord", "guild", "333")
	source = mustLink(t, g, "t", source.ID, sourceLink)

	merged, err := g.Bind(ctx, "t", target.ID, source.ID)
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if len(merged.Links) != 3 {
		t.Fatalf("merged links = %+v", merged.Links)
	}
	if _, ok, err := g.Get(ctx, "t", source.ID); err != nil || ok {
		t.Fatalf("source after bind = (ok=%v, err=%v)", ok, err)
	}
	resolved, ok, err := g.Resolve(ctx, "t", sourceLink.Platform, sourceLink.Account, sourceLink.UID)
	if err != nil || !ok || resolved.ID != target.ID {
		t.Fatalf("Resolve moved link = (%+v, %v, %v)", resolved, ok, err)
	}
	if _, err := g.Bind(ctx, "t", target.ID, source.ID); !errors.Is(err, ErrUserNotFound) {
		t.Fatalf("Bind missing source err = %v", err)
	}
}

func TestHubSharedStoreTenantIsolation(t *testing.T) {
	ctx := context.Background()
	hub := NewHub(state.NewMemory())
	a, ok := hub.SharedStore("a")
	if !ok || a == nil {
		t.Fatal("SharedStore(a) missing")
	}
	again, ok := hub.SharedStore("a")
	if !ok || again != a {
		t.Fatal("SharedStore is not cached per tenant")
	}
	b, ok := hub.SharedStore("b")
	if !ok || b == nil {
		t.Fatal("SharedStore(b) missing")
	}
	if err := a.Put(ctx, "permission", "user:usr_1", []byte("a")); err != nil {
		t.Fatalf("Put a: %v", err)
	}
	if _, err := b.Get(ctx, "permission", "user:usr_1"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("shared store leaked across tenants: %v", err)
	}
	if _, ok := hub.SharedStore("bad/tenant"); ok {
		t.Fatal("invalid tenant returned a shared store")
	}
	if _, ok := Disabled().SharedStore("a"); ok {
		t.Fatal("disabled manager returned a shared store")
	}
}

func TestLinkCodeRedeemAndSingleUse(t *testing.T) {
	ctx := context.Background()
	g := NewStoreGraph(state.NewMemory(), "t")
	creator := testLink("qq", "10001", "111")
	redeemer := testLink("telegram", "bot", "222")

	code, err := g.CreateLinkCode(ctx, "t", creator, "111", 10*time.Minute)
	if err != nil {
		t.Fatalf("CreateLinkCode: %v", err)
	}
	if len(code.Code) != codeLength {
		t.Fatalf("code = %q", code.Code)
	}
	user, err := g.RedeemLinkCode(ctx, "t", redeemer, " "+code.Code+" ")
	if err != nil {
		t.Fatalf("RedeemLinkCode: %v", err)
	}
	if len(user.Links) != 2 || !hasLink(user.Links, creator) || !hasLink(user.Links, redeemer) {
		t.Fatalf("user links = %+v", user.Links)
	}
	if _, ok, err := g.Resolve(ctx, "t", creator.Platform, creator.Account, creator.UID); err != nil || !ok {
		t.Fatalf("creator did not resolve: ok=%v err=%v", ok, err)
	}
	if _, err := g.RedeemLinkCode(ctx, "t", redeemer, code.Code); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("second redeem err = %v, want ErrInvalidCode", err)
	}
	fixedNow := func() time.Time { return time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC) }
	if _, err := (&StoreGraph{store: state.NewMemory(), tenant: "t", now: fixedNow}).RedeemLinkCode(ctx, "t", redeemer, "SHORT"); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("malformed code err = %v", err)
	}
}

func TestLinkCodeExpiry(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	hub := NewHubWithClock(state.NewMemory(), func() time.Time { return now })
	g := hub.Graph("t")
	creator := testLink("qq", "10001", "111")
	code, err := g.CreateLinkCode(ctx, "t", creator, "111", 10*time.Minute)
	if err != nil {
		t.Fatalf("CreateLinkCode: %v", err)
	}
	now = now.Add(11 * time.Minute)
	if _, err := g.RedeemLinkCode(ctx, "t", testLink("telegram", "bot", "222"), code.Code); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("expired redeem err = %v, want ErrInvalidCode", err)
	}
	if _, err := g.RedeemLinkCode(ctx, "t", creator, code.Code); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("expired self redeem err = %v, want ErrInvalidCode", err)
	}
}

func TestLinkCodeConflictSupportsExplicitBind(t *testing.T) {
	ctx := context.Background()
	g := NewStoreGraph(state.NewMemory(), "t")
	creator := testLink("qq", "10001", "111")
	redeemer := testLink("telegram", "bot", "222")
	first := mustLink(t, g, "t", "", creator)
	second := mustLink(t, g, "t", "", redeemer)
	code, err := g.CreateLinkCode(ctx, "t", creator, "111", 10*time.Minute)
	if err != nil {
		t.Fatalf("CreateLinkCode: %v", err)
	}
	if _, err := g.RedeemLinkCode(ctx, "t", redeemer, code.Code); !errors.Is(err, ErrLinkConflict) {
		t.Fatalf("conflicting redeem err = %v, want ErrLinkConflict", err)
	}
	if _, err := g.Bind(ctx, "t", first.ID, second.ID); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	user, err := g.RedeemLinkCode(ctx, "t", redeemer, code.Code)
	if err != nil {
		t.Fatalf("redeem after bind: %v", err)
	}
	if user.ID != first.ID {
		t.Fatalf("user = %s, want %s", user.ID, first.ID)
	}
	if _, err := g.RedeemLinkCode(ctx, "t", redeemer, code.Code); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("code reused after bind: %v", err)
	}
}

// TestEraseRevokesOutstandingLinkCodes 回归 #379：Erase 必须撤销该主体全部
// 身份签发的未使用关联码，攻击者无法用遗留关联码重新创建被擦除的身份。
func TestEraseRevokesOutstandingLinkCodes(t *testing.T) {
	ctx := context.Background()
	g := NewStoreGraph(state.NewMemory(), "t")
	victimLink := testLink("qq", "10001", "111")
	victim := mustLink(t, g, "t", "", victimLink)
	victimCode, err := g.CreateLinkCode(ctx, "t", victimLink, "111", 10*time.Minute)
	if err != nil {
		t.Fatalf("CreateLinkCode(victim): %v", err)
	}

	// 另一个主体的关联码不应被误撤销。
	otherLink := testLink("discord", "guild", "333")
	other := mustLink(t, g, "t", "", otherLink)
	otherCode, err := g.CreateLinkCode(ctx, "t", otherLink, "333", 10*time.Minute)
	if err != nil {
		t.Fatalf("CreateLinkCode(other): %v", err)
	}

	if err := g.Erase(ctx, "t", victim.ID); err != nil {
		t.Fatalf("Erase: %v", err)
	}
	attacker := testLink("telegram", "bot", "222")
	if _, err := g.RedeemLinkCode(ctx, "t", attacker, victimCode.Code); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("redeem after erase err = %v, want ErrInvalidCode", err)
	}
	if _, ok, err := g.Resolve(ctx, "t", victimLink.Platform, victimLink.Account, victimLink.UID); err != nil || ok {
		t.Fatalf("victim link recreated after erase: ok=%v err=%v", ok, err)
	}
	if _, ok, err := g.Resolve(ctx, "t", attacker.Platform, attacker.Account, attacker.UID); err != nil || ok {
		t.Fatalf("attacker link created after erase: ok=%v err=%v", ok, err)
	}
	users, err := g.List(ctx, "t", 0)
	if err != nil || len(users) != 1 || users[0].ID != other.ID {
		t.Fatalf("users after erase = (%+v, %v), want only %s", users, err, other.ID)
	}
	// 其他主体的关联码仍可正常兑换。
	redeemer := testLink("telegram", "bot", "444")
	redeemed, err := g.RedeemLinkCode(ctx, "t", redeemer, otherCode.Code)
	if err != nil || redeemed.ID != other.ID {
		t.Fatalf("other redeem = (%+v, %v), want %s", redeemed, err, other.ID)
	}
}

// TestUnlinkRevokesOutstandingLinkCodes 回归 #379：Unlink 同样撤销被解除
// 身份签发的关联码。
// TestEraseRevokesOutstandingLinkCodesAcrossReopen 覆盖 #234 验证计划中的
// 持久化后端重开场景：file/sqlite 上创建关联码后重开 store 再 Erase，再重开
// 确认遗留码不可兑换、被擦除身份不复活、其他主体关联码不受影响。
func TestEraseRevokesOutstandingLinkCodesAcrossReopen(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
	}{{name: "file"}, {name: "sqlite"}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			openStore := func() (state.Store, func()) {
				switch tc.name {
				case "file":
					st, err := filestore.Open(filestore.Config{Dir: dir})
					if err != nil {
						t.Fatalf("filestore.Open: %v", err)
					}
					return st, func() {}
				case "sqlite":
					st, err := sqlitestore.Open(sqlitestore.Config{Path: filepath.Join(dir, "state.db")})
					if err != nil {
						t.Fatalf("sqlitestore.Open: %v", err)
					}
					return st, func() { _ = st.Close() }
				default:
					t.Fatalf("unknown store kind %q", tc.name)
					return nil, nil
				}
			}
			var closeCurrent func()
			openGraph := func() *StoreGraph {
				if closeCurrent != nil {
					closeCurrent()
				}
				st, closeFn := openStore()
				closeCurrent = closeFn
				return NewStoreGraph(st, "t")
			}
			defer func() {
				if closeCurrent != nil {
					closeCurrent()
				}
			}()

			g := openGraph()
			victimLink := testLink("qq", "10001", "111")
			victim := mustLink(t, g, "t", "", victimLink)
			victimCode, err := g.CreateLinkCode(ctx, "t", victimLink, "111", 10*time.Minute)
			if err != nil {
				t.Fatalf("CreateLinkCode(victim): %v", err)
			}
			otherLink := testLink("discord", "guild", "333")
			other := mustLink(t, g, "t", "", otherLink)
			otherCode, err := g.CreateLinkCode(ctx, "t", otherLink, "333", 10*time.Minute)
			if err != nil {
				t.Fatalf("CreateLinkCode(other): %v", err)
			}

			// 重开存储后执行 Erase，再次重开验证持久化结果。
			g = openGraph()
			if err := g.Erase(ctx, "t", victim.ID); err != nil {
				t.Fatalf("Erase after reopen: %v", err)
			}
			g = openGraph()
			attacker := testLink("telegram", "bot", "222")
			if _, err := g.RedeemLinkCode(ctx, "t", attacker, victimCode.Code); !errors.Is(err, ErrInvalidCode) {
				t.Fatalf("redeem erased code after reopen err = %v, want ErrInvalidCode", err)
			}
			if _, ok, err := g.Resolve(ctx, "t", victimLink.Platform, victimLink.Account, victimLink.UID); err != nil || ok {
				t.Fatalf("victim link recreated after reopen: ok=%v err=%v", ok, err)
			}
			if _, ok, err := g.Resolve(ctx, "t", attacker.Platform, attacker.Account, attacker.UID); err != nil || ok {
				t.Fatalf("attacker link created after reopen: ok=%v err=%v", ok, err)
			}
			redeemer := testLink("telegram", "bot", "444")
			redeemed, err := g.RedeemLinkCode(ctx, "t", redeemer, otherCode.Code)
			if err != nil || redeemed.ID != other.ID {
				t.Fatalf("other redeem after reopen = (%+v, %v), want %s", redeemed, err, other.ID)
			}
		})
	}
}

func TestUnlinkRevokesOutstandingLinkCodes(t *testing.T) {
	ctx := context.Background()
	g := NewStoreGraph(state.NewMemory(), "t")
	creator := testLink("qq", "10001", "111")
	kept := testLink("discord", "guild", "333")
	user := mustLink(t, g, "t", "", creator)
	user = mustLink(t, g, "t", user.ID, kept)
	code, err := g.CreateLinkCode(ctx, "t", creator, "111", 10*time.Minute)
	if err != nil {
		t.Fatalf("CreateLinkCode: %v", err)
	}
	if _, err := g.Unlink(ctx, "t", user.ID, creator); err != nil {
		t.Fatalf("Unlink: %v", err)
	}
	attacker := testLink("telegram", "bot", "222")
	if _, err := g.RedeemLinkCode(ctx, "t", attacker, code.Code); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("redeem after unlink err = %v, want ErrInvalidCode", err)
	}
	if _, ok, err := g.Resolve(ctx, "t", creator.Platform, creator.Account, creator.UID); err != nil || ok {
		t.Fatalf("unlinked identity recreated: ok=%v err=%v", ok, err)
	}
	got, ok, err := g.Get(ctx, "t", user.ID)
	if err != nil || !ok || len(got.Links) != 1 || !hasLink(got.Links, kept) {
		t.Fatalf("user after unlink = (%+v, ok=%v, err=%v)", got, ok, err)
	}
}

func TestLinkCodeSelfAndTenantIsolation(t *testing.T) {
	ctx := context.Background()
	hub := NewHub(state.NewMemory())
	ga := hub.Graph("a")
	creator := testLink("qq", "10001", "111")
	code, err := ga.CreateLinkCode(ctx, "a", creator, "111", 10*time.Minute)
	if err != nil {
		t.Fatalf("CreateLinkCode: %v", err)
	}
	if _, err := ga.RedeemLinkCode(ctx, "a", creator, code.Code); !errors.Is(err, ErrSelfLink) {
		t.Fatalf("self redeem err = %v, want ErrSelfLink", err)
	}
	if _, err := hub.Graph("b").RedeemLinkCode(ctx, "b", testLink("telegram", "bot", "222"), code.Code); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("cross-tenant redeem err = %v, want ErrInvalidCode", err)
	}
	// 跨租户的错误码不能消耗原租户的关联码。
	if _, err := ga.RedeemLinkCode(ctx, "a", testLink("telegram", "bot", "222"), code.Code); err != nil {
		t.Fatalf("original tenant redeem after cross-tenant attempt: %v", err)
	}
}
