// Package conformance 提供连接器（connector.Source）可复用一致性套件。
//
// 外部连接器实现只需提供 Subject（如何构造 Source + 如何触发一条入站事件），
// 调用 conformance.Run(t, subject) 即可验证：
//   - 生命周期/就绪：Connect 前后 Ready、重复 Connect、Close 幂等、关闭后错误分类；
//   - 错误分类：ErrNotConnected/ErrAlreadyConnected/ErrClosed/ErrInvalidCursor 与
//     context 取消语义；
//   - delivery 契约：Connector 标记头、标准 event.Event JSON、event.Validate、
//     Receipt 与 DedupKey 一致、账号身份一致；
//   - 确定性去重身份：重复入站得到相同 Receipt/DedupKey，spool Append 去重；
//   - spool append/ack 与游标：先 Append 再 Ack，游标提交幂等并在重启后可用；
//   - 取消/关闭：取消 context 后 Recv 返回 context 错误，关闭后 Recv/Connect 返回
//     ErrClosed。
//
// 套件不依赖任何平台适配器；假 source 测试见 conformance_test.go，webhook/poll
// 的测试在各自包内通过同一套件运行。
package conformance

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/connector"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// Env 是套件传给 Subject.New 的环境；State 是账号作用域 state.Store。
type Env struct {
	State   state.Store
	Account identity.AccountRef
	Name    string
}

// Driver 驱动被测连接器的入站侧（测试用 HTTP 请求、feed fixture 或内存队列）。
type Driver interface {
	// Trigger 让一条入站事件可用。duplicate=true 时必须重放与上一次
	// Trigger(false) 相同的逻辑入站身份（同 body/native id/feed item），用于验证
	// 确定性 DedupKey/Receipt。
	Trigger(ctx context.Context, duplicate bool) error
}

// Subject 描述一个待验证的连接器实现。
type Subject struct {
	Name    string
	Account identity.AccountRef
	// New 构造并返回 Source 与 Driver；测试临时资源通过 t.Cleanup 注册。
	New func(t testing.TB, env Env) (connector.Source, Driver, error)
}

// Run 执行连接器一致性套件。
func Run(t *testing.T, subject Subject) {
	t.Helper()
	if subject.New == nil {
		t.Fatal("conformance: Subject.New is required")
	}
	account := subject.Account
	if account == (identity.AccountRef{}) {
		account = identity.AccountRef{Tenant: "conformance", Platform: "onebot", Account: "1"}
	}
	name := subject.Name
	if name == "" {
		name = "conformance"
	}
	baseStore := state.NewMemory()
	newEnv := func() Env {
		return Env{
			State:   state.Scoped(baseStore, account.Key()),
			Account: account,
			Name:    name,
		}
	}

	t.Run("LifecycleAndErrorTaxonomy", func(t *testing.T) {
		runLifecycleAndTaxonomy(t, subject, newEnv())
	})
	t.Run("DeliveryDedupAppendAckCursor", func(t *testing.T) {
		runDeliveryDedupAppendAckCursor(t, subject, newEnv())
	})
	t.Run("CancelAndClose", func(t *testing.T) {
		runCancelAndClose(t, subject, newEnv())
	})
}

func newSource(t *testing.T, subject Subject, env Env) (connector.Source, Driver) {
	t.Helper()
	src, driver, err := subject.New(t, env)
	if err != nil {
		t.Fatalf("Subject.New: %v", err)
	}
	if src == nil || driver == nil {
		t.Fatal("Subject.New returned nil source or driver")
	}
	return src, driver
}

