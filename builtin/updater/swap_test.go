package updater

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPerformSwapAndRestore(t *testing.T) {
	dir := t.TempDir()
	exePath := filepath.Join(dir, "remilia")
	newPath := stagedPath(exePath)
	backupPath := backupPathFor(exePath, "2.0.0")
	if err := os.WriteFile(exePath, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newPath, []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	pending := &PendingUpdate{From: "2.0.0", To: "2.1.0", New: newPath, Backup: backupPath}
	if err := performSwap(exePath, pending); err != nil {
		t.Fatalf("performSwap: %v", err)
	}
	if got := readFileString(t, exePath); got != "new" {
		t.Fatalf("exe = %q", got)
	}
	if got := readFileString(t, backupPath); got != "old" {
		t.Fatalf("backup = %q", got)
	}
	if err := restoreBackup(exePath, backupPath); err != nil {
		t.Fatalf("restoreBackup: %v", err)
	}
	if got := readFileString(t, exePath); got != "old" {
		t.Fatalf("restored exe = %q", got)
	}
}

func TestPendingMarkerRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), pendingFileName)
	marker, err := readPending(path)
	if err != nil || marker != nil {
		t.Fatalf("missing marker = %+v, err=%v", marker, err)
	}
	want := &PendingUpdate{
		From: "2.0.0", To: "2.1.0", Backup: "b", New: "n", PID: 42,
		StartedAt: time.Date(2026, 12, 13, 1, 2, 3, 0, time.UTC), Attempts: 2,
	}
	if err := writePending(path, want); err != nil {
		t.Fatalf("writePending: %v", err)
	}
	got, err := readPending(path)
	if err != nil {
		t.Fatalf("readPending: %v", err)
	}
	if got.From != want.From || got.To != want.To || got.PID != want.PID ||
		got.Attempts != want.Attempts || !got.StartedAt.Equal(want.StartedAt) {
		t.Fatalf("marker = %+v, want %+v", got, want)
	}
	if err := removePending(path); err != nil {
		t.Fatal(err)
	}
	if err := removePending(path); err != nil {
		t.Fatalf("removePending should be idempotent: %v", err)
	}
}

