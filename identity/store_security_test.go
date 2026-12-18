package identity

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func TestLinkCodeConcurrentRedeemSingleWinner(t *testing.T) {
	ctx := context.Background()
	g := NewStoreGraph(state.NewMemory(), "t")
	creator := testLink("qq", "10001", "creator")
	code, err := g.CreateLinkCode(ctx, "t", creator, "creator", 10*time.Minute)
	if err != nil {
		t.Fatalf("CreateLinkCode: %v", err)
	}
	const workers = 12
	redeemers := make([]Link, workers)
	for i := range workers {
		redeemers[i] = testLink("telegram", fmt.Sprintf("acct-%d", i), fmt.Sprintf("uid-%d", i))
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	var wins, invalid atomic.Int32
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, err := g.RedeemLinkCode(ctx, "t", redeemers[i], code.Code)
			switch {
			case err == nil:
				wins.Add(1)
			case errors.Is(err, ErrInvalidCode):
				invalid.Add(1)
			default:
				errs <- fmt.Errorf("redeemer %d: %w", i, err)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if wins.Load() != 1 || invalid.Load() != workers-1 {
		t.Fatalf("wins=%d invalid=%d, want 1/%d", wins.Load(), invalid.Load(), workers-1)
	}
	users, err := g.List(ctx, "t", 0)
	if err != nil || len(users) != 1 {
		t.Fatalf("users = %+v, %v; want exactly 1", users, err)
	}
	if len(users[0].Links) != 2 || !hasLink(users[0].Links, creator) {
		t.Fatalf("winner user links = %+v, want creator + exactly one redeemer", users[0].Links)
	}
	linkedRedeemers := 0
	for _, redeemer := range redeemers {
		resolved, ok, err := g.Resolve(ctx, "t", redeemer.Platform, redeemer.Account, redeemer.UID)
		if err != nil {
			t.Fatalf("Resolve redeemer: %v", err)
		}
		if ok {
			if resolved.ID != users[0].ID {
				t.Fatalf("redeemer resolved to wrong user %s", resolved.ID)
			}
			linkedRedeemers++
		}
	}
	if linkedRedeemers != 1 {
		t.Fatalf("linked redeemers = %d, want exactly 1", linkedRedeemers)
	}
	if _, err := g.RedeemLinkCode(ctx, "t", testLink("discord", "x", "y"), code.Code); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("late redeem = %v, want ErrInvalidCode", err)
	}
}

func TestLinkCodeRedeemExistingCreatorOrRedeemer(t *testing.T) {
	ctx := context.Background()

	t.Run("creator already linked", func(t *testing.T) {
		g := NewStoreGraph(state.NewMemory(), "t")
		creator := testLink("qq", "10001", "111")
		creatorUser := mustLink(t, g, "t", "", creator)
		code, err := g.CreateLinkCode(ctx, "t", creator, "111", 10*time.Minute)
		if err != nil {
			t.Fatalf("CreateLinkCode: %v", err)
		}
		redeemer := testLink("telegram", "bot", "222")
		user, err := g.RedeemLinkCode(ctx, "t", redeemer, code.Code)
		if err != nil {
			t.Fatalf("RedeemLinkCode: %v", err)
		}
		if user.ID != creatorUser.ID || len(user.Links) != 2 || !hasLink(user.Links, redeemer) {
			t.Fatalf("redeemed user = %+v, want creator %s with redeemer", user, creatorUser.ID)
		}
		resolved, ok, err := g.Resolve(ctx, "t", redeemer.Platform, redeemer.Account, redeemer.UID)
		if err != nil || !ok || resolved.ID != creatorUser.ID {
			t.Fatalf("Resolve redeemer = (%+v, %v, %v)", resolved, ok, err)
		}
		if _, err := g.RedeemLinkCode(ctx, "t", testLink("discord", "x", "y"), code.Code); !errors.Is(err, ErrInvalidCode) {
			t.Fatalf("code reuse = %v, want ErrInvalidCode", err)
		}
	})

	t.Run("redeemer already linked", func(t *testing.T) {
		g := NewStoreGraph(state.NewMemory(), "t")
		redeemer := testLink("telegram", "bot", "222")
		redeemerUser := mustLink(t, g, "t", "", redeemer)
		creator := testLink("qq", "10001", "111")
		code, err := g.CreateLinkCode(ctx, "t", creator, "111", 10*time.Minute)
		if err != nil {
			t.Fatalf("CreateLinkCode: %v", err)
		}
		user, err := g.RedeemLinkCode(ctx, "t", redeemer, code.Code)
		if err != nil {
			t.Fatalf("RedeemLinkCode: %v", err)
		}
		if user.ID != redeemerUser.ID || len(user.Links) != 2 || !hasLink(user.Links, creator) {
			t.Fatalf("redeemed user = %+v, want redeemer %s with creator", user, redeemerUser.ID)
		}
		resolved, ok, err := g.Resolve(ctx, "t", creator.Platform, creator.Account, creator.UID)
		if err != nil || !ok || resolved.ID != redeemerUser.ID {
			t.Fatalf("Resolve creator = (%+v, %v, %v)", resolved, ok, err)
		}
		if _, err := g.RedeemLinkCode(ctx, "t", testLink("discord", "x", "y"), code.Code); !errors.Is(err, ErrInvalidCode) {
			t.Fatalf("code reuse = %v, want ErrInvalidCode", err)
		}
	})

	t.Run("both already in same user consumes code", func(t *testing.T) {
		g := NewStoreGraph(state.NewMemory(), "t")
		creator := testLink("qq", "10001", "111")
		redeemer := testLink("telegram", "bot", "222")
		seed := mustLink(t, g, "t", "", creator)
		seed = mustLink(t, g, "t", seed.ID, redeemer)
		code, err := g.CreateLinkCode(ctx, "t", creator, "111", 10*time.Minute)
		if err != nil {
			t.Fatalf("CreateLinkCode: %v", err)
		}
		user, err := g.RedeemLinkCode(ctx, "t", redeemer, code.Code)
		if err != nil || user.ID != seed.ID || len(user.Links) != 2 {
			t.Fatalf("RedeemLinkCode = (%+v, %v), want existing user %s", user, err, seed.ID)
		}
		if _, err := g.RedeemLinkCode(ctx, "t", redeemer, code.Code); !errors.Is(err, ErrInvalidCode) {
			t.Fatalf("same-user code reused: %v, want ErrInvalidCode", err)
		}
	})
}

func TestGraphResolveAndLinkCleanOrphanIndex(t *testing.T) {
	ctx := context.Background()
	base := state.NewMemory()
	g := NewStoreGraph(base, "t")
	const scopedNamespace = tenantScopePrefix + "t/" + namespace

	orphan := testLink("qq", "10001", "orphan")
	if err := base.Put(ctx, scopedNamespace, linkKey(orphan), []byte("usr_missing")); err != nil {
		t.Fatalf("seed orphan index: %v", err)
	}
	if user, ok, err := g.Resolve(ctx, "t", orphan.Platform, orphan.Account, orphan.UID); err != nil || ok || user.ID != "" {
		t.Fatalf("Resolve orphan = (%+v, %v, %v), want not found", user, ok, err)
	}
	if _, err := base.Get(ctx, scopedNamespace, linkKey(orphan)); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("orphan index not cleaned: %v", err)
	}

	// 反向索引指向已消失的主体时，Resolve 清理后可以正常创建新主体。
	ghost := testLink("qq", "10001", "ghost-index")
	if err := base.Put(ctx, scopedNamespace, linkKey(ghost), []byte("usr_ghost")); err != nil {
		t.Fatalf("seed ghost index: %v", err)
	}
	if _, ok, err := g.Resolve(ctx, "t", ghost.Platform, ghost.Account, ghost.UID); err != nil || ok {
		t.Fatalf("Resolve ghost = (ok=%v, err=%v), want not found", ok, err)
	}
	user := mustLink(t, g, "t", "", ghost)
	if len(user.Links) != 1 || !hasLink(user.Links, ghost) {
		t.Fatalf("user = %+v", user)
	}
	resolved, ok, err := g.Resolve(ctx, "t", ghost.Platform, ghost.Account, ghost.UID)
	if err != nil || !ok || resolved.ID != user.ID {
		t.Fatalf("Resolve recycled = (%+v, %v, %v)", resolved, ok, err)
	}

	// 指定已存在主体时同样回收指向幽灵主体的索引。
	existing := mustLink(t, g, "t", "", testLink("qq", "10001", "existing"))
	ghostTarget := testLink("telegram", "bot", "ghost-target")
	if err := base.Put(ctx, scopedNamespace, linkKey(ghostTarget), []byte("usr_ghost")); err != nil {
		t.Fatalf("seed ghost target index: %v", err)
	}
	updated, err := g.Link(ctx, "t", existing.ID, ghostTarget)
	if err != nil {
		t.Fatalf("Link existing over ghost index: %v", err)
	}
	if updated.ID != existing.ID || len(updated.Links) != 2 || !hasLink(updated.Links, ghostTarget) {
		t.Fatalf("updated user = %+v", updated)
	}
}

