package updater

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// newTestPlugin 构造不触碰真实进程/网络的 updater 实例。
func newTestPlugin(t *testing.T, apiBase, dataDir, exePath, current string) *Plugin {
	t.Helper()
	if !exists(exePath) {
		if err := os.WriteFile(exePath, []byte("old-binary"), 0o755); err != nil {
			t.Fatalf("WriteFile exe: %v", err)
		}
	}
	cfg := config{
		repo:      "owner/repo",
		channel:   "stable",
		apiBase:   apiBase,
		checksum:  true,
		bootGrace: time.Minute,
		dataDir:   dataDir,
	}
	p := &Plugin{
		cfg:            cfg,
		dataDir:        dataDir,
		store:          state.NewMemory(),
		logger:         testLogger(),
		version:        plugin.VersionInfo{Distribution: current, Framework: "v2.0.0"},
		client:         newGitHubClient(apiBase, cfg.repo, false),
		downloadClient: &http.Client{Timeout: time.Minute},
		requireHTTPS:   false,
		executable:     func() (string, error) { return exePath, nil },
		execCommand:    exec.CommandContext,
		alive:          func(int) bool { return false },
		shutdown:       func() {},
		afterUpdate:    func() {},
		now:            time.Now,
	}
	p.spawnRestarter = func(restartPlan) error {
		return fmt.Errorf("test: restarter not configured")
	}
	return p
}

// archiveForRuntime 生成当前 GOOS 的 goreleaser 风格归档。
func archiveForRuntime(t *testing.T, content []byte) (string, []byte) {
	t.Helper()
	return archiveForOS(t, runtime.GOOS, content)
}

func archiveForOS(t *testing.T, goos string, content []byte) (string, []byte) {
	t.Helper()
	name := expectedAssetName(goos, "amd64", "7")
	if goos == "windows" {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		hdr := &zip.FileHeader{Name: expectedBinaryName(goos), Method: zip.Deflate}
		hdr.SetMode(0o755)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("zip create: %v", err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatalf("zip write: %v", err)
		}
		if err := zw.Close(); err != nil {
			t.Fatalf("zip close: %v", err)
		}
		return name, buf.Bytes()
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{Name: expectedBinaryName(goos), Mode: 0o755, Size: int64(len(content))}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatalf("tar header: %v", err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatalf("tar write: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return name, buf.Bytes()
}

func checksumsFor(files map[string][]byte) []byte {
	var b strings.Builder
	for name, data := range files {
		sum := sha256.Sum256(data)
		fmt.Fprintf(&b, "%s  %s\n", hex.EncodeToString(sum[:]), name)
	}
	return []byte(b.String())
}

// newTLSClientTrusting 返回信任给定 httptest TLS 服务器证书的客户端，
// 用于验证重定向链中每一跳的 TLS/HTTPS 判定（不依赖系统根证书或跳过校验）。
func newTLSClientTrusting(t *testing.T, servers ...*httptest.Server) *http.Client {
	t.Helper()
	pool := x509.NewCertPool()
	for _, srv := range servers {
		cert := srv.Certificate()
		if cert == nil {
			t.Fatalf("server %s does not expose a TLS certificate", srv.URL)
		}
		pool.AddCert(cert)
	}
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
	}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Timeout: 30 * time.Second, Transport: tr}
}

// newReleaseServer 提供分页 Release API 与资产下载；withChecksums 决定是否发布
// checksums.txt（override 非 nil 时使用给定内容）。
func newReleaseServer(t *testing.T, tag string, files map[string][]byte, withChecksums bool, override []byte) *httptest.Server {
	t.Helper()
	served := make(map[string][]byte, len(files)+1)
	maps.Copy(served, files)
	if withChecksums {
		sums := override
		if sums == nil {
			sums = checksumsFor(files)
		}
		served["checksums.txt"] = sums
	}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/releases"):
			assets := make([]releaseAsset, 0, len(served))
			for name := range served {
				assets = append(assets, releaseAsset{
					Name:               name,
					BrowserDownloadURL: srv.URL + "/download/" + path.Base(name),
				})
			}
			body, _ := jsonx.Marshal([]release{{TagName: tag, Assets: assets}})
			_, _ = w.Write(body)
		case strings.HasPrefix(r.URL.Path, "/download/"):
			name := path.Base(r.URL.Path)
			data, ok := served[name]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(data)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// fakeRestarter 记录 plan，并可选同步模拟脚本的替换动作。
type fakeRestarter struct {
	plans []restartPlan
	err   error
	swap  bool
}

func (f *fakeRestarter) spawn(plan restartPlan) error {
	f.plans = append(f.plans, plan)
	if f.err != nil {
		return f.err
	}
	if f.swap {
		marker, err := readPending(plan.MarkerPath)
		if err != nil {
			return err
		}
		return performSwap(plan.ExePath, marker)
	}
	return nil
}

func (f *fakeRestarter) last(t *testing.T) restartPlan {
	t.Helper()
	if len(f.plans) == 0 {
		t.Fatal("restarter was not called")
	}
	return f.plans[len(f.plans)-1]
}

func readFileString(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	return string(data)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func exePathForTest(t *testing.T) string {
	t.Helper()
	name := "remilia"
	if runtime.GOOS == "windows" {
		name = "remilia.exe"
	}
	return filepath.Join(t.TempDir(), name)
}