func TestHandlePendingSuccess(t *testing.T) {
	dataDir := t.TempDir()
	exePath := exePathForTest(t)
	backup := backupPathFor(exePath, "1.9.0")
	if err := os.WriteFile(backup, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stagedPath(exePath), []byte("leftover"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath(exePath), []byte(`{"pid":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	p := newTestPlugin(t, "http://127.0.0.1:1", dataDir, exePath, "2.0.0")
	fixedNow := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return fixedNow }
	marker := &PendingUpdate{
		From: "1.9.0", To: "2.0.0", Backup: backup, New: stagedPath(exePath),
		PID: 1, StartedAt: fixedNow.Add(-time.Minute), Attempts: 1,
	}
	if err := writePending(pendingPath(dataDir), marker); err != nil {
		t.Fatal(err)
	}
	p.handlePendingAt(context.Background(), exePath)

	if exists(pendingPath(dataDir)) {
		t.Fatal("marker should be removed")
	}
	if exists(stagedPath(exePath)) {
		t.Fatal("staged .new should be removed")
	}
	if exists(lockPath(exePath)) {
		t.Fatal("lock should be released")
	}
	if good, ok := p.lastGood(context.Background()); !ok || good != "2.0.0" {
		t.Fatalf("last_good = %q, ok=%t", good, ok)
	}
	if !exists(backup) {
		t.Fatal("backup must be kept for /update rollback")
	}
	history := p.history(context.Background())
	if len(history) != 1 || history[0].Result != "success" || history[0].Action != "apply" {
		t.Fatalf("history = %+v", history)
	}
	// 幂等：再次调用不应追加记录。
	p.handlePendingAt(context.Background(), exePath)
	if got := len(p.history(context.Background())); got != 1 {
		t.Fatalf("history after second handle = %d", got)
	}
}

func TestHandlePendingRollbackAfterGrace(t *testing.T) {
	dataDir := t.TempDir()
	exePath := exePathForTest(t)
	if err := os.WriteFile(exePath, []byte("bad-new"), 0o755); err != nil {
		t.Fatal(err)
	}
	backup := backupPathFor(exePath, "1.9.0")
	if err := os.WriteFile(backup, []byte("good-old"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := newTestPlugin(t, "http://127.0.0.1:1", dataDir, exePath, "1.95.0")
	fixedNow := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return fixedNow }
	p.cfg.bootGrace = 10 * time.Second
	marker := &PendingUpdate{
		From: "1.95.0", To: "2.0.0", Backup: backup, New: stagedPath(exePath),
		PID: 1, StartedAt: fixedNow.Add(-time.Minute), Attempts: 1,
	}
	if err := writePending(pendingPath(dataDir), marker); err != nil {
		t.Fatal(err)
	}
	p.handlePendingAt(context.Background(), exePath)

	if got := readFileString(t, exePath); got != "good-old" {
		t.Fatalf("exe = %q, want restored old binary", got)
	}
	if exists(pendingPath(dataDir)) {
		t.Fatal("marker should be removed after rollback")
	}
	history := p.history(context.Background())
	if len(history) != 1 || history[0].Result != "failed" {
		t.Fatalf("history = %+v", history)
	}
}

func TestHandlePendingYoungMarkerDeferred(t *testing.T) {
	dataDir := t.TempDir()
	exePath := exePathForTest(t)
	backup := backupPathFor(exePath, "1.9.0")
	if err := os.WriteFile(backup, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := newTestPlugin(t, "http://127.0.0.1:1", dataDir, exePath, "1.95.0")
	fixedNow := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return fixedNow }
	p.cfg.bootGrace = time.Minute
	if err := os.WriteFile(stagedPath(exePath), []byte("staged"), 0o755); err != nil {
		t.Fatal(err)
	}
	marker := &PendingUpdate{
		From: "1.95.0", To: "2.0.0", Backup: backup, New: stagedPath(exePath),
		PID: 1, StartedAt: fixedNow, Attempts: 1,
	}
	if err := writePending(pendingPath(dataDir), marker); err != nil {
		t.Fatal(err)
	}
	p.handlePendingAt(context.Background(), exePath)
	if !exists(pendingPath(dataDir)) {
		t.Fatal("young marker should be left for the restarter")
	}
	if got := readFileString(t, exePath); got != "old-binary" {
		t.Fatalf("exe = %q, should not be changed during grace", got)
	}
}

func TestHandlePendingRollbackWhenSwapAlreadyApplied(t *testing.T) {
	dataDir := t.TempDir()
	exePath := exePathForTest(t)
	backup := backupPathFor(exePath, "1.9.0")
	if err := os.WriteFile(backup, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := newTestPlugin(t, "http://127.0.0.1:1", dataDir, exePath, "1.95.0")
	fixedNow := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return fixedNow }
	p.cfg.bootGrace = time.Minute
	// New 不存在：模拟重启器在宽限内已经完成替换，但新二进制版本错误。
	marker := &PendingUpdate{
		From: "1.95.0", To: "2.0.0", Backup: backup, New: stagedPath(exePath),
		PID: 1, StartedAt: fixedNow, Attempts: 1,
	}
	if err := writePending(pendingPath(dataDir), marker); err != nil {
		t.Fatal(err)
	}
	p.handlePendingAt(context.Background(), exePath)
	if got := readFileString(t, exePath); got != "old" {
		t.Fatalf("exe = %q, want restored backup", got)
	}
	if exists(pendingPath(dataDir)) {
		t.Fatal("marker should be removed after immediate rollback")
	}
}

func TestHandlePendingConsumesFailedMarker(t *testing.T) {
	dataDir := t.TempDir()
	exePath := exePathForTest(t)
	p := newTestPlugin(t, "http://127.0.0.1:1", dataDir, exePath, "2.0.0")
	if err := writeFailedMarker(dataDir, "new process exited during boot grace"); err != nil {
		t.Fatal(err)
	}
	p.handlePendingAt(context.Background(), exePath)
	if exists(failedPath(dataDir)) {
		t.Fatal("failed marker should be consumed")
	}
	history := p.history(context.Background())
	if len(history) != 1 || history[0].Result != "failed" ||
		!strings.Contains(history[0].Detail, "boot grace") {
		t.Fatalf("history = %+v", history)
	}
}

func TestAcquireUpdateLock(t *testing.T) {
	exePath := exePathForTest(t)
	alive := false
	release, err := acquireUpdateLock(exePath, func(int) bool { return alive })
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if !exists(lockPath(exePath)) {
		t.Fatal("lock file missing")
	}
	alive = true
	if _, err := acquireUpdateLock(exePath, func(int) bool { return alive }); err == nil {
		t.Fatal("second acquire should fail while PID is alive")
	}
	alive = false
	release()
	if exists(lockPath(exePath)) {
		t.Fatal("release should remove lock")
	}

	// 陈旧锁：PID 已退出。
	if err := os.WriteFile(lockPath(exePath), []byte(`{"pid":999999,"started_at":"2026-12-13T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	release, err = acquireUpdateLock(exePath, func(int) bool { return false })
	if err != nil {
		t.Fatalf("stale lock acquire: %v", err)
	}
	release()
}

func TestSelectBackupPrefersLastGood(t *testing.T) {
	exePath := exePathForTest(t)
	base := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	for i, version := range []string{"1.9.0", "2.0.0", "2.1.0"} {
		path := backupPathFor(exePath, version)
		if err := os.WriteFile(path, []byte(version), 0o755); err != nil {
			t.Fatal(err)
		}
		stamp := base.Add(time.Duration(i) * time.Second)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	backup, ok := selectBackup(exePath, "2.2.0", "2.0.0")
	if !ok || !sameVersion(backup.Version, "2.0.0") {
		t.Fatalf("last_good backup = %+v, ok=%t", backup, ok)
	}
	backup, ok = selectBackup(exePath, "2.2.0", "")
	if !ok || !sameVersion(backup.Version, "2.1.0") {
		t.Fatalf("highest backup = %+v, ok=%t", backup, ok)
	}
	backup, ok = selectBackup(exePath, "2.1.0", "")
	if !ok || sameVersion(backup.Version, "2.1.0") {
		t.Fatalf("current version must be excluded: %+v", backup)
	}
}

func TestPruneBackups(t *testing.T) {
	exePath := exePathForTest(t)
	now := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	for i, version := range []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0"} {
		path := backupPathFor(exePath, version)
		if err := os.WriteFile(path, []byte(version), 0o755); err != nil {
			t.Fatal(err)
		}
		stamp := now.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	keep := backupPathFor(exePath, "1.0.0")
	pruneBackups(exePath, keep)
	if !exists(keep) {
		t.Fatal("keep backup must survive pruning")
	}
	if got := len(listBackups(exePath)); got != maxBackups {
		t.Fatalf("backups = %d, want %d", got, maxBackups)
	}
}

func TestRenderRestarterScripts(t *testing.T) {
	plan := restartPlan{
		ExePath:    `C:\remilia dir\remilia.exe`,
		NewPath:    `C:\remilia dir\remilia.exe.new`,
		BackupPath: `C:\remilia dir\remilia.exe.bak-2.0.0`,
		MarkerPath: `C:\remilia dir\pending.json`,
		FailedPath: `C:\remilia dir\update-failed`,
		LockPath:   `C:\remilia dir\remilia.exe.updater.lock`,
		WorkDir:    `C:\remilia dir`,
		ParentPID:  4242,
		Grace:      60 * time.Second,
		Args:       []string{"--config=config v2.yaml"},
	}
	shell := renderShellScript(plan)
	for _, want := range []string{"mv -f", "kill -0", "4242", "sleep 60", "pending.json"} {
		if !strings.Contains(shell, want) {
			t.Fatalf("shell script missing %q:\n%s", want, shell)
		}
	}
	batch := renderBatchScript(plan)
	for _, want := range []string{"tasklist", "move /Y", "4242", "ping -n 61", "pending.json"} {
		if !strings.Contains(batch, want) {
			t.Fatalf("batch script missing %q:\n%s", want, batch)
		}
	}
	if !strings.Contains(batch, "\r\n") {
		t.Fatal("batch script should use CRLF")
	}
}
