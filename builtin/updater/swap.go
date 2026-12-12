package updater

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

const (
	pendingFileName = "pending.json"
	failedFileName  = "update-failed"
	// maxBackups 限制可回滚的历史备份数量，避免无限增长。
	maxBackups = 3
)

var errUpdateInProgress = errors.New("已有另一个更新流程持有 updater.lock")

// PendingUpdate 是待确认更新的磁盘标记；由旧进程写入、新进程消费。
//
// 字段名与 #242 的设计一致；所有路径都必须是绝对路径（或相对同一工作目录），
// 以便重启器在旧进程退出后独立完成替换。
type PendingUpdate struct {
	From      string    `json:"from"`
	To        string    `json:"to"`
	Backup    string    `json:"backup"`
	New       string    `json:"new"`
	PID       int       `json:"pid"`
	StartedAt time.Time `json:"started_at"`
	Attempts  int       `json:"attempts"`
}

func pendingPath(dataDir string) string { return filepath.Join(dataDir, pendingFileName) }

func failedPath(dataDir string) string { return filepath.Join(dataDir, failedFileName) }

func stagedPath(exePath string) string { return exePath + ".new" }

func failedBinaryPath(exePath string) string { return exePath + ".failed" }

func lockPath(exePath string) string { return exePath + ".updater.lock" }

// backupPathFor 返回旧二进制的备份路径：<exe>.bak-<version>。
func backupPathFor(exePath, version string) string {
	return exePath + ".bak-" + sanitizeVersion(version)
}

func sanitizeVersion(version string) string {
	version = strings.TrimPrefix(strings.TrimSpace(version), "v")
	var b strings.Builder
	b.Grow(len(version))
	for _, r := range version {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '.', r == '-', r == '+', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "unknown"
	}
	return b.String()
}

// writeFileAtomic 先写临时文件再 rename，避免崩溃留下半截 JSON/标记。
func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("创建目录失败: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return fmt.Errorf("写入临时文件失败: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("落盘失败: %w", err)
	}
	return nil
}

func writePending(path string, pending *PendingUpdate) error {
	data, err := jsonx.Marshal(pending)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, data, 0o600)
}

// readPending 读取标记；不存在时返回 (nil, nil)。
func readPending(path string) (*PendingUpdate, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var pending PendingUpdate
	if err := jsonx.Unmarshal(data, &pending); err != nil {
		return nil, fmt.Errorf("解析更新标记失败: %w", err)
	}
	return &pending, nil
}

