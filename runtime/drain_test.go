package runtime

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/lease/filelease"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

// drainCodec 是 drain 测试的最小 codec。
type drainCodec struct{}

func (drainCodec) Decode(d transport.Delivery) (event.Event, error) {
	return event.Event{
		ID:       string(d.Receipt),
		DedupKey: string(d.Receipt),
		Kind:     event.KindGroupMessage,
		Chat:     event.Chat{ID: "chat-1"},
	}, nil
}

func (drainCodec) Encode(effect.Effect) (transport.RawCommand, error) {
	return transport.RawCommand{}, nil
}

// effectRecorder 记录 outbox 实际发送的效果。
type effectRecorder struct {
	mu      sync.Mutex
	effects []effect.Effect
}

func (r *effectRecorder) send(_ context.Context, e effect.Effect) error {
	r.mu.Lock()
	r.effects = append(r.effects, e)
	r.mu.Unlock()
	return nil
}

func (r *effectRecorder) snapshot() []effect.Effect {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]effect.Effect(nil), r.effects...)
}

func (r *effectRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.effects)
}

func (r *effectRecorder) keys() map[string]int {
	out := make(map[string]int)
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.effects {
		out[e.DedupKey]++
	}
	return out
}

func waitRecorder(t *testing.T, rec *effectRecorder, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if rec.count() >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("effects = %d, want %d", rec.count(), want)
}

// newDrainRuntime 构造一个 handler 直接 Emit 效果的运行时。
func newDrainRuntime(t *testing.T, account identity.AccountRef, sp *spool.Memory, src *mock.Source, rec *effectRecorder) *Runtime {
	t.Helper()
	outbox, err := effect.NewMemoryOutbox(context.Background(), effect.OutboxConfig{
		Workers: 4,
		Send:    rec.send,
	})
	if err != nil {
		t.Fatalf("NewMemoryOutbox: %v", err)
	}
	var rt *Runtime
	handler := HandlerFunc(func(ctx context.Context, e event.Event) error {
		return rt.Emit(ctx, effect.Effect{
			ID:       "eff-" + e.DedupKey,
			DedupKey: "eff-" + e.DedupKey,
			ShardKey: "s",
			Chat:     e.Chat,
			Action:   effect.ActionSend,
		})
	})
	rt, err = New(Config{
		Account:     account,
		Sources:     []transport.Source{src},
		Codec:       drainCodec{},
		Spool:       sp,
		Outbox:      outbox,
		CloseOutbox: true,
		Handler:     handler,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt.Stop(ctx)
		_ = outbox.Close(context.Background())
	})
	return rt
}

// TestRuntimeDrainSettlesInFlightEffects 覆盖 drain 的核心顺序：停止 intake 后
// 已 append 的事件仍会执行并发送效果，spool pending 归零后 Drain 才返回。
// #729 迁移到 synctest，用 Wait 取代真实时间轮询。
func TestRuntimeDrainSettlesInFlightEffects(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "drain"}
		src := mock.NewSource(account)
		sp := spool.NewMemory()
		rec := &effectRecorder{}
		rt := newDrainRuntime(t, account, sp, src, rec)
		if err := rt.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		for i := range 3 {
			if !src.Push(transport.Delivery{Receipt: transport.Receipt(fmt.Sprintf("r%d", i)), Raw: transport.RawEvent{Payload: []byte("ping")}}) {
				t.Fatalf("push r%d failed", i)
			}
		}
		synctest.Wait()
		if got := rec.count(); got != 3 {
			t.Fatalf("effects = %d, want 3", got)
		}

		res, err := rt.Drain(ctx)
		if err != nil {
			t.Fatalf("Drain: %v", err)
		}
		if res.Phase != DrainPhaseDrained || res.Reason != lease.ReasonDrained {
			t.Fatalf("drain result = %+v", res)
		}
		if res.SpoolPending != 0 || res.OutboxPending != 0 {
			t.Fatalf("drain pending = spool %d outbox %d", res.SpoolPending, res.OutboxPending)
		}
		if got := sp.Stats().Pending; got != 0 {
			t.Fatalf("spool pending = %d, want 0", got)
		}
		if got := rec.count(); got != 3 {
			t.Fatalf("effects = %d, want 3", got)
		}
		// 同一 chat 的事件串行处理，outbox 同 shard FIFO：效果顺序必须与事件顺序一致。
		effects := rec.snapshot()
		for i, e := range effects {
			if want := fmt.Sprintf("eff-r%d", i); e.DedupKey != want {
				t.Fatalf("effect[%d] = %s, want %s", i, e.DedupKey, want)
			}
		}
		if rt.Ready() {
			t.Fatal("draining runtime must not be Ready")
		}
		if err := rt.Stop(ctx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if got := rt.DrainPhase(); got != DrainPhaseStopped {
			t.Fatalf("phase after Stop = %s", got)
		}
	})
}

