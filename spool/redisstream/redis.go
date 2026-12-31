// Package redisstream 实现基于 Redis Streams 的远程 spool。
//
// 语义见 docs/notes/35 §6.1：自定义 XRANGE 游标、连续 commit 水位 +
// done ZSET 支持乱序提交、Lua 原子 dedup+seq+XADD。审计窗口按 Redis 服务端
// 墙钟裁剪已提交条目（不超过 commit 水位，未提交条目不会被裁剪），Append
// 在配额判断前先裁剪过期提交记录以恢复满配额后的写入（#889）。
package redisstream

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	deliverywire "github.com/KomeiDiSanXian/remilia/v2/delivery"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
)

var (
	// ErrNotFound 表示 receipt 不存在或已超出保留窗口。
	ErrNotFound = errors.New("redisstream: receipt not found")
	// ErrEmptyReceipt 表示 delivery 没有幂等键。
	ErrEmptyReceipt = errors.New("redisstream: empty receipt")
	// ErrQuotaExceeded 表示 Stream 已达到配置的最大长度，追加被背压拒绝（#272）。
	ErrQuotaExceeded = redisQuotaError{}
)

type redisQuotaError struct{}

func (redisQuotaError) Error() string        { return "redisstream: quota exceeded" }
func (redisQuotaError) QuotaExceeded() bool  { return true }
func (redisQuotaError) Is(target error) bool { return target == spool.ErrQuotaExceeded }

// appendScript 原子完成 receipt 去重、Seq 分配、XADD 与持久 receipt 索引写入。
//
// #272：dedup:<receipt> 带 TTL，只承担 24h 发送去重；未提交记录另由持久 hash
// ridx:<receipt> 索引，dedup 过期后仍可 Commit，也不会重复 XADD。
const appendScript = `
local function trim_committed_expired(window)
  local cur = redis.call('GET', KEYS[6]) or '0-0'
  local cms, cseq = string.match(cur, '^(%d+)%-(%d+)$')
  if not cms then return end
  cms = tonumber(cms)
  cseq = tonumber(cseq)
  local minid
  if window > 0 then
    local t = redis.call('TIME')
    local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
    local cut = now - window
    if cut < 0 then cut = 0 end
    if cut <= cms then
      minid = string.format('%d-0', cut)
    else
      minid = string.format('%d-%d', cms, cseq + 1)
    end
  else
    minid = string.format('%d-%d', cms, cseq + 1)
  end
  redis.call('XTRIM', KEYS[3], 'MINID', minid)
end
local existing = redis.call('GET', KEYS[1])
if existing then
  local id, seq = string.match(existing, '^(.*)|(%d+)$')
  return {1, tonumber(seq), id}
end
local pending = redis.call('HGET', KEYS[4], ARGV[3])
if pending then
  local pid, pseq = string.match(pending, '^(.*)|(%d+)$')
  redis.call('SET', KEYS[1], pending, 'PX', ARGV[1])
  return {1, tonumber(pseq), pid}
end
local maxlen = tonumber(ARGV[4]) or 0
local window = tonumber(ARGV[5]) or 0
-- #889：配额判断前按 Redis 服务端墙钟裁剪已提交且超出审计窗口的记录；
-- 裁剪阈值不超过 commit 水位，未提交记录永不被配额裁剪。
trim_committed_expired(window)
if maxlen > 0 and redis.call('XLEN', KEYS[3]) >= maxlen then
  return {2, 0, ''}
end
if redis.call('EXISTS', KEYS[5]) == 0 then
  -- 兼容旧版本/外部预置的 Stream：从共享状态推导权威 pending（#636）。
  local cur = redis.call('GET', KEYS[6]) or '0-0'
  local count = 0
  local start = '(' .. cur
  while true do
    local entries = redis.call('XRANGE', KEYS[3], start, '+', 'COUNT', 500)
    if #entries == 0 then break end
    for _, entry in ipairs(entries) do
      if not redis.call('ZSCORE', KEYS[7], entry[1]) then count = count + 1 end
      start = '(' .. entry[1]
    end
    if #entries < 500 then break end
  end
  redis.call('SET', KEYS[5], count)
end
local seq = redis.call('INCR', KEYS[2])
local ok, id = pcall(redis.call, 'XADD', KEYS[3], '*', 'receipt', ARGV[3], 'seq', seq, 'payload', ARGV[2])
if not ok then
  redis.call('DECR', KEYS[2])
  return redis.error_reply('xadd failed: ' .. tostring(id))
end
local setok = pcall(redis.call, 'SET', KEYS[1], id .. '|' .. seq, 'PX', ARGV[1])
if not setok then
  redis.call('XDEL', KEYS[3], id)
  redis.call('DECR', KEYS[2])
  return redis.error_reply('dedup set failed')
end
local hidok = pcall(redis.call, 'HSET', KEYS[4], ARGV[3], id .. '|' .. seq)
if not hidok then
  redis.call('DEL', KEYS[1])
  redis.call('XDEL', KEYS[3], id)
  redis.call('DECR', KEYS[2])
  return redis.error_reply('receipt index set failed')
end
redis.call('INCR', KEYS[5])
return {0, seq, id}
`

