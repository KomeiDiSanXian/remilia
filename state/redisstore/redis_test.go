package redisstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/statetest"
)

// 修复 #276：Redis 与其它后端共享同一套一致性用例；未设置 REDIS_URL 时跳过。
func redisStore(t *testing.T) state.Store {
	t.Helper()
	s, _ := testStore(t)
	return s
}

func TestStateNilValueParity(t *testing.T) { statetest.NilValueParity(t, redisStore) }

func TestStateListOrderParity(t *testing.T) { statetest.ListOrderParity(t, redisStore) }

func TestStateContextCancellation(t *testing.T) { statetest.ContextCancellation(t, redisStore) }

func TestStateConformance(t *testing.T) {
	statetest.RunSuite(t, statetest.Suite{New: redisStore, TTLFallback: redisTTLContract})
}

// redisTTLContract 是 redisstore 的确定性 TTL 契约验证（#402/#405）：
// Redis 过期由服务端控制，不能注入时钟，因此用 PEXPIREAT(1) 固定过期时间
// 与 TTL 查询验证与内存/文件/SQLite 契约等价的语义，不依赖 sleep。
func redisTTLContract(t *testing.T, name string) {
	t.Helper()
	ctx := context.Background()
	s, client := testStore(t)
	expireNow := func(ns, key string) {
		t.Helper()
		if err := client.PExpireAt(ctx, s.k(ns, key), time.UnixMilli(1)).Err(); err != nil {
			t.Fatalf("PExpireAt(%s/%s): %v", ns, key, err)
		}
	}
	ttlOf := func(ns, key string) time.Duration {
		t.Helper()
		ttl, err := s.TTL(ctx, ns, key)
		if err != nil {
			t.Fatalf("TTL(%s/%s): %v", ns, key, err)
		}
		return ttl
	}
	switch name {
	case "TTLCAS":
		if ok, err := state.CASWithTTL(ctx, s, "ttl", "k", nil, []byte("v1"), time.Hour); err != nil || !ok {
			t.Fatalf("create = %v, %v", ok, err)
		}
		if ttl := ttlOf("ttl", "k"); ttl <= 0 || ttl > time.Hour {
			t.Fatalf("TTL after create = %v, want (0, 1h]", ttl)
		}
		expireNow("ttl", "k")
		if _, err := s.Get(ctx, "ttl", "k"); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("Get expired = %v, want ErrNotFound", err)
		}
		if ok, err := state.CASWithTTL(ctx, s, "ttl", "k", nil, []byte("v1"), time.Minute); err != nil || !ok {
			t.Fatalf("recreate = %v, %v", ok, err)
		}
		if ok, err := state.CASWithTTL(ctx, s, "ttl", "k", []byte("v1"), []byte("v2"), 2*time.Hour); err != nil || !ok {
			t.Fatalf("refresh = %v, %v", ok, err)
		}
		if got, err := s.Get(ctx, "ttl", "k"); err != nil || string(got) != "v2" {
			t.Fatalf("Get after refresh = %q, %v; want v2", got, err)
		}
		if ttl := ttlOf("ttl", "k"); ttl <= time.Hour || ttl > 2*time.Hour {
			t.Fatalf("TTL after refresh = %v, want (1h, 2h]", ttl)
		}
	case "TTLPreservation":
		if err := s.Put(ctx, "ttlkeep", "cas", []byte("v1"), state.WithTTL(time.Hour)); err != nil {
			t.Fatalf("Put: %v", err)
		}
		if ok, err := s.CAS(ctx, "ttlkeep", "cas", []byte("v1"), []byte("v2")); err != nil || !ok {
			t.Fatalf("CAS = %v, %v", ok, err)
		}
		if ttl := ttlOf("ttlkeep", "cas"); ttl <= 0 || ttl > time.Hour {
			t.Fatalf("TTL after CAS = %v, want preserved", ttl)
		}
		if err := s.Put(ctx, "ttlkeep", "mismatch", []byte("v1"), state.WithTTL(time.Hour)); err != nil {
			t.Fatalf("Put mismatch: %v", err)
		}
		if ok, err := s.CAS(ctx, "ttlkeep", "mismatch", []byte("wrong"), []byte("v2")); err != nil || ok {
			t.Fatalf("CAS mismatch = %v, %v", ok, err)
		}
		if ttl := ttlOf("ttlkeep", "mismatch"); ttl <= 0 || ttl > time.Hour {
			t.Fatalf("TTL after failed CAS = %v, want preserved", ttl)
		}
		if ok, err := state.DeleteIf(ctx, s, "ttlkeep", "mismatch", []byte("wrong")); err != nil || ok {
			t.Fatalf("DeleteIf mismatch = %v, %v", ok, err)
		}
		if ttl := ttlOf("ttlkeep", "mismatch"); ttl <= 0 || ttl > time.Hour {
			t.Fatalf("TTL after failed DeleteIf = %v, want preserved", ttl)
		}
		for _, key := range []string{"zero", "negative"} {
			if err := s.Put(ctx, "ttlkeep", key, []byte("v1"), state.WithTTL(time.Hour)); err != nil {
				t.Fatalf("Put %s: %v", key, err)
			}
			ttl := 0 * time.Second
			if key == "negative" {
				ttl = -time.Minute
			}
			if ok, err := state.CASWithTTL(ctx, s, "ttlkeep", key, []byte("v1"), []byte("v2"), ttl); err != nil || !ok {
				t.Fatalf("CASWithTTL(%s) = %v, %v", key, ok, err)
			}
			if got := ttlOf("ttlkeep", key); got <= 0 || got > time.Hour {
				t.Fatalf("TTL after CASWithTTL(%s) = %v, want preserved", key, got)
			}
		}
		expireNow("ttlkeep", "cas")
		if _, err := s.Get(ctx, "ttlkeep", "cas"); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("Get expired = %v, want ErrNotFound", err)
		}
	case "ExpiredValueCAS":
		if err := s.Put(ctx, "expired", "k", []byte("v1"), state.WithTTL(time.Hour)); err != nil {
			t.Fatalf("Put: %v", err)
		}
		expireNow("expired", "k")
		if ok, err := s.CAS(ctx, "expired", "k", []byte("v1"), []byte("v2")); err != nil || ok {
			t.Fatalf("CAS(expired old) = %v, %v; want false, nil", ok, err)
		}
		if _, err := s.Get(ctx, "expired", "k"); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("Get after expired CAS = %v, want ErrNotFound", err)
		}
		if ok, err := state.DeleteIf(ctx, s, "expired", "k", []byte("v1")); err != nil || ok {
			t.Fatalf("DeleteIf(expired) = %v, %v; want false, nil", ok, err)
		}
		if ok, err := s.CAS(ctx, "expired", "k", nil, []byte("v3")); err != nil || !ok {
			t.Fatalf("CAS(create after expiry) = %v, %v; want true, nil", ok, err)
		}
		if got, err := s.Get(ctx, "expired", "k"); err != nil || string(got) != "v3" {
			t.Fatalf("Get after recreate = %q, %v; want v3", got, err)
		}
		if err := s.Put(ctx, "expired", "k2", []byte("old"), state.WithTTL(time.Hour)); err != nil {
			t.Fatalf("Put k2: %v", err)
		}
		expireNow("expired", "k2")
		if ok, err := state.CASWithTTL(ctx, s, "expired", "k2", nil, []byte("new"), time.Minute); err != nil || !ok {
			t.Fatalf("CASWithTTL(create over expired) = %v, %v; want true, nil", ok, err)
		}
		if got, err := s.Get(ctx, "expired", "k2"); err != nil || string(got) != "new" {
			t.Fatalf("Get k2 = %q, %v; want new", got, err)
		}
	case "CASWithTTLNonPositive":
		if ok, err := state.CASWithTTL(ctx, s, "ttl", "new-zero", nil, []byte("v"), 0); err != nil || !ok {
			t.Fatalf("CASWithTTL new-zero = %v, %v", ok, err)
		}
		if ttl := ttlOf("ttl", "new-zero"); ttl >= 0 {
			t.Fatalf("TTL(new-zero) = %v, want no expiry (-1)", ttl)
		}
		if ok, err := state.CASWithTTL(ctx, s, "ttl", "new-pos", nil, []byte("v"), 2*time.Hour); err != nil || !ok {
			t.Fatalf("CASWithTTL new-pos = %v, %v", ok, err)
		}
		if ttl := ttlOf("ttl", "new-pos"); ttl <= time.Hour || ttl > 2*time.Hour {
			t.Fatalf("TTL(new-pos) = %v, want (1h, 2h]", ttl)
		}
		if err := s.Put(ctx, "ttl", "keep", []byte("v1"), state.WithTTL(time.Hour)); err != nil {
			t.Fatalf("Put keep: %v", err)
		}
		if ok, err := state.CASWithTTL(ctx, s, "ttl", "keep", []byte("v1"), []byte("v2"), -time.Minute); err != nil || !ok {
			t.Fatalf("CASWithTTL keep = %v, %v", ok, err)
		}
		if ttl := ttlOf("ttl", "keep"); ttl <= 0 || ttl > time.Hour {
			t.Fatalf("TTL after CASWithTTL(negative) = %v, want preserved", ttl)
		}
	default:
		t.Fatalf("unknown redis TTL contract case %q", name)
	}
}