// TestRuntimeDrainCompletesWithConcurrentWALDuplicateReceipt 覆盖 #350 的
// runtime 验收：并发同 receipt Append 写入 WAL 后，重放由 runtime 处理并提交，
// Drain 必须等待 Pending 归零并正常完成，而不是卡在 ErrDrainIncomplete。
func TestRuntimeDrainCompletesWithConcurrentWALDuplicateReceipt(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	sp, err := wal.Open(t.TempDir())
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer sp.Close()

	const workers = 8
	start := make(chan struct{})
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			<-start
			_, err := sp.Append(ctx, transport.Delivery{
				Receipt: "dup",
				Raw:     transport.RawEvent{Payload: []byte("chat-1")},
			})
			if err != nil {
				errs <- err
			}
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent WAL Append: %v", err)
	}
	if stats := sp.Stats(); stats.Appended != 1 || stats.Pending != 1 {
		t.Fatalf("WAL stats after concurrent append = %+v, want appended=1 pending=1", stats)
	}

	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "wal-drain"}
	src := mock.NewSource(account)
	rt, err := New(Config{
		Account: account,
		Sources: []transport.Source{src},
		Codec:   drainCodec{},
		Spool:   sp,
		Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	res, err := rt.Drain(ctx)
	if err != nil {
		t.Fatalf("Drain failed: %v", err)
	}
	if res.Phase != DrainPhaseDrained || res.SpoolPending != 0 {
		t.Fatalf("drain result = %+v, want drained with spool pending 0", res)
	}
	if stats := sp.Stats(); stats.Pending != 0 || stats.Committed < 1 {
		t.Fatalf("WAL stats after drain = %+v, want pending=0 committed>=1", stats)
	}
	if err := rt.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

// TestRuntimeDrainContextExpiry 覆盖 ctx 到期：返回类型化错误、保留 partial
// drain 状态，并且运行时仍然可以被 Stop。#729 迁移到 synctest，50ms 期限由
// 虚拟时钟确定性触发。
func TestRuntimeDrainContextExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "ctx"}
		src := mock.NewSource(account)
		sp := spool.NewMemory()
		rec := &effectRecorder{}
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		var once sync.Once
		outbox, err := effect.NewMemoryOutbox(context.Background(), effect.OutboxConfig{
			Workers: 1,
			Send:    rec.send,
		})
		if err != nil {
			t.Fatalf("NewMemoryOutbox: %v", err)
		}
		var rt *Runtime
		rt, err = New(Config{
			Account:     account,
			Sources:     []transport.Source{src},
			Codec:       drainCodec{},
			Spool:       sp,
			Outbox:      outbox,
			CloseOutbox: true,
			Handler: HandlerFunc(func(ctx context.Context, e event.Event) error {
				once.Do(func() { started <- struct{}{} })
				<-release
				return rt.Emit(ctx, effect.Effect{
					ID: "eff", DedupKey: "eff", ShardKey: "s", Chat: e.Chat, Action: effect.ActionSend,
				})
			}),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		var releaseOnce sync.Once
		releaseHandler := func() { releaseOnce.Do(func() { close(release) }) }
		defer func() {
			releaseHandler()
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer stopCancel()
			_ = rt.Stop(stopCtx)
			_ = outbox.Close(context.Background())
		}()
		if err := rt.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if !src.Push(transport.Delivery{Receipt: "r1"}) {
			t.Fatal("push failed")
		}
		synctest.Wait()
		select {
		case <-started:
		default:
			t.Fatal("handler did not start")
		}

		drainCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		res, err := rt.Drain(drainCtx)
		if err == nil {
			t.Fatal("Drain should fail on ctx expiry")
		}
		if !errors.Is(err, ErrDrainIncomplete) {
			t.Fatalf("error = %v, want ErrDrainIncomplete", err)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want deadline exceeded", err)
		}
		var incomplete *DrainIncompleteError
		if !errors.As(err, &incomplete) || incomplete.Stage != DrainStageChats {
			t.Fatalf("incomplete = %+v", incomplete)
		}
		if res.Phase != DrainPhaseDraining {
			t.Fatalf("phase = %s, want draining", res.Phase)
		}
		if got := rt.DrainPhase(); got != DrainPhaseDraining {
			t.Fatalf("runtime phase = %s", got)
		}

		releaseHandler()
		retryCtx, retryCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer retryCancel()
		retry, err := rt.Drain(retryCtx)
		if err != nil {
			t.Fatalf("Drain retry: %v", err)
		}
		if retry.Phase != DrainPhaseDrained {
			t.Fatalf("retry phase = %s", retry.Phase)
		}
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer stopCancel()
		if err := rt.Stop(stopCtx); err != nil {
			t.Fatalf("Stop after incomplete drain: %v", err)
		}
		if got := rec.count(); got != 1 {
			t.Fatalf("effects = %d, want 1", got)
		}
		if got := sp.Stats().Pending; got != 0 {
			t.Fatalf("spool pending = %d after Stop", got)
		}
	})
}

