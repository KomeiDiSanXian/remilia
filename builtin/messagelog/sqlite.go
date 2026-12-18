package messagelog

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
)

// sqliteSchema 是消息与附件两张表；附件单独建表，删除消息时可一并清理元数据。
const sqliteSchema = `
CREATE TABLE IF NOT EXISTS messages (
	id        INTEGER PRIMARY KEY AUTOINCREMENT,
	ts        INTEGER NOT NULL,
	event_id  TEXT NOT NULL DEFAULT '',
	native_id TEXT NOT NULL DEFAULT '',
	chat_id   TEXT NOT NULL DEFAULT '',
	user_id   TEXT NOT NULL DEFAULT '',
	kind      TEXT NOT NULL DEFAULT '',
	direction TEXT NOT NULL DEFAULT 'in',
	text      TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS messages_event_idx ON messages(event_id) WHERE event_id <> '';
CREATE INDEX IF NOT EXISTS messages_chat_time_idx ON messages(chat_id, ts);
CREATE INDEX IF NOT EXISTS messages_user_time_idx ON messages(user_id, ts);
CREATE INDEX IF NOT EXISTS messages_time_idx ON messages(ts);
CREATE TABLE IF NOT EXISTS attachments (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	message_id INTEGER NOT NULL,
	event_id   TEXT NOT NULL DEFAULT '',
	type       TEXT NOT NULL DEFAULT '',
	url        TEXT NOT NULL DEFAULT '',
	mime       TEXT NOT NULL DEFAULT '',
	name       TEXT NOT NULL DEFAULT '',
	size       INTEGER NOT NULL DEFAULT 0,
	media_id   TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS attachments_message_idx ON attachments(message_id);
CREATE INDEX IF NOT EXISTS attachments_event_idx ON attachments(event_id);
`

// sqliteStore 是单文件 SQLite 后端。
type sqliteStore struct {
	db        *sql.DB
	retention int
	now       func() time.Time
}

// newSQLiteStore 打开/创建 SQLite 数据库并建表。
func newSQLiteStore(path string, retention int, now func() time.Time) (*sqliteStore, error) {
	if path == "" {
		return nil, errors.New("messagelog: sqlite path is required")
	}
	if retention <= 0 {
		retention = defaultRetentionDays
	}
	if now == nil {
		now = time.Now
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("messagelog: mkdir: %w", err)
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("messagelog: sqlite open: %w", err)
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
			return nil, fmt.Errorf("messagelog: %s: %w", pragma, err)
		}
	}
	if _, err := db.Exec(sqliteSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("messagelog: sqlite schema: %w", err)
	}
	return &sqliteStore{db: db, retention: retention, now: now}, nil
}

// sqliteInsertMessage / sqliteInsertAttachment 复用同一份 SQL，避免每次拼接。
const (
	sqliteInsertMessage = `
INSERT OR IGNORE INTO messages(ts, event_id, native_id, chat_id, user_id, kind, direction, text)
VALUES(?, ?, ?, ?, ?, ?, ?, ?)`
	sqliteInsertAttachment = `
INSERT INTO attachments(message_id, event_id, type, url, mime, name, size, media_id)
VALUES(?, ?, ?, ?, ?, ?, ?, ?)`
)

