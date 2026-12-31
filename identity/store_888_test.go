package identity

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

// 回归 #888：Link 必须清理指向已消失主体的死反向索引，覆盖创建新主体、
// 附加到已有主体与指定缺失主体的路径；同时 live 冲突不得被误清。
func TestGraphLinkCleansDeadReverseIndex888(t *testing.T) {
	ctx := context.Background()
	const scopedNamespace = tenantScopePrefix + "t/" + namespace

	t.Run("create over dead index", func(t *testing.T) {
		base := state.NewMemory()
		g := NewStoreGraph(base, "t")
		link := testLink("qq", "10001", "dead-create-888")
		if err := base.Put(ctx, scopedNamespace, linkKey(link), []byte("usr_missing_create_888")); err != nil {
			t.Fatalf("seed dead index: %v", err)
		}
		user, err := g.Link(ctx, "t", "", link)
		if err != nil {
			t.Fatalf("Link create over dead index = %v, want nil", err)
		}
		if !IsUserID(user.ID) || len(user.Links) != 1 || !hasLink(user.Links, link) {
			t.Fatalf("created user = %+v, want generated user with link", user)
		}
		raw, err := base.Get(ctx, scopedNamespace, linkKey(link))
		if err != nil || string(raw) != user.ID {
			t.Fatalf("reverse index after create = (%q, %v), want %q", raw, err, user.ID)
		}
		resolved, ok, err := g.Resolve(ctx, "t", link.Platform, link.Account, link.UID)
		if err != nil || !ok || resolved.ID != user.ID {
			t.Fatalf("Resolve after create = (%+v, %v, %v), want %s", resolved, ok, err, user.ID)
		}
		users, err := g.List(ctx, "t", 0)
		if err != nil || len(users) != 1 || users[0].ID != user.ID {
			t.Fatalf("List after create = (%+v, %v), want only %s", users, err, user.ID)
		}
	})

	t.Run("attach over dead index", func(t *testing.T) {
		base := state.NewMemory()
		g := NewStoreGraph(base, "t")
		existing := mustLink(t, g, "t", "", testLink("qq", "10001", "attacher-888"))
		link := testLink("telegram", "bot", "dead-attach-888")
		if err := base.Put(ctx, scopedNamespace, linkKey(link), []byte("usr_ghost_attach_888")); err != nil {
			t.Fatalf("seed dead index: %v", err)
		}
		updated, err := g.Link(ctx, "t", existing.ID, link)
		if err != nil {
			t.Fatalf("Link attach over dead index = %v, want nil", err)
		}
		if updated.ID != existing.ID || len(updated.Links) != 2 || !hasLink(updated.Links, link) {
			t.Fatalf("updated user = %+v, want %s with both links", updated, existing.ID)
		}
		raw, err := base.Get(ctx, scopedNamespace, linkKey(link))
		if err != nil || string(raw) != existing.ID {
			t.Fatalf("reverse index after attach = (%q, %v), want %q", raw, err, existing.ID)
		}
		resolved, ok, err := g.Resolve(ctx, "t", link.Platform, link.Account, link.UID)
		if err != nil || !ok || resolved.ID != existing.ID {
			t.Fatalf("Resolve attached link = (%+v, %v, %v), want %s", resolved, ok, err, existing.ID)
		}
	})

	t.Run("attach missing requested user cleans dead index", func(t *testing.T) {
		base := state.NewMemory()
		g := NewStoreGraph(base, "t")
		const targetID = "usr_requested_missing_888"
		link := testLink("discord", "guild", "dead-target-888")
		if err := base.Put(ctx, scopedNamespace, linkKey(link), []byte(targetID)); err != nil {
			t.Fatalf("seed dead index: %v", err)
		}
		if _, err := g.Link(ctx, "t", targetID, link); !errors.Is(err, ErrUserNotFound) {
			t.Fatalf("Link missing target over dead index = %v, want ErrUserNotFound", err)
		}
		if _, err := base.Get(ctx, scopedNamespace, linkKey(link)); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("dead reverse index was not cleaned: %v", err)
		}
		// 清理后同一 link 可正常创建新主体。
		created, err := g.Link(ctx, "t", "", link)
		if err != nil {
			t.Fatalf("Link create after clean = %v", err)
		}
		resolved, ok, err := g.Resolve(ctx, "t", link.Platform, link.Account, link.UID)
		if err != nil || !ok || resolved.ID != created.ID {
			t.Fatalf("Resolve after recreate = (%+v, %v, %v), want %s", resolved, ok, err, created.ID)
		}
	})

	t.Run("live owner conflicts without cleaning", func(t *testing.T) {
		base := state.NewMemory()
		g := NewStoreGraph(base, "t")
		shared := testLink("qq", "10001", "live-shared-888")
		first := mustLink(t, g, "t", "", shared)
		second := mustLink(t, g, "t", "", testLink("qq", "10001", "live-second-888"))
		if _, err := g.Link(ctx, "t", "", shared); !errors.Is(err, ErrLinkConflict) {
			t.Fatalf("Link create with live owner = %v, want ErrLinkConflict", err)
		}
		if _, err := g.Link(ctx, "t", second.ID, shared); !errors.Is(err, ErrLinkConflict) {
			t.Fatalf("Link attach with live owner = %v, want ErrLinkConflict", err)
		}
		raw, err := base.Get(ctx, scopedNamespace, linkKey(shared))
		if err != nil || string(raw) != first.ID {
			t.Fatalf("live reverse index = (%q, %v), want %q", raw, err, first.ID)
		}
		gotFirst, ok, err := g.Get(ctx, "t", first.ID)
		if err != nil || !ok || len(gotFirst.Links) != 1 {
			t.Fatalf("first user after conflicts = (%+v, %v, %v)", gotFirst, ok, err)
		}
		gotSecond, ok, err := g.Get(ctx, "t", second.ID)
		if err != nil || !ok || len(gotSecond.Links) != 1 {
			t.Fatalf("second user after conflicts = (%+v, %v, %v)", gotSecond, ok, err)
		}
	})
}

