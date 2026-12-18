package interaction

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// TestInteractionSoakConcurrentSingleUseConsume 覆盖同一 single-use token 的
// 高并发点击争用：每轮 16 个 goroutine 同时 Consume，重复 12 轮；不变量：
// 每轮恰好 1 个成功、15 个返回 ErrReplayed（CAS 只有唯一赢家），存储中
// token 总数有界为轮次数且赢家记录带 ConsumedAt。
func TestInteractionSoakConcurrentSingleUseConsume(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	store := state.NewMemory()
	reg := NewRegistry(store).SetClock(func() time.Time { return now })
	ctx := context.Background()
	const (
		rounds  = 12
		workers = 16
	)
	for round := range rounds {
		rec, err := reg.Register(ctx, Record{
			Token:     fmt.Sprintf("soak-token-%02d", round),
			Tenant:    "default",
			Platform:  "onebot",
			Account:   "10001",
			Chat:      "chat-1",
			User:      "user-1",
			SingleUse: true,
			Expires:   now.Add(time.Hour),
		})
		if err != nil {
			t.Fatalf("Register round %d: %v", round, err)
		}
		claim := Claim{Chat: "chat-1", User: "user-1"}
		start := make(chan struct{})
		results := make(chan error, workers)
		var winners atomic.Int32
		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				<-start
				consumed, err := reg.Consume(ctx, rec.Token, claim)
				if err == nil {
					if consumed.ConsumedAt.IsZero() {
						results <- errors.New("winner missing ConsumedAt")
						return
					}
					winners.Add(1)
				}
				results <- err
			})
		}
		close(start)
		wg.Wait()
		close(results)
		if got := winners.Load(); got != 1 {
			t.Fatalf("round %d winners = %d, want 1", round, got)
		}
		for err := range results {
			if err == nil {
				continue
			}
			if !errors.Is(err, ErrReplayed) {
				t.Fatalf("round %d loser error = %v, want ErrReplayed", round, err)
			}
		}
	}
	tokens, err := reg.Tokens(ctx, 0)
	if err != nil {
		t.Fatalf("Tokens: %v", err)
	}
	if len(tokens) != rounds {
		t.Fatalf("stored tokens = %d, want %d", len(tokens), rounds)
	}
}