// commitScript 推进连续水位、清理 done/ridx，并裁剪已提交且超出审计窗口的条目。
//
// #272/#889：trim 阈值按 Redis 服务端墙钟计算且永远不大于 commit 水位，
// 未提交记录不会被裁剪；wall clock 越过审计窗口后即使 commit 水位停滞也能
// 在下一次 Append/Commit 释放配额。ARGV[3] <= 0 表示立即裁剪已提交记录。
const commitScript = `
local function parse_id(id)
  local ms, seq = string.match(id, '^(%d+)%-(%d+)$')
  return tonumber(ms), tonumber(seq)
end
local function id_le(a, b)
  local am, as = parse_id(a)
  local bm, bs = parse_id(b)
  if am == bm then return as <= bs end
  return am < bm
end
local function trim_committed_expired(current, window)
  local cms, cseq = parse_id(current)
  if not cms then return end
  local minid
  if window > 0 then
    local t = redis.call('TIME')
    local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
    local cut = now - window
    if cut < 0 then cut = 0 end
    if cut <= cms then
      minid = string.format('%d-0', cut)
    else
      minid = string.format('%d-%d', cms, cseq + 1)
    end
  else
    minid = string.format('%d-%d', cms, cseq + 1)
  end
  redis.call('XTRIM', KEYS[3], 'MINID', minid)
end
local current = redis.call('GET', KEYS[1]) or '0-0'
local id = ARGV[1]
local window = tonumber(ARGV[3]) or 0
if id_le(id, current) then
  redis.call('ZREM', KEYS[2], id)
  redis.call('HDEL', KEYS[4], ARGV[2])
  trim_committed_expired(current, window)
  return 0
end
if redis.call('ZSCORE', KEYS[2], id) then
  redis.call('HDEL', KEYS[4], ARGV[2])
  trim_committed_expired(current, window)
  return 0
end
local pending = redis.call('GET', KEYS[5])
if pending and tonumber(pending) > 0 then
  redis.call('DECR', KEYS[5])
end
redis.call('ZADD', KEYS[2], 0, id)
while true do
  local next = redis.call('XRANGE', KEYS[3], '(' .. current, '+', 'COUNT', 1)
  if #next == 0 then break end
  local nextID = next[1][1]
  if redis.call('ZSCORE', KEYS[2], nextID) then
    current = nextID
    redis.call('ZREM', KEYS[2], nextID)
  else
    break
  end
end
redis.call('SET', KEYS[1], current)
redis.call('HDEL', KEYS[4], ARGV[2])
trim_committed_expired(current, window)
return 1
`

// pendingCountScript 返回权威 pending（#636）：优先读取由 append/commit 脚本
// 原子维护的共享计数；缺失时从 commit 水位与 done 集合推导并回填。
const pendingCountScript = `
local cur = redis.call('GET', KEYS[1])
if cur then return tonumber(cur) end
local commit = redis.call('GET', KEYS[2]) or '0-0'
local count = 0
local start = '(' .. commit
while true do
  local entries = redis.call('XRANGE', KEYS[3], start, '+', 'COUNT', 500)
  if #entries == 0 then break end
  for _, entry in ipairs(entries) do
    if not redis.call('ZSCORE', KEYS[4], entry[1]) then count = count + 1 end
    start = '(' .. entry[1]
  end
  if #entries < 500 then break end
end
redis.call('SET', KEYS[1], count)
return count
`

