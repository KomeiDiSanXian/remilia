package runtime

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/qos"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

// TestChatRunnerBatchYieldKeepsNoisyChatBounded 覆盖 #241 的慢消费者：
// 一个 chat 有大量积压时，每轮最多处理 MaxBatch 条就重新排队，其他 chat 不会
// 排在这个 chat 的整个积压之后。
func TestChatRunnerBatchYieldKeepsNoisyChatBounded(t *testing.T) {
	const maxBatch = 2
	ctx := context.Background()
	var mu sync.Mutex
	var order []string
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	set := NewChatRunnerSetWithOptions(ctx, HandlerFunc(func(_ context.Context, e event.Event) error {
		once.Do(func() {
			close(started)
			<-release
		})
		mu.Lock()
		order = append(order, e.Chat.ID)
		mu.Unlock()
		return nil
	}), ChatRunnerOptions{Workers: 1, QueueSize: 64, MaxBatch: maxBatch}, nil)

	for i := range 20 {
		if err := set.Submit(ctx, chatEvent("noisy", uint64(i))); err != nil {
			t.Fatalf("Submit noisy #%d: %v", i, err)
		}
	}
	<-started
	if err := set.Submit(ctx, chatEvent("quiet", 1)); err != nil {
		t.Fatalf("Submit quiet: %v", err)
	}
	close(release)
	if err := set.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	pos := -1
	for i, chat := range order {
		if chat == "quiet" {
			pos = i
			break
		}
	}
	if pos < 0 {
		t.Fatalf("quiet chat was not handled: %v", order)
	}
	if bound := 1 + maxBatch; pos > bound {
		t.Fatalf("quiet chat handled at %d, bound is %d (order=%v)", pos, bound, order)
	}
}

// TestChatRunnerInteractiveBoundedUnderBulkLoad 覆盖 interactive 在实际积压前
// 的延迟上界，同时验证 bulk 不会被 4:1 权重永久饿死。
func TestChatRunnerInteractiveBoundedUnderBulkLoad(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var order []string
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	set := NewChatRunnerSetWithOptions(ctx, HandlerFunc(func(_ context.Context, e event.Event) error {
		once.Do(func() {
			close(started)
			<-release
		})
		mu.Lock()
		order = append(order, e.Chat.ID)
		mu.Unlock()
		return nil
	}), ChatRunnerOptions{Workers: 1, QueueSize: 128, MaxBatch: 1, InteractiveWeight: 4, BulkWeight: 1}, nil)

	if err := set.Submit(ctx, chatEvent("gate", 0)); err != nil {
		t.Fatalf("Submit gate: %v", err)
	}
	<-started
	for i := range 20 {
		if err := set.SubmitClass(ctx, qos.ClassBulk, chatEvent("bulk-"+itoa(i), uint64(i))); err != nil {
			t.Fatalf("Submit bulk #%d: %v", i, err)
		}
	}
	for i := range 4 {
		if err := set.SubmitClass(ctx, qos.ClassInteractive, chatEvent("interactive-"+itoa(i), uint64(i))); err != nil {
			t.Fatalf("Submit interactive #%d: %v", i, err)
		}
	}
	close(release)
	if err := set.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(order) != 25 {
		t.Fatalf("handled %d events, want 25: %v", len(order), order)
	}
	// 在途 gate 之后，稳定的 4:1 序列应是 4 个 interactive 再 1 个 bulk；
	// bulk 的等待上界因此是 interactiveWeight+bulkWeight 次选择。
	for i := 1; i <= 4; i++ {
		if order[i][:11] != "interactive" {
			t.Fatalf("order[%d] = %q, want interactive (order=%v)", i, order[i], order)
		}
	}
	if order[5][:4] != "bulk" {
		t.Fatalf("order[5] = %q, want bulk (order=%v)", order[5], order)
	}
}

