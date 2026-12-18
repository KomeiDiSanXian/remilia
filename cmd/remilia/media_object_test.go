package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/doctor"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func cmdObjectMediaConfigYAML(root, endpoint, extraMedia string) string {
	return fmt.Sprintf(`version: 1
node: {id: cmd-media}
state: {backend: memory}
ha:
  mode: process
  profile: standard
  lease: {backend: memory}
  spool: {backend: wal}
  outbox: {backend: file}
media:
  backend: object
  max_bytes: 1048576
  max_entries: 100
  ttl: 1h
  upload_ttl: 1h
  gc_interval: 1h
%s  object_store:
    endpoint: %q
    bucket: media-bucket
    access_key: "${CMD_MEDIA_ACCESS}"
    secret_key: "${CMD_MEDIA_SECRET}"
accounts:
  - tenant: t
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
    spool_dir: %q
    outbox_dir: %q
    state_dir: %q
`, extraMedia, endpoint,
		filepath.ToSlash(filepath.Join(root, "spool")),
		filepath.ToSlash(filepath.Join(root, "outbox")),
		filepath.ToSlash(filepath.Join(root, "state")))
}

// TestMediaObjectConfigCheckHasNoNetworkSideEffects 验证 --check 对对象存储配置
// 只做静态/凭据文件校验，不访问 endpoint；非法配置错误不泄露 endpoint/密钥。
func TestMediaObjectConfigCheckHasNoNetworkSideEffects(t *testing.T) {
	t.Setenv("CMD_MEDIA_ACCESS", "CMD_ACCESS_SECRET")
	t.Setenv("CMD_MEDIA_SECRET", "CMD_SECRET_SECRET")
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	root := t.TempDir()
	path := writeConfig(t, cmdObjectMediaConfigYAML(root, server.URL, ""))
	var stdout, stderr bytes.Buffer
	if err := runWith(t.Context(), []string{"--check", "--config", path}, &stdout, &stderr); err != nil {
		t.Fatalf("--check object media: %v", err)
	}
	if requests.Load() != 0 {
		t.Fatalf("--check performed %d network requests", requests.Load())
	}

	// 缺失 secret 文件在 --check 失败且不泄露密钥。
	missing := filepath.Join(root, "missing-secret")
	badYAML := strings.Replace(cmdObjectMediaConfigYAML(root, server.URL, ""), `access_key: "${CMD_MEDIA_ACCESS}"`, fmt.Sprintf("access_key_file: %q", filepath.ToSlash(missing)), 1)
	badPath := writeConfig(t, badYAML)
	stdout.Reset()
	stderr.Reset()
	err := runWith(t.Context(), []string{"--check", "--config", badPath}, &stdout, &stderr)
	if err == nil || strings.Contains(err.Error(), "CMD_ACCESS_SECRET") || strings.Contains(err.Error(), "CMD_SECRET_SECRET") {
		t.Fatalf("--check missing secret file = %v", err)
	}
	if requests.Load() != 0 {
		t.Fatalf("failed --check performed network requests")
	}

	// 非回环 http endpoint 被 TLS 守卫拒绝且错误不泄露 endpoint。
	tlsPath := writeConfig(t, strings.Replace(cmdObjectMediaConfigYAML(root, "http://s3.example.com", ""), `"${CMD_MEDIA_ACCESS}"`, `"${CMD_MEDIA_ACCESS}"`, 1))
	err = runWith(t.Context(), []string{"--check", "--config", tlsPath}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "requires https") {
		t.Fatalf("--check insecure endpoint = %v", err)
	}
	if strings.Contains(err.Error(), "s3.example.com") || strings.Contains(err.Error(), "CMD_SECRET_SECRET") {
		t.Fatalf("TLS error leaked values: %v", err)
	}
}

