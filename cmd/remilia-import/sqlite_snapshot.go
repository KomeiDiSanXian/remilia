package main

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const sqliteSnapshotDirPattern = "remilia-import-sqlite-*"

// sqliteSnapshot 是 v1 SQLite 数据库及旁路文件的私有临时快照（#566）。
//
// 源数据库连同 -wal/-shm/-journal 只读复制到唯一临时目录，副本以读写模式
// 打开，让 SQLite 能在副本上读取未 checkpoint 的 WAL 提交并恢复热 journal；
// 源文件从不写入或创建旁路文件。Close 释放连接并删除临时目录。
type sqliteSnapshot struct {
	db        *sql.DB
	tempDir   string
	closeOnce sync.Once
	closeErr  error
}

// DB 返回快照副本上的连接池。
func (s *sqliteSnapshot) DB() *sql.DB {
	if s == nil {
		return nil
	}
	return s.db
}

// Close 关闭快照连接并删除临时目录；可重复调用。
func (s *sqliteSnapshot) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		var errs []error
		if s.db != nil {
			if err := s.db.Close(); err != nil {
				errs = append(errs, fmt.Errorf("close sqlite snapshot: %w", err))
			}
		}
		if s.tempDir != "" {
			if err := os.RemoveAll(s.tempDir); err != nil {
				errs = append(errs, fmt.Errorf("remove sqlite snapshot dir: %w", err))
			}
		}
		s.closeErr = errors.Join(errs...)
	})
	return s.closeErr
}

// openSQLiteSnapshot 复制 path 及其 SQLite 旁路文件并打开副本。
func openSQLiteSnapshot(path string) (*sqliteSnapshot, error) {
	tempDir, err := os.MkdirTemp("", sqliteSnapshotDirPattern)
	if err != nil {
		return nil, fmt.Errorf("create sqlite snapshot dir: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(tempDir) }
	copyPath := filepath.Join(tempDir, "snapshot.db")
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		src := path + suffix
		err := copySQLiteSnapshotFile(src, copyPath+suffix)
		if errors.Is(err, os.ErrNotExist) && suffix != "" {
			continue
		}
		if err != nil {
			cleanup()
			if suffix == "" {
				return nil, fmt.Errorf("snapshot sqlite db %s: %w", src, err)
			}
			return nil, fmt.Errorf("snapshot sqlite sidecar %s: %w", src, err)
		}
	}
	escaped := strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23", " ", "%20").Replace(filepath.ToSlash(copyPath))
	// mode=rw：副本必须允许 SQLite 恢复 WAL/journal，但不允许创建不存在的库。
	db, err := sql.Open("sqlite", "file:"+escaped+"?mode=rw")
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("open sqlite snapshot: %w", err)
	}
	if err := db.Ping(); err != nil {
		_ = db.Close()
		cleanup()
		return nil, fmt.Errorf("open sqlite snapshot: %w", err)
	}
	return &sqliteSnapshot{db: db, tempDir: tempDir}, nil
}

func copySQLiteSnapshotFile(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return errors.New("path is a directory, want a regular file")
	}
	if !info.Mode().IsRegular() {
		return errors.New("path is not a regular file")
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create snapshot file: %w", err)
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return fmt.Errorf("copy snapshot file: %w", copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close snapshot file: %w", closeErr)
	}
	return nil
}
