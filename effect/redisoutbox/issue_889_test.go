package redisoutbox

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
)

// fakeOutboxRedis 是 #889 的确定性 RESP 假服务端：提供 XRANGE 与 Requeue Lua
// 脚本的等价语义，用于在无 Redis daemon 时回归 Effect.ID-only 重入队与
// ShardQueueSize 配额检查。
type fakeOutboxRedis struct {
	mu      sync.Mutex
	streams map[string]map[string]map[string]string
	lists   map[string][]string
	hashes  map[string]map[string]string
	kv      map[string]string
	zsets   map[string]map[string]float64
}

func newFakeOutboxRedis() *fakeOutboxRedis {
	return &fakeOutboxRedis{
		streams: make(map[string]map[string]map[string]string),
		lists:   make(map[string][]string),
		hashes:  make(map[string]map[string]string),
		kv:      make(map[string]string),
		zsets:   make(map[string]map[string]float64),
	}
}

func (s *fakeOutboxRedis) seedDLQ(key, id string, values map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.streams[key] == nil {
		s.streams[key] = make(map[string]map[string]string)
	}
	fields := make(map[string]string, len(values))
	for k, v := range values {
		fields[k] = fmt.Sprint(v)
	}
	s.streams[key][id] = fields
}

func (s *fakeOutboxRedis) hasStreamEntry(key, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.streams[key][id]
	return ok
}

func (s *fakeOutboxRedis) listEntries(key string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.lists[key]...)
}

func (s *fakeOutboxRedis) hashFields(key string) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]string, len(s.hashes[key]))
	maps.Copy(out, s.hashes[key])
	return out
}

func (s *fakeOutboxRedis) value(key string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.kv[key]
}

func (s *fakeOutboxRedis) zscore(key, member string) (float64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	score, ok := s.zsets[key][member]
	return score, ok
}

func (s *fakeOutboxRedis) handle(args []string) any {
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
		raw, ok := s.kv[args[1]]
		if !ok {
			return nil
		}
		return raw
	case "XRANGE":
		if len(args) < 4 {
			return testutil.RESPError("ERR wrong number of arguments for 'xrange'")
		}
		return s.xrangeLocked(args[1], args[2], args[3], args[4:])
	case "EVAL":
		if len(args) < 3 {
			return testutil.RESPError("ERR wrong number of arguments for 'eval'")
		}
		return s.evalLocked(args[1], args[2:])
	case "EVALSHA":
		if len(args) < 3 {
			return testutil.RESPError("ERR wrong number of arguments for 'evalsha'")
		}
		sum := sha1.Sum([]byte(requeueScriptSource))
		if hex.EncodeToString(sum[:]) == args[1] {
			return s.evalLocked(requeueScriptSource, args[2:])
		}
		return testutil.RESPError("NOSCRIPT No matching script. Please use EVAL.")
	default:
		return testutil.RESPError("ERR unknown command '" + cmd + "'")
	}
}

