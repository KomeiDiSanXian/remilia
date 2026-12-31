package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// inspectSnapshotAttempts 是复制一致快照的最大尝试次数；live writer 持续写入时
	// 宁可返回明确的 busy 错误，也不能读取忽略 WAL 的残缺状态并误报健康（#887）。
	inspectSnapshotAttempts = 3
	inspectSnapshotFileName = "state.db"
)

// InspectInfo 是 SQLite 状态库的只读健康快照。
type InspectInfo struct {
	Integrity   []string `json:"integrity,omitempty"`
	Rows        int64    `json:"rows"`
	LiveRows    int64    `json:"live_rows"`
	Namespaces  int64    `json:"namespaces"`
	Exists      bool     `json:"exists"`
	IntegrityOK bool     `json:"integrity_ok"`
	SchemaOK    bool     `json:"schema_ok"`
}

// inspectHooks 仅测试使用，用于确定性注入快照复制期间的源库变化。
type inspectHooks struct {
	afterCopy func(attempt int)
}

// InspectFile 以只读方式检查 SQLite 数据库执行 PRAGMA integrity_check 并统计行/namespace 数。
// 它不创建、不修改源数据库的 -wal/-shm 或内容：先把主库与 live -wal（若存在）复制到
// 临时目录的稳定快照，再在临时副本上打开并读取（修复 #887，兼容 live WAL writer 与崩溃恢复）。
func InspectFile(ctx context.Context, path string) (InspectInfo, error) {
	return inspectFile(ctx, path, inspectHooks{})
}

func inspectFile(ctx context.Context, path string, hooks inspectHooks) (InspectInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(path) == "" {
		return InspectInfo{}, errors.New("sqlitestore: path is required")
	}
	if _, err := os.Stat(path); err != nil {
		return InspectInfo{}, err
	}
	snapshotPath, cleanup, err := snapshotSQLite(ctx, path, hooks)
	if err != nil {
		return InspectInfo{}, err
	}
	defer cleanup()

	db, err := sql.Open("sqlite", snapshotPath)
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

type inspectFileState struct {
	exists  bool
	size    int64
	modTime time.Time
}

func statInspectFile(path string) (inspectFileState, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return inspectFileState{}, nil
	}
	if err != nil {
		return inspectFileState{}, err
	}
	return inspectFileState{exists: true, size: info.Size(), modTime: info.ModTime()}, nil
}

func sameInspectFileState(a, b inspectFileState) bool {
	if a.exists != b.exists {
		return false
	}
	if !a.exists {
		return true
	}
	return a.size == b.size && a.modTime.Equal(b.modTime)
}

// snapshotSQLite 把主库与（若存在的）-wal 复制到临时目录；复制前后比较文件大小/mtime，
// 检测到 writer 并发变更则丢弃并重试，持续不稳定时返回明确的 busy 错误。
func snapshotSQLite(ctx context.Context, path string, hooks inspectHooks) (string, func(), error) {
	walPath := path + "-wal"
	for attempt := range inspectSnapshotAttempts {
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
		mainBefore, err := statInspectFile(path)
		if err != nil {
			return "", nil, fmt.Errorf("sqlitestore: inspect stat: %w", err)
		}
		if !mainBefore.exists {
			return "", nil, fmt.Errorf("sqlitestore: inspect stat: %w", os.ErrNotExist)
		}
		walBefore, err := statInspectFile(walPath)
		if err != nil {
			return "", nil, fmt.Errorf("sqlitestore: inspect stat wal: %w", err)
		}
		dir, err := os.MkdirTemp("", "remilia-sqlite-inspect-")
		if err != nil {
			return "", nil, fmt.Errorf("sqlitestore: inspect temp: %w", err)
		}
		cleanup := func() { _ = os.RemoveAll(dir) }
		dst := filepath.Join(dir, inspectSnapshotFileName)
		if err := copyInspectFile(ctx, path, dst); err != nil {
			cleanup()
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return "", nil, fmt.Errorf("sqlitestore: inspect snapshot database: %w", err)
		}
		if walBefore.exists {
			if err := copyInspectFile(ctx, walPath, dst+"-wal"); err != nil {
				cleanup()
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return "", nil, fmt.Errorf("sqlitestore: inspect snapshot wal: %w", err)
			}
		}
		if hooks.afterCopy != nil {
			hooks.afterCopy(attempt)
		}
		mainAfter, err := statInspectFile(path)
		if err != nil {
			cleanup()
			return "", nil, fmt.Errorf("sqlitestore: inspect stat: %w", err)
		}
		walAfter, err := statInspectFile(walPath)
		if err != nil {
			cleanup()
			return "", nil, fmt.Errorf("sqlitestore: inspect stat wal: %w", err)
		}
		if sameInspectFileState(mainBefore, mainAfter) && sameInspectFileState(walBefore, walAfter) {
			return dst, cleanup, nil
		}
		cleanup()
	}
	return "", nil, errors.New("sqlitestore: inspect snapshot: database changed concurrently (busy)")
}

func copyInspectFile(ctx context.Context, src, dst string) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := out.Close(); err == nil {
			err = closeErr
		}
	}()
	buf := make([]byte, 32*1024)
	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		n, readErr := in.Read(buf)
		if n > 0 {
			if _, writeErr := out.Write(buf[:n]); writeErr != nil {
				return writeErr
			}
		}
		if readErr == io.EOF {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}
