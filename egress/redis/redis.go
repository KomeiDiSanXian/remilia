// Package redis 提供 egress 的可选 Redis Streams 后端（#237）。
//
// 它是 egress.Sink 的一个实现：每个信封 XADD 到同一 Stream，字段包含
// schema/id/type/tenant/platform/account/kind 与完整 Envelope JSON（body）。
// 下游消费者用 XREAD/XGROUP 消费；投递语义由 Redis Streams 与消费组决定，
// 重试/DLQ 仍由 egress.Dispatcher 负责。
//
// 启用方式（编程接口）：
//
//	sink, err := redis.Open(ctx, redis.Config{Addr: "127.0.0.1:6379", Stream: "remilia:egress"})
//	dispatcher, err := egress.New(cfg, egress.WithSinkFactory(func(egress.Subscription) (egress.Sink, error) {
//		return sink, nil
//	}))
//
// 配置里不提供 Redis 后端开关：HTTP webhook 是默认且唯一由 YAML 驱动的后端，
// 避免一个订阅同时出现 url 与 stream 两种目标。
package redis

import (
	"context"
	"errors"
	"fmt"
	"strings"

	goredis "github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// DefaultStream 是未配置 Stream 时使用的 Stream 名。
const DefaultStream = "remilia:egress"

// Config 是 Redis Streams Sink 配置。
type Config struct {
	Addr     string
	Username string
	Password string
	Stream   string
	// MaxLen 非 0 时用 XADD MAXLEN ~ 近似裁剪，控制 Stream 长度。
	MaxLen int64
	// Client 非空时复用它（测试/共享连接池），Sink 不负责关闭。
	Client goredis.UniversalClient
}

// Sink 把信封写入 Redis Stream。
type Sink struct {
	client goredis.UniversalClient
	stream string
	maxLen int64
	own    bool
}

// Open 创建 Redis Streams Sink，并 PING 验证连接。
func Open(ctx context.Context, cfg Config) (*Sink, error) {
	client := cfg.Client
	own := false
	if client == nil {
		if strings.TrimSpace(cfg.Addr) == "" {
			return nil, errors.New("egress/redis: addr is required")
		}
		client = goredis.NewClient(&goredis.Options{
			Addr:     cfg.Addr,
			Username: cfg.Username,
			Password: cfg.Password,
		})
		own = true
	}
	if err := client.Ping(ctx).Err(); err != nil {
		if own {
			_ = client.Close()
		}
		return nil, fmt.Errorf("egress/redis: ping: %w", err)
	}
	stream := strings.TrimSpace(cfg.Stream)
	if stream == "" {
		stream = DefaultStream
	}
	return &Sink{client: client, stream: stream, maxLen: cfg.MaxLen, own: own}, nil
}

// Deliver 实现 egress.Sink；网络/Redis 错误按可重试处理。
func (s *Sink) Deliver(ctx context.Context, d egress.Delivery) error {
	values := map[string]any{
		"schema":   d.Envelope.Schema,
		"id":       d.Envelope.ID,
		"type":     string(d.Envelope.Type),
		"tenant":   d.Envelope.Tenant,
		"platform": d.Envelope.Platform,
		"account":  d.Envelope.Account,
		"kind":     d.Envelope.Kind,
		"body":     string(d.Body),
	}
	args := &goredis.XAddArgs{Stream: s.stream, Values: values}
	if s.maxLen > 0 {
		args.MaxLen = s.maxLen
		args.Approx = true
	}
	if err := s.client.XAdd(ctx, args).Err(); err != nil {
		return &egress.RetryableError{Err: fmt.Errorf("egress/redis: xadd: %w", err)}
	}
	return nil
}

// Close 关闭自建客户端；共享客户端不受影响。
func (s *Sink) Close(context.Context) error {
	if s.own {
		return s.client.Close()
	}
	return nil
}

// Stream 返回写入的 Stream 名。
func (s *Sink) Stream() string { return s.stream }

// Read 读取 Stream 中的信封（排障/消费示例）；start 为 "-" 时从头读取。
func Read(ctx context.Context, client goredis.UniversalClient, stream, start string, count int64) ([]egress.Envelope, error) {
	if start == "" {
		start = "-"
	}
	messages, err := client.XRangeN(ctx, stream, start, "+", count).Result()
	if err != nil {
		return nil, err
	}
	out := make([]egress.Envelope, 0, len(messages))
	for _, msg := range messages {
		raw, ok := msg.Values["body"].(string)
		if !ok || raw == "" {
			continue
		}
		var env egress.Envelope
		if err := jsonx.Unmarshal([]byte(raw), &env); err != nil {
			return nil, fmt.Errorf("egress/redis: decode %s: %w", msg.ID, err)
		}
		out = append(out, env)
	}
	return out, nil
}