func (s *fakeOutboxRedis) xrangeLocked(key, start, end string, rest []string) any {
	entries := s.streams[key]
	if len(entries) == 0 {
		return testutil.RESPArray{}
	}
	parse := func(raw, def string) (uint64, uint64, bool, bool) {
		if raw == def {
			return 0, 0, true, false
		}
		exclusive := strings.HasPrefix(raw, "(")
		if exclusive {
			raw = raw[1:]
		}
		ms, seq, ok := parseFakeOutboxID(raw)
		if !ok {
			return 0, 0, false, false
		}
		return ms, seq, exclusive, true
	}
	startMs, startSeq, startExclusive, hasStart := parse(start, "-")
	endMs, endSeq, endExclusive, hasEnd := parse(end, "+")
	if !hasStart || !hasEnd {
		return testutil.RESPError("ERR invalid stream ID")
	}
	limit := int64(-1)
	for i := 0; i+1 < len(rest); i += 2 {
		if strings.EqualFold(rest[i], "COUNT") {
			if n, err := strconv.ParseInt(rest[i+1], 10, 64); err == nil {
				limit = n
			}
		}
	}
	ids := make([]string, 0, len(entries))
	for id := range entries {
		ids = append(ids, id)
	}
	sortIDs := func(a, b string) bool {
		am, as, aok := parseFakeOutboxID(a)
		bm, bs, bok := parseFakeOutboxID(b)
		if !aok || !bok {
			return a < b
		}
		if am == bm {
			return as < bs
		}
		return am < bm
	}
	for i := 0; i < len(ids); i++ {
		for j := i + 1; j < len(ids); j++ {
			if sortIDs(ids[j], ids[i]) {
				ids[i], ids[j] = ids[j], ids[i]
			}
		}
	}
	out := testutil.RESPArray{}
	for _, id := range ids {
		ms, seq, ok := parseFakeOutboxID(id)
		if !ok {
			continue
		}
		if start != "-" {
			cmp := compareFakeOutboxID(ms, seq, startMs, startSeq)
			if startExclusive {
				if cmp <= 0 {
					continue
				}
			} else if cmp < 0 {
				continue
			}
		}
		if end != "+" {
			cmp := compareFakeOutboxID(ms, seq, endMs, endSeq)
			if endExclusive {
				if cmp >= 0 {
					break
				}
			} else if cmp > 0 {
				break
			}
		}
		fields := entries[id]
		flat := testutil.RESPArray{}
		for field, value := range fields {
			flat = append(flat, field, value)
		}
		out = append(out, testutil.RESPArray{id, flat})
		if limit > 0 && int64(len(out)) >= limit {
			break
		}
	}
	return out
}

func (s *fakeOutboxRedis) evalLocked(script string, rest []string) any {
	if script != requeueScriptSource {
		return testutil.RESPError("ERR unexpected script")
	}
	if !strings.Contains(script, "local len = redis.call('LLEN', KEYS[5])") ||
		!strings.Contains(script, "return -3") ||
		!strings.Contains(script, "ARGV[9]") {
		return testutil.RESPError("ERR requeue script missing quota guard")
	}
	if len(rest) < 1 {
		return testutil.RESPError("ERR missing numkeys")
	}
	numKeys, err := strconv.Atoi(rest[0])
	if err != nil || numKeys != 7 || len(rest) != 1+numKeys+9 {
		return testutil.RESPError("ERR requeue script expects 7 keys and 9 args")
	}
	keys := rest[1 : 1+numKeys]
	argv := rest[1+numKeys:]
	streamKey, dedupKey, seqKey := keys[0], keys[1], keys[2]
	effectKey, listKey, activeKey, epochKey := keys[3], keys[4], keys[5], keys[6]
	streamID, dedup, shard, raw := argv[0], argv[1], argv[2], argv[3]
	epoch := argv[6]
	maxLen, _ := strconv.ParseInt(argv[8], 10, 64)

	if _, ok := s.streams[streamKey][streamID]; !ok {
		return int64(0)
	}
	water := int64(-1)
	if rawWater, ok := s.kv[epochKey]; ok {
		water, _ = strconv.ParseInt(rawWater, 10, 64)
	}
	epochValue, _ := strconv.ParseInt(epoch, 10, 64)
	if epochValue < water {
		return int64(-2)
	}
	if epochValue > water {
		s.kv[epochKey] = epoch
	}

	queue := s.lists[listKey]
	if maxLen > 0 && int64(len(queue)) >= maxLen {
		return int64(-3)
	}
	seq := s.incrLocked(seqKey)
	queue = append(queue, fmt.Sprintf("%d|%s", seq, dedup))
	s.lists[listKey] = queue
	s.hashes[effectKey] = map[string]string{
		"j":           raw,
		"shard":       shard,
		"seq":         strconv.FormatInt(seq, 10),
		"attempts":    "0",
		"epoch":       epoch,
		"enqueued_at": argv[7],
	}
	if len(queue) == 1 {
		if s.zsets[activeKey] == nil {
			s.zsets[activeKey] = make(map[string]float64)
		}
		s.zsets[activeKey][shard] = float64(seq)
	}
	s.kv[dedupKey] = "1"
	delete(s.streams[streamKey], streamID)
	return int64(1)
}

