package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestBuildRuntimeDLQFailureReturnsError 复现 #208 的启动失败路径：
// dlq.dir 指向普通文件时 dlq.Open 必然失败，旧实现会在错误清理分支里
// 调用 buildDLQ 返回的 nil closer，导致启动 panic 而不是清晰的配置错误。
// 现在 buildDLQ 失败时返回 no-op closer，buildRuntime 必须返回 error。
func TestBuildRuntimeDLQFailureReturnsError(t *testing.T) {
	dir := t.TempDir()
	// 让 dlq.dir 指向一个普通文件：accountDLQDir 会拼出
	// <file>/<tenant>/<platform>/<account>，MkdirAll 因此失败。
	blocker := filepath.Join(dir, "blocked")
	if err := os.WriteFile(blocker, []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	cfg := &Config{
		Version: 1,
		HA: HAConfig{
			Mode:    "process",
			Profile: "standard",
			Lease:   LeaseConfig{Backend: "memory"},
			Spool:   SpoolConfig{Backend: "wal"},
			Outbox:  OutboxConfig{Backend: "file"},
		},
		State: StateConfig{Backend: "memory"},
		DLQ:   DLQConfig{Enabled: true, Dir: blocker},
	}
	ac := AccountConfig{
		Tenant:      "default",
		Platform:    "terminal",
		Account:     "local",
		SpoolDir:    filepath.Join(dir, "spool"),
		OutboxDir:   filepath.Join(dir, "outbox"),
		StateDir:    filepath.Join(dir, "state"),
		ReplyPolicy: "fail",
	}

	var err error
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("buildRuntime panicked instead of returning an error: %v", r)
			}
		}()
		_, err = buildRuntime(context.Background(), cfg, ac, nil, nil, slog.Default(), nil, nil)
	}()
	if err == nil {
		t.Fatal("buildRuntime should fail when dlq.dir is not a directory")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "dlq") {
		t.Fatalf("error should mention dlq, got %v", err)
	}
}
