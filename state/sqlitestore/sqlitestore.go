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

const (
	// listSweepLimit 限制单次 List 顺带清理的过期行数，避免大 namespace 的写放大。
	listSweepLimit = 128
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
	// now 用于 TTL 计算；生产固定为 time.Now，测试可在包内注入确定性时钟。
	now func() time.Time
	// beforeExpiryCleanup 仅测试使用：Get 读取到过期行后、执行清理前调用；
	// 生产保持 nil，用于确定性复现读取与清理之间的并发写入交错（#887）。
	beforeExpiryCleanup func()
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
	return &Store{db: db, now: time.Now}, nil
}

// Close 关闭数据库。
func (s *Store) Close() error { return s.db.Close() }

// Get 实现 state.Store。
func (s *Store) Get(ctx context.Context, namespace, key string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := state.ValidateKey(namespace, key); err != nil {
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
	if expired(expiresAt, s.now()) {
		if s.beforeExpiryCleanup != nil {
			s.beforeExpiryCleanup()
		}
		// 修复 #887：只删除本次读到的过期行。并发 Put 可能已写入新值/新 TTL，
		// 无条件按 key 删除会误删新值；条件删除失败（busy/locked/canceled）必须上抛。
		if _, err := s.db.ExecContext(ctx, `
DELETE FROM state
WHERE namespace = ? AND key = ? AND expires_at = ? AND value = ?`,
			namespace, key, expiresAt, state.CloneValue(value)); err != nil {
			return nil, err
		}
		return nil, state.ErrNotFound
	}
	// value 列是 BLOB NOT NULL；空 blob 统一读成非 nil 空切片，Put(nil) 与 Put([]byte{}) 结果一致。
	return state.CloneValue(value), nil
}

// Put 实现 state.Store。
func (s *Store) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := state.ValidateKey(namespace, key); err != nil {
		return err
	}
	expiresAt := int64(0)
	if ttl := state.TTL(opts...); ttl > 0 {
		expiresAt = s.now().Add(ttl).UnixNano()
	}
	// 修复 #197：value 列是 BLOB NOT NULL，nil 必须归一化为空 blob，
	// 否则 SQLite 报 NOT NULL constraint failed，与 memory/file/redis 后端不一致。
	value = state.CloneValue(value)
	_, err := s.db.ExecContext(ctx, `
INSERT INTO state(namespace, key, value, expires_at) VALUES(?, ?, ?, ?)
ON CONFLICT(namespace, key) DO UPDATE SET value = excluded.value, expires_at = excluded.expires_at`,
		namespace, key, value, expiresAt)
	return err
}

// CAS 实现 state.Store；old 为 nil 表示仅当 key 不存在时创建。
func (s *Store) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	return s.cas(ctx, namespace, key, old, new, 0)
}

// CASWithTTL 实现 state.TTLCAS：CAS 成功时用 ttl 刷新过期时间（修复 #279）。
// ttl <= 0 时保留当前 TTL，与 CAS 行为一致。
func (s *Store) CASWithTTL(ctx context.Context, namespace, key string, old, new []byte, ttl time.Duration) (bool, error) {
	return s.cas(ctx, namespace, key, old, new, ttl)
}

func (s *Store) cas(ctx context.Context, namespace, key string, old, new []byte, ttl time.Duration) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := state.ValidateKey(namespace, key); err != nil {
		return false, err
	}
	// 新值同样归一化为空 blob，保持与 Put 一致（修复 #197）。
	new = state.CloneValue(new)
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
	if ok && expired(expiresAt, s.now()) {
		if _, err := tx.ExecContext(ctx, `
DELETE FROM state
WHERE namespace = ? AND key = ? AND expires_at = ? AND value = ?`,
			namespace, key, expiresAt, state.CloneValue(value)); err != nil {
			return false, err
		}
		ok = false
		// 过期行已清理；未指定新 TTL 时新写入的值必须按无过期（expires_at=0）处理，
		// 不能沿用刚删除的过期时间戳。
		expiresAt = 0
	}
	if old == nil {
		if ok {
			return false, nil
		}
	} else if !ok || !bytes.Equal(value, old) {
		return false, nil
	}
	if ttl > 0 {
		// 修复 #279：Save 的 CAS 必须同时刷新 TTL，否则活跃会话会在 Begin 后
		// 固定 TTL 到期，行为与旧 Put(WithTTL) 不一致。
		expiresAt = s.now().Add(ttl).UnixNano()
	}
	if ok {
		_, err = tx.ExecContext(ctx,
			"UPDATE state SET value = ?, expires_at = ? WHERE namespace = ? AND key = ?",
			new, expiresAt, namespace, key)
	} else {
		_, err = tx.ExecContext(ctx,
			"INSERT INTO state(namespace, key, value, expires_at) VALUES(?, ?, ?, ?)",
			namespace, key, new, expiresAt)
	}
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// DeleteIf 实现 state.CondDelete：仅当当前值等于 old 时才删除（修复 #279）。
func (s *Store) DeleteIf(ctx context.Context, namespace, key string, old []byte) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := state.ValidateKey(namespace, key); err != nil {
		return false, err
	}
	res, err := s.db.ExecContext(ctx, `
DELETE FROM state
WHERE namespace = ? AND key = ? AND value = ? AND (expires_at = 0 OR expires_at > ?)`,
		namespace, key, state.CloneValue(old), s.now().UnixNano())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// Delete 实现 state.Store。
func (s *Store) Delete(ctx context.Context, namespace, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := state.ValidateKey(namespace, key); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, "DELETE FROM state WHERE namespace = ? AND key = ?", namespace, key)
	return err
}

// List 实现 state.Store。
//
// 修复 #195：查询前顺带删除该 namespace 已过期的行（单次最多 listSweepLimit 行），
// 避免只读路径导致 SQLite 文件和扫描范围无限增长。
// 修复 #209：substr 的第三个参数按字符计数，必须用 length(prefix) 而不是 len(prefix)
// 的字节长度，否则中文等非 ASCII 前缀会被截断而查不到任何行。
func (s *Store) List(ctx context.Context, namespace, prefix string, limit int) ([]state.KV, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := state.ValidateNamespace(namespace); err != nil {
		return nil, err
	}
	now := s.now().UnixNano()
	if _, err := s.db.ExecContext(ctx, `
DELETE FROM state WHERE rowid IN (
	SELECT rowid FROM state
	WHERE namespace = ? AND expires_at > 0 AND expires_at <= ?
	LIMIT ?
)`, namespace, now, listSweepLimit); err != nil {
		return nil, err
	}
	limitSQL := int64(-1)
	if limit > 0 {
		limitSQL = int64(limit)
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT key, value FROM state
WHERE namespace = ? AND (expires_at = 0 OR expires_at > ?)
  AND substr(key, 1, length(?)) = ?
ORDER BY key LIMIT ?`,
		namespace, now, prefix, prefix, limitSQL)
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
		out = append(out, state.KV{Key: key, Value: state.CloneValue(value)})
	}
	return out, rows.Err()
}

func expired(expiresAt int64, now time.Time) bool {
	return expiresAt > 0 && expiresAt <= now.UnixNano()
}
