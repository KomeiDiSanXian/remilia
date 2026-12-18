package identity

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// TestGraphSoakConcurrentConflictAndLinkContention 覆盖 identity 图并发争用：
// 1) 32 个 goroutine 同时为同一平台身份创建新用户，只允许 1 个成功，其余
// ErrLinkConflict；2) 32 个 goroutine 同时向同一 user 追加不同 link，CAS
// 重试后全部成功且无 link 丢失。不变量：最终用户数 1、link 数 33、所有
// link 均可 Resolve 到同一 user ID。
func TestGraphSoakConcurrentConflictAndLinkContention(t *testing.T) {
	ctx := context.Background()
	g := NewStoreGraph(state.NewMemory(), "t")
	const workers = 32
	shared := testLink("qq", "10001", "111")

	start := make(chan struct{})
	var winners atomic.Int32
	errs := make(chan error, workers)
	var winnerID string
	var winnerMu sync.Mutex
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			<-start
			user, err := g.Link(ctx, "t", "", shared)
			if errors.Is(err, ErrLinkConflict) {
				errs <- nil
				return
			}
			if err != nil {
				errs <- err
				return
			}
			winners.Add(1)
			winnerMu.Lock()
			winnerID = user.ID
			winnerMu.Unlock()
			errs <- nil
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("conflicting Link: %v", err)
		}
	}
	if winners.Load() != 1 {
		t.Fatalf("winners = %d, want 1", winners.Load())
	}
	list, err := g.List(ctx, "t", 0)
	if err != nil || len(list) != 1 {
		t.Fatalf("List after conflict soak = (%+v, %v), want 1 user", list, err)
	}
	if list[0].ID != winnerID || len(list[0].Links) != 1 {
		t.Fatalf("winner user = %+v, want id=%s with 1 link", list[0], winnerID)
	}

	start = make(chan struct{})
	errCh := make(chan error, workers)
	for i := range workers {
		wg.Go(func() {
			<-start
			link := testLink("telegram", "bot", fmt.Sprintf("u-%02d", i))
			_, err := g.Link(ctx, "t", winnerID, link)
			errCh <- err
		})
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("concurrent Link append: %v", err)
		}
	}
	final, ok, err := g.Get(ctx, "t", winnerID)
	if err != nil || !ok {
		t.Fatalf("Get final user = (%+v, %v, %v)", final, ok, err)
	}
	if len(final.Links) != workers+1 {
		t.Fatalf("links = %d, want %d", len(final.Links), workers+1)
	}
	if resolved, ok, err := g.Resolve(ctx, "t", shared.Platform, shared.Account, shared.UID); err != nil || !ok || resolved.ID != winnerID {
		t.Fatalf("Resolve shared link = (%+v, %v, %v), want %s", resolved, ok, err, winnerID)
	}
	if users, err := g.List(ctx, "t", 0); err != nil || len(users) != 1 {
		t.Fatalf("List = (%d, %v), want 1", len(users), err)
	}
}