func (s *fakeOutboxRedis) incrLocked(key string) int64 {
	value, _ := strconv.ParseInt(s.kv[key], 10, 64)
	value++
	s.kv[key] = strconv.FormatInt(value, 10)
	return value
}

func parseFakeOutboxID(id string) (uint64, uint64, bool) {
	msPart, seqPart, ok := strings.Cut(id, "-")
	if !ok {
		return 0, 0, false
	}
	ms, err := strconv.ParseUint(msPart, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	seq, err := strconv.ParseUint(seqPart, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	return ms, seq, true
}

func compareFakeOutboxID(am, as, bm, bs uint64) int {
	if am < bm {
		return -1
	}
	if am > bm {
		return 1
	}
	if as < bs {
		return -1
	}
	if as > bs {
		return 1
	}
	return 0
}

func newFakeOutbox(t *testing.T, cfg Config) (*Outbox, *fakeOutboxRedis, *redis.Client) {
	t.Helper()
	state := newFakeOutboxRedis()
	srv := testutil.StartRESPServer(t, state.handle)
	client := redis.NewClient(&redis.Options{Addr: srv.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cfg.Account = identity.AccountRef{Tenant: "t", Platform: "p", Account: "acct-889"}
	if cfg.Send == nil {
		cfg.Send = func(context.Context, effect.Effect) error { return nil }
	}
	if cfg.InstanceID == "" {
		cfg.InstanceID = "test-889"
	}
	if cfg.ShardQueueSize == 0 {
		cfg.ShardQueueSize = 1
	}
	cfg.Client = client
	o, err := Open(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	o.SetEpoch(1)
	t.Cleanup(func() { _ = o.Close(context.Background()) })
	return o, state, client
}

func idOnlyEffect(account identity.AccountRef, shard, id string) effect.Effect {
	return effect.Effect{
		ID:       id,
		ShardKey: effect.MakeShardKey(account, shard),
		Action:   effect.ActionSend,
		Chat:     event.Chat{ID: shard},
		Message:  effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: id}}},
	}
}

func TestRequeueAcceptsEffectIDOnlyAndEnforcesShardQueueSize889(t *testing.T) {
	ctx := context.Background()
	o, state, _ := newFakeOutbox(t, Config{ShardQueueSize: 1})
	account := o.cfg.Account
	e1 := idOnlyEffect(account, "chat-a", "id-only-1")
	raw1, err := jsonx.Marshal(e1)
	if err != nil {
		t.Fatalf("Marshal e1: %v", err)
	}
	const dlq1 = "100-0"
	state.seedDLQ(o.prefix+"dlq", dlq1, map[string]any{
		"dedup": e1.ID,
		"shard": e1.ShardKey,
		"json":  string(raw1),
		"error": "boom",
	})

	got, err := o.Requeue(ctx, dlq1)
	if err != nil {
		t.Fatalf("Requeue ID-only effect = %v, want success", err)
	}
	if got.ID != e1.ID || got.DedupKey != "" || got.ShardKey != e1.ShardKey {
		t.Fatalf("Requeue returned effect = %+v, want original ID-only effect", got)
	}
	if state.hasStreamEntry(o.prefix+"dlq", dlq1) {
		t.Fatal("DLQ entry still present after successful Requeue")
	}
	entries := state.listEntries(o.listKey(e1.ShardKey))
	if len(entries) != 1 || entries[0] != "1|"+e1.ID {
		t.Fatalf("queue entries = %v, want [1|%s]", entries, e1.ID)
	}
	if gotDedup := state.value(o.prefix + "dedup:" + e1.ID); gotDedup != "1" {
		t.Fatalf("dedup marker = %q, want 1", gotDedup)
	}
	if fields := state.hashFields(o.prefix + "e:" + e1.ID); fields["j"] != string(raw1) || fields["shard"] != e1.ShardKey || fields["attempts"] != "0" {
		t.Fatalf("requeued effect hash = %v", fields)
	}
	if score, ok := state.zscore(o.prefix+"active", e1.ShardKey); !ok || score != 1 {
		t.Fatalf("active zset score = %v/%v, want 1/true", score, ok)
	}

	// 同一 shard 仍有 1 条队列记录（ShardQueueSize=1）：Requeue 必须与 Enqueue
	// 一样返回 ErrBackpressure，且不得弹出 DLQ 或写入任何状态。
	e2 := idOnlyEffect(account, "chat-a", "id-only-2")
	raw2, _ := jsonx.Marshal(e2)
	const dlq2 = "101-0"
	state.seedDLQ(o.prefix+"dlq", dlq2, map[string]any{
		"dedup": e2.ID,
		"shard": e2.ShardKey,
		"json":  string(raw2),
	})
	if _, err := o.Requeue(ctx, dlq2); !errors.Is(err, effect.ErrBackpressure) {
		t.Fatalf("Requeue over ShardQueueSize = %v, want ErrBackpressure", err)
	}
	if !state.hasStreamEntry(o.prefix+"dlq", dlq2) {
		t.Fatal("rejected Requeue deleted DLQ entry")
	}
	if entries := state.listEntries(o.listKey(e1.ShardKey)); len(entries) != 1 {
		t.Fatalf("queue length after rejected Requeue = %d, want 1", len(entries))
	}
	if seq := state.value(o.prefix + "seq"); seq != "1" {
		t.Fatalf("seq after rejected Requeue = %q, want 1", seq)
	}
	if _, exists := state.hashFields(o.prefix + "e:" + e2.ID)["j"]; exists {
		t.Fatal("rejected Requeue wrote effect hash")
	}
	if dedup := state.value(o.prefix + "dedup:" + e2.ID); dedup != "" {
		t.Fatalf("rejected Requeue wrote dedup marker %q", dedup)
	}

	// 配额按 shard 独立计算：其他 shard 未满时应允许重入队。
	e3 := idOnlyEffect(account, "chat-b", "id-only-3")
	raw3, _ := jsonx.Marshal(e3)
	const dlq3 = "102-0"
	state.seedDLQ(o.prefix+"dlq", dlq3, map[string]any{
		"dedup": e3.ID,
		"shard": e3.ShardKey,
		"json":  string(raw3),
	})
	if _, err := o.Requeue(ctx, dlq3); err != nil {
		t.Fatalf("Requeue to other shard = %v, want success", err)
	}
	if entries := state.listEntries(o.listKey(e3.ShardKey)); len(entries) != 1 || entries[0] != "2|"+e3.ID {
		t.Fatalf("other shard queue = %v, want [2|%s]", entries, e3.ID)
	}
}

func TestRequeueRejectsMismatchedDedupAndKeepsDLQ889(t *testing.T) {
	ctx := context.Background()
	o, state, _ := newFakeOutbox(t, Config{ShardQueueSize: 2})
	account := o.cfg.Account
	cases := []struct {
		name   string
		id     string
		effect effect.Effect
		dedup  string
		shard  string
	}{
		{
			name: "dedup-field-mismatch",
			id:   "200-0",
			effect: effect.Effect{
				ID:       "effect-id-a",
				DedupKey: "effect:other",
				ShardKey: effect.MakeShardKey(account, "c"),
				Action:   effect.ActionSend,
			},
			dedup: "effect:queue-key",
			shard: effect.MakeShardKey(account, "c"),
		},
		{
			name: "id-fallback-mismatch",
			id:   "201-0",
			effect: effect.Effect{
				ID:       "effect-id-b",
				ShardKey: effect.MakeShardKey(account, "c"),
				Action:   effect.ActionSend,
			},
			dedup: "different-dedup",
			shard: effect.MakeShardKey(account, "c"),
		},
	}
	for _, tc := range cases {
		raw, err := jsonx.Marshal(tc.effect)
		if err != nil {
			t.Fatalf("Marshal %s: %v", tc.name, err)
		}
		state.seedDLQ(o.prefix+"dlq", tc.id, map[string]any{
			"dedup": tc.dedup,
			"shard": tc.shard,
			"json":  string(raw),
		})
		if _, err := o.Requeue(ctx, tc.id); err == nil || !strings.Contains(err.Error(), "incomplete or corrupt") {
			t.Fatalf("%s Requeue = %v, want incomplete or corrupt error", tc.name, err)
		}
		if !state.hasStreamEntry(o.prefix+"dlq", tc.id) {
			t.Fatalf("%s rejected Requeue deleted DLQ entry", tc.name)
		}
	}
}

// TestRequeueEffectIDFallbackAndQuotaService889 是 #889 的真实 Redis 服务测试：
// 未设置 REDIS_URL 时显式跳过，由 CI Redis service 执行。
func TestRequeueEffectIDFallbackAndQuotaService889(t *testing.T) {
	if os.Getenv("REDIS_URL") == "" {
		t.Skip("REDIS_URL not set; skipping #889 Redis outbox Requeue service test (env-gated)")
	}
	ctx := context.Background()
	o, client := testOutbox(t, Config{ShardQueueSize: 1})
	o.SetEpoch(1)
	account := o.cfg.Account

	seed := func(shard, id string) (string, effect.Effect) {
		t.Helper()
		e := idOnlyEffect(account, shard, id)
		raw, err := jsonx.Marshal(e)
		if err != nil {
			t.Fatalf("Marshal %s: %v", id, err)
		}
		streamID, err := client.XAdd(ctx, &redis.XAddArgs{
			Stream: o.prefix + "dlq",
			Values: map[string]any{
				"dedup":    e.ID,
				"shard":    e.ShardKey,
				"json":     string(raw),
				"error":    "boom",
				"attempts": 1,
				"dead_at":  time.Now().UnixMilli(),
			},
		}).Result()
		if err != nil {
			t.Fatalf("seed DLQ %s: %v", id, err)
		}
		return streamID, e
	}

	streamID, e1 := seed("chat-a", "service-id-only-1")
	got, err := o.Requeue(ctx, streamID)
	if err != nil {
		t.Fatalf("Requeue ID-only effect = %v", err)
	}
	if got.ID != e1.ID || got.DedupKey != "" {
		t.Fatalf("Requeue returned = %+v, want ID-only effect", got)
	}
	if n, err := client.LLen(ctx, o.listKey(e1.ShardKey)).Result(); err != nil || n != 1 {
		t.Fatalf("list length after Requeue = %d/%v, want 1", n, err)
	}
	if n, err := client.Exists(ctx, o.prefix+"e:"+e1.ID).Result(); err != nil || n != 1 {
		t.Fatalf("effect hash exists = %d/%v, want 1", n, err)
	}
	if n, err := client.XLen(ctx, o.prefix+"dlq").Result(); err != nil || n != 0 {
		t.Fatalf("DLQ length after Requeue = %d/%v, want 0", n, err)
	}

	blockedID, e2 := seed("chat-a", "service-id-only-2")
	if _, err := o.Requeue(ctx, blockedID); !errors.Is(err, effect.ErrBackpressure) {
		t.Fatalf("Requeue over ShardQueueSize = %v, want ErrBackpressure", err)
	}
	if n, err := client.XLen(ctx, o.prefix+"dlq").Result(); err != nil || n != 1 {
		t.Fatalf("DLQ length after rejected Requeue = %d/%v, want 1", n, err)
	}
	if n, err := client.LLen(ctx, o.listKey(e2.ShardKey)).Result(); err != nil || n != 1 {
		t.Fatalf("list length after rejected Requeue = %d/%v, want 1", n, err)
	}
	if seq, err := client.Get(ctx, o.prefix+"seq").Result(); err != nil || seq != "1" {
		t.Fatalf("seq after rejected Requeue = %q/%v, want 1", seq, err)
	}
	if n, err := client.Exists(ctx, o.prefix+"e:"+e2.ID).Result(); err != nil || n != 0 {
		t.Fatalf("rejected Requeue wrote effect hash exists=%d/%v", n, err)
	}

	otherID, e3 := seed("chat-b", "service-id-only-3")
	if _, err := o.Requeue(ctx, otherID); err != nil {
		t.Fatalf("Requeue to other shard = %v", err)
	}
	if n, err := client.LLen(ctx, o.listKey(e3.ShardKey)).Result(); err != nil || n != 1 {
		t.Fatalf("other shard list length = %d/%v, want 1", n, err)
	}
}