// Append 实现 historyStore；event_id 非空时重复写入是幂等的。
func (s *sqliteStore) Append(ctx context.Context, rec record) error {
	if rec.Direction == "" {
		rec.Direction = directionIn
	}
	// 落盘前统一脱敏正文与附件元数据中的一次性码和凭据。
	rec = redactRecord(rec)
	args := []any{
		rec.Time.UTC().UnixNano(), rec.EventID, rec.NativeID, rec.ChatID,
		rec.UserID, rec.Kind, rec.Direction, rec.Text,
	}
	if len(rec.Attachments) == 0 {
		// 无附件时单条 INSERT 本身即原子，省掉一次事务往返。
		_, err := s.db.ExecContext(ctx, sqliteInsertMessage, args...)
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, sqliteInsertMessage, args...)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		// 同一 event_id 的重复写入：消息已存在，附件也随之存在。
		return tx.Commit()
	}
	messageID, err := res.LastInsertId()
	if err != nil {
		return err
	}
	for _, att := range rec.Attachments {
		if _, err := tx.ExecContext(ctx, sqliteInsertAttachment,
			messageID, rec.EventID, att.Type, att.URL, att.MIME, att.Name, att.Size, att.MediaID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type storedMessage struct {
	id     int64
	record record
}

// Tail 实现 historyStore：返回 UTC 今日最新 n 条（时间升序）。
func (s *sqliteStore) Tail(ctx context.Context, n int) ([]record, error) {
	if n <= 0 {
		n = defaultQueryLimit
	}
	if n > maxQueryLimit {
		n = maxQueryLimit
	}
	day := startOfDay(s.now())
	rows, err := s.db.QueryContext(ctx, `
SELECT id, ts, event_id, native_id, chat_id, user_id, kind, direction, text
FROM messages
WHERE ts >= ? AND ts < ?
ORDER BY ts DESC, id DESC
LIMIT ?`, day.UnixNano(), day.AddDate(0, 0, 1).UnixNano(), n)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	msgs, err := scanMessages(rows)
	if err != nil {
		return nil, err
	}
	// 单连接池下必须显式关闭结果集，否则后续 loadAttachments 会等待唯一连接。
	if err := rows.Close(); err != nil {
		return nil, err
	}
	// SQL 取的是最新 n 条（降序），展示与 Query 一致改为升序。
	slices.Reverse(msgs)
	if err := s.loadAttachments(ctx, msgs); err != nil {
		return nil, err
	}
	return recordsOf(msgs), nil
}

// Query 实现 historyStore：结果按时间升序，最多 f.Limit 条。
func (s *sqliteStore) Query(ctx context.Context, f queryFilter) ([]record, error) {
	f = f.normalize(s.now(), s.retention)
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
	if f.EventID != "" {
		where = append(where, "event_id = ?")
		args = append(args, f.EventID)
	}
	if !f.Since.IsZero() {
		where = append(where, "ts >= ?")
		args = append(args, f.Since.UTC().UnixNano())
	}
	if !f.Until.IsZero() {
		where = append(where, "ts < ?")
		args = append(args, f.Until.UTC().UnixNano())
	}
	query := `SELECT id, ts, event_id, native_id, chat_id, user_id, kind, direction, text FROM messages`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY ts DESC, id DESC"
	if f.Keyword == "" {
		// 无关键词时由 SQL 直接截断；有关键词时在 Go 侧做 Unicode 大小写不敏感匹配，
		// 命中满 limit 即停止扫描（SQLite lower() 只处理 ASCII，不能保证一致）。
		query += " LIMIT ?"
		args = append(args, f.Limit)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	msgs := make([]storedMessage, 0, f.Limit)
	keyword := strings.ToLower(f.Keyword)
	for rows.Next() {
		msg, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		if keyword != "" && !strings.Contains(strings.ToLower(msg.record.Text), keyword) {
			continue
		}
		msgs = append(msgs, msg)
		if len(msgs) >= f.Limit {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 单连接池下必须显式关闭结果集，否则后续 loadAttachments 会等待唯一连接。
	if err := rows.Close(); err != nil {
		return nil, err
	}
	slices.Reverse(msgs)
	if err := s.loadAttachments(ctx, msgs); err != nil {
		return nil, err
	}
	return recordsOf(msgs), nil
}

// Stats 实现 historyStore。
func (s *sqliteStore) Stats(ctx context.Context, f statsFilter) (historyStats, error) {
	f = f.normalize(s.now(), s.retention)
	cutoff := f.Since.UTC().UnixNano()
	out := historyStats{}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE ts >= ?`, cutoff).Scan(&out.Total); err != nil {
		return historyStats{}, err
	}
	var err error
	out.Days, err = s.dayCounts(ctx, cutoff)
	if err != nil {
		return historyStats{}, err
	}
	out.Chats, err = s.topCounts(ctx, "chat_id", cutoff, f.Top)
	if err != nil {
		return historyStats{}, err
	}
	out.Users, err = s.topCounts(ctx, "user_id", cutoff, f.Top)
	if err != nil {
		return historyStats{}, err
	}
	if f.Words {
		out.Words, err = s.topWords(ctx, cutoff, f.Top)
		if err != nil {
			return historyStats{}, err
		}
	}
	return out, nil
}

// dayCounts 按 UTC 日期聚合，返回日期升序的最近 maxStatsDays 天。
func (s *sqliteStore) dayCounts(ctx context.Context, cutoff int64) ([]countRow, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT date(ts / 1000000000, 'unixepoch') AS day, COUNT(*) AS n
FROM messages WHERE ts >= ?
GROUP BY day ORDER BY day DESC LIMIT ?`, cutoff, maxStatsDays)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []countRow
	for rows.Next() {
		var row countRow
		if err := rows.Scan(&row.ID, &row.Count); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.Reverse(out)
	return out, nil
}

func (s *sqliteStore) topCounts(ctx context.Context, column string, cutoff int64, limit int) ([]countRow, error) {
	// column 只来自本包内的常量，不接受外部输入。
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
SELECT %s, COUNT(*) AS n FROM messages WHERE ts >= ?
GROUP BY %s ORDER BY n DESC, %s ASC LIMIT ?`, column, column, column), cutoff, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []countRow
	for rows.Next() {
		var row countRow
		if err := rows.Scan(&row.ID, &row.Count); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// topWords 逐行读取存储的文本并在 Go 侧分词计数；结果与 JSONL 后端一致。
func (s *sqliteStore) topWords(ctx context.Context, cutoff int64, limit int) ([]countRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT text FROM messages WHERE ts >= ? ORDER BY ts, id`, cutoff)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	words := make(map[string]int)
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			return nil, err
		}
		addWordCounts(words, text)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return topCounts(words, limit), nil
}

// Cleanup 实现 historyStore：同一事务删除旧附件元数据与消息行。
func (s *sqliteStore) Cleanup(ctx context.Context, cutoff time.Time) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	cut := cutoff.UTC().UnixNano()
	if _, err := tx.ExecContext(ctx, `
DELETE FROM attachments WHERE message_id IN (SELECT id FROM messages WHERE ts < ?)`, cut); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE ts < ?`, cut)
	if err != nil {
		return 0, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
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

func (s *sqliteStore) loadAttachments(ctx context.Context, msgs []storedMessage) error {
	if len(msgs) == 0 {
		return nil
	}
	args := make([]any, 0, len(msgs))
	for _, msg := range msgs {
		args = append(args, msg.id)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")
	rows, err := s.db.QueryContext(ctx, `
SELECT message_id, type, url, mime, name, size, media_id FROM attachments
WHERE message_id IN (`+placeholders+`) ORDER BY message_id, id`, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	byMessage := make(map[int64][]attachment, len(msgs))
	for rows.Next() {
		var (
			messageID int64
			att       attachment
		)
		if err := rows.Scan(&messageID, &att.Type, &att.URL, &att.MIME, &att.Name, &att.Size, &att.MediaID); err != nil {
			return err
		}
		byMessage[messageID] = append(byMessage[messageID], att)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range msgs {
		msgs[i].record.Attachments = byMessage[msgs[i].id]
	}
	return nil
}

func scanMessages(rows *sql.Rows) ([]storedMessage, error) {
	out := make([]storedMessage, 0, 8)
	for rows.Next() {
		msg, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, msg)
	}
	return out, rows.Err()
}

func scanMessage(rows *sql.Rows) (storedMessage, error) {
	var (
		msg storedMessage
		ts  int64
	)
	if err := rows.Scan(&msg.id, &ts, &msg.record.EventID, &msg.record.NativeID,
		&msg.record.ChatID, &msg.record.UserID, &msg.record.Kind,
		&msg.record.Direction, &msg.record.Text); err != nil {
		return storedMessage{}, err
	}
	msg.record.Time = time.Unix(0, ts).UTC()
	return msg, nil
}

func recordsOf(msgs []storedMessage) []record {
	out := make([]record, 0, len(msgs))
	for _, msg := range msgs {
		out = append(out, msg.record)
	}
	return out
}
