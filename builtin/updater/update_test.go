package updater

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestApplyStagesVerifiedBinaryAndFinalizes(t *testing.T) {
	dataDir := t.TempDir()
	exePath := exePathForTest(t)
	name, archive := archiveForRuntime(t, []byte("new-binary"))
	srv := newReleaseServer(t, "remilia-v2.1.0", map[string][]byte{name: archive}, true, nil)
	p := newTestPlugin(t, srv.URL, dataDir, exePath, "2.0.0")
	fake := &fakeRestarter{swap: true}
	p.spawnRestarter = fake.spawn

	outcome, err := p.applyUpdate(context.Background(), exePath)
	if err != nil {
		t.Fatalf("applyUpdate: %v", err)
	}
	if outcome.From != "2.0.0" || outcome.To != "2.1.0" {
		t.Fatalf("outcome = %+v", outcome)
	}
	if got := readFileString(t, exePath); got != "new-binary" {
		t.Fatalf("exe = %q, want new-binary", got)
	}
	backup := backupPathFor(exePath, "2.0.0")
	if got := readFileString(t, backup); got != "old-binary" {
		t.Fatalf("backup = %q, want old-binary", got)
	}
	plan := fake.last(t)
	if plan.ParentPID <= 0 || plan.MarkerPath != pendingPath(dataDir) {
		t.Fatalf("plan = %+v", plan)
	}
	marker, err := readPending(pendingPath(dataDir))
	if err != nil || marker == nil {
		t.Fatalf("pending marker = %+v, err=%v", marker, err)
	}
	if marker.To != "2.1.0" || marker.From != "2.0.0" || marker.Attempts != 1 {
		t.Fatalf("marker = %+v", marker)
	}
	if !exists(lockPath(exePath)) {
		t.Fatal("apply should keep updater.lock for the restarted process")
	}

	// 模拟新进程启动后版本匹配：确认成功，记录 last_good/history。
	p.version.Distribution = "2.1.0"
	p.handlePendingAt(context.Background(), exePath)
	if exists(pendingPath(dataDir)) {
		t.Fatal("pending marker should be removed after successful boot")
	}
	if exists(lockPath(exePath)) {
		t.Fatal("updater.lock should be released after confirmation")
	}
	if good, ok := p.lastGood(context.Background()); !ok || good != "2.1.0" {
		t.Fatalf("last_good = %q, ok=%t", good, ok)
	}
	history := p.history(context.Background())
	if len(history) != 1 || history[0].Action != "apply" || history[0].Result != "success" {
		t.Fatalf("history = %+v", history)
	}
}

func TestApplyRejectsChecksumMismatch(t *testing.T) {
	dataDir := t.TempDir()
	exePath := exePathForTest(t)
	name, archive := archiveForRuntime(t, []byte("new-binary"))
	badSums := checksumsFor(map[string][]byte{name: []byte("tampered")})
	srv := newReleaseServer(t, "remilia-v2.1.0", map[string][]byte{name: archive}, true, badSums)
	p := newTestPlugin(t, srv.URL, dataDir, exePath, "2.0.0")
	fake := &fakeRestarter{}
	p.spawnRestarter = fake.spawn

	_, err := p.applyUpdate(context.Background(), exePath)
	if err == nil || !strings.Contains(err.Error(), "完整性校验失败") {
		t.Fatalf("err = %v, want checksum failure", err)
	}
	if got := readFileString(t, exePath); got != "old-binary" {
		t.Fatalf("exe changed on checksum mismatch: %q", got)
	}
	if exists(pendingPath(dataDir)) || exists(stagedPath(exePath)) || exists(lockPath(exePath)) {
		t.Fatal("failed apply must clean marker/.new/lock")
	}
	if len(fake.plans) != 0 {
		t.Fatal("restarter must not be called on verification failure")
	}
}

func TestApplyRejectsMissingChecksums(t *testing.T) {
	dataDir := t.TempDir()
	exePath := exePathForTest(t)
	name, archive := archiveForRuntime(t, []byte("new-binary"))
	srv := newReleaseServer(t, "remilia-v2.1.0", map[string][]byte{name: archive}, false, nil)
	p := newTestPlugin(t, srv.URL, dataDir, exePath, "2.0.0")
	p.spawnRestarter = (&fakeRestarter{}).spawn

	_, err := p.applyUpdate(context.Background(), exePath)
	if err == nil || !strings.Contains(err.Error(), "缺少 checksums.txt") {
		t.Fatalf("err = %v, want missing checksums", err)
	}
	if got := readFileString(t, exePath); got != "old-binary" {
		t.Fatalf("exe changed: %q", got)
	}
}

