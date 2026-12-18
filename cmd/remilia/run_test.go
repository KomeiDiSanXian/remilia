package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// synchronizedBuffer 在后台进程写输出时提供线程安全的读取，并在出现指定
// 标记文本时关闭 found，作为子进程启动完成的确定性屏障。
type synchronizedBuffer struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	needle string
	hit    bool
	found  chan struct{}
	once   sync.Once
}

func newSynchronizedBuffer(needle string) *synchronizedBuffer {
	return &synchronizedBuffer{needle: needle, found: make(chan struct{})}
}

func (b *synchronizedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	n, err := b.buf.Write(p)
	hit := !b.hit && b.needle != "" && bytes.Contains(b.buf.Bytes(), []byte(b.needle))
	if hit {
		b.hit = true
	}
	b.mu.Unlock()
	if hit {
		b.once.Do(func() { close(b.found) })
	}
	return n, err
}

func (b *synchronizedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestRunWithVersionFlag 覆盖 #394 的 --version 进程路径：不加载配置、
// 通过注入的 stdout 输出完整版本行，并且不产生配置文件副作用。
func TestRunWithVersionFlag(t *testing.T) {
	oldVersion, oldDistribution, oldFramework := version, distributionVersion, frameworkVersion
	oldCommit, oldDate := commit, date
	t.Cleanup(func() {
		version, distributionVersion, frameworkVersion = oldVersion, oldDistribution, oldFramework
		commit, date = oldCommit, oldDate
	})
	version = "dev"
	distributionVersion = "2.0.1"
	frameworkVersion = "v2.0.0"
	commit = "abc1234"
	date = "2026-12-13T00:00:00Z"

	missingConfig := filepath.Join(t.TempDir(), "missing.yaml")
	var stdout, stderr bytes.Buffer
	if err := runWith(t.Context(), []string{"--version", "--config", missingConfig}, &stdout, &stderr); err != nil {
		t.Fatalf("runWith --version: %v", err)
	}
	if got, want := stdout.String(), versionInfo()+"\n"; got != want {
		t.Fatalf("--version stdout = %q, want %q", got, want)
	}
	if stderr.Len() != 0 {
		t.Fatalf("--version stderr = %q, want empty", stderr.String())
	}
	if _, err := os.Stat(missingConfig); !os.IsNotExist(err) {
		t.Fatalf("--version must not load config: %v", err)
	}
}

// TestRunWithCheckValidConfigStopsBeforeInitialization 确认 --check 成功返回、
// 不写 stdout/stderr，且不初始化日志文件等运行期资源。
func TestRunWithCheckValidConfigStopsBeforeInitialization(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "logs", "check.log")
	configPath := filepath.Join(dir, "config.yaml")
	body := fmt.Sprintf(`version: 1
logging:
  level: info
  format: text
  file: %q
reload:
  enabled: false
accounts:
  - tenant: t
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:0"}
`, filepath.ToSlash(logPath))
	if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile config: %v", err)
	}

	var stdout, stderr bytes.Buffer
	if err := runWith(t.Context(), []string{"--check", "--config", configPath}, &stdout, &stderr); err != nil {
		t.Fatalf("runWith --check valid: %v", err)
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("--check wrote stdout=%q stderr=%q, want empty", stdout.String(), stderr.String())
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("--check must not open logging.file: %v", err)
	}
}

// TestRunWithCheckRejectsInvalidConfigs 覆盖 --check 的失败路径必须通过
// runWith 返回错误，而不是启动运行期组件。
func TestRunWithCheckRejectsInvalidConfigs(t *testing.T) {
	accounts := `accounts:
  - tenant: t
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:0"}
`
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "malformed yaml",
			body: "logging: [unterminated\n",
			want: "config:",
		},
		{
			name: "unknown plugin name",
			body: "plugins:\n  definitely-missing: {enabled: false}\n" + accounts,
			want: "has no registered plugin manifest",
		},
		{
			name: "invalid plugin config schema",
			body: "plugins:\n  updater:\n    boot_grace: not-a-duration\n" + accounts,
			want: "invalid duration",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			configPath := filepath.Join(dir, "config.yaml")
			if err := os.WriteFile(configPath, []byte(tc.body), 0o600); err != nil {
				t.Fatalf("WriteFile config: %v", err)
			}
			var stdout, stderr bytes.Buffer
			err := runWith(t.Context(), []string{"--check", "--config", configPath}, &stdout, &stderr)
			if err == nil {
				t.Fatal("--check should reject invalid config")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("--check error = %v, want it to contain %q", err, tc.want)
			}
			if stdout.Len() != 0 {
				t.Fatalf("--check invalid config wrote stdout=%q, want empty", stdout.String())
			}
		})
	}
}