// Config 是 Redis Streams spool 的配置。
type Config struct {
	Account identity.AccountRef

	Addr     string
	Username string
	Password string
	DB       int
	// Client 可注入测试/自定义 client；注入后 Spool 不负责 Close。
	Client *redis.Client

	DedupTTL    time.Duration
	ReplayBatch int64
	// AuditWindow 是已提交条目在 Stream 中的保留窗口（#272/#889）。
	// 按 Redis 服务端墙钟计算，Append/Commit 都会裁剪超出窗口且已提交的条目；
	// 未提交条目永不被审计窗口裁剪。0 表示默认 1h；负数表示提交后立即裁剪。
	AuditWindow time.Duration
	// MaxLen 是 Stream 的最大长度配额（#272）：达到后 Append 返回
	// ErrQuotaExceeded 形成背压，绝不静默裁剪未提交记录；达到上限时
	// Append 会先按审计窗口裁剪已过期提交记录再判断配额（#889）。
	// 0 表示默认 1<<20；负数表示不限制。
	MaxLen int64
}

// Spool 是 Redis Streams 实现。
type Spool struct {
	account identity.AccountRef
	client  *redis.Client
	owns    bool
	prefix  string

	dedupKey   string
	seqKey     string
	streamKey  string
	commitKey  string
	doneKey    string
	ridxKey    string
	pendingKey string

	dedupTTL    time.Duration
	replayBatch int64
	auditWindow time.Duration
	maxLen      int64

	appended  atomic.Uint64
	deduped   atomic.Uint64
	committed atomic.Uint64
}

var _ spool.Historian = (*Spool)(nil)

// Open 连接 Redis 并校验配置。
func Open(ctx context.Context, cfg Config) (*Spool, error) {
	if err := cfg.Account.Validate(); err != nil {
		return nil, err
	}
	if cfg.Addr == "" && cfg.Client == nil {
		cfg.Addr = "127.0.0.1:6379"
	}
	if cfg.DedupTTL <= 0 {
		cfg.DedupTTL = 24 * time.Hour
	}
	if cfg.ReplayBatch <= 0 {
		cfg.ReplayBatch = 1000
	}
	if cfg.AuditWindow == 0 {
		cfg.AuditWindow = time.Hour
	} else if cfg.AuditWindow < 0 {
		cfg.AuditWindow = 0
	}
	if cfg.MaxLen == 0 {
		cfg.MaxLen = 1 << 20
	}
	client := cfg.Client
	owns := false
	if client == nil {
		client = redis.NewClient(&redis.Options{
			Addr:     cfg.Addr,
			Username: cfg.Username,
			Password: cfg.Password,
			DB:       cfg.DB,
		})
		owns = true
	}
	if err := client.Ping(ctx).Err(); err != nil {
		if owns {
			_ = client.Close()
		}
		return nil, fmt.Errorf("redisstream: ping: %w", err)
	}
	tag := "{a:" + cfg.Account.Key() + "}"
	prefix := tag + ":"
	return &Spool{
		account:     cfg.Account,
		client:      client,
		owns:        owns,
		prefix:      prefix,
		dedupKey:    prefix + "dedup:",
		seqKey:      prefix + "seq",
		streamKey:   prefix + "stream",
		commitKey:   prefix + "commit",
		doneKey:     prefix + "done",
		ridxKey:     prefix + "ridx",
		pendingKey:  prefix + "pending",
		dedupTTL:    cfg.DedupTTL,
		replayBatch: cfg.ReplayBatch,
		auditWindow: cfg.AuditWindow,
		maxLen:      cfg.MaxLen,
	}, nil
}

// Account 返回账号标识。
func (s *Spool) Account() identity.AccountRef { return s.account }

// auditWindowMillis 返回传给 Lua 脚本的审计窗口毫秒数（#889）。
// 非正窗口在 Open 中已归一化为 0（立即裁剪）；正的亚毫秒窗口至少按 1ms
// 处理，避免被 .Milliseconds() 截断成 0 而改变保留语义。
func (s *Spool) auditWindowMillis() int64 {
	if s.auditWindow <= 0 {
		return 0
	}
	ms := max(s.auditWindow.Milliseconds(), 1)
	return ms
}

