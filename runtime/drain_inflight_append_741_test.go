package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

type blockingAppendSpool741 struct {
	*spool.Memory
	entered chan struct{}
	release chan struct{}
	ctxErr  chan error
}

func newBlockingAppendSpool741() *blockingAppendSpool741 {
	return &blockingAppendSpool741{
		Memory:  spool.NewMemory(),
		entered: make(chan struct{}),
		release: make(chan struct{}),
		ctxErr:  make(chan error, 1),
	}
}

func (s *blockingAppendSpool741) Append(ctx context.Context, d transport.Delivery) (spool.Stored, error) {
	close(s.entered)
	<-s.release
	s.ctxErr <- ctx.Err()
	// 模拟 WAL 在取消信号到达后仍完成持久化：返回 durable Stored。
	return s.Memory.Append(context.Background(), d)
}

// 回归 #741：Drain 取消 source 时，已接收 delivery 的 Append 仍须完成并
// dispatch/commit，不得把 durable 记录遗留在 spool pending。
func TestRuntimeDrainCompletesInFlightAppend741(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "drain-inflight-append-741"}
	src := mock.NewSource(account)
	sp := newBlockingAppendSpool741()
	handled := make(chan struct{}, 1)
	rt, err := New(Config{
		Account:     account,
		Sources:     []transport.Source{src},
		Codec:       testCodec{},
		Spool:       sp,
		ChatWorkers: 1,
		Handler: HandlerFunc(func(context.Context, event.Event) error {
			handled <- struct{}{}
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = rt.Stop(stopCtx)
	})
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !src.Push(transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte("x")}}) {
		t.Fatal("Push failed")
	}
	select {
	case <-sp.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("source did not enter spool Append")
	}
	sourcesStage := make(chan struct{}, 1)
	rt.drainStageHook = func(stage string) {
		if stage == DrainStageSources {
			select {
			case sourcesStage <- struct{}{}:
			default:
			}
		}
	}
	type drainOutcome struct {
		res DrainResult
		err error
	}
	drainDone := make(chan drainOutcome, 1)
	go func() {
		res, err := rt.Drain(ctx)
		drainDone <- drainOutcome{res: res, err: err}
	}()
	select {
	case <-sourcesStage:
	case <-time.After(5 * time.Second):
		t.Fatal("Drain did not reach sources stage")
	}
	// 此时 sourceCancel 已执行；放行 Append 返回 durable 成功。
	close(sp.release)
	select {
	case appendCtxErr := <-sp.ctxErr:
		if appendCtxErr != nil {
			t.Fatalf("Append ctx canceled by Drain: %v, want live processing ctx", appendCtxErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Append did not record ctx state")
	}
	select {
	case out := <-drainDone:
		if out.err != nil {
			t.Fatalf("Drain error = %v, want nil", out.err)
		}
		if out.res.Phase != DrainPhaseDrained {
			t.Fatalf("Drain phase = %q, want drained", out.res.Phase)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Drain did not complete for in-flight append")
	}
	select {
	case <-handled:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not run for appended delivery")
	}
	if stats := sp.Stats(); stats.Pending != 0 || stats.Committed != 1 {
		t.Fatalf("spool stats = %+v, want pending=0 committed=1", stats)
	}
	if err := rt.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}
