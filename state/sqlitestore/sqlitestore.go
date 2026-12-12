// Package sqlitestore 提供 v2 的单文件 SQLite StateStore。
//
// 与 filestore 的全量重写不同，每次 Put 只更新一行，适合 ACL/权限/欢迎词
// 等 key 数量较大的持久化状态；HA 模式仍应使用 redisstore。
package sqlitestore

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "github.com/glebarez/go-sqlite"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// Config 是 SQLite 状态库配置。
type Config struct {
	// Path 是数据库文件路径；父目录会自动创建。
	Path string
	// BusyTimeout 是写锁等待时间；默认 5s。
	BusyTimeout time.Duration
}

// Store 是基于 SQLite 的 state.Store。
type Store struct {
	db *sql.DB
}

// Open 打开/创建状态库。
func Open(cfg Config) (*Store, error) {
	if cfg.Path == "" {
		return nil, errors.New("sqlitestore: path is required")
	}
	if dir := filepath.Dir(cfg.Path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("sqlitestore: mkdir: %w", err)
		}
	}
	if cfg.BusyTimeout <= 0 {
		cfg.BusyTimeout = 5 * time.Second
	}
	db, err := sql.Open("sqlite", cfg.Path)
	if err != nil {
		return nil, fmt.Errorf("sqlitestore: open: %w", err)
	}
	// SQLite 写是串行的；单连接避免 database/sql 多连接下的 SQLITE_BUSY。
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	pragmas := []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA synchronous=NORMAL",
		fmt.Sprintf("PRAGMA busy_timeout=%d", cfg.BusyTimeout.Milliseconds()),
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("sqlitestore: %s: %w", p, err)
		}
	}
	if _, err := db.Exec(`
CREATE TABLE IF NOT EXISTS state (
	namespace  TEXT NOT NULL,
	key        TEXT NOT NULL,
	value      BLOB NOT NULL,
	expires_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (namespace, key)
);
CREATE INDEX IF NOT EXISTS state_expires_idx ON state(expires_at);
`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlitestore: schema: %w", err)
	}
	return &Store{db: db}, nil
}

// Close 关闭数据库。
func (s *Store) Close() error { return s.db.Close() }

// Get 实现 state.Store。
func (s *Store) Get(ctx context.Context, namespace, key string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var (
		value     []byte
		expiresAt int64
	)
	err := s.db.QueryRowContext(ctx,
		"SELECT value, expires_at FROM state WHERE namespace = ? AND key = ?",
		namespace, key,
	).Scan(&value, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, state.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if expired(expiresAt, time.Now()) {
		_, _ = s.db.ExecContext(ctx, "DELETE FROM state WHERE namespace = ? AND key = ?", namespace, key)
		return nil, state.ErrNotFound
	}
	return append([]byte(nil), value...), nil
}

// Put 实现 state.Store。
func (s *Store) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if namespace == "" {
		return errors.New("sqlitestore: namespace is required")
	}
	expiresAt := int64(0)
	if ttl := state.TTL(opts...); ttl > 0 {
		expiresAt = time.Now().Add(ttl).UnixNano()
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO state(namespace, key, value, expires_at) VALUES(?, ?, ?, ?)
ON CONFLICT(namespace, key) DO UPDATE SET value = excluded.value, expires_at = excluded.expires_at`,
		namespace, key, append([]byte(nil), value...), expiresAt)
	return err
}

// CAS 实现 state.Store；old 为 nil 表示仅当 key 不存在时创建。
func (s *Store) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	var (
		value     []byte
		expiresAt int64
	)
	err = tx.QueryRowContext(ctx,
		"SELECT value, expires_at FROM state WHERE namespace = ? AND key = ?",
		namespace, key,
	).Scan(&value, &expiresAt)
	ok := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if ok && expired(expiresAt, time.Now()) {
		if _, err := tx.ExecContext(ctx, "DELETE FROM state WHERE namespace = ? AND key = ?", namespace, key); err != nil {
			return false, err
		}
		ok = false
	}
	if old == nil {
		if ok {
			return false, nil
		}
	} else if !ok || !bytes.Equal(value, old) {
		return false, nil
	}
	if ok {
		_, err = tx.ExecContext(ctx,
			"UPDATE state SET value = ?, expires_at = ? WHERE namespace = ? AND key = ?",
			append([]byte(nil), new...), expiresAt, namespace, key)
	} else {
		_, err = tx.ExecContext(ctx,
			"INSERT INTO state(namespace, key, value, expires_at) VALUES(?, ?, ?, 0)",
			namespace, key, append([]byte(nil), new...))
	}
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// Delete 实现 state.Store。
func (s *Store) Delete(ctx context.Context, namespace, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, "DELETE FROM state WHERE namespace = ? AND key = ?", namespace, key)
	return err
}

// List 实现 state.Store。
func (s *Store) List(ctx context.Context, namespace, prefix string, limit int) ([]state.KV, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := time.Now().UnixNano()
	limitSQL := int64(-1)
	if limit > 0 {
		limitSQL = int64(limit)
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT key, value FROM state
WHERE namespace = ? AND (expires_at = 0 OR expires_at > ?)
  AND substr(key, 1, ?) = ?
ORDER BY key LIMIT ?`,
		namespace, now, len(prefix), prefix, limitSQL)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []state.KV
	for rows.Next() {
		var (
			key   string
			value []byte
		)
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		out = append(out, state.KV{Key: key, Value: append([]byte(nil), value...)})
	}
	return out, rows.Err()
}

func expired(expiresAt int64, now time.Time) bool {
	return expiresAt > 0 && expiresAt <= now.UnixNano()
}
