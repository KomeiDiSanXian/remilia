package egress

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// requeueGateSink 在 release 关闭前阻塞首次投递；delivered 通道提供确定性
// 完成信号，不依赖轮询计时。release 为 nil 时直接投递。
type requeueGateSink struct {
	release   <-chan struct{}
	started   chan struct{}
	delivered chan string
	once      sync.Once
}

func newRequeueGateSink(release <-chan struct{}) *requeueGateSink {
	return &requeueGateSink{
		release:   release,
		started:   make(chan struct{}),
		delivered: make(chan string, 8),
	}
}

func (s *requeueGateSink) Deliver(ctx context.Context, d Delivery) error {
	s.once.Do(func() { close(s.started) })
	if s.release != nil {
		select {
		case <-s.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.delivered <- d.Envelope.ID
	return nil
}

func (s *requeueGateSink) Close(context.Context) error { return nil }

func (s *requeueGateSink) nextIDs(t *testing.T, count int) []string {
	t.Helper()
	out := make([]string, 0, count)
	for range count {
		select {
		case id := <-s.delivered:
			out = append(out, id)
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for delivery %d of %d (got %v)", len(out)+1, count, out)
		}
	}
	return out
}

// TestImportRequeueKeepsUndeliveredOnFullQueue 覆盖 #378：队列容量为 1、
// worker 阻塞时导入 3 个 requeue 信封，不能经 DropOldest/DropNewest 丢弃，
// requeue 文件只能移除已入队条目；重启后剩余条目必须完整恢复。
func TestImportRequeueKeepsUndeliveredOnFullQueue(t *testing.T) {
	ctx := context.Background()
	ids := []string{"e1", "e2", "e3"}
	for _, policy := range []DropPolicy{DropOldest, DropNewest} {
		t.Run(string(policy), func(t *testing.T) {
			// #729：在叶子子测试回调内建立 synctest bubble，使用虚拟时钟与
			// 持久阻塞屏障验证重试/关闭宽限定时器，不依赖真实时间。
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				store, err := OpenDLQ(dir)
				if err != nil {
					t.Fatalf("OpenDLQ: %v", err)
				}
				for _, id := range ids {
					appendTestRecord(t, store, "sub", id)
				}
				for _, id := range ids {
					if _, err := store.Requeue(ctx, "sub", id); err != nil {
						t.Fatalf("Requeue(%s): %v", id, err)
					}
				}
				if requeued, err := store.Requeued("sub"); err != nil || len(requeued) != len(ids) {
					t.Fatalf("initial requeue file = %d entries, %v; want %d", len(requeued), err, len(ids))
				}

				release := make(chan struct{})
				var releaseOnce sync.Once
				releaseSink := func() { releaseOnce.Do(func() { close(release) }) }
				defer releaseSink()
				gate := newRequeueGateSink(release)
				sub := testSubscription("sub")
				sub.Timeout = 10 * time.Second
				cfg := Config{
					Enabled:       true,
					QueueSize:     1,
					Workers:       1,
					DropPolicy:    policy,
					DLQDir:        dir,
					Subscriptions: []Subscription{sub},
				}
				d, err := New(cfg, WithSinkFactory(func(Subscription) (Sink, error) {
					return gate, nil
				}))
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				t.Cleanup(func() {
					releaseSink()
					closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					_ = d.Close(closeCtx)
				})
				select {
				case <-gate.started:
				case <-time.After(3 * time.Second):
					t.Fatal("first requeued delivery never started")
				}

				st := statsFor(d, "sub")
				if st.Dropped != 0 {
					t.Fatalf("dropped = %d, want 0 on requeue import (policy=%s)", st.Dropped, policy)
				}
				remaining, err := store.Requeued("sub")
				if err != nil {
					t.Fatalf("Requeued while blocked: %v", err)
				}
				if len(remaining) < 1 || len(remaining) > 2 {
					t.Fatalf("retained requeued entries = %d, want 1..2 with capacity 1 and one blocked worker", len(remaining))
				}
				consumed := len(ids) - len(remaining)
				for i, env := range remaining {
					if env.ID != ids[consumed+i] {
						t.Fatalf("retained[%d] = %q, want %q (retained must be suffix in order)", i, env.ID, ids[consumed+i])
					}
				}
				if records, err := store.List(ctx, "sub"); err != nil || len(records) != 0 {
					t.Fatalf("dlq records while blocked = %+v, %v; want none", records, err)
				}

				// 解除阻塞后已入队条目全部送达；保留条目仍留在 requeue 文件。
				releaseSink()
				closeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				if err := d.Close(closeCtx); err != nil {
					cancel()
					t.Fatalf("Close: %v", err)
				}
				cancel()
				if st := statsFor(d, "sub"); st.Delivered != uint64(consumed) || st.Dropped != 0 {
					t.Fatalf("first run stats = %+v, want delivered=%d dropped=0", st, consumed)
				}
				firstRun := gate.nextIDs(t, consumed)
				for i, id := range firstRun {
					if id != ids[i] {
						t.Fatalf("first run delivery[%d] = %q, want %q", i, id, ids[i])
					}
				}
				remainingAfter, err := store.Requeued("sub")
				if err != nil {
					t.Fatalf("Requeued after drain: %v", err)
				}
				if len(remainingAfter) != len(remaining) {
					t.Fatalf("retained entries after drain = %d, want %d", len(remainingAfter), len(remaining))
				}
				for i := range remainingAfter {
					if remainingAfter[i].ID != remaining[i].ID {
						t.Fatalf("retained[%d] changed after drain: %q -> %q", i, remaining[i].ID, remainingAfter[i].ID)
					}
				}

				// 从同一 requeue 文件重建订阅，直到剩余条目全部恢复。
				delivered := append([]string(nil), firstRun...)
				pendingEnvelopes := remainingAfter
				for len(pendingEnvelopes) > 0 {
					sink := newRequeueGateSink(nil)
					d2, err := New(cfg, WithSinkFactory(func(Subscription) (Sink, error) {
						return sink, nil
					}))
					if err != nil {
						t.Fatalf("New recovery dispatcher: %v", err)
					}
					t.Cleanup(func() {
						closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
						defer cancel()
						_ = d2.Close(closeCtx)
					})
					after, err := store.Requeued("sub")
					if err != nil {
						_ = d2.Close(context.Background())
						t.Fatalf("Requeued after recovery New: %v", err)
					}
					wantThisRun := len(pendingEnvelopes) - len(after)
					if wantThisRun <= 0 {
						_ = d2.Close(context.Background())
						t.Fatalf("recovery import made no progress: pending=%d after=%d", len(pendingEnvelopes), len(after))
					}
					recovered := sink.nextIDs(t, wantThisRun)
					closeCtx2, cancel2 := context.WithTimeout(ctx, 5*time.Second)
					if err := d2.Close(closeCtx2); err != nil {
						cancel2()
						t.Fatalf("Close recovery dispatcher: %v", err)
					}
					cancel2()
					if st := statsFor(d2, "sub"); st.Delivered != uint64(wantThisRun) || st.Dropped != 0 {
						t.Fatalf("recovery stats = %+v, want delivered=%d dropped=0", st, wantThisRun)
					}
					delivered = append(delivered, recovered...)
					pendingEnvelopes = after
				}
				if left, err := store.Requeued("sub"); err != nil || len(left) != 0 {
					t.Fatalf("requeue file after recovery = %+v, %v; want empty", left, err)
				}
				counts := make(map[string]int, len(ids))
				for _, id := range delivered {
					counts[id]++
				}
				for _, id := range ids {
					if counts[id] != 1 {
						t.Fatalf("delivery counts = %v, want %q delivered once (all=%v)", counts, id, delivered)
					}
				}
			})
		})
	}
}
