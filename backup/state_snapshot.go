package backup

import (
	"context"
	"errors"
	"fmt"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// SnapshotState 从 state.Store 读取给定 namespaces 的全部记录（#627）。
//
// 该能力从 legacy secret/backup 迁移到 backup 包，避免 secret/backup
// 反向依赖 state 形成 state <-> secret 组级循环。
func SnapshotState(ctx context.Context, store state.Store, namespaces []string) ([]StateRecord, error) {
	if store == nil {
		return nil, errors.New("backup: state store is required")
	}
	var out []StateRecord
	for _, ns := range namespaces {
		if err := state.ValidateNamespace(ns); err != nil {
			return nil, err
		}
		items, err := store.List(ctx, ns, "", 0)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			out = append(out, StateRecord{
				Namespace: ns,
				Key:       item.Key,
				Value:     state.CloneValue(item.Value),
			})
		}
	}
	return out, nil
}

// RestoreState 把解密后的记录写回 state.Store（Put 覆盖同 key，#627）。
func RestoreState(ctx context.Context, store state.Store, records []StateRecord) error {
	if store == nil {
		return errors.New("backup: state store is required")
	}
	for _, rec := range records {
		if err := store.Put(ctx, rec.Namespace, rec.Key, state.CloneValue(rec.Value)); err != nil {
			return fmt.Errorf("backup: restore state %s/%s: %w", rec.Namespace, rec.Key, err)
		}
	}
	return nil
}
