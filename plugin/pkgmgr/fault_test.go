package pkgmgr

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func writeServerCert(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ca.pem")
	data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	writeTestFile(t, path, data)
	return path
}

func serveRegistryFiles(t *testing.T, regDir string, wrap func(http.Handler) http.Handler) (*httptest.Server, string) {
	t.Helper()
	base := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rel := strings.TrimPrefix(r.URL.Path, "/registry/")
		if rel == r.URL.Path || rel == "" || strings.Contains(rel, "..") {
			http.NotFound(w, r)
			return
		}
		data, err := os.ReadFile(filepath.Join(regDir, filepath.FromSlash(rel)))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	})
	var h http.Handler = base
	if wrap != nil {
		h = wrap(base)
	}
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	return srv, writeServerCert(t, srv)
}

func TestInstallFromHTTPSWithTokenRetryAndCAFile(t *testing.T) {
	env := newTestEnv(t)
	reg := env.newRegistry()
	reg.addWasm(env.key, "secure", "1.0.0", "", "", minimalWasm("secure"))
	const token = "HTTPS_REGISTRY_TOKEN_SENTINEL"
	t.Setenv("PKG_TEST_TOKEN", token)
	var indexAttempts atomic.Int32
	var seenAuth atomic.Bool
	srv, ca := serveRegistryFiles(t, reg.dir, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+token {
				http.Error(w, "unauthorized "+token, http.StatusUnauthorized)
				return
			}
			seenAuth.Store(true)
			if r.URL.Path == "/registry/index.json" && indexAttempts.Add(1) <= 2 {
				w.Header().Set("Retry-After", "1")
				http.Error(w, "temporary", http.StatusServiceUnavailable)
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	env.cfg.Sources = []SourceConfig{{Name: "https-registry", Type: "https", URL: srv.URL + "/registry/index.json", TokenEnv: "PKG_TEST_TOKEN", CAFile: ca}}
	env.cfg.Retries = 2
	env.rewriteConfig()
	var sleeps []time.Duration
	opts := env.options()
	opts.Sleep = func(ctx context.Context, d time.Duration) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		sleeps = append(sleeps, d)
		return nil
	}
	mgr, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(mgr.Close)
	result, err := mgr.Install(context.Background(), InstallRequest{Name: "secure"})
	if err != nil {
		t.Fatalf("Install HTTPS: %v", err)
	}
	if result.Status != "installed" || result.Registry != "https-registry" {
		t.Fatalf("result = %+v", result)
	}
	if got := indexAttempts.Load(); got != 3 {
		t.Fatalf("index attempts = %d, want 3 (2 retries)", got)
	}
	if !seenAuth.Load() {
		t.Fatal("Authorization bearer token was not sent")
	}
	if len(sleeps) != 2 || sleeps[0] != time.Second || sleeps[1] != time.Second {
		t.Fatalf("retry sleeps = %v, want [1s 1s] from Retry-After", sleeps)
	}
	audit := string(readTestFile(t, auditPath(env.stateDir)))
	cfgRaw := string(readTestFile(t, env.configPath))
	for name, text := range map[string]string{"audit": audit, "config": cfgRaw, "state": string(readTestFile(t, statePath(env.stateDir)))} {
		if strings.Contains(text, token) {
			t.Fatalf("%s leaked registry token: %s", name, text)
		}
	}
	if strings.Contains(result.ArtifactPath, token) {
		t.Fatal("result leaked token")
	}
}

func TestHTTPSAuthFailureRedactsTokenAndURLAndDoesNotRetry(t *testing.T) {
	env := newTestEnv(t)
	reg := env.newRegistry()
	reg.addWasm(env.key, "secure", "1.0.0", "", "", minimalWasm("secure-auth"))
	const token = "WRONG_TOKEN_SENTINEL"
	const urlSecret = "URL_QUERY_SECRET"
	t.Setenv("PKG_TEST_TOKEN", token)
	var attempts atomic.Int32
	srv, ca := serveRegistryFiles(t, reg.dir, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			http.Error(w, "denied for "+token, http.StatusUnauthorized)
		})
	})
	env.cfg.Sources = []SourceConfig{{Name: "private", Type: "https", URL: srv.URL + "/registry/index.json?token=" + urlSecret, TokenEnv: "PKG_TEST_TOKEN", CAFile: ca}}
	env.cfg.Retries = 2
	var sleeps []time.Duration
	opts := env.options()
	opts.Sleep = func(ctx context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}
	mgr, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(mgr.Close)
	_, err = mgr.Install(context.Background(), InstallRequest{Name: "secure"})
	if err == nil {
		t.Fatal("Install unexpectedly succeeded")
	}
	msg := err.Error()
	if !strings.Contains(msg, "HTTP 401") || !strings.Contains(msg, "private") {
		t.Fatalf("error = %v, want source + HTTP 401", err)
	}
	if strings.Contains(msg, token) || strings.Contains(msg, urlSecret) {
		t.Fatalf("error leaked secret/query: %v", err)
	}
	if attempts.Load() != 1 || len(sleeps) != 0 {
		t.Fatalf("401 must not retry: attempts=%d sleeps=%v", attempts.Load(), sleeps)
	}
	audit := string(readTestFile(t, auditPath(env.stateDir)))
	if strings.Contains(audit, token) || strings.Contains(audit, urlSecret) {
		t.Fatalf("audit leaked secret/query: %s", audit)
	}
	if _, statErr := os.Stat(ManagedArtifactPath(env.installDir, "secure")); !os.IsNotExist(statErr) {
		t.Fatalf("failed install created artifact: %v", statErr)
	}
	entries := configExternalPlugins(t, env.configPath)
	if len(entries) != 0 {
		t.Fatalf("failed install changed config: %+v", entries)
	}
	if _, statErr := os.Stat(env.lockPath); !os.IsNotExist(statErr) {
		t.Fatalf("failed install created lockfile: %v", statErr)
	}
}

