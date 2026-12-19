package app

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

type sendRecorder struct {
	calls atomic.Int32
}

func (r *sendRecorder) send(context.Context, effect.Effect) error {
	r.calls.Add(1)
	return nil
}
func (r *sendRecorder) count() int { return int(r.calls.Load()) }

// TestSharedRedisDedupAndSentStoreScopeByAccount632 回归 #632：两个账号共享
// 同一 Redis 时 dedup/sent 前缀必须按 account.Key() 隔离；相同 receipt 与
// effect dedup key 不得互相抑制。使用 RESP 假服务端确定性执行，无需本机 Redis。
func TestSharedRedisDedupAndSentStoreScopeByAccount632(t *testing.T) {
	srv := newSpoolRedisServer(t, "", "")
	cfg := &Config{HA: HAConfig{
		Lease:  LeaseConfig{Backend: "memory"},
		Spool:  SpoolConfig{Backend: "redis", Addr: srv.addr()},
		Outbox: OutboxConfig{Backend: "file"},
	}}
	acctA := identity.AccountRef{Tenant: "tenant", Platform: "telegram", Account: "bot-a"}
	acctB := identity.AccountRef{Tenant: "tenant", Platform: "telegram", Account: "bot-b"}

	dedupA, closeDA, err := BuildDedup(context.Background(), cfg, acctA)
	if err != nil {
		t.Fatalf("BuildDedup A: %v", err)
	}
	t.Cleanup(func() { _ = closeDA() })
	dedupB, closeDB, err := BuildDedup(context.Background(), cfg, acctB)
	if err != nil {
		t.Fatalf("BuildDedup B: %v", err)
	}
	t.Cleanup(func() { _ = closeDB() })
	okA, err := dedupA.Claim(context.Background(), "tg:1/1", time.Minute)
	if err != nil || !okA {
		t.Fatalf("dedup A claim = %v/%v, want true/nil", okA, err)
	}
	okB, err := dedupB.Claim(context.Background(), "tg:1/1", time.Minute)
	if err != nil || !okB {
		t.Fatalf("dedup B claim same receipt = %v/%v, want true/nil (account isolation)", okB, err)
	}

	sentA, closeSA, err := BuildSentStore(context.Background(), cfg, acctA)
	if err != nil {
		t.Fatalf("BuildSentStore A: %v", err)
	}
	t.Cleanup(func() { _ = closeSA() })
	sentB, closeSB, err := BuildSentStore(context.Background(), cfg, acctB)
	if err != nil {
		t.Fatalf("BuildSentStore B: %v", err)
	}
	t.Cleanup(func() { _ = closeSB() })
	if err := sentA.Mark(context.Background(), "effect:isolation", time.Minute); err != nil {
		t.Fatalf("sent A mark: %v", err)
	}
	seenB, err := sentB.Seen(context.Background(), "effect:isolation")
	if err != nil || seenB {
		t.Fatalf("sent B seen same key = %v/%v, want false/nil (account isolation)", seenB, err)
	}

	keys := srv.keys()
	foundA, foundB := false, false
	for _, key := range keys {
		if strings.HasPrefix(key, "dedup:"+acctA.Key()+":") || strings.HasPrefix(key, "sent:"+acctA.Key()+":") {
			foundA = true
		}
		if strings.HasPrefix(key, "dedup:"+acctB.Key()+":") || strings.HasPrefix(key, "sent:"+acctB.Key()+":") {
			foundB = true
		}
	}
	if !foundA || !foundB {
		t.Fatalf("keyspace not account-scoped: keys=%v", keys)
	}

	// 两个 Runtime 使用同 receipt、同 effect key：两边 handler 与发送都必须执行。
	type node struct {
		rt   *runtime.Runtime
		src  *mock.Source
		sp   *spool.Memory
		recv *sendRecorder
	}
	build := func(ac identity.AccountRef, dedup state.DedupStore, sent effect.SentStore) *node {
		src := mock.NewSource(ac)
		sp := spool.NewMemory()
		recv := &sendRecorder{}
		var sends atomic.Int32
		// 构造与生产一致的发送去重链：MemoryOutbox + DedupSend(sentStore)。
		// 直接从 application builder 打开的 sent store 已经带账号前缀。
		box, err := effect.NewMemoryOutbox(context.Background(), effect.OutboxConfig{
			Workers: 1,
			Send: effect.DedupSend(sent, func(ctx context.Context, e effect.Effect) error {
				sends.Add(1)
				return recv.send(ctx, e)
			}, time.Hour),
		})
		if err != nil {
			t.Fatalf("NewMemoryOutbox: %v", err)
		}
		var rt *runtime.Runtime
		rt, err = runtime.New(runtime.Config{
			Account:     ac,
			Sources:     []transport.Source{src},
			Codec:       shareReceiptCodec{},
			Spool:       sp,
			Outbox:      box,
			CloseOutbox: true,
			Dedup:       dedup,
			Epoch:       1,
			Handler: runtime.HandlerFunc(func(ctx context.Context, e event.Event) error {
				return rt.Emit(ctx, effect.Effect{
					ID:       "same-id",
					DedupKey: "effect:shared",
					ShardKey: "s",
					Chat:     e.Chat,
					Action:   effect.ActionSend,
				})
			}),
		})
		if err != nil {
			t.Fatalf("runtime.New: %v", err)
		}
		if err := rt.Start(context.Background()); err != nil {
			t.Fatalf("runtime.Start: %v", err)
		}
		t.Cleanup(func() { _ = rt.Stop(context.Background()) })
		return &node{rt: rt, src: src, sp: sp, recv: recv}
	}
	a := build(acctA, dedupA, sentA)
	b := build(acctB, dedupB, sentB)
	if !a.src.Push(transport.Delivery{Receipt: "tg:1", Raw: transport.RawEvent{Payload: []byte("c")}}) ||
		!b.src.Push(transport.Delivery{Receipt: "tg:1", Raw: transport.RawEvent{Payload: []byte("c")}}) {
		t.Fatal("Push failed")
	}
	deadline := time.After(5 * time.Second)
	processed := func() bool {
		return a.recv.count() >= 1 && b.recv.count() >= 1 &&
			a.sp.Stats().Committed == 1 && b.sp.Stats().Committed == 1
	}
	for !processed() {
		select {
		case <-deadline:
			t.Fatalf("two accounts not both processed: A sends=%d committed=%+v, B sends=%d committed=%+v",
				a.recv.count(), a.sp.Stats(), b.recv.count(), b.sp.Stats())
		case <-time.After(5 * time.Millisecond):
		}
	}
}

type shareReceiptCodec struct{}

func (shareReceiptCodec) Decode(d transport.Delivery) (event.Event, error) {
	return event.Event{ID: string(d.Receipt), DedupKey: string(d.Receipt), Chat: event.Chat{ID: "c"}}, nil
}
func (shareReceiptCodec) Encode(effect.Effect) (transport.RawCommand, error) {
	return transport.RawCommand{}, nil
}