func testStore(t *testing.T) (*Store, *redis.Client) {
	t.Helper()
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		t.Skip("REDIS_URL not set; skipping Redis state integration test")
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
	prefix := fmt.Sprintf("teststate:%d:%s:", os.Getpid(), rand.Text())
	s, err := Open(context.Background(), Config{
		Client: client,
		Prefix: prefix,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		iter := client.Scan(cleanupCtx, 0, escapeGlob(prefix)+"*", 256).Iterator()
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

func TestStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t)

	if err := s.Put(ctx, "perm", "u1", []byte("admin")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, err := s.Get(ctx, "perm", "u1")
	if err != nil || string(got) != "admin" {
		t.Fatalf("Get = %q %v", got, err)
	}
	if err := s.Put(ctx, "perm", "u2", []byte("user")); err != nil {
		t.Fatalf("Put2: %v", err)
	}
	list, err := s.List(ctx, "perm", "u", 10)
	if err != nil || len(list) != 2 {
		t.Fatalf("List = %+v %v", list, err)
	}
	if err := s.Delete(ctx, "perm", "u2"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := s.Get(ctx, "perm", "u2"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("Get deleted = %v", err)
	}
}

func TestStoreCAS(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t)

	ok, err := s.CAS(ctx, "ns", "k", nil, []byte("v1"))
	if err != nil || !ok {
		t.Fatalf("create = %v %v", ok, err)
	}
	ok, _ = s.CAS(ctx, "ns", "k", nil, []byte("v2"))
	if ok {
		t.Fatal("duplicate create should fail")
	}
	ok, err = s.CAS(ctx, "ns", "k", []byte("v1"), []byte("v2"))
	if err != nil || !ok {
		t.Fatalf("update = %v %v", ok, err)
	}
	got, _ := s.Get(ctx, "ns", "k")
	if !bytes.Equal(got, []byte("v2")) {
		t.Fatalf("value = %q", got)
	}
	// 修复 #230：普通 CAS 不匹配统一返回 (false, nil)。
	ok, err = s.CAS(ctx, "ns", "k", []byte("v1"), []byte("v3"))
	if ok || err != nil {
		t.Fatalf("stale CAS = %v %v; want false, nil", ok, err)
	}
	ok, err = s.CAS(ctx, "ns", "missing", []byte("v1"), []byte("v3"))
	if ok || err != nil {
		t.Fatalf("missing CAS = %v %v; want false, nil", ok, err)
	}
}

// TestStoreTTL 用 PEXPIRE 确定性模拟 Redis 过期，不依赖真实等待。
func TestStoreTTL(t *testing.T) {
	ctx := context.Background()
	s, client := testStore(t)

	if err := s.Put(ctx, "ns", "k", []byte("v"), state.WithTTL(time.Hour)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	ttl, err := s.TTL(ctx, "ns", "k")
	if err != nil || ttl <= 0 || ttl > time.Hour {
		t.Fatalf("TTL = %v, %v; want (0, 1h]", ttl, err)
	}
	if err := client.PExpire(ctx, s.k("ns", "k"), 0).Err(); err != nil {
		t.Fatalf("PExpire: %v", err)
	}
	if _, err := s.Get(ctx, "ns", "k"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("Get expired = %v", err)
	}
	// 诊断 TTL：不存在的 key 返回负值。
	if ttl, err := s.TTL(ctx, "ns", "missing"); err != nil || ttl >= 0 {
		t.Fatalf("TTL(missing) = %v, %v; want negative", ttl, err)
	}
}

// TestStoreTTLPreservationAndCASWithTTL 覆盖 CAS 保留 TTL、CASWithTTL 刷新/保留分支。
func TestStoreTTLPreservationAndCASWithTTL(t *testing.T) {
	ctx := context.Background()
	s, client := testStore(t)

	if err := s.Put(ctx, "ttl", "plain", []byte("v1"), state.WithTTL(time.Hour)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if ok, err := s.CAS(ctx, "ttl", "plain", []byte("v1"), []byte("v2")); err != nil || !ok {
		t.Fatalf("CAS: %v, %v", ok, err)
	}
	if ttl, err := s.TTL(ctx, "ttl", "plain"); err != nil || ttl <= 0 || ttl > time.Hour {
		t.Fatalf("TTL after plain CAS = %v, %v; want preserved (0,1h]", ttl, err)
	}

	if err := s.Put(ctx, "ttl", "mismatch", []byte("v1"), state.WithTTL(time.Hour)); err != nil {
		t.Fatalf("Put mismatch: %v", err)
	}
	if ok, err := s.CAS(ctx, "ttl", "mismatch", []byte("wrong"), []byte("v2")); err != nil || ok {
		t.Fatalf("CAS mismatch = %v, %v", ok, err)
	}
	if ttl, err := s.TTL(ctx, "ttl", "mismatch"); err != nil || ttl <= 0 {
		t.Fatalf("TTL after failed CAS = %v, %v; want preserved", ttl, err)
	}
	if ok, err := s.DeleteIf(ctx, "ttl", "mismatch", []byte("wrong")); err != nil || ok {
		t.Fatalf("DeleteIf mismatch = %v, %v", ok, err)
	}
	if ttl, err := s.TTL(ctx, "ttl", "mismatch"); err != nil || ttl <= 0 {
		t.Fatalf("TTL after failed DeleteIf = %v, %v; want preserved", ttl, err)
	}

	for _, tc := range []struct {
		key string
		ttl time.Duration
	}{
		{"cas-ttl-zero", 0},
		{"cas-ttl-neg", -time.Minute},
	} {
		if err := s.Put(ctx, "ttl", tc.key, []byte("v1"), state.WithTTL(time.Hour)); err != nil {
			t.Fatalf("Put %s: %v", tc.key, err)
		}
		if ok, err := s.CASWithTTL(ctx, "ttl", tc.key, []byte("v1"), []byte("v2"), tc.ttl); err != nil || !ok {
			t.Fatalf("CASWithTTL(%s, %s) = %v, %v", tc.key, tc.ttl, ok, err)
		}
		if ttl, err := s.TTL(ctx, "ttl", tc.key); err != nil || ttl <= 0 || ttl > time.Hour {
			t.Fatalf("TTL after CASWithTTL(%s) = %v, %v; want preserved", tc.key, ttl, err)
		}
	}

	if err := s.Put(ctx, "ttl", "refresh", []byte("v1"), state.WithTTL(time.Minute)); err != nil {
		t.Fatalf("Put refresh: %v", err)
	}
	if ok, err := s.CASWithTTL(ctx, "ttl", "refresh", []byte("v1"), []byte("v2"), 2*time.Hour); err != nil || !ok {
		t.Fatalf("CASWithTTL refresh = %v, %v", ok, err)
	}
	if ttl, err := s.TTL(ctx, "ttl", "refresh"); err != nil || ttl <= time.Hour || ttl > 2*time.Hour {
		t.Fatalf("TTL after refresh = %v, %v; want (1h,2h]", ttl, err)
	}

	// 新建 key：ttl<=0 不过期，ttl>0 生效。
	if ok, err := s.CASWithTTL(ctx, "ttl", "new-zero", nil, []byte("v"), 0); err != nil || !ok {
		t.Fatalf("CASWithTTL new-zero = %v, %v", ok, err)
	}
	if ttl, err := s.TTL(ctx, "ttl", "new-zero"); err != nil || ttl >= 0 {
		t.Fatalf("TTL(new-zero) = %v, %v; want no expiry (-1)", ttl, err)
	}
	if ok, err := s.CASWithTTL(ctx, "ttl", "new-pos", nil, []byte("v"), 2*time.Hour); err != nil || !ok {
		t.Fatalf("CASWithTTL new-pos = %v, %v", ok, err)
	}
	if ttl, err := s.TTL(ctx, "ttl", "new-pos"); err != nil || ttl <= time.Hour || ttl > 2*time.Hour {
		t.Fatalf("TTL(new-pos) = %v, %v; want (1h,2h]", ttl, err)
	}

	// 无 TTL 的 key 做普通 CAS 后仍无 TTL。
	if err := s.Put(ctx, "ttl", "no-ttl", []byte("v1")); err != nil {
		t.Fatalf("Put no-ttl: %v", err)
	}
	if ok, err := s.CAS(ctx, "ttl", "no-ttl", []byte("v1"), []byte("v2")); err != nil || !ok {
		t.Fatalf("CAS no-ttl = %v, %v", ok, err)
	}
	if ttl, err := s.TTL(ctx, "ttl", "no-ttl"); err != nil || ttl >= 0 {
		t.Fatalf("TTL(no-ttl) = %v, %v; want no expiry (-1)", ttl, err)
	}

	if ok, err := s.DeleteIf(ctx, "ttl", "mismatch", []byte("v1")); err != nil || !ok {
		t.Fatalf("DeleteIf match = %v, %v", ok, err)
	}
	if _, err := s.Get(ctx, "ttl", "mismatch"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("Get after DeleteIf = %v", err)
	}
	_ = client
}

// TestStoreExpiredValueCAS 用 PEXPIREAT(1) 构造已过期值，确定性验证过期值 CAS/DeleteIf。
func TestStoreExpiredValueCAS(t *testing.T) {
	ctx := context.Background()
	s, client := testStore(t)

	if err := s.Put(ctx, "exp", "k", []byte("v1"), state.WithTTL(time.Hour)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := client.PExpireAt(ctx, s.k("exp", "k"), time.UnixMilli(1)).Err(); err != nil {
		t.Fatalf("PExpireAt: %v", err)
	}
	if ok, err := s.CAS(ctx, "exp", "k", []byte("v1"), []byte("v2")); err != nil || ok {
		t.Fatalf("CAS(expired old) = %v, %v; want false, nil", ok, err)
	}
	if _, err := s.Get(ctx, "exp", "k"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("Get after expired CAS = %v, want ErrNotFound", err)
	}
	if ok, err := s.DeleteIf(ctx, "exp", "k", []byte("v1")); err != nil || ok {
		t.Fatalf("DeleteIf(expired) = %v, %v; want false, nil", ok, err)
	}
	if ok, err := s.CAS(ctx, "exp", "k", nil, []byte("v3")); err != nil || !ok {
		t.Fatalf("CAS(create after expiry) = %v, %v; want true, nil", ok, err)
	}
	if got, err := s.Get(ctx, "exp", "k"); err != nil || string(got) != "v3" {
		t.Fatalf("Get after recreate = %q, %v", got, err)
	}

	if err := s.Put(ctx, "exp", "k2", []byte("old"), state.WithTTL(time.Hour)); err != nil {
		t.Fatalf("Put k2: %v", err)
	}
	if err := client.PExpireAt(ctx, s.k("exp", "k2"), time.UnixMilli(1)).Err(); err != nil {
		t.Fatalf("PExpireAt k2: %v", err)
	}
	if ok, err := s.CASWithTTL(ctx, "exp", "k2", nil, []byte("new"), time.Minute); err != nil || !ok {
		t.Fatalf("CASWithTTL(create over expired) = %v, %v; want true, nil", ok, err)
	}
	if ttl, err := s.TTL(ctx, "exp", "k2"); err != nil || ttl <= 0 || ttl > time.Minute {
		t.Fatalf("TTL(k2) = %v, %v; want (0,1m]", ttl, err)
	}

	// 空值在 Lua CAS/DeleteIf 中与其它后端一致。
	if err := s.Put(ctx, "exp", "empty", nil); err != nil {
		t.Fatalf("Put empty: %v", err)
	}
	if ok, err := s.CAS(ctx, "exp", "empty", []byte{}, []byte("x")); err != nil || !ok {
		t.Fatalf("CAS empty = %v, %v", ok, err)
	}
	if err := s.Put(ctx, "exp", "empty2", nil); err != nil {
		t.Fatalf("Put empty2: %v", err)
	}
	if ok, err := s.DeleteIf(ctx, "exp", "empty2", []byte{}); err != nil || !ok {
		t.Fatalf("DeleteIf empty = %v, %v", ok, err)
	}
}

// TestStoreCloseOwnership 校验注入 client 时 Close 不关闭外部 client；自建 client 会被关闭。
func TestStoreCloseOwnership(t *testing.T) {
	ctx := context.Background()
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		t.Skip("REDIS_URL not set; skipping Redis state ownership test")
	}
	opt, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}

	shared := redis.NewClient(opt)
	defer func() { _ = shared.Close() }()
	s, err := Open(ctx, Config{Client: shared, Prefix: fmt.Sprintf("teststate:%d:%s:", os.Getpid(), rand.Text()) + "shared:"})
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
		Prefix:   fmt.Sprintf("teststate:%d:%s:", os.Getpid(), rand.Text()) + "owned:",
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
