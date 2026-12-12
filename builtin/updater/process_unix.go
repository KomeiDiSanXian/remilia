//go:build !windows

package updater

import (
	"os"
	"os/exec"
	"syscall"
)

// spawnDetached 用 sh 运行重启器脚本，并让脚本脱离父进程会话。
func spawnDetached(scriptPath, logPath string) error {
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	cmd := exec.Command("sh", scriptPath)
	cmd.Stdout = f
	cmd.Stderr = f
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = cmd.Process.Release()
	return nil
}

// processAlive 用 signal 0 探测进程是否存在。
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}

// defaultShutdown 向自身发送 SIGTERM，触发 cmd/remilia 的 signal.NotifyContext。
func defaultShutdown() {
	_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
}
