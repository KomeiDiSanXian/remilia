package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
)

type opsCLITestServer struct {
	mu       sync.Mutex
	paths    []string
	auth     []string
	idem     []string
	methods  []string
	failCode int
}

func newOpsCLITestServer(t *testing.T) (*httptest.Server, *opsCLITestServer) {
	t.Helper()
	state := &opsCLITestServer{}
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		state.mu.Lock()
		state.paths = append(state.paths, r.URL.Path)
		state.auth = append(state.auth, r.Header.Get("Authorization"))
		state.idem = append(state.idem, r.Header.Get(control.HeaderIdempotencyKey))
		state.methods = append(state.methods, r.Method)
		state.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer operator-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized","code":"unauthorized"}`))
			return
		}
		state.mu.Lock()
		failCode := state.failCode
		state.mu.Unlock()
		if failCode != 0 {
			w.WriteHeader(failCode)
			raw, _ := jsonx.Marshal(control.ResumeResponse{Account: account, Error: "resume failed cleanly"})
			_, _ = w.Write(raw)
			return
		}
		switch r.URL.Path {
		case "/api/v1/accounts/t/p/a/resume":
			raw, _ := jsonx.Marshal(control.ResumeResponse{
				Account: account,
				Result: runtime.ResumeResult{
					Account: account, Phase: runtime.DrainPhaseRunning, Owned: true, Epoch: 8, Allowed: true, Resumed: true,
				},
			})
			_, _ = w.Write(raw)
		case "/api/v1/accounts/drain-all":
			raw, _ := jsonx.Marshal(control.DrainAllResponse{
				Results: []runtime.DrainResult{
					{Account: account, Phase: runtime.DrainPhaseStopped, Epoch: 3, NextEpoch: 4, DurationSeconds: 0.2},
					{Account: identity.AccountRef{Tenant: "t", Platform: "p", Account: "b"}, Phase: runtime.DrainPhaseStopped, Epoch: 5, NextEpoch: 6, DurationSeconds: 0.1},
				},
				Count: 2,
			})
			_, _ = w.Write(raw)
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv, state
}

func TestResumeAndDrainAllCLI(t *testing.T) {
	srv, state := newOpsCLITestServer(t)
	host := strings.TrimPrefix(srv.URL, "http://")

	var stdout, stderr bytes.Buffer
	code := runResumeCommand([]string{
		"-account", "t/p/a", "-admin", host, "-token", "operator-token", "-idempotency-key", "resume-cli-key",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("resume code = %d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "resumed t/p/a") || !strings.Contains(stdout.String(), "owned=true") ||
		!strings.Contains(stdout.String(), "epoch=8") {
		t.Fatalf("resume stdout = %s", stdout.String())
	}
	state.mu.Lock()
	if len(state.methods) != 1 || state.methods[0] != http.MethodPost ||
		state.paths[0] != "/api/v1/accounts/t/p/a/resume" ||
		state.auth[0] != "Bearer operator-token" || state.idem[0] != "resume-cli-key" {
		t.Fatalf("resume requests = %+v %+v %+v %+v", state.methods, state.paths, state.auth, state.idem)
	}
	state.mu.Unlock()

	// 参数错误 -> 退出码 2。
	stdout.Reset()
	stderr.Reset()
	if code := runResumeCommand([]string{"-account", "bad"}, &stdout, &stderr); code != 2 {
		t.Fatalf("resume invalid args code = %d stderr=%s", code, stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = runDrainAllCommand([]string{
		"-admin", host, "-token", "operator-token", "-idempotency-key", "drain-all-cli-key",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("drain-all code = %d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "drained 2 account(s)") ||
		!strings.Contains(stdout.String(), "t/p/a phase=stopped epoch=3 next_epoch=4") ||
		!strings.Contains(stdout.String(), "t/p/b phase=stopped epoch=5 next_epoch=6") {
		t.Fatalf("drain-all stdout = %s", stdout.String())
	}
	state.mu.Lock()
	last := len(state.paths) - 1
	if state.methods[last] != http.MethodPost || state.paths[last] != "/api/v1/accounts/drain-all" ||
		state.idem[last] != "drain-all-cli-key" {
		t.Fatalf("drain-all request = %v %v idem=%v", state.methods[last], state.paths[last], state.idem[last])
	}
	state.failCode = http.StatusConflict
	state.mu.Unlock()

	stdout.Reset()
	stderr.Reset()
	code = runResumeCommand([]string{"-account", "t/p/a", "-admin", host, "-token", "operator-token"}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "resume failed cleanly") {
		t.Fatalf("resume failure code=%d stderr=%s", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	code = runDrainAllCommand([]string{"-admin", host, "-token", "operator-token"}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "resume failed cleanly") {
		t.Fatalf("drain-all failure code=%d stderr=%s", code, stderr.String())
	}
	// 参数错误 / 缺失配置 -> 退出码 2。
	stderr.Reset()
	if code := runDrainAllCommand([]string{"extra"}, &stdout, &stderr); code != 2 {
		t.Fatalf("drain-all invalid args code = %d", code)
	}
}

func TestDrainCLIIdempotencyHeader(t *testing.T) {
	var gotKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get(control.HeaderIdempotencyKey)
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
		raw, _ := jsonx.Marshal(control.DrainResponse{
			Account: account,
			Result:  runtime.DrainResult{Account: account, Phase: runtime.DrainPhaseStopped, Epoch: 1, NextEpoch: 2},
		})
		_, _ = w.Write(raw)
	}))
	defer srv.Close()
	var stdout, stderr bytes.Buffer
	code := runDrainCommand([]string{
		"-account", "t/p/a", "-admin", strings.TrimPrefix(srv.URL, "http://"),
		"-idempotency-key", "drain-cli-key",
	}, &stdout, &stderr)
	if code != 0 || gotKey != "drain-cli-key" {
		t.Fatalf("drain idempotency code=%d key=%q stderr=%s", code, gotKey, stderr.String())
	}
}
