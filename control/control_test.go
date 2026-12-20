package control

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/doctor"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
)

func testStatus(pending uint64) []runtime.AccountStatus {
	return []runtime.AccountStatus{{
		Account:        identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"},
		Owned:          true,
		Owner:          "node-a",
		Epoch:          7,
		LeaseExpires:   time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC),
		Ready:          true,
		Spool:          spool.Stats{Pending: pending},
		Events:         runtime.Stats{Ingested: 10, Dispatched: 9, Handled: 8, HandlerErrors: 1, Effects: 7},
		ExpiredReplies: 2,
		Shard:          runtime.ShardStatus{ID: 1, Total: 2, Supported: true},
		Dependencies: []runtime.DependencyStatus{{
			Plugin: "feature", Name: "base", Scope: "node", Stale: true,
		}},
	}}
}

func startServer(t *testing.T, cfg Config) (*Server, string) {
	t.Helper()
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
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

func get(t *testing.T, url, token string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, string(body)
}

func TestEndpoints(t *testing.T) {
	cfg := Config{
		Node:                "node-a",
		Version:             "test",
		DistributionVersion: "2.0.0-test",
		FrameworkVersion:    "v2.0.0",
		Addr:                "127.0.0.1:0",
		Accounts:            func() []runtime.AccountStatus { return testStatus(3) },
	}
	_, base := startServer(t, cfg)

	if status, body := get(t, base+"/healthz", ""); status != http.StatusOK ||
		!strings.Contains(body, `"node":"node-a"`) ||
		!strings.Contains(body, `"distribution_version":"2.0.0-test"`) ||
		!strings.Contains(body, `"framework_version":"v2.0.0"`) {
		t.Fatalf("healthz = %d %s", status, body)
	}
	if status, body := get(t, base+"/readyz", ""); status != http.StatusOK {
		t.Fatalf("readyz = %d %s", status, body)
	}

	status, body := get(t, base+"/api/v1/accounts", "")
	if status != http.StatusOK {
		t.Fatalf("accounts = %d %s", status, body)
	}
	var accounts accountsResponse
	if err := jsonx.Unmarshal([]byte(body), &accounts); err != nil {
		t.Fatalf("decode accounts: %v", err)
	}
	if len(accounts.Accounts) != 1 || accounts.Accounts[0].Epoch != 7 || accounts.Accounts[0].Spool.Pending != 3 {
		t.Fatalf("unexpected accounts: %+v", accounts.Accounts)
	}

	status, body = get(t, base+"/api/v1/leases", "")
	if status != http.StatusOK {
		t.Fatalf("leases = %d %s", status, body)
	}
	var leases leasesResponse
	if err := jsonx.Unmarshal([]byte(body), &leases); err != nil {
		t.Fatalf("decode leases: %v", err)
	}
	if len(leases.Leases) != 1 || leases.Leases[0].Key != "account/t/p/a" || leases.Leases[0].Owner != "node-a" {
		t.Fatalf("unexpected leases: %+v", leases.Leases)
	}

	status, body = get(t, base+"/api/v1/shards", "")
	if status != http.StatusOK {
		t.Fatalf("shards = %d %s", status, body)
	}
	var shards shardsResponse
	if err := jsonx.Unmarshal([]byte(body), &shards); err != nil {
		t.Fatalf("decode shards: %v", err)
	}
	if len(shards.Shards) != 1 || shards.Shards[0].ShardID != 1 || !shards.Shards[0].Supported {
		t.Fatalf("unexpected shards: %+v", shards.Shards)
	}

	status, body = get(t, base+"/metrics", "")
	if status != http.StatusOK {
		t.Fatalf("metrics = %d %s", status, body)
	}
	if status, _ := get(t, base+"/api/v1/doctor", ""); status != http.StatusNotFound {
		t.Fatalf("doctor without handler = %d, want 404", status)
	}
	for _, want := range []string{
		"remilia_v2_build_info{commit=\"\",distribution_version=\"2.0.0-test\",framework_version=\"v2.0.0\",node=\"node-a\",version=\"test\"} 1",
		`remilia_v2_account_owned{account="a",node="node-a",platform="p",tenant="t"} 1`,
		`remilia_v2_account_ready{account="a",node="node-a",platform="p",tenant="t"} 1`,
		`remilia_v2_lease_epoch{account="a",node="node-a",platform="p",tenant="t"} 7`,
		`remilia_v2_spool_pending{account="a",node="node-a",platform="p",tenant="t"} 3`,
		`remilia_v2_events_ingested_total{account="a",node="node-a",platform="p",tenant="t"} 10`,
		`remilia_v2_events_dispatched_total{account="a",node="node-a",platform="p",tenant="t"} 9`,
		`remilia_v2_events_handled_total{account="a",node="node-a",platform="p",tenant="t"} 8`,
		`remilia_v2_events_handler_errors_total{account="a",node="node-a",platform="p",tenant="t"} 1`,
		`remilia_v2_effects_total{account="a",node="node-a",platform="p",tenant="t"} 7`,
		`remilia_v2_effect_expired_total{account="a",node="node-a",platform="p",policy="fail",tenant="t"} 2`,
		`remilia_v2_dependency_stale{account="a",name="base",node="node-a",platform="p",plugin="feature",scope="node",tenant="t"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics missing %q:\n%s", want, body)
		}
	}
}

func TestLeasesOmitsUnownedAccounts(t *testing.T) {
	owned := testStatus(0)[0]
	unowned := runtime.AccountStatus{
		Account: identity.AccountRef{Tenant: "t", Platform: "p", Account: "b"},
		Owned:   false,
	}
	cfg := Config{
		Node: "node-b",
		Addr: "127.0.0.1:0",
		Accounts: func() []runtime.AccountStatus {
			// #256：模拟 node-b 的 Accounts() 同时包含自己持有和 node-a 持有的账号。
			return []runtime.AccountStatus{owned, unowned}
		},
	}
	_, base := startServer(t, cfg)

	status, body := get(t, base+"/api/v1/leases", "")
	if status != http.StatusOK {
		t.Fatalf("leases = %d %s", status, body)
	}
	var leases leasesResponse
	if err := jsonx.Unmarshal([]byte(body), &leases); err != nil {
		t.Fatalf("decode leases: %v", err)
	}
	if len(leases.Leases) != 1 {
		t.Fatalf("leases = %+v, want only the owned account", leases.Leases)
	}
	got := leases.Leases[0]
	if got.Key != "account/t/p/a" || got.Owner != "node-a" || got.Epoch != 7 || got.Expires.IsZero() {
		t.Fatalf("unexpected lease: %+v", got)
	}

	// readiness 视图仍应包含未持有的账号，只是 leases 不再伪造租约。
	status, body = get(t, base+"/api/v1/accounts", "")
	if status != http.StatusOK {
		t.Fatalf("accounts = %d %s", status, body)
	}
	var accounts accountsResponse
	if err := jsonx.Unmarshal([]byte(body), &accounts); err != nil {
		t.Fatalf("decode accounts: %v", err)
	}
	if len(accounts.Accounts) != 2 {
		t.Fatalf("accounts = %+v, want owned + unowned", accounts.Accounts)
	}
}

func TestAuthAndReady(t *testing.T) {
	cfg := Config{
		Node:     "node-a",
		Addr:     "127.0.0.1:0",
		Tokens:   []TokenRule{{Name: "owner", Token: "secret", Role: RoleOwner}},
		Accounts: func() []runtime.AccountStatus { return nil },
		Ready:    func(context.Context) error { return errors.New("fenced") },
	}
	_, base := startServer(t, cfg)

	if status, _ := get(t, base+"/healthz", ""); status != http.StatusOK {
		t.Fatalf("healthz = %d", status)
	}
	if status, _ := get(t, base+"/api/v1/accounts", ""); status != http.StatusUnauthorized {
		t.Fatalf("unauthorized accounts = %d", status)
	}
	if status, _ := get(t, base+"/metrics", "wrong"); status != http.StatusUnauthorized {
		t.Fatalf("wrong token metrics = %d", status)
	}
	if status, _ := get(t, base+"/api/v1/accounts", "secret"); status != http.StatusOK {
		t.Fatalf("authorized accounts = %d", status)
	}
	if status, body := get(t, base+"/readyz", ""); status != http.StatusServiceUnavailable || !strings.Contains(body, "fenced") {
		t.Fatalf("readyz = %d %s", status, body)
	}
}

func TestNewValidation(t *testing.T) {
	if _, err := New(Config{Node: "n"}); err == nil {
		t.Fatal("missing addr should fail")
	}
	if _, err := New(Config{Addr: "127.0.0.1:0"}); err == nil {
		t.Fatal("missing node should fail")
	}
	if _, err := New(Config{Node: "n", Addr: "0.0.0.0:0"}); err == nil {
		t.Fatal("tokenless non-loopback listen should fail")
	}
	if _, err := New(Config{Node: "n", Addr: ":0"}); err == nil {
		t.Fatal("tokenless wildcard listen should fail")
	}
	if _, err := New(Config{Node: "n", Addr: "0.0.0.0:0", Tokens: []TokenRule{{Name: "owner", Token: "secret", Role: RoleOwner}}}); err != nil {
		t.Fatalf("token-protected non-loopback listen should be allowed: %v", err)
	}
}

// TestNewKeepsLegacyVersionAlias 确认只传旧的 Version 时，两个版本字段保持一致。
func TestNewKeepsLegacyVersionAlias(t *testing.T) {
	s, err := New(Config{Node: "n", Addr: "127.0.0.1:0", Version: "legacy"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if s.cfg.Version != "legacy" || s.cfg.DistributionVersion != "legacy" {
		t.Fatalf("version aliases not normalized: %+v", s.cfg)
	}
}

// TestHealthConfigReloadStatus 覆盖 /healthz 的 config_reload 字段。
func TestHealthConfigReloadStatus(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	cfg := Config{
		Node:     "node-a",
		Addr:     "127.0.0.1:0",
		Accounts: func() []runtime.AccountStatus { return nil },
		Reload: func() ReloadStatus {
			return ReloadStatus{
				Enabled:         true,
				LastAttempt:     now,
				LastSuccess:     now,
				RestartRequired: []string{"accounts"},
				Error:           "bad yaml",
			}
		},
	}
	_, base := startServer(t, cfg)

	status, body := get(t, base+"/healthz", "")
	if status != http.StatusOK {
		t.Fatalf("healthz = %d %s", status, body)
	}
	var resp healthResponse
	if err := jsonx.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("decode healthz: %v", err)
	}
	if resp.ConfigReload == nil {
		t.Fatalf("config_reload missing: %s", body)
	}
	if !resp.ConfigReload.Enabled || resp.ConfigReload.Error != "bad yaml" ||
		!resp.ConfigReload.LastSuccess.Equal(now) ||
		len(resp.ConfigReload.RestartRequired) != 1 || resp.ConfigReload.RestartRequired[0] != "accounts" {
		t.Fatalf("unexpected config_reload: %+v", resp.ConfigReload)
	}
}

// TestReloadErrorDoesNotAffectReadiness 确认重载失败只影响 /healthz 字段。
func TestReloadErrorDoesNotAffectReadiness(t *testing.T) {
	cfg := Config{
		Node:     "node-a",
		Addr:     "127.0.0.1:0",
		Accounts: func() []runtime.AccountStatus { return nil },
		Ready:    func(context.Context) error { return nil },
		Reload:   func() ReloadStatus { return ReloadStatus{Enabled: true, Error: "boom"} },
	}
	_, base := startServer(t, cfg)

	if status, body := get(t, base+"/readyz", ""); status != http.StatusOK {
		t.Fatalf("readyz = %d %s", status, body)
	}
	if status, body := get(t, base+"/healthz", ""); status != http.StatusOK ||
		!strings.Contains(body, `"error":"boom"`) {
		t.Fatalf("healthz = %d %s", status, body)
	}
}

func TestDoctorEndpoint(t *testing.T) {
	passing := doctor.Report{
		GeneratedAt: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC),
		Node:        "node-a",
		Version:     "test",
		Summary:     doctor.Summary{Pass: 1},
		Checks: []doctor.Check{{
			Name: "config", Status: doctor.StatusPass, Message: "ok",
		}},
	}
	failing := doctor.Report{
		GeneratedAt: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC),
		Node:        "node-a",
		Summary:     doctor.Summary{Fail: 1},
		Checks: []doctor.Check{{
			Name: "admin", Status: doctor.StatusFail, Message: "bad",
		}},
	}

	t.Run("pass", func(t *testing.T) {
		cfg := Config{
			Node:     "node-a",
			Addr:     "127.0.0.1:0",
			Tokens:   []TokenRule{{Name: "owner", Token: "secret-token", Role: RoleOwner}},
			Accounts: func() []runtime.AccountStatus { return nil },
			Doctor:   func(context.Context) doctor.Report { return passing },
		}
		_, base := startServer(t, cfg)
		if status, _ := get(t, base+"/api/v1/doctor", ""); status != http.StatusUnauthorized {
			t.Fatalf("unauthorized doctor = %d, want 401", status)
		}
		status, body := get(t, base+"/api/v1/doctor", "secret-token")
		if status != http.StatusOK {
			t.Fatalf("doctor = %d %s", status, body)
		}
		var report doctor.Report
		if err := jsonx.Unmarshal([]byte(body), &report); err != nil {
			t.Fatalf("decode doctor report: %v", err)
		}
		if report.Summary.Fail != 0 || len(report.Checks) != 1 || report.Checks[0].Status != doctor.StatusPass {
			t.Fatalf("unexpected report: %+v", report)
		}
	})

	t.Run("fail", func(t *testing.T) {
		cfg := Config{
			Node:     "node-a",
			Addr:     "127.0.0.1:0",
			Accounts: func() []runtime.AccountStatus { return nil },
			Doctor:   func(context.Context) doctor.Report { return failing },
		}
		_, base := startServer(t, cfg)
		status, body := get(t, base+"/api/v1/doctor", "")
		if status != http.StatusServiceUnavailable {
			t.Fatalf("failing doctor = %d, want 503", status)
		}
		if !strings.Contains(body, `"status":"fail"`) {
			t.Fatalf("failing doctor body = %s", body)
		}
	})
}

// TestDoctorEndpointViewerCannotMutate 覆盖 #354：viewer token 不能触发
// GET /api/v1/doctor 的探针副作用；operator 调用真实 doctor 时也必须只读，
// 且响应反映缺失的 state_dir 为未初始化。
func TestDoctorEndpointViewerCannotMutate(t *testing.T) {
	t.Run("viewer denied before probe", func(t *testing.T) {
		root := t.TempDir()
		marker := filepath.Join(root, "mutated")
		calls := 0
		cfg := Config{
			Node:     "node-a",
			Addr:     "127.0.0.1:0",
			Accounts: func() []runtime.AccountStatus { return nil },
			Tokens: []TokenRule{
				{Name: "viewer", Token: "viewer-token", Role: RoleViewer},
				{Name: "operator", Token: "operator-token", Role: RoleOperator},
			},
			Doctor: func(context.Context) doctor.Report {
				calls++
				_ = os.WriteFile(marker, []byte("mutated"), 0o600)
				return doctor.Report{}
			},
		}
		_, base := startServer(t, cfg)
		status, body := get(t, base+"/api/v1/doctor", "viewer-token")
		if status != http.StatusForbidden {
			t.Fatalf("viewer doctor = %d %s, want 403", status, body)
		}
		if calls != 0 {
			t.Fatalf("viewer invoked doctor callback %d times", calls)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("viewer triggered filesystem mutation: %v", err)
		}
	})

	t.Run("operator doctor is read-only and reports missing state", func(t *testing.T) {
		root := t.TempDir()
		account := doctor.Account{
			Ref:       identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"},
			StateDir:  filepath.Join(root, "state"),
			SpoolDir:  filepath.Join(root, "spool"),
			OutboxDir: filepath.Join(root, "outbox"),
		}
		input := doctor.Input{
			Version: "test",
			Config: &doctor.Config{
				Node:     "node-a",
				State:    doctor.StateBackend{Backend: "file"},
				Lease:    doctor.LeaseBackend{Backend: "memory"},
				Spool:    doctor.SpoolBackend{Backend: "wal"},
				Outbox:   doctor.OutboxBackend{Backend: "file"},
				Admin:    doctor.AdminConfig{Listen: "127.0.0.1:8090"},
				Accounts: []doctor.Account{account},
			},
		}
		cfg := Config{
			Node:     "node-a",
			Addr:     "127.0.0.1:0",
			Accounts: func() []runtime.AccountStatus { return nil },
			Tokens: []TokenRule{
				{Name: "viewer", Token: "viewer-token", Role: RoleViewer},
				{Name: "operator", Token: "operator-token", Role: RoleOperator},
			},
			Doctor: func(ctx context.Context) doctor.Report {
				return doctor.Run(ctx, input)
			},
		}
		_, base := startServer(t, cfg)
		if status, body := get(t, base+"/api/v1/doctor", "viewer-token"); status != http.StatusForbidden {
			t.Fatalf("viewer doctor = %d %s, want 403", status, body)
		}
		status, body := get(t, base+"/api/v1/doctor", "operator-token")
		if status != http.StatusOK {
			t.Fatalf("operator doctor = %d %s, want 200 (missing dirs are skip/not initialized)", status, body)
		}
		if !strings.Contains(body, `"not_initialized":1`) ||
			!strings.Contains(body, `"data directories are not initialized`) {
			t.Fatalf("doctor report does not reflect missing state dir: %s", body)
		}
		for _, path := range []string{account.StateDir, account.SpoolDir, account.OutboxDir} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("doctor created missing path %s: %v", path, err)
			}
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatalf("ReadDir(root): %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("doctor created files under missing root: %v", entries)
		}
	})
}
