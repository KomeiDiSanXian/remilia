package updater

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// updateOutcome 是一次成功排期的更新/回滚。
type updateOutcome struct {
	From   string
	To     string
	Asset  string
	Backup string
	New    string
	PID    int
}

// fetchLatest 选择当前 channel 下最高的 distribution Release。
func (p *Plugin) fetchLatest(ctx context.Context) (*candidate, error) {
	releases, err := p.client.listReleases(ctx)
	if err != nil {
		return nil, err
	}
	return selectRelease(releases, p.cfg.channel, p.cfg.allowPrerelease)
}

// applyUpdate 执行下载 → 校验 → 解压 → 暂存 → pending → 重启器。
//
// 只有重启器成功拉起后才会保留 updater.lock；其他任何失败都清理 .new 与
// 标记，当前二进制保持原样。
func (p *Plugin) applyUpdate(ctx context.Context, exePath string) (*updateOutcome, error) {
	if err := p.checkDrain(); err != nil {
		return nil, err
	}
	exePath, err := filepath.Abs(exePath)
	if err != nil {
		return nil, err
	}
	releaseLock, err := acquireUpdateLock(exePath, p.alive)
	if err != nil {
		return nil, err
	}
	keepLock := false
	defer func() {
		if !keepLock {
			releaseLock()
		}
	}()

	cand, err := p.fetchLatest(ctx)
	if err != nil {
		return nil, fmt.Errorf("检查更新失败: %w", err)
	}
	p.saveLastCheck(ctx, lastCheck{At: p.now(), Version: cand.version.String(), Channel: p.cfg.channel})
	current := p.currentVersion()
	if err := p.ensureInstallable(current, cand.version); err != nil {
		return nil, err
	}

	assetName := currentAssetName()
	asset, ok := cand.release.Asset(assetName)
	if !ok {
		return nil, fmt.Errorf("发布 %s 没有当前平台（%s/%s）的产物 %s",
			cand.release.TagName, runtime.GOOS, runtime.GOARCH, assetName)
	}

	tmpDir, err := os.MkdirTemp(p.dataDir, "update-")
	if err != nil {
		return nil, fmt.Errorf("创建临时目录失败: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	wantSum := ""
	if p.cfg.checksum {
		sumAsset, ok := cand.release.Asset("checksums.txt")
		if !ok {
			return nil, fmt.Errorf("发布 %s 缺少 checksums.txt，已拒绝（安全策略）", cand.release.TagName)
		}
		sumsPath := filepath.Join(tmpDir, "checksums.txt")
		if _, err := downloadFile(ctx, p.downloadClient, sumAsset.BrowserDownloadURL, sumsPath, p.requireHTTPS); err != nil {
			return nil, fmt.Errorf("下载 checksums.txt 失败: %w", err)
		}
		f, err := os.Open(sumsPath)
		if err != nil {
			return nil, fmt.Errorf("打开 checksums.txt 失败: %w", err)
		}
		sums, parseErr := parseChecksums(f)
		_ = f.Close()
		if parseErr != nil {
			return nil, parseErr
		}
		wantSum, ok = sums[assetName]
		if !ok {
			return nil, fmt.Errorf("checksums.txt 中没有 %s 的条目，已拒绝", assetName)
		}
	}

	archivePath := filepath.Join(tmpDir, assetName)
	if _, err := downloadFile(ctx, p.downloadClient, asset.BrowserDownloadURL, archivePath, p.requireHTTPS); err != nil {
		return nil, fmt.Errorf("下载 %s 失败: %w", assetName, err)
	}
	if p.cfg.checksum {
		if err := verifyFileSHA256(archivePath, wantSum); err != nil {
			return nil, fmt.Errorf("完整性校验失败: %w", err)
		}
	}
	if err := p.verifyAttestation(ctx, archivePath); err != nil {
		return nil, err
	}
	binaryPath, err := extractBinary(archivePath, tmpDir, expectedBinaryName(runtime.GOOS))
	if err != nil {
		return nil, err
	}
	// #388: 下载/解压可能持续较久，进入 drain 后不得暂存或重启。
	if err := p.checkDrain(); err != nil {
		return nil, err
	}
	if err := stageBinary(exePath, binaryPath); err != nil {
		return nil, err
	}

	backupPath := backupPathFor(exePath, current)
	pending := &PendingUpdate{
		From:      current,
		To:        cand.version.String(),
		Backup:    backupPath,
		New:       stagedPath(exePath),
		PID:       os.Getpid(),
		StartedAt: p.now(),
		Attempts:  1,
	}
	if previous, _ := readPending(pendingPath(p.dataDir)); previous != nil && previous.To == pending.To {
		pending.Attempts = previous.Attempts + 1
	}
	if err := p.checkDrain(); err != nil {
		_ = os.Remove(stagedPath(exePath))
		return nil, err
	}
	if err := writePending(pendingPath(p.dataDir), pending); err != nil {
		_ = os.Remove(stagedPath(exePath))
		return nil, fmt.Errorf("写入更新标记失败: %w", err)
	}
	if err := p.checkDrain(); err != nil {
		_ = removePending(pendingPath(p.dataDir))
		_ = os.Remove(stagedPath(exePath))
		return nil, err
	}
	if err := p.spawnRestarter(p.restartPlan(exePath, pending)); err != nil {
		_ = removePending(pendingPath(p.dataDir))
		_ = os.Remove(stagedPath(exePath))
		return nil, fmt.Errorf("启动重启器失败（当前二进制未改动）: %w", err)
	}
	keepLock = true
	p.logger.Info("updater: 更新已排期",
		"from", current, "to", pending.To, "asset", assetName, "backup", backupPath)
	return &updateOutcome{
		From:   current,
		To:     pending.To,
		Asset:  assetName,
		Backup: backupPath,
		New:    pending.New,
		PID:    pending.PID,
	}, nil
}

func (p *Plugin) ensureInstallable(current string, target plugin.Version) error {
	cmp, known := compareVersions(current, target)
	if !known {
		return nil
	}
	switch {
	case cmp == 0:
		return fmt.Errorf("已是最新版本 %s，未执行替换", current)
	case cmp < 0 && !p.cfg.allowDowngrade:
		return fmt.Errorf("拒绝降级：当前 %s，目标 %s（需要 plugins.updater.allow_downgrade=true）",
			current, target.String())
	default:
		return nil
	}
}

// rollbackUpdate 把最近一次成功版本的备份排期为新的二进制。
//
// marker 的 New 指向旧备份，Backup 指向当前二进制的新备份；重启器执行同一套
// 两步改名，因此回滚与更新的崩溃语义完全一致。
func (p *Plugin) rollbackUpdate(ctx context.Context, exePath string) (*updateOutcome, error) {
	exePath, err := filepath.Abs(exePath)
	if err != nil {
		return nil, err
	}
	releaseLock, err := acquireUpdateLock(exePath, p.alive)
	if err != nil {
		return nil, err
	}
	keepLock := false
	defer func() {
		if !keepLock {
			releaseLock()
		}
	}()

	current := p.currentVersion()
	lastGood, _ := p.lastGood(ctx)
	backup, ok := selectBackup(exePath, current, lastGood)
	if !ok {
		return nil, fmt.Errorf("没有可用的回滚备份（尚未成功更新过，或备份已被清理）")
	}
	destination := backupPathFor(exePath, current)
	if destination == backup.Path {
		return nil, fmt.Errorf("回滚目标与当前版本相同（%s）", current)
	}
	pending := &PendingUpdate{
		From:      current,
		To:        backup.Version,
		Backup:    destination,
		New:       backup.Path,
		PID:       os.Getpid(),
		StartedAt: p.now(),
		Attempts:  1,
	}
	if err := writePending(pendingPath(p.dataDir), pending); err != nil {
		return nil, fmt.Errorf("写入回滚标记失败: %w", err)
	}
	if err := p.spawnRestarter(p.restartPlan(exePath, pending)); err != nil {
		_ = removePending(pendingPath(p.dataDir))
		return nil, fmt.Errorf("启动重启器失败（当前二进制未改动）: %w", err)
	}
	keepLock = true
	p.logger.Info("updater: 回滚已排期", "from", current, "to", pending.To, "backup", backup.Path)
	return &updateOutcome{
		From:   current,
		To:     pending.To,
		Backup: destination,
		New:    backup.Path,
		PID:    pending.PID,
	}, nil
}

// restartPlan 是重启器脚本需要的全部路径与参数。
type restartPlan struct {
	ExePath    string
	NewPath    string
	BackupPath string
	MarkerPath string
	FailedPath string
	LockPath   string
	DataDir    string
	WorkDir    string
	LogPath    string
	ParentPID  int
	Grace      time.Duration
	Args       []string
}

func (p *Plugin) restartPlan(exePath string, pending *PendingUpdate) restartPlan {
	workDir, err := os.Getwd()
	if err != nil {
		workDir = filepath.Dir(exePath)
	}
	args := append([]string(nil), p.cfg.restartArgs...)
	if len(args) == 0 {
		args = append([]string(nil), os.Args[1:]...)
	}
	return restartPlan{
		ExePath:    exePath,
		NewPath:    pending.New,
		BackupPath: pending.Backup,
		MarkerPath: pendingPath(p.dataDir),
		FailedPath: failedPath(p.dataDir),
		LockPath:   lockPath(exePath),
		DataDir:    p.dataDir,
		WorkDir:    workDir,
		LogPath:    filepath.Join(p.dataDir, "restarter.log"),
		ParentPID:  os.Getpid(),
		Grace:      p.cfg.bootGrace,
		Args:       args,
	}
}

// handlePending 在插件 Setup 时确认/回滚上一次更新。
//
//   - 当前版本 == To：确认成功，清理标记，记录 last_good 与 history；
//   - 版本不同且标记已超过 boot_grace：恢复 backup，记录失败；
//   - 版本不同但仍在宽限内：留给重启器脚本，不做处理。
func (p *Plugin) handlePending(ctx context.Context) {
	exePath, err := p.executable()
	if err != nil {
		p.logger.Warn("updater: 无法定位可执行文件，跳过 pending 确认", "err", err)
		return
	}
	p.handlePendingAt(ctx, exePath)
}

func (p *Plugin) handlePendingAt(ctx context.Context, exePath string) {
	exePath, err := filepath.Abs(exePath)
	if err != nil {
		return
	}
	markerPath := pendingPath(p.dataDir)
	pending, err := readPending(markerPath)
	if err != nil {
		p.logger.Error("updater: 读取更新标记失败，保留原文件等待人工处理", "err", err, "path", markerPath)
		return
	}
	if pending == nil {
		p.consumeFailedMarker(ctx)
		releaseStaleUpdateLock(exePath, p.alive)
		return
	}

	current := p.currentVersion()
	if sameVersion(current, pending.To) {
		_ = removePending(markerPath)
		_ = removeFailedMarker(p.dataDir)
		p.setLastGood(ctx, pending.To)
		p.appendHistory(ctx, historyEntry{
			Action: pendingAction(pending),
			From:   pending.From,
			To:     pending.To,
			Result: "success",
			At:     p.now(),
		})
		if pending.New == stagedPath(exePath) {
			_ = os.Remove(pending.New)
		}
		_ = os.Remove(failedBinaryPath(exePath))
		pruneBackups(exePath, pending.Backup)
		releaseStaleUpdateLock(exePath, p.alive)
		p.logger.Info("updater: 更新确认成功", "from", pending.From, "to", pending.To)
		return
	}

	if age := p.now().Sub(pending.StartedAt); age < p.cfg.bootGrace {
		// 重启器只有在旧进程退出后才会把 New 改名到 exe；New 仍存在说明替换
		// 尚未发生，应继续等待。New 已消失而版本不匹配，则说明新二进制已经
		// 就位但版本错误，必须回滚，不能因为 StartedAt 较新就放过。
		if _, statErr := os.Stat(pending.New); statErr == nil {
			p.logger.Warn("updater: 检测到待确认更新，仍在启动宽限内且尚未替换",
				"current", current, "target", pending.To, "age", age.Round(time.Second))
			return
		}
		p.logger.Error("updater: 新二进制已就位但版本不匹配，立即回滚",
			"current", current, "target", pending.To)
	}

	detail := "无可用备份"
	if pending.Backup != "" {
		if err := restoreBackup(exePath, pending.Backup); err != nil {
			detail = "恢复备份失败: " + err.Error()
		} else {
			detail = "已恢复旧二进制，重启进程后生效"
		}
	}
	_ = removePending(markerPath)
	if pending.New == stagedPath(exePath) {
		_ = os.Remove(pending.New)
	}
	_ = removeFailedMarker(p.dataDir)
	p.appendHistory(ctx, historyEntry{
		Action: pendingAction(pending),
		From:   pending.From,
		To:     pending.To,
		Result: "failed",
		Detail: detail,
		At:     p.now(),
	})
	releaseStaleUpdateLock(exePath, p.alive)
	p.logger.Error("updater: 更新失败，已回滚二进制", "current", current, "target", pending.To, "detail", detail)
}

func (p *Plugin) consumeFailedMarker(ctx context.Context) {
	detail, err := readFailedMarker(p.dataDir)
	if err != nil || detail == "" {
		return
	}
	_ = removeFailedMarker(p.dataDir)
	p.appendHistory(ctx, historyEntry{Action: "update", Result: "failed", Detail: detail, At: p.now()})
	p.logger.Error("updater: 上次重启失败，已由重启器恢复旧二进制", "detail", detail)
}

func pendingAction(pending *PendingUpdate) string {
	from, err := plugin.ParseVersion(pending.From)
	if err != nil {
		return "apply"
	}
	to, err := plugin.ParseVersion(pending.To)
	if err != nil {
		return "apply"
	}
	if to.Compare(from) < 0 {
		return "rollback"
	}
	return "apply"
}
