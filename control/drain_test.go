package control

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
)

func post(t *testing.T, url, token string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, string(body)
}

// TestDrainEndpointAuthAndResult 覆盖 drain 端点的 token 鉴权、结果 JSON 与审计。
func TestDrainEndpointAuthAndResult(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	var (
		mu      sync.Mutex
		audited []AuditEvent
		calls   int
	)
	cfg := Config{
		Node:   "node-a",
		Addr:   "127.0.0.1:0",
		Tokens: []TokenRule{{Name: "owner", Token: "secret", Role: RoleOwner}},
		Accounts: func() []runtime.AccountStatus {
			return []runtime.AccountStatus{{Account: account, Owned: true, Ready: true}}
		},
		Drain: func(_ context.Context, got identity.AccountRef) (runtime.DrainResult, error) {
			if got != account {
				return runtime.DrainResult{}, fmt.Errorf("unexpected account %s", got.Key())
			}
			mu.Lock()
			calls++
			mu.Unlock()
			return runtime.DrainResult{
				Account:         got,
				Phase:           runtime.DrainPhaseStopped,
				Reason:          "drained",
				Epoch:           7,
				NextEpoch:       8,
				DurationSeconds: 0.25,
			}, nil
		},
		Audit: func(e AuditEvent) {
			mu.Lock()
			audited = append(audited, e)
			mu.Unlock()
		},
	}
	_, base := startServer(t, cfg)
	endpoint := base + "/api/v1/accounts/t/p/a/drain"

	if status, _ := post(t, endpoint, ""); status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated drain = %d, want 401", status)
	}
	if status, _ := post(t, endpoint, "wrong"); status != http.StatusUnauthorized {
		t.Fatalf("wrong token drain = %d, want 401", status)
	}

	status, body := post(t, endpoint, "secret")
	if status != http.StatusOK {
		t.Fatalf("drain = %d %s", status, body)
	}
	var resp DrainResponse
	if err := jsonx.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("decode drain: %v", err)
	}
	if resp.Result.Phase != runtime.DrainPhaseStopped || resp.Result.NextEpoch != 8 || resp.Result.Epoch != 7 {
		t.Fatalf("drain response = %+v", resp)
	}
	mu.Lock()
	gotCalls := calls
	gotAudit := append([]AuditEvent(nil), audited...)
	mu.Unlock()
	if gotCalls != 1 {
		t.Fatalf("drain calls = %d, want 1", gotCalls)
	}
	// #187：未通过鉴权的写尝试也会写审计；这里只校验 drain 动作本身的记录。
	var drainAudit []AuditEvent
	for _, event := range gotAudit {
		if event.Action == "drain" {
			drainAudit = append(drainAudit, event)
		}
	}
	if len(drainAudit) != 1 || drainAudit[0].Result != "success" ||
		drainAudit[0].Account != account || drainAudit[0].RemoteAddr == "" ||
		drainAudit[0].Actor != "owner" || drainAudit[0].Role != RoleOwner {
		t.Fatalf("drain audit = %+v (all audit: %+v)", drainAudit, gotAudit)
	}
}

// TestDrainEndpointErrors 覆盖未持有账号 409 与 drain 超时 408 的映射。
func TestDrainEndpointErrors(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	tests := []struct {
		name   string
		err    error
		status int
	}{
		{
			name:   "not owned",
			err:    fmt.Errorf("%w: %s", runtime.ErrNotOwned, account.Key()),
			status: http.StatusConflict,
		},
		{
			name: "incomplete",
			err: &runtime.DrainIncompleteError{
				Account: account,
				Stage:   runtime.DrainStageChats,
				Err:     context.DeadlineExceeded,
			},
			status: http.StatusRequestTimeout,
		},
		{
			name:   "closed",
			err:    runtime.ErrClosed,
			status: http.StatusConflict,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{
				Node:     "node-a",
				Addr:     "127.0.0.1:0",
				Accounts: func() []runtime.AccountStatus { return nil },
				Drain: func(context.Context, identity.AccountRef) (runtime.DrainResult, error) {
					return runtime.DrainResult{Account: account, Phase: runtime.DrainPhaseDraining}, tt.err
				},
			}
			_, base := startServer(t, cfg)
			status, body := post(t, base+"/api/v1/accounts/t/p/a/drain", "")
			if status != tt.status {
				t.Fatalf("status = %d, want %d: %s", status, tt.status, body)
			}
			if !strings.Contains(body, "error") {
				t.Fatalf("body = %s, want error field", body)
			}
		})
	}
}

// TestDrainMetrics 覆盖 accounts_draining / drain_duration / handover_total。
func TestDrainMetrics(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	status := testStatus(0)[0]
	status.Drain = runtime.DrainStatus{Phase: runtime.DrainPhaseDraining, Epoch: 7, NextEpoch: 8}
	status.Placement = runtime.PlacementStatus{Allowed: true}
	cfg := Config{
		Node:     "node-a",
		Addr:     "127.0.0.1:0",
		Accounts: func() []runtime.AccountStatus { return []runtime.AccountStatus{status} },
		Drains: func() runtime.DrainMetrics {
			buckets := make([]uint64, len(runtime.DrainDurationBuckets))
			for i := range buckets {
				buckets[i] = 1
			}
			return runtime.DrainMetrics{Accounts: map[string]runtime.DrainAccountStats{
				account.Key(): {
					Account:            account,
					Handover:           map[string]uint64{"success": 2},
					DurationCount:      1,
					DurationSumSeconds: 0.25,
					DurationBuckets:    buckets,
				},
			}}
		},
	}
	_, base := startServer(t, cfg)
	status2, body := get(t, base+"/metrics", "")
	if status2 != http.StatusOK {
		t.Fatalf("metrics = %d %s", status2, body)
	}
	labels := `{account="a",node="node-a",platform="p",tenant="t"}`
	for _, want := range []string{
		"remilia_v2_accounts_draining" + labels + " 1",
		"remilia_v2_account_placeable" + labels + " 1",
		"remilia_v2_drain_duration_seconds_count" + labels + " 1",
		"remilia_v2_drain_duration_seconds_sum" + labels + " 0.25",
		`remilia_v2_handover_total{account="a",node="node-a",platform="p",result="success",tenant="t"} 2`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics missing %q:\n%s", want, body)
		}
	}
}

// TestDrainMetricsWithoutDrains 确认未配置 Drains 时不会 panic。
func TestDrainMetricsWithoutDrains(t *testing.T) {
	cfg := Config{
		Node:     "node-a",
		Addr:     "127.0.0.1:0",
		Accounts: func() []runtime.AccountStatus { return nil },
	}
	_, base := startServer(t, cfg)
	if status, body := get(t, base+"/metrics", ""); status != http.StatusOK || !strings.Contains(body, "remilia_v2_build_info") {
		t.Fatalf("metrics = %d %s", status, body)
	}
	// Drain handler 未配置时不注册端点。
	if status, _ := post(t, base+"/api/v1/accounts/t/p/a/drain", ""); status != http.StatusNotFound && status != http.StatusMethodNotAllowed {
		t.Fatalf("drain without handler = %d, want 404/405", status)
	}
}

var _ = errors.Is