// Append 原子去重并写入 Stream。
func (s *Spool) Append(ctx context.Context, d deliverywire.Delivery) (spool.Stored, error) {
	if d.Receipt == "" {
		return spool.Stored{}, ErrEmptyReceipt
	}
	if d.ReceivedAt.IsZero() {
		d.ReceivedAt = time.Now().UTC()
	}
	d.Seq = 0
	d.Pos = ""
	payload, err := jsonx.Marshal(d)
	if err != nil {
		return spool.Stored{}, fmt.Errorf("redisstream: encode delivery: %w", err)
	}
	keys := []string{s.dedupKey + string(d.Receipt), s.seqKey, s.streamKey, s.ridxKey, s.pendingKey, s.commitKey, s.doneKey}
	res, err := redis.NewScript(appendScript).Run(ctx, s.client, keys,
		s.dedupTTL.Milliseconds(), string(payload), string(d.Receipt), s.maxLen, s.auditWindowMillis()).Slice()
	if err != nil {
		return spool.Stored{}, fmt.Errorf("redisstream: append: %w", err)
	}
	if len(res) == 3 && toInt(res[0]) == 2 {
		return spool.Stored{}, ErrQuotaExceeded
	}
	duplicate, seq, pos, err := parseAppendResult(res)
	if err != nil {
		return spool.Stored{}, err
	}
	if duplicate {
		s.deduped.Add(1)
	} else {
		s.appended.Add(1)
	}
	return spool.Stored{Receipt: d.Receipt, Seq: seq, Pos: deliverywire.Pos(pos)}, nil
}

func parseAppendResult(res []any) (bool, uint64, string, error) {
	if len(res) != 3 {
		return false, 0, "", fmt.Errorf("redisstream: unexpected append result %v", res)
	}
	dup := toInt(res[0]) == 1
	seq, _ := strconv.ParseUint(fmt.Sprint(res[1]), 10, 64)
	pos, _ := res[2].(string)
	return dup, seq, pos, nil
}