type identityFaultStore struct {
	state.Store
	mu       sync.Mutex
	failCAS  func(namespace, key string, old, new []byte) error
	failDel  func(namespace, key string) error
	casCalls int
}

func (s *identityFaultStore) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	s.mu.Lock()
	s.casCalls++
	fail := s.failCAS
	s.mu.Unlock()
	if fail != nil {
		if err := fail(namespace, key, old, new); err != nil {
			return false, err
		}
	}
	return s.Store.CAS(ctx, namespace, key, old, new)
}

func (s *identityFaultStore) Delete(ctx context.Context, namespace, key string) error {
	s.mu.Lock()
	fail := s.failDel
	s.mu.Unlock()
	if fail != nil {
		if err := fail(namespace, key); err != nil {
			return err
		}
	}
	return s.Store.Delete(ctx, namespace, key)
}

func (s *identityFaultStore) setCAS(fn func(namespace, key string, old, new []byte) error) {
	s.mu.Lock()
	s.failCAS = fn
	s.mu.Unlock()
}

func (s *identityFaultStore) setDelete(fn func(namespace, key string) error) {
	s.mu.Lock()
	s.failDel = fn
	s.mu.Unlock()
}

func TestGraphLinkReleasesIndexOnAttachFailure(t *testing.T) {
	ctx := context.Background()
	injected := errors.New("injected attach write failure")
	base := state.NewMemory()
	faulty := &identityFaultStore{Store: base}
	g := NewStoreGraph(faulty, "t")
	const scopedNamespace = tenantScopePrefix + "t/" + namespace

	link := testLink("qq", "10001", "attach-fail")
	faulty.setCAS(func(_ /*namespace*/, key string, _, _ []byte) error {
		if strings.HasPrefix(key, "user:") {
			return injected
		}
		return nil
	})
	if _, err := g.Link(ctx, "t", "", link); !errors.Is(err, injected) {
		t.Fatalf("Link error = %v, want injected failure", err)
	}
	if _, err := base.Get(ctx, scopedNamespace, linkKey(link)); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("link index left behind after attach failure: %v", err)
	}
	if users, err := g.List(ctx, "t", 0); err != nil || len(users) != 0 {
		t.Fatalf("users after failed create = %+v, %v; want none", users, err)
	}

	faulty.setCAS(nil)
	user := mustLink(t, g, "t", "", link)

	// 已有主体追加身份时失败，同样只回收本次占用的索引，不破坏已有主体。
	second := testLink("telegram", "bot", "attach-fail-2")
	faulty.setCAS(func(_ /*namespace*/, key string, _, _ []byte) error {
		if key == userKey(user.ID) {
			return injected
		}
		return nil
	})
	if _, err := g.Link(ctx, "t", user.ID, second); !errors.Is(err, injected) {
		t.Fatalf("second Link error = %v, want injected failure", err)
	}
	if _, err := base.Get(ctx, scopedNamespace, linkKey(second)); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("second link index left behind after attach failure: %v", err)
	}
	got, ok, err := g.Get(ctx, "t", user.ID)
	if err != nil || !ok || len(got.Links) != 1 || !hasLink(got.Links, link) {
		t.Fatalf("user after failed attach = (%+v, %v, %v)", got, ok, err)
	}
	faulty.setCAS(nil)
	got, err = g.Link(ctx, "t", user.ID, second)
	if err != nil || len(got.Links) != 2 || !hasLink(got.Links, second) {
		t.Fatalf("retry Link = (%+v, %v)", got, err)
	}
}

