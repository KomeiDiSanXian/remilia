package redisstream

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// fakeStreamRedis 是 #889 的确定性 RESP 假服务端：实现 Append/Commit/PendingCount
// 所需的命令与脚本语义，墙钟由测试控制，用于在无 Redis daemon 时回归
// maxlen/审计窗口裁剪与恢复行为。
type fakeStreamRedis struct {
	mu      sync.Mutex
	nowMs   int64
	kv      map[string]string
	hashes  map[string]map[string]string
	zsets   map[string]map[string]float64
	streams map[string][]fakeStreamEntry
	lastIDs map[string][2]int64
}

type fakeStreamEntry struct {
	id     string
	fields map[string]string
}

func newFakeStreamRedis(nowMs int64) *fakeStreamRedis {
	return &fakeStreamRedis{
		nowMs:   nowMs,
		kv:      make(map[string]string),
		hashes:  make(map[string]map[string]string),
		zsets:   make(map[string]map[string]float64),
		streams: make(map[string][]fakeStreamEntry),
		lastIDs: make(map[string][2]int64),
	}
}

func (s *fakeStreamRedis) advance(d time.Duration) {
	s.mu.Lock()
	s.nowMs += d.Milliseconds()
	s.mu.Unlock()
}

func (s *fakeStreamRedis) streamLen(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.streams[key])
}

func (s *fakeStreamRedis) streamReceipts(key string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.streams[key]))
	for _, entry := range s.streams[key] {
		out = append(out, entry.fields["receipt"])
	}
	return out
}

func (s *fakeStreamRedis) value(key string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.kv[key]
}

func (s *fakeStreamRedis) handle(args []string) any {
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
	case "SET":
		if len(args) < 3 {
			return testutil.RESPError("ERR wrong number of arguments for 'set'")
		}
		s.kv[args[1]] = args[2]
		return testutil.RESPSimple("OK")
	case "HGET":
		if len(args) < 3 {
			return testutil.RESPError("ERR wrong number of arguments for 'hget'")
		}
		raw, ok := s.hashes[args[1]][args[2]]
		if !ok {
			return nil
		}
		return raw
	case "HSET":
		if len(args) < 4 || (len(args)-2)%2 != 0 {
			return testutil.RESPError("ERR wrong number of arguments for 'hset'")
		}
		h := s.hashes[args[1]]
		if h == nil {
			h = make(map[string]string)
			s.hashes[args[1]] = h
		}
		for i := 2; i+1 < len(args); i += 2 {
			h[args[i]] = args[i+1]
		}
		return int64(1)
	case "DEL":
		var removed int64
		for _, key := range args[1:] {
			if _, ok := s.kv[key]; ok {
				delete(s.kv, key)
				removed++
			}
			if _, ok := s.hashes[key]; ok {
				delete(s.hashes, key)
				removed++
			}
			if _, ok := s.zsets[key]; ok {
				delete(s.zsets, key)
				removed++
			}
			if _, ok := s.streams[key]; ok {
				delete(s.streams, key)
				removed++
			}
		}
		return removed
	case "EXISTS":
		var count int64
		for _, key := range args[1:] {
			if _, ok := s.kv[key]; ok {
				count++
				continue
			}
			if _, ok := s.hashes[key]; ok {
				count++
				continue
			}
			if _, ok := s.zsets[key]; ok {
				count++
				continue
			}
			if _, ok := s.streams[key]; ok {
				count++
			}
		}
		return count
	case "EVAL":
		if len(args) < 3 {
			return testutil.RESPError("ERR wrong number of arguments for 'eval'")
		}
		return s.evalLocked(args[1], args[2:])
	case "EVALSHA":
		if len(args) < 3 {
			return testutil.RESPError("ERR wrong number of arguments for 'evalsha'")
		}
		for _, candidate := range []string{appendScript, commitScript, pendingCountScript} {
			sum := sha1.Sum([]byte(candidate))
			if hex.EncodeToString(sum[:]) == args[1] {
				return s.evalLocked(candidate, args[2:])
			}
		}
		return testutil.RESPError("NOSCRIPT No matching script. Please use EVAL.")
	default:
		return testutil.RESPError("ERR unknown command '" + cmd + "'")
	}
}

