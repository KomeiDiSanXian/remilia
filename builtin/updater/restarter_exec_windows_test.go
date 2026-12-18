//go:build windows

package updater

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestRestarterChildHelper 只作为被复制并重命名的测试二进制子进程运行。
func TestRestarterChildHelper(t *testing.T) {
	mode := os.Getenv("UPDATER_RESTARTER_CHILD_MODE")
	if mode == "" {
		t.Skip("helper only runs as a restarter child process")
	}
	if pidFile := os.Getenv("UPDATER_RESTARTER_PIDFILE"); pidFile != "" {
		_ = os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600)
	}
	switch mode {
	case "success":
		time.Sleep(2 * time.Second)
	case "exit":
		os.Exit(1)
	}
}

func copyExeWithOverlay(t *testing.T, src, dst string, overlay string) {
	t.Helper()
	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("ReadFile %s: %v", src, err)
	}
	if err := os.WriteFile(dst, append(raw, []byte(overlay)...), 0o755); err != nil {
		t.Fatalf("WriteFile %s: %v", dst, err)
	}
}

// TestRestarterScriptExecutesOnCurrentOS 覆盖 #401：在 Windows 上实际执行
// 渲染出的 cmd 重启器，验证成功替换与启动失败回滚。
func TestRestarterScriptExecutesOnCurrentOS(t *testing.T) {
	testExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	imageName := fmt.Sprintf("rml-%d.exe", os.Getpid())

	t.Run("success swaps binary and keeps marker", func(t *testing.T) {
		dir := t.TempDir()
		exePath := filepath.Join(dir, imageName)
		newPath := stagedPath(exePath)
		backup := filepath.Join(dir, imageName+".bak-2.0.0")
		marker := filepath.Join(dir, "pending.json")
		failed := filepath.Join(dir, "update-failed")
		lock := filepath.Join(dir, imageName+".updater.lock")
		script := filepath.Join(dir, "restart.cmd")
		pidFile := filepath.Join(dir, "child.pid")
		copyExeWithOverlay(t, testExe, exePath, "OLD-OVERLAY")
		copyExeWithOverlay(t, testExe, newPath, "NEW-OVERLAY")
		if err := os.WriteFile(marker, []byte(`{"from":"2.0.0","to":"2.1.0"}`), 0o600); err != nil {
			t.Fatalf("WriteFile marker: %v", err)
		}
		if err := os.WriteFile(lock, []byte(`{"pid":1}`), 0o600); err != nil {
			t.Fatalf("WriteFile lock: %v", err)
		}
		t.Setenv("UPDATER_RESTARTER_CHILD_MODE", "success")
		t.Setenv("UPDATER_RESTARTER_PIDFILE", pidFile)
		t.Cleanup(func() {
			raw, err := os.ReadFile(pidFile)
			if err != nil {
				return
			}
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
				_ = exec.Command("taskkill", "/PID", strconv.Itoa(pid), "/T", "/F").Run()
			}
		})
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
			Args:       []string{"-test.run=TestRestarterChildHelper"},
		}
		if err := os.WriteFile(script, []byte(renderBatchScript(plan)), 0o700); err != nil {
			t.Fatalf("WriteFile script: %v", err)
		}
		out, err := exec.Command("cmd", "/c", script).CombinedOutput()
		if err != nil {
			t.Fatalf("restarter success script: %v\n%s", err, out)
		}
		if raw, err := os.ReadFile(exePath); err != nil || !bytes.HasSuffix(raw, []byte("NEW-OVERLAY")) {
			t.Fatalf("exe was not replaced with new binary: tail=%q err=%v", tailBytes(raw, 16), err)
		}
		if raw, err := os.ReadFile(backup); err != nil || !bytes.HasSuffix(raw, []byte("OLD-OVERLAY")) {
			t.Fatalf("backup missing old binary: tail=%q err=%v", tailBytes(raw, 16), err)
		}
		if !exists(marker) || !exists(lock) {
			t.Fatal("success restarter must keep pending marker and lock")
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
		exePath := filepath.Join(dir, imageName)
		newPath := stagedPath(exePath)
		backup := filepath.Join(dir, imageName+".bak-2.0.0")
		marker := filepath.Join(dir, "pending.json")
		failed := filepath.Join(dir, "update-failed")
		lock := filepath.Join(dir, imageName+".updater.lock")
		script := filepath.Join(dir, "restart.cmd")
		copyExeWithOverlay(t, testExe, exePath, "OLD-OVERLAY")
		copyExeWithOverlay(t, testExe, newPath, "NEW-OVERLAY")
		if err := os.WriteFile(marker, []byte(`{}`), 0o600); err != nil {
			t.Fatalf("WriteFile marker: %v", err)
		}
		if err := os.WriteFile(lock, []byte(`{"pid":1}`), 0o600); err != nil {
			t.Fatalf("WriteFile lock: %v", err)
		}
		t.Setenv("UPDATER_RESTARTER_CHILD_MODE", "exit")
		t.Setenv("UPDATER_RESTARTER_PIDFILE", "")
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
			Args:       []string{"-test.run=TestRestarterChildHelper"},
		}
		if err := os.WriteFile(script, []byte(renderBatchScript(plan)), 0o700); err != nil {
			t.Fatalf("WriteFile script: %v", err)
		}
		out, err := exec.Command("cmd", "/c", script).CombinedOutput()
		if err == nil {
			t.Fatalf("failure restarter script unexpectedly succeeded:\n%s", out)
		}
		if raw, err := os.ReadFile(exePath); err != nil || !bytes.HasSuffix(raw, []byte("OLD-OVERLAY")) {
			t.Fatalf("exe was not restored to old binary: tail=%q err=%v", tailBytes(raw, 16), err)
		}
		if raw, err := os.ReadFile(failed); err != nil || !strings.Contains(string(raw), "new process exited during boot grace") {
			t.Fatalf("failed marker = %q err=%v", raw, err)
		}
		if exists(marker) || exists(lock) {
			t.Fatal("failed restarter left pending marker or lock")
		}
		if exists(script) {
			t.Fatal("failed restarter did not delete its script")
		}
	})
}

func tailBytes(raw []byte, n int) []byte {
	if len(raw) > n {
		return raw[len(raw)-n:]
	}
	return raw
}
