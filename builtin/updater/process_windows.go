//go:build windows

package updater

import (
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// spawnDetached 用 cmd /c 运行重启器脚本。
//
// CREATE_BREAKAWAY_FROM_JOB 用于脱离父进程可能所在的、带
// KILL_ON_JOB_CLOSE 的 Job Object；被拒绝时回退到不带该标志的分离启动。
func spawnDetached(scriptPath, logPath string) error {
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	flags := uint32(windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS)
	cmd := exec.Command("cmd", "/c", scriptPath)
	cmd.Stdout = f
	cmd.Stderr = f
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags | windows.CREATE_BREAKAWAY_FROM_JOB}
	if err := cmd.Start(); err == nil {
		_ = cmd.Process.Release()
		return nil
	}

	// exec.Cmd 的 startCalled 不可重置，必须重建命令。
	fresh := exec.Command("cmd", "/c", scriptPath)
	fresh.Stdout = f
	fresh.Stderr = f
	fresh.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags}
	if err := fresh.Start(); err != nil {
		return err
	}
	_ = fresh.Process.Release()
	return nil
}

// processAlive 通过同步句柄判断进程是否仍在运行。
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer func() { _ = windows.CloseHandle(handle) }()
	event, err := windows.WaitForSingleObject(handle, 0)
	if err != nil {
		return false
	}
	return event == uint32(windows.WAIT_TIMEOUT)
}

// defaultShutdown 在 Windows 上没有可用的 SIGTERM；cmd/remilia 正常会注入
// ServiceShutdown（取消根 context），这里仅作为未注入时的兜底。
func defaultShutdown() {
	os.Exit(0)
}
