// Package redisstore 是共享（HA）场景的 state.Store 实现。
//
// 键布局：<prefix><encoded-namespace>:<key>。namespace 中的 '%' 与 ':' 编码为
// %25/%3A（普通 namespace 保持原样），因此 connector:<name> 等含冒号 namespace
// 可跨后端导出/迁移无损往返（#535）。值按原始字节保存，TTL 使用 Redis PX。
// CAS 通过 Lua 保证原子性，并在更新时保留原 TTL；正的亚毫秒 TTL 至少按 1ms
// 生效，PTTL=0 的临期 key 在 CAS 后仍保持将过期语义（#889）。
package redisstore

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// Config 是 Store 配置。
type Config struct {
	Addr     string
	Username string
	Password string
	DB       int
	Client   *redis.Client
	Prefix   string
}

// Store 是 Redis 后端状态存储。
type Store struct {
	client *redis.Client
	owns   bool
	prefix string
}

// casScriptSource 是 CAS/CASWithTTL 的 Lua 源码；保留为常量便于确定性测试
// 校验脚本契约（#889）。
const casScriptSource = `
local cur = redis.call('GET', KEYS[1])
local expectMissing = ARGV[1] == '1'
if expectMissing then
  if cur then return 0 end
else
  if not cur or cur ~= ARGV[2] then return 0 end
end
local ttl = redis.call('PTTL', KEYS[1])
local newttl = tonumber(ARGV[4])
if newttl and newttl > 0 then
  redis.call('SET', KEYS[1], ARGV[3], 'PX', newttl)
else
  redis.call('SET', KEYS[1], ARGV[3])
  -- PTTL 返回 -1（无过期）/-2（key 不存在）时不加过期；>=0（含 0，
  -- 即剩余不足 1ms）都必须保留 expiring 语义，否则 SET 会把 key 变成
  -- 永久 key（#889）。0 按至少 1ms 续上，避免 PEXPIRE 0 立即删除。
  if ttl >= 0 then redis.call('PEXPIRE', KEYS[1], math.max(ttl, 1)) end
end
return 1
`

var casScript = redis.NewScript(casScriptSource)

// deleteIfScript 仅当值等于 ARGV[1] 时删除，用于 fsm 的世代条件删除（修复 #279）。
var deleteIfScript = redis.NewScript(`
local cur = redis.call('GET', KEYS[1])
if not cur or cur ~= ARGV[1] then return 0 end
redis.call('DEL', KEYS[1])
return 1
`)

// Open 连接 Redis。
func Open(ctx context.Context, cfg Config) (*Store, error) {
	if cfg.Prefix == "" {
		cfg.Prefix = "state:"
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
		return nil, fmt.Errorf("redisstore: ping: %w", err)
	}
	return &Store{client: client, owns: owns, prefix: cfg.Prefix}, nil
}

// Get 实现 state.Store。
func (s *Store) Get(ctx context.Context, ns, key string) ([]byte, error) {
	if err := validate(ns, key); err != nil {
		return nil, err
	}
	raw, err := s.client.Get(ctx, s.k(ns, key)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, state.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("redisstore: get: %w", err)
	}
	return state.CloneValue(raw), nil
}

// Put 实现 state.Store。
func (s *Store) Put(ctx context.Context, ns, key string, value []byte, opts ...state.Opt) error {
	if err := validate(ns, key); err != nil {
		return err
	}
	ttl := state.TTL(opts...)
	var err error
	if ttl > 0 {
		err = s.client.Set(ctx, s.k(ns, key), value, ttl).Err()
	} else {
		err = s.client.Set(ctx, s.k(ns, key), value, 0).Err()
	}
	if err != nil {
		return fmt.Errorf("redisstore: put: %w", err)
	}
	return nil
}

// CAS 实现 state.Store；old 为 nil 表示期望 key 不存在。
func (s *Store) CAS(ctx context.Context, ns, key string, old, new []byte) (bool, error) {
	return s.CASWithTTL(ctx, ns, key, old, new, 0)
}

// CASWithTTL 实现 state.TTLCAS：CAS 成功时用 ttl 刷新过期时间（修复 #279）。
// ttl <= 0 时保留当前 TTL，与 CAS 行为一致；正的亚毫秒 TTL 至少按 1ms 处理，
// 避免截断成 0 误走“保留旧 TTL”分支导致新建 key 不过期（#889）。
func (s *Store) CASWithTTL(ctx context.Context, ns, key string, old, new []byte, ttl time.Duration) (bool, error) {
	if err := validate(ns, key); err != nil {
		return false, err
	}
	missing := "0"
	if old == nil {
		missing = "1"
	}
	millis := int64(0)
	if ttl > 0 {
		millis = max(ttl.Milliseconds(), 1)
	}
	res, err := casScript.Run(ctx, s.client, []string{s.k(ns, key)}, missing, old, new, millis).Int()
	if err != nil {
		return false, fmt.Errorf("redisstore: cas: %w", err)
	}
	return res == 1, nil
}