// newHandoverManager 构造使用共享 spool 的 manager；每个节点有自己的 source。
func newHandoverManager(t *testing.T, leases lease.Assigner, account identity.AccountRef, sp spool.Spool, src *mock.Source, rec *effectRecorder, placement PlacementPolicy) *AccountManager {
	t.Helper()
	factory := func(ref identity.AccountRef) (*Runtime, error) {
		outbox, err := effect.NewMemoryOutbox(context.Background(), effect.OutboxConfig{
			Workers: 4,
			Send:    rec.send,
		})
		if err != nil {
			return nil, err
		}
		var rt *Runtime
		rt, err = New(Config{
			Account:     ref,
			Sources:     []transport.Source{src},
			Codec:       drainCodec{},
			Spool:       sp,
			Outbox:      outbox,
			CloseOutbox: true,
			Handler: HandlerFunc(func(ctx context.Context, e event.Event) error {
				return rt.Emit(ctx, effect.Effect{
					ID:       "eff-" + e.DedupKey,
					DedupKey: "eff-" + e.DedupKey,
					ShardKey: "s",
					Chat:     e.Chat,
					Action:   effect.ActionSend,
				})
			}),
		})
		return rt, err
	}
	m, err := NewAccountManager(ManagerConfig{
		Leases:        leases,
		LeaseTTL:      time.Minute,
		RenewInterval: 100 * time.Millisecond,
		NewRuntime:    factory,
		Placement:     placement,
	})
	if err != nil {
		t.Fatalf("NewAccountManager: %v", err)
	}
	return m
}

// releaseReasonLease 记录 Release 携带的原因，用于验证 drained handover 标记。
type releaseReasonLease struct {
	lease.Assigner
	mu      sync.Mutex
	reasons []string
}

func (l *releaseReasonLease) Release(ctx context.Context, in lease.Lease) error {
	l.mu.Lock()
	l.reasons = append(l.reasons, in.Reason)
	l.mu.Unlock()
	return l.Assigner.Release(ctx, in)
}

func (l *releaseReasonLease) lastReason() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.reasons) == 0 {
		return ""
	}
	return l.reasons[len(l.reasons)-1]
}

