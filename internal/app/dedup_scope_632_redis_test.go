package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

// TestSharedRedisDedupSentScopeByAccountIntegration632 是 env-gated Redis
// 集成回归（#632）：两个账号共享同一真实 Redis 时相同 claim/effect key 互不抑制。
// 本地未设置 REDIS_URL 时显式跳过；CI Redis service 会执行。
func TestSharedRedisDedupSentScopeByAccountIntegration632(t *testing.T) {
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		t.Skip("REDIS_URL not set; skipping Redis dedup/sent account-scope integration test")
	}
	opt, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}
	client := redis.NewClient(opt)
	t.Cleanup(func() { _ = client.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("Ping Redis: %v", err)
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	suffix := hex.EncodeToString(b[:])
	acctA := identity.AccountRef{Tenant: "t632", Platform: "telegram", Account: "a-" + suffix}
	acctB := identity.AccountRef{Tenant: "t632", Platform: "telegram", Account: "b-" + suffix}
	cfg := &Config{HA: HAConfig{
		Lease:  LeaseConfig{Backend: "memory"},
		Spool:  SpoolConfig{Backend: "redis", Addr: opt.Addr},
		Outbox: OutboxConfig{Backend: "file"},
	}}
	t.Cleanup(func() {
		cleanup, cancelCleanup := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelCleanup()
		prefixes := []string{"dedup:" + acctA.Key() + ":*", "dedup:" + acctB.Key() + ":*", "sent:" + acctA.Key() + ":*", "sent:" + acctB.Key() + ":*"}
		for _, pattern := range prefixes {
			keys, _ := client.Keys(cleanup, pattern).Result()
			if len(keys) > 0 {
				_ = client.Del(cleanup, keys...).Err()
			}
		}
	})
	da, ca, err := BuildDedup(ctx, cfg, acctA)
	if err != nil {
		t.Fatalf("BuildDedup A: %v", err)
	}
	t.Cleanup(func() { _ = ca() })
	db, cb, err := BuildDedup(ctx, cfg, acctB)
	if err != nil {
		t.Fatalf("BuildDedup B: %v", err)
	}
	t.Cleanup(func() { _ = cb() })
	if ok, err := da.Claim(ctx, "tg:1/1", time.Minute); err != nil || !ok {
		t.Fatalf("dedup A claim = %v/%v", ok, err)
	}
	if ok, err := db.Claim(ctx, "tg:1/1", time.Minute); err != nil || !ok {
		t.Fatalf("dedup B claim same key = %v/%v, want true", ok, err)
	}
	sa, csa, err := BuildSentStore(ctx, cfg, acctA)
	if err != nil {
		t.Fatalf("BuildSentStore A: %v", err)
	}
	t.Cleanup(func() { _ = csa() })
	sb, csb, err := BuildSentStore(ctx, cfg, acctB)
	if err != nil {
		t.Fatalf("BuildSentStore B: %v", err)
	}
	t.Cleanup(func() { _ = csb() })
	if err := sa.Mark(ctx, "effect:shared", time.Minute); err != nil {
		t.Fatalf("sent A mark: %v", err)
	}
	if seen, err := sb.Seen(ctx, "effect:shared"); err != nil || seen {
		t.Fatalf("sent B seen same key = %v/%v, want false", seen, err)
	}
}
