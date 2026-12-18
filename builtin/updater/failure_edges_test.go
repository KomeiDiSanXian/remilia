package updater

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type tarFixtureEntry struct {
	name     string
	typeflag byte
	linkname string
	content  string
}

func writeTarGzFixture(t *testing.T, entries []tarFixtureEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, entry := range entries {
		mode := int64(0o755)
		typ := entry.typeflag
		if typ == 0 {
			typ = tar.TypeReg
		}
		if typ == tar.TypeSymlink || typ == tar.TypeLink {
			mode = 0o777
		}
		hdr := &tar.Header{
			Name:     entry.name,
			Typeflag: typ,
			Linkname: entry.linkname,
			Mode:     mode,
			Size:     int64(len(entry.content)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar WriteHeader %q: %v", entry.name, err)
		}
		if len(entry.content) > 0 {
			if _, err := tw.Write([]byte(entry.content)); err != nil {
				t.Fatalf("tar Write %q: %v", entry.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar Close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip Close: %v", err)
	}
	return buf.Bytes()
}

type zipFixtureEntry struct {
	name    string
	mode    os.FileMode
	content string
}

func writeZipFixture(t *testing.T, entries []zipFixtureEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, entry := range entries {
		hdr := &zip.FileHeader{Name: entry.name, Method: zip.Deflate}
		hdr.SetMode(entry.mode)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("zip CreateHeader %q: %v", entry.name, err)
		}
		if _, err := io.WriteString(w, entry.content); err != nil {
			t.Fatalf("zip Write %q: %v", entry.name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip Close: %v", err)
	}
	return buf.Bytes()
}

// TestExtractBinaryRejectsSymlinksAndNeutralizesTraversal 覆盖 #401：
// 符号链接条目不得被当成可执行文件解压；带 ../ 的归档条目只能落在目标
// 解压目录内，不能写出目录外文件。
func TestExtractBinaryRejectsSymlinksAndNeutralizesTraversal(t *testing.T) {
	outsideDir := t.TempDir()
	outside := filepath.Join(outsideDir, "pwned")
	if err := os.WriteFile(outside, []byte("sentinel"), 0o600); err != nil {
		t.Fatalf("WriteFile sentinel: %v", err)
	}

	t.Run("tar symlink skipped", func(t *testing.T) {
		archive := filepath.Join(t.TempDir(), "asset.tar.gz")
		data := writeTarGzFixture(t, []tarFixtureEntry{{
			name: "remilia", typeflag: tar.TypeSymlink, linkname: outside,
		}})
		if err := os.WriteFile(archive, data, 0o600); err != nil {
			t.Fatalf("WriteFile archive: %v", err)
		}
		dest := t.TempDir()
		if _, err := extractBinary(archive, dest, "remilia"); err == nil || !strings.Contains(err.Error(), "未找到") {
			t.Fatalf("extract symlink-only tar = %v, want missing binary", err)
		}
		if _, err := os.Lstat(filepath.Join(dest, "remilia")); !os.IsNotExist(err) {
			t.Fatalf("symlink entry materialized in dest: %v", err)
		}
		if raw, err := os.ReadFile(outside); err != nil || string(raw) != "sentinel" {
			t.Fatalf("outside sentinel changed: %q %v", raw, err)
		}
	})

	t.Run("tar traversal stays inside dest", func(t *testing.T) {
		archive := filepath.Join(t.TempDir(), "asset.tar.gz")
		data := writeTarGzFixture(t, []tarFixtureEntry{{
			name: "../../evil/remilia", content: "safe-tar-bin",
		}})
		if err := os.WriteFile(archive, data, 0o600); err != nil {
			t.Fatalf("WriteFile archive: %v", err)
		}
		dest := filepath.Join(t.TempDir(), "dest")
		path, err := extractBinary(archive, dest, "remilia")
		if err != nil {
			t.Fatalf("extract traversal tar: %v", err)
		}
		if path != filepath.Join(dest, "remilia") {
			t.Fatalf("extracted path = %q, want %q", path, filepath.Join(dest, "remilia"))
		}
		if raw, err := os.ReadFile(path); err != nil || string(raw) != "safe-tar-bin" {
			t.Fatalf("extracted content = %q/%v", raw, err)
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(filepath.Dir(dest)), "evil", "remilia")); !os.IsNotExist(err) {
			t.Fatalf("tar traversal escaped dest: %v", err)
		}
	})

	t.Run("zip symlink skipped", func(t *testing.T) {
		archive := filepath.Join(t.TempDir(), "asset.zip")
		data := writeZipFixture(t, []zipFixtureEntry{{
			name: "remilia", mode: os.ModeSymlink | 0o777, content: outside,
		}})
		if err := os.WriteFile(archive, data, 0o600); err != nil {
			t.Fatalf("WriteFile archive: %v", err)
		}
		dest := t.TempDir()
		if _, err := extractBinary(archive, dest, "remilia"); err == nil || !strings.Contains(err.Error(), "未找到") {
			t.Fatalf("extract symlink-only zip = %v, want missing binary", err)
		}
		if _, err := os.Lstat(filepath.Join(dest, "remilia")); !os.IsNotExist(err) {
			t.Fatalf("zip symlink materialized in dest: %v", err)
		}
	})

	t.Run("zip traversal stays inside dest", func(t *testing.T) {
		archive := filepath.Join(t.TempDir(), "asset.zip")
		data := writeZipFixture(t, []zipFixtureEntry{{
			name: "../../evil/remilia", mode: 0o755, content: "safe-zip-bin",
		}})
		if err := os.WriteFile(archive, data, 0o600); err != nil {
			t.Fatalf("WriteFile archive: %v", err)
		}
		dest := filepath.Join(t.TempDir(), "dest")
		path, err := extractBinary(archive, dest, "remilia")
		if err != nil {
			t.Fatalf("extract traversal zip: %v", err)
		}
		if path != filepath.Join(dest, "remilia") {
			t.Fatalf("extracted zip path = %q", path)
		}
		if raw, err := os.ReadFile(path); err != nil || string(raw) != "safe-zip-bin" {
			t.Fatalf("extracted zip content = %q/%v", raw, err)
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(filepath.Dir(dest)), "evil", "remilia")); !os.IsNotExist(err) {
			t.Fatalf("zip traversal escaped dest: %v", err)
		}
	})
}

// TestApplySuccessWithAttestationCommand 覆盖 #401：配置 attestation_command
// 且校验命令成功时更新成功，命令参数包含 verify/file/--repo。
func TestApplySuccessWithAttestationCommand(t *testing.T) {
	dataDir := t.TempDir()
	exePath := exePathForTest(t)
	name, archive := archiveForRuntime(t, []byte("new-binary"))
	srv := newReleaseServer(t, "remilia-v2.1.0", map[string][]byte{name: archive}, true, nil)
	p := newTestPlugin(t, srv.URL, dataDir, exePath, "2.0.0")
	fake := &fakeRestarter{swap: true}
	p.spawnRestarter = fake.spawn
	p.cfg.attestationCommand = "gh"
	var gotArgs []string
	p.execCommand = func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		gotArgs = append([]string(nil), args...)
		return exec.CommandContext(ctx, os.Args[0], "-test.run=TestAttestationHelper")
	}
	t.Setenv("UPDATER_ATTEST_HELPER", "1")
	t.Setenv("UPDATER_ATTEST_FAIL", "")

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
	joined := strings.Join(gotArgs, " ")
	for _, want := range []string{"attestation", "verify", "--repo owner/repo"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("attestation args = %v, missing %q", gotArgs, want)
		}
	}
}

// TestCorruptPendingMarkerPreserved 覆盖 #401：损坏的 pending.json 不得被
// 静默删除/覆盖，也不得触发替换，应保留原文件并记录错误。
func TestCorruptPendingMarkerPreserved(t *testing.T) {
	dataDir := t.TempDir()
	exePath := exePathForTest(t)
	p := newTestPlugin(t, "http://127.0.0.1:1", dataDir, exePath, "2.0.0")
	markerPath := pendingPath(dataDir)
	corrupt := []byte("{not-json")
	if err := os.WriteFile(markerPath, corrupt, 0o600); err != nil {
		t.Fatalf("WriteFile marker: %v", err)
	}
	p.handlePendingAt(context.Background(), exePath)
	if raw, err := os.ReadFile(markerPath); err != nil || string(raw) != string(corrupt) {
		t.Fatalf("corrupt pending marker changed: %q err=%v", raw, err)
	}
	if got := readFileString(t, exePath); got != "old-binary" {
		t.Fatalf("exe changed with corrupt marker: %q", got)
	}
	if history := p.history(context.Background()); len(history) != 0 {
		t.Fatalf("corrupt marker produced history: %+v", history)
	}
	if _, err := readPending(markerPath); err == nil || !strings.Contains(err.Error(), "解析更新标记失败") {
		t.Fatalf("readPending corrupt = %v, want parse error", err)
	}
}

// TestRollbackFailurePaths 覆盖 #401：rollbackUpdate 拉起重启器失败必须清理
// marker/lock 且不改二进制；handlePendingAt 恢复备份失败仍需移除 marker 并
// 记录失败历史。
func TestRollbackFailurePaths(t *testing.T) {
	t.Run("rollback spawn failure cleans marker and lock", func(t *testing.T) {
		dataDir := t.TempDir()
		exePath := exePathForTest(t)
		if err := os.WriteFile(backupPathFor(exePath, "2.0.0"), []byte("good-old"), 0o755); err != nil {
			t.Fatalf("WriteFile backup: %v", err)
		}
		p := newTestPlugin(t, "http://127.0.0.1:1", dataDir, exePath, "2.1.0")
		p.spawnRestarter = (&fakeRestarter{err: context.DeadlineExceeded}).spawn
		if _, err := p.rollbackUpdate(context.Background(), exePath); err == nil || !strings.Contains(err.Error(), "启动重启器失败") {
			t.Fatalf("rollbackUpdate err = %v, want restarter failure", err)
		}
		if exists(pendingPath(dataDir)) || exists(lockPath(exePath)) {
			t.Fatal("failed rollback left pending marker or lock")
		}
		if got := readFileString(t, exePath); got != "old-binary" {
			t.Fatalf("failed rollback changed exe: %q", got)
		}
	})

	t.Run("pending rollback restore failure recorded", func(t *testing.T) {
		dataDir := t.TempDir()
		exePath := exePathForTest(t)
		p := newTestPlugin(t, "http://127.0.0.1:1", dataDir, exePath, "1.95.0")
		missingBackup := backupPathFor(exePath, "1.9.0")
		marker := &PendingUpdate{
			From: "1.95.0", To: "2.0.0", Backup: missingBackup, New: stagedPath(exePath),
			PID: 1, StartedAt: time.Date(2026, 12, 13, 11, 59, 0, 0, time.UTC), Attempts: 1,
		}
		if err := writePending(pendingPath(dataDir), marker); err != nil {
			t.Fatalf("writePending: %v", err)
		}
		p.handlePendingAt(context.Background(), exePath)
		if exists(pendingPath(dataDir)) {
			t.Fatal("failed restore left pending marker")
		}
		if got := readFileString(t, exePath); got != "old-binary" {
			t.Fatalf("failed restore modified exe: %q", got)
		}
		history := p.history(context.Background())
		if len(history) != 1 || history[0].Result != "failed" ||
			!strings.Contains(history[0].Detail, "恢复备份失败") {
			t.Fatalf("history = %+v, want restore failure detail", history)
		}
	})
}

type roundTripErrorFunc func(*http.Request) (*http.Response, error)

func (f roundTripErrorFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// TestUpdaterNetworkAndHTTPErrorRedaction 覆盖 #401：下载/Release API 的
// 网络与 HTTP 错误不得泄露 URL 中的 userinfo 或 query token。
func TestUpdaterNetworkAndHTTPErrorRedaction(t *testing.T) {
	const secret = "UPDATER-SECRET-TOKEN"
	sentinels := []string{secret, "user:pass"}
	client := &http.Client{Transport: roundTripErrorFunc(func(req *http.Request) (*http.Response, error) {
		return nil, errors.New("dial rejected")
	})}
	rawURL := "http://user:pass@127.0.0.1:1/asset?token=" + secret
	dest := filepath.Join(t.TempDir(), "asset")
	_, err := downloadFile(context.Background(), client, rawURL, dest, false)
	if err == nil || !strings.Contains(err.Error(), "下载失败") {
		t.Fatalf("downloadFile err = %v, want failure", err)
	}
	for _, sentinel := range sentinels {
		if strings.Contains(err.Error(), sentinel) {
			t.Fatalf("download error leaked %q: %v", sentinel, err)
		}
	}

	statusClient := &http.Client{Transport: roundTripErrorFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	_, err = downloadFile(context.Background(), statusClient, rawURL, dest, false)
	if err == nil {
		t.Fatal("downloadFile 502 unexpectedly succeeded")
	}
	for _, sentinel := range append(sentinels, "502") {
		if sentinel == "502" {
			if !strings.Contains(err.Error(), "502") {
				t.Fatalf("status error = %v, want HTTP status", err)
			}
			continue
		}
		if strings.Contains(err.Error(), sentinel) {
			t.Fatalf("status error leaked %q: %v", sentinel, err)
		}
	}

	// net/url 包装错误同样不能把完整 URL 带入 Release API 错误。
	p := newTestPlugin(t, "http://user:pass@127.0.0.1:1?token="+secret, t.TempDir(), exePathForTest(t), "2.0.0")
	p.client.hc = client
	_, err = p.fetchLatest(context.Background())
	if err == nil {
		t.Fatal("fetchLatest unexpectedly succeeded")
	}
	for _, sentinel := range sentinels {
		if strings.Contains(err.Error(), sentinel) {
			t.Fatalf("fetchLatest error leaked %q: %v", sentinel, err)
		}
	}
	if got := redactURL(rawURL); strings.Contains(got, secret) || strings.Contains(got, "pass") || !strings.HasPrefix(got, "http://127.0.0.1:1/asset") {
		t.Fatalf("redactURL(%q) = %q", rawURL, got)
	}
	if got := redactURL("https://user:pass@host/%zz?token=" + secret); strings.Contains(got, "pass") || strings.Contains(got, secret) || got != "https://host/%zz" {
		t.Fatalf("redactURL malformed = %q", got)
	}
}