func TestHTTPSNetworkFailureRetriesThenRedactsAndLimitRejects(t *testing.T) {
	env := newTestEnv(t)
	env.cfg.Sources = []SourceConfig{{Name: "offline", Type: "https", URL: "https://127.0.0.1:1/index.json"}}
	env.cfg.Retries = 2
	env.cfg.Timeout = "500ms"
	var sleeps []time.Duration
	opts := env.options()
	opts.Sleep = func(ctx context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return ctx.Err()
	}
	mgr, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(mgr.Close)
	_, err = mgr.Install(context.Background(), InstallRequest{Name: "secure"})
	if err == nil || !strings.Contains(err.Error(), "offline") {
		t.Fatalf("network failure err = %v", err)
	}
	if len(sleeps) != 2 {
		t.Fatalf("network failure sleeps = %v, want 2 retries", sleeps)
	}

	// 超出 max_index_bytes：立即失败，不重试。
	env2 := newTestEnv(t)
	reg := env2.newRegistry()
	reg.addWasm(env2.key, "secure", "1.0.0", "", "", minimalWasm("limit"))
	env2.cfg.MaxIndexBytes = 16
	var limitSleeps int
	opts = env2.options()
	opts.Sleep = func(ctx context.Context, d time.Duration) error {
		limitSleeps++
		return nil
	}
	mgr2, err := New(opts)
	if err != nil {
		t.Fatalf("New2: %v", err)
	}
	t.Cleanup(mgr2.Close)
	_, err = mgr2.Install(context.Background(), InstallRequest{Name: "secure"})
	if !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("oversized index err = %v, want ErrLimitExceeded", err)
	}
	if limitSleeps != 0 {
		t.Fatalf("oversized index retried %d times", limitSleeps)
	}
}

