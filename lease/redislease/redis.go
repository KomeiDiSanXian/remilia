// Package redislease 实现基于 Redis 的租约。
//
// 语义：单 key `SET NX PX` + 持久 epoch INCR；租约过期可被新 owner 接管，
// epoch 单调递增用于 fencing。Owner 不能包含 '|'；Watch 每个 tick 遍历完整
// SCAN 游标页（#889）。
package redislease

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/lease"
)

const acquireScript = `
local current = redis.call('GET', KEYS[1])
if current then
  return {0, ''}
end
local epoch = redis.call('INCR', KEYS[2])
redis.call('SET', KEYS[1], ARGV[1] .. '|' .. epoch, 'PX', ARGV[2])
return {1, tostring(epoch)}
`

const renewScript = `
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('PEXPIRE', KEYS[1], ARGV[2])
end
return 0
`

const releaseScript = `
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('DEL', KEYS[1])
end
return 0
`

// Config 是 Redis 租约配置。
type Config struct {
	Addr     string
	Username string
	Password string
	DB       int
	Client   *redis.Client
	Owner    string
	Prefix   string
	// WatchInterval 是 Watch 轮询间隔；<=0 时使用 1s。可选，向后兼容。
	WatchInterval time.Duration
}

// Assigner 是 Redis 租约实现。
type Assigner struct {
	client *redis.Client
	owns   bool
	owner  string
	prefix string
	// watchInterval 是 Watch 轮询间隔；默认 1s，测试可缩短以避免长等待（#397）。
	watchInterval time.Duration
}

// Open 连接 Redis。
func Open(ctx context.Context, cfg Config) (*Assigner, error) {
	if cfg.Owner == "" {
		return nil, errors.New("redislease: owner is required")
	}
	if strings.Contains(cfg.Owner, "|") {
		return nil, errors.New("redislease: owner must not contain '|'")
	}
	if cfg.Prefix == "" {
		cfg.Prefix = "lease:"
	}
	client := cfg.Client
	owns := false
	if client == nil {
		if cfg.Addr == "" {
			cfg.Addr = "127.0.0.1:6379"
		}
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
		return nil, fmt.Errorf("redislease: ping: %w", err)
	}
	watchInterval := cfg.WatchInterval
	if watchInterval <= 0 {
		watchInterval = time.Second
	}
	return &Assigner{client: client, owns: owns, owner: cfg.Owner, prefix: cfg.Prefix, watchInterval: watchInterval}, nil
}

func (a *Assigner) keys(key string) []string {
	// 同一个 hash tag，保证 Redis Cluster 下多 key Lua 同槽。
	tag := "{" + key + "}"
	return []string{a.prefix + tag, a.prefix + tag + ":epoch"}
}

func encodeValue(owner string, epoch uint64) string {
	return owner + "|" + strconv.FormatUint(epoch, 10)
}

// Acquire 抢租约；已被持有返回 lease.ErrHeld。
func (a *Assigner) Acquire(ctx context.Context, key string, ttl time.Duration) (lease.Lease, error) {
	if key == "" {
		return lease.Lease{}, errors.New("redislease: empty key")
	}
	if ttl <= 0 {
		return lease.Lease{}, errors.New("redislease: ttl must be positive")
	}
	if err := ctx.Err(); err != nil {
		return lease.Lease{}, err
	}
	// Redis PX 单位为毫秒；正的亚毫秒 TTL 至少保留 1ms，避免 PX 0 报错。
	ttlMillis := max(ttl.Milliseconds(), int64(1))
	res, err := redis.NewScript(acquireScript).Run(ctx, a.client, a.keys(key),
		a.owner, ttlMillis).Slice()
	if err != nil {
		return lease.Lease{}, fmt.Errorf("redislease: acquire: %w", err)
	}
	if len(res) != 2 || toInt(res[0]) != 1 {
		return lease.Lease{}, lease.ErrHeld
	}
	epoch, err := strconv.ParseUint(fmt.Sprint(res[1]), 10, 64)
	if err != nil || epoch == 0 {
		return lease.Lease{}, fmt.Errorf("redislease: invalid epoch %v", res[1])
	}
	return lease.Lease{
		Key:     key,
		Owner:   a.owner,
		Epoch:   epoch,
		Expires: time.Now().Add(ttl),
	}, nil
}