// Read 返回 Pos 之后的记录。
func (s *Spool) Read(ctx context.Context, from deliverywire.Pos) ([]deliverywire.Delivery, error) {
	start := "-"
	if from != "" {
		start = "(" + string(from)
	}
	msgs, err := s.client.XRangeN(ctx, s.streamKey, start, "+", s.replayBatch).Result()
	if err != nil {
		return nil, fmt.Errorf("redisstream: read: %w", err)
	}
	out := make([]deliverywire.Delivery, 0, len(msgs))
	for _, msg := range msgs {
		d, err := decodeMessage(msg)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

// Commit 推进连续水位；乱序提交先进入 done ZSET。
//
// #272：Commit 不依赖带 TTL 的 dedup key。dedup 过期后依次回退到持久 receipt
// 索引和 Stream 内查找；已提交/已裁剪/不存在的 receipt 视为幂等 no-op，
// 避免 poison 记录在每次重启时无限重放。
func (s *Spool) Commit(ctx context.Context, receipt deliverywire.Receipt) error {
	if receipt == "" {
		return ErrEmptyReceipt
	}
	id, err := s.lookupReceiptLocked(ctx, receipt)
	if err != nil {
		return err
	}
	if id == "" {
		// 已提交并裁剪（或从未存在）：重复 Commit 是 no-op（#272）。
		return nil
	}
	keys := []string{s.commitKey, s.doneKey, s.streamKey, s.ridxKey, s.pendingKey}
	changed, err := redis.NewScript(commitScript).Run(ctx, s.client, keys,
		id, string(receipt), s.auditWindowMillis()).Int()
	if err != nil {
		return fmt.Errorf("redisstream: commit: %w", err)
	}
	if changed == 1 {
		s.committed.Add(1)
	}
	return nil
}

// lookupReceiptLocked 返回 receipt 对应的 Stream ID：dedup → 持久索引 → Stream 扫描。
func (s *Spool) lookupReceiptLocked(ctx context.Context, receipt deliverywire.Receipt) (string, error) {
	raw, err := s.client.Get(ctx, s.dedupKey+string(receipt)).Result()
	if err == nil {
		return parseDedupID(raw)
	}
	if !errors.Is(err, redis.Nil) {
		return "", fmt.Errorf("redisstream: lookup receipt: %w", err)
	}
	raw, err = s.client.HGet(ctx, s.ridxKey, string(receipt)).Result()
	if err == nil {
		return parseDedupID(raw)
	}
	if !errors.Is(err, redis.Nil) {
		return "", fmt.Errorf("redisstream: lookup receipt index: %w", err)
	}
	// 兼容旧版本写入、没有 ridx 的记录：扫描水印之后的未提交条目（#272）。
	return s.scanReceipt(ctx, receipt)
}

// parseDedupID 解析 dedup/ridx 的 "id|seq" 值。
func parseDedupID(raw string) (string, error) {
	parts := strings.SplitN(raw, "|", 2)
	if len(parts) != 2 || parts[0] == "" {
		return "", fmt.Errorf("redisstream: invalid dedup value %q", raw)
	}
	return parts[0], nil
}

// scanReceipt 在 commit 水位之后查找 receipt；只用于 dedup/ridx 都缺失的兼容路径。
func (s *Spool) scanReceipt(ctx context.Context, receipt deliverywire.Receipt) (string, error) {
	current, err := s.client.Get(ctx, s.commitKey).Result()
	if errors.Is(err, redis.Nil) {
		current = "0-0"
	} else if err != nil {
		return "", fmt.Errorf("redisstream: read commit: %w", err)
	}
	start := "(" + current
	for {
		msgs, err := s.client.XRangeN(ctx, s.streamKey, start, "+", s.replayBatch).Result()
		if err != nil {
			return "", fmt.Errorf("redisstream: scan receipt: %w", err)
		}
		if len(msgs) == 0 {
			return "", nil
		}
		for _, msg := range msgs {
			if got, ok := msg.Values["receipt"].(string); ok && got == string(receipt) {
				return msg.ID, nil
			}
		}
		start = "(" + msgs[len(msgs)-1].ID
		if int64(len(msgs)) < s.replayBatch {
			return "", nil
		}
	}
}

// historyBoundSlack 是 XRANGE 时间边界的宽松量。
//
// Stream ID 的毫秒部分来自 Redis 服务器时钟，而 delivery.ReceivedAt 是应用
// 进程在 Append 时写入的时钟；两者可能相差 1ms（甚至更多，取决于时钟源）。
// 先按宽松边界扫描，再用 ReceivedAt 做精确闭区间过滤，避免边界记录被
// Redis 的 ID 范围提前排除。
const historyBoundSlack = time.Millisecond

// historyStart 返回 History 的 XRANGE 下界（包含）。
func historyStart(from time.Time) string {
	if from.IsZero() {
		return "-"
	}
	ms := max(from.Add(-historyBoundSlack).UnixMilli(), 0)
	return strconv.FormatInt(ms, 10)
}

// historyEnd 返回 History 的 XRANGE 上界（包含）。
func historyEnd(to time.Time) string {
	if to.IsZero() {
		return "+"
	}
	ms := max(to.Add(historyBoundSlack).UnixMilli(), 0)
	return strconv.FormatInt(ms, 10)
}

// History 返回时间窗口内的记录（#231）。
//
// 只读：使用 XRANGE 按 Stream ID 的毫秒时间戳扫描，不 trim、不读写 commit
// 水位/done 集合，因此可以在生产运行时做 shadow replay。
//
// 窗口按 delivery.ReceivedAt 的闭区间过滤（等于 from/to 的记录必须包含），
// 而不是直接依赖 Stream ID 的毫秒边界：XRANGE 先用 from-1ms / to+1ms 的
// 宽松边界扫描，再在解码后精确过滤。这样既不会漏掉边界记录，也不会把
// 服务器/应用时钟差 1ms 的记录错误排除。
func (s *Spool) History(ctx context.Context, from, to time.Time) ([]deliverywire.Delivery, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	start, end := historyStart(from), historyEnd(to)
	var out []deliverywire.Delivery
	cursor := start
	for {
		msgs, err := s.client.XRangeN(ctx, s.streamKey, cursor, end, s.replayBatch).Result()
		if err != nil {
			return nil, fmt.Errorf("redisstream: history: %w", err)
		}
		if len(msgs) == 0 {
			break
		}
		for _, msg := range msgs {
			d, err := decodeMessage(msg)
			if err != nil {
				return nil, err
			}
			// 闭区间：ReceivedAt == from/to 的记录必须保留。
			if !from.IsZero() && d.ReceivedAt.Before(from) {
				continue
			}
			if !to.IsZero() && d.ReceivedAt.After(to) {
				continue
			}
			out = append(out, d)
		}
		cursor = "(" + msgs[len(msgs)-1].ID
		if int64(len(msgs)) < s.replayBatch {
			break
		}
	}
	return out, nil
}

// Replay 返回 commit 之后、且不在 done 中的记录。
func (s *Spool) Replay(ctx context.Context) (<-chan deliverywire.Delivery, error) {
	current, err := s.client.Get(ctx, s.commitKey).Result()
	if errors.Is(err, redis.Nil) {
		current = "0-0"
	} else if err != nil {
		return nil, fmt.Errorf("redisstream: read commit: %w", err)
	}
	var pending []deliverywire.Delivery
	start := "(" + current
	for {
		msgs, err := s.client.XRangeN(ctx, s.streamKey, start, "+", s.replayBatch).Result()
		if err != nil {
			return nil, fmt.Errorf("redisstream: replay: %w", err)
		}
		if len(msgs) == 0 {
			break
		}
		for _, msg := range msgs {
			done, err := s.client.ZScore(ctx, s.doneKey, msg.ID).Result()
			if err != nil && !errors.Is(err, redis.Nil) {
				return nil, fmt.Errorf("redisstream: replay done: %w", err)
			}
			if !errors.Is(err, redis.Nil) && done > -1 {
				continue
			}
			d, err := decodeMessage(msg)
			if err != nil {
				return nil, err
			}
			pending = append(pending, d)
		}
		start = "(" + msgs[len(msgs)-1].ID
		if int64(len(msgs)) < s.replayBatch {
			break
		}
	}
	ch := make(chan deliverywire.Delivery, len(pending))
	go func() {
		defer close(ch)
		for _, d := range pending {
			select {
			case <-ctx.Done():
				return
			case ch <- d:
			}
		}
	}()
	return ch, nil
}

// PendingCount 返回跨实例/重启一致的权威未提交条目数（#636）。
func (s *Spool) PendingCount(ctx context.Context) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	n, err := redis.NewScript(pendingCountScript).Run(ctx, s.client,
		[]string{s.pendingKey, s.commitKey, s.streamKey, s.doneKey}).Int64()
	if err != nil {
		return 0, fmt.Errorf("redisstream: pending count: %w", err)
	}
	if n < 0 {
		n = 0
	}
	return uint64(n), nil
}

// Stats 返回计数快照；Pending 优先取共享权威值，Redis 不可用时回退到本实例
// 计数器（Drain 使用 PendingCount 并在错误时保持 incomplete，不会误释放租约）。
func (s *Spool) Stats() spool.Stats {
	appended := s.appended.Load()
	committed := s.committed.Load()
	pending := uint64(0)
	if appended > committed {
		pending = appended - committed
	}
	if s.client != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		n, err := s.PendingCount(ctx)
		cancel()
		if err == nil {
			pending = n
		}
	}
	return spool.Stats{
		Appended:  appended,
		Deduped:   s.deduped.Load(),
		Committed: committed,
		Pending:   pending,
	}
}

