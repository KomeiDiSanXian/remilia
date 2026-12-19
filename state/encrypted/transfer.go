package encrypted

import (
	"context"
	"fmt"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// Namespaces 实现 state.Exporter：委托底层存储枚举 namespace。
func (s *Store) ListNamespaces(ctx context.Context) ([]string, error) {
	if s == nil || s.inner == nil {
		return nil, fmt.Errorf("state/encrypted: store is nil")
	}
	exp, ok := s.inner.(state.Exporter)
	if !ok {
		return nil, fmt.Errorf("%w: %T does not implement state.Exporter", state.ErrUnsupportedOperation, s.inner)
	}
	return exp.ListNamespaces(ctx)
}

// ExportNamespace 实现 state.Exporter：导出解密后的明文记录与原始过期时间。
func (s *Store) ExportNamespace(ctx context.Context, namespace string) ([]state.Entry, error) {
	if s == nil || s.inner == nil {
		return nil, fmt.Errorf("state/encrypted: store is nil")
	}
	exp, ok := s.inner.(state.Exporter)
	if !ok {
		return nil, fmt.Errorf("%w: %T does not implement state.Exporter", state.ErrUnsupportedOperation, s.inner)
	}
	raw, err := exp.ExportNamespace(ctx, namespace)
	if err != nil {
		return nil, err
	}
	out := make([]state.Entry, 0, len(raw))
	for _, item := range raw {
		plain, err := s.open(item.Value, s.allow)
		if err != nil {
			return nil, fmt.Errorf("state/encrypted: export %s/%s: %w", item.Namespace, item.Key, err)
		}
		out = append(out, state.Entry{
			Namespace: item.Namespace,
			Key:       item.Key,
			Value:     plain,
			ExpiresAt: item.ExpiresAt,
		})
	}
	return out, nil
}

// ReplaceScope 实现 state.Replacer：先把全部明文加密，再委托底层存储原子替换。
func (s *Store) ReplaceScope(ctx context.Context, prefix string, entries []state.Entry) error {
	if s == nil || s.inner == nil {
		return fmt.Errorf("state/encrypted: store is nil")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	rep, ok := s.inner.(state.Replacer)
	if !ok {
		return fmt.Errorf("%w: %T does not implement state.Replacer", state.ErrUnsupportedOperation, s.inner)
	}
	items, err := state.ValidateEntries(prefix, entries)
	if err != nil {
		return err
	}
	sealed := make([]state.Entry, 0, len(items))
	for _, item := range items {
		blob, err := s.seal(state.CloneValue(item.Value))
		if err != nil {
			return err
		}
		sealed = append(sealed, state.Entry{
			Namespace: item.Namespace,
			Key:       item.Key,
			Value:     blob,
			ExpiresAt: item.ExpiresAt,
		})
	}
	return rep.ReplaceScope(ctx, prefix, sealed)
}

var (
	_ state.Exporter = (*Store)(nil)
	_ state.Replacer = (*Store)(nil)
)