func TestApplyRejectsMissingChecksumEntry(t *testing.T) {
	dataDir := t.TempDir()
	exePath := exePathForTest(t)
	name, archive := archiveForRuntime(t, []byte("new-binary"))
	sums := checksumsFor(map[string][]byte{"other-file": []byte("x")})
	srv := newReleaseServer(t, "remilia-v2.1.0", map[string][]byte{name: archive}, true, sums)
	p := newTestPlugin(t, srv.URL, dataDir, exePath, "2.0.0")
	p.spawnRestarter = (&fakeRestarter{}).spawn

	_, err := p.applyUpdate(context.Background(), exePath)
	if err == nil || !strings.Contains(err.Error(), "没有") {
		t.Fatalf("err = %v, want missing checksum entry", err)
	}
}

func TestApplyRejectsAttestationFailure(t *testing.T) {
	dataDir := t.TempDir()
	exePath := exePathForTest(t)
	name, archive := archiveForRuntime(t, []byte("new-binary"))
	srv := newReleaseServer(t, "remilia-v2.1.0", map[string][]byte{name: archive}, true, nil)
	p := newTestPlugin(t, srv.URL, dataDir, exePath, "2.0.0")
	p.spawnRestarter = (&fakeRestarter{}).spawn
	p.cfg.attestationCommand = "gh"
	var gotArgs []string
	p.execCommand = func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		gotArgs = append([]string(nil), args...)
		return exec.CommandContext(ctx, os.Args[0], "-test.run=TestAttestationHelper")
	}
	t.Setenv("UPDATER_ATTEST_HELPER", "1")
	t.Setenv("UPDATER_ATTEST_FAIL", "1")

	_, err := p.applyUpdate(context.Background(), exePath)
	if err == nil || !strings.Contains(err.Error(), "attestation 校验失败") {
		t.Fatalf("err = %v, want attestation failure", err)
	}
	want := []string{"attestation", "verify"}
	if len(gotArgs) < 2 || gotArgs[0] != want[0] || gotArgs[1] != want[1] {
		t.Fatalf("attestation args = %v", gotArgs)
	}
	if !strings.Contains(strings.Join(gotArgs, " "), "--repo owner/repo") {
		t.Fatalf("attestation args missing repo: %v", gotArgs)
	}
	if got := readFileString(t, exePath); got != "old-binary" {
		t.Fatalf("exe changed on attestation failure: %q", got)
	}
}

// TestAttestationHelper 只作为 p.execCommand 拉起的子进程运行。
func TestAttestationHelper(t *testing.T) {
	if os.Getenv("UPDATER_ATTEST_HELPER") != "1" {
		t.Skip("helper only runs as a child process")
	}
	if os.Getenv("UPDATER_ATTEST_FAIL") == "1" {
		t.Fatalf("fake attestation failure")
	}
}

func TestApplyRejectsDowngradeUnlessAllowed(t *testing.T) {
	dataDir := t.TempDir()
	exePath := exePathForTest(t)
	name, archive := archiveForRuntime(t, []byte("new-binary"))
	srv := newReleaseServer(t, "remilia-v2.1.0", map[string][]byte{name: archive}, true, nil)
	p := newTestPlugin(t, srv.URL, dataDir, exePath, "2.2.0")
	p.spawnRestarter = (&fakeRestarter{}).spawn

	if _, err := p.applyUpdate(context.Background(), exePath); err == nil || !strings.Contains(err.Error(), "拒绝降级") {
		t.Fatalf("err = %v, want downgrade rejection", err)
	}
	if got := readFileString(t, exePath); got != "old-binary" {
		t.Fatalf("exe changed: %q", got)
	}

	p.cfg.allowDowngrade = true
	if _, err := p.applyUpdate(context.Background(), exePath); err != nil {
		t.Fatalf("allow_downgrade apply: %v", err)
	}
}

func TestApplyRejectsSameVersion(t *testing.T) {
	dataDir := t.TempDir()
	exePath := exePathForTest(t)
	name, archive := archiveForRuntime(t, []byte("new-binary"))
	srv := newReleaseServer(t, "remilia-v2.1.0", map[string][]byte{name: archive}, true, nil)
	p := newTestPlugin(t, srv.URL, dataDir, exePath, "2.1.0")
	p.spawnRestarter = (&fakeRestarter{}).spawn
	if _, err := p.applyUpdate(context.Background(), exePath); err == nil || !strings.Contains(err.Error(), "已是最新版本") {
		t.Fatalf("err = %v, want same-version rejection", err)
	}
}