func removePending(path string) error {
	err := os.Remove(path)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// writeFailedMarker 由重启器脚本在启动失败时写入；旧进程下次启动时消费。
func writeFailedMarker(dataDir, detail string) error {
	if detail == "" {
		detail = "restart failed"
	}
	return writeFileAtomic(failedPath(dataDir), []byte(detail+"\n"), 0o600)
}

func readFailedMarker(dataDir string) (string, error) {
	data, err := os.ReadFile(failedPath(dataDir))
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

func removeFailedMarker(dataDir string) error {
	err := os.Remove(failedPath(dataDir))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// stageBinary 把解压出的二进制复制到 <exe>.new。
//
// 复制而不是 rename：临时解压目录可能位于不同卷，且 .new 必须与 exe 同目录
// 才能保证重启器的 rename 是同一文件系统内的原子操作。
func stageBinary(exePath, source string) error {
	src, err := os.Open(source)
	if err != nil {
		return fmt.Errorf("打开新二进制失败: %w", err)
	}
	defer src.Close()
	dest := stagedPath(exePath)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return fmt.Errorf("创建暂存文件失败: %w", err)
	}
	_, copyErr := io.Copy(out, src)
	syncErr := out.Sync()
	closeErr := out.Close()
	if copyErr != nil || syncErr != nil || closeErr != nil {
		_ = os.Remove(dest)
		return fmt.Errorf("暂存新二进制失败: %w", errors.Join(copyErr, syncErr, closeErr))
	}
	if err := os.Chmod(dest, 0o755); err != nil {
		_ = os.Remove(dest)
		return err
	}
	return nil
}

// performSwap 实现重启器脚本的核心两步替换（测试与回滚共用）。
// 运行中的 exe 在 Unix/Windows 上都允许先改名；新文件随后就位。
func performSwap(exePath string, pending *PendingUpdate) error {
	if pending == nil {
		return errors.New("没有待处理更新标记")
	}
	if pending.New == "" || pending.Backup == "" {
		return errors.New("更新标记缺少 new/backup 路径")
	}
	if pending.New == exePath || pending.Backup == exePath || pending.New == pending.Backup {
		return errors.New("更新标记的路径互相冲突")
	}
	if _, err := os.Stat(pending.New); err != nil {
		return fmt.Errorf("新二进制不存在: %w", err)
	}
	if err := os.Remove(pending.Backup); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("清理旧备份失败: %w", err)
	}
	if err := os.Rename(exePath, pending.Backup); err != nil {
		return fmt.Errorf("备份当前二进制失败: %w", err)
	}
	if err := os.Rename(pending.New, exePath); err != nil {
		if rbErr := os.Rename(pending.Backup, exePath); rbErr != nil {
			return fmt.Errorf("替换失败且回滚失败（备份位于 %s）: %v; %w", pending.Backup, rbErr, err)
		}
		return fmt.Errorf("替换二进制失败: %w", err)
	}
	_ = os.Chmod(exePath, 0o755)
	return nil
}

// restoreBackup 把备份恢复到 exePath；当前文件先让位，失败则放回。
func restoreBackup(exePath, backupPath string) error {
	if backupPath == "" {
		return errors.New("没有可用的备份")
	}
	if _, err := os.Stat(backupPath); err != nil {
		return fmt.Errorf("备份不存在: %w", err)
	}
	failed := failedBinaryPath(exePath)
	_ = os.Remove(failed)
	if err := os.Rename(exePath, failed); err != nil {
		return fmt.Errorf("让位当前二进制失败: %w", err)
	}
	if err := os.Rename(backupPath, exePath); err != nil {
		_ = os.Rename(failed, exePath)
		return fmt.Errorf("恢复备份失败: %w", err)
	}
	_ = os.Remove(failed)
	_ = os.Chmod(exePath, 0o755)
	return nil
}

type backupInfo struct {
	Path      string
	Version   string
	ModTime   time.Time
	parsed    plugin.Version
	hasSemver bool
}

// listBackups 返回 exe 同目录下的 .bak-* 备份（按修改时间从新到旧）。
func listBackups(exePath string) []backupInfo {
	matches, _ := filepath.Glob(exePath + ".bak-*")
	out := make([]backupInfo, 0, len(matches))
	for _, path := range matches {
		suffix := strings.TrimPrefix(path, exePath+".bak-")
		info := backupInfo{Path: path, Version: suffix}
		if stat, err := os.Stat(path); err == nil {
			info.ModTime = stat.ModTime()
		}
		if version, err := plugin.ParseVersion(suffix); err == nil {
			info.parsed = version
			info.hasSemver = true
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ModTime.After(out[j].ModTime)
	})
	return out
}

// selectBackup 选择回滚目标：优先 last_good 对应的备份，否则最高的可解析版本。
func selectBackup(exePath, current, lastGood string) (backupInfo, bool) {
	backups := listBackups(exePath)
	if len(backups) == 0 {
		return backupInfo{}, false
	}
	if lastGood != "" {
		for _, b := range backups {
			if sameVersion(b.Version, lastGood) && !sameVersion(b.Version, current) {
				return b, true
			}
		}
	}
	best := backupInfo{}
	found := false
	for _, b := range backups {
		if sameVersion(b.Version, current) {
			continue
		}
		if !b.hasSemver {
			if !found {
				best, found = b, true
			}
			continue
		}
		if !found || !best.hasSemver || b.parsed.Compare(best.parsed) > 0 {
			best, found = b, true
		}
	}
	return best, found
}

// pruneBackups 只保留最近的 maxBackups 个备份，并始终保留 keep。
func pruneBackups(exePath, keep string) {
	backups := listBackups(exePath)
	if len(backups) <= maxBackups {
		return
	}
	keepPresent := false
	for _, b := range backups {
		if b.Path == keep {
			keepPresent = true
			break
		}
	}
	limit := maxBackups
	if keepPresent {
		limit--
	}
	kept := 0
	for _, b := range backups {
		if b.Path == keep {
			continue
		}
		if kept >= limit {
			_ = os.Remove(b.Path)
			continue
		}
		kept++
	}
}

// acquireUpdateLock 用 exe 同目录的 lock 文件防止多账号并发更新。
//
// 锁内容记录 PID 与时间；PID 已退出时视为陈旧锁。成功返回释放函数；
// 成功 apply 后不释放，由重启器/新进程在确认更新时删除。
func acquireUpdateLock(exePath string, alive func(int) bool) (func(), error) {
	path := lockPath(exePath)
	if alive == nil {
		alive = processAlive
	}
	for attempt := 0; attempt < 2; attempt++ {
		data, err := os.ReadFile(path)
		if err == nil {
			var lock updateLock
			stale := jsonx.Unmarshal(data, &lock) != nil || lock.PID <= 0 || !alive(lock.PID)
			if !stale {
				return nil, errUpdateInProgress
			}
			_ = os.Remove(path)
		} else if !os.IsNotExist(err) {
			return nil, fmt.Errorf("读取 updater.lock 失败: %w", err)
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			if os.IsExist(err) {
				continue
			}
			return nil, fmt.Errorf("创建 updater.lock 失败: %w", err)
		}
		payload, _ := jsonx.Marshal(updateLock{PID: os.Getpid(), StartedAt: time.Now()})
		if _, err := f.Write(payload); err != nil {
			_ = f.Close()
			_ = os.Remove(path)
			return nil, fmt.Errorf("写入 updater.lock 失败: %w", err)
		}
		if err := f.Sync(); err != nil {
			_ = f.Close()
			_ = os.Remove(path)
			return nil, fmt.Errorf("落盘 updater.lock 失败: %w", err)
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(path)
			return nil, fmt.Errorf("关闭 updater.lock 失败: %w", err)
		}
		return func() { _ = os.Remove(path) }, nil
	}
	return nil, errUpdateInProgress
}

type updateLock struct {
	PID       int       `json:"pid"`
	StartedAt time.Time `json:"started_at"`
}

func releaseStaleUpdateLock(exePath string, alive func(int) bool) {
	if alive == nil {
		alive = processAlive
	}
	data, err := os.ReadFile(lockPath(exePath))
	if err != nil {
		return
	}
	var lock updateLock
	if jsonx.Unmarshal(data, &lock) != nil || lock.PID <= 0 || !alive(lock.PID) {
		_ = os.Remove(lockPath(exePath))
	}
}
