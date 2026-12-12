package main

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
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

// TestMakefileVersionDoesNotUseV1Tags 覆盖 #257：只有 v1.83.1 标签时，
// make print-version 必须输出 dev（或 v2 版本），不能把 v1 标签带进 v2 构建。
func TestMakefileVersionDoesNotUseV1Tags(t *testing.T) {
	if _, err := exec.LookPath("make"); err != nil {
		t.Skip("make is not installed")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}

	repo := t.TempDir()
	data, err := os.ReadFile(filepath.Join("..", "..", "Makefile"))
	if err != nil {
		t.Fatalf("read Makefile: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "Makefile"), data, 0o600); err != nil {
		t.Fatalf("copy Makefile: %v", err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q")
	runGit("config", "user.email", "ci@example.invalid")
	runGit("config", "user.name", "ci")
	runGit("commit", "--allow-empty", "-q", "-m", "init")
	runGit("tag", "v1.83.1")

	cmd := exec.Command("make", "--no-print-directory", "-C", repo, "print-version")
	// VERSION 环境变量会覆盖 Makefile 的推导，测试必须自己控制输入。
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		switch name {
		case "VERSION", "FRAMEWORK_VERSION", "DIST_TAG", "FRAMEWORK_TAG", "BUILD_TIME":
			continue
		}
		env = append(env, kv)
	}
	// 固定构建时间，避免测试触发 powershell/date 子进程（Makefile 的 LDFLAGS 会立即展开）。
	env = append(env, "BUILD_TIME=2026-01-01T00:00:00Z")
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("make print-version: %v\n%s", err, out)
	}
	values := make(map[string]string, 2)
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok {
			values[key] = value
		}
	}
	distribution := values["distribution"]
	framework := values["framework"]
	if distribution != "dev" {
		t.Fatalf("distribution version with only v1 tag = %q, want dev", distribution)
	}
	if framework != "dev" {
		t.Fatalf("framework version with only v1 tag = %q, want dev", framework)
	}
	for name, value := range values {
		if strings.HasPrefix(value, "v1.") || strings.HasPrefix(value, "1.") {
			t.Fatalf("%s version %q must never be v1 on the v2 branch", name, value)
		}
	}
}

// TestBuildVersionNeverReportsV1 覆盖 #257：即使外部 ldflags 注入了 v1 版本，
// /healthz 和启动日志使用的 version 也必须回退到 dev。
func TestBuildVersionNeverReportsV1(t *testing.T) {
	cases := map[string]string{
		"v1.83.1-170-gc0411fdd": "dev",
		"1.83.1":                "dev",
		"v2.0.0":                "v2.0.0",
		"remilia-v2.0.1":        "remilia-v2.0.1",
		"dev":                   "dev",
		"":                      "dev",
	}
	for input, want := range cases {
		if got := normalizeBuildVersion(input); got != want {
			t.Errorf("normalizeBuildVersion(%q) = %q, want %q", input, got, want)
		}
	}
}
