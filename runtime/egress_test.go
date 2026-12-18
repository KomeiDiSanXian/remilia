package runtime

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

// egressCodec 在 commandCodec 基础上补齐事件时间，使 Envelope.Validate 通过。
type egressCodec struct{}

func (egressCodec) Decode(d transport.Delivery) (event.Event, error) {
	ev, err := commandCodec{}.Decode(d)
	if err != nil {
		return ev, err
	}
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	ev.OccurredAt = now
	ev.ReceivedAt = now
	return ev, nil
}

func (egressCodec) Encode(e effect.Effect) (transport.RawCommand, error) {
	return commandCodec{}.Encode(e)
}

// TestRuntimePublishesDispatchedEvents 覆盖 #237：事件成功派发后进入 egress。
func TestRuntimePublishesDispatchedEvents(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	src := mock.NewSource(account)
	published := make(chan event.Event, 1)
	rt, err := New(Config{
		Account: account,
		Sources: []transport.Source{src},
		Codec:   egressCodec{},
		Spool:   spool.NewMemory(),
		Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
		PublishEvent: func(_ context.Context, ev event.Event) {
			published <- ev
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = rt.Stop(ctx) }()
	if !src.Push(transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte("ping")}}) {
		t.Fatal("Push failed")
	}
	select {
	case ev := <-published:
		if ev.ID != "e1" || ev.Chat.ID != "chat-1" || ev.Tenant != "t" {
			t.Fatalf("unexpected published event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for egress publish")
	}
}

// TestRuntimeIngressUnaffectedByBlockedEgress 覆盖验收项“egress 故障不影响
// ingress”：接收方一直阻塞时，事件仍然全部派发到 handler，发布只表现为
// 订阅队列丢弃。
func TestRuntimeIngressUnaffectedByBlockedEgress(t *testing.T) {
	const total = 20
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	dispatcher, err := egress.New(egress.Config{
		Enabled:    true,
		QueueSize:  1,
		Workers:    1,
		DropPolicy: egress.DropOldest,
		DLQDir:     t.TempDir(),
		Subscriptions: []egress.Subscription{{
			Name:    "blocked",
			URL:     server.URL,
			Secret:  "secret",
			Timeout: 5 * time.Second,
			Retry: egress.RetryPolicy{
				Max:        1,
				Backoff:    time.Millisecond,
				MaxBackoff: time.Millisecond,
			},
		}},
	})
	if err != nil {
		t.Fatalf("egress.New: %v", err)
	}
	defer func() {
		close(release)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := dispatcher.Close(ctx); err != nil {
			t.Errorf("egress Close: %v", err)
		}
	}()

	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	src := mock.NewSource(account)
	handled := make(chan struct{}, total)
	rt, err := New(Config{
		Account: account,
		Sources: []transport.Source{src},
		Codec:   egressCodec{},
		Spool:   spool.NewMemory(),
		Handler: HandlerFunc(func(context.Context, event.Event) error {
			handled <- struct{}{}
			return nil
		}),
		PublishEvent: dispatcher.PublishEvent,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = rt.Stop(ctx) }()
	for i := range total {
		if !src.Push(transport.Delivery{Receipt: transport.Receipt("r" + string(rune('a'+i))), Raw: transport.RawEvent{Payload: []byte("ping")}}) {
			t.Fatalf("Push %d failed", i)
		}
	}
	deadline := time.After(3 * time.Second)
	for i := range total {
		select {
		case <-handled:
		case <-deadline:
			t.Fatalf("ingress stalled at %d/%d with blocked egress receiver", i, total)
		}
	}
	if stats := dispatcher.Stats(); len(stats) != 1 || stats[0].Dropped == 0 {
		// PublishEvent 发生在 SubmitWait 之后；handler 完成信号可能早于
		// dispatchOne 的发布调用，这里短暂等待计数落盘。
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if stats = dispatcher.Stats(); len(stats) == 1 && stats[0].Dropped > 0 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if len(stats) != 1 || stats[0].Dropped == 0 {
			t.Fatalf("expected egress queue drops, stats = %+v", stats)
		}
	}
}
