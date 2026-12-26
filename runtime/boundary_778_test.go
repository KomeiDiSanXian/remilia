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

// 回归 #778：单账号 Runtime 可以独立于 AccountManager 完成
// Prepare -> Start -> 处理 -> Drain -> Stop，不通过 Manager 访问能力。
func TestRuntimeStandaloneLifecycleBoundary778(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "boundary-778"}
	src := mock.NewSource(account)
	sp := spool.NewMemory()
	handled := make(chan string, 1)
	rt, err := New(Config{
		Account:     account,
		Sources:     []transport.Source{src},
		Codec:       testCodec{},
		Spool:       sp,
		ChatWorkers: 1,
		Handler: HandlerFunc(func(_ context.Context, e event.Event) error {
			handled <- e.DedupKey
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
	if err := rt.Prepare(ctx); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if !rt.Prepared() || rt.Ready() {
		t.Fatalf("after Prepare prepared=%v ready=%v, want true/false", rt.Prepared(), rt.Ready())
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !src.Push(transport.Delivery{Receipt: "r-778", Raw: transport.RawEvent{Payload: []byte("chat")}}) {
		t.Fatal("Push failed")
	}
	select {
	case got := <-handled:
		if got != "r-778" {
			t.Fatalf("handled dedup key = %q, want r-778", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not run")
	}
	res, err := rt.Drain(ctx)
	if err != nil || res.Phase != DrainPhaseDrained {
		t.Fatalf("Drain = %+v/%v, want drained", res, err)
	}
	if stats := sp.Stats(); stats.Pending != 0 || stats.Committed != 1 {
		t.Fatalf("spool stats = %+v, want pending=0 committed=1", stats)
	}
	if err := rt.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}
