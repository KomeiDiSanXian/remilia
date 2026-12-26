package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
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
		_, err = buildRuntime(context.Background(), cfg, ac, nil, nil, slog.Default(), nil, nil, nil, plugin.VersionInfo{}, nil, nil, nil, nil, nil, nil)
	}()
	if err == nil {
		t.Fatal("buildRuntime should fail when dlq.dir is not a directory")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "dlq") {
		t.Fatalf("error should mention dlq, got %v", err)
	}
	// 部分失败清理也必须关闭已创建的 WAL spool，避免 flushLoop 协程泄漏。
	assertNoGoroutineRunning(t, "wal.(*WAL).flushLoop")
}

// TestVersionInfo 覆盖两条版本线的注入与旧 main.version 回落。
func TestVersionInfo(t *testing.T) {
	oldVersion, oldDistribution, oldFramework := version, distributionVersion, frameworkVersion
	oldCommit, oldDate := commit, date
	t.Cleanup(func() {
		version, distributionVersion, frameworkVersion = oldVersion, oldDistribution, oldFramework
		commit, date = oldCommit, oldDate
	})

	version = "dev"
	distributionVersion = ""
	frameworkVersion = "dev"
	commit = "abc1234"
	date = "2026-12-13T00:00:00Z"
	if got := versionInfo(); !strings.Contains(got, "distribution_version=dev") ||
		!strings.Contains(got, "framework_version=dev") {
		t.Fatalf("versionInfo fallback = %q", got)
	}

	distributionVersion = "2.0.1"
	frameworkVersion = "v2.0.0"
	want := "remilia distribution_version=2.0.1 framework_version=v2.0.0 commit=abc1234 built=2026-12-13T00:00:00Z"
	if got := versionInfo(); got != want {
		t.Fatalf("versionInfo = %q, want %q", got, want)
	}
}

// TestRuntimeServices 覆盖注入插件的版本与优雅退出服务。
func TestRuntimeServices(t *testing.T) {
	oldVersion, oldDistribution, oldFramework := version, distributionVersion, frameworkVersion
	oldCommit, oldDate := commit, date
	t.Cleanup(func() {
		version, distributionVersion, frameworkVersion = oldVersion, oldDistribution, oldFramework
		commit, date = oldCommit, oldDate
	})
	distributionVersion = "2.0.1"
	frameworkVersion = "v2.0.0"
	commit = "abc1234"
	date = "2026-12-13T00:00:00Z"

	ctx, cancel := context.WithCancel(context.Background())
	services := runtimeServices(cancel, nil, nil, nil)
	info, ok := services[plugin.ServiceVersion].(plugin.VersionInfo)
	if !ok || info.Distribution != "2.0.1" || info.Framework != "v2.0.0" ||
		info.Commit != "abc1234" || info.Built != "2026-12-13T00:00:00Z" {
		t.Fatalf("version service = %+v (%T)", services[plugin.ServiceVersion], services[plugin.ServiceVersion])
	}
	shutdown, ok := services[plugin.ServiceShutdown].(func())
	if !ok {
		t.Fatalf("shutdown service = %T", services[plugin.ServiceShutdown])
	}
	shutdown()
	select {
	case <-ctx.Done():
	default:
		t.Fatal("shutdown service did not cancel the root context")
	}

	if _, ok := runtimeServices(nil, nil, nil, nil)[plugin.ServiceShutdown]; ok {
		t.Fatal("nil cancel must not inject a shutdown service")
	}
}
