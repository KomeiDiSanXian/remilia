package redisstream

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func requireRedisSoak(t *testing.T) {
	t.Helper()
	if os.Getenv("REDIS_URL") == "" {
		t.Skip("REDIS_URL not set: Redis stream soak tests require a Redis service")
	}
}

// TestRedisStreamSoakTrimAndMaxLenBounds 覆盖 Redis stream 的 MaxLen 硬上限、
// receipt 去重不增长与提交后立即裁剪：MaxLen=16、AuditWindow=-1；不变量：
// 第 17 条返回 ErrQuotaExceeded、XLEN 不超过 16、重复 receipt 不增加条目、
// 全部提交后 XLEN 归零且 done ZSET 清空、后续追加 Seq 连续。
func TestRedisStreamSoakTrimAndMaxLenBounds(t *testing.T) {
	requireRedisSoak(t)
	ctx := context.Background()
	s, client := testSpoolWith(t, Config{
		MaxLen:      16,
		AuditWindow: -1,
		ReplayBatch: 5,
	})
	const maxLen = 16
	for i := range maxLen {
		if _, err := s.Append(ctx, delivery(fmt.Sprintf("r-%02d", i))); err != nil {
			t.Fatalf("Append r-%02d: %v", i, err)
		}
	}
	if _, err := s.Append(ctx, delivery("overflow")); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("Append over MaxLen = %v, want ErrQuotaExceeded", err)
	}
	if xlen, err := client.XLen(ctx, s.streamKey).Result(); err != nil || xlen != maxLen {
		t.Fatalf("XLEN = %d (err=%v), want %d", xlen, err, maxLen)
	}
	dup, err := s.Append(ctx, delivery("r-00"))
	if err != nil || dup.Seq != 1 {
		t.Fatalf("duplicate Append = (%+v, %v), want seq 1", dup, err)
	}
	if xlen, err := client.XLen(ctx, s.streamKey).Result(); err != nil || xlen != maxLen {
		t.Fatalf("XLEN after duplicate = %d (err=%v), want %d", xlen, err, maxLen)
	}
	// 乱序提交也应最终推进水位并裁剪全部已提交条目。
	for i := maxLen - 1; i >= 0; i-- {
		if err := s.Commit(ctx, transport.Receipt(fmt.Sprintf("r-%02d", i))); err != nil {
			t.Fatalf("Commit r-%02d: %v", i, err)
		}
	}
	if xlen, err := client.XLen(ctx, s.streamKey).Result(); err != nil || xlen != 0 {
		t.Fatalf("XLEN after commits = %d (err=%v), want 0", xlen, err)
	}
	if zcard, err := client.ZCard(ctx, s.doneKey).Result(); err != nil || zcard != 0 {
		t.Fatalf("done ZCARD after commits = %d (err=%v), want 0", zcard, err)
	}
	if replayed := collect(t, ctx, s); len(replayed) != 0 {
		t.Fatalf("replay after trim = %v, want empty", receipts(replayed))
	}
	next, err := s.Append(ctx, delivery("after"))
	if err != nil || next.Seq != maxLen+1 {
		t.Fatalf("Append after trim = (%+v, %v), want seq %d", next, err, maxLen+1)
	}
	if xlen, err := client.XLen(ctx, s.streamKey).Result(); err != nil || xlen != 1 {
		t.Fatalf("XLEN after append = %d (err=%v), want 1", xlen, err)
	}
}

// TestRedisStreamSoakConcurrentAppendRespectsMaxLen 覆盖并发 Append 下的
// MaxLen 边界：8 个 goroutine 各追加 4 条唯一 receipt，MaxLen=12；
// 不变量：恰好 12 条成功、其余返回 ErrQuotaExceeded、XLEN 始终不超过 12；
// 提交全部成功后 Stream 裁剪为空且 Replay 无残留。
func TestRedisStreamSoakConcurrentAppendRespectsMaxLen(t *testing.T) {
	requireRedisSoak(t)
	ctx := context.Background()
	s, client := testSpoolWith(t, Config{
		MaxLen:      12,
		AuditWindow: -1,
		ReplayBatch: 5,
	})
	const (
		workers  = 8
		perWork  = 4
		maxLen   = 12
		attempts = workers * perWork
	)
	start := make(chan struct{})
	accepted := make(chan transport.Receipt, attempts)
	errCh := make(chan error, attempts)
	var wg sync.WaitGroup
	var acceptedCount atomic.Int32
	for w := range workers {
		wg.Go(func() {
			<-start
			for i := range perWork {
				receipt := transport.Receipt(fmt.Sprintf("w%d-%d", w, i))
				_, err := s.Append(ctx, delivery(string(receipt)))
				if errors.Is(err, ErrQuotaExceeded) {
					continue
				}
				if err != nil {
					errCh <- err
					return
				}
				acceptedCount.Add(1)
				accepted <- receipt
			}
		})
	}
	close(start)
	wg.Wait()
	close(accepted)
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("Append worker: %v", err)
		}
	}
	var acceptedReceipts []transport.Receipt
	for r := range accepted {
		acceptedReceipts = append(acceptedReceipts, r)
	}
	if len(acceptedReceipts) != maxLen || acceptedCount.Load() != maxLen {
		t.Fatalf("accepted = %d, want %d", len(acceptedReceipts), maxLen)
	}
	if xlen, err := client.XLen(ctx, s.streamKey).Result(); err != nil || xlen != maxLen {
		t.Fatalf("XLEN = %d (err=%v), want %d", xlen, err, maxLen)
	}
	for _, r := range acceptedReceipts {
		if err := s.Commit(ctx, r); err != nil {
			t.Fatalf("Commit(%s): %v", r, err)
		}
	}
	if xlen, err := client.XLen(ctx, s.streamKey).Result(); err != nil || xlen != 0 {
		t.Fatalf("XLEN after commits = %d (err=%v), want 0", xlen, err)
	}
	if replayed := collect(t, ctx, s); len(replayed) != 0 {
		t.Fatalf("replay after commits = %v, want empty", receipts(replayed))
	}
}
