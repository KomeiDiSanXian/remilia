package chaos

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/redisoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool/redisstream"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

type takeoverCodec struct{ account identity.AccountRef }

func (c takeoverCodec) Decode(d transport.Delivery) (event.Event, error) {
	return event.Event{
		ID:       string(d.Receipt),
		DedupKey: string(d.Receipt),
		Kind:     event.KindGroupMessage,
		Seq:      d.Seq,
		Chat:     event.Chat{ID: "chat"},
		Tenant:   c.account.Tenant,
		Platform: c.account.Platform,
		Account:  c.account.Account,
		Segments: []event.Segment{{Type: event.SegmentText, Text: string(d.Raw.Payload)}},
	}, nil
}

func (c takeoverCodec) Encode(e effect.Effect) (transport.RawCommand, error) {
	return transport.RawCommand{Account: c.account, ChatID: e.Chat.ID, Payload: []byte(e.DedupKey)}, nil
}

func redisClient(t *testing.T) *redis.Client {
	t.Helper()
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		t.Skip("REDIS_URL not set; skipping two-node takeover test")
	}
	opt, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}
	client := redis.NewClient(opt)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	return client
}

func TestTwoNodeTakeoverDeliversPendingEffects(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: testutil.UniqueName(t, "takeover-")}
	client := redisClient(t)
	defer client.Close()
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		keys, _ := client.Keys(cleanup, "{a:"+account.Key()+"}:*").Result()
		if len(keys) > 0 {
			_ = client.Del(cleanup, keys...).Err()
		}
	}()

	entered := make(chan struct{}, 1)
	outboxA, err := redisoutbox.Open(ctx, redisoutbox.Config{
		Account:    account,
		Client:     client,
		InstanceID: "node-a",
		Send: func(ctx context.Context, _ effect.Effect) error {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return ctx.Err()
		},
	})
	if err != nil {
		t.Fatalf("Open outbox A: %v", err)
	}

	sendB := make(chan effect.Effect, 1)
	outboxB, err := redisoutbox.Open(ctx, redisoutbox.Config{
		Account:    account,
		Client:     client,
		InstanceID: "node-b",
		Send: func(_ context.Context, e effect.Effect) error {
			sendB <- e
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Open outbox B: %v", err)
	}
	defer outboxB.Close(context.Background())

	leases := lease.NewMemory()
	defer leases.Close()
	dedup := state.NewMemoryDedup()

	sourceA := mock.NewSource(account)
	sourceB := mock.NewSource(account)
	newRuntime := func(src *mock.Source, outbox effect.Outbox) func(identity.AccountRef) (*runtime.Runtime, error) {
		return func(ref identity.AccountRef) (*runtime.Runtime, error) {
			sp, err := redisstream.Open(ctx, redisstream.Config{Account: ref, Client: client})
			if err != nil {
				return nil, err
			}
			eng := engine.New()
			eng.OnCommand(event.KindGroupMessage, "ping").ID("ping").Handle(func(c *engine.Context) error {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "pong"})
			})
			return runtime.New(runtime.Config{
				Account:     ref,
				Sources:     []transport.Source{src},
				Codec:       takeoverCodec{account: ref},
				Spool:       sp,
				Outbox:      outbox,
				Handler:     eng,
				Dedup:       dedup,
				CloseOutbox: true,
				OnStop:      func(context.Context) error { return sp.Close() },
			})
		}
	}

	mgrA, err := runtime.NewAccountManager(runtime.ManagerConfig{
		Leases:        leases,
		LeaseTTL:      time.Minute,
		RenewInterval: 100 * time.Millisecond,
		NewRuntime:    newRuntime(sourceA, outboxA),
	})
	if err != nil {
		t.Fatalf("manager A: %v", err)
	}
	if err := mgrA.Start(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Start A: %v", err)
	}
	if got := len(mgrA.Accounts()); got != 1 {
		t.Fatalf("A owns %d accounts, want 1", got)
	}
	push(t, sourceA, "ping")

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("node A did not start sending the reply")
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := mgrA.Stop(stopCtx); err != nil {
		t.Fatalf("stop A: %v", err)
	}

	mgrB, err := runtime.NewAccountManager(runtime.ManagerConfig{
		Leases:        leases,
		LeaseTTL:      time.Minute,
		RenewInterval: 100 * time.Millisecond,
		NewRuntime:    newRuntime(sourceB, outboxB),
	})
	if err != nil {
		t.Fatalf("manager B: %v", err)
	}
	if err := mgrB.Start(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Start B: %v", err)
	}
	waitFor(t, "B takeover", func() bool {
		_ = mgrB.Reconcile(ctx, []identity.AccountRef{account})
		return len(mgrB.Accounts()) == 1
	})

	select {
	case e := <-sendB:
		if e.DedupKey == "" {
			t.Fatalf("B sent empty dedup key: %+v", e)
		}
		if e.Epoch < 2 {
			t.Fatalf("B effect epoch = %d, want >= 2", e.Epoch)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("B did not deliver the pending effect")
	}
	if err := mgrB.Stop(stopCtx); err != nil {
		t.Fatalf("Stop B: %v", err)
	}
}