func TestInstallArchiveAndRejectsTamperedOrTraversalArchive(t *testing.T) {
	env := newTestEnv(t)
	reg := env.newRegistry()
	wasmBytes := minimalWasm("zip-archive")
	manifest := testManifest("zipped", "1.0.0", "")
	manifestBytes := mustJSONIndent(t, manifest)
	archive := writeZipArchive(t, map[string][]byte{
		"pkg/plugin.wasm":   wasmBytes,
		"pkg/manifest.json": manifestBytes,
	})
	ver := reg.addSigned(env.key, manifest, manifestBytes, artifactRef("zipped", "1.0.0", "plugin.zip"), archive, wasmBytes, archive, "")
	if ver.ArchiveSHA256 != hashString(archive) || ver.ArtifactSHA256 != hashString(wasmBytes) {
		t.Fatalf("archive version = %+v", ver)
	}
	mgr := env.manager()
	res, err := mgr.Install(context.Background(), InstallRequest{Name: "zipped"})
	if err != nil {
		t.Fatalf("Install zip archive: %v", err)
	}
	if res.ArtifactSHA256 != hashString(wasmBytes) {
		t.Fatalf("result = %+v", res)
	}
	assertBytesEqual(t, "extracted artifact", readTestFile(t, ManagedArtifactPath(env.installDir, "zipped")), wasmBytes)
	report, err := mgr.Verify(context.Background(), VerifyRequest{})
	if err != nil || !report.OK {
		t.Fatalf("Verify archived plugin = %+v err=%v", report, err)
	}

	// tampered zip archive 校验和失败且保留既有状态。
	archivePath := filepath.Join(reg.dir, filepath.FromSlash(artifactRef("zipped", "1.0.0", "plugin.zip")))
	archiveData := readTestFile(t, archivePath)
	archiveData[len(archiveData)-1] ^= 0xff
	writeTestFile(t, archivePath, archiveData)
	before := snapshotPaths(t, ManagedArtifactPath(env.installDir, "zipped"), env.configPath, env.lockPath, statePath(env.stateDir))
	_, err = mgr.Install(context.Background(), InstallRequest{Name: "zipped"})
	if !errors.Is(err, ErrIntegrity) || !strings.Contains(err.Error(), "archive checksum mismatch") {
		t.Fatalf("tampered archive err = %v", err)
	}
	assertSnapshotEqual(t, before, ManagedArtifactPath(env.installDir, "zipped"), env.configPath, env.lockPath, statePath(env.stateDir))

	// 含路径穿越条目的归档被拒绝。
	env2 := newTestEnv(t)
	reg2 := env2.newRegistry()
	badArchive := writeZipArchive(t, map[string][]byte{"../evil.wasm": minimalWasm("evil"), "manifest.json": []byte("{}")})
	manifest2 := testManifest("evil", "1.0.0", "")
	reg2.addSigned(env2.key, manifest2, nil, artifactRef("evil", "1.0.0", "plugin.zip"), badArchive, minimalWasm("evil"), badArchive, "")
	_, err = env2.manager().Install(context.Background(), InstallRequest{Name: "evil"})
	if !errors.Is(err, ErrUnsupportedArtifact) {
		t.Fatalf("traversal archive err = %v, want ErrUnsupportedArtifact", err)
	}
	if _, statErr := os.Stat(ManagedArtifactPath(env2.installDir, "evil")); !os.IsNotExist(statErr) {
		t.Fatalf("traversal archive left artifact: %v", statErr)
	}

	// tar.gz 正常安装。
	env3 := newTestEnv(t)
	reg3 := env3.newRegistry()
	tarWasm := minimalWasm("tar-archive")
	tarManifest := testManifest("tarred", "1.0.0", "")
	tarBytes := mustJSONIndent(t, tarManifest)
	tarGz := writeTarGzArchive(t, []tarTestEntry{
		{Name: "pkg/plugin.wasm", Typeflag: 0x30, Data: tarWasm},
		{Name: "manifest.json", Typeflag: 0x30, Data: tarBytes},
	})
	reg3.addSigned(env3.key, tarManifest, tarBytes, artifactRef("tarred", "1.0.0", "plugin.tar.gz"), tarGz, tarWasm, tarGz, "")
	if _, err := env3.manager().Install(context.Background(), InstallRequest{Name: "tarred"}); err != nil {
		t.Fatalf("Install tar.gz: %v", err)
	}
	assertBytesEqual(t, "tar artifact", readTestFile(t, ManagedArtifactPath(env3.installDir, "tarred")), tarWasm)
}