// DeleteIf 实现 state.CondDelete：仅当当前值等于 old 时删除（修复 #279）。
func (s *Store) DeleteIf(ctx context.Context, ns, key string, old []byte) (bool, error) {
	if err := validate(ns, key); err != nil {
		return false, err
	}
	res, err := deleteIfScript.Run(ctx, s.client, []string{s.k(ns, key)}, old).Int()
	if err != nil {
		return false, fmt.Errorf("redisstore: delete-if: %w", err)
	}
	return res == 1, nil
}

// Delete 实现 state.Store。
func (s *Store) Delete(ctx context.Context, ns, key string) error {
	if err := validate(ns, key); err != nil {
		return err
	}
	if err := s.client.Del(ctx, s.k(ns, key)).Err(); err != nil {
		return fmt.Errorf("redisstore: delete: %w", err)
	}
	return nil
}

// List 实现 state.Store。
//
// 修复 #276：与 memory/filestore/sqlitestore 保持一致，先全量 SCAN，按 key
// 升序排序后再截断 limit；旧实现直接返回 SCAN 遇到的任意子集，顺序和
// limit 语义都与其它后端不同。
func (s *Store) List(ctx context.Context, ns, prefix string, limit int) ([]state.KV, error) {
	if err := state.ValidateNamespace(ns); err != nil {
		return nil, fmt.Errorf("redisstore: namespace is required: %w", err)
	}
	pattern := escapeGlob(s.k(ns, prefix)) + "*"
	base := s.prefix + encodeNamespace(ns) + ":"
	var keys []string
	var cursor uint64
	for {
		batch, next, err := s.client.Scan(ctx, cursor, pattern, 128).Result()
		if err != nil {
			return nil, fmt.Errorf("redisstore: scan: %w", err)
		}
		keys = append(keys, batch...)
		cursor = next
		if cursor == 0 {
			break
		}
	}
	// SCAN 可能重复返回同一个 key，先去重再排序，保证 limit 语义确定。
	seen := make(map[string]struct{}, len(keys))
	unique := keys[:0]
	for _, key := range keys {
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		unique = append(unique, key)
	}
	keys = unique
	sort.Strings(keys)
	if limit > 0 && len(keys) > limit {
		keys = keys[:limit]
	}
	if len(keys) == 0 {
		return nil, nil
	}
	// 只读取排序并截断后的 key，避免 limit 很小时读取整个 namespace。
	values, err := s.client.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, fmt.Errorf("redisstore: list mget: %w", err)
	}
	out := make([]state.KV, 0, len(keys))
	for i, key := range keys {
		raw, ok := values[i].(string)
		if !ok {
			// 扫描后已被删除/过期。
			continue
		}
		out = append(out, state.KV{Key: strings.TrimPrefix(key, base), Value: state.CloneValue([]byte(raw))})
	}
	return out, nil
}

// Close 关闭自建 client。
func (s *Store) Close() error {
	if s.owns {
		return s.client.Close()
	}
	return nil
}

func (s *Store) k(ns, key string) string {
	return s.prefix + encodeNamespace(ns) + ":" + key
}

// encodeNamespace 对 namespace 中的 '%' 与 ':' 做百分号转义，使键布局
// <prefix><encoded-namespace>:<key> 可以无损还原包含冒号的 namespace（例如
// connector:<name>）；不含 '%' 与 ':' 的普通 namespace 保持原布局不变。
// key 本身不编码，允许包含任意字符（包括 ':'）（#535）。
func encodeNamespace(ns string) string {
	if !strings.ContainsAny(ns, "%:") {
		return ns
	}
	var b strings.Builder
	b.Grow(len(ns) + 4)
	for i := 0; i < len(ns); i++ {
		switch ns[i] {
		case '%':
			b.WriteString("%25")
		case ':':
			b.WriteString("%3A")
		default:
			b.WriteByte(ns[i])
		}
	}
	return b.String()
}

// decodeNamespace 还原 encodeNamespace 的结果；非法转义返回 false，由调用方
// 映射为 state.ErrUnsupportedKey，绝不静默猜测 namespace。
func decodeNamespace(seg string) (string, bool) {
	if !strings.Contains(seg, "%") {
		return seg, true
	}
	var b strings.Builder
	b.Grow(len(seg))
	for i := 0; i < len(seg); i++ {
		if seg[i] != '%' {
			b.WriteByte(seg[i])
			continue
		}
		if i+2 >= len(seg) {
			return "", false
		}
		switch seg[i+1 : i+3] {
		case "25":
			b.WriteByte('%')
		case "3A":
			b.WriteByte(':')
		default:
			return "", false
		}
		i += 2
	}
	return b.String(), true
}

// escapeGlob 转义 Redis glob 元字符，使前缀匹配与非 Redis 后端的字节前缀一致。
func escapeGlob(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '*', '?', '[', ']', '\\':
			b.WriteByte('\\')
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func validate(ns, key string) error {
	if err := state.ValidateNamespace(ns); err != nil {
		return fmt.Errorf("redisstore: namespace is required: %w", err)
	}
	if err := state.ValidateKey(ns, key); err != nil {
		return fmt.Errorf("redisstore: key is required: %w", err)
	}
	return nil
}

// TTL 返回 key 的剩余 TTL，用于诊断。
func (s *Store) TTL(ctx context.Context, ns, key string) (time.Duration, error) {
	return s.client.PTTL(ctx, s.k(ns, key)).Result()
}