// 回归 #888：死反向索引清理在持久化存储重开后保持一致。
func TestGraphLinkCleansDeadReverseIndexAcrossReopen888(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "identity")
	const scopedNamespace = tenantScopePrefix + "t/" + namespace

	first, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore.Open first: %v", err)
	}
	link := testLink("qq", "10001", "dead-reopen-888")
	if err := first.Put(ctx, scopedNamespace, linkKey(link), []byte("usr_dead_reopen_888")); err != nil {
		t.Fatalf("seed dead index: %v", err)
	}
	user, err := NewStoreGraph(first, "t").Link(ctx, "t", "", link)
	if err != nil {
		t.Fatalf("Link create over persisted dead index = %v", err)
	}

	second, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore.Open second: %v", err)
	}
	g := NewStoreGraph(second, "t")
	resolved, ok, err := g.Resolve(ctx, "t", link.Platform, link.Account, link.UID)
	if err != nil || !ok || resolved.ID != user.ID {
		t.Fatalf("Resolve after reopen = (%+v, %v, %v), want %s", resolved, ok, err, user.ID)
	}
	raw, err := second.Get(ctx, scopedNamespace, linkKey(link))
	if err != nil || string(raw) != user.ID {
		t.Fatalf("index after reopen = (%q, %v), want %q", raw, err, user.ID)
	}
	users, err := g.List(ctx, "t", 0)
	if err != nil || len(users) != 1 || users[0].ID != user.ID {
		t.Fatalf("List after reopen = (%+v, %v), want only %s", users, err, user.ID)
	}
}

// 回归 #888：并发在死索引上创建同一 link 仍必须保持单赢家与索引一致。
func TestGraphLinkConcurrentCreateOverDeadIndexSingleWinner888(t *testing.T) {
	ctx := context.Background()
	base := state.NewMemory()
	g := NewStoreGraph(base, "t")
	const scopedNamespace = tenantScopePrefix + "t/" + namespace
	shared := testLink("qq", "10001", "dead-race-888")
	if err := base.Put(ctx, scopedNamespace, linkKey(shared), []byte("usr_dead_race_888")); err != nil {
		t.Fatalf("seed dead index: %v", err)
	}

	const workers = 32
	start := make(chan struct{})
	var winners atomic.Int32
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			<-start
			user, err := g.Link(ctx, "t", "", shared)
			switch {
			case errors.Is(err, ErrLinkConflict):
				errs <- nil
			case err != nil:
				errs <- err
			default:
				if !IsUserID(user.ID) || len(user.Links) != 1 || !hasLink(user.Links, shared) {
					errs <- fmt.Errorf("unexpected winner user: %+v", user)
					return
				}
				winners.Add(1)
				errs <- nil
			}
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
	if got := winners.Load(); got != 1 {
		t.Fatalf("winners = %d, want 1", got)
	}
	users, err := g.List(ctx, "t", 0)
	if err != nil || len(users) != 1 || len(users[0].Links) != 1 {
		t.Fatalf("List after concurrent dead-index creates = (%+v, %v), want 1 user with 1 link", users, err)
	}
	raw, err := base.Get(ctx, scopedNamespace, linkKey(shared))
	if err != nil || string(raw) != users[0].ID {
		t.Fatalf("reverse index = (%q, %v), want %q", raw, err, users[0].ID)
	}
	resolved, ok, err := g.Resolve(ctx, "t", shared.Platform, shared.Account, shared.UID)
	if err != nil || !ok || resolved.ID != users[0].ID {
		t.Fatalf("Resolve = (%+v, %v, %v), want %s", resolved, ok, err, users[0].ID)
	}
}
