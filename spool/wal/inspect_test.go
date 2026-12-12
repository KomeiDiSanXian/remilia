package wal

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestInspectEmptyDir 验证未初始化的 spool 不会创建文件。
func TestInspectEmptyDir(t *testing.T) {
	dir := t.TempDir()
	if _, err := Inspect(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Inspect empty dir = %v, want os.ErrNotExist", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "wal.log")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Inspect must not create wal.log, stat = %v", err)
	}
}

// TestInspectCounts 验证记录数、已提交数与 pending 统计。
func TestInspectCounts(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for _, receipt := range []string{"a", "b", "c"} {
		if _, err := w.Append(ctx, delivery(receipt)); err != nil {
			t.Fatalf("Append(%s): %v", receipt, err)
		}
	}
	if err := w.Commit(ctx, "a"); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	info, err := Inspect(dir)
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if info.Records != 3 || info.Committed != 1 || info.Pending != 2 {
		t.Fatalf("unexpected counts: %+v", info)
	}
	if info.NextSeq != 3 {
		t.Fatalf("NextSeq = %d, want 3", info.NextSeq)
	}
	if info.Bytes == 0 || info.Truncated {
		t.Fatalf("unexpected size/truncated: %+v", info)
	}
}

// TestInspectTruncatedTail 验证尾部撕裂被视为运行期正常现象。
func TestInspectTruncatedTail(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := w.Append(ctx, delivery("a")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if _, err := w.Append(ctx, delivery("b")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	path := filepath.Join(dir, "wal.log")
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if err := os.Truncate(path, st.Size()-3); err != nil {
		t.Fatalf("Truncate: %v", err)
	}
	info, err := Inspect(dir)
	if err != nil {
		t.Fatalf("Inspect truncated: %v", err)
	}
	if !info.Truncated || info.Records != 1 {
		t.Fatalf("unexpected truncated info: %+v", info)
	}
}

// TestInspectCorrupt 验证中间帧损坏返回 ErrCorrupt。
func TestInspectCorrupt(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := w.Append(ctx, delivery("a")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	path := filepath.Join(dir, "wal.log")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	raw[len(raw)-1] ^= 0xff
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := Inspect(dir); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Inspect corrupt = %v, want ErrCorrupt", err)
	}
}

// TestInspectInvalidCommit 验证损坏的 commit.json 会被报告。
func TestInspectInvalidCommit(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := w.Append(ctx, delivery("a")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "commit.json"), []byte("{"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := Inspect(dir); err == nil {
		t.Fatal("Inspect should fail on invalid commit.json")
	}
}