// TestDoctorMediaBackendOnlineAndRedaction 验证 doctor 投影/在线探测不泄露对象存储
// endpoint/凭据，离线模式不联网。
func TestDoctorMediaBackendOnlineAndRedaction(t *testing.T) {
	t.Setenv("CMD_MEDIA_ACCESS", "CMD_ACCESS_SECRET")
	t.Setenv("CMD_MEDIA_SECRET", "CMD_SECRET_SECRET")
	var requests atomic.Int32
	var status atomic.Int32
	status.Store(http.StatusOK)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodHead || r.URL.Path != "/media-bucket" {
			t.Errorf("unexpected probe %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(int(status.Load()))
	}))
	defer server.Close()
	path := writeConfig(t, cmdObjectMediaConfigYAML(t.TempDir(), server.URL, ""))

	// 离线 doctor：不访问网络，媒体配置检查通过，输出不含 secret/endpoint。
	var stdout, stderr strings.Builder
	if code := runDoctorCommand([]string{"--config", path, "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("offline doctor exit = %d, output = %s, stderr = %s", code, stdout.String(), stderr.String())
	}
	if requests.Load() != 0 {
		t.Fatalf("offline doctor performed %d network requests", requests.Load())
	}
	report := decodeDoctorReport(t, stdout.String())
	mediaCheck := doctor.Check{}
	for _, check := range report.Checks {
		if check.Name == "media-backend" {
			mediaCheck = check
		}
	}
	if mediaCheck.Name != "media-backend" || mediaCheck.Status != doctor.StatusPass {
		t.Fatalf("offline media check = %+v", mediaCheck)
	}
	for _, secret := range []string{"CMD_ACCESS_SECRET", "CMD_SECRET_SECRET", server.URL} {
		if strings.Contains(stdout.String(), secret) {
			t.Fatalf("doctor output leaked %q: %s", secret, stdout.String())
		}
	}

	// 在线 doctor：执行只读 HEAD bucket，通过且不泄露 endpoint/凭据。
	stdout.Reset()
	stderr.Reset()
	if code := runDoctorCommand([]string{"--config", path, "--json", "--online"}, &stdout, &stderr); code != 0 {
		t.Fatalf("online doctor exit = %d, output = %s, stderr = %s", code, stdout.String(), stderr.String())
	}
	if requests.Load() != 1 {
		t.Fatalf("online doctor requests = %d, want 1", requests.Load())
	}
	report = decodeDoctorReport(t, stdout.String())
	mediaCheck = doctor.Check{}
	for _, check := range report.Checks {
		if check.Name == "media-backend" {
			mediaCheck = check
		}
	}
	if mediaCheck.Status != doctor.StatusPass {
		t.Fatalf("online media check = %+v", mediaCheck)
	}
	for _, secret := range []string{"CMD_ACCESS_SECRET", "CMD_SECRET_SECRET", server.URL} {
		if strings.Contains(stdout.String(), secret) {
			t.Fatalf("online doctor output leaked %q: %s", secret, stdout.String())
		}
	}

	// 凭据被拒：失败但响应/报告仍不泄露 endpoint/凭据。
	status.Store(http.StatusForbidden)
	stdout.Reset()
	stderr.Reset()
	if code := runDoctorCommand([]string{"--config", path, "--json", "--online"}, &stdout, &stderr); code != 1 {
		t.Fatalf("online auth failure exit = %d, output = %s", code, stdout.String())
	}
	var parsed doctor.Report
	if err := jsonx.Unmarshal([]byte(strings.TrimSpace(stdout.String())), &parsed); err != nil {
		t.Fatalf("decode failure report: %v", err)
	}
	if !parsed.Failed() {
		t.Fatalf("expected failed report: %s", stdout.String())
	}
	for _, secret := range []string{"CMD_ACCESS_SECRET", "CMD_SECRET_SECRET", server.URL} {
		if strings.Contains(stdout.String(), secret) {
			t.Fatalf("failure doctor output leaked %q: %s", secret, stdout.String())
		}
	}
}

// TestProjectDoctorMediaSecretFileErrorRedactsRawValues 验证凭据文件解析失败时
// 仍把原始 endpoint/凭据加入 doctor 脱敏集合，且错误不包含文件路径或凭据值。
func TestProjectDoctorMediaSecretFileErrorRedactsRawValues(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing-access-key")
	rawSecret := "RAW_SECRET_VALUE_FOR_REDACTION"
	rawEndpoint := "https://s3.example.com"
	cfg := &Config{Media: MediaConfig{
		Backend: "object",
		ObjectStore: MediaObjectStoreConfig{
			Endpoint:      rawEndpoint,
			Bucket:        "media-bucket",
			AccessKeyFile: filepath.ToSlash(missing),
			SecretKey:     rawSecret,
		},
	}}
	projected := projectDoctorConfig(cfg, "")
	if projected.Media.ConfigErr == "" {
		t.Fatal("expected secret file config error")
	}
	for _, leaked := range []string{rawEndpoint, rawSecret, missing} {
		if strings.Contains(projected.Media.ConfigErr, leaked) {
			t.Fatalf("ConfigErr leaked %q: %s", leaked, projected.Media.ConfigErr)
		}
	}
	for _, want := range []string{rawEndpoint, rawSecret} {
		if !slices.Contains(projected.Secrets, want) {
			t.Fatalf("doctor secrets missing %q: %v", want, projected.Secrets)
		}
	}
}
