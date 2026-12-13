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

	for i := 0; i < 20; i++ {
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
	for i := 0; i < 20; i++ {
		if err := set.SubmitClass(ctx, qos.ClassBulk, chatEvent("bulk-"+itoa(i), uint64(i))); err != nil {
			t.Fatalf("Submit bulk #%d: %v", i, err)
		}
	}
	for i := 0; i < 4; i++ {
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

func TestRuntimeQuotaReject(t *testing.T) {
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
	defer rt.Stop(ctx)
	for i := 0; i < 3; i++ {
		if !src.Push(transport.Delivery{Receipt: transport.Receipt("r" + itoa(i)), Raw: transport.RawEvent{Payload: []byte("chat")}}) {
			t.Fatal("Push failed")
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for quotaErrs.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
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
}

func TestRuntimeQuotaWaitDoesNotDrop(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	limiter, err := qos.NewLimiter(qos.Config{PerSecond: 1000, Burst: 1})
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
	defer rt.Stop(ctx)
	for i := 0; i < 5; i++ {
		if !src.Push(transport.Delivery{Receipt: transport.Receipt("r" + itoa(i)), Raw: transport.RawEvent{Payload: []byte("chat")}}) {
			t.Fatal("Push failed")
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for (handled.Load() < 5 || sp.Stats().Committed < 5) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if handled.Load() != 5 || sp.Stats().Appended != 5 {
		t.Fatalf("handled=%d appended=%d, want 5", handled.Load(), sp.Stats().Appended)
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
