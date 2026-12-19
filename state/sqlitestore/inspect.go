package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// InspectInfo 是 SQLite 状态库的只读健康快照。
type InspectInfo struct {
	Exists      bool     `json:"exists"`
	IntegrityOK bool     `json:"integrity_ok"`
	Integrity   []string `json:"integrity,omitempty"`
	Rows        int64    `json:"rows"`
	LiveRows    int64    `json:"live_rows"`
	Namespaces  int64    `json:"namespaces"`
	SchemaOK    bool     `json:"schema_ok"`
}

// InspectFile 以只读模式（mode=ro）打开 SQLite 数据库执行 PRAGMA integrity_check
// 并统计行/namespace 数；不会创建文件、-wal/-shm 或修改数据库内容。
func InspectFile(ctx context.Context, path string) (InspectInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(path) == "" {
		return InspectInfo{}, errors.New("sqlitestore: path is required")
	}
	if _, err := os.Stat(path); err != nil {
		return InspectInfo{}, err
	}
	dsn := "file:" + strings.ReplaceAll(path, "\\", "/") + "?mode=ro&immutable=1"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return InspectInfo{}, fmt.Errorf("sqlitestore: inspect open: %w", err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if _, err := db.ExecContext(ctx, "PRAGMA busy_timeout=5000"); err != nil {
		return InspectInfo{}, fmt.Errorf("sqlitestore: inspect busy_timeout: %w", err)
	}
	info := InspectInfo{Exists: true}
	rows, err := db.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return info, fmt.Errorf("sqlitestore: integrity_check: %w", err)
	}
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			_ = rows.Close()
			return info, fmt.Errorf("sqlitestore: integrity_check scan: %w", err)
		}
		info.Integrity = append(info.Integrity, line)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return info, fmt.Errorf("sqlitestore: integrity_check rows: %w", err)
	}
	_ = rows.Close()
	if len(info.Integrity) == 1 && info.Integrity[0] == "ok" {
		info.IntegrityOK = true
	}
	var hasTable int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='state'").Scan(&hasTable); err != nil {
		return info, fmt.Errorf("sqlitestore: schema check: %w", err)
	}
	info.SchemaOK = hasTable == 1
	if info.SchemaOK {
		now := time.Now().UnixNano()
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*), COUNT(DISTINCT namespace) FROM state").Scan(&info.Rows, &info.Namespaces); err != nil {
			return info, fmt.Errorf("sqlitestore: count rows: %w", err)
		}
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM state WHERE expires_at = 0 OR expires_at > ?", now).Scan(&info.LiveRows); err != nil {
			return info, fmt.Errorf("sqlitestore: count live rows: %w", err)
		}
	}
	return info, nil
}
