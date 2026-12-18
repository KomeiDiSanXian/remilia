package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseChecksums(t *testing.T) {
	sum := strings.Repeat("a", 64)
	body := "# comment\n" + sum + "  remilia_Linux_x86_64.tar.gz\n" +
		sum + " *remilia_Windows_x86_64.zip\n\n"
	sums, err := parseChecksums(strings.NewReader(body))
	if err != nil {
		t.Fatalf("parseChecksums: %v", err)
	}
	if sums["remilia_Linux_x86_64.tar.gz"] != sum {
		t.Fatalf("linux sum = %q", sums["remilia_Linux_x86_64.tar.gz"])
	}
	if sums["remilia_Windows_x86_64.zip"] != sum {
		t.Fatalf("windows sum = %q", sums["remilia_Windows_x86_64.zip"])
	}
	for _, bad := range []string{
		"not-a-hash  file\n",
		strings.Repeat("z", 64) + "  file\n",
		strings.Repeat("a", 64) + "\n",
	} {
		if _, err := parseChecksums(strings.NewReader(bad)); err == nil {
			t.Errorf("parseChecksums(%q) should fail", bad)
		}
	}
}

func TestExtractTarGz(t *testing.T) {
	name, data := archiveForOS(t, "linux", []byte("linux-binary"))
	if !strings.HasSuffix(name, ".tar.gz") {
		t.Fatalf("asset name = %q", name)
	}
	archive := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(archive, data, 0o600); err != nil {
		t.Fatal(err)
	}
	binary, err := extractBinary(archive, t.TempDir(), "remilia")
	if err != nil {
		t.Fatalf("extractBinary: %v", err)
	}
	if got := readFileString(t, binary); got != "linux-binary" {
		t.Fatalf("binary = %q", got)
	}
}

func TestExtractZip(t *testing.T) {
	name, data := archiveForOS(t, "windows", []byte("windows-binary"))
	if !strings.HasSuffix(name, ".zip") {
		t.Fatalf("asset name = %q", name)
	}
	archive := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(archive, data, 0o600); err != nil {
		t.Fatal(err)
	}
	binary, err := extractBinary(archive, t.TempDir(), "remilia.exe")
	if err != nil {
		t.Fatalf("extractBinary: %v", err)
	}
	if got := readFileString(t, binary); got != "windows-binary" {
		t.Fatalf("binary = %q", got)
	}
}

func TestExtractMissingBinary(t *testing.T) {
	name, data := archiveForOS(t, "linux", []byte("linux-binary"))
	archive := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(archive, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := extractBinary(archive, t.TempDir(), "remilia.exe"); err == nil {
		t.Fatal("extractBinary should fail for missing binary")
	}
}

func TestDownloadFileRejectsNonHTTPS(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("data"))
	}))
	defer srv.Close()
	dest := filepath.Join(t.TempDir(), "asset")
	if _, err := downloadFile(context.Background(), srv.Client(), srv.URL, dest, true); err == nil ||
		!strings.Contains(err.Error(), "非 HTTPS") {
		t.Fatalf("err = %v, want non-HTTPS rejection", err)
	}
	if exists(dest) {
		t.Fatal("rejected download must not create dest")
	}
}

// #383 回归：https → http → https 链中的明文中间跳转必须被拒绝，
// 且不得写出目标文件或 .part 临时文件。
func TestDownloadRejectsPlaintextIntermediateRedirect(t *testing.T) {
	payload := []byte("served-over-tls")
	finalSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	t.Cleanup(finalSrv.Close)

	plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, finalSrv.URL+"/asset", http.StatusFound)
	}))
	t.Cleanup(plainSrv.Close)

	startSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plainSrv.URL+"/hop", http.StatusFound)
	}))
	t.Cleanup(startSrv.Close)

	client := newTLSClientTrusting(t, startSrv, finalSrv)
	dest := filepath.Join(t.TempDir(), "asset")
	_, err := downloadFile(context.Background(), client, startSrv.URL+"/asset", dest, true)
	if err == nil || !strings.Contains(err.Error(), "非 HTTPS") {
		t.Fatalf("err = %v, want plaintext intermediate redirect rejection", err)
	}
	if exists(dest) {
		t.Fatal("rejected download must not write destination")
	}
	if exists(dest + ".part") {
		t.Fatal("rejected download must not leave .part file")
	}
}

// #383 正向兼容：https → https 重定向仍然成功并写出完整内容。
func TestDownloadFollowsHTTPSRedirect(t *testing.T) {
	payload := []byte("served-over-tls")
	finalSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	t.Cleanup(finalSrv.Close)

	startSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, finalSrv.URL+"/asset", http.StatusFound)
	}))
	t.Cleanup(startSrv.Close)

	client := newTLSClientTrusting(t, startSrv, finalSrv)
	dest := filepath.Join(t.TempDir(), "asset")
	n, err := downloadFile(context.Background(), client, startSrv.URL+"/asset", dest, true)
	if err != nil {
		t.Fatalf("downloadFile: %v", err)
	}
	if n != int64(len(payload)) || readFileString(t, dest) != string(payload) {
		t.Fatalf("n=%d content mismatch", n)
	}
}

func TestDownloadFileWritesAndVerifies(t *testing.T) {
	payload := []byte("downloaded-payload")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	dest := filepath.Join(t.TempDir(), "asset")
	n, err := downloadFile(context.Background(), srv.Client(), srv.URL, dest, false)
	if err != nil {
		t.Fatalf("downloadFile: %v", err)
	}
	if n != int64(len(payload)) || readFileString(t, dest) != string(payload) {
		t.Fatalf("n=%d content mismatch", n)
	}
	sum := sha256.Sum256(payload)
	if err := verifyFileSHA256(dest, hex.EncodeToString(sum[:])); err != nil {
		t.Fatalf("verifyFileSHA256: %v", err)
	}
	if err := verifyFileSHA256(dest, strings.Repeat("0", 64)); err == nil {
		t.Fatal("verifyFileSHA256 should fail on mismatch")
	}
}

func TestVerifyAttestationMissingCommandRejected(t *testing.T) {
	dataDir := t.TempDir()
	exePath := exePathForTest(t)
	p := newTestPlugin(t, "http://127.0.0.1:1", dataDir, exePath, "2.0.0")
	p.cfg.attestationCommand = "definitely-not-a-real-attestation-command-xyz"
	file := filepath.Join(t.TempDir(), "archive")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.verifyAttestation(ctx, file); err == nil ||
		!strings.Contains(err.Error(), "attestation 校验失败") {
		t.Fatalf("err = %v, want attestation failure", err)
	}
}