// TestRemiliaRunHelperProcess 是子进程测试入口；只有父测试显式设置环境变量时
// 才运行真正的 runWith 进程路径。stdin 收到一行后取消根 context，用于确定性
// 触发优雅退出，避免依赖平台信号或 time.Sleep。
func TestRemiliaRunHelperProcess(t *testing.T) {
	if os.Getenv("REMILIA_TEST_RUN_HELPER") != "1" {
		return
	}
	separator := -1
	for i, arg := range os.Args {
		if arg == "--" {
			separator = i
			break
		}
	}
	if separator < 0 || separator+1 >= len(os.Args) {
		fmt.Fprintln(os.Stderr, "helper: missing -- <args>")
		os.Exit(2)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var canceled atomic.Bool
	go func() {
		_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
		canceled.Store(true)
		cancel()
	}()
	if err := runWith(ctx, os.Args[separator+1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "helper: runWith returned error: %v\n", err)
		os.Exit(1)
	}
	// runWith 必须在根 context 被取消后才返回；提前返回说明优雅退出等待路径失效。
	if !canceled.Load() {
		fmt.Fprintln(os.Stderr, "helper: runWith returned before context cancellation")
		os.Exit(2)
	}
	fmt.Fprintln(os.Stdout, "helper: runWith returned nil")
	os.Exit(0)
}

// TestRunWithProcessPathAndGracefulShutdown 走真实子进程启动运行期（配置文件、
// 内置插件、管理员服务、账号 runtime、WAL/outbox），在观察到启动完成日志后
// 通过 stdin 触发根 context 取消，验证 runWith 走完优雅停止分支并以 0 退出。
func TestRunWithProcessPathAndGracefulShutdown(t *testing.T) {
	dir := t.TempDir()
	spoolDir := filepath.Join(dir, "spool")
	outboxDir := filepath.Join(dir, "outbox")
	stateDir := filepath.Join(dir, "state")
	configPath := filepath.Join(dir, "config.yaml")
	body := fmt.Sprintf(`version: 1
node: {id: "run-helper"}
logging: {level: info, format: text}
reload: {enabled: false}
admin: {listen: "127.0.0.1:0"}
accounts:
  - tenant: t
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:0", path: "/"}
    spool_dir: %q
    outbox_dir: %q
    state_dir: %q
`, filepath.ToSlash(spoolDir), filepath.ToSlash(outboxDir), filepath.ToSlash(stateDir))
	if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile config: %v", err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestRemiliaRunHelperProcess$", "--", "-config", configPath)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "REMILIA_TEST_RUN_HELPER=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	stdoutBuf := newSynchronizedBuffer("")
	stderrBuf := newSynchronizedBuffer("[remilia] v2 running:")
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	finished := false
	t.Cleanup(func() {
		_ = stdin.Close()
		if !finished && cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			finished = true
		}
	})

	startTimer := time.NewTimer(15 * time.Second)
	defer startTimer.Stop()
	select {
	case <-stderrBuf.found:
	case <-startTimer.C:
		_ = cmd.Process.Kill()
		waitErr := cmd.Wait()
		finished = true
		t.Fatalf("helper did not reach running state (wait=%v):\nstdout=%s\nstderr=%s",
			waitErr, stdoutBuf.String(), stderrBuf.String())
	}

	if _, err := fmt.Fprintln(stdin, "stop"); err != nil {
		t.Fatalf("write stop to helper stdin: %v", err)
	}
	if err := stdin.Close(); err != nil {
		t.Fatalf("close helper stdin: %v", err)
	}

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	waitTimer := time.NewTimer(20 * time.Second)
	defer waitTimer.Stop()
	var waitErr error
	select {
	case waitErr = <-waitCh:
		finished = true
	case <-waitTimer.C:
		_ = cmd.Process.Kill()
		waitErr = <-waitCh
		finished = true
		t.Fatalf("helper did not shut down after context cancel (wait=%v):\nstdout=%s\nstderr=%s",
			waitErr, stdoutBuf.String(), stderrBuf.String())
	}
	stdoutText := stdoutBuf.String()
	stderrText := stderrBuf.String()
	if waitErr != nil {
		t.Fatalf("helper process failed: %v\nstdout=%s\nstderr=%s", waitErr, stdoutText, stderrText)
	}

	for _, want := range []string{
		"[remilia] v2 running:",
		"distribution_version=",
		"framework_version=",
		"node=run-helper",
		"admin listening on 127.0.0.1:",
	} {
		if !strings.Contains(stderrText, want) {
			t.Fatalf("startup log missing %q:\n%s", want, stderrText)
		}
	}
	if strings.Contains(stderrText, "admin stop:") {
		t.Fatalf("graceful shutdown reported admin stop error:\n%s", stderrText)
	}
	if !strings.Contains(stdoutText, "helper: runWith returned nil") {
		t.Fatalf("helper did not report clean runWith return:\n%s", stdoutText)
	}
	if _, err := os.Stat(filepath.Join(spoolDir, "wal.log")); err != nil {
		t.Fatalf("account runtime did not initialize spool: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outboxDir, "outbox.log")); err != nil {
		t.Fatalf("account runtime did not initialize outbox: %v", err)
	}
}
