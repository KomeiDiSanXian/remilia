package runtime

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

// commitRecordSpool886 记录每次 Commit 调用，用于确定性观察 done 去重提交与
// 断言 in-flight/failed 期间没有发生提交，不依赖 Stats 轮询或 sleep。
type commitRecordSpool886 struct {
	*spool.Memory
	mu       sync.Mutex
	commits  map[transport.Receipt]int
	commitCh chan transport.Receipt
}

func newCommitRecordSpool886() *commitRecordSpool886 {
	return &commitRecordSpool886{
		Memory:   spool.NewMemory(),
		commits:  make(map[transport.Receipt]int),
		commitCh: make(chan transport.Receipt, 64),
	}
}

func (s *commitRecordSpool886) Commit(ctx context.Context, receipt transport.Receipt) error {
	if err := s.Memory.Commit(ctx, receipt); err != nil {
		return err
	}
	s.mu.Lock()
	s.commits[receipt]++
	s.mu.Unlock()
	s.commitCh <- receipt
	return nil
}

func (s *commitRecordSpool886) commitCount(receipt transport.Receipt) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.commits[receipt]
}

type claimObservation886 struct {
	key    string
	result state.ClaimResult
}

// observingClaimDedup886 转发 ClaimStatus 并同步记录每次 claim 结果，
// 同时通过嵌入 *state.MemoryDedup 保留 MarkClaimDone/MarkClaimFailed 能力。
type observingClaimDedup886 struct {
	*state.MemoryDedup
	results chan claimObservation886
}

func (d *observingClaimDedup886) ClaimStatus(ctx context.Context, key string, ttl time.Duration) (state.ClaimResult, error) {
	result, err := d.MemoryDedup.ClaimStatus(ctx, key, ttl)
	if err == nil {
		d.results <- claimObservation886{key: key, result: result}
	}
	return result, err
}

// legacyDedup886 故意只实现旧 state.DedupStore 两个方法，用于验证公开 API
// 兼容路径下 Claim=false 也被保守处理（不提交 spool，失败后可重放）。
type legacyDedup886 struct {
	inner *state.MemoryDedup
}

func (d *legacyDedup886) Claim(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	return d.inner.Claim(ctx, key, ttl)
}

func (d *legacyDedup886) Release(ctx context.Context, key string) error {
	return d.inner.Release(ctx, key)
}

func waitClaim886(t *testing.T, ch <-chan claimObservation886, what string) claimObservation886 {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case got := <-ch:
		return got
	case <-timer.C:
		t.Fatalf("timed out waiting for %s claim result (deadlock guard)", what)
		return claimObservation886{}
	}
}

func waitCommit886(t *testing.T, ch <-chan transport.Receipt, want transport.Receipt) {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case got := <-ch:
			if got == want {
				return
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for spool commit %q (deadlock guard)", want)
		}
	}
}

func waitRuntimeError886(t *testing.T, ch <-chan error, want error) {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case err := <-ch:
			if errors.Is(err, want) {
				return
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for runtime error %v (deadlock guard)", want)
		}
	}
}