// itoa 避免引入额外依赖；只用于测试里的 chat 名。
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [8]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// TestRuntimeQuotaReject 迁移到 synctest（#729）：虚拟时钟下配额令牌按事件
// 处理顺序确定性耗尽，用 Wait 取代真实时间轮询。
func TestRuntimeQuotaReject(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
		limiter, err := qos.NewLimiter(qos.Config{PerSecond: 1, Burst: 1})
		if err != nil {
			t.Fatalf("NewLimiter: %v", err)
		}
		src := mock.NewSource(account)
		sp := spool.NewMemory()
		var handled atomic.Int64
		var quotaErrs atomic.Int64
		rt, err := New(Config{
			Account:   account,
			Sources:   []transport.Source{src},
			Codec:     testCodec{},
			Spool:     sp,
			Handler:   HandlerFunc(func(context.Context, event.Event) error { handled.Add(1); return nil }),
			Quota:     limiter,
			QuotaMode: qos.OverQuotaReject,
			OnError: func(err error) {
				if errors.Is(err, qos.ErrQuotaExceeded) {
					quotaErrs.Add(1)
				}
			},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ctx := context.Background()
		if err := rt.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() { _ = rt.Stop(ctx) }()
		for i := range 3 {
			if !src.Push(transport.Delivery{Receipt: transport.Receipt("r" + itoa(i)), Raw: transport.RawEvent{Payload: []byte("chat")}}) {
				t.Fatal("Push failed")
			}
		}
		synctest.Wait()
		if quotaErrs.Load() < 2 {
			t.Fatalf("quota errors = %d, want >= 2", quotaErrs.Load())
		}
		if handled.Load() != 1 {
			t.Fatalf("handled = %d, want 1", handled.Load())
		}
		if got := rt.QoSStatus(); got.Throttled < 2 || got.ThrottledByReason["rate"] < 2 {
			t.Fatalf("QoS status = %+v", got)
		}
		if nacked := src.Nacked(); len(nacked) < 2 {
			t.Fatalf("nacked = %v, want >= 2", nacked)
		}
	})
}

// TestRuntimeQuotaWaitDoesNotDrop 迁移到 synctest（#729）：等待 quota 恢复的
// 事件在虚拟时钟推进后全部处理并提交，不依赖真实时间轮询。
func TestRuntimeQuotaWaitDoesNotDrop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
		limiter, err := qos.NewLimiter(qos.Config{PerSecond: 1000, Burst: 1})
		if err != nil {
			t.Fatalf("NewLimiter: %v", err)
		}
		src := mock.NewSource(account)
		sp := spool.NewMemory()
		var handled atomic.Int64
		var quotaErrs atomic.Int64
		handledCh := make(chan struct{}, 5)
		rt, err := New(Config{
			Account: account,
			Sources: []transport.Source{src},
			Codec:   testCodec{},
			Spool:   sp,
			Handler: HandlerFunc(func(context.Context, event.Event) error {
				handled.Add(1)
				handledCh <- struct{}{}
				return nil
			}),
			Quota:     limiter,
			QuotaMode: qos.OverQuotaWait,
			OnError: func(err error) {
				if errors.Is(err, qos.ErrQuotaExceeded) {
					quotaErrs.Add(1)
				}
			},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ctx := context.Background()
		if err := rt.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() { _ = rt.Stop(ctx) }()
		for i := range 5 {
			if !src.Push(transport.Delivery{Receipt: transport.Receipt("r" + itoa(i)), Raw: transport.RawEvent{Payload: []byte("chat")}}) {
				t.Fatal("Push failed")
			}
		}
		// 根 goroutine 阻塞等待处理信号时，bubble 会自动推进虚拟时钟触发
		// limiter 的等待计时器；time.After 仅作为虚拟死锁保护。
		timeout := time.After(5 * time.Second)
		for range 5 {
			select {
			case <-handledCh:
			case <-timeout:
				t.Fatal("timed out waiting for quota-waited handler (deadlock guard)")
			}
		}
		synctest.Wait()
		stats := sp.Stats()
		if handled.Load() != 5 || stats.Appended != 5 || stats.Committed != 5 {
			t.Fatalf("handled=%d appended=%d committed=%d, want 5", handled.Load(), stats.Appended, stats.Committed)
		}
		if quotaErrs.Load() != 0 {
			t.Fatalf("wait mode must not report quota errors, got %d", quotaErrs.Load())
		}
		status := rt.QoSStatus()
		if status.QuotaEnabled != true || status.Throttled == 0 {
			t.Fatalf("QoS status = %+v", status)
		}
		if status.QueueWaitCount == 0 || status.QueueAgeSeconds < 0 {
			t.Fatalf("queue wait histogram not observed: %+v", status)
		}
	})
}