// Close 关闭自建 client；注入的 client 不会关闭。
func (s *Spool) Close() error {
	if s.owns {
		return s.client.Close()
	}
	return nil
}

func decodeMessage(msg redis.XMessage) (deliverywire.Delivery, error) {
	raw, ok := msg.Values["payload"]
	if !ok {
		return deliverywire.Delivery{}, fmt.Errorf("redisstream: message %s missing payload", msg.ID)
	}
	payload, ok := raw.(string)
	if !ok {
		return deliverywire.Delivery{}, fmt.Errorf("redisstream: message %s payload is %T", msg.ID, raw)
	}
	var d deliverywire.Delivery
	if err := jsonx.Unmarshal([]byte(payload), &d); err != nil {
		return deliverywire.Delivery{}, fmt.Errorf("redisstream: decode message %s: %w", msg.ID, err)
	}
	if receipt, ok := msg.Values["receipt"].(string); ok && receipt != "" {
		d.Receipt = deliverywire.Receipt(receipt)
	}
	if seq, ok := msg.Values["seq"]; ok {
		d.Seq, _ = strconv.ParseUint(fmt.Sprint(seq), 10, 64)
	}
	d.Pos = deliverywire.Pos(msg.ID)
	if d.ReceivedAt.IsZero() {
		// #231：Stream ID 的毫秒部分就是记录进入 spool 的墙钟时间；旧消息
		// 没写 received_at 时用它近似，保证历史窗口可用。
		if ms, err := streamIDMillis(msg.ID); err == nil {
			d.ReceivedAt = time.UnixMilli(ms).UTC()
		}
	}
	return d, nil
}

func streamIDMillis(id string) (int64, error) {
	ms, _, ok := strings.Cut(id, "-")
	if !ok {
		return 0, fmt.Errorf("redisstream: invalid stream id %q", id)
	}
	return strconv.ParseInt(ms, 10, 64)
}

func toInt(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case string:
		i, _ := strconv.ParseInt(n, 10, 64)
		return i
	default:
		return 0
	}
}