func stopRuntime886(t *testing.T, rt *Runtime) {
	t.Helper()
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rt.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

// 回归 #886：重复投递命中 in_progress claim 时不得提交 spool；首个 handler
// 失败后 receipt 必须保持 pending，并在同 epoch 使用持久 dedup 重启后重新执行。
func TestRuntimeDuplicateInFlightClaimDoesNotCommitSpool886(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "dedup-inflight-886"}
	src := mock.NewSource(account)
	sp := newCommitRecordSpool886()
	dedup := &observingClaimDedup886{
		MemoryDedup: state.NewMemoryDedup(),
		results:     make(chan claimObservation886, 32),
	}
	handlerErr := errors.New("handler failed #886")
	errCh := make(chan error, 8)
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	releaseFirstHandler := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	sentinelHandled := make(chan struct{}, 4)
	var firstCalls atomic.Int32
	var sentinelCalls atomic.Int32
	rt, err := New(Config{
		Account: account,
		Sources: []transport.Source{src},
		Codec:   testCodec{},
		Spool:   sp,
		Dedup:   dedup,
		Epoch:   1,
		Handler: HandlerFunc(func(_ context.Context, e event.Event) error {
			if e.DedupKey == "r886" {
				if firstCalls.Add(1) == 1 {
					close(firstStarted)
					<-releaseFirst
					return handlerErr
				}
				return nil
			}
			sentinelCalls.Add(1)
			sentinelHandled <- struct{}{}
			return nil
		}),
		OnError: func(err error) {
			select {
			case errCh <- err:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		releaseFirstHandler()
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt.Stop(stopCtx)
	})

	wantKey := account.Key() + "/" + state.ClaimKey("r886", 1)
	if !src.Push(transport.Delivery{Receipt: "r886", Raw: transport.RawEvent{Payload: []byte("chat-1")}}) {
		t.Fatal("Push first r886 failed")
	}
	waitTestSignal(t, "first r886 handler start", firstStarted)
	firstClaim := waitClaim886(t, dedup.results, "first r886")
	if firstClaim.key != wantKey || !firstClaim.result.Acquired || firstClaim.result.State != state.ClaimStateInProgress {
		t.Fatalf("first claim = %+v (key %q), want acquired in_progress key %q", firstClaim.result, firstClaim.key, wantKey)
	}

	// 首个 handler 阻塞期间重复投递同一 receipt：ClaimStatus 返回 in_progress，
	// 修复前这里会立即 commit spool，导致后续 handler 失败时事件永久丢失。
	if !src.Push(transport.Delivery{Receipt: "r886", Raw: transport.RawEvent{Payload: []byte("chat-1")}}) {
		t.Fatal("Push duplicate r886 failed")
	}
	duplicateClaim := waitClaim886(t, dedup.results, "duplicate r886")
	if duplicateClaim.key != wantKey || duplicateClaim.result.Acquired || duplicateClaim.result.State != state.ClaimStateInProgress {
		t.Fatalf("duplicate in-flight claim = %+v (key %q), want non-acquired in_progress key %q",
			duplicateClaim.result, duplicateClaim.key, wantKey)
	}

	// 哨兵事件排在重复投递之后，其完成证明 dispatchOne 已处理完重复投递且未提交 r886。
	if !src.Push(transport.Delivery{Receipt: "r886-sentinel", Raw: transport.RawEvent{Payload: []byte("chat-sentinel")}}) {
		t.Fatal("Push sentinel failed")
	}
	sentinelClaim := waitClaim886(t, dedup.results, "sentinel")
	if sentinelClaim.result.State != state.ClaimStateInProgress || !sentinelClaim.result.Acquired {
		t.Fatalf("sentinel claim = %+v, want acquired in_progress", sentinelClaim.result)
	}
	waitTestSignal(t, "sentinel handler", sentinelHandled)
	waitCommit886(t, sp.commitCh, "r886-sentinel")
	if got := sp.commitCount("r886"); got != 0 {
		t.Fatalf("r886 spool commits while handler in flight = %d, want 0", got)
	}
	if stats := sp.Stats(); stats.Committed != 1 || stats.Pending != 1 {
		t.Fatalf("spool stats while handler in flight = %+v, want committed=1 (sentinel) pending=1 (r886)", stats)
	}
	if got := firstCalls.Load(); got != 1 {
		t.Fatalf("r886 handler calls while duplicate in flight = %d, want 1", got)
	}

	releaseFirstHandler()
	waitRuntimeError886(t, errCh, handlerErr)
	if got := sp.commitCount("r886"); got != 0 {
		t.Fatalf("r886 spool commits after handler failure = %d, want 0", got)
	}
	if stats := sp.Stats(); stats.Committed != 1 || stats.Pending != 1 {
		t.Fatalf("spool stats after handler failure = %+v, want committed=1 pending=1", stats)
	}
	if got := rt.Stats().HandlerErrors; got != 1 {
		t.Fatalf("handler errors = %d, want 1", got)
	}
	stopRuntime886(t, rt)

	// 同 epoch 重启并复用持久 spool 与 dedup：failed claim 必须允许重放执行。
	src2 := mock.NewSource(account)
	replayed := make(chan struct{}, 1)
	var replayCalls atomic.Int32
	rt2, err := New(Config{
		Account: account,
		Sources: []transport.Source{src2},
		Codec:   testCodec{},
		Spool:   sp,
		Dedup:   dedup,
		Epoch:   1,
		Handler: HandlerFunc(func(_ context.Context, e event.Event) error {
			if e.DedupKey != "r886" {
				return nil
			}
			replayCalls.Add(1)
			replayed <- struct{}{}
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("New restarted: %v", err)
	}
	if err := rt2.Start(ctx); err != nil {
		t.Fatalf("Start restarted: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt2.Stop(stopCtx)
	})
	replayClaim := waitClaim886(t, dedup.results, "same-epoch replay")
	if replayClaim.key != wantKey || !replayClaim.result.Acquired || replayClaim.result.State != state.ClaimStateInProgress {
		t.Fatalf("replay claim = %+v (key %q), want acquired in_progress key %q", replayClaim.result, replayClaim.key, wantKey)
	}
	waitTestSignal(t, "replayed r886 handler", replayed)
	waitCommit886(t, sp.commitCh, "r886")
	if got := replayCalls.Load(); got != 1 {
		t.Fatalf("replay handler calls = %d, want 1", got)
	}
	if got := firstCalls.Load(); got != 1 {
		t.Fatalf("original runtime handler calls = %d, want 1 (duplicate must not execute)", got)
	}
	if stats := sp.Stats(); stats.Committed != 2 || stats.Pending != 0 {
		t.Fatalf("spool stats after replay = %+v, want committed=2 pending=0", stats)
	}
	if got := sentinelCalls.Load(); got != 1 {
		t.Fatalf("sentinel calls = %d, want 1", got)
	}
}

// 回归 #886：handler 成功完成后重复投递（含同 epoch 重启后）只提交 spool，
// 不得再次执行 handler。
func TestRuntimeDuplicateAfterCompletedClaimSkipsHandler886(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "dedup-done-886"}
	src := mock.NewSource(account)
	sp := newCommitRecordSpool886()
	dedup := &observingClaimDedup886{
		MemoryDedup: state.NewMemoryDedup(),
		results:     make(chan claimObservation886, 32),
	}
	completeHandled := make(chan struct{}, 8)
	sentinelHandled := make(chan struct{}, 8)
	var completeCalls atomic.Int32
	var sentinelCalls atomic.Int32
	handler := HandlerFunc(func(_ context.Context, e event.Event) error {
		if e.DedupKey == "r886-complete" {
			completeCalls.Add(1)
			completeHandled <- struct{}{}
			return nil
		}
		sentinelCalls.Add(1)
		sentinelHandled <- struct{}{}
		return nil
	})
	rt, err := New(Config{
		Account: account,
		Sources: []transport.Source{src},
		Codec:   testCodec{},
		Spool:   sp,
		Dedup:   dedup,
		Epoch:   1,
		Handler: handler,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt.Stop(stopCtx)
	})

	wantKey := account.Key() + "/" + state.ClaimKey("r886-complete", 1)
	if !src.Push(transport.Delivery{Receipt: "r886-complete", Raw: transport.RawEvent{Payload: []byte("chat-1")}}) {
		t.Fatal("Push complete failed")
	}
	firstClaim := waitClaim886(t, dedup.results, "first complete")
	if firstClaim.key != wantKey || !firstClaim.result.Acquired || firstClaim.result.State != state.ClaimStateInProgress {
		t.Fatalf("first claim = %+v (key %q), want acquired in_progress", firstClaim.result, firstClaim.key)
	}
	waitTestSignal(t, "complete handler", completeHandled)
	waitCommit886(t, sp.commitCh, "r886-complete")
	if got := sp.commitCount("r886-complete"); got != 1 {
		t.Fatalf("initial complete commits = %d, want 1", got)
	}

	// 成功完成后重复投递：done 状态允许提交 spool，但不得重新执行 handler。
	if !src.Push(transport.Delivery{Receipt: "r886-complete", Raw: transport.RawEvent{Payload: []byte("chat-1")}}) {
		t.Fatal("Push duplicate complete failed")
	}
	doneClaim := waitClaim886(t, dedup.results, "duplicate complete")
	if doneClaim.key != wantKey || doneClaim.result.Acquired || doneClaim.result.State != state.ClaimStateDone {
		t.Fatalf("duplicate complete claim = %+v (key %q), want non-acquired done key %q",
			doneClaim.result, doneClaim.key, wantKey)
	}
	if !src.Push(transport.Delivery{Receipt: "r886-sentinel-1", Raw: transport.RawEvent{Payload: []byte("chat-s2")}}) {
		t.Fatal("Push sentinel 1 failed")
	}
	sentinelClaim := waitClaim886(t, dedup.results, "sentinel 1")
	if !sentinelClaim.result.Acquired || sentinelClaim.result.State != state.ClaimStateInProgress {
		t.Fatalf("sentinel 1 claim = %+v, want acquired in_progress", sentinelClaim.result)
	}
	waitTestSignal(t, "sentinel 1 handler", sentinelHandled)
	waitCommit886(t, sp.commitCh, "r886-sentinel-1")
	if got := sp.commitCount("r886-complete"); got != 2 {
		t.Fatalf("complete commits after in-process duplicate = %d, want 2 (initial + done commit)", got)
	}
	if got := completeCalls.Load(); got != 1 {
		t.Fatalf("complete handler calls after duplicate = %d, want 1", got)
	}
	if stats := sp.Stats(); stats.Committed != 2 || stats.Pending != 0 {
		t.Fatalf("spool stats after in-process duplicate = %+v, want committed=2 pending=0", stats)
	}
	stopRuntime886(t, rt)

	// 同 epoch 重启复用持久 dedup：done 终态必须跨重启保留，重复投递仍不执行。
	src2 := mock.NewSource(account)
	rt2, err := New(Config{
		Account: account,
		Sources: []transport.Source{src2},
		Codec:   testCodec{},
		Spool:   sp,
		Dedup:   dedup,
		Epoch:   1,
		Handler: handler,
	})
	if err != nil {
		t.Fatalf("New restarted: %v", err)
	}
	if err := rt2.Start(ctx); err != nil {
		t.Fatalf("Start restarted: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt2.Stop(stopCtx)
	})
	if !src2.Push(transport.Delivery{Receipt: "r886-complete", Raw: transport.RawEvent{Payload: []byte("chat-1")}}) {
		t.Fatal("Push duplicate complete after restart failed")
	}
	restartDoneClaim := waitClaim886(t, dedup.results, "restart duplicate complete")
	if restartDoneClaim.key != wantKey || restartDoneClaim.result.Acquired || restartDoneClaim.result.State != state.ClaimStateDone {
		t.Fatalf("restart duplicate claim = %+v (key %q), want non-acquired done key %q",
			restartDoneClaim.result, restartDoneClaim.key, wantKey)
	}
	if !src2.Push(transport.Delivery{Receipt: "r886-sentinel-2", Raw: transport.RawEvent{Payload: []byte("chat-s3")}}) {
		t.Fatal("Push sentinel 2 failed")
	}
	sentinel2Claim := waitClaim886(t, dedup.results, "sentinel 2")
	if !sentinel2Claim.result.Acquired || sentinel2Claim.result.State != state.ClaimStateInProgress {
		t.Fatalf("sentinel 2 claim = %+v, want acquired in_progress", sentinel2Claim.result)
	}
	waitTestSignal(t, "sentinel 2 handler", sentinelHandled)
	waitCommit886(t, sp.commitCh, "r886-sentinel-2")
	if got := sp.commitCount("r886-complete"); got != 3 {
		t.Fatalf("complete commits after same-epoch restart duplicate = %d, want 3", got)
	}
	if got := completeCalls.Load(); got != 1 {
		t.Fatalf("complete handler calls after same-epoch restart duplicate = %d, want 1", got)
	}
	if stats := sp.Stats(); stats.Committed != 3 || stats.Pending != 0 {
		t.Fatalf("spool stats after same-epoch restart duplicate = %+v, want committed=3 pending=0", stats)
	}
	if got := sentinelCalls.Load(); got != 2 {
		t.Fatalf("sentinel handler calls = %d, want 2", got)
	}
}

// 回归 #886：仅实现旧 state.DedupStore 的存储无法证明 done，Claim=false 也必须
// 保守保持 pending（不得提交），handler 失败经 Release 后同 epoch 重启可重放。
func TestRuntimeLegacyDedupFalseClaimDoesNotCommitSpool886(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "dedup-legacy-886"}
	src := mock.NewSource(account)
	sp := newCommitRecordSpool886()
	dedup := &legacyDedup886{inner: state.NewMemoryDedup()}
	handlerErr := errors.New("legacy handler failed #886")
	errCh := make(chan error, 8)
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	releaseFirstHandler := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	sentinelHandled := make(chan struct{}, 4)
	var firstCalls atomic.Int32
	rt, err := New(Config{
		Account: account,
		Sources: []transport.Source{src},
		Codec:   testCodec{},
		Spool:   sp,
		Dedup:   dedup,
		Epoch:   1,
		Handler: HandlerFunc(func(_ context.Context, e event.Event) error {
			if e.DedupKey == "r886-legacy" {
				if firstCalls.Add(1) == 1 {
					close(firstStarted)
					<-releaseFirst
					return handlerErr
				}
				return nil
			}
			sentinelHandled <- struct{}{}
			return nil
		}),
		OnError: func(err error) {
			select {
			case errCh <- err:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		releaseFirstHandler()
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt.Stop(stopCtx)
	})
	if !src.Push(transport.Delivery{Receipt: "r886-legacy", Raw: transport.RawEvent{Payload: []byte("chat-1")}}) {
		t.Fatal("Push legacy failed")
	}
	waitTestSignal(t, "legacy handler start", firstStarted)
	if !src.Push(transport.Delivery{Receipt: "r886-legacy", Raw: transport.RawEvent{Payload: []byte("chat-1")}}) {
		t.Fatal("Push legacy duplicate failed")
	}
	if !src.Push(transport.Delivery{Receipt: "r886-legacy-sentinel", Raw: transport.RawEvent{Payload: []byte("chat-2")}}) {
		t.Fatal("Push legacy sentinel failed")
	}
	waitTestSignal(t, "legacy sentinel handler", sentinelHandled)
	waitCommit886(t, sp.commitCh, "r886-legacy-sentinel")
	if got := sp.commitCount("r886-legacy"); got != 0 {
		t.Fatalf("legacy r886 commits while handler in flight = %d, want 0", got)
	}
	if stats := sp.Stats(); stats.Committed != 1 || stats.Pending != 1 {
		t.Fatalf("legacy spool stats while handler in flight = %+v, want committed=1 pending=1", stats)
	}
	releaseFirstHandler()
	waitRuntimeError886(t, errCh, handlerErr)
	if got := sp.commitCount("r886-legacy"); got != 0 {
		t.Fatalf("legacy r886 commits after failure = %d, want 0", got)
	}
	stopRuntime886(t, rt)

	src2 := mock.NewSource(account)
	replayed := make(chan struct{}, 1)
	rt2, err := New(Config{
		Account: account,
		Sources: []transport.Source{src2},
		Codec:   testCodec{},
		Spool:   sp,
		Dedup:   dedup,
		Epoch:   1,
		Handler: HandlerFunc(func(_ context.Context, e event.Event) error {
			if e.DedupKey == "r886-legacy" {
				replayed <- struct{}{}
			}
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("New legacy restarted: %v", err)
	}
	if err := rt2.Start(ctx); err != nil {
		t.Fatalf("Start legacy restarted: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt2.Stop(stopCtx)
	})
	waitTestSignal(t, "legacy replayed handler", replayed)
	waitCommit886(t, sp.commitCh, "r886-legacy")
	if got := firstCalls.Load(); got != 1 {
		t.Fatalf("legacy handler calls before restart = %d, want 1", got)
	}
	if stats := sp.Stats(); stats.Committed != 2 || stats.Pending != 0 {
		t.Fatalf("legacy spool stats after replay = %+v, want committed=2 pending=0", stats)
	}
}