func (s *fakeStreamRedis) evalLocked(script string, rest []string) any {
	if len(rest) < 1 {
		return testutil.RESPError("ERR missing numkeys")
	}
	numKeys, err := strconv.Atoi(rest[0])
	if err != nil || numKeys < 0 || len(rest) < 1+numKeys {
		return testutil.RESPError("ERR invalid numkeys")
	}
	keys := rest[1 : 1+numKeys]
	argv := rest[1+numKeys:]
	switch script {
	case appendScript:
		return s.evalAppendLocked(keys, argv)
	case commitScript:
		return s.evalCommitLocked(keys, argv)
	case pendingCountScript:
		return s.evalPendingCountLocked(keys)
	default:
		return testutil.RESPError("ERR unknown script")
	}
}

func (s *fakeStreamRedis) evalAppendLocked(keys, argv []string) any {
	if len(keys) < 7 || len(argv) < 5 {
		return testutil.RESPError("ERR append script expects 7 keys and 5 args")
	}
	dedupKey, seqKey, streamKey := keys[0], keys[1], keys[2]
	ridxKey, pendingKey, commitKey := keys[3], keys[4], keys[5]
	payload, receipt := argv[1], argv[2]
	maxLen, _ := strconv.ParseInt(argv[3], 10, 64)
	window, _ := strconv.ParseInt(argv[4], 10, 64)

	if existing, ok := s.kv[dedupKey]; ok {
		id, seq, ok := splitFakeValue(existing)
		if ok {
			return testutil.RESPArray{int64(1), seq, id}
		}
	}
	if pending, ok := s.hashes[ridxKey][receipt]; ok {
		id, seq, ok := splitFakeValue(pending)
		if ok {
			s.kv[dedupKey] = pending
			return testutil.RESPArray{int64(1), seq, id}
		}
	}
	if _, ok := s.kv[pendingKey]; !ok {
		s.kv[pendingKey] = strconv.FormatInt(s.pendingCountLocked(commitKey, streamKey, keys[6]), 10)
	}
	s.trimCommittedExpiredLocked(streamKey, commitKey, window)
	if maxLen > 0 && int64(len(s.streams[streamKey])) >= maxLen {
		return testutil.RESPArray{int64(2), int64(0), ""}
	}
	seq := s.incrLocked(seqKey)
	id := s.nextStreamIDLocked(streamKey)
	s.streams[streamKey] = append(s.streams[streamKey], fakeStreamEntry{
		id: id,
		fields: map[string]string{
			"receipt": receipt,
			"seq":     strconv.FormatInt(seq, 10),
			"payload": payload,
		},
	})
	value := id + "|" + strconv.FormatInt(seq, 10)
	s.kv[dedupKey] = value
	if s.hashes[ridxKey] == nil {
		s.hashes[ridxKey] = make(map[string]string)
	}
	s.hashes[ridxKey][receipt] = value
	s.incrLocked(pendingKey)
	return testutil.RESPArray{int64(0), seq, id}
}

func (s *fakeStreamRedis) evalCommitLocked(keys, argv []string) any {
	if len(keys) < 5 || len(argv) < 3 {
		return testutil.RESPError("ERR commit script expects 5 keys and 3 args")
	}
	commitKey, doneKey, streamKey := keys[0], keys[1], keys[2]
	ridxKey, pendingKey := keys[3], keys[4]
	id, receipt := argv[0], argv[1]
	window, _ := strconv.ParseInt(argv[2], 10, 64)
	current := s.kv[commitKey]
	if current == "" {
		current = "0-0"
	}
	if fakeIDLe(id, current) {
		s.zremLocked(doneKey, id)
		s.hdelLocked(ridxKey, receipt)
		s.trimCommittedExpiredLocked(streamKey, commitKey, window)
		return int64(0)
	}
	if _, ok := s.zsets[doneKey][id]; ok {
		s.hdelLocked(ridxKey, receipt)
		s.trimCommittedExpiredLocked(streamKey, commitKey, window)
		return int64(0)
	}
	if pending, err := strconv.ParseInt(s.kv[pendingKey], 10, 64); err == nil && pending > 0 {
		s.kv[pendingKey] = strconv.FormatInt(pending-1, 10)
	}
	s.zaddLocked(doneKey, id)
	for {
		nextID, ok := s.nextStreamIDAfterLocked(streamKey, current)
		if !ok {
			break
		}
		if _, done := s.zsets[doneKey][nextID]; !done {
			break
		}
		current = nextID
		s.zremLocked(doneKey, nextID)
	}
	s.kv[commitKey] = current
	s.hdelLocked(ridxKey, receipt)
	s.trimCommittedExpiredLocked(streamKey, commitKey, window)
	return int64(1)
}

