package interaction

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

var fixedInteractionTestTime = time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC)

func testClaim(chat, user string) Claim {
	return Claim{Chat: chat, User: user, InteractionID: "i-" + user}
}

func TestRegistryRegisterGetConsume(t *testing.T) {
	reg := NewRegistry(state.NewMemory())
	ctx := context.Background()
	rec, err := reg.Register(ctx, Record{
		Chat: "c1", User: "u1", Payload: "a", SingleUse: true,
		Expires: fixedInteractionTestTime.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if rec.Token == "" || len(rec.Token) > 64 {
		t.Fatalf("token = %q, want non-empty and <= 64 bytes", rec.Token)
	}
	got, err := reg.Get(ctx, rec.Token)
	if err != nil || got.Payload != "a" || got.Chat != "c1" || got.User != "u1" {
		t.Fatalf("Get = %+v, %v", got, err)
	}
	consumed, err := reg.Consume(ctx, rec.Token, testClaim("c1", "u1"))
	if err != nil {
		t.Fatalf("Consume: %v", err)
	}
	if consumed.ConsumedAt.IsZero() || consumed.InteractionID != "i-u1" {
		t.Fatalf("consumed = %+v", consumed)
	}
	if _, err := reg.Get(ctx, rec.Token); err != nil {
		t.Fatalf("Get after consume: %v", err)
	}
	if _, err := reg.Consume(ctx, rec.Token, testClaim("c1", "u1")); !errors.Is(err, ErrReplayed) {
		t.Fatalf("replay err = %v, want ErrReplayed", err)
	}
}

func TestRegistryMultiUseTokenStaysValid(t *testing.T) {
	reg := NewRegistry(state.NewMemory())
	ctx := context.Background()
	rec, err := reg.Register(ctx, Record{Chat: "c1", User: "u1", Expires: fixedInteractionTestTime.Add(time.Minute)})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	for i := range 3 {
		got, err := reg.Consume(ctx, rec.Token, testClaim("c1", "u1"))
		if err != nil {
			t.Fatalf("consume %d: %v", i, err)
		}
		if !got.ConsumedAt.IsZero() {
			t.Fatalf("multi-use token was marked consumed: %+v", got)
		}
	}
}

func TestRegistryExpiry(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	reg := NewRegistry(state.NewMemory()).SetClock(func() time.Time { return now })
	ctx := context.Background()
	rec, err := reg.Register(ctx, Record{Chat: "c1", User: "u1", Expires: now.Add(30 * time.Second)})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if _, err := reg.Get(ctx, rec.Token); err != nil {
		t.Fatalf("Get before expiry: %v", err)
	}
	now = now.Add(31 * time.Second)
	if _, err := reg.Get(ctx, rec.Token); !errors.Is(err, ErrExpired) {
		t.Fatalf("Get after expiry = %v, want ErrExpired", err)
	}
	if _, err := reg.Consume(ctx, rec.Token, testClaim("c1", "u1")); !errors.Is(err, ErrExpired) {
		t.Fatalf("Consume after expiry = %v, want ErrExpired", err)
	}
	if _, err := reg.Register(ctx, Record{Expires: now.Add(-time.Second)}); !errors.Is(err, ErrExpired) {
		t.Fatalf("Register already expired = %v, want ErrExpired", err)
	}
}

func TestRegistryWrongUserAndChat(t *testing.T) {
	reg := NewRegistry(state.NewMemory())
	ctx := context.Background()
	rec, err := reg.Register(ctx, Record{Chat: "c1", User: "u1", Expires: fixedInteractionTestTime.Add(time.Minute)})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if _, err := reg.Consume(ctx, rec.Token, testClaim("c1", "u2")); !errors.Is(err, ErrWrongUser) {
		t.Fatalf("wrong user = %v, want ErrWrongUser", err)
	}
	if _, err := reg.Consume(ctx, rec.Token, Claim{Chat: "c2", User: "u1"}); !errors.Is(err, ErrWrongChat) {
		t.Fatalf("wrong chat = %v, want ErrWrongChat", err)
	}
	if _, err := reg.Consume(ctx, rec.Token, Claim{}); !errors.Is(err, ErrWrongUser) && !errors.Is(err, ErrWrongChat) {
		t.Fatalf("anonymous claim = %v, want binding rejection", err)
	}
	// 绑定校验失败不能消费 token：正确用户仍然可以点击。
	if _, err := reg.Consume(ctx, rec.Token, testClaim("c1", "u1")); err != nil {
		t.Fatalf("Consume after rejections: %v", err)
	}
}

func TestRegistryUnknownAndConcurrentConsume(t *testing.T) {
	reg := NewRegistry(state.NewMemory())
	ctx := context.Background()
	if _, err := reg.Consume(ctx, "missing", testClaim("c1", "u1")); !errors.Is(err, ErrUnknown) {
		t.Fatalf("unknown = %v, want ErrUnknown", err)
	}
	rec, err := reg.Register(ctx, Record{Chat: "c1", User: "u1", SingleUse: true, Expires: fixedInteractionTestTime.Add(time.Minute)})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	const workers = 32
	var wins, replays atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range workers {
		wg.Go(func() {
			<-start
			_, err := reg.Consume(ctx, rec.Token, testClaim("c1", "u1"))
			switch {
			case err == nil:
				wins.Add(1)
			case errors.Is(err, ErrReplayed):
				replays.Add(1)
			default:
				t.Errorf("consume: %v", err)
			}
		})
	}
	close(start)
	wg.Wait()
	if wins.Load() != 1 || replays.Load() != workers-1 {
		t.Fatalf("wins=%d replays=%d, want 1/%d", wins.Load(), replays.Load(), workers-1)
	}
}

// TestRegistryPersistsAcrossRestart 验证 token 不会因为进程重启丢失：
// sqlite 后端关闭后重新打开，未知/过期/重放判定仍然成立。
func TestRegistryPersistsAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	ctx := context.Background()

	first, err := sqlitestore.Open(sqlitestore.Config{Path: path})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	reg := NewRegistry(first)
	rec, err := reg.Register(ctx, Record{
		Chat: "c1", User: "u1", Payload: "resume", SingleUse: true,
		Expires: fixedInteractionTestTime.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	other, err := reg.Register(ctx, Record{Chat: "c1", User: "u1", SingleUse: true, Expires: fixedInteractionTestTime.Add(time.Minute)})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if _, err := reg.Consume(ctx, other.Token, testClaim("c1", "u1")); err != nil {
		t.Fatalf("consume before restart: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	second, err := sqlitestore.Open(sqlitestore.Config{Path: path})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer second.Close()
	restarted := NewRegistry(second)
	got, err := restarted.Get(ctx, rec.Token)
	if err != nil || got.Payload != "resume" || got.User != "u1" {
		t.Fatalf("Get after restart = %+v, %v", got, err)
	}
	if _, err := restarted.Consume(ctx, other.Token, testClaim("c1", "u1")); !errors.Is(err, ErrReplayed) {
		t.Fatalf("replay after restart = %v, want ErrReplayed", err)
	}
	if _, err := restarted.Consume(ctx, rec.Token, testClaim("c1", "u2")); !errors.Is(err, ErrWrongUser) {
		t.Fatalf("wrong user after restart = %v, want ErrWrongUser", err)
	}
	consumed, err := restarted.Consume(ctx, rec.Token, testClaim("c1", "u1"))
	if err != nil || consumed.Payload != "resume" {
		t.Fatalf("Consume after restart = %+v, %v", consumed, err)
	}
}