func TestGraphBindPartialFailurePreservesLinksForRetry(t *testing.T) {
	ctx := context.Background()
	injected := errors.New("injected bind failure")
	base := state.NewMemory()
	faulty := &identityFaultStore{Store: base}
	g := NewStoreGraph(faulty, "t")

	target := mustLink(t, g, "t", "", testLink("qq", "10001", "target"))
	sourceLink1 := testLink("telegram", "bot", "source-1")
	sourceLink2 := testLink("discord", "guild", "source-2")
	source := mustLink(t, g, "t", "", sourceLink1)
	source = mustLink(t, g, "t", source.ID, sourceLink2)

	// 第一次搬迁：source 的 Unlink 已完成，但 target 的主体 CAS 失败。
	// 失败后 link 不得从两边同时消失；管理员应能在故障恢复后重试 Bind。
	failed := false
	faulty.setCAS(func(_ /*namespace*/, key string, _, _ []byte) error {
		if key == userKey(target.ID) && !failed {
			failed = true
			return injected
		}
		return nil
	})
	if _, err := g.Bind(ctx, "t", target.ID, source.ID); !errors.Is(err, injected) {
		t.Fatalf("Bind error = %v, want injected failure", err)
	}
	faulty.setCAS(nil)
	if gotSource, ok, err := g.Get(ctx, "t", source.ID); err != nil || !ok || len(gotSource.Links) != 2 {
		t.Fatalf("source after failed Bind = (%+v, %v, %v); want both links preserved for retry", gotSource, ok, err)
	}
	merged, err := g.Bind(ctx, "t", target.ID, source.ID)
	if err != nil {
		t.Fatalf("retry Bind: %v", err)
	}
	if len(merged.Links) != 3 || !hasLink(merged.Links, sourceLink1) || !hasLink(merged.Links, sourceLink2) {
		t.Fatalf("merged links after retry = %+v, want target + both source links", merged.Links)
	}
	if _, ok, err := g.Get(ctx, "t", source.ID); err != nil || ok {
		t.Fatalf("source after retry Bind = (ok=%v, err=%v), want erased", ok, err)
	}
}