func closeSource(t *testing.T, src connector.Source) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := src.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func runLifecycleAndTaxonomy(t *testing.T, subject Subject, env Env) {
	t.Helper()
	src, _ := newSource(t, subject, env)
	if src.Ready() {
		t.Fatal("Ready must be false before Connect")
	}
	if err := src.Identity().Validate(); err != nil {
		t.Fatalf("Identity: %v", err)
	}
	if src.Name() != env.Name {
		t.Fatalf("Name = %q, want %q", src.Name(), env.Name)
	}
	if !src.Type().Valid() {
		t.Fatalf("Type = %q is not valid", src.Type())
	}
	if _, err := src.Recv(context.Background()); !errors.Is(err, connector.ErrNotConnected) {
		t.Fatalf("Recv before Connect = %v, want ErrNotConnected", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := src.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if !src.Ready() {
		t.Fatal("Ready must be true after Connect")
	}
	if err := src.Connect(ctx); !errors.Is(err, connector.ErrAlreadyConnected) {
		t.Fatalf("second Connect = %v, want ErrAlreadyConnected", err)
	}
	stats := src.Status()
	if stats.Name != src.Name() || stats.Type != src.Type() || stats.Account != src.Identity() {
		t.Fatalf("Status identity mismatch: %+v", stats)
	}
	if !stats.Health.Ready {
		t.Fatalf("Status.Health.Ready = false after Connect: %+v", stats.Health)
	}
	canceled, cancelRecv := context.WithCancel(context.Background())
	cancelRecv()
	if _, err := src.Recv(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Recv with canceled context = %v, want context.Canceled", err)
	}
	if err := src.Ack(ctx, "unknown-receipt"); err != nil {
		t.Fatalf("Ack unknown receipt: %v", err)
	}
	if err := src.Nack(ctx, "unknown-receipt", errors.New("test")); err != nil {
		t.Fatalf("Nack unknown receipt: %v", err)
	}
	if err := src.CommitCursor(ctx, "not-a-valid-cursor"); !errors.Is(err, connector.ErrInvalidCursor) {
		t.Fatalf("CommitCursor invalid = %v, want ErrInvalidCursor", err)
	}
	closeSource(t, src)
	if src.Ready() {
		t.Fatal("Ready must be false after Close")
	}
	if _, err := src.Recv(context.Background()); !errors.Is(err, connector.ErrClosed) {
		t.Fatalf("Recv after Close = %v, want ErrClosed", err)
	}
	if err := src.Connect(ctx); !errors.Is(err, connector.ErrClosed) {
		t.Fatalf("Connect after Close = %v, want ErrClosed", err)
	}
	if err := src.Close(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

type recvResult struct {
	deliveries []transport.Delivery
	err        error
}

// triggerAndRecv 并发执行 Driver.Trigger 与 Source.Recv。
//
// Webhook 的 Trigger 会等待 Ack 才返回，poll/fake 的 Trigger 可能先返回。因此
// 本函数在 Recv 拿到 delivery 后立即返回，并返回一个 finish 回调：调用方在完成
// durable Append/Ack/CommitCursor 后调用 finish 等待 Trigger 结束（同时验证 webhook
// 的 200 只出现在 Ack 之后）。finish 必须在成功路径调用一次。
func triggerAndRecv(t *testing.T, src connector.Source, driver Driver, duplicate bool) ([]transport.Delivery, func() error, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	triggerCh := make(chan error, 1)
	go func() {
		triggerCh <- driver.Trigger(ctx, duplicate)
	}()
	recvCh := make(chan recvResult, 1)
	go func() {
		ds, err := src.Recv(ctx)
		recvCh <- recvResult{deliveries: ds, err: err}
	}()
	var (
		triggerDone bool
		triggerErr  error
		recv        recvResult
	)
	recvDone := false
	for !recvDone {
		select {
		case err := <-triggerCh:
			triggerDone = true
			triggerErr = err
			if err != nil {
				cancel()
				return nil, nil, err
			}
		case recv = <-recvCh:
			recvDone = true
		}
	}
	finish := func() error {
		if triggerDone {
			return triggerErr
		}
		select {
		case err := <-triggerCh:
			triggerDone = true
			triggerErr = err
			cancel()
			return err
		case <-ctx.Done():
			cancel()
			return ctx.Err()
		}
	}
	if recv.err != nil {
		cancel()
		return nil, nil, recv.err
	}
	return recv.deliveries, finish, nil
}

func validateDelivery(t *testing.T, src connector.Source, d transport.Delivery) event.Event {
	t.Helper()
	if d.Receipt == "" {
		t.Fatal("delivery Receipt is empty")
	}
	if got := d.Raw.Headers[connector.HeaderConnector]; got != src.Name() {
		t.Fatalf("delivery connector header = %q, want %q", got, src.Name())
	}
	ev, err := connector.NewCodec(nil).Decode(d)
	if err != nil {
		t.Fatalf("decode connector delivery: %v", err)
	}
	if err := ev.Validate(); err != nil {
		t.Fatalf("event.Validate: %v", err)
	}
	if ev.DedupKey == "" {
		t.Fatal("event DedupKey is empty")
	}
	if string(d.Receipt) != ev.DedupKey {
		t.Fatalf("Receipt = %q, want event DedupKey %q", d.Receipt, ev.DedupKey)
	}
	if ev.Tenant != src.Identity().Tenant || ev.Platform != src.Identity().Platform || ev.Account != src.Identity().Account {
		t.Fatalf("event account identity %+v does not match source %+v", ev.AccountRef(), src.Identity())
	}
	return ev
}

func runDeliveryDedupAppendAckCursor(t *testing.T, subject Subject, env Env) {
	t.Helper()
	src, driver := newSource(t, subject, env)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := src.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	first, finishFirst, err := triggerAndRecv(t, src, driver, false)
	if err != nil {
		t.Fatalf("first Trigger/Recv: %v", err)
	}
	if len(first) == 0 {
		t.Fatal("first Recv returned no deliveries")
	}
	recording := spool.NewMemory()
	firstReceipts := make([]transport.Receipt, 0, len(first))
	var firstCursor *transport.Cursor
	for _, d := range first {
		validateDelivery(t, src, d)
		firstReceipts = append(firstReceipts, d.Receipt)
		// 契约顺序：先 durable Append，再 Ack，再提交游标。
		if _, err := recording.Append(ctx, d); err != nil {
			t.Fatalf("spool.Append first: %v", err)
		}
		if err := src.Ack(ctx, d.Receipt); err != nil {
			t.Fatalf("Ack first: %v", err)
		}
		if err := src.Ack(ctx, d.Receipt); err != nil {
			t.Fatalf("idempotent Ack first: %v", err)
		}
		if d.Cursor != nil {
			if err := src.CommitCursor(ctx, *d.Cursor); err != nil {
				t.Fatalf("CommitCursor first: %v", err)
			}
			if err := src.CommitCursor(ctx, *d.Cursor); err != nil {
				t.Fatalf("idempotent CommitCursor first: %v", err)
			}
			c := *d.Cursor
			firstCursor = &c
		}
	}
	if err := finishFirst(); err != nil {
		t.Fatalf("first Trigger: %v", err)
	}
	if stats := src.Status(); stats.Accepted == 0 || !stats.Health.Ready {
		t.Fatalf("source status after ack = %+v, want accepted>0 and ready", stats)
	}
	closeSource(t, src)

	// 独立的新 source/state 重放同一逻辑入站事件：必须得到完全相同的 Receipt/
	// DedupKey，证明身份由 payload/配置确定，而不是进程内序号或墙钟时间。
	freshSrc, freshDriver := newSource(t, subject, Env{
		State:   state.Scoped(state.NewMemory(), env.Account.Key()),
		Account: env.Account,
		Name:    env.Name,
	})
	if err := freshSrc.Connect(ctx); err != nil {
		t.Fatalf("fresh Connect: %v", err)
	}
	duplicate, finishDuplicate, err := triggerAndRecv(t, freshSrc, freshDriver, true)
	if err != nil {
		t.Fatalf("duplicate Trigger/Recv: %v", err)
	}
	if len(duplicate) != len(first) {
		t.Fatalf("duplicate Recv returned %d deliveries, want %d", len(duplicate), len(first))
	}
	for i, d := range duplicate {
		validateDelivery(t, freshSrc, d)
		if d.Receipt != firstReceipts[i] {
			t.Fatalf("duplicate receipt[%d] = %q, want %q", i, d.Receipt, firstReceipts[i])
		}
		if _, err := recording.Append(ctx, d); err != nil {
			t.Fatalf("spool.Append duplicate: %v", err)
		}
		if err := freshSrc.Ack(ctx, d.Receipt); err != nil {
			t.Fatalf("Ack duplicate: %v", err)
		}
		if d.Cursor != nil {
			if err := freshSrc.CommitCursor(ctx, *d.Cursor); err != nil {
				t.Fatalf("CommitCursor duplicate: %v", err)
			}
		}
	}
	if err := finishDuplicate(); err != nil {
		t.Fatalf("duplicate Trigger: %v", err)
	}
	closeSource(t, freshSrc)

	if stats := recording.Stats(); stats.Appended != uint64(len(first)) || stats.Deduped < uint64(len(first)) {
		t.Fatalf("recording spool stats = %+v, want appended=%d deduped>=%d", stats, len(first), len(first))
	}
	if firstCursor != nil {
		// 同一持久 state 重启：游标更新不报错；具体“重启不重复投递”由 poll 包测试覆盖。
		restarted, _ := newSource(t, subject, env)
		if err := restarted.Connect(ctx); err != nil {
			t.Fatalf("restart Connect: %v", err)
		}
		if !restarted.Ready() {
			t.Fatalf("restarted source not ready: %+v", restarted.Status())
		}
		if err := restarted.CommitCursor(ctx, *firstCursor); err != nil {
			t.Fatalf("CommitCursor after restart: %v", err)
		}
		closeSource(t, restarted)
	}
}

func runCancelAndClose(t *testing.T, subject Subject, env Env) {
	t.Helper()
	src, _ := newSource(t, subject, env)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := src.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	canceled, cancelRecv := context.WithCancel(context.Background())
	cancelRecv()
	if _, err := src.Recv(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Recv canceled = %v, want context.Canceled", err)
	}
	deadline, cancelDeadline := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancelDeadline()
	if _, err := src.Recv(deadline); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Recv deadline = %v, want context.DeadlineExceeded", err)
	}
	closeSource(t, src)
	if _, err := src.Recv(context.Background()); !errors.Is(err, connector.ErrClosed) {
		t.Fatalf("Recv after Close = %v, want ErrClosed", err)
	}
}
