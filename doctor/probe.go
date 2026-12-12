package doctor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// BackendProbe 是 doctor 对 Redis/etcd 的最小探测接口，便于单元测试注入假实现。
type BackendProbe interface {
	Redis(ctx context.Context, cfg RedisConfig) (RedisInfo, error)
	Etcd(ctx context.Context, cfg EtcdConfig) error
}

// RedisConfig 是 Redis 探测配置。
type RedisConfig struct {
	Addr     string
	Username string
	Password string
}

// RedisInfo 是 Redis 探测结果。
type RedisInfo struct {
	Version        string
	ClusterEnabled bool
	ServerTime     time.Time
}

// EtcdConfig 是 etcd 探测配置。
type EtcdConfig struct {
	Endpoints []string
	Username  string
	Password  string
}

type defaultProbe struct{}

func (defaultProbe) Redis(ctx context.Context, cfg RedisConfig) (RedisInfo, error) {
	if cfg.Addr == "" {
		return RedisInfo{}, errors.New("redis addr is empty")
	}
	client := redis.NewClient(&redis.Options{
		Addr:     cfg.Addr,
		Username: cfg.Username,
		Password: cfg.Password,
	})
	defer func() { _ = client.Close() }()
	if err := client.Ping(ctx).Err(); err != nil {
		return RedisInfo{}, fmt.Errorf("redis ping: %w", err)
	}
	info := RedisInfo{}
	if raw, err := client.Info(ctx).Result(); err == nil {
		info.Version = redisInfoField(raw, "redis_version")
		info.ClusterEnabled = redisInfoField(raw, "cluster_enabled") == "1"
	}
	if serverTime, err := client.Time(ctx).Result(); err == nil {
		info.ServerTime = serverTime
	}
	return info, nil
}

func (defaultProbe) Etcd(ctx context.Context, cfg EtcdConfig) error {
	if len(cfg.Endpoints) == 0 {
		return errors.New("etcd endpoints are empty")
	}
	dial := 5 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining > 0 && remaining < dial {
			dial = remaining
		}
	}
	client, err := clientv3.New(clientv3.Config{
		Endpoints:   cfg.Endpoints,
		Username:    cfg.Username,
		Password:    cfg.Password,
		DialTimeout: dial,
	})
	if err != nil {
		return fmt.Errorf("etcd connect: %w", err)
	}
	defer func() { _ = client.Close() }()
	// 只读探测：读取一个不存在的诊断 key，不写入任何租约数据。
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := client.Get(callCtx, "doctor/probe", clientv3.WithLimit(1)); err != nil {
		return fmt.Errorf("etcd get: %w", err)
	}
	return nil
}

// redisInfoField 从 INFO 文本中读取字段值。
func redisInfoField(raw, field string) string {
	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimSpace(line)
		if after, ok := strings.CutPrefix(line, field+":"); ok {
			return strings.TrimSpace(after)
		}
	}
	return ""
}

// redisAddr 返回需要参与时钟偏差检查的 Redis 地址；未配置 Redis 时返回空。
func (c *Config) redisAddr() (string, RedisConfig, bool) {
	if c == nil {
		return "", RedisConfig{}, false
	}
	check := func(backend, addr, username, password string) (string, RedisConfig, bool) {
		if backend != "redis" || addr == "" {
			return "", RedisConfig{}, false
		}
		return addr, RedisConfig{Addr: addr, Username: username, Password: password}, true
	}
	if addr, cfg, ok := check(c.State.Backend, c.State.Addr, c.State.Username, c.State.Password); ok {
		return addr, cfg, true
	}
	if addr, cfg, ok := check(c.Spool.Backend, c.Spool.Addr, c.Spool.Username, c.Spool.Password); ok {
		return addr, cfg, true
	}
	if addr, cfg, ok := check(c.Lease.Backend, c.Lease.Addr, c.Lease.Username, c.Lease.Password); ok {
		return addr, cfg, true
	}
	return check(c.Outbox.Backend, c.Outbox.Addr, c.Outbox.Username, c.Outbox.Password)
}