func TestApplySpawnFailureCleansUp(t *testing.T) {
	dataDir := t.TempDir()
	exePath := exePathForTest(t)
	name, archive := archiveForRuntime(t, []byte("new-binary"))
	srv := newReleaseServer(t, "remilia-v2.1.0", map[string][]byte{name: archive}, true, nil)
	p := newTestPlugin(t, srv.URL, dataDir, exePath, "2.0.0")
	fake := &fakeRestarter{err: context.DeadlineExceeded}
	p.spawnRestarter = fake.spawn

	_, err := p.applyUpdate(context.Background(), exePath)
	if err == nil || !strings.Contains(err.Error(), "启动重启器失败") {
		t.Fatalf("err = %v, want restarter failure", err)
	}
	if got := readFileString(t, exePath); got != "old-binary" {
		t.Fatalf("exe changed: %q", got)
	}
	if exists(pendingPath(dataDir)) || exists(stagedPath(exePath)) || exists(lockPath(exePath)) {
		t.Fatal("spawn failure must clean marker/.new/lock")
	}
}

func TestApplyIncrementsAttemptsForSameTarget(t *testing.T) {
	dataDir := t.TempDir()
	exePath := exePathForTest(t)
	name, archive := archiveForRuntime(t, []byte("new-binary"))
	srv := newReleaseServer(t, "remilia-v2.1.0", map[string][]byte{name: archive}, true, nil)
	p := newTestPlugin(t, srv.URL, dataDir, exePath, "2.0.0")
	p.spawnRestarter = (&fakeRestarter{}).spawn
	if err := writePending(pendingPath(dataDir), &PendingUpdate{
		From: "2.0.0", To: "2.1.0", Attempts: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.applyUpdate(context.Background(), exePath); err != nil {
		t.Fatalf("applyUpdate: %v", err)
	}
	marker, err := readPending(pendingPath(dataDir))
	if err != nil || marker == nil {
		t.Fatalf("marker = %+v, err=%v", marker, err)
	}
	if marker.Attempts != 2 {
		t.Fatalf("attempts = %d, want 2", marker.Attempts)
	}
}

func TestRollbackUsesLastGoodBackup(t *testing.T) {
	dataDir := t.TempDir()
	exePath := exePathForTest(t)
	if err := os.WriteFile(exePath, []byte("bad-new"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldBackup := backupPathFor(exePath, "2.0.0")
	if err := os.WriteFile(oldBackup, []byte("good-old"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := newTestPlugin(t, "http://127.0.0.1:1", dataDir, exePath, "2.1.0")
	p.setLastGood(context.Background(), "2.0.0")
	fake := &fakeRestarter{swap: true}
	p.spawnRestarter = fake.spawn

	outcome, err := p.rollbackUpdate(context.Background(), exePath)
	if err != nil {
		t.Fatalf("rollbackUpdate: %v", err)
	}
	if outcome.From != "2.1.0" || outcome.To != "2.0.0" {
		t.Fatalf("outcome = %+v", outcome)
	}
	if got := readFileString(t, exePath); got != "good-old" {
		t.Fatalf("exe = %q, want good-old", got)
	}
	if got := readFileString(t, backupPathFor(exePath, "2.1.0")); got != "bad-new" {
		t.Fatalf("new backup = %q, want bad-new", got)
	}
	p.version.Distribution = "2.0.0"
	p.handlePendingAt(context.Background(), exePath)
	if exists(pendingPath(dataDir)) {
		t.Fatal("rollback marker should be removed after confirmation")
	}
	if good, _ := p.lastGood(context.Background()); good != "2.0.0" {
		t.Fatalf("last_good = %q", good)
	}
	history := p.history(context.Background())
	if len(history) != 1 || history[0].Action != "rollback" || history[0].Result != "success" {
		t.Fatalf("history = %+v", history)
	}
}

func TestRollbackWithoutBackup(t *testing.T) {
	dataDir := t.TempDir()
	exePath := exePathForTest(t)
	p := newTestPlugin(t, "http://127.0.0.1:1", dataDir, exePath, "2.1.0")
	if _, err := p.rollbackUpdate(context.Background(), exePath); err == nil || !strings.Contains(err.Error(), "没有可用的回滚备份") {
		t.Fatalf("err = %v, want no backup", err)
	}
}

func TestApplyLockBusy(t *testing.T) {
	dataDir := t.TempDir()
	exePath := exePathForTest(t)
	p := newTestPlugin(t, "http://127.0.0.1:1", dataDir, exePath, "2.0.0")
	p.alive = func(int) bool { return true }
	if err := os.WriteFile(lockPath(exePath), []byte(`{"pid":123,"started_at":"2026-12-13T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := p.applyUpdate(context.Background(), exePath); err == nil || !strings.Contains(err.Error(), "另一个更新流程") {
		t.Fatalf("err = %v, want lock busy", err)
	}
}