func TestFailedCommitRollsBackAndLeavesFilesUnchanged(t *testing.T) {
	env := newTestEnv(t)
	reg := env.newRegistry()
	reg.addWasm(env.key, "weather", "1.0.0", "", "", minimalWasm("fail-1.0"))
	mgr := env.manager()
	if _, err := mgr.Install(context.Background(), InstallRequest{Name: "weather"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	reg.addWasm(env.key, "weather", "1.1.0", "", "", minimalWasm("fail-1.1"))
	artifactPath := ManagedArtifactPath(env.installDir, "weather")
	manifestPath := ManagedManifestPath(env.installDir, "weather")
	paths := []string{artifactPath, manifestPath, env.configPath, env.lockPath, statePath(env.stateDir)}
	before := snapshotPaths(t, paths...)
	backupsBefore, _ := filepath.Glob(filepath.Join(env.stateDir, "backups", "weather", "*"))

	// 1) 配置校验失败：不进入事务。
	opts := env.options()
	opts.ValidateConfig = func(raw []byte) error {
		if strings.Contains(string(raw), `"1.1.0"`) || strings.Contains(string(raw), "1.1.0") {
			return errors.New("config validation rejected 1.1.0")
		}
		return nil
	}
	badMgr, err := New(opts)
	if err != nil {
		t.Fatalf("New bad mgr: %v", err)
	}
	t.Cleanup(badMgr.Close)
	if _, err := badMgr.Update(context.Background(), UpdateRequest{Name: "weather"}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("validation failure err = %v", err)
	}
	assertSnapshotEqual(t, before, paths...)
	if _, err := os.Stat(journalPath(env.stateDir)); !os.IsNotExist(err) {
		t.Fatalf("validation failure wrote journal: %v", err)
	}

	// 2) 提交中写入失败（before-op/after-op 注入）：事务回滚到原文件。
	for _, event := range []string{"before-op", "after-op"} {
		t.Run(event, func(t *testing.T) {
			hookMgr := env.manager()
			hookMgr.txnHook = func(ev string, index int, _ string) error {
				if ev == event && index == 2 {
					return errors.New("disk full simulated")
				}
				return nil
			}
			_, err := hookMgr.Update(context.Background(), UpdateRequest{Name: "weather"})
			if err == nil || !strings.Contains(err.Error(), "disk full simulated") {
				t.Fatalf("commit failure err = %v", err)
			}
			assertSnapshotEqual(t, before, paths...)
			if _, err := os.Stat(journalPath(env.stateDir)); !os.IsNotExist(err) {
				t.Fatalf("journal remains after rollback: %v", err)
			}
			if entries, _ := os.ReadDir(filepath.Join(env.stateDir, "tmp")); len(entries) != 0 {
				t.Fatalf("tmp leftovers after rollback: %v", entries)
			}
			backupsAfter, _ := filepath.Glob(filepath.Join(env.stateDir, "backups", "weather", "*"))
			if len(backupsAfter) != len(backupsBefore) {
				t.Fatalf("backups changed: before=%v after=%v", backupsBefore, backupsAfter)
			}
			verify, err := env.manager().Verify(context.Background(), VerifyRequest{})
			if err != nil || !verify.OK || verify.Plugins[0].Version != "1.0.0" {
				t.Fatalf("verify after failed commit = %+v err=%v", verify, err)
			}
		})
	}

	// 3) 取消提交：同样回滚。
	cancelMgr := env.manager()
	cancelMgr.txnHook = func(event string, _ int, _ string) error {
		if event == "prepared" {
			return context.Canceled
		}
		return nil
	}
	_, err = cancelMgr.Update(context.Background(), UpdateRequest{Name: "weather"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel commit err = %v, want context.Canceled", err)
	}
	assertSnapshotEqual(t, before, paths...)
	if _, err := os.Stat(journalPath(env.stateDir)); !os.IsNotExist(err) {
		t.Fatalf("journal remains after canceled commit: %v", err)
	}
}

func TestCancellationDuringDownloadLeavesNoPartialState(t *testing.T) {
	env := newTestEnv(t)
	reg := env.newRegistry()
	reg.addWasm(env.key, "slow", "1.0.0", "", "", minimalWasm("slow"))
	started := make(chan struct{})
	srv, ca := serveRegistryFiles(t, reg.dir, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, ".wasm") {
				close(started)
				<-r.Context().Done()
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	env.cfg.Sources = []SourceConfig{{Name: "https", Type: "https", URL: srv.URL + "/registry/index.json", CAFile: ca}}
	mgr := env.manager()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, err := mgr.Install(ctx, InstallRequest{Name: "slow"})
		errCh <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("download did not start")
	}
	cancel()
	select {
	case err := <-errCh:
		if err == nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled install err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled install did not return")
	}
	if len(configExternalPlugins(t, env.configPath)) != 0 {
		t.Fatal("canceled install changed config")
	}
	if _, err := os.Stat(ManagedArtifactPath(env.installDir, "slow")); !os.IsNotExist(err) {
		t.Fatalf("canceled install left artifact: %v", err)
	}
	if _, err := os.Stat(env.lockPath); !os.IsNotExist(err) {
		t.Fatalf("canceled install created lockfile: %v", err)
	}
	if _, err := os.Stat(journalPath(env.stateDir)); !os.IsNotExist(err) {
		t.Fatalf("canceled install left journal: %v", err)
	}
	if entries, err := os.ReadDir(filepath.Join(env.stateDir, "tmp")); err == nil && len(entries) != 0 {
		t.Fatalf("canceled install left tmp files: %v", entries)
	}
	if _, err := os.Stat(statePath(env.stateDir)); !os.IsNotExist(err) {
		t.Fatalf("canceled install wrote state: %v", err)
	}
}

func TestCrashRecoveryDuringInstallUpdateRollbackAndRemove(t *testing.T) {
	// Install 崩溃点：对每个 op 的 before/after 以及 prepared/before-mark-committed 都恢复原状。
	crashEvents := []struct {
		event string
		index int
	}{
		{"prepared", -1},
		{"before-op", 0},
		{"after-op", 0},
		{"before-op", 2},
		{"after-op", 2},
		{"before-op", 4},
		{"after-op", 4},
		{"before-mark-committed", -1},
	}
	for _, point := range crashEvents {
		name := fmt.Sprintf("%s-%d", point.event, point.index)
		t.Run("install-"+name, func(t *testing.T) {
			env := newTestEnv(t)
			reg := env.newRegistry()
			reg.addWasm(env.key, "weather", "1.0.0", "", "", minimalWasm("crash-install"))
			beforeConfig := readTestFile(t, env.configPath)
			mgr := env.manager()
			mgr.txnHook = func(event string, index int, _ string) error {
				if event == point.event && (point.index < 0 || index == point.index) {
					return errCrashSimulated
				}
				return nil
			}
			_, err := mgr.Install(context.Background(), InstallRequest{Name: "weather"})
			if !errors.Is(err, errCrashSimulated) {
				t.Fatalf("crash hook err = %v", err)
			}
			if _, err := os.Stat(journalPath(env.stateDir)); err != nil {
				t.Fatalf("journal missing after crash: %v", err)
			}
			result, err := env.manager().Recover(context.Background())
			if err != nil || !result.Recovered || result.Action != "rolled-back" || result.Operation != "install" || result.Plugin != "weather" {
				t.Fatalf("Recover = %+v err=%v", result, err)
			}
			assertBytesEqual(t, "config after crash recovery", readTestFile(t, env.configPath), beforeConfig)
			for _, path := range []string{ManagedArtifactPath(env.installDir, "weather"), ManagedManifestPath(env.installDir, "weather"), env.lockPath, statePath(env.stateDir)} {
				if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
					t.Fatalf("%s remains after crash recovery: %v", path, statErr)
				}
			}
			if _, err := os.Stat(journalPath(env.stateDir)); !os.IsNotExist(err) {
				t.Fatalf("journal remains after recovery: %v", err)
			}
			if entries, _ := os.ReadDir(filepath.Join(env.stateDir, "tmp")); len(entries) != 0 {
				t.Fatalf("tmp leftovers after recovery: %v", entries)
			}
			// 恢复后可确定性重试成功。
			res, err := env.manager().Install(context.Background(), InstallRequest{Name: "weather"})
			if err != nil || res.Status != "installed" {
				t.Fatalf("retry after recovery = %+v err=%v", res, err)
			}
		})
	}

	// Update 崩溃（含所有 op 写完但未 mark committed）：恢复后保持旧版本且 verify 通过。
	for _, point := range []struct {
		event string
		index int
	}{{"prepared", -1}, {"after-op", 2}, {"after-op", 6}, {"before-mark-committed", -1}} {
		t.Run(fmt.Sprintf("update-%s-%d", point.event, point.index), func(t *testing.T) {
			env, _ := installOneForTest(t)
			reg := env.newRegistry()
			reg.addWasm(env.key, "weather", "1.1.0", "", "", minimalWasm("crash-update"))
			artifactPath := ManagedArtifactPath(env.installDir, "weather")
			manifestPath := ManagedManifestPath(env.installDir, "weather")
			paths := []string{artifactPath, manifestPath, env.configPath, env.lockPath, statePath(env.stateDir)}
			before := snapshotPaths(t, paths...)
			mgr := env.manager()
			mgr.txnHook = func(event string, index int, _ string) error {
				if event == point.event && (point.index < 0 || index == point.index) {
					return errCrashSimulated
				}
				return nil
			}
			_, err := mgr.Update(context.Background(), UpdateRequest{Name: "weather"})
			if !errors.Is(err, errCrashSimulated) {
				t.Fatalf("crash hook err = %v", err)
			}
			result, err := env.manager().Recover(context.Background())
			if err != nil || !result.Recovered || result.Action != "rolled-back" || result.Operation != "update" {
				t.Fatalf("Recover = %+v err=%v", result, err)
			}
			assertSnapshotEqual(t, before, paths...)
			verify, err := env.manager().Verify(context.Background(), VerifyRequest{})
			if err != nil || !verify.OK || verify.Plugins[0].Version != "1.0.0" {
				t.Fatalf("verify after update crash recovery = %+v err=%v", verify, err)
			}
		})
	}

	// Rollback 事务崩溃：恢复为 rollback 之前的 1.1.0，可重新 rollback 到 1.0.0。
	t.Run("rollback-crash", func(t *testing.T) {
		env := newTestEnv(t)
		reg := env.newRegistry()
		reg.addWasm(env.key, "weather", "1.0.0", "", "", minimalWasm("rb-crash-1.0"))
		mgr := env.manager()
		if _, err := mgr.Install(context.Background(), InstallRequest{Name: "weather"}); err != nil {
			t.Fatalf("install: %v", err)
		}
		reg.addWasm(env.key, "weather", "1.1.0", "", "", minimalWasm("rb-crash-1.1"))
		if _, err := mgr.Update(context.Background(), UpdateRequest{Name: "weather"}); err != nil {
			t.Fatalf("update: %v", err)
		}
		artifactPath := ManagedArtifactPath(env.installDir, "weather")
		paths := []string{artifactPath, ManagedManifestPath(env.installDir, "weather"), env.configPath, env.lockPath, statePath(env.stateDir)}
		before := snapshotPaths(t, paths...)
		hookMgr := env.manager()
		hookMgr.txnHook = func(event string, index int, _ string) error {
			if event == "after-op" && index == 1 {
				return errCrashSimulated
			}
			return nil
		}
		_, err := hookMgr.Rollback(context.Background(), "weather")
		if !errors.Is(err, errCrashSimulated) {
			t.Fatalf("rollback crash err = %v", err)
		}
		result, err := env.manager().Recover(context.Background())
		if err != nil || !result.Recovered || result.Action != "rolled-back" || result.Operation != "rollback" {
			t.Fatalf("Recover = %+v err=%v", result, err)
		}
		assertSnapshotEqual(t, before, paths...)
		verify, err := env.manager().Verify(context.Background(), VerifyRequest{})
		if err != nil || !verify.OK || verify.Plugins[0].Version != "1.1.0" {
			t.Fatalf("verify after rollback crash = %+v err=%v", verify, err)
		}
		rb, err := env.manager().Rollback(context.Background(), "weather")
		if err != nil || rb.Version != "1.0.0" {
			t.Fatalf("rollback after recovery = %+v err=%v", rb, err)
		}
	})

	// Remove 崩溃：恢复回已安装 1.0.0。
	t.Run("remove-crash", func(t *testing.T) {
		env, _ := installOneForTest(t)
		artifactPath := ManagedArtifactPath(env.installDir, "weather")
		paths := []string{artifactPath, ManagedManifestPath(env.installDir, "weather"), env.configPath, env.lockPath, statePath(env.stateDir)}
		before := snapshotPaths(t, paths...)
		mgr := env.manager()
		mgr.txnHook = func(event string, index int, _ string) error {
			if event == "after-op" && index == 3 {
				return errCrashSimulated
			}
			return nil
		}
		if _, err := mgr.Remove(context.Background(), "weather"); !errors.Is(err, errCrashSimulated) {
			t.Fatalf("remove crash err = %v", err)
		}
		result, err := env.manager().Recover(context.Background())
		if err != nil || !result.Recovered || result.Operation != "remove" {
			t.Fatalf("Recover = %+v err=%v", result, err)
		}
		assertSnapshotEqual(t, before, paths...)
		verify, err := env.manager().Verify(context.Background(), VerifyRequest{})
		if err != nil || !verify.OK || verify.Plugins[0].Version != "1.0.0" {
			t.Fatalf("verify after remove crash = %+v err=%v", verify, err)
		}
	})
}

func TestRecoverCommittedJournalCleansStageAndOrphanTmp(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	stageDir := filepath.Join(stateDir, "tmp", "txn-committed")
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		t.Fatalf("MkdirAll stage: %v", err)
	}
	target := filepath.Join(root, "plugin.wasm")
	writeTestFile(t, target, []byte("new-committed-content"))
	writeTestFile(t, filepath.Join(stageDir, "old-0"), []byte("old-content"))
	writeTestFile(t, filepath.Join(stageDir, "new-0"), []byte("new-committed-content"))
	j := &journal{
		Schema: JournalSchema, ID: "txn-committed", Operation: "update", Plugin: "weather",
		State: journalCommitted, StageDir: "tmp/txn-committed",
		Ops: []fileOp{{
			Path: target, Mode: 0o600, OldExists: true, NewExists: true,
			OldFile: "old-0", NewFile: "new-0",
		}},
	}
	if err := saveJournal(stateDir, j); err != nil {
		t.Fatalf("saveJournal: %v", err)
	}
	result, err := Recover(context.Background(), stateDir)
	if err != nil || !result.Recovered || result.Action != "cleanup" || result.Operation != "update" {
		t.Fatalf("Recover committed = %+v err=%v", result, err)
	}
	if got := string(readTestFile(t, target)); got != "new-committed-content" {
		t.Fatalf("committed target changed: %q", got)
	}
	if _, err := os.Stat(journalPath(stateDir)); !os.IsNotExist(err) {
		t.Fatalf("committed journal remains: %v", err)
	}
	if _, err := os.Stat(stageDir); !os.IsNotExist(err) {
		t.Fatalf("committed stage remains: %v", err)
	}

	// 没有 journal 时清理遗留 tmp 暂存，不创建或修改其他文件。
	orphan := filepath.Join(stateDir, "tmp", "work-orphan")
	writeTestFile(t, filepath.Join(orphan, "partial"), []byte("x"))
	result, err = Recover(context.Background(), stateDir)
	if err != nil || result.Recovered {
		t.Fatalf("Recover orphan = %+v err=%v", result, err)
	}
	if entries, err := os.ReadDir(filepath.Join(stateDir, "tmp")); err != nil || len(entries) != 0 {
		t.Fatalf("orphan tmp entries = %v err=%v", entries, err)
	}
}

func TestRegistrySourceFallbackNoSourcesAndArchiveManifestMismatch(t *testing.T) {
	env := newTestEnv(t)
	reg := env.newRegistry()
	reg.addWasm(env.key, "fallback", "1.0.0", "", "", minimalWasm("fallback"))
	env.cfg.Sources = []SourceConfig{
		{Name: "broken", Type: "https", URL: "https://127.0.0.1:1/index.json"},
		{Name: "local", Type: "directory", Path: env.registryDir},
	}
	mgr := env.manager()
	res, err := mgr.Install(context.Background(), InstallRequest{Name: "fallback"})
	if err != nil || res.Registry != "local" || res.Status != "installed" {
		t.Fatalf("fallback install = %+v err=%v", res, err)
	}

	env2 := newTestEnv(t)
	env2.cfg.Sources = nil
	mgr2 := env2.manager()
	if _, err := mgr2.Install(context.Background(), InstallRequest{Name: "anything"}); !errors.Is(err, ErrNoSources) {
		t.Fatalf("no sources install err = %v, want ErrNoSources", err)
	}
	if list, err := mgr2.List(context.Background()); err != nil || len(list.Plugins) != 0 {
		t.Fatalf("list without sources = %+v err=%v", list, err)
	}

	// 归档内 manifest.json 与签名 manifest 不一致必须拒绝。
	env3 := newTestEnv(t)
	reg3 := env3.newRegistry()
	manifest := testManifest("mismatch", "1.0.0", "")
	manifestBytes := mustJSONIndent(t, manifest)
	wasmBytes := minimalWasm("mismatch")
	wrongManifest := mustJSONIndent(t, testManifest("mismatch", "9.9.9", ""))
	archive := writeZipArchive(t, map[string][]byte{
		"plugin.wasm":   wasmBytes,
		"manifest.json": wrongManifest,
	})
	reg3.addSigned(env3.key, manifest, manifestBytes, artifactRef("mismatch", "1.0.0", "plugin.zip"), archive, wasmBytes, archive, "")
	_, err = env3.manager().Install(context.Background(), InstallRequest{Name: "mismatch"})
	if !errors.Is(err, ErrIntegrity) || !strings.Contains(err.Error(), "manifest") {
		t.Fatalf("archive manifest mismatch err = %v", err)
	}
	if _, statErr := os.Stat(ManagedArtifactPath(env3.installDir, "mismatch")); !os.IsNotExist(statErr) {
		t.Fatalf("mismatched archive left artifact: %v", statErr)
	}
}

func TestTransportErrorRedactsTokenAndURLSecrets(t *testing.T) {
	env := newTestEnv(t)
	reg := env.newRegistry()
	reg.addWasm(env.key, "secure", "1.0.0", "", "", minimalWasm("redact"))
	const token = "INJECTED_BEARER_TOKEN_SENTINEL"
	const querySecret = "FINAL_URL_QUERY_SECRET"
	t.Setenv("PKG_TEST_TOKEN", token)
	env.cfg.Sources = []SourceConfig{{Name: "private", Type: "https", URL: "https://example.com/index.json?token=" + querySecret, TokenEnv: "PKG_TEST_TOKEN"}}
	opts := env.options()
	opts.HTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("upstream rejected Authorization: Bearer %s for %s", token, req.URL.String())
	})}
	mgr, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(mgr.Close)
	_, err = mgr.Install(context.Background(), InstallRequest{Name: "secure"})
	if err == nil {
		t.Fatal("Install unexpectedly succeeded")
	}
	msg := err.Error()
	if strings.Contains(msg, token) || strings.Contains(msg, querySecret) {
		t.Fatalf("error leaked secret: %v", err)
	}
	if !strings.Contains(msg, "<redacted>") {
		t.Fatalf("error missing redaction marker: %v", err)
	}
	audit := string(readTestFile(t, auditPath(env.stateDir)))
	if strings.Contains(audit, token) || strings.Contains(audit, querySecret) {
		t.Fatalf("audit leaked secret: %s", audit)
	}
}

