package fileoutbox

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestInspectEmptyDir 验证未初始化的 outbox 不会创建文件。
func TestInspectEmptyDir(t *testing.T) {
	dir := t.TempDir()
	if _, err := Inspect(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Inspect empty dir = %v, want os.ErrNotExist", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "outbox.log")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Inspect must not create outbox.log, stat = %v", err)
	}
}

// TestInspectCounts 验证效果/提交/pending 统计。
func TestInspectCounts(t *testing.T) {
	dir := t.TempDir()
	raw := effectFrame(t, 1, eff("a", "s"))
	raw = append(raw, effectFrame(t, 2, eff("b", "s"))...)
	commit := encodeFrame(frameCommit, encodeCommit(1, time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)))
	raw = append(raw, commit...)
	if err := os.WriteFile(filepath.Join(dir, "outbox.log"), raw, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	info, err := Inspect(dir)
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if info.Effects != 2 || info.Commits != 1 || info.Pending != 1 {
		t.Fatalf("unexpected counts: %+v", info)
	}
	if info.Corrupted || info.Bytes != int64(len(raw)) {
		t.Fatalf("unexpected size/corrupted: %+v", info)
	}
}

// TestInspectTruncatedTail 验证运行期未写完的尾帧不会被误报为损坏。
func TestInspectTruncatedTail(t *testing.T) {
	dir := t.TempDir()
	raw := effectFrame(t, 1, eff("a", "s"))
	path := filepath.Join(dir, "outbox.log")
	if err := os.WriteFile(path, raw[:len(raw)-3], 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	info, err := Inspect(dir)
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if !info.Truncated || info.Corrupted {
		t.Fatalf("expected truncated tail: %+v", info)
	}
	if info.Effects != 0 {
		t.Fatalf("Effects = %d, want 0", info.Effects)
	}
}

// TestInspectCorrupt 验证中间损坏帧会被标记而不是被修复。
func TestInspectCorrupt(t *testing.T) {
	dir := t.TempDir()
	raw := effectFrame(t, 1, eff("a", "s"))
	raw = append(raw, effectFrame(t, 2, eff("b", "s"))...)
	raw = append(raw, make([]byte, 32)...)
	raw = append(raw, effectFrame(t, 3, eff("c", "s"))...)
	if err := os.WriteFile(filepath.Join(dir, "outbox.log"), raw, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	info, err := Inspect(dir)
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if !info.Corrupted {
		t.Fatalf("expected corrupted log, got %+v", info)
	}
	if info.Effects != 2 {
		t.Fatalf("Effects = %d, want 2 (scan stops at first corruption)", info.Effects)
	}
}

// TestInspectDoesNotRewrite 验证 Inspect 不修改日志字节。
func TestInspectDoesNotRewrite(t *testing.T) {
	dir := t.TempDir()
	raw := effectFrame(t, 1, eff("a", "s"))
	raw = append(raw, make([]byte, 16)...)
	path := filepath.Join(dir, "outbox.log")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := Inspect(dir); err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if len(after) != len(raw) {
		t.Fatalf("Inspect changed log size: %d -> %d", len(raw), len(after))
	}
}
