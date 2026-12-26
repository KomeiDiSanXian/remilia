package runtime

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

type fenceStateWriteResult731 struct {
	name string
	err  error
}

// 回归 #731：runtime 派发的 handler context 必须绑定 lease epoch；
// 自围栏/接管后旧 handler 的共享状态写入（即使使用 Background context）必须被拒绝。
func TestStateFenced731HandlerContextBindsEpochAndRejectsStaleWrites(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "state-fence"}
	src := mock.NewSource(account)
	fence := NewLeaseFence()
	fence.SetLease("node-a", 1)
	base := state.NewMemory()
	fenced := state.Fenced(base, fence)

	handlerStarted := make(chan struct{})
	handlerCtx := make(chan context.Context, 1)
	phase1 := make(chan struct{})
	phase2Ready := make(chan struct{})
	phase2 := make(chan struct{})
	results := make(chan fenceStateWriteResult731, 8)
	handlerDone := make(chan struct{})

	rt, err := New(Config{
		Account: account,
		Sources: []transport.Source{src},
		Codec:   testCodec{},
		Spool:   spool.NewMemory(),
		Fence:   fence,
		Epoch:   1,
		Handler: HandlerFunc(func(hctx context.Context, _ event.Event) error {
			close(handlerStarted)
			handlerCtx <- hctx
			<-phase1
			results <- fenceStateWriteResult731{
				name: "background-after-self-fence",
				err:  fenced.Put(context.Background(), "ns", "key", []byte("stale-background")),
			}
			results <- fenceStateWriteResult731{
				name: "handler-context-after-self-fence",
				err:  fenced.Put(hctx, "ns", "key", []byte("stale-handler-ctx")),
			}
			results <- fenceStateWriteResult731{
				name: "unowned-stale-epoch",
				err:  fenced.Put(state.WithEpoch(context.Background(), 1), "ns", "key", []byte("stale-unowned")),
			}
			close(phase2Ready)
			<-phase2
			results <- fenceStateWriteResult731{
				name: "stale-epoch-after-takeover",
				err:  fenced.Put(state.WithEpoch(context.Background(), 1), "ns", "key", []byte("stale-epoch-1")),
			}
			results <- fenceStateWriteResult731{
				name: "current-epoch-after-takeover",
				err:  fenced.Put(state.WithEpoch(context.Background(), 2), "ns", "key", []byte("current-epoch-2")),
			}
			close(handlerDone)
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
	if !src.Push(transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte("chat")}}) {
		t.Fatal("Push failed")
	}
	select {
	case <-handlerStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not start")
	}
	var hctx context.Context
	select {
	case hctx = <-handlerCtx:
	case <-time.After(5 * time.Second):
		t.Fatal("handler context not captured")
	}
	if epoch, ok := state.EpochFromContext(hctx); !ok || epoch != 1 {
		t.Fatalf("handler context epoch = %d/%v, want 1/true", epoch, ok)
	}

	// 阶段 1：模拟 lease 丢失/自围栏；旧 handler 即使忽略取消也不能写共享状态。
	rt.RevokeOwnership()
	select {
	case <-hctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("handler context was not canceled after RevokeOwnership")
	}
	close(phase1)
	waitFenceResult731(t, results, "background-after-self-fence")
	waitFenceResult731(t, results, "handler-context-after-self-fence")
	waitFenceResult731(t, results, "unowned-stale-epoch")
	select {
	case <-phase2Ready:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not reach phase 2")
	}

	// 阶段 2：新 owner 以 epoch=2 接管；旧 epoch 写入仍被拒绝，新 epoch 写入成功。
	fence.SetLease("node-b", 2)
	if err := fenced.Put(state.WithEpoch(context.Background(), 1), "ns", "key", []byte("stale-write")); !errors.Is(err, state.ErrNotOwned) {
		t.Fatalf("stale epoch write = %v, want ErrNotOwned", err)
	}
	close(phase2)

	got := map[string]error{}
	deadline := time.After(5 * time.Second)
	for len(got) < 2 {
		select {
		case r := <-results:
			got[r.name] = r.err
		case <-deadline:
			t.Fatalf("timed out waiting for takeover writes, got %v", got)
		}
	}
	select {
	case <-handlerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not finish")
	}
	if err := got["stale-epoch-after-takeover"]; !errors.Is(err, state.ErrNotOwned) {
		t.Fatalf("stale epoch handler write = %v, want ErrNotOwned", err)
	}
	if err := got["current-epoch-after-takeover"]; err != nil {
		t.Fatalf("current epoch handler write = %v, want nil", err)
	}
	if gotValue, err := base.Get(context.Background(), "ns", "key"); err != nil || string(gotValue) != "current-epoch-2" {
		t.Fatalf("shared state = %q/%v, want current-epoch-2/nil", gotValue, err)
	}
}

func waitFenceResult731(t *testing.T, results <-chan fenceStateWriteResult731, name string) {
	t.Helper()
	select {
	case r := <-results:
		if r.name != name {
			t.Fatalf("result = %q (%v), want %q", r.name, r.err, name)
		}
		switch name {
		case "handler-context-after-self-fence":
			if !errors.Is(r.err, context.Canceled) {
				t.Fatalf("%s = %v, want context.Canceled", name, r.err)
			}
		default:
			if !errors.Is(r.err, state.ErrNotOwned) {
				t.Fatalf("%s = %v, want ErrNotOwned", name, r.err)
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", name)
	}
}