// TestDrainHandoverFileLease 覆盖两个节点使用文件租约时的立即接管：
// A drain 后 B 无需等待 TTL 即 Acquire；A 已提交的事件不会重复发送，
// B 会重放 drain 之后仍然 pending 的 spool 记录（at-least-once 窗口内）。
func TestDrainHandoverFileLease(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	dir := t.TempDir()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "handover"}
	leasesA, err := filelease.Open(filelease.Config{Dir: dir, Owner: "node-a"})
	if err != nil {
		t.Fatalf("lease A: %v", err)
	}
	defer leasesA.Close()
	leasesB, err := filelease.Open(filelease.Config{Dir: dir, Owner: "node-b"})
	if err != nil {
		t.Fatalf("lease B: %v", err)
	}
	defer leasesB.Close()

	sp := &drainCommitSignalSpool736{Memory: spool.NewMemory(), commits: make(chan transport.Receipt, 16)}
	rec := &effectRecorder{}
	sourceA := mock.NewSource(account)
	leasesARecord := &releaseReasonLease{Assigner: leasesA}
	mgrA := newHandoverManager(t, leasesARecord, account, sp, sourceA, rec, PlacementPolicy{})
	if err := mgrA.Start(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Start A: %v", err)
	}
	for i := range 4 {
		if !sourceA.Push(transport.Delivery{Receipt: transport.Receipt(fmt.Sprintf("a%d", i))}) {
			t.Fatalf("push a%d failed", i)
		}
	}
	waitRecorder(t, rec, 4)

	res, err := mgrA.Drain(ctx, account)
	if err != nil {
		t.Fatalf("Drain A: %v", err)
	}
	if res.Phase != DrainPhaseStopped || res.Epoch != 1 || res.NextEpoch != 2 {
		t.Fatalf("drain result = %+v", res)
	}
	if got := leasesARecord.lastReason(); got != lease.ReasonDrained {
		t.Fatalf("release reason = %q, want %q", got, lease.ReasonDrained)
	}
	if got := len(mgrA.Accounts()); got != 0 {
		t.Fatalf("A still owns %d accounts", got)
	}

	// 模拟 A 已落后于 intake：一条记录在 drain 之后才 durable 写入共享 spool。
	if _, err := sp.Append(ctx, transport.Delivery{Receipt: "pending-after-drain"}); err != nil {
		t.Fatalf("append pending: %v", err)
	}

	sourceB := mock.NewSource(account)
	mgrB := newHandoverManager(t, leasesB, account, sp, sourceB, rec, PlacementPolicy{})
	if err := mgrB.Start(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Start B: %v", err)
	}
	status := mgrB.Status()
	if len(status) != 1 || !status[0].Owned || status[0].Epoch != 2 {
		t.Fatalf("B status = %+v", status)
	}
	waitRecorder(t, rec, 5)
	keys := rec.keys()
	for i := range 4 {
		if keys[fmt.Sprintf("eff-a%d", i)] != 1 {
			t.Fatalf("effect eff-a%d count = %d, want exactly once", i, keys[fmt.Sprintf("eff-a%d", i)])
		}
	}
	if keys["eff-pending-after-drain"] != 1 {
		t.Fatalf("B did not replay pending spool: %v", keys)
	}
	// effect 发送可能早于 handler 的 spool.Commit；等待 pending-after-drain 的
	// commit 信号再断言 pending=0，避免异步提交窗口造成抖动。
	deadline := time.After(5 * time.Second)
	for {
		select {
		case receipt := <-sp.commits:
			if receipt == "pending-after-drain" {
				goto committed
			}
		case <-deadline:
			t.Fatalf("pending-after-drain was not committed, pending=%d", sp.Stats().Pending)
		}
	}
committed:
	for _, e := range rec.snapshot() {
		if e.DedupKey == "eff-pending-after-drain" && e.Epoch < 2 {
			t.Fatalf("successor effect epoch = %d, want >= 2", e.Epoch)
		}
	}
	if got := sp.Stats().Pending; got != 0 {
		t.Fatalf("spool pending = %d", got)
	}
	if err := mgrB.Stop(ctx); err != nil {
		t.Fatalf("Stop B: %v", err)
	}
}

// drainCommitSignalSpool736 在每次 spool.Commit 成功后发送 receipt，用于确定性等待
// 异步 handler 提交完成（避免用 effects 发送时间推断 spool pending）。
type drainCommitSignalSpool736 struct {
	*spool.Memory
	commits chan transport.Receipt
}

func (s *drainCommitSignalSpool736) Commit(ctx context.Context, receipt transport.Receipt) error {
	if err := s.Memory.Commit(ctx, receipt); err != nil {
		return err
	}
	s.commits <- receipt
	return nil
}

// appendSignalSpool 在共享 Memory 的第 target 次 append 完成后关闭 ch，
// 用于确定性等待全部事件 durable 写入，而不必等待 handler 全部落定。
type appendSignalSpool struct {
	*spool.Memory
	target uint64
	ch     chan struct{}
	once   sync.Once
}

