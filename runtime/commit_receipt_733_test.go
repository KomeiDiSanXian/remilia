package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

type dedupKeyCodec733 struct{}

func (dedupKeyCodec733) Decode(d transport.Delivery) (event.Event, error) {
	return event.Event{
		ID:       string(d.Receipt),
		DedupKey: "evt:" + string(d.Receipt),
		Kind:     event.KindGroupMessage,
		Chat:     event.Chat{ID: "chat-1"},
	}, nil
}

func (dedupKeyCodec733) Encode(effect.Effect) (transport.RawCommand, error) {
	return transport.RawCommand{}, nil
}

type commitCaptureSpool733 struct {
	*spool.Memory
	commits chan transport.Receipt
}

func (s *commitCaptureSpool733) Commit(ctx context.Context, receipt transport.Receipt) error {
	if err := s.Memory.Commit(ctx, receipt); err != nil {
		return err
	}
	s.commits <- receipt
	return nil
}

// 回归 #733：handler 成功提交 spool 必须使用持久化记录的 stored receipt，
// 不能使用 Event.DedupKey（二者可以不同）。
func TestSpoolCommitUsesStoredReceipt733(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "commit-receipt"}
	src := mock.NewSource(account)
	mem := spool.NewMemory()
	rec := &commitCaptureSpool733{Memory: mem, commits: make(chan transport.Receipt, 4)}
	handled := make(chan event.Event, 4)
	rt, err := New(Config{
		Account: account,
		Sources: []transport.Source{src},
		Codec:   dedupKeyCodec733{},
		Spool:   rec,
		Handler: HandlerFunc(func(_ context.Context, ev event.Event) error {
			handled <- ev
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
	case ev := <-handled:
		if ev.DedupKey != "evt:r1" {
			t.Fatalf("handler DedupKey = %q, want evt:r1", ev.DedupKey)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not run")
	}
	select {
	case receipt := <-rec.commits:
		if receipt != "r1" {
			t.Fatalf("spool Commit receipt = %q, want stored receipt r1", receipt)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("spool Commit was not called")
	}
	if stats := mem.Stats(); stats.Pending != 0 || stats.Committed != 1 {
		t.Fatalf("spool stats = %+v, want pending=0 committed=1", stats)
	}
}
