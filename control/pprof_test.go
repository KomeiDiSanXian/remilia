package control

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/runtime"
)

func startPProf(t *testing.T, cfg PProfConfig) (*PProfServer, string) {
	t.Helper()
	s, err := NewPProf(cfg)
	if err != nil {
		t.Fatalf("NewPProf: %v", err)
	}
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.Stop(ctx)
	})
	return s, "http://" + s.Addr()
}

func TestPProfDisabledByDefault(t *testing.T) {
	_, base := startServer(t, Config{
		Node:     "node-a",
		Addr:     "127.0.0.1:0",
		Accounts: func() []runtime.AccountStatus { return nil },
	})
	if status, _ := get(t, base+"/debug/pprof/", ""); status != http.StatusNotFound {
		t.Fatalf("pprof disabled status = %d, want 404", status)
	}
}

func TestPProfOnAdminMuxRequiresToken(t *testing.T) {
	_, base := startServer(t, Config{
		Node:     "node-a",
		Addr:     "127.0.0.1:0",
		Tokens:   []TokenRule{{Name: "owner", Token: "secret", Role: RoleOwner}},
		PProf:    true,
		Accounts: func() []runtime.AccountStatus { return nil },
	})
	if status, _ := get(t, base+"/debug/pprof/", ""); status != http.StatusUnauthorized {
		t.Fatalf("pprof without token = %d, want 401", status)
	}
	status, body := get(t, base+"/debug/pprof/", "secret")
	if status != http.StatusOK {
		t.Fatalf("pprof with token = %d %s", status, body)
	}
	if !strings.Contains(body, "goroutine") {
		t.Fatalf("pprof index missing goroutine profile: %s", body)
	}
	// healthz 仍然免认证。
	if status, _ := get(t, base+"/healthz", ""); status != http.StatusOK {
		t.Fatalf("healthz = %d", status)
	}
}

func TestPProfOnAdminMuxRequiresOwner(t *testing.T) {
	_, base := startServer(t, Config{
		Node: "node-a",
		Addr: "127.0.0.1:0",
		Tokens: []TokenRule{
			{Name: "viewer", Token: "viewer-token", Role: RoleViewer},
			{Name: "operator", Token: "operator-token", Role: RoleOperator},
			{Name: "owner", Token: "owner-token", Role: RoleOwner},
		},
		PProf:    true,
		Accounts: func() []runtime.AccountStatus { return nil },
	})
	for _, token := range []string{"viewer-token", "operator-token"} {
		if status, _ := get(t, base+"/debug/pprof/", token); status != http.StatusForbidden {
			t.Fatalf("pprof with %s = %d, want 403", token, status)
		}
	}
	if status, body := get(t, base+"/debug/pprof/", "owner-token"); status != http.StatusOK || !strings.Contains(body, "goroutine") {
		t.Fatalf("pprof with owner = %d %s", status, body)
	}
}

func TestPProfOnAdminMuxLoopbackWithoutToken(t *testing.T) {
	_, base := startServer(t, Config{
		Node:     "node-a",
		Addr:     "127.0.0.1:0",
		PProf:    true,
		Accounts: func() []runtime.AccountStatus { return nil },
	})
	if status, body := get(t, base+"/debug/pprof/", ""); status != http.StatusOK || !strings.Contains(body, "goroutine") {
		t.Fatalf("loopback admin pprof = %d %s", status, body)
	}
}

func TestPProfLoopbackWithoutToken(t *testing.T) {
	_, base := startPProf(t, PProfConfig{Addr: "127.0.0.1:0"})
	if status, body := get(t, base+"/debug/pprof/", ""); status != http.StatusOK || !strings.Contains(body, "goroutine") {
		t.Fatalf("loopback pprof = %d %s", status, body)
	}
	if status, _ := get(t, base+"/debug/pprof/cmdline", ""); status != http.StatusOK {
		t.Fatalf("loopback pprof cmdline = %d", status)
	}
}

func TestPProfTokenRequired(t *testing.T) {
	_, base := startPProf(t, PProfConfig{Addr: "127.0.0.1:0", Token: "secret"})
	if status, _ := get(t, base+"/debug/pprof/", ""); status != http.StatusUnauthorized {
		t.Fatalf("pprof without token = %d, want 401", status)
	}
	if status, _ := get(t, base+"/debug/pprof/", "wrong"); status != http.StatusUnauthorized {
		t.Fatalf("pprof with wrong token = %d, want 401", status)
	}
	if status, _ := get(t, base+"/debug/pprof/", "secret"); status != http.StatusOK {
		t.Fatalf("pprof with token = %d", status)
	}
}

func TestNewPProfValidation(t *testing.T) {
	if _, err := NewPProf(PProfConfig{}); err == nil {
		t.Fatal("missing addr should fail")
	}
	if _, err := NewPProf(PProfConfig{Addr: "0.0.0.0:8091"}); err == nil {
		t.Fatal("tokenless non-loopback pprof should fail")
	}
	if _, err := NewPProf(PProfConfig{Addr: "0.0.0.0:8091", Token: "secret"}); err != nil {
		t.Fatalf("token-protected non-loopback pprof should be allowed: %v", err)
	}
	if _, err := NewPProf(PProfConfig{Addr: ":8091"}); err == nil {
		t.Fatal("tokenless wildcard pprof should fail")
	}
}