func TestRedactStringUnit(t *testing.T) {
	text := "Authorization: Bearer top-secret https://user:pass@example.com/x?token=query-secret custom-value"
	got := RedactString(text, "custom-value")
	for _, banned := range []string{"top-secret", "pass", "query-secret", "custom-value", "user"} {
		if strings.Contains(got, banned) {
			t.Fatalf("RedactString leaked %q: %s", banned, got)
		}
	}
	if !strings.Contains(got, "<redacted>") {
		t.Fatalf("RedactString missing marker: %s", got)
	}
	if gotURL := RedactedURL("https://user:pass@example.com/registry/index.json?token=query-secret#frag"); strings.Contains(gotURL, "user") ||
		strings.Contains(gotURL, "pass") || strings.Contains(gotURL, "query-secret") || strings.Contains(gotURL, "frag") {
		t.Fatalf("RedactedURL leaked secret: %s", gotURL)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestConcurrentInstallSerializedAndIdempotent(t *testing.T) {
	env := newTestEnv(t)
	reg := env.newRegistry()
	reg.addWasm(env.key, "weather", "1.0.0", "", "", minimalWasm("concurrent"))
	start := make(chan struct{})
	type outcome struct {
		result ChangeResult
		err    error
	}
	outcomes := make(chan outcome, 2)
	var wg sync.WaitGroup
	for range 2 {
		mgr, err := New(env.options())
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(mgr.Close)
		wg.Add(1)
		go func(m *Manager) {
			defer wg.Done()
			<-start
			result, err := m.Install(context.Background(), InstallRequest{Name: "weather"})
			outcomes <- outcome{result: result, err: err}
		}(mgr)
	}
	close(start)
	wg.Wait()
	close(outcomes)
	changed := 0
	noop := 0
	for out := range outcomes {
		if out.err != nil {
			t.Fatalf("concurrent install error: %v", out.err)
		}
		if out.result.Changed {
			changed++
			if out.result.Status != "installed" {
				t.Fatalf("changed result = %+v", out.result)
			}
		} else {
			noop++
			if out.result.Status != "up-to-date" {
				t.Fatalf("noop result = %+v", out.result)
			}
		}
	}
	if changed != 1 || noop != 1 {
		t.Fatalf("concurrent outcomes changed=%d noop=%d, want 1/1", changed, noop)
	}
	verify, err := env.manager().Verify(context.Background(), VerifyRequest{})
	if err != nil || !verify.OK || len(verify.Plugins) != 1 {
		t.Fatalf("verify after concurrent install = %+v err=%v", verify, err)
	}
}
