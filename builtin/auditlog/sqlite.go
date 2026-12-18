package auditlog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	_ "github.com/glebarez/go-sqlite"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// sqliteSchema 是审计表；ts/user_id/action 建索引以支撑按时间/用户/动作查询。
const sqliteSchema = `
CREATE TABLE IF NOT EXISTS audit (
	id      INTEGER PRIMARY KEY AUTOINCREMENT,
	ts      INTEGER NOT NULL,
	user_id TEXT NOT NULL DEFAULT '',
	chat_id TEXT NOT NULL DEFAULT '',
	action  TEXT NOT NULL DEFAULT '',
	content TEXT NOT NULL DEFAULT '',
	account TEXT NOT NULL DEFAULT '',
	meta    TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS audit_time_idx ON audit(ts);
CREATE INDEX IF NOT EXISTS audit_user_idx ON audit(user_id, ts);
CREATE INDEX IF NOT EXISTS audit_chat_idx ON audit(chat_id, ts);
CREATE INDEX IF NOT EXISTS audit_action_idx ON audit(action, ts);
`

// sqliteStore 是单文件 SQLite 后端。
type sqliteStore struct {
	db *sql.DB
}

// newSQLiteStore 打开/创建审计数据库并建表。
func newSQLiteStore(path string) (*sqliteStore, error) {
	if path == "" {
		return nil, errors.New("auditlog: sqlite path is required")
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("auditlog: mkdir: %w", err)
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("auditlog: sqlite open: %w", err)
	}
	// SQLite 写是串行的；单连接避免 database/sql 多连接下的 SQLITE_BUSY。
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	pragmas := []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA synchronous=NORMAL",
		"PRAGMA busy_timeout=5000",
		"PRAGMA auto_vacuum=INCREMENTAL",
	}
	for _, pragma := range pragmas {
		if _, err := db.Exec(pragma); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("auditlog: %s: %w", pragma, err)
		}
	}
	if _, err := db.Exec(sqliteSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("auditlog: sqlite schema: %w", err)
	}
	return &sqliteStore{db: db}, nil
}

const sqliteInsert = `
INSERT INTO audit(ts, user_id, chat_id, action, content, account, meta)
VALUES(?, ?, ?, ?, ?, ?, ?)`

// Append 实现 auditStore。
func (s *sqliteStore) Append(ctx context.Context, rec Record) error {
	rec = redactRecord(rec)
	meta := ""
	if len(rec.Meta) > 0 {
		raw, err := jsonx.Marshal(rec.Meta)
		if err != nil {
			return fmt.Errorf("auditlog: marshal meta: %w", err)
		}
		meta = string(raw)
	}
	_, err := s.db.ExecContext(ctx, sqliteInsert,
		rec.Time.UTC().UnixNano(), rec.UserID, rec.ChatID, rec.Action, rec.Content, rec.Account, meta)
	return err
}

const sqliteColumns = `id, ts, user_id, chat_id, action, content, account, meta`