// Renew 续期；owner/epoch 不匹配返回 lease.ErrStale。
func (a *Assigner) Renew(ctx context.Context, l lease.Lease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ttl := time.Until(l.Expires)
	if ttl <= 0 {
		return lease.ErrStale
	}
	ttlMillis := max(ttl.Milliseconds(), int64(1))
	// 必须校验传入 Lease 的 Owner/Epoch，而不是只用当前 Assigner 的 owner：
	// 否则伪造 owner 的旧 lease 也能续期/释放（#397）。
	res, err := redis.NewScript(renewScript).Run(ctx, a.client, a.keys(l.Key),
		encodeValue(l.Owner, l.Epoch), ttlMillis).Int64()
	if err != nil {
		return fmt.Errorf("redislease: renew: %w", err)
	}
	if res != 1 {
		return lease.ErrStale
	}
	return nil
}

// Release 释放租约；owner/epoch 不匹配返回 lease.ErrStale。
func (a *Assigner) Release(ctx context.Context, l lease.Lease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	res, err := redis.NewScript(releaseScript).Run(ctx, a.client, a.keys(l.Key), encodeValue(l.Owner, l.Epoch)).Int64()
	if err != nil {
		return fmt.Errorf("redislease: release: %w", err)
	}
	if res != 1 {
		return lease.ErrStale
	}
	return nil
}

// Watch 轮询租约变化；只用于观测/放置，热路径不依赖。
func (a *Assigner) Watch(ctx context.Context) (<-chan lease.Assignment, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ch := make(chan lease.Assignment, 16)
	interval := a.watchInterval
	if interval <= 0 {
		interval = time.Second
	}
	go func() {
		defer close(ch)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		last := make(map[string]string)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				entries, err := a.scanLeaseEntries(ctx)
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					continue
				}
				current := make(map[string]string, len(entries))
				for _, entry := range entries {
					current[entry.full] = entry.raw
					if last[entry.full] == entry.raw {
						continue
					}
					owner, epoch := parseValue(entry.raw)
					key := strings.TrimPrefix(entry.full, a.prefix)
					key = strings.TrimSuffix(strings.TrimPrefix(key, "{"), "}")
					select {
					case ch <- lease.Assignment{Key: key, Owner: owner, Epoch: epoch}:
					default:
					}
				}
				last = current
			}
		}
	}()
	return ch, nil
}

type leaseScanEntry struct {
	full string
	raw  string
}

// scanLeaseEntries 使用 SCAN 游标遍历所有租约 key（#889），跳过 :epoch 旁路键，
// 按扫描顺序返回并去重。旧实现每个 tick 只读取 cursor=0 的第一页，超过单页
// （100 key）的租约会被 Watch 永久遗漏。
func (a *Assigner) scanLeaseEntries(ctx context.Context) ([]leaseScanEntry, error) {
	pattern := a.prefix + "*"
	var entries []leaseScanEntry
	seen := make(map[string]struct{})
	var cursor uint64
	for {
		keys, next, err := a.client.Scan(ctx, cursor, pattern, 100).Result()
		if err != nil {
			return nil, err
		}
		for _, full := range keys {
			if strings.HasSuffix(full, ":epoch") {
				continue
			}
			if _, dup := seen[full]; dup {
				continue
			}
			raw, err := a.client.Get(ctx, full).Result()
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				continue
			}
			seen[full] = struct{}{}
			entries = append(entries, leaseScanEntry{full: full, raw: raw})
		}
		if next == 0 {
			return entries, nil
		}
		cursor = next
	}
}

// scanLeaseValues 是 scanLeaseEntries 的 map 视图，供测试/内部调用方使用。
func (a *Assigner) scanLeaseValues(ctx context.Context) (map[string]string, error) {
	entries, err := a.scanLeaseEntries(ctx)
	if err != nil {
		return nil, err
	}
	current := make(map[string]string, len(entries))
	for _, entry := range entries {
		current[entry.full] = entry.raw
	}
	return current, nil
}

// Close 关闭自建 client。
func (a *Assigner) Close() error {
	if a.owns {
		return a.client.Close()
	}
	return nil
}

func parseValue(raw string) (string, uint64) {
	parts := strings.SplitN(raw, "|", 2)
	if len(parts) != 2 {
		return "", 0
	}
	epoch, _ := strconv.ParseUint(parts[1], 10, 64)
	return parts[0], epoch
}

func toInt(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case string:
		i, _ := strconv.ParseInt(n, 10, 64)
		return i
	default:
		return 0
	}
}