func TestGraphBindEraseFailureRetryIsIdempotent(t *testing.T) {
	ctx := context.Background()
	injected := errors.New("injected erase failure")
	base := state.NewMemory()
	faulty := &identityFaultStore{Store: base}
	g := NewStoreGraph(faulty, "t")
	target := mustLink(t, g, "t", "", testLink("qq", "10001", "target"))
	sourceLink := testLink("telegram", "bot", "source")
	source := mustLink(t, g, "t", "", sourceLink)

	failed := false
	faulty.setDelete(func(_ /*namespace*/, key string) error {
		if key == userKey(source.ID) && !failed {
			failed = true
			return injected
		}
		return nil
	})
	if _, err := g.Bind(ctx, "t", target.ID, source.ID); !errors.Is(err, injected) {
		t.Fatalf("Bind error = %v, want injected erase failure", err)
	}
	faulty.setDelete(nil)
	merged, err := g.Bind(ctx, "t", target.ID, source.ID)
	if err != nil {
		t.Fatalf("retry Bind: %v", err)
	}
	if len(merged.Links) != 2 || !hasLink(merged.Links, sourceLink) {
		t.Fatalf("merged = %+v, want target + moved source link", merged)
	}
	users, err := g.List(ctx, "t", 0)
	if err != nil || len(users) != 1 || users[0].ID != target.ID {
		t.Fatalf("users after retry = (%+v, %v), want only target", users, err)
	}
}

