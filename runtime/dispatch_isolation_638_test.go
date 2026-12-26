package runtime

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/qos"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

type dispatchIsolationCodec struct{}

func (dispatchIsolationCodec) Decode(d transport.Delivery) (event.Event, error) {
	chatID := string(d.Raw.Payload)
	e := event.Event{
		ID:       string(d.Receipt),
		DedupKey: string(d.Receipt),
		Kind:     event.KindGroupMessage,
		Chat:     event.Chat{ID: chatID},
		Seq:      d.Seq,
	}
	if strings.HasPrefix(chatID, "cmd:") {
		e.Segments = []event.Segment{{Type: event.SegmentText, Text: "/ping"}}
	}
	return e, nil
}

func (dispatchIsolationCodec) Encode(effect.Effect) (transport.RawCommand, error) {
	return transport.RawCommand{}, nil
}

// TestRuntimeDispatchDoesNotHeadOfLineBlockOnFullChatQueue 复现 #638：
// 一个 chat 的 handler 阻塞并填满 queueSize=1 的待处理队列后，第三个事件
// 不能让 dispatchLoop 卡住；其他 chat 的事件（含 interactive）必须由空闲
// worker 处理，释放阻塞 handler 后该 chat 的事件按 FIFO 全部完成并提交。
func TestRuntimeDispatchDoesNotHeadOfLineBlockOnFullChatQueue(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "hol638"}
	src := mock.NewSource(account)
	sp := spool.NewMemory()
	slowStarted := make(chan struct{})
	releaseSlow := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSlow) }) }
	fastHandled := make(chan string, 1)
	slowDone := make(chan string, 8)
	var slowOnce sync.Once
	handler := HandlerFunc(func(_ context.Context, e event.Event) error {
		if e.Chat.ID == "slow" {
			slowOnce.Do(func() {
				close(slowStarted)
				<-releaseSlow
			})
			slowDone <- e.DedupKey
			return nil
		}
		fastHandled <- e.Chat.ID
		return nil
	})
	var publishFast atomic.Int32
	rt, err := New(Config{
		Account:           account,
		Sources:           []transport.Source{src},
		Codec:             dispatchIsolationCodec{},
		Spool:             sp,
		Handler:           handler,
		ChatWorkers:       2,
		ChatQueueSize:     1,
		DispatchQueueSize: 8,
		PublishEvent: func(_ context.Context, e event.Event) {
			if e.Chat.ID == "fast" {
				publishFast.Add(1)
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
		release()
		_ = rt.Stop(context.Background())
	})
	for i := 1; i <= 3; i++ {
		receipt := transport.Receipt("s" + itoa(i))
		if !src.Push(transport.Delivery{Receipt: receipt, Raw: transport.RawEvent{Payload: []byte("slow")}}) {
			t.Fatalf("Push slow %d failed", i)
		}
	}
	if !src.Push(transport.Delivery{Receipt: "f1", Raw: transport.RawEvent{Payload: []byte("fast")}}) {
		t.Fatal("Push fast failed")
	}
	select {
	case <-slowStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("slow handler did not start (deadlock guard)")
	}
	select {
	case chat := <-fastHandled:
		if chat != "fast" {
			t.Fatalf("fast handler chat = %q, want fast", chat)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("fast chat event stayed unhandled while slow chat queue was full (#638 head-of-line block)")
	}
	waitRuntimeCond(t, "third slow event parked in admission", func() bool {
		return rt.AdmissionPending() == 1 && rt.AdmissionWaitingChats() == 1
	})
	// #782：fast handler 可在 admissionWaiter 调用 afterAdmitted 之前完成并发送
	// fastHandled；等待计数稳定到 >=3 再断言，避免把回调时序误判为 head-of-line。
	waitRuntimeCond(t, "dispatched counts first+second slow and fast", func() bool {
		return rt.Stats().Dispatched >= 3
	})
	if got := rt.Stats().Dispatched; got < 3 {
		t.Fatalf("dispatched while slow blocked = %d, want >= 3 (first+second slow and fast)", got)
	}
	if publishFast.Load() != 1 {
		t.Fatalf("PublishEvent for fast = %d, want 1", publishFast.Load())
	}
	waitRuntimeCond(t, "chat runner pending settles to 2 (active + 1 queued)", func() bool {
		return rt.chats.Pending() == 2
	})
	release()
	gotOrder := make([]string, 0, 3)
	for range 3 {
		select {
		case receipt := <-slowDone:
			gotOrder = append(gotOrder, receipt)
		case <-time.After(5 * time.Second):
			t.Fatalf("slow events did not drain after release: got %v", gotOrder)
		}
	}
	if strings.Join(gotOrder, ",") != "s1,s2,s3" {
		t.Fatalf("slow chat FIFO order = %v, want [s1 s2 s3]", gotOrder)
	}
	waitRuntimeCond(t, "all events committed", func() bool {
		stats := sp.Stats()
		return stats.Committed == 4 && stats.Pending == 0
	})
	waitRuntimeCond(t, "admission queue drained", func() bool {
		return rt.AdmissionPending() == 0 && rt.AdmissionWaitingChats() == 0
	})
	if got := rt.Stats().Handled; got != 4 {
		t.Fatalf("handled = %d, want 4", got)
	}
}

// TestRuntimeDispatchInteractiveOtherChatWhileSlowChatBlocked638 验证交互事件
// 在其他 chat 阻塞时仍走 interactive 分类并计入分派指标，且不被慢 chat 的
// admission 队列占用 worker。
func TestRuntimeDispatchInteractiveOtherChatWhileSlowChatBlocked638(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "qos638"}
	src := mock.NewSource(account)
	sp := spool.NewMemory()
	slowStarted := make(chan struct{})
	releaseSlow := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSlow) }) }
	interactiveDone := make(chan string, 1)
	var once sync.Once
	rt, err := New(Config{
		Account:       account,
		Sources:       []transport.Source{src},
		Codec:         dispatchIsolationCodec{},
		Spool:         sp,
		ChatWorkers:   2,
		ChatQueueSize: 1,
		Handler: HandlerFunc(func(_ context.Context, e event.Event) error {
			if e.Chat.ID == "slow" {
				once.Do(func() {
					close(slowStarted)
					<-releaseSlow
				})
				return nil
			}
			interactiveDone <- e.Chat.ID
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		release()
		_ = rt.Stop(context.Background())
	})
	for i := 1; i <= 3; i++ {
		if !src.Push(transport.Delivery{Receipt: transport.Receipt("s" + itoa(i)), Raw: transport.RawEvent{Payload: []byte("slow")}}) {
			t.Fatalf("Push slow %d failed", i)
		}
	}
	if !src.Push(transport.Delivery{Receipt: "i1", Raw: transport.RawEvent{Payload: []byte("cmd:other")}}) {
		t.Fatal("Push interactive failed")
	}
	select {
	case <-slowStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("slow handler did not start (deadlock guard)")
	}
	select {
	case chat := <-interactiveDone:
		if chat != "cmd:other" {
			t.Fatalf("interactive handler chat = %q, want cmd:other", chat)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("interactive event on other chat blocked behind full slow queue (#638)")
	}
	waitRuntimeCond(t, "interactive classification counted", func() bool {
		status := rt.QoSStatus()
		return status.InteractiveDispatched == 1 && status.BulkDispatched >= 2 && status.AdmissionPending == 1
	})
	if got := qos.ClassOf(event.Event{Kind: event.KindGroupMessage, Segments: []event.Segment{{Type: event.SegmentText, Text: "/ping"}}}); got != qos.ClassInteractive {
		t.Fatalf("test fixture class = %v, want interactive", got)
	}
}

// TestRuntimeDrainAndRetryWithAdmissionBacklog638 验证 Drain 在 chat 队列满、
// admission waiter 阻塞时按 ctx 返回 dispatch 阶段 incomplete；释放 handler
// 后重试 Drain 成功，不丢事件、不遗留 waiter。
func TestRuntimeDrainAndRetryWithAdmissionBacklog638(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "drain638"}
	src := mock.NewSource(account)
	sp := spool.NewMemory()
	slowStarted := make(chan struct{})
	releaseSlow := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSlow) }) }
	handled := make(chan string, 4)
	var once sync.Once
	rt, err := New(Config{
		Account:       account,
		Sources:       []transport.Source{src},
		Codec:         dispatchIsolationCodec{},
		Spool:         sp,
		ChatWorkers:   1,
		ChatQueueSize: 1,
		Handler: HandlerFunc(func(_ context.Context, e event.Event) error {
			once.Do(func() {
				close(slowStarted)
				<-releaseSlow
			})
			handled <- e.DedupKey
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		release()
		_ = rt.Stop(context.Background())
	})
	for i := 1; i <= 3; i++ {
		if !src.Push(transport.Delivery{Receipt: transport.Receipt("s" + itoa(i)), Raw: transport.RawEvent{Payload: []byte("slow")}}) {
			t.Fatalf("Push %d failed", i)
		}
	}
	select {
	case <-slowStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("slow handler did not start (deadlock guard)")
	}
	waitRuntimeCond(t, "third event admission pending", func() bool {
		// 必须同时等待 s2 进入 chat 队列且 s3 进入 admission：
		// 只检查 AdmissionPending()==1 可能仍在 s2 的 admission 阶段，
		// 此时 s3 尚未 dispatch，Drain/Stop 会观察到与预期不同的阶段。
		return rt.AdmissionPending() == 1 && rt.chats.Pending() == 2
	})

	drainCtx, cancelDrain := context.WithCancel(ctx)
	defer cancelDrain()
	stageReached := make(chan struct{})
	var stageOnce sync.Once
	rt.drainStageHook = func(stage string) {
		if stage == DrainStageDispatch {
			stageOnce.Do(func() { close(stageReached) })
		}
	}
	drainDone := make(chan error, 1)
	go func() {
		_, err := rt.Drain(drainCtx)
		drainDone <- err
	}()
	select {
	case <-stageReached:
	case <-time.After(5 * time.Second):
		t.Fatal("Drain did not reach dispatch stage")
	}
	cancelDrain()
	select {
	case err := <-drainDone:
		var incomplete *DrainIncompleteError
		if !errors.As(err, &incomplete) || !errors.Is(err, context.Canceled) {
			t.Fatalf("Drain canceled error = %v, want DrainIncompleteError wrapping context.Canceled", err)
		}
		if incomplete.Stage != DrainStageDispatch {
			t.Fatalf("Drain incomplete stage = %q, want %q", incomplete.Stage, DrainStageDispatch)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Drain did not return on canceled ctx (deadlock guard)")
	}
	if sp.Stats().Committed != 0 {
		t.Fatalf("spool committed while blocked = %+v, want 0", sp.Stats())
	}
	release()
	retryCtx, cancelRetry := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelRetry()
	drainResult, err := rt.Drain(retryCtx)
	if err != nil {
		t.Fatalf("Drain retry: %v", err)
	}
	if drainResult.Phase != DrainPhaseDrained || drainResult.SpoolPending != 0 {
		t.Fatalf("Drain result = %+v, want drained with spool_pending=0", drainResult)
	}
	waitRuntimeCond(t, "all three handled and committed", func() bool {
		stats := sp.Stats()
		return stats.Committed == 3 && stats.Pending == 0 && rt.AdmissionPending() == 0
	})
	got := make([]string, 0, 3)
	for range 3 {
		select {
		case receipt := <-handled:
			got = append(got, receipt)
		case <-time.After(5 * time.Second):
			t.Fatalf("handled events = %v, want 3", got)
		}
	}
	if strings.Join(got, ",") != "s1,s2,s3" {
		t.Fatalf("handled order = %v, want [s1 s2 s3]", got)
	}
}

// TestRuntimeStopAbortsAdmissionAndReleasesDedup638 验证 Stop 中止等待满队列的
// admission waiter，把未交给 handler 的事件留在 spool pending 并释放 dedup claim，
// 重启可重放且不会因遗留 claim 被静默 commit。
func TestRuntimeStopAbortsAdmissionAndReleasesDedup638(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "stop638"}
	src := mock.NewSource(account)
	sp := spool.NewMemory()
	dedup := state.NewMemoryDedup()
	slowStarted := make(chan struct{})
	releaseSlow := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSlow) }) }
	handled := make(chan string, 4)
	var once sync.Once
	rt, err := New(Config{
		Account:       account,
		Sources:       []transport.Source{src},
		Codec:         dispatchIsolationCodec{},
		Spool:         sp,
		Dedup:         dedup,
		Epoch:         1,
		ChatWorkers:   1,
		ChatQueueSize: 1,
		Handler: HandlerFunc(func(_ context.Context, e event.Event) error {
			once.Do(func() {
				close(slowStarted)
				<-releaseSlow
			})
			handled <- e.DedupKey
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		release()
		_ = rt.Stop(context.Background())
	})
	for i := 1; i <= 3; i++ {
		if !src.Push(transport.Delivery{Receipt: transport.Receipt("s" + itoa(i)), Raw: transport.RawEvent{Payload: []byte("slow")}}) {
			t.Fatalf("Push %d failed", i)
		}
	}
	select {
	case <-slowStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("slow handler did not start (deadlock guard)")
	}
	waitRuntimeCond(t, "third event admission pending", func() bool {
		// 必须同时等待 s2 进入 chat 队列且 s3 进入 admission：
		// 只检查 AdmissionPending()==1 可能仍在 s2 的 admission 阶段，
		// 此时 s3 尚未 dispatch，Drain/Stop 会观察到与预期不同的阶段。
		return rt.AdmissionPending() == 1 && rt.chats.Pending() == 2
	})
	stopDone := make(chan error, 1)
	go func() { stopDone <- rt.Stop(context.Background()) }()
	waitRuntimeCond(t, "admission waiter aborted by Stop", func() bool {
		return rt.AdmissionPending() == 0 && rt.AdmissionWaitingChats() == 0
	})
	if sp.Stats().Committed != 0 {
		t.Fatalf("spool committed while first handler blocked = %+v", sp.Stats())
	}
	release()
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("Stop: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return after handler release (deadlock guard)")
	}
	stats := sp.Stats()
	if stats.Committed != 2 || stats.Pending != 1 {
		t.Fatalf("spool stats after Stop = %+v, want committed=2 pending=1 (aborted third event remains replayable)", stats)
	}

	// 重启复用同一 spool 与 dedup store（相同 epoch）：被中止事件必须可重放，
	// 而不是因为 claim 未释放被当作重复事件直接 commit。
	restartedSrc := mock.NewSource(account)
	restartedDone := make(chan string, 2)
	rt2, err := New(Config{
		Account:       account,
		Sources:       []transport.Source{restartedSrc},
		Codec:         dispatchIsolationCodec{},
		Spool:         sp,
		Dedup:         dedup,
		Epoch:         1,
		ChatWorkers:   1,
		ChatQueueSize: 4,
		Handler: HandlerFunc(func(_ context.Context, e event.Event) error {
			restartedDone <- e.DedupKey
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("New restarted: %v", err)
	}
	if err := rt2.Start(ctx); err != nil {
		t.Fatalf("Start restarted: %v", err)
	}
	t.Cleanup(func() { _ = rt2.Stop(context.Background()) })
	select {
	case receipt := <-restartedDone:
		if receipt != "s3" {
			t.Fatalf("replayed receipt = %q, want s3", receipt)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("aborted event was not replayed after restart (dedup claim was not released)")
	}
	waitRuntimeCond(t, "replayed event committed", func() bool {
		stats := sp.Stats()
		return stats.Committed == 3 && stats.Pending == 0
	})
}
