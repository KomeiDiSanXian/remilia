package redisstream

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/spool/spooltest"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// testRedisClient 优先使用 REDIS_URL；未设置时尝试本机 127.0.0.1:6379，
// 两者都不可用时干净跳过（#272 的集成测试约定）。
func testRedisClient(t *testing.T) *redis.Client {
	t.Helper()
	raw := os.Getenv("REDIS_URL")
	var opt *redis.Options
	if raw == "" {
		opt = &redis.Options{Addr: "127.0.0.1:6379"}
	} else {
		parsed, err := redis.ParseURL(raw)
		if err != nil {
			t.Fatalf("ParseURL: %v", err)
		}
		opt = parsed
	}
	client := redis.NewClient(opt)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		if raw == "" {
			t.Skipf("redis unavailable at 127.0.0.1:6379: %v", err)
		}
		t.Fatalf("Ping: %v", err)
	}
	return client
}

func testSpoolWith(t *testing.T, cfg Config) (*Spool, *redis.Client) {
	t.Helper()
	client := testRedisClient(t)
	cfg.Account = identity.AccountRef{
		Tenant:   "t",
		Platform: "p",
		Account:  fmt.Sprintf("%d-%s", os.Getpid(), rand.Text()),
	}
	cfg.Client = client
	s, err := Open(context.Background(), cfg)
	if err != nil {
		_ = client.Close()
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		iter := client.Scan(ctx, 0, escapePattern(s.prefix)+"*", 256).Iterator()
		var keys []string
		for key := range iter.Vals(ctx) {
			keys = append(keys, key)
		}
		if len(keys) > 0 {
			_ = client.Del(ctx, keys...).Err()
		}
		_ = client.Close()
	})
	return s, client
}

func escapePattern(s string) string {
	var out []byte
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '*', '?', '[', ']', '\\':
			out = append(out, '\\')
		}
		out = append(out, s[i])
	}
	return string(out)
}

func testSpool(t *testing.T) (*Spool, *redis.Client) {
	t.Helper()
	return testSpoolWith(t, Config{DedupTTL: time.Hour})
}

func TestRedisStreamSpoolContract(t *testing.T) {
	spooltest.Run(t, spooltest.Options{
		New: func(t *testing.T) spool.Spool {
			t.Helper()
			s, _ := testSpool(t)
			return s
		},
		UnknownCommitReturnsNotFound: false,
	})
}

func delivery(receipt string) transport.Delivery {
	return transport.Delivery{
		Receipt: transport.Receipt(receipt),
		Raw:     transport.RawEvent{Payload: []byte(receipt)},
	}
}

func TestAppendReadCommitReplay(t *testing.T) {
	ctx := context.Background()
	s, _ := testSpool(t)
	for _, r := range []string{"a", "b", "c"} {
		stored, err := s.Append(ctx, delivery(r))
		if err != nil {
			t.Fatalf("Append(%s): %v", r, err)
		}
		if stored.Seq == 0 || stored.Pos == "" {
			t.Fatalf("Append(%s) returned empty position: %+v", r, stored)
		}
	}
	dup, err := s.Append(ctx, delivery("b"))
	if err != nil {
		t.Fatalf("duplicate Append: %v", err)
	}
	if dup.Seq != 2 {
		t.Fatalf("duplicate seq = %d, want 2", dup.Seq)
	}
	items, err := s.Read(ctx, "")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("len(items) = %d, want 3", len(items))
	}
	if items[0].Seq != 1 || items[1].Seq != 2 || items[2].Seq != 3 {
		t.Fatalf("unexpected seq: %d %d %d", items[0].Seq, items[1].Seq, items[2].Seq)
	}
	rest, err := s.Read(ctx, items[0].Pos)
	if err != nil {
		t.Fatalf("Read from pos: %v", err)
	}
	if len(rest) != 2 || rest[0].Receipt != "b" || rest[1].Receipt != "c" {
		t.Fatalf("unexpected tail: %+v", rest)
	}

	if err := s.Commit(ctx, "b"); err != nil {
		t.Fatalf("Commit b: %v", err)
	}
	replayed := collect(t, ctx, s)
	if len(replayed) != 2 || replayed[0].Receipt != "a" || replayed[1].Receipt != "c" {
		t.Fatalf("after out-of-order commit b, replay = %v, want [a c]", receipts(replayed))
	}
	if err := s.Commit(ctx, "a"); err != nil {
		t.Fatalf("Commit a: %v", err)
	}
	replayed = collect(t, ctx, s)
	if len(replayed) != 1 || replayed[0].Receipt != "c" {
		t.Fatalf("after commit a, replay = %v, want [c]", receipts(replayed))
	}
	if err := s.Commit(ctx, "c"); err != nil {
		t.Fatalf("Commit c: %v", err)
	}
	if replayed = collect(t, ctx, s); len(replayed) != 0 {
		t.Fatalf("after commit c, replay = %v, want empty", receipts(replayed))
	}
}

