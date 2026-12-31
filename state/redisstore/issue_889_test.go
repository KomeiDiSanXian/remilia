package redisstore

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type fakeStoreKey struct {
	value string
	// pttl 语义与 Redis PTTL 一致：-1 无过期，0 表示剩余不足 1ms 仍将过期，
	// >0 为剩余毫秒。
	pttl int64
}

// fakeStoreRedis 是 #889 的确定性 RESP 假服务端：执行 CAS Lua 脚本的等价
// 语义并保留 PTTL=0 边界，用于回归亚毫秒 TTL 与 PTTL=0 保留过期语义。
type fakeStoreRedis struct {
	mu         sync.Mutex
	keys       map[string]fakeStoreKey
	lastNewTTL string
}

func newFakeStoreRedis() *fakeStoreRedis {
	return &fakeStoreRedis{keys: make(map[string]fakeStoreKey)}
}

func (s *fakeStoreRedis) setKey(key, value string, pttl int64) {
	s.mu.Lock()
	s.keys[key] = fakeStoreKey{value: value, pttl: pttl}
	s.mu.Unlock()
}

func (s *fakeStoreRedis) key(key string) (fakeStoreKey, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	value, ok := s.keys[key]
	return value, ok
}

func (s *fakeStoreRedis) observedTTL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastNewTTL
}

func (s *fakeStoreRedis) handle(args []string) any {
	if len(args) == 0 {
		return testutil.RESPError("ERR empty command")
	}
	cmd := strings.ToUpper(args[0])
	s.mu.Lock()
	defer s.mu.Unlock()
	switch cmd {
	case "HELLO":
		return testutil.RESPError("ERR unknown command 'HELLO'")
	case "PING":
		return testutil.RESPSimple("PONG")
	case "CLIENT":
		return testutil.RESPSimple("OK")
	case "EVAL":
		if len(args) < 3 {
			return testutil.RESPError("ERR wrong number of arguments for 'eval'")
		}
		return s.evalLocked(args[1], args[2:])
	case "EVALSHA":
		if len(args) < 3 {
			return testutil.RESPError("ERR wrong number of arguments for 'evalsha'")
		}
		sum := sha1.Sum([]byte(casScriptSource))
		if hex.EncodeToString(sum[:]) == args[1] {
			return s.evalLocked(casScriptSource, args[2:])
		}
		return testutil.RESPError("NOSCRIPT No matching script. Please use EVAL.")
	default:
		return testutil.RESPError("ERR unknown command '" + cmd + "'")
	}
}

func (s *fakeStoreRedis) evalLocked(script string, rest []string) any {
	if script != casScriptSource {
		return testutil.RESPError("ERR unexpected script")
	}
	if !strings.Contains(script, "if ttl >= 0 then") ||
		!strings.Contains(script, "math.max(ttl, 1)") {
		return testutil.RESPError("ERR cas script missing PTTL>=0 fix")
	}
	if len(rest) < 1 {
		return testutil.RESPError("ERR missing numkeys")
	}
	numKeys, err := strconv.Atoi(rest[0])
	if err != nil || numKeys != 1 || len(rest) != 1+numKeys+4 {
		return testutil.RESPError("ERR cas script expects 1 key and 4 args")
	}
	key := rest[1]
	argv := rest[1+numKeys:]
	expectMissing := argv[0] == "1"
	cur, exists := s.keys[key]
	if expectMissing {
		if exists {
			return int64(0)
		}
	} else if !exists || cur.value != argv[1] {
		return int64(0)
	}
	oldPTTL := int64(-2)
	if exists {
		oldPTTL = cur.pttl
	}
	newTTL, err := strconv.ParseInt(argv[3], 10, 64)
	if err != nil {
		return testutil.RESPError("ERR invalid ttl")
	}
	s.lastNewTTL = argv[3]
	if newTTL > 0 {
		s.keys[key] = fakeStoreKey{value: argv[2], pttl: newTTL}
		return int64(1)
	}
	switch {
	case oldPTTL >= 0:
		preserved := max(oldPTTL, 1)
		s.keys[key] = fakeStoreKey{value: argv[2], pttl: preserved}
	default:
		s.keys[key] = fakeStoreKey{value: argv[2], pttl: -1}
	}
	return int64(1)
}