func (s *fakeStreamRedis) evalPendingCountLocked(keys []string) any {
	if len(keys) < 4 {
		return testutil.RESPError("ERR pending count script expects 4 keys")
	}
	if raw, ok := s.kv[keys[0]]; ok {
		value, _ := strconv.ParseInt(raw, 10, 64)
		return value
	}
	count := s.pendingCountLocked(keys[1], keys[2], keys[3])
	s.kv[keys[0]] = strconv.FormatInt(count, 10)
	return count
}

func (s *fakeStreamRedis) pendingCountLocked(commitKey, streamKey, doneKey string) int64 {
	current := s.kv[commitKey]
	if current == "" {
		current = "0-0"
	}
	var count int64
	for _, entry := range s.streams[streamKey] {
		if fakeIDLe(entry.id, current) {
			continue
		}
		if _, done := s.zsets[doneKey][entry.id]; done {
			continue
		}
		count++
	}
	return count
}

func (s *fakeStreamRedis) trimCommittedExpiredLocked(streamKey, commitKey string, window int64) {
	current := s.kv[commitKey]
	if current == "" {
		current = "0-0"
	}
	cms, cseq, ok := parseFakeID(current)
	if !ok {
		return
	}
	var minMs, minSeq int64
	if window > 0 {
		cut := max(s.nowMs-window, 0)
		if cut <= cms {
			minMs, minSeq = cut, 0
		} else {
			minMs, minSeq = cms, cseq+1
		}
	} else {
		minMs, minSeq = cms, cseq+1
	}
	entries := s.streams[streamKey]
	kept := entries[:0]
	for _, entry := range entries {
		ems, eseq, ok := parseFakeID(entry.id)
		if ok && fakeIDLess(ems, eseq, minMs, minSeq) {
			continue
		}
		kept = append(kept, entry)
	}
	s.streams[streamKey] = kept
}

func (s *fakeStreamRedis) incrLocked(key string) int64 {
	value, _ := strconv.ParseInt(s.kv[key], 10, 64)
	value++
	s.kv[key] = strconv.FormatInt(value, 10)
	return value
}

func (s *fakeStreamRedis) nextStreamIDLocked(streamKey string) string {
	ms := s.nowMs
	seq := int64(0)
	if last, ok := s.lastIDs[streamKey]; ok {
		if ms < last[0] {
			ms = last[0]
		}
		if ms == last[0] {
			seq = last[1] + 1
		}
	}
	if entries := s.streams[streamKey]; len(entries) > 0 {
		if ems, eseq, ok := parseFakeID(entries[len(entries)-1].id); ok {
			if ms < ems {
				ms = ems
			}
			if ms == ems && seq <= eseq {
				seq = eseq + 1
			}
		}
	}
	s.lastIDs[streamKey] = [2]int64{ms, seq}
	return fmt.Sprintf("%d-%d", ms, seq)
}

func (s *fakeStreamRedis) nextStreamIDAfterLocked(streamKey, current string) (string, bool) {
	for _, entry := range s.streams[streamKey] {
		if !fakeIDLe(entry.id, current) {
			return entry.id, true
		}
	}
	return "", false
}