func (s *appendSignalSpool) Append(ctx context.Context, d transport.Delivery) (spool.Stored, error) {
	stored, err := s.Memory.Append(ctx, d)
	if err == nil && s.Memory.Stats().Appended >= s.target {
		s.once.Do(func() { close(s.ch) })
	}
	return stored, err
}

// TestDrainDuringTraffic 覆盖 drain 期间的流量：所有已 append 的事件都必须
// 在 Drain 返回前处理并发出效果，spool pending 归零。#729 迁移到 synctest。
func TestDrainDuringTraffic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "traffic"}
		leases := lease.NewMemory()
		defer leases.Close()
		sp := &appendSignalSpool{Memory: spool.NewMemory(), target: 16, ch: make(chan struct{})}
		rec := &effectRecorder{}
		src := mock.NewSource(account)
		mgr := newHandoverManager(t, leases, account, sp, src, rec, PlacementPolicy{})
		defer func() {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer stopCancel()
			_ = mgr.Stop(stopCtx)
		}()
		if err := mgr.Start(ctx, []identity.AccountRef{account}); err != nil {
			t.Fatalf("Start: %v", err)
		}
		const total = 16
		for i := range total {
			if !src.Push(transport.Delivery{Receipt: transport.Receipt(fmt.Sprintf("r%d", i))}) {
				t.Fatalf("push r%d failed", i)
			}
		}
		// 等待所有事件 durable 写入 spool：drain 只保证已 append 的事件不丢。
		// 此时 handler 可能仍在处理剩余事件，Drain 会等待它们完成。
		select {
		case <-sp.ch:
		case <-time.After(15 * time.Second):
			t.Fatalf("spool appended = %d, want %d", sp.Stats().Appended, total)
		}
		// 在 handler 仍在处理剩余事件时开始 drain。
		res, err := mgr.Drain(ctx, account)
		if err != nil {
			t.Fatalf("Drain: %v", err)
		}
		if res.Phase != DrainPhaseStopped {
			t.Fatalf("result phase = %s", res.Phase)
		}
		if got := sp.Stats().Pending; got != 0 {
			t.Fatalf("spool pending = %d after drain", got)
		}
		keys := rec.keys()
		if len(keys) != total {
			t.Fatalf("effects = %d, want %d: %v", len(keys), total, keys)
		}
		for i := range total {
			if keys[fmt.Sprintf("eff-r%d", i)] != 1 {
				t.Fatalf("effect eff-r%d = %d, want 1", i, keys[fmt.Sprintf("eff-r%d", i)])
			}
		}
		if got := len(mgr.Accounts()); got != 0 {
			t.Fatalf("manager still owns %d accounts", got)
		}
		status := mgr.Status()
		if len(status) != 1 || status[0].Owned || status[0].Drain.Phase != DrainPhaseStopped {
			t.Fatalf("account status after drain = %+v", status)
		}
		metrics := mgr.DrainMetrics()
		stats, ok := metrics.Accounts[account.Key()]
		if !ok || stats.Handover["success"] != 1 {
			t.Fatalf("drain metrics = %+v", metrics)
		}
		if stats.DurationCount != 1 || len(stats.DurationBuckets) != len(DrainDurationBuckets) {
			t.Fatalf("duration stats = %+v", stats)
		}
	})
}

// TestManagerDrainNotOwned 覆盖未持有账号时的类型化错误。
func TestManagerDrainNotOwned(t *testing.T) {
	leases := lease.NewMemory()
	defer leases.Close()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "none"}
	sp := spool.NewMemory()
	rec := &effectRecorder{}
	mgr := newHandoverManager(t, leases, account, sp, mock.NewSource(account), rec, PlacementPolicy{})
	if _, err := mgr.Drain(t.Context(), account); !errors.Is(err, ErrNotOwned) {
		t.Fatalf("Drain = %v, want ErrNotOwned", err)
	}
}