func newFakeStore(t *testing.T) (*Store, *fakeStoreRedis, *redis.Client) {
	t.Helper()
	state := newFakeStoreRedis()
	srv := testutil.StartRESPServer(t, state.handle)
	client := redis.NewClient(&redis.Options{Addr: srv.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	store, err := Open(context.Background(), Config{Client: client, Prefix: "state:"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store, state, client
}

func TestRedisStoreCASWithTTLPositiveSubMillisAndPTTLZero889(t *testing.T) {
	ctx := context.Background()
	store, state, _ := newFakeStore(t)

	ok, err := store.CASWithTTL(ctx, "ns", "sub-ms", nil, []byte("v1"), 500*time.Microsecond)
	if err != nil || !ok {
		t.Fatalf("CASWithTTL(500us create) = %v, %v; want true, nil", ok, err)
	}
	if got := state.observedTTL(); got != "1" {
		t.Fatalf("script newttl arg for 500us = %q, want 1 (not 0 preserve branch)", got)
	}
	stored, exists := state.key(store.k("ns", "sub-ms"))
	if !exists || stored.value != "v1" || stored.pttl != 1 {
		t.Fatalf("stored key after sub-ms create = %+v/%v, want v1 with 1ms expiry", stored, exists)
	}

	// ttl<=0 保留现有 TTL（不重新设置过期）。
	state.setKey(store.k("ns", "keep"), "old", 5000)
	state.lastNewTTL = ""
	ok, err = store.CASWithTTL(ctx, "ns", "keep", []byte("old"), []byte("new"), 0)
	if err != nil || !ok {
		t.Fatalf("CASWithTTL(ttl=0) = %v, %v; want true, nil", ok, err)
	}
	if got := state.observedTTL(); got != "0" {
		t.Fatalf("script newttl arg for ttl=0 = %q, want 0", got)
	}
	if stored, _ := state.key(store.k("ns", "keep")); stored.value != "new" || stored.pttl != 5000 {
		t.Fatalf("stored key after ttl=0 CAS = %+v, want value new with preserved pttl 5000", stored)
	}
	ok, err = store.CASWithTTL(ctx, "ns", "keep", []byte("new"), []byte("new2"), -time.Minute)
	if err != nil || !ok {
		t.Fatalf("CASWithTTL(ttl<0) = %v, %v; want true, nil", ok, err)
	}
	if stored, _ := state.key(store.k("ns", "keep")); stored.value != "new2" || stored.pttl != 5000 {
		t.Fatalf("stored key after negative ttl CAS = %+v, want preserved pttl 5000", stored)
	}

	// PTTL=0：key 仍将过期（<1ms），CAS 后不得退化为持久 key。
	state.setKey(store.k("ns", "pttl0"), "old", 0)
	ok, err = store.CASWithTTL(ctx, "ns", "pttl0", []byte("old"), []byte("new"), 0)
	if err != nil || !ok {
		t.Fatalf("CASWithTTL(PTTL=0) = %v, %v; want true, nil", ok, err)
	}
	if stored, _ := state.key(store.k("ns", "pttl0")); stored.value != "new" || stored.pttl != 1 {
		t.Fatalf("stored key after PTTL=0 CAS = %+v, want expiring (pttl 1), not persistent", stored)
	}

	// 既有持久 key 的 CAS 仍保持持久。
	state.setKey(store.k("ns", "persistent"), "old", -1)
	ok, err = store.CASWithTTL(ctx, "ns", "persistent", []byte("old"), []byte("new"), 0)
	if err != nil || !ok {
		t.Fatalf("CASWithTTL(persistent) = %v, %v; want true, nil", ok, err)
	}
	if stored, _ := state.key(store.k("ns", "persistent")); stored.pttl != -1 {
		t.Fatalf("persistent key after CAS pttl = %d, want -1", stored.pttl)
	}
}

func TestRedisStoreCASScriptPTTLZeroContract889(t *testing.T) {
	for _, needle := range []string{
		"local ttl = redis.call('PTTL', KEYS[1])",
		"if ttl >= 0 then redis.call('PEXPIRE', KEYS[1], math.max(ttl, 1)) end",
	} {
		if !strings.Contains(casScriptSource, needle) {
			t.Fatalf("casScript missing required PTTL contract %q", needle)
		}
	}
}

// TestRedisStoreCASWithTTLSubMillisService889 是 #889 的真实 Redis 服务测试：
// 未设置 REDIS_URL 时显式跳过，由 CI Redis service 执行。PTTL=0 的毫秒级
// 边界无法在真实 Redis 上确定性构造，由确定性假服务端与脚本契约测试覆盖。
func TestRedisStoreCASWithTTLSubMillisService889(t *testing.T) {
	if os.Getenv("REDIS_URL") == "" {
		t.Skip("REDIS_URL not set; skipping #889 Redis state CASWithTTL service test (env-gated)")
	}
	ctx := context.Background()
	store, _ := testStore(t)

	ok, err := store.CASWithTTL(ctx, "ttl889", "sub-ms", nil, []byte("v1"), 500*time.Microsecond)
	if err != nil || !ok {
		t.Fatalf("CASWithTTL(500us create) = %v, %v; want true, nil", ok, err)
	}
	ttl, err := store.TTL(ctx, "ttl889", "sub-ms")
	if err != nil {
		t.Fatalf("TTL(sub-ms): %v", err)
	}
	// 1ms TTL 可能在查询前已过期（-2），但绝不能是持久 key（-1）。
	if ttl == -1 {
		t.Fatalf("sub-ms CAS produced persistent key (TTL=%v), want expiring", ttl)
	}

	if err := store.Put(ctx, "ttl889", "keep", []byte("v1"), state.WithTTL(time.Hour)); err != nil {
		t.Fatalf("Put keep: %v", err)
	}
	ok, err = store.CASWithTTL(ctx, "ttl889", "keep", []byte("v1"), []byte("v2"), 0)
	if err != nil || !ok {
		t.Fatalf("CASWithTTL(ttl=0 preserve) = %v, %v; want true, nil", ok, err)
	}
	ttl, err = store.TTL(ctx, "ttl889", "keep")
	if err != nil || ttl <= 0 || ttl > time.Hour {
		t.Fatalf("TTL after preserve CAS = %v, %v; want (0, 1h]", ttl, err)
	}
}