func TestGraphCorruptStoredRecordsAndCodeStore(t *testing.T) {
	ctx := context.Background()
	base := state.NewMemory()
	g := NewStoreGraph(base, "t")
	const scopedNamespace = tenantScopePrefix + "t/" + namespace

	good := mustLink(t, g, "t", "", testLink("qq", "10001", "good"))
	if err := base.Put(ctx, scopedNamespace, userKey("usr_corrupt"), []byte("{bad-json")); err != nil {
		t.Fatalf("Put corrupt user: %v", err)
	}
	if err := base.Put(ctx, scopedNamespace, userKey("usr_other_tenant"), []byte(`{"id":"usr_other_tenant","tenant":"other","links":[]}`)); err != nil {
		t.Fatalf("Put other tenant user: %v", err)
	}
	users, err := g.List(ctx, "t", 0)
	if err != nil || len(users) != 1 || users[0].ID != good.ID {
		t.Fatalf("List with corrupt/foreign users = (%+v, %v), want [%s]", users, err, good.ID)
	}
	if _, ok, err := g.Get(ctx, "t", "usr_corrupt"); err == nil || ok || !strings.Contains(err.Error(), "decode user") {
		t.Fatalf("Get corrupt = (ok=%v, err=%v), want decode error", ok, err)
	}
	if err := g.Erase(ctx, "t", "usr_corrupt"); err == nil || !strings.Contains(err.Error(), "decode user") {
		t.Fatalf("Erase corrupt = %v, want decode error", err)
	}

	// 损坏的关联码记录必须稳定返回 ErrInvalidCode，不创建主体。
	const corruptCode = "ABCDE23456"
	if err := base.Put(ctx, scopedNamespace, codeKey(corruptCode), []byte("{bad-json")); err != nil {
		t.Fatalf("Put corrupt code: %v", err)
	}
	redeemer := testLink("telegram", "bot", "redeemer")
	if _, err := g.RedeemLinkCode(ctx, "t", redeemer, corruptCode); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("Redeem corrupt code = %v, want ErrInvalidCode", err)
	}
	if _, ok, err := g.Resolve(ctx, "t", redeemer.Platform, redeemer.Account, redeemer.UID); err != nil || ok {
		t.Fatalf("corrupt code created user: ok=%v err=%v", ok, err)
	}

	// 结构合法但签发者非法的记录同样视为无效码。
	const badCreatorCode = "FGHJK23456"
	badRecord, err := jsonx.Marshal(LinkCode{
		Code:      badCreatorCode,
		Platform:  "qq",
		Account:   "10001",
		UID:       "",
		CreatedAt: time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC),
		Expires:   time.Date(2099, 1, 1, 12, 1, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("marshal bad code: %v", err)
	}
	if err := base.Put(ctx, scopedNamespace, codeKey(badCreatorCode), badRecord); err != nil {
		t.Fatalf("Put bad creator code: %v", err)
	}
	if _, err := g.RedeemLinkCode(ctx, "t", redeemer, badCreatorCode); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("Redeem bad creator code = %v, want ErrInvalidCode", err)
	}

	// 损坏的 code 记录不应阻止 Erase 撤销同一主体签发的有效关联码。
	victimLink := testLink("discord", "guild", "victim")
	victim := mustLink(t, g, "t", "", victimLink)
	validCode, err := g.CreateLinkCode(ctx, "t", victimLink, "victim", 10*time.Minute)
	if err != nil {
		t.Fatalf("CreateLinkCode: %v", err)
	}
	if err := base.Put(ctx, scopedNamespace, codeKey("JKLMN23456"), []byte("{bad-json")); err != nil {
		t.Fatalf("Put extra corrupt code: %v", err)
	}
	if err := g.Erase(ctx, "t", victim.ID); err != nil {
		t.Fatalf("Erase victim with corrupt code store: %v", err)
	}
	if _, err := g.RedeemLinkCode(ctx, "t", testLink("telegram", "bot", "attacker"), validCode.Code); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("victim code survived erase: %v", err)
	}
}