// TestManagerDrainAll 覆盖 rolling drain：一个节点上的多个账号依次 drain。
func TestManagerDrainAll(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	leases := lease.NewMemory()
	defer leases.Close()
	accounts := []identity.AccountRef{
		{Tenant: "t", Platform: "p", Account: "a"},
		{Tenant: "t", Platform: "p", Account: "b"},
	}
	sources := map[string]*mock.Source{}
	factory := func(ref identity.AccountRef) (*Runtime, error) {
		src := mock.NewSource(ref)
		sources[ref.Key()] = src
		return New(Config{
			Account: ref,
			Sources: []transport.Source{src},
			Codec:   drainCodec{},
			Spool:   spool.NewMemory(),
			Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
		})
	}
	mgr, err := NewAccountManager(ManagerConfig{
		Leases:        leases,
		LeaseTTL:      time.Minute,
		RenewInterval: 100 * time.Millisecond,
		NewRuntime:    factory,
	})
	if err != nil {
		t.Fatalf("NewAccountManager: %v", err)
	}
	if err := mgr.Start(ctx, accounts); err != nil {
		t.Fatalf("Start: %v", err)
	}
	results, err := mgr.DrainAll(ctx)
	if err != nil {
		t.Fatalf("DrainAll: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("results = %+v", results)
	}
	for _, res := range results {
		if res.Phase != DrainPhaseStopped {
			t.Fatalf("result = %+v", res)
		}
	}
	if mgr.Draining() {
		t.Fatal("manager must not report draining after DrainAll")
	}
	if got := len(mgr.Accounts()); got != 0 {
		t.Fatalf("manager still owns %d accounts", got)
	}
	if err := mgr.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

// TestPlacementPolicyDecide 覆盖 affinity/anti-affinity/标签语义。
func TestPlacementPolicyDecide(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	other := identity.AccountRef{Tenant: "t2", Platform: "p", Account: "a"}
	tests := []struct {
		name   string
		policy PlacementPolicy
		acc    identity.AccountRef
		want   bool
		reason string
	}{
		{name: "zero policy allows", policy: PlacementPolicy{}, acc: account, want: true},
		{name: "node labels allow", policy: PlacementPolicy{NodeLabels: map[string]string{"zone": "a"}}, acc: account, want: true},
		{
			name:   "affinity tenant match",
			policy: PlacementPolicy{Affinity: []PlacementSelector{{Tenants: []string{"t"}}}},
			acc:    account,
			want:   true,
		},
		{
			name:   "affinity tenant mismatch",
			policy: PlacementPolicy{Affinity: []PlacementSelector{{Tenants: []string{"t"}}}},
			acc:    other,
			want:   false,
			reason: PlacementReasonAffinity,
		},
		{
			name:   "affinity node label mismatch",
			policy: PlacementPolicy{NodeLabels: map[string]string{"zone": "a"}, Affinity: []PlacementSelector{{MatchNodeLabels: map[string]string{"zone": "b"}}}},
			acc:    account,
			want:   false,
			reason: PlacementReasonAffinity,
		},
		{
			name: "affinity account label match",
			policy: PlacementPolicy{
				AccountLabels: map[string]map[string]string{account.Key(): {"tier": "hot"}},
				Affinity:      []PlacementSelector{{MatchAccountLabels: map[string]string{"tier": "hot"}}},
			},
			acc:  account,
			want: true,
		},
		{
			name: "affinity account label missing",
			policy: PlacementPolicy{
				Affinity: []PlacementSelector{{MatchAccountLabels: map[string]string{"tier": "hot"}}},
			},
			acc:    account,
			want:   false,
			reason: PlacementReasonAffinity,
		},
		{
			name: "anti-affinity account",
			policy: PlacementPolicy{
				AntiAffinity: []PlacementSelector{{Accounts: []string{account.Key()}}},
			},
			acc:    account,
			want:   false,
			reason: PlacementReasonAntiAffinity,
		},
		{
			name: "anti-affinity platform",
			policy: PlacementPolicy{
				AntiAffinity: []PlacementSelector{{Platforms: []string{"p"}}},
			},
			acc:    account,
			want:   false,
			reason: PlacementReasonAntiAffinity,
		},
		{
			name: "anti-affinity other account keeps",
			policy: PlacementPolicy{
				AntiAffinity: []PlacementSelector{{Accounts: []string{other.Key()}}},
			},
			acc:  account,
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			decision := tt.policy.Decide(tt.acc)
			if decision.Allowed != tt.want || decision.Reason != tt.reason {
				t.Fatalf("Decide = %+v, want allowed=%v reason=%q", decision, tt.want, tt.reason)
			}
		})
	}
}

// TestPlacementPolicySelectCapacity 覆盖容量上限与已持有账号占位。
func TestPlacementPolicySelectCapacity(t *testing.T) {
	accounts := []identity.AccountRef{
		{Tenant: "t", Platform: "p", Account: "a"},
		{Tenant: "t", Platform: "p", Account: "b"},
		{Tenant: "t", Platform: "p", Account: "c"},
	}
	policy := PlacementPolicy{Capacity: 2}
	selected, skipped := policy.Select(accounts, nil)
	if len(selected) != 2 || len(skipped) != 1 {
		t.Fatalf("selected = %+v skipped = %+v", selected, skipped)
	}
	if skipped[0].Account.Key() != "t/p/c" || skipped[0].Reason != PlacementReasonCapacity {
		t.Fatalf("skip = %+v", skipped[0])
	}

	selected, skipped = policy.Select(accounts, map[string]bool{"t/p/b": true})
	if len(selected) != 2 || len(skipped) != 1 {
		t.Fatalf("selected = %+v skipped = %+v", selected, skipped)
	}
	if selected[0].Key() != "t/p/a" || selected[1].Key() != "t/p/b" {
		t.Fatalf("selected = %+v, want a+b", selected)
	}
	if skipped[0].Account.Key() != "t/p/c" {
		t.Fatalf("skipped = %+v, want c", skipped)
	}

	// 已持有的账号不受 affinity 影响，也不会被驱逐。
	owned := map[string]bool{"t/p/b": true}
	policy = PlacementPolicy{Affinity: []PlacementSelector{{Accounts: []string{"t/p/a"}}}}
	selected, _ = policy.Select(accounts, owned)
	if len(selected) != 2 || selected[1].Key() != "t/p/b" {
		t.Fatalf("owned account must stay selected: %+v", selected)
	}
}

// TestManagerPlacementFiltersStart 覆盖 Manager 应用放置策略：被跳过的账号
// 不抢租约，Status 暴露原因，另一个允许的节点可以立即接管。
func TestManagerPlacementFiltersStart(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "placement"}
	leases := lease.NewMemory()
	defer leases.Close()
	sp := spool.NewMemory()
	var skipped []PlacementSkip
	var mu sync.Mutex
	factory := func(ref identity.AccountRef) (*Runtime, error) {
		return New(Config{
			Account: ref,
			Sources: []transport.Source{mock.NewSource(ref)},
			Codec:   drainCodec{},
			Spool:   sp,
			Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
		})
	}
	policy := PlacementPolicy{AntiAffinity: []PlacementSelector{{Tenants: []string{"t"}}}}
	mgr, err := NewAccountManager(ManagerConfig{
		Leases:        leases,
		LeaseTTL:      time.Minute,
		RenewInterval: 30 * time.Second,
		NewRuntime:    factory,
		Placement:     policy,
		OnPlacementSkip: func(account identity.AccountRef, reason string) {
			mu.Lock()
			skipped = append(skipped, PlacementSkip{Account: account, Reason: reason})
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewAccountManager: %v", err)
	}
	if err := mgr.Start(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if got := len(mgr.Accounts()); got != 0 {
		t.Fatalf("skipped account was acquired: %d", got)
	}
	status := mgr.Status()
	if len(status) != 1 || status[0].Placement.Allowed || status[0].Placement.Reason != PlacementReasonAntiAffinity {
		t.Fatalf("status = %+v", status)
	}
	mu.Lock()
	gotSkips := append([]PlacementSkip(nil), skipped...)
	mu.Unlock()
	if len(gotSkips) != 1 || gotSkips[0].Reason != PlacementReasonAntiAffinity {
		t.Fatalf("skips = %+v", gotSkips)
	}

	// 另一个没有 anti-affinity 的节点可以拿到租约。
	mgr2, err := NewAccountManager(ManagerConfig{Leases: leases, LeaseTTL: time.Minute, RenewInterval: 30 * time.Second, NewRuntime: factory})
	if err != nil {
		t.Fatalf("NewAccountManager 2: %v", err)
	}
	if err := mgr2.Start(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Start 2: %v", err)
	}
	if got := len(mgr2.Accounts()); got != 1 {
		t.Fatalf("node 2 owns %d accounts, want 1", got)
	}
	if err := mgr2.Stop(ctx); err != nil {
		t.Fatalf("Stop 2: %v", err)
	}
}

// TestManagerResumeDrainedAccount 覆盖 drain 后 Reconcile 不再重抢，Resume 后恢复。
func TestManagerResumeDrainedAccount(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "resume"}
	leases := lease.NewMemory()
	defer leases.Close()
	sp := spool.NewMemory()
	rec := &effectRecorder{}
	mgr := newHandoverManager(t, leases, account, sp, mock.NewSource(account), rec, PlacementPolicy{})
	if err := mgr.Start(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := mgr.Drain(ctx, account); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	// Reconcile 不应把 drain 过的账号重新抢回来。
	if err := mgr.Reconcile(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if got := len(mgr.Accounts()); got != 0 {
		t.Fatalf("Reconcile re-acquired drained account: %d", got)
	}
	mgr.Resume(account)
	if err := mgr.Reconcile(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Reconcile after Resume: %v", err)
	}
	if got := len(mgr.Accounts()); got != 1 {
		t.Fatalf("Resume did not re-acquire: %d", got)
	}
	if err := mgr.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

// TestManagerDrainingFlag 覆盖插件 draining 服务读取的状态。#729 迁移到 synctest。
func TestManagerDrainingFlag(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "flag"}
		leases := lease.NewMemory()
		defer leases.Close()
		sp := spool.NewMemory()
		rec := &effectRecorder{}
		started := make(chan struct{}, 1)
		releaseCh := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseCh) }) }
		factory := func(ref identity.AccountRef) (*Runtime, error) {
			outbox, err := effect.NewMemoryOutbox(context.Background(), effect.OutboxConfig{Workers: 1, Send: rec.send})
			if err != nil {
				return nil, err
			}
			return New(Config{
				Account:     ref,
				Sources:     []transport.Source{mock.NewSource(ref)},
				Codec:       drainCodec{},
				Spool:       sp,
				Outbox:      outbox,
				CloseOutbox: true,
				Handler: HandlerFunc(func(ctx context.Context, e event.Event) error {
					select {
					case started <- struct{}{}:
					default:
					}
					<-releaseCh
					return nil
				}),
			})
		}
		mgr, err := NewAccountManager(ManagerConfig{
			Leases: leases, LeaseTTL: time.Minute, RenewInterval: 100 * time.Millisecond, NewRuntime: factory,
		})
		if err != nil {
			t.Fatalf("NewAccountManager: %v", err)
		}
		defer func() {
			release()
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer stopCancel()
			_ = mgr.Stop(stopCtx)
		}()
		if err := mgr.Start(ctx, []identity.AccountRef{account}); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if mgr.Draining() {
			t.Fatal("manager reports draining before drain")
		}
		if !injectPush(t, mgr) {
			t.Fatal("push failed")
		}
		synctest.Wait()
		select {
		case <-started:
		default:
			t.Fatal("handler did not start")
		}
		drainStarted := make(chan struct{})
		var drainStartedOnce sync.Once
		mgr.mu.Lock()
		for _, entry := range mgr.entries {
			entry.rt.drainStageHook = func(stage string) {
				if stage == DrainStageSources {
					drainStartedOnce.Do(func() { close(drainStarted) })
				}
			}
		}
		mgr.mu.Unlock()
		drainDone := make(chan error, 1)
		go func() {
			drainCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err := mgr.Drain(drainCtx, account)
			drainDone <- err
		}()
		synctest.Wait()
		select {
		case <-drainStarted:
		default:
			t.Fatal("manager drain did not start (deadlock guard)")
		}
		if !mgr.Draining() {
			t.Fatal("manager did not report draining once drain started")
		}
		release()
		synctest.Wait()
		select {
		case err := <-drainDone:
			if err != nil {
				t.Fatalf("Drain: %v", err)
			}
		default:
			t.Fatal("Drain did not return")
		}
		if mgr.Draining() {
			t.Fatal("manager still reports draining after Drain")
		}
	})
}

// injectPush 向 manager 当前持有的运行时 source 推送一条记录。
func injectPush(t *testing.T, mgr *AccountManager) bool {
	t.Helper()
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	for _, entry := range mgr.entries {
		if len(entry.rt.cfg.Sources) == 0 {
			continue
		}
		src, ok := entry.rt.cfg.Sources[0].(*mock.Source)
		if !ok {
			continue
		}
		return src.Push(transport.Delivery{Receipt: "flag-r1"})
	}
	return false
}

var _ = atomic.Int64{}
