//go:build unix

package updater

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func writeExecutable(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("WriteFile %s: %v", path, err)
	}
}

// TestRestarterScriptExecutesOnCurrentOS 覆盖 #401：渲染出的 POSIX 重启器
// 脚本必须在当前 OS 实际执行，验证成功替换路径与启动失败回滚路径。
func TestRestarterScriptExecutesOnCurrentOS(t *testing.T) {
	t.Run("success swaps binary and keeps marker", func(t *testing.T) {
		dir := t.TempDir()
		exePath := filepath.Join(dir, "remilia")
		newPath := stagedPath(exePath)
		backup := filepath.Join(dir, "remilia.bak-2.0.0")
		marker := filepath.Join(dir, "pending.json")
		failed := filepath.Join(dir, "update-failed")
		lock := filepath.Join(dir, "remilia.updater.lock")
		script := filepath.Join(dir, "restart.sh")
		pidFile := filepath.Join(dir, "child.pid")
		writeExecutable(t, exePath, "#!/bin/sh\necho old-binary\n")
		writeExecutable(t, newPath, "#!/bin/sh\necho $$ > "+shellQuotePath(pidFile)+"\nsleep 5\n")
		if err := os.WriteFile(marker, []byte(`{"from":"2.0.0","to":"2.1.0"}`), 0o600); err != nil {
			t.Fatalf("WriteFile marker: %v", err)
		}
		if err := os.WriteFile(lock, []byte(`{"pid":1}`), 0o600); err != nil {
			t.Fatalf("WriteFile lock: %v", err)
		}
		plan := restartPlan{
			ExePath:    exePath,
			NewPath:    newPath,
			BackupPath: backup,
			MarkerPath: marker,
			FailedPath: failed,
			LockPath:   lock,
			WorkDir:    dir,
			ParentPID:  99999999,
			Grace:      time.Second,
		}
		if err := os.WriteFile(script, []byte(renderShellScript(plan)), 0o700); err != nil {
			t.Fatalf("WriteFile script: %v", err)
		}
		t.Cleanup(func() { killPIDFile(t, pidFile) })
		if out, err := exec.Command("sh", script).CombinedOutput(); err != nil {
			t.Fatalf("restarter success script: %v\n%s", err, out)
		}
		if got := readFileString(t, exePath); !strings.Contains(got, "sleep 5") {
			t.Fatalf("exe was not replaced with new binary: %q", got)
		}
		if got := readFileString(t, backup); !strings.Contains(got, "old-binary") {
			t.Fatalf("backup does not contain old binary: %q", got)
		}
		if !exists(marker) || !exists(lock) {
			t.Fatal("success restarter must keep pending marker and lock for new process confirmation")
		}
		if exists(failed) {
			t.Fatal("success restarter wrote failed marker")
		}
		if exists(script) {
			t.Fatal("success restarter did not delete its script")
		}
	})

	t.Run("exit during grace restores backup and records failure", func(t *testing.T) {
		dir := t.TempDir()
		exePath := filepath.Join(dir, "remilia")
		newPath := stagedPath(exePath)
		backup := filepath.Join(dir, "remilia.bak-2.0.0")
		marker := filepath.Join(dir, "pending.json")
		failed := filepath.Join(dir, "update-failed")
		lock := filepath.Join(dir, "remilia.updater.lock")
		script := filepath.Join(dir, "restart.sh")
		writeExecutable(t, exePath, "#!/bin/sh\necho old-binary\n")
		writeExecutable(t, newPath, "#!/bin/sh\nexit 1\n")
		if err := os.WriteFile(marker, []byte(`{}`), 0o600); err != nil {
			t.Fatalf("WriteFile marker: %v", err)
		}
		if err := os.WriteFile(lock, []byte(`{"pid":1}`), 0o600); err != nil {
			t.Fatalf("WriteFile lock: %v", err)
		}
		plan := restartPlan{
			ExePath:    exePath,
			NewPath:    newPath,
			BackupPath: backup,
			MarkerPath: marker,
			FailedPath: failed,
			LockPath:   lock,
			WorkDir:    dir,
			ParentPID:  99999999,
			Grace:      time.Second,
		}
		if err := os.WriteFile(script, []byte(renderShellScript(plan)), 0o700); err != nil {
			t.Fatalf("WriteFile script: %v", err)
		}
		out, err := exec.Command("sh", script).CombinedOutput()
		if err == nil {
			t.Fatalf("failure restarter script unexpectedly succeeded:\n%s", out)
		}
		if got := readFileString(t, exePath); !strings.Contains(got, "old-binary") {
			t.Fatalf("exe was not restored to old binary: %q", got)
		}
		raw, err := os.ReadFile(failed)
		if err != nil || !strings.Contains(string(raw), "new process exited during boot grace") {
			t.Fatalf("failed marker = %q err=%v, want boot grace failure", raw, err)
		}
		if exists(marker) || exists(lock) {
			t.Fatal("failed restarter left pending marker or lock")
		}
		if exists(script) {
			t.Fatal("failed restarter did not delete its script")
		}
	})
}

func shellQuotePath(path string) string {
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}

func killPIDFile(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 {
		return
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
}