func (s *fakeStreamRedis) hdelLocked(key, field string) {
	if h := s.hashes[key]; h != nil {
		delete(h, field)
	}
}

func (s *fakeStreamRedis) zaddLocked(key, member string) {
	if s.zsets[key] == nil {
		s.zsets[key] = make(map[string]float64)
	}
	s.zsets[key][member] = 0
}

func (s *fakeStreamRedis) zremLocked(key, member string) {
	if z := s.zsets[key]; z != nil {
		delete(z, member)
	}
}

func splitFakeValue(raw string) (string, int64, bool) {
	idx := strings.LastIndexByte(raw, '|')
	if idx <= 0 || idx == len(raw)-1 {
		return "", 0, false
	}
	seq, err := strconv.ParseInt(raw[idx+1:], 10, 64)
	if err != nil {
		return "", 0, false
	}
	return raw[:idx], seq, true
}

func parseFakeID(id string) (int64, int64, bool) {
	msPart, seqPart, ok := strings.Cut(id, "-")
	if !ok {
		return 0, 0, false
	}
	ms, err := strconv.ParseInt(msPart, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	seq, err := strconv.ParseInt(seqPart, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	return ms, seq, true
}

func fakeIDLess(am, as, bm, bs int64) bool {
	if am == bm {
		return as < bs
	}
	return am < bm
}

func fakeIDLe(a, b string) bool {
	am, as, ok := parseFakeID(a)
	if !ok {
		return false
	}
	bm, bs, ok := parseFakeID(b)
	if !ok {
		return false
	}
	if am == bm {
		return as <= bs
	}
	return am < bm
}

func newFakeStreamSpool(t *testing.T, cfg Config) (*Spool, *fakeStreamRedis, *redis.Client) {
	t.Helper()
	state := newFakeStreamRedis(1_700_000_000_000)
	srv := testutil.StartRESPServer(t, state.handle)
	client := redis.NewClient(&redis.Options{Addr: srv.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cfg.Account = identity.AccountRef{Tenant: "t", Platform: "p", Account: "acct-889"}
	if cfg.DedupTTL == 0 {
		cfg.DedupTTL = time.Hour
	}
	cfg.Client = client
	sp, err := Open(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = sp.Close() })
	return sp, state, client
}

func TestRedisStreamScriptsWallClockTrimContract889(t *testing.T) {
	requireContains := func(name, script string, needles ...string) {
		t.Helper()
		for _, needle := range needles {
			if !strings.Contains(script, needle) {
				t.Fatalf("%s missing required Lua contract fragment %q", name, needle)
			}
		}
	}
	requireContains("appendScript", appendScript,
		"redis.call('TIME')",
		"local cur = redis.call('GET', KEYS[6]) or '0-0'",
		"local cms, cseq = string.match(cur, '^(%d+)%-(%d+)$')",
		"if not cms then return end",
		"local cut = now - window",
		"if cut <= cms then\n      minid = string.format('%d-0', cut)\n    else\n      minid = string.format('%d-%d', cms, cseq + 1)\n    end",
		"redis.call('XTRIM', KEYS[3], 'MINID', minid)",
		"local maxlen = tonumber(ARGV[4]) or 0",
		"local window = tonumber(ARGV[5]) or 0",
		"\ntrim_committed_expired(window)\n",
	)
	trimAt := strings.Index(appendScript, "\ntrim_committed_expired(window)\n")
	quotaAt := strings.Index(appendScript, "return {2, 0, ''}")
	if trimAt < 0 || quotaAt < 0 || trimAt > quotaAt {
		t.Fatalf("appendScript must trim expired committed entries before quota rejection: trim=%d quota=%d", trimAt, quotaAt)
	}
	requireContains("commitScript", commitScript,
		"redis.call('TIME')",
		"local cut = now - window",
		"if cut <= cms then",
		"minid = string.format('%d-%d', cms, cseq + 1)",
		"\ntrim_committed_expired(current, window)\n",
	)
}

func TestRedisStreamAuditWindowRecoversFromMaxLenWithWallClock889(t *testing.T) {
	ctx := context.Background()
	sp, state, _ := newFakeStreamSpool(t, Config{
		MaxLen:      2,
		AuditWindow: time.Hour,
		DedupTTL:    time.Hour,
	})
	for _, receipt := range []string{"r1", "r2"} {
		if _, err := sp.Append(ctx, delivery(receipt)); err != nil {
			t.Fatalf("Append(%s): %v", receipt, err)
		}
	}
	if _, err := sp.Append(ctx, delivery("r3")); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("Append over MaxLen = %v, want ErrQuotaExceeded", err)
	}
	for _, receipt := range []string{"r1", "r2"} {
		if err := sp.Commit(ctx, transport.Receipt(receipt)); err != nil {
			t.Fatalf("Commit(%s): %v", receipt, err)
		}
	}
	if got := state.streamLen(sp.streamKey); got != 2 {
		t.Fatalf("stream length within audit window = %d, want 2", got)
	}
	if _, err := sp.Append(ctx, delivery("r3")); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("Append inside audit window = %v, want ErrQuotaExceeded", err)
	}

	// 墙钟越过审计窗口：即使没有新的 Commit 推进水位，Append 也必须先裁剪
	// 已过期且已提交的条目并恢复写入，而不是永久返回 ErrQuotaExceeded（#889）。
	state.advance(time.Hour + time.Millisecond)
	stored, err := sp.Append(ctx, delivery("r3"))
	if err != nil {
		t.Fatalf("Append after audit window = %v, want success after wall-clock trim", err)
	}
	if stored.Seq != 3 {
		t.Fatalf("Append after audit window seq = %d, want 3", stored.Seq)
	}
	if got := state.streamLen(sp.streamKey); got != 1 {
		t.Fatalf("stream length after recovery = %d, want 1 (only new entry)", got)
	}
	if got := state.streamReceipts(sp.streamKey); len(got) != 1 || got[0] != "r3" {
		t.Fatalf("stream receipts after recovery = %v, want [r3]", got)
	}
}

func TestRedisStreamCommitTrimsByWallClockAndNotWatermarkTime889(t *testing.T) {
	ctx := context.Background()
	sp, state, _ := newFakeStreamSpool(t, Config{
		MaxLen:      2,
		AuditWindow: time.Hour,
		DedupTTL:    time.Hour,
	})
	for _, receipt := range []string{"a", "b"} {
		if _, err := sp.Append(ctx, delivery(receipt)); err != nil {
			t.Fatalf("Append(%s): %v", receipt, err)
		}
	}
	// 两条记录都写入于 t0；墙钟推进 2h 后才提交。旧实现以“提交水位 ms - 窗口”
	// 计算裁剪阈值，永远保留 t0 的条目；墙钟语义必须在提交后裁剪已提交旧记录。
	state.advance(2 * time.Hour)
	if err := sp.Commit(ctx, "a"); err != nil {
		t.Fatalf("Commit(a): %v", err)
	}
	if got := state.streamLen(sp.streamKey); got != 1 {
		t.Fatalf("stream length after committing a = %d, want 1 (uncommitted b retained)", got)
	}
	if got := state.streamReceipts(sp.streamKey); len(got) != 1 || got[0] != "b" {
		t.Fatalf("stream receipts after committing a = %v, want [b]", got)
	}
	if err := sp.Commit(ctx, "b"); err != nil {
		t.Fatalf("Commit(b): %v", err)
	}
	if got := state.streamLen(sp.streamKey); got != 0 {
		t.Fatalf("stream length after committing b = %d, want 0 (wall-clock trimmed)", got)
	}
	if _, err := sp.Append(ctx, delivery("c")); err != nil {
		t.Fatalf("Append after wall-clock commit trim = %v", err)
	}
	if got := state.streamLen(sp.streamKey); got != 1 {
		t.Fatalf("stream length after append c = %d, want 1", got)
	}
}

func TestRedisStreamTrimNeverRemovesUncommittedEntries889(t *testing.T) {
	ctx := context.Background()
	sp, state, _ := newFakeStreamSpool(t, Config{
		MaxLen:      2,
		AuditWindow: time.Hour,
		DedupTTL:    time.Hour,
	})
	if _, err := sp.Append(ctx, delivery("uncommitted-a")); err != nil {
		t.Fatalf("Append a: %v", err)
	}
	state.advance(2 * time.Hour)
	if _, err := sp.Append(ctx, delivery("uncommitted-b")); err != nil {
		t.Fatalf("Append b after clock advance: %v", err)
	}
	if _, err := sp.Append(ctx, delivery("blocked")); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("Append c with two uncommitted entries = %v, want ErrQuotaExceeded", err)
	}
	got := state.streamReceipts(sp.streamKey)
	if len(got) != 2 || got[0] != "uncommitted-a" || got[1] != "uncommitted-b" {
		t.Fatalf("stream receipts = %v, want both uncommitted entries preserved", got)
	}
	if commit := state.value(sp.commitKey); commit != "" {
		t.Fatalf("commit watermark = %q, want empty (never advanced)", commit)
	}
}

