package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// Namespaces 实现 state.Exporter。
func (s *Store) ListNamespaces(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := s.now().UnixNano()
	rows, err := s.db.QueryContext(ctx, `
SELECT DISTINCT namespace FROM state
WHERE expires_at = 0 OR expires_at > ?
ORDER BY namespace`, now)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var ns string
		if err := rows.Scan(&ns); err != nil {
			return nil, err
		}
		out = append(out, ns)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}

// ExportNamespace 实现 state.Exporter。
func (s *Store) ExportNamespace(ctx context.Context, namespace string) ([]state.Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := state.ValidateNamespace(namespace); err != nil {
		return nil, err
	}
	now := s.now().UnixNano()
	rows, err := s.db.QueryContext(ctx, `
SELECT key, value, expires_at FROM state
WHERE namespace = ? AND (expires_at = 0 OR expires_at > ?)
ORDER BY key`, namespace, now)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []state.Entry
	for rows.Next() {
		var (
			key       string
			value     []byte
			expiresAt int64
		)
		if err := rows.Scan(&key, &value, &expiresAt); err != nil {
			return nil, err
		}
		item := state.Entry{
			Namespace: namespace,
			Key:       key,
			Value:     state.CloneValue(value),
		}
		if expiresAt > 0 {
			t := time.Unix(0, expiresAt).UTC()
			item.ExpiresAt = &t
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// ReplaceScope 实现 state.Replacer：单事务删除并重建 scope 前缀内的记录，
// 任何错误/取消都会回滚，旧数据保持不变。
func (s *Store) ReplaceScope(ctx context.Context, prefix string, entries []state.Entry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	items, err := state.ValidateEntries(prefix, entries)
	if err != nil {
		return err
	}
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if prefix == "" {
		if _, err := tx.ExecContext(ctx, "DELETE FROM state"); err != nil {
			return err
		}
	} else {
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM state WHERE substr(namespace, 1, length(?)) = ?", prefix, prefix); err != nil {
			return err
		}
	}
	stmt, err := tx.PrepareContext(ctx, "INSERT INTO state(namespace, key, value, expires_at) VALUES(?, ?, ?, ?)")
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	expected := 0
	for _, item := range items {
		if item.Expired(now) {
			continue
		}
		expiresAt := int64(0)
		if item.ExpiresAt != nil {
			expiresAt = item.ExpiresAt.UTC().UnixNano()
		}
		if _, err := stmt.ExecContext(ctx, item.Namespace, item.Key, state.CloneValue(item.Value), expiresAt); err != nil {
			return err
		}
		expected++
	}
	var got int
	if prefix == "" {
		err = tx.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM state WHERE expires_at = 0 OR expires_at > ?", now.UnixNano()).Scan(&got)
	} else {
		err = tx.QueryRowContext(ctx, `
SELECT COUNT(*) FROM state
WHERE substr(namespace, 1, length(?)) = ? AND (expires_at = 0 OR expires_at > ?)`,
			prefix, prefix, now.UnixNano()).Scan(&got)
	}
	if err != nil {
		return fmt.Errorf("sqlitestore: verify replacement: %w", err)
	}
	if got != expected {
		return fmt.Errorf("sqlitestore: replacement verification count=%d want=%d", got, expected)
	}
	if err := tx.Commit(); err != nil {
		if errors.Is(err, sql.ErrTxDone) {
			return err
		}
		return err
	}
	return nil
}

var (
	_ state.Exporter = (*Store)(nil)
	_ state.Replacer = (*Store)(nil)
)
