package redisdedup

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func testStore(t *testing.T) (*Store, *redis.Client) {
	t.Helper()
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		t.Skip("REDIS_URL not set; skipping Redis DedupStore integration test")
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
	prefix := fmt.Sprintf("testdedup:%d:%s:", os.Getpid(), rand.Text())
	s, err := Open(context.Background(), Config{Client: client, Prefix: prefix})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		iter := client.Scan(cleanupCtx, 0, prefix+"*", 256).Iterator()
		var keys []string
		for key := range iter.Vals(cleanupCtx) {
			keys = append(keys, key)
		}
		if len(keys) > 0 {
			_ = client.Del(cleanupCtx, keys...).Err()
		}
		_ = client.Close()
	})
	return s, client
}

func TestClaimReleaseExpiry(t *testing.T) {
	ctx := context.Background()
	s, client := testStore(t)

	ok, err := s.Claim(ctx, "k", time.Minute)
	if err != nil || !ok {
		t.Fatalf("first Claim = %v, %v", ok, err)
	}
	if ttl, err := client.PTTL(ctx, s.prefix+"k").Result(); err != nil || ttl <= 0 || ttl > time.Minute {
		t.Fatalf("PTTL after Claim = %v, %v; want (0,1m]", ttl, err)
	}
	ok, err = s.Claim(ctx, "k", time.Minute)
	if err != nil || ok {
		t.Fatalf("second Claim = %v, %v; want false", ok, err)
	}
	if err := s.Release(ctx, "k"); err != nil {
		t.Fatalf("Release: %v", err)
	}
	ok, err = s.Claim(ctx, "k", time.Minute)
	if err != nil || !ok {
		t.Fatalf("Claim after release = %v, %v", ok, err)
	}

	// 确定性模拟过期：把 key 到期时间设在过去，Claim 必须重新成功（不依赖 sleep）。
	if err := client.PExpireAt(ctx, s.prefix+"k", time.UnixMilli(1)).Err(); err != nil {
		t.Fatalf("PExpireAt: %v", err)
	}
	ok, err = s.Claim(ctx, "k", time.Minute)
	if err != nil || !ok {
		t.Fatalf("Claim after expiry = %v, %v", ok, err)
	}
}

func TestClaimValidationAndContext(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t)

	if ok, err := s.Claim(ctx, "", time.Minute); err == nil || ok {
		t.Fatalf("Claim(empty key) = %v, %v; want error", ok, err)
	}
	for _, ttl := range []time.Duration{0, -time.Second} {
		if ok, err := s.Claim(ctx, "k", ttl); err == nil || ok {
			t.Fatalf("Claim(ttl=%s) = %v, %v; want error", ttl, ok, err)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if ok, err := s.Claim(canceled, "k", time.Minute); !errors.Is(err, context.Canceled) || ok {
		t.Fatalf("Claim(canceled) = %v, %v; want context.Canceled", ok, err)
	}
	if err := s.Release(canceled, "k"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Release(canceled) = %v; want context.Canceled", err)
	}
}

func TestClaimStatusStatesAndLegacyValue886(t *testing.T) {
	ctx := context.Background()
	s, client := testStore(t)

	first, err := s.ClaimStatus(ctx, "k", time.Minute)
	if err != nil || !first.Acquired || first.State != state.ClaimStateInProgress {
		t.Fatalf("first ClaimStatus = %+v, %v; want acquired in_progress", first, err)
	}
	second, err := s.ClaimStatus(ctx, "k", time.Minute)
	if err != nil || second.Acquired || second.State != state.ClaimStateInProgress {
		t.Fatalf("second ClaimStatus = %+v, %v; want not acquired in_progress", second, err)
	}
	if err := s.MarkClaimDone(ctx, "k", time.Minute); err != nil {
		t.Fatalf("MarkClaimDone: %v", err)
	}
	done, err := s.ClaimStatus(ctx, "k", time.Minute)
	if err != nil || done.Acquired || done.State != state.ClaimStateDone {
		t.Fatalf("ClaimStatus after done = %+v, %v; want not acquired done", done, err)
	}
	if ok, err := s.Claim(ctx, "k", time.Minute); err != nil || ok {
		t.Fatalf("Claim after done = %v, %v; want false, nil", ok, err)
	}
	if err := s.Release(ctx, "k"); err != nil {
		t.Fatalf("Release: %v", err)
	}
	retry, err := s.ClaimStatus(ctx, "k", time.Minute)
	if err != nil || !retry.Acquired || retry.State != state.ClaimStateInProgress {
		t.Fatalf("ClaimStatus after release = %+v, %v; want acquired in_progress", retry, err)
	}
	if err := s.MarkClaimFailed(ctx, "k", time.Minute); err != nil {
		t.Fatalf("MarkClaimFailed: %v", err)
	}
	afterFail, err := s.ClaimStatus(ctx, "k", time.Minute)
	if err != nil || !afterFail.Acquired || afterFail.State != state.ClaimStateInProgress {
		t.Fatalf("ClaimStatus after failure = %+v, %v; want acquired in_progress", afterFail, err)
	}

	// 旧版本 "1" 无法证明终态已完成，必须按 in_progress 保守处理。
	if err := client.Set(ctx, s.prefix+"legacy", "1", time.Minute).Err(); err != nil {
		t.Fatalf("seed legacy key: %v", err)
	}
	legacy, err := s.ClaimStatus(ctx, "legacy", time.Minute)
	if err != nil || legacy.Acquired || legacy.State != state.ClaimStateInProgress {
		t.Fatalf("legacy ClaimStatus = %+v, %v; want not acquired in_progress", legacy, err)
	}
}

func TestCloseOwnership(t *testing.T) {
	ctx := context.Background()
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		t.Skip("REDIS_URL not set; skipping Redis DedupStore ownership test")
	}
	opt, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}

	shared := redis.NewClient(opt)
	defer func() { _ = shared.Close() }()
	s, err := Open(ctx, Config{Client: shared, Prefix: fmt.Sprintf("testdedup:%d:%s:shared:", os.Getpid(), rand.Text())})
	if err != nil {
		t.Fatalf("Open shared: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close shared: %v", err)
	}
	if err := shared.Ping(ctx).Err(); err != nil {
		t.Fatalf("injected client was closed by Store.Close: %v", err)
	}

	owned, err := Open(ctx, Config{
		Addr:     opt.Addr,
		Username: opt.Username,
		Password: opt.Password,
		DB:       opt.DB,
		Prefix:   fmt.Sprintf("testdedup:%d:%s:owned:", os.Getpid(), rand.Text()),
	})
	if err != nil {
		t.Fatalf("Open owned: %v", err)
	}
	client := owned.client
	if err := owned.Close(); err != nil {
		t.Fatalf("Close owned: %v", err)
	}
	if err := client.Ping(ctx).Err(); err == nil {
		t.Fatal("owned client should be closed after Store.Close")
	}
}
