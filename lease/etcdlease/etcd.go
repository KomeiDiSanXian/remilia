// Package etcdlease 用 etcd lease + txn 实现 strict 租约。
//
// epoch 使用 key 的 CreateRevision：每次接管都会创建新 key，revision 单调递增。
package etcdlease

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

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
	Owner       string
	Prefix      string
}

// Assigner 是 etcd 租约实现。
type Assigner struct {
	client *clientv3.Client
	owns   bool
	owner  string
	prefix string
}

// Open 连接 etcd。
func Open(ctx context.Context, cfg Config) (*Assigner, error) {
	if cfg.Owner == "" {
		return nil, errors.New("etcdlease: owner is required")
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
	return &Assigner{client: client, owns: owns, owner: cfg.Owner, prefix: cfg.Prefix}, nil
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

// Renew 续期；owner/epoch 不匹配返回 lease.ErrStale。
func (a *Assigner) Renew(ctx context.Context, l lease.Lease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	resp, err := a.client.Get(ctx, a.key(l.Key))
	if err != nil {
		return fmt.Errorf("etcdlease: renew get: %w", err)
	}
	if len(resp.Kvs) != 1 {
		return lease.ErrStale
	}
	owner, id, err := parseValue(string(resp.Kvs[0].Value))
	if err != nil || owner != l.Owner || uint64(resp.Kvs[0].CreateRevision) != l.Epoch {
		return lease.ErrStale
	}
	if _, err := a.client.KeepAliveOnce(ctx, id); err != nil {
		return lease.ErrStale
	}
	return nil
}

// Release 释放租约；owner/epoch 不匹配返回 lease.ErrStale。
func (a *Assigner) Release(ctx context.Context, l lease.Lease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	resp, err := a.client.Get(ctx, a.key(l.Key))
	if err != nil {
		return fmt.Errorf("etcdlease: release get: %w", err)
	}
	if len(resp.Kvs) != 1 {
		return lease.ErrStale
	}
	owner, id, err := parseValue(string(resp.Kvs[0].Value))
	if err != nil || owner != l.Owner || uint64(resp.Kvs[0].CreateRevision) != l.Epoch {
		return lease.ErrStale
	}
	if _, err := a.client.Revoke(ctx, id); err != nil {
		return lease.ErrStale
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

func parseValue(raw string) (string, clientv3.LeaseID, error) {
	parts := strings.SplitN(raw, "|", 2)
	if len(parts) != 2 {
		return "", 0, errors.New("etcdlease: invalid value")
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return "", 0, err
	}
	return parts[0], clientv3.LeaseID(id), nil
}