// TestRuntimeQuotaSharedGuardedSpoolDirectAppend533 回归 #533：app 层先包装
// guard 并同时交给直接 append 适配器与 runtime 时，同一 receipt 不重复扣配额，
// 已接受事件会正常 dispatch/commit；webhook 直接 append 被 reject 时 limiter
// Stats 与 runtime QoSStatus/QoS 指标一致。
func TestRuntimeQuotaSharedGuardedSpoolDirectAppend533(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	for _, tc := range []struct {
		name      string
		mode      qos.OverQuota
		fixed     bool
		perSecond float64
	}{
		{name: "reject", mode: qos.OverQuotaReject, fixed: true, perSecond: 1},
		{name: "wait", mode: qos.OverQuotaWait, perSecond: 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
			var opts []qos.Option
			if tc.fixed {
				opts = append(opts, qos.WithClock(func() time.Time { return now }))
			}
			limiter, err := qos.NewLimiter(qos.Config{PerSecond: tc.perSecond, Burst: 1}, opts...)
			if err != nil {
				t.Fatalf("NewLimiter: %v", err)
			}
			inner := spool.NewMemory()
			guard := qos.GuardWithMode(inner, limiter, account, tc.mode)
			src := mock.NewSource(account)
			handled := make(chan struct{}, 1)
			rt, err := New(Config{
				Account:   account,
				Sources:   []transport.Source{src},
				Codec:     testCodec{},
				Spool:     guard,
				Handler:   HandlerFunc(func(context.Context, event.Event) error { handled <- struct{}{}; return nil }),
				Quota:     limiter,
				QuotaMode: tc.mode,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			ctx := context.Background()
			if err := rt.Start(ctx); err != nil {
				t.Fatalf("Start: %v", err)
			}
			t.Cleanup(func() {
				stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = rt.Stop(stopCtx)
			})
			// 模拟 webhook 适配器：先用共享 guard 直接持久化并扣一次配额。
			delivery := transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte("chat")}}
			if _, err := guard.Append(ctx, delivery); err != nil {
				t.Fatalf("adapter Append: %v", err)
			}
			if !src.Push(delivery) {
				t.Fatal("Push failed")
			}
			select {
			case <-handled:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for handler (deadlock guard)")
			}
			drainCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			res, err := rt.Drain(drainCtx)
			cancel()
			if err != nil {
				t.Fatalf("Drain: %v", err)
			}
			if res.SpoolPending != 0 {
				t.Fatalf("drain result = %+v, want spool pending 0", res)
			}
			stats := limiter.Stats(account)
			if stats.Allowed != 1 || stats.Throttled != 0 {
				t.Fatalf("limiter stats = %+v, want allowed=1 throttled=0", stats)
			}
			if got := inner.Stats(); got.Appended != 1 || got.Deduped != 1 || got.Committed != 1 || got.Pending != 0 {
				t.Fatalf("inner spool stats = %+v, want appended=1 deduped=1 committed=1 pending=0", got)
			}
			if got := rt.QoSStatus(); got.Throttled != 0 {
				t.Fatalf("QoS status after accepted event = %+v, want no throttle", got)
			}
			if tc.mode == qos.OverQuotaReject {
				// 新 receipt 直接 append 被拒：Stats 与 runtime 指标同步为 1。
				_, err := guard.Append(ctx, transport.Delivery{Receipt: "r2", Raw: transport.RawEvent{Payload: []byte("chat")}})
				if !errors.Is(err, qos.ErrQuotaExceeded) {
					t.Fatalf("over-quota direct append = %v, want ErrQuotaExceeded", err)
				}
				stats = limiter.Stats(account)
				if stats.Throttled != 1 || stats.ByReason[qos.ReasonRate] != 1 {
					t.Fatalf("limiter stats after reject = %+v, want throttled=1 rate=1", stats)
				}
				status := rt.QoSStatus()
				if status.Throttled != 1 || status.ThrottledByReason["rate"] != 1 {
					t.Fatalf("QoS status after reject = %+v, want throttled=1 rate=1", status)
				}
			}
		})
	}
}

func TestRuntimeQoSDisabledByDefault(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	rt, err := New(Config{
		Account: account,
		Codec:   testCodec{},
		Spool:   spool.NewMemory(),
		Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	status := rt.QoSStatus()
	if status.QuotaEnabled || status.QueueWaitCount != 0 {
		t.Fatalf("unexpected QoS status: %+v", status)
	}
	if rt.cfg.QuotaMode != qos.OverQuotaWait {
		t.Fatalf("quota mode = %q, want wait", rt.cfg.QuotaMode)
	}
	if rt.cfg.ChatBatch != qos.DefaultDispatchBatch {
		t.Fatalf("chat batch = %d", rt.cfg.ChatBatch)
	}
}