// TestRedisStreamAuditWindowTrimRecoveryService889 是 #889 的真实 Redis 服务测试：
// 未设置 REDIS_URL 且在本地无 Redis 时显式跳过；CI service job 设置 REDIS_URL
// 后执行。
func TestRedisStreamAuditWindowTrimRecoveryService889(t *testing.T) {
	if os.Getenv("REDIS_URL") == "" {
		t.Skip("REDIS_URL not set; skipping #889 Redis Stream audit-window service test (env-gated)")
	}
	ctx := context.Background()

	t.Run("append-recovers-from-old-committed-entries", func(t *testing.T) {
		sp, client := testSpoolWith(t, Config{
			MaxLen:      2,
			AuditWindow: time.Hour,
			DedupTTL:    time.Hour,
		})
		serverNow, err := client.Time(ctx).Result()
		if err != nil {
			t.Fatalf("Time: %v", err)
		}
		oldMs := serverNow.Add(-2 * time.Hour).UnixMilli()
		id0 := fmt.Sprintf("%d-0", oldMs)
		id1 := fmt.Sprintf("%d-0", oldMs+1)
		if err := client.XAdd(ctx, &redis.XAddArgs{
			Stream: sp.streamKey,
			ID:     id0,
			Values: map[string]any{"receipt": "old-0", "seq": 1, "payload": "{}"},
		}).Err(); err != nil {
			t.Fatalf("seed XAdd old-0: %v", err)
		}
		if err := client.XAdd(ctx, &redis.XAddArgs{
			Stream: sp.streamKey,
			ID:     id1,
			Values: map[string]any{"receipt": "old-1", "seq": 2, "payload": "{}"},
		}).Err(); err != nil {
			t.Fatalf("seed XAdd old-1: %v", err)
		}
		if err := client.Set(ctx, sp.commitKey, id1, 0).Err(); err != nil {
			t.Fatalf("seed commit watermark: %v", err)
		}
		if err := client.Set(ctx, sp.pendingKey, 0, 0).Err(); err != nil {
			t.Fatalf("seed pending count: %v", err)
		}
		stored, err := sp.Append(ctx, delivery("new-after-window"))
		if err != nil {
			t.Fatalf("Append with full stream of expired committed entries = %v, want recovery", err)
		}
		if stored.Seq == 0 || stored.Pos == "" {
			t.Fatalf("Append returned empty position: %+v", stored)
		}
		xlen, err := client.XLen(ctx, sp.streamKey).Result()
		if err != nil || xlen != 1 {
			t.Fatalf("XLEN after recovery = %d/%v, want 1", xlen, err)
		}
	})

	t.Run("commit-trims-by-wall-clock", func(t *testing.T) {
		sp, client := testSpoolWith(t, Config{
			MaxLen:      4,
			AuditWindow: time.Hour,
			DedupTTL:    time.Hour,
		})
		serverNow, err := client.Time(ctx).Result()
		if err != nil {
			t.Fatalf("Time: %v", err)
		}
		oldMs := serverNow.Add(-2 * time.Hour).UnixMilli()
		ids := []string{fmt.Sprintf("%d-0", oldMs), fmt.Sprintf("%d-0", oldMs+1)}
		receipts := []string{"old-r0", "old-r1"}
		for i, id := range ids {
			value := fmt.Sprintf("%s|%d", id, i+1)
			if err := client.XAdd(ctx, &redis.XAddArgs{
				Stream: sp.streamKey,
				ID:     id,
				Values: map[string]any{
					"receipt": receipts[i],
					"seq":     i + 1,
					"payload": "{}",
				},
			}).Err(); err != nil {
				t.Fatalf("seed XAdd %s: %v", receipts[i], err)
			}
			if err := client.Set(ctx, sp.dedupKey+receipts[i], value, 0).Err(); err != nil {
				t.Fatalf("seed dedup %s: %v", receipts[i], err)
			}
			if err := client.HSet(ctx, sp.ridxKey, receipts[i], value).Err(); err != nil {
				t.Fatalf("seed ridx %s: %v", receipts[i], err)
			}
		}
		if err := client.Set(ctx, sp.seqKey, 2, 0).Err(); err != nil {
			t.Fatalf("seed seq: %v", err)
		}
		if err := client.Set(ctx, sp.pendingKey, 2, 0).Err(); err != nil {
			t.Fatalf("seed pending: %v", err)
		}
		for _, receipt := range receipts {
			if err := sp.Commit(ctx, transport.Receipt(receipt)); err != nil {
				t.Fatalf("Commit(%s): %v", receipt, err)
			}
		}
		xlen, err := client.XLen(ctx, sp.streamKey).Result()
		if err != nil || xlen != 0 {
			t.Fatalf("XLEN after wall-clock commit trim = %d/%v, want 0", xlen, err)
		}
	})
}

