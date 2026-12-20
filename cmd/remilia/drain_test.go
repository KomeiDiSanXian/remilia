package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
)

func TestParseDrainArgs(t *testing.T) {
	if _, err := parseDrainArgs(nil, &bytes.Buffer{}); err == nil {
		t.Fatal("missing --account should fail")
	}
	if _, err := parseDrainArgs([]string{"-account", "bad"}, &bytes.Buffer{}); err == nil {
		t.Fatal("invalid account key should fail")
	}
	if _, err := parseDrainArgs([]string{"-account", "t/p/a", "-timeout", "0s"}, &bytes.Buffer{}); err == nil {
		t.Fatal("non-positive timeout should fail")
	}
	opts, err := parseDrainArgs([]string{"-account", "t/p/a", "-admin", "127.0.0.1:8090", "-timeout", "5s"}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if opts.Account != "t/p/a" || opts.Admin != "127.0.0.1:8090" || opts.Timeout != 5*time.Second {
		t.Fatalf("opts = %+v", opts)
	}
}

func TestDrainEndpoint(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	cases := map[string]string{
		"127.0.0.1:8090": "http://127.0.0.1:8090/api/v1/accounts/t/p/a/drain",
		":8090":          "http://127.0.0.1:8090/api/v1/accounts/t/p/a/drain",
		"0.0.0.0:8090":   "http://127.0.0.1:8090/api/v1/accounts/t/p/a/drain",
		"[::1]:8090":     "http://[::1]:8090/api/v1/accounts/t/p/a/drain",
	}
	for addr, want := range cases {
		if got := drainEndpoint(addr, account); got != want {
			t.Fatalf("drainEndpoint(%q) = %q, want %q", addr, got, want)
		}
	}
}

func TestRunDrainCommandSuccess(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/accounts/t/p/a/drain" {
			http.NotFound(w, r)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		raw, _ := jsonx.Marshal(control.DrainResponse{
			Account: account,
			Result: runtime.DrainResult{
				Account: account, Phase: runtime.DrainPhaseStopped, Epoch: 3, NextEpoch: 4, DurationSeconds: 0.2,
			},
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	}))
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	code := runDrainCommand([]string{
		"-account", "t/p/a",
		"-admin", strings.TrimPrefix(srv.URL, "http://"),
		"-token", "secret",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %s", code, stderr.String())
	}
	if gotAuth != "Bearer secret" {
		t.Fatalf("authorization = %q", gotAuth)
	}
	if !strings.Contains(stdout.String(), "drained t/p/a") || !strings.Contains(stdout.String(), "epoch=3 next_epoch=4") {
		t.Fatalf("stdout = %s", stdout.String())
	}
}

func TestRunDrainCommandFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		raw, _ := jsonx.Marshal(control.DrainResponse{
			Account: identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"},
			Error:   "runtime: account not owned: t/p/a",
		})
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write(raw)
	}))
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	code := runDrainCommand([]string{
		"-account", "t/p/a",
		"-admin", strings.TrimPrefix(srv.URL, "http://"),
	}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit = %d, want 1 (stderr=%s)", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "account not owned") {
		t.Fatalf("stderr = %s", stderr.String())
	}
}

func TestRunDrainCommandUsesNamedOperatorToken(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		raw, _ := jsonx.Marshal(control.DrainResponse{
			Account: account,
			Result:  runtime.DrainResult{Account: account, Phase: runtime.DrainPhaseStopped},
		})
		_, _ = w.Write(raw)
	}))
	defer srv.Close()

	path := filepath.Join(t.TempDir(), "config.yaml")
	body := fmt.Sprintf(`
admin:
  listen: %q
  tokens:
    - {name: viewer, token: "viewer-token", role: viewer}
    - {name: operator, token: "operator-token", role: operator}
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`, strings.TrimPrefix(srv.URL, "http://"))
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var stdout, stderr bytes.Buffer
	code := runDrainCommand([]string{
		"-config", path,
		"-account", "t/p/a",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %s", code, stderr.String())
	}
	if gotAuth != "Bearer operator-token" {
		t.Fatalf("authorization = %q", gotAuth)
	}
}

// TestRunDrainCommandUsesConfigTokenWithAdminOverride 覆盖文档承诺：
// 显式传 -admin 但未传 -token 时，仍从配置文件回退首条 admin.tokens operator/owner token。
func TestRunDrainCommandUsesConfigTokenWithAdminOverride(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		raw, _ := jsonx.Marshal(control.DrainResponse{
			Account: account,
			Result:  runtime.DrainResult{Account: account, Phase: runtime.DrainPhaseStopped},
		})
		_, _ = w.Write(raw)
	}))
	defer srv.Close()

	path := filepath.Join(t.TempDir(), "config.yaml")
	body := `
admin:
  listen: "127.0.0.1:1"
  tokens:
    - {name: operator, token: "config-operator-token", role: operator}
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var stdout, stderr bytes.Buffer
	code := runDrainCommand([]string{
		"-config", path,
		"-admin", strings.TrimPrefix(srv.URL, "http://"),
		"-account", "t/p/a",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %s", code, stderr.String())
	}
	if gotAuth != "Bearer config-operator-token" {
		t.Fatalf("authorization = %q", gotAuth)
	}
}