// TestCommitUnknownReceiptIsNoop 覆盖 #272：已提交并裁剪或不存在的 receipt
// 不应是永久错误；重复 Commit 必须幂等。
func TestCommitUnknownReceiptIsNoop(t *testing.T) {
	s, _ := testSpool(t)
	if err := s.Commit(context.Background(), "nope"); err != nil {
		t.Fatalf("Commit unknown receipt = %v, want no-op", err)
	}
}

// TestRedisStreamCommitAfterDedupTTL 覆盖 #272：dedup key 的 TTL 过期后仍能
// Commit（持久 ridx 或 Stream 扫描兜底），不会产生永远无法提交的 poison 记录。
func TestRedisStreamCommitAfterDedupTTL(t *testing.T) {
	ctx := context.Background()
	s, client := testSpoolWith(t, Config{
		DedupTTL:    20 * time.Millisecond,
		AuditWindow: -1,
	})
	if _, err := s.Append(ctx, delivery("late")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	// 确定性模拟 dedup TTL 过期（不依赖 sleep）：把 dedup key 到期时间设在过去。
	if err := client.PExpireAt(ctx, s.dedupKey+"late", time.UnixMilli(1)).Err(); err != nil {
		t.Fatalf("PExpireAt dedup: %v", err)
	}
	if err := s.Commit(ctx, "late"); err != nil {
		t.Fatalf("Commit after dedup TTL: %v", err)
	}
	if replayed := collect(t, ctx, s); len(replayed) != 0 {
		t.Fatalf("replay after late commit = %v, want empty", receipts(replayed))
	}

	// 再追加一条，并同时删除 dedup 与 ridx，模拟旧版本写入的没有持久索引的记录。
	if _, err := s.Append(ctx, delivery("legacy")); err != nil {
		t.Fatalf("Append legacy: %v", err)
	}
	if err := client.Del(ctx, s.dedupKey+"legacy", s.ridxKey).Err(); err != nil {
		t.Fatalf("Del dedup/ridx: %v", err)
	}
	if err := s.Commit(ctx, "legacy"); err != nil {
		t.Fatalf("Commit legacy without dedup/ridx: %v", err)
	}
	if replayed := collect(t, ctx, s); len(replayed) != 0 {
		t.Fatalf("replay after legacy commit = %v, want empty", receipts(replayed))
	}
	// 重复提交同样幂等。
	if err := s.Commit(ctx, "legacy"); err != nil {
		t.Fatalf("repeat Commit legacy: %v", err)
	}
}

// TestRedisStreamTrimsCommittedEntries 覆盖 #272：提交后按审计窗口裁剪已提交
// 条目，Stream 长度有界且不再重放。
func TestRedisStreamTrimsCommittedEntries(t *testing.T) {
	ctx := context.Background()
	s, client := testSpoolWith(t, Config{AuditWindow: -1}) // 立即裁剪
	const n = 16
	for i := range n {
		if _, err := s.Append(ctx, delivery(fmt.Sprintf("r-%d", i))); err != nil {
			t.Fatalf("Append(r-%d): %v", i, err)
		}
	}
	for i := range n {
		if err := s.Commit(ctx, transport.Receipt(fmt.Sprintf("r-%d", i))); err != nil {
			t.Fatalf("Commit(r-%d): %v", i, err)
		}
	}
	xlen, err := client.XLen(ctx, s.streamKey).Result()
	if err != nil {
		t.Fatalf("XLen: %v", err)
	}
	if xlen != 0 {
		t.Fatalf("stream length after all commits = %d, want 0", xlen)
	}
	if replayed := collect(t, ctx, s); len(replayed) != 0 {
		t.Fatalf("replay after trim = %v, want empty", receipts(replayed))
	}
	// 裁剪不影响后续追加：Seq 继续单调递增。
	stored, err := s.Append(ctx, delivery("after"))
	if err != nil {
		t.Fatalf("Append after trim: %v", err)
	}
	if stored.Seq != n+1 {
		t.Fatalf("seq after trim = %d, want %d", stored.Seq, n+1)
	}
}

func collect(t *testing.T, ctx context.Context, s *Spool) []transport.Delivery {
	t.Helper()
	ch, err := s.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	var out []transport.Delivery
	for d := range ch {
		out = append(out, d)
	}
	return out
}

func receipts(items []transport.Delivery) []transport.Receipt {
	out := make([]transport.Receipt, len(items))
	for i, d := range items {
		out[i] = d.Receipt
	}
	return out
}
