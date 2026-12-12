// Package redisstream 实现基于 Redis Streams 的远程 spool。
//
// 语义见 docs/notes/35 §6.1：自定义 XRANGE 游标、连续 commit 水位 +
// done ZSET 支持乱序提交、Lua 原子 dedup+seq+XADD。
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

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

var (
	// ErrNotFound 表示 receipt 不存在或已超出保留窗口。
	ErrNotFound = errors.New("redisstream: receipt not found")
	// ErrEmptyReceipt 表示 delivery 没有幂等键。
	ErrEmptyReceipt = errors.New("redisstream: empty receipt")
)

const appendScript = `
local existing = redis.call('GET', KEYS[1])
if existing then
  local id, seq = string.match(existing, '^(.*)|(%d+)$')
  return {1, tonumber(seq), id}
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
return {0, seq, id}
`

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
local current = redis.call('GET', KEYS[1]) or '0-0'
if id_le(ARGV[1], current) then
  redis.call('ZREM', KEYS[2], ARGV[1])
  return current
end
redis.call('ZADD', KEYS[2], 0, ARGV[1])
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
return current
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
}

// Spool 是 Redis Streams 实现。
type Spool struct {
	account identity.AccountRef
	client  *redis.Client
	owns    bool
	prefix  string

	dedupKey  string
	seqKey    string
	streamKey string
	commitKey string
	doneKey   string

	dedupTTL    time.Duration
	replayBatch int64

	appended  atomic.Uint64
	deduped   atomic.Uint64
	committed atomic.Uint64
}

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
		dedupTTL:    cfg.DedupTTL,
		replayBatch: cfg.ReplayBatch,
	}, nil
}

// Account 返回账号标识。
func (s *Spool) Account() identity.AccountRef { return s.account }

// Append 原子去重并写入 Stream。
func (s *Spool) Append(ctx context.Context, d transport.Delivery) (spool.Stored, error) {
	if d.Receipt == "" {
		return spool.Stored{}, ErrEmptyReceipt
	}
	d.Seq = 0
	d.Pos = ""
	payload, err := jsonx.Marshal(d)
	if err != nil {
		return spool.Stored{}, fmt.Errorf("redisstream: encode delivery: %w", err)
	}
	keys := []string{s.dedupKey + string(d.Receipt), s.seqKey, s.streamKey}
	res, err := redis.NewScript(appendScript).Run(ctx, s.client, keys,
		s.dedupTTL.Milliseconds(), string(payload), string(d.Receipt)).Slice()
	if err != nil {
		return spool.Stored{}, fmt.Errorf("redisstream: append: %w", err)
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
	return spool.Stored{Receipt: d.Receipt, Seq: seq, Pos: transport.Pos(pos)}, nil
}

func parseAppendResult(res []interface{}) (bool, uint64, string, error) {
	if len(res) != 3 {
		return false, 0, "", fmt.Errorf("redisstream: unexpected append result %v", res)
	}
	dup := toInt(res[0]) == 1
	seq, _ := strconv.ParseUint(fmt.Sprint(res[1]), 10, 64)
	pos, _ := res[2].(string)
	return dup, seq, pos, nil
}

// Read 返回 Pos 之后的记录。
func (s *Spool) Read(ctx context.Context, from transport.Pos) ([]transport.Delivery, error) {
	start := "-"
	if from != "" {
		start = "(" + string(from)
	}
	msgs, err := s.client.XRangeN(ctx, s.streamKey, start, "+", s.replayBatch).Result()
	if err != nil {
		return nil, fmt.Errorf("redisstream: read: %w", err)
	}
	out := make([]transport.Delivery, 0, len(msgs))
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
func (s *Spool) Commit(ctx context.Context, receipt transport.Receipt) error {
	if receipt == "" {
		return ErrEmptyReceipt
	}
	raw, err := s.client.Get(ctx, s.dedupKey+string(receipt)).Result()
	if errors.Is(err, redis.Nil) {
		return fmt.Errorf("%w: %s", ErrNotFound, receipt)
	}
	if err != nil {
		return fmt.Errorf("redisstream: lookup receipt: %w", err)
	}
	parts := strings.SplitN(raw, "|", 2)
	if len(parts) != 2 || parts[0] == "" {
		return fmt.Errorf("redisstream: invalid dedup value %q", raw)
	}
	keys := []string{s.commitKey, s.doneKey, s.streamKey}
	if _, err := redis.NewScript(commitScript).Run(ctx, s.client, keys, parts[0]).Result(); err != nil {
		return fmt.Errorf("redisstream: commit: %w", err)
	}
	s.committed.Add(1)
	return nil
}

// Replay 返回 commit 之后、且不在 done 中的记录。
func (s *Spool) Replay(ctx context.Context) (<-chan transport.Delivery, error) {
	current, err := s.client.Get(ctx, s.commitKey).Result()
	if errors.Is(err, redis.Nil) {
		current = "0-0"
	} else if err != nil {
		return nil, fmt.Errorf("redisstream: read commit: %w", err)
	}
	var pending []transport.Delivery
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
	ch := make(chan transport.Delivery, len(pending))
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

// Stats 返回本地计数；Pending 是近似值。
func (s *Spool) Stats() spool.Stats {
	appended := s.appended.Load()
	committed := s.committed.Load()
	pending := uint64(0)
	if appended > committed {
		pending = appended - committed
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

func decodeMessage(msg redis.XMessage) (transport.Delivery, error) {
	raw, ok := msg.Values["payload"]
	if !ok {
		return transport.Delivery{}, fmt.Errorf("redisstream: message %s missing payload", msg.ID)
	}
	payload, ok := raw.(string)
	if !ok {
		return transport.Delivery{}, fmt.Errorf("redisstream: message %s payload is %T", msg.ID, raw)
	}
	var d transport.Delivery
	if err := jsonx.Unmarshal([]byte(payload), &d); err != nil {
		return transport.Delivery{}, fmt.Errorf("redisstream: decode message %s: %w", msg.ID, err)
	}
	if receipt, ok := msg.Values["receipt"].(string); ok && receipt != "" {
		d.Receipt = transport.Receipt(receipt)
	}
	if seq, ok := msg.Values["seq"]; ok {
		d.Seq, _ = strconv.ParseUint(fmt.Sprint(seq), 10, 64)
	}
	d.Pos = transport.Pos(msg.ID)
	return d, nil
}

func toInt(v interface{}) int64 {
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
