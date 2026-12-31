package backup

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// SnapshotState 从 state.Store 读取给定 namespaces 的全部存活记录（#627）。
//
// 使用 state.Exporter 导出并保留绝对过期时间 ExpiresAt；后端导出契约已跳过
// 已过期记录。不支持 state.Exporter 的 Store 返回 state.ErrUnsupportedOperation，
// 不再回退到会丢失 TTL 的 List（#922）。
//
// 该能力从 legacy secret/backup 迁移到 backup 包，避免 secret/backup
// 反向依赖 state 形成 state <-> secret 组级循环。
func SnapshotState(ctx context.Context, store state.Store, namespaces []string) ([]StateRecord, error) {
	if store == nil {
		return nil, errors.New("backup: state store is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	exp, ok := store.(state.Exporter)
	if !ok {
		return nil, fmt.Errorf("%w: %T does not implement state.Exporter", state.ErrUnsupportedOperation, store)
	}
	var out []StateRecord
	seenNS := make(map[string]struct{}, len(namespaces))
	for _, ns := range namespaces {
		if err := state.ValidateNamespace(ns); err != nil {
			return nil, err
		}
		if _, dup := seenNS[ns]; dup {
			continue
		}
		seenNS[ns] = struct{}{}
		items, err := exp.ExportNamespace(ctx, ns)
		if err != nil {
			return nil, fmt.Errorf("backup: export state namespace %q: %w", ns, err)
		}
		for _, item := range items {
			if item.Namespace != ns {
				return nil, fmt.Errorf("backup: exporter returned namespace %q while exporting %q", item.Namespace, ns)
			}
			if err := state.ValidateKey(item.Namespace, item.Key); err != nil {
				return nil, err
			}
			rec := StateRecord{
				Namespace: item.Namespace,
				Key:       item.Key,
				Value:     state.CloneValue(item.Value),
			}
			if item.ExpiresAt != nil {
				t := item.ExpiresAt.UTC()
				rec.ExpiresAt = &t
			}
			out = append(out, rec)
		}
	}
	return out, nil
}

// RestoreState 把解密后的记录写回 state.Store（Put 覆盖同 key，#627）。
//
// 带 ExpiresAt 的记录按剩余 TTL 写入（WithTTL）；已过期记录（ExpiresAt <= now）
// 被跳过，不会复活到目标存储（#922）。
func RestoreState(ctx context.Context, store state.Store, records []StateRecord) error {
	if store == nil {
		return errors.New("backup: state store is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	now := time.Now().UTC()
	for _, rec := range records {
		if err := state.ValidateKey(rec.Namespace, rec.Key); err != nil {
			return fmt.Errorf("backup: restore state %s/%s: %w", rec.Namespace, rec.Key, err)
		}
		var opts []state.Opt
		if rec.ExpiresAt != nil {
			remaining := rec.ExpiresAt.UTC().Sub(now)
			if remaining <= 0 {
				// 已过期记录不复活；删除目标中可能残留的同 key 旧值。
				if err := store.Delete(ctx, rec.Namespace, rec.Key); err != nil {
					return fmt.Errorf("backup: delete expired state %s/%s: %w", rec.Namespace, rec.Key, err)
				}
				continue
			}
			opts = append(opts, state.WithTTL(remaining))
		}
		if err := store.Put(ctx, rec.Namespace, rec.Key, state.CloneValue(rec.Value), opts...); err != nil {
			return fmt.Errorf("backup: restore state %s/%s: %w", rec.Namespace, rec.Key, err)
		}
	}
	return nil
}