// TestRedisStreamAppendTrimWatermarkCapService889 是 #889 的真实 Redis 服务测试：
// 验证 appendScript 的 commit 水位上限（cut <= cms 分支与 cms-(cseq+1) fallback）
// 在真实 Lua/XTRIM 下不会裁剪墙钟已过期但仍未提交的条目，从而不会误删待处理记录。
// 未设置 REDIS_URL 时显式跳过，由 CI Redis service 执行。
func TestRedisStreamAppendTrimWatermarkCapService889(t *testing.T) {
	if os.Getenv("REDIS_URL") == "" {
		t.Skip("REDIS_URL not set; skipping #889 Redis Stream append watermark-cap service test (env-gated)")
	}
	ctx := context.Background()
	receiptsOf := func(msgs []redis.XMessage) []string {
		t.Helper()
		out := make([]string, 0, len(msgs))
		for _, msg := range msgs {
			out = append(out, fmt.Sprint(msg.Values["receipt"]))
		}
		return out
	}

	t.Run("empty-watermark-preserves-old-uncommitted", func(t *testing.T) {
		sp, client := testSpoolWith(t, Config{
			MaxLen:      4,
			AuditWindow: time.Hour,
			DedupTTL:    time.Hour,
		})
		serverNow, err := client.Time(ctx).Result()
		if err != nil {
			t.Fatalf("Time: %v", err)
		}
		oldMs := serverNow.Add(-3 * time.Hour).UnixMilli()
		id0 := fmt.Sprintf("%d-0", oldMs)
		id1 := fmt.Sprintf("%d-0", oldMs+1)
		for i, id := range []string{id0, id1} {
			if err := client.XAdd(ctx, &redis.XAddArgs{
				Stream: sp.streamKey,
				ID:     id,
				Values: map[string]any{
					"receipt": fmt.Sprintf("old-uncommitted-%d", i),
					"seq":     i + 1,
					"payload": "{}",
				},
			}).Err(); err != nil {
				t.Fatalf("seed old-uncommitted-%d: %v", i, err)
			}
		}
		if err := client.Set(ctx, sp.seqKey, 2, 0).Err(); err != nil {
			t.Fatalf("seed seq: %v", err)
		}
		if err := client.Set(ctx, sp.pendingKey, 2, 0).Err(); err != nil {
			t.Fatalf("seed pending: %v", err)
		}
		// commit 水位保持空（0-0）；墙钟已过的未提交记录必须全部保留。
		if stored, err := sp.Append(ctx, delivery("new-with-empty-watermark")); err != nil || stored.Seq != 3 {
			t.Fatalf("Append with empty watermark = (%+v, %v), want seq 3", stored, err)
		}
		msgs, err := client.XRange(ctx, sp.streamKey, "-", "+").Result()
		if err != nil {
			t.Fatalf("XRange: %v", err)
		}
		got := receiptsOf(msgs)
		want := []string{"old-uncommitted-0", "old-uncommitted-1", "new-with-empty-watermark"}
		if len(got) != len(want) {
			t.Fatalf("stream receipts = %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("stream receipts = %v, want %v", got, want)
			}
		}
		if exists, err := client.Exists(ctx, sp.commitKey).Result(); err != nil || exists != 0 {
			t.Fatalf("commit watermark exists=%d/%v, want absent", exists, err)
		}
	})

	t.Run("lower-watermark-preserves-old-uncommitted", func(t *testing.T) {
		sp, client := testSpoolWith(t, Config{
			MaxLen:      4,
			AuditWindow: time.Hour,
			DedupTTL:    time.Hour,
		})
		serverNow, err := client.Time(ctx).Result()
		if err != nil {
			t.Fatalf("Time: %v", err)
		}
		baseMs := serverNow.Add(-3 * time.Hour).UnixMilli()
		committedID := fmt.Sprintf("%d-0", baseMs)
		uncommittedIDs := []string{
			fmt.Sprintf("%d-0", baseMs+1000),
			fmt.Sprintf("%d-0", baseMs+2000),
		}
		if err := client.XAdd(ctx, &redis.XAddArgs{
			Stream: sp.streamKey,
			ID:     committedID,
			Values: map[string]any{"receipt": "old-committed", "seq": 1, "payload": "{}"},
		}).Err(); err != nil {
			t.Fatalf("seed old-committed: %v", err)
		}
		for i, id := range uncommittedIDs {
			if err := client.XAdd(ctx, &redis.XAddArgs{
				Stream: sp.streamKey,
				ID:     id,
				Values: map[string]any{
					"receipt": fmt.Sprintf("old-uncommitted-%d", i),
					"seq":     i + 2,
					"payload": "{}",
				},
			}).Err(); err != nil {
				t.Fatalf("seed old-uncommitted-%d: %v", i, err)
			}
		}
		if err := client.Set(ctx, sp.commitKey, committedID, 0).Err(); err != nil {
			t.Fatalf("seed commit watermark: %v", err)
		}
		if err := client.Set(ctx, sp.seqKey, 3, 0).Err(); err != nil {
			t.Fatalf("seed seq: %v", err)
		}
		if err := client.Set(ctx, sp.pendingKey, 2, 0).Err(); err != nil {
			t.Fatalf("seed pending: %v", err)
		}
		// commit 水位低于墙钟截止点且落后于未提交记录：只允许裁剪 <= 水位
		// 的已提交条目（old-committed），旧未提交条目必须保留。
		if stored, err := sp.Append(ctx, delivery("new-with-lower-watermark")); err != nil || stored.Seq != 4 {
			t.Fatalf("Append with lower watermark = (%+v, %v), want seq 4", stored, err)
		}
		msgs, err := client.XRange(ctx, sp.streamKey, "-", "+").Result()
		if err != nil {
			t.Fatalf("XRange: %v", err)
		}
		got := receiptsOf(msgs)
		want := []string{"old-uncommitted-0", "old-uncommitted-1", "new-with-lower-watermark"}
		if len(got) != len(want) {
			t.Fatalf("stream receipts = %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("stream receipts = %v, want %v", got, want)
			}
		}
		if gotCommit, err := client.Get(ctx, sp.commitKey).Result(); err != nil || gotCommit != committedID {
			t.Fatalf("commit watermark after Append = %q/%v, want unchanged %q", gotCommit, err, committedID)
		}
	})
}