// Search 实现 auditStore：结果按时间升序，最多 f.Limit 条。
func (s *sqliteStore) Search(ctx context.Context, f Filter) ([]Record, error) {
	if f.Limit <= 0 {
		f.Limit = defaultQueryLimit
	}
	var (
		where []string
		args  []any
	)
	if f.ChatID != "" {
		where = append(where, "chat_id = ?")
		args = append(args, f.ChatID)
	}
	if f.UserID != "" {
		where = append(where, "user_id = ?")
		args = append(args, f.UserID)
	}
	if f.Action != "" {
		where = append(where, "action = ?")
		args = append(args, f.Action)
	}
	if !f.Since.IsZero() {
		where = append(where, "ts >= ?")
		args = append(args, f.Since.UTC().UnixNano())
	}
	if !f.Until.IsZero() {
		where = append(where, "ts < ?")
		args = append(args, f.Until.UTC().UnixNano())
	}
	query := `SELECT ` + sqliteColumns + ` FROM audit`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY ts DESC, id DESC"
	if f.Keyword == "" {
		// 无关键词时由 SQL 直接截断；有关键词时在 Go 侧做 Unicode
		// 大小写不敏感匹配（SQLite lower() 只处理 ASCII）。
		query += " LIMIT ?"
		args = append(args, f.Limit)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	recs := make([]Record, 0, f.Limit)
	keyword := strings.ToLower(f.Keyword)
	for rows.Next() {
		rec, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		if keyword != "" && !strings.Contains(strings.ToLower(rec.Content), keyword) {
			continue
		}
		recs = append(recs, rec)
		if len(recs) >= f.Limit {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// SQL 按时间降序取最新，展示与 Recent 一致改为升序。
	slices.Reverse(recs)
	return recs, nil
}

// Recent 实现 auditStore：返回最新 n 条（时间升序）。
func (s *sqliteStore) Recent(ctx context.Context, n int) ([]Record, error) {
	if n <= 0 {
		n = defaultQueryLimit
	}
	if n > maxQueryLimit {
		n = maxQueryLimit
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+sqliteColumns+` FROM audit ORDER BY ts DESC, id DESC LIMIT ?`, n)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	recs := make([]Record, 0, n)
	for rows.Next() {
		rec, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		recs = append(recs, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.Reverse(recs)
	return recs, nil
}

// Stats 实现 auditStore。
func (s *sqliteStore) Stats(ctx context.Context, since time.Time) (Stats, error) {
	cutoff := since.UTC().UnixNano()
	out := Stats{}
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM audit WHERE ts >= ?`, cutoff).Scan(&out.Total); err != nil {
		return Stats{}, err
	}
	var err error
	if out.Users, err = s.topCounts(ctx, "user_id", cutoff); err != nil {
		return Stats{}, err
	}
	if out.Actions, err = s.topCounts(ctx, "action", cutoff); err != nil {
		return Stats{}, err
	}
	if out.Chats, err = s.topCounts(ctx, "chat_id", cutoff); err != nil {
		return Stats{}, err
	}
	return out, nil
}

func (s *sqliteStore) topCounts(ctx context.Context, column string, cutoff int64) ([]Count, error) {
	// column 只来自本包内的常量，不接受外部输入。
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
SELECT %s, COUNT(*) AS n FROM audit WHERE ts >= ? AND %s <> ''
GROUP BY %s ORDER BY n DESC, %s ASC LIMIT ?`, column, column, column, column), cutoff, statsTop)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Count
	for rows.Next() {
		var row Count
		if err := rows.Scan(&row.ID, &row.Count); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// Cleanup 实现 auditStore：删除 cutoff 之前的行。
func (s *sqliteStore) Cleanup(ctx context.Context, cutoff time.Time) (int, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM audit WHERE ts < ?`, cutoff.UTC().UnixNano())
	if err != nil {
		return 0, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	// 尽力回收空闲页；失败不影响保留语义。
	if affected > 0 {
		_, _ = s.db.ExecContext(ctx, "PRAGMA incremental_vacuum(500)")
	}
	return int(affected), nil
}

// Close 实现 io.Closer。
func (s *sqliteStore) Close() error { return s.db.Close() }

func scanRecord(rows *sql.Rows) (Record, error) {
	var (
		rec Record
		id  int64
		ts  int64
		raw string
	)
	if err := rows.Scan(&id, &ts, &rec.UserID, &rec.ChatID,
		&rec.Action, &rec.Content, &rec.Account, &raw); err != nil {
		return Record{}, err
	}
	rec.Time = time.Unix(0, ts).UTC()
	if raw != "" {
		var meta map[string]any
		if err := jsonx.Unmarshal([]byte(raw), &meta); err == nil {
			rec.Meta = meta
		}
	}
	return rec, nil
}
