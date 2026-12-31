package redislease

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
)

// fakeLeaseRedis 是 #889 的确定性 RESP 假服务端：SCAN 按 pageSize 分页返回
// 游标，用于验证 Watch 会遍历全部游标页而不是只读 cursor=0 的第一页。
type fakeLeaseRedis struct {
	mu       sync.Mutex
	keys     map[string]string
	pageSize int
	scans    int
}

func newFakeLeaseRedis(pageSize int) *fakeLeaseRedis {
	return &fakeLeaseRedis{keys: make(map[string]string), pageSize: pageSize}
}

func (s *fakeLeaseRedis) set(key, value string) {
	s.mu.Lock()
	s.keys[key] = value
	s.mu.Unlock()
}

func (s *fakeLeaseRedis) scanCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.scans
}

func (s *fakeLeaseRedis) handle(args []string) any {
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
	case "GET":
		if len(args) < 2 {
			return testutil.RESPError("ERR wrong number of arguments for 'get'")
		}
		raw, ok := s.keys[args[1]]
		if !ok {
			return nil
		}
		return raw
	case "SCAN":
		if len(args) < 2 {
			return testutil.RESPError("ERR wrong number of arguments for 'scan'")
		}
		cursor, err := strconv.Atoi(args[1])
		if err != nil || cursor < 0 {
			return testutil.RESPError("ERR invalid cursor")
		}
		pattern := "*"
		for i := 2; i+1 < len(args); i += 2 {
			if strings.EqualFold(args[i], "MATCH") {
				pattern = args[i+1]
			}
		}
		all := make([]string, 0, len(s.keys))
		for key := range s.keys {
			if matchSimpleGlob(pattern, key) {
				all = append(all, key)
			}
		}
		sort.Strings(all)
		s.scans++
		if cursor > len(all) {
			cursor = len(all)
		}
		end := min(cursor+s.pageSize, len(all))
		page := append([]string(nil), all[cursor:end]...)
		next := 0
		if end < len(all) {
			next = end
		}
		out := make(testutil.RESPArray, 0, len(page))
		for _, key := range page {
			out = append(out, key)
		}
		return testutil.RESPArray{strconv.Itoa(next), out}
	default:
		return testutil.RESPError("ERR unknown command '" + cmd + "'")
	}
}

func matchSimpleGlob(pattern, key string) bool {
	if !strings.HasSuffix(pattern, "*") {
		return pattern == key
	}
	return strings.HasPrefix(key, strings.TrimSuffix(pattern, "*"))
}

func TestRedisLeaseWatchScansAllCursorPages889(t *testing.T) {
	ctx := context.Background()
	prefix := "testlease889:"
	state := newFakeLeaseRedis(2)
	want := map[string]lease.Assignment{
		prefix + "{lease-a}": {Key: "lease-a", Owner: "owner-a", Epoch: 1},
		prefix + "{lease-b}": {Key: "lease-b", Owner: "owner-b", Epoch: 2},
		prefix + "{lease-c}": {Key: "lease-c", Owner: "owner-c", Epoch: 3},
	}
	state.set(prefix+"{lease-a}", "owner-a|1")
	state.set(prefix+"{lease-b}", "owner-b|2")
	state.set(prefix+"{lease-c}", "owner-c|3")
	state.set(prefix+"{lease-a}:epoch", "1")

	srv := testutil.StartRESPServer(t, state.handle)
	client := redis.NewClient(&redis.Options{Addr: srv.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	w := mustOpenRedisLease(t, Config{
		Client:        client,
		Owner:         "watcher",
		Prefix:        prefix,
		WatchInterval: time.Millisecond,
	})

	values, err := w.scanLeaseValues(ctx)
	if err != nil {
		t.Fatalf("scanLeaseValues: %v", err)
	}
	if len(values) != len(want) {
		t.Fatalf("scanLeaseValues returned %d keys, want %d (all SCAN pages)", len(values), len(want))
	}
	for key := range want {
		if _, ok := values[key]; !ok {
			t.Fatalf("scanLeaseValues missing key %q across pages", key)
		}
	}
	if state.scanCalls() < 2 {
		t.Fatalf("SCAN calls = %d, want >= 2 pages", state.scanCalls())
	}

	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch, err := w.Watch(watchCtx)
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}
	seen := make(map[string]lease.Assignment, len(want))
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for len(seen) < len(want) {
		select {
		case got, ok := <-ch:
			if !ok {
				t.Fatal("Watch channel closed before all pages were observed")
			}
			full := prefix + "{" + got.Key + "}"
			expected, known := want[full]
			if !known {
				t.Fatalf("unexpected assignment %+v", got)
			}
			if got != expected {
				t.Fatalf("assignment = %+v, want %+v", got, expected)
			}
			seen[full] = got
		case <-deadline.C:
			t.Fatalf("timed out waiting for assignments from all SCAN pages: seen=%v", seen)
		}
	}
	cancel()
	for range ch {
	}

	canceled, cancelNow := context.WithCancel(ctx)
	cancelNow()
	if _, err := w.scanLeaseValues(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("scanLeaseValues(canceled) = %v, want context.Canceled", err)
	}
}

func mustOpenRedisLease(t *testing.T, cfg Config) *Assigner {
	t.Helper()
	a, err := Open(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

// TestRedisLeaseWatchScanAllPagesService889 是 #889 的真实 Redis 服务测试：
// 未设置 REDIS_URL 时显式跳过，由 CI Redis service 执行。
func TestRedisLeaseWatchScanAllPagesService889(t *testing.T) {
	if os.Getenv("REDIS_URL") == "" {
		t.Skip("REDIS_URL not set; skipping #889 Redis lease Watch pagination service test (env-gated)")
	}
	ctx := context.Background()
	b := newRedisTestBackend(t)
	const total = 130
	for i := range total {
		key := fmt.Sprintf("%s{svc-%03d}", b.prefix, i)
		if err := b.client.Set(ctx, key, fmt.Sprintf("owner-%03d|1", i), 0).Err(); err != nil {
			t.Fatalf("seed lease key %d: %v", i, err)
		}
	}
	if err := b.client.Set(ctx, b.prefix+"{svc-000}:epoch", "1", 0).Err(); err != nil {
		t.Fatalf("seed epoch key: %v", err)
	}
	w := mustOpenRedisLease(t, Config{
		Client: b.client,
		Owner:  "watcher-889",
		Prefix: b.prefix,
	})
	values, err := w.scanLeaseValues(ctx)
	if err != nil {
		t.Fatalf("scanLeaseValues: %v", err)
	}
	if len(values) != total {
		t.Fatalf("scanLeaseValues returned %d keys, want %d (all SCAN pages)", len(values), total)
	}
	for i := range total {
		key := fmt.Sprintf("%s{svc-%03d}", b.prefix, i)
		if _, ok := values[key]; !ok {
			t.Fatalf("scanLeaseValues missing seeded key %q", key)
		}
	}
	if _, ok := values[b.prefix+"{svc-000}:epoch"]; ok {
		t.Fatal("scanLeaseValues included :epoch sidecar key")
	}
}
