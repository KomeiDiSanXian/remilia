// Package etcdlease 用 etcd lease + txn 实现 strict 租约。
//
// epoch 使用 key 的 CreateRevision：每次接管都会创建新 key，revision 单调递增。
// key 的 value 使用可读的 "owner|leaseID" 编码（兼容既有数据）；Owner 不能包含
// '|'，否则 Open 在连接前拒绝（#889）。
package etcdlease

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/KomeiDiSanXian/remilia/v2/lease"
)

// Config 是 etcd 租约配置。
type Config struct {
	Endpoints   []string
	Username    string
	Password    string
	DialTimeout time.Duration
	Client      *clientv3.Client
	// Owner 是节点标识，不能包含 '|'：value 使用可读的 "owner|leaseID"
	// 编码（与既有数据兼容），含分隔符会导致查找/续约/释放解析歧义（#889）。
	Owner  string
	Prefix string
}

// Assigner 是 etcd 租约实现。
type Assigner struct {
	client *clientv3.Client
	owns   bool
	owner  string
	prefix string

	// 可注入的底层操作钩子（生产默认直连 client）；用于确定性故障注入测试，
	// 区分 KeepAlive/Revoke 的所有权丢失与瞬态传输错误（#635）。
	lookup        func(ctx context.Context, fullKey string) (owner string, id clientv3.LeaseID, createRev uint64, found bool, err error)
	keepAliveOnce func(ctx context.Context, id clientv3.LeaseID) (*clientv3.LeaseKeepAliveResponse, error)
	revokeLease   func(ctx context.Context, id clientv3.LeaseID) (*clientv3.LeaseRevokeResponse, error)
}

// Open 连接 etcd。
func Open(ctx context.Context, cfg Config) (*Assigner, error) {
	if cfg.Owner == "" {
		return nil, errors.New("etcdlease: owner is required")
	}
	// #889：value 使用 "owner|leaseID" 可读编码；含 '|' 的 owner 与旧格式
	// 存在解析歧义（Acquire 成功但 Renew/Release/lookup 失败），在连接前拒绝。
	if strings.Contains(cfg.Owner, "|") {
		return nil, errors.New("etcdlease: owner must not contain '|'")
	}
	cfg = normalizeConfig(cfg)
	client := cfg.Client
	owns := false
	if client == nil {
		if len(cfg.Endpoints) == 0 {
			cfg.Endpoints = []string{"127.0.0.1:2379"}
		}
		c, err := clientv3.New(clientv3.Config{
			Endpoints:   cfg.Endpoints,
			Username:    cfg.Username,
			Password:    cfg.Password,
			DialTimeout: cfg.DialTimeout,
		})
		if err != nil {
			return nil, fmt.Errorf("etcdlease: connect: %w", err)
		}
		client = c
		owns = true
	}
	pingCtx, cancel := context.WithTimeout(ctx, cfg.DialTimeout)
	defer cancel()
	if _, err := client.Get(pingCtx, cfg.Prefix); err != nil {
		if owns {
			_ = client.Close()
		}
		return nil, fmt.Errorf("etcdlease: ping: %w", err)
	}
	return &Assigner{
		client: client,
		owns:   owns,
		owner:  cfg.Owner,
		prefix: cfg.Prefix,
		lookup: func(ctx context.Context, fullKey string) (string, clientv3.LeaseID, uint64, bool, error) {
			resp, err := client.Get(ctx, fullKey)
			if err != nil {
				return "", 0, 0, false, err
			}
			if len(resp.Kvs) != 1 {
				return "", 0, 0, false, nil
			}
			owner, id, err := parseValue(string(resp.Kvs[0].Value))
			if err != nil {
				return "", 0, 0, false, nil
			}
			return owner, id, uint64(resp.Kvs[0].CreateRevision), true, nil
		},
		keepAliveOnce: client.KeepAliveOnce,
		revokeLease:   client.Revoke,
	}, nil
}

func (a *Assigner) lookupLocked(ctx context.Context, key string) (string, clientv3.LeaseID, uint64, bool, error) {
	if a.lookup != nil {
		return a.lookup(ctx, a.key(key))
	}
	resp, err := a.client.Get(ctx, a.key(key))
	if err != nil {
		return "", 0, 0, false, err
	}
	if len(resp.Kvs) != 1 {
		return "", 0, 0, false, nil
	}
	owner, id, err := parseValue(string(resp.Kvs[0].Value))
	if err != nil {
		return "", 0, 0, false, nil
	}
	return owner, id, uint64(resp.Kvs[0].CreateRevision), true, nil
}

func (a *Assigner) keepAlive(ctx context.Context, id clientv3.LeaseID) (*clientv3.LeaseKeepAliveResponse, error) {
	if a.keepAliveOnce != nil {
		return a.keepAliveOnce(ctx, id)
	}
	return a.client.KeepAliveOnce(ctx, id)
}

func (a *Assigner) revoke(ctx context.Context, id clientv3.LeaseID) (*clientv3.LeaseRevokeResponse, error) {
	if a.revokeLease != nil {
		return a.revokeLease(ctx, id)
	}
	return a.client.Revoke(ctx, id)
}

// classifyKeepAliveError 只把确定的 lease 丢失映射为 ErrStale；网络、leader、
// context 取消等瞬态错误保持可重试的存储错误（#635）。
func classifyKeepAliveError(err error) error {
	if errors.Is(err, rpctypes.ErrLeaseNotFound) {
		return lease.ErrStale
	}
	return fmt.Errorf("etcdlease: renew keepalive: %w", err)
}