func TestGraphUnlinkPartialIndexFailureRollsBack(t *testing.T) {
	ctx := context.Background()
	injected := errors.New("injected index delete failure")
	base := state.NewMemory()
	faulty := &identityFaultStore{Store: base}
	g := NewStoreGraph(faulty, "t")

	first := testLink("qq", "10001", "111")
	kept := testLink("telegram", "bot", "222")
	user := mustLink(t, g, "t", "", first)
	user = mustLink(t, g, "t", user.ID, kept)

	failed := false
	faulty.setDelete(func(_ /*namespace*/, key string) error {
		if key == linkKey(first) && !failed {
			failed = true
			return injected
		}
		return nil
	})
	if _, err := g.Unlink(ctx, "t", user.ID, first); !errors.Is(err, injected) {
		t.Fatalf("Unlink error = %v, want injected failure", err)
	}
	faulty.setDelete(nil)
	// 回滚后身份仍关联且可解析，不留下半提交状态；随后重试 Unlink 成功。
	if resolved, ok, err := g.Resolve(ctx, "t", first.Platform, first.Account, first.UID); err != nil || !ok || resolved.ID != user.ID {
		t.Fatalf("Resolve after failed Unlink = (%+v, %v, %v), want user %s", resolved, ok, err, user.ID)
	}
	got, ok, err := g.Get(ctx, "t", user.ID)
	if err != nil || !ok || len(got.Links) != 2 || !hasLink(got.Links, first) || !hasLink(got.Links, kept) {
		t.Fatalf("user after failed Unlink = (%+v, %v, %v), want both links preserved", got, ok, err)
	}
	if _, err := g.Unlink(ctx, "t", user.ID, first); err != nil {
		t.Fatalf("Unlink retry: %v", err)
	}
	if _, ok, err := g.Resolve(ctx, "t", first.Platform, first.Account, first.UID); err != nil || ok {
		t.Fatalf("Resolve after retry Unlink = (ok=%v, err=%v), want not found", ok, err)
	}
	if resolved, ok, err := g.Resolve(ctx, "t", kept.Platform, kept.Account, kept.UID); err != nil || !ok || resolved.ID != user.ID {
		t.Fatalf("kept link resolve = (%+v, %v, %v)", resolved, ok, err)
	}
}

func TestIdentityLinkCodeValidationEdges(t *testing.T) {
	ctx := context.Background()
	g := NewStoreGraph(state.NewMemory(), "t")
	if _, err := g.CreateLinkCode(ctx, "t", Link{Platform: "qq", Account: "a"}, "x", time.Minute); !errors.Is(err, ErrInvalidLink) {
		t.Fatalf("invalid creator error = %v, want ErrInvalidLink", err)
	}
	if _, err := g.CreateLinkCode(ctx, "t", testLink("qq", "a", "u"), "x", 0); err == nil {
		t.Fatal("CreateLinkCode accepted non-positive ttl")
	}
	if _, err := g.CreateLinkCode(ctx, "other", testLink("qq", "a", "u"), "x", time.Minute); !errors.Is(err, ErrTenantMismatch) {
		t.Fatalf("tenant mismatch error = %v, want ErrTenantMismatch", err)
	}
	for _, raw := range []string{"", "SHORT", "ABCDO23456", "ABCDE2345!"} {
		if _, err := g.RedeemLinkCode(ctx, "t", testLink("qq", "a", "u"), raw); !errors.Is(err, ErrInvalidCode) {
			t.Fatalf("Redeem(%q) = %v, want ErrInvalidCode", raw, err)
		}
	}
}