func classifyRevokeError(err error) error {
	if errors.Is(err, rpctypes.ErrLeaseNotFound) {
		return lease.ErrStale
	}
	return fmt.Errorf("etcdlease: release revoke: %w", err)
}

func normalizeConfig(cfg Config) Config {
	if cfg.Prefix == "" {
		cfg.Prefix = "lease:"
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = 5 * time.Second
	}
	return cfg
}

func (a *Assigner) key(k string) string { return a.prefix + k }

func (a *Assigner) value(id clientv3.LeaseID) string {
	return a.owner + "|" + strconv.FormatInt(int64(id), 10)
}

// Acquire 抢租约；已被持有返回 lease.ErrHeld。
func (a *Assigner) Acquire(ctx context.Context, key string, ttl time.Duration) (lease.Lease, error) {
	if key == "" {
		return lease.Lease{}, errors.New("etcdlease: empty key")
	}
	if ttl <= 0 {
		return lease.Lease{}, errors.New("etcdlease: ttl must be positive")
	}
	if err := ctx.Err(); err != nil {
		return lease.Lease{}, err
	}
	seconds := max(int64((ttl+time.Second-1)/time.Second), 1)
	grant, err := a.client.Grant(ctx, seconds)
	if err != nil {
		return lease.Lease{}, fmt.Errorf("etcdlease: grant: %w", err)
	}
	resp, err := a.client.Txn(ctx).
		If(clientv3.Compare(clientv3.Version(a.key(key)), "=", 0)).
		Then(clientv3.OpPut(a.key(key), a.value(grant.ID), clientv3.WithLease(grant.ID))).
		Commit()
	if err != nil {
		_, _ = a.client.Revoke(context.Background(), grant.ID)
		return lease.Lease{}, fmt.Errorf("etcdlease: acquire: %w", err)
	}
	if !resp.Succeeded {
		_, _ = a.client.Revoke(context.Background(), grant.ID)
		return lease.Lease{}, lease.ErrHeld
	}
	return lease.Lease{
		Key:     key,
		Owner:   a.owner,
		Epoch:   uint64(resp.Header.Revision),
		Expires: time.Now().Add(ttl),
	}, nil
}

// Renew 续期；仅 owner/epoch 不匹配或 lease 明确不存在返回 lease.ErrStale。
// 瞬态 KeepAlive 传输/leader/context 错误作为可重试存储错误返回（#635）。
func (a *Assigner) Renew(ctx context.Context, l lease.Lease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	owner, id, rev, found, err := a.lookupLocked(ctx, l.Key)
	if err != nil {
		return fmt.Errorf("etcdlease: renew get: %w", err)
	}
	if !found || owner != l.Owner || rev != l.Epoch {
		return lease.ErrStale
	}
	if _, err := a.keepAlive(ctx, id); err != nil {
		return classifyKeepAliveError(err)
	}
	return nil
}

// Release 释放租约；仅 owner/epoch 不匹配或 lease 明确不存在返回 ErrStale。
// 瞬态 Revoke 错误作为可重试存储错误返回，避免 Drain 误判 handover 成功（#635）。
func (a *Assigner) Release(ctx context.Context, l lease.Lease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	owner, id, rev, found, err := a.lookupLocked(ctx, l.Key)
	if err != nil {
		return fmt.Errorf("etcdlease: release get: %w", err)
	}
	if !found || owner != l.Owner || rev != l.Epoch {
		return lease.ErrStale
	}
	if _, err := a.revoke(ctx, id); err != nil {
		return classifyRevokeError(err)
	}
	return nil
}

// Watch 监听授权变化。
func (a *Assigner) Watch(ctx context.Context) (<-chan lease.Assignment, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ch := make(chan lease.Assignment, 16)
	wch := a.client.Watch(ctx, a.prefix, clientv3.WithPrefix())
	go func() {
		defer close(ch)
		for wr := range wch {
			if wr.Err() != nil {
				return
			}
			for _, ev := range wr.Events {
				key := strings.TrimPrefix(string(ev.Kv.Key), a.prefix)
				if ev.Type == clientv3.EventTypeDelete {
					select {
					case ch <- lease.Assignment{Key: key}:
					default:
					}
					continue
				}
				owner, _, err := parseValue(string(ev.Kv.Value))
				if err != nil {
					continue
				}
				select {
				case ch <- lease.Assignment{Key: key, Owner: owner, Epoch: uint64(ev.Kv.CreateRevision)}:
				default:
				}
			}
		}
	}()
	return ch, nil
}

// Close 关闭自建 client。
func (a *Assigner) Close() error {
	if a.owns {
		return a.client.Close()
	}
	return nil
}

// parseValue 解析既有 "owner|leaseID" 值；owner 不能为空，且 leaseID 必须为
// 十进制整数，因此含 '|' 的历史歧义值（如 "a|b|123"）会被拒绝（#889）。
func parseValue(raw string) (string, clientv3.LeaseID, error) {
	parts := strings.SplitN(raw, "|", 2)
	if len(parts) != 2 || parts[0] == "" {
		return "", 0, errors.New("etcdlease: invalid value")
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return "", 0, err
	}
	return parts[0], clientv3.LeaseID(id), nil
}
