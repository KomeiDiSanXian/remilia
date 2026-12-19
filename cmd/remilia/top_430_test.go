package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
)

var topFixedTime = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

type topTestServer struct {
	mu       sync.Mutex
	methods  []string
	paths    []string
	optional bool
	status   int
}

func newTopTestServer(t *testing.T, optional bool) (*httptest.Server, *topTestServer) {
	t.Helper()
	state := &topTestServer{optional: optional, status: http.StatusOK}
	accountA := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	accountB := identity.AccountRef{Tenant: "t", Platform: "p", Account: "b"}
	write := func(w http.ResponseWriter, v any) {
		raw, err := jsonx.Marshal(v)
		if err != nil {
			t.Errorf("marshal: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		state.mu.Lock()
		state.methods = append(state.methods, r.Method)
		state.paths = append(state.paths, r.URL.Path)
		state.mu.Unlock()
		if r.Method != http.MethodGet {
			http.Error(w, "mutations are not allowed in top tests", http.StatusMethodNotAllowed)
			return
		}
		if state.status != http.StatusOK {
			w.WriteHeader(state.status)
			_, _ = w.Write([]byte(`{"error":"unauthorized","code":"unauthorized"}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer viewer-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized","code":"unauthorized"}`))
			return
		}
		switch r.URL.Path {
		case "/api/v1/accounts":
			write(w, map[string]any{
				"node":         "node-top",
				"generated_at": topFixedTime,
				"accounts": []runtime.AccountStatus{
					{
						Account: accountB, Owned: false, Ready: false, Epoch: 2,
						Spool: spool.Stats{Pending: 1}, Drain: runtime.DrainStatus{Phase: runtime.DrainPhaseStopped},
						Placement: runtime.PlacementStatus{Allowed: false, Reason: "anti_affinity"},
					},
					{
						Account: accountA, Owned: true, Ready: true, Owner: "node-top", Epoch: 7,
						LeaseExpires: time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC),
						Spool:        spool.Stats{Pending: 3}, Events: runtime.Stats{HandlerErrors: 2},
						Health:    runtime.Health{Ready: true, SourceErrors: 1, LastError: "source diff"},
						Drain:     runtime.DrainStatus{Phase: runtime.DrainPhaseRunning, OutboxPending: 2},
						Placement: runtime.PlacementStatus{Allowed: true},
						QoS: runtime.QoSStatus{
							QueueAgeSeconds: 0.25, QueueWaitCount: 2, QueueWaitSumSeconds: 0.5,
							Throttled: 1, ThrottledByReason: map[string]uint64{"rate": 1},
						},
					},
				},
			})
		case "/api/v1/spool":
			if state.optional {
				http.NotFound(w, r)
				return
			}
			write(w, control.SpoolResponse{
				Node: "node-top", SchemaVersion: 1, Resource: "spool", GeneratedAt: topFixedTime, Limit: control.MaxPageLimit, Count: 2,
				Accounts: []control.SpoolItem{
					{Account: accountA, Owned: true, Ready: true, Epoch: 7, Spool: spool.Stats{Pending: 3}, OutboxPending: 2, QueueAgeSeconds: 0.25, QueueWaitAvgSeconds: 0.25, Drain: runtime.DrainStatus{Phase: runtime.DrainPhaseRunning, OutboxPending: 2}, Events: runtime.Stats{HandlerErrors: 2}, Health: runtime.Health{Ready: true, SourceErrors: 1}, QoS: runtime.QoSStatus{Throttled: 1, QueueAgeSeconds: 0.25}},
					{Account: accountB, Owned: false, Drain: runtime.DrainStatus{Phase: runtime.DrainPhaseStopped}, Spool: spool.Stats{Pending: 1}},
				},
			})
		case "/api/v1/placement":
			if state.optional {
				http.NotFound(w, r)
				return
			}
			write(w, control.PlacementResponse{
				Node: "node-top", SchemaVersion: 1, Resource: "placement", GeneratedAt: topFixedTime, Limit: control.MaxPageLimit, Count: 2,
				Policy: runtime.PlacementPolicy{Capacity: 4},
				Watch: runtime.PlacementWatchStatus{
					Enabled: true, DryRun: true, Running: true, IntervalSeconds: 5,
					Hysteresis: 3, CooldownSeconds: 300, MaxMovesPerCycle: 1,
					Evaluations: 4, Moves: 1, MoveErrors: 0,
					LastEvaluationAt: topFixedTime,
				},
				Accounts: []runtime.PlacementAccountView{
					{Account: accountA, Owned: true, Ready: true, Epoch: 7, Allowed: true},
					{Account: accountB, Owned: false, Allowed: false, Reason: "anti_affinity"},
				},
			})
		case "/api/v1/egress":
			if state.optional {
				http.NotFound(w, r)
				return
			}
			write(w, control.EgressResponse{
				Node: "node-top", SchemaVersion: 1, Resource: "egress", GeneratedAt: topFixedTime, Limit: control.MaxPageLimit, Count: 1,
				Enabled: true,
				Subscriptions: []egress.SubscriptionStats{
					{Name: "audit", Delivered: 10, Failed: 1, Dropped: 2, DLQ: 1, QueueDepth: 3},
				},
			})
		case "/api/v1/dlq":
			if state.optional {
				http.NotFound(w, r)
				return
			}
			write(w, control.DLQResponse{
				Node: "node-top", SchemaVersion: 1, Resource: "dlq", GeneratedAt: topFixedTime, Limit: control.MaxPageLimit, Count: 1,
				Enabled: true,
				Records: []control.DLQItem{
					{Subscription: "audit", DeliveryID: "d1", Kind: "group_message", Attempts: 5, Reason: "http 500", Time: topFixedTime},
				},
			})
		case "/api/v1/plugins":
			if state.optional {
				http.NotFound(w, r)
				return
			}
			write(w, control.PluginsResponse{
				Node: "node-top", SchemaVersion: 1, Resource: "plugins", GeneratedAt: topFixedTime, Limit: control.MaxPageLimit, Count: 3,
				Plugins: []control.PluginListEntry{
					{Plugin: "alpha", State: "healthy"},
					{Plugin: "beta", State: "unhealthy"},
					{Plugin: "gamma", State: "unknown"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv, state
}

func TestTopJSONSnapshotDeterministicReadOnlyAndGracefulMissingEndpoints(t *testing.T) {
	srv, state := newTopTestServer(t, false)
	host := strings.TrimPrefix(srv.URL, "http://")
	run := func() (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := runTopWithContext(context.Background(), []string{
			"--admin", host, "--token", "viewer-token", "--json",
		}, &stdout, &stderr)
		return code, stdout.String(), stderr.String()
	}
	code1, out1, err1 := run()
	code2, out2, err2 := run()
	if code1 != 0 || code2 != 0 || err1 != "" || err2 != "" {
		t.Fatalf("top json codes=(%d,%d) errs=%q/%q", code1, code2, err1, err2)
	}
	if out1 != out2 {
		t.Fatalf("top --json not deterministic:\n---1---\n%s\n---2---\n%s", out1, out2)
	}
	var snapshot topSnapshot
	if err := jsonx.Unmarshal([]byte(out1), &snapshot); err != nil {
		t.Fatalf("decode top snapshot: %v (%s)", err, out1)
	}
	if snapshot.SchemaVersion != 1 || snapshot.Node != "node-top" || !snapshot.GeneratedAt.Equal(topFixedTime) {
		t.Fatalf("snapshot header = %+v", snapshot)
	}
	if len(snapshot.Accounts) != 2 || snapshot.Accounts[0].Account.Key() != "t/p/a" || snapshot.Accounts[1].Account.Key() != "t/p/b" {
		t.Fatalf("accounts not sorted: %+v", snapshot.Accounts)
	}
	if snapshot.Totals.Accounts != 2 || snapshot.Totals.Owned != 1 || snapshot.Totals.Ready != 1 ||
		snapshot.Totals.SpoolPending != 4 || snapshot.Totals.OutboxPending != 2 ||
		snapshot.Totals.HandlerErrors != 2 || snapshot.Totals.SourceErrors != 1 ||
		snapshot.Totals.Throttled != 1 || snapshot.Totals.EgressQueueDepth != 3 || snapshot.Totals.EgressDLQ != 1 ||
		snapshot.Totals.DLQRecords != 1 {
		t.Fatalf("totals = %+v", snapshot.Totals)
	}
	if snapshot.Accounts[0].Epoch != 7 || snapshot.Accounts[0].DrainPhase != "running" ||
		!snapshot.Accounts[0].PlacementAllowed || snapshot.Accounts[1].PlacementAllowed ||
		snapshot.Accounts[1].PlacementReason != "anti_affinity" {
		t.Fatalf("account rows = %+v", snapshot.Accounts)
	}
	if !snapshot.Placement.Enabled || !snapshot.Placement.DryRun || snapshot.Placement.Evaluations != 4 ||
		snapshot.Placement.Moves != 1 || snapshot.Placement.Hysteresis != 3 {
		t.Fatalf("placement snapshot = %+v", snapshot.Placement)
	}
	if len(snapshot.Egress) != 1 || snapshot.Egress[0].Name != "audit" || len(snapshot.DLQ.Records) != 1 ||
		snapshot.Plugins.Total != 3 || snapshot.Plugins.Healthy != 1 || snapshot.Plugins.Unhealthy != 1 || snapshot.Plugins.Unknown != 1 {
		t.Fatalf("egress/dlq/plugins snapshot = %+v / %+v / %+v", snapshot.Egress, snapshot.DLQ, snapshot.Plugins)
	}
	if len(snapshot.Unavailable) != 0 {
		t.Fatalf("unavailable = %+v", snapshot.Unavailable)
	}
	state.mu.Lock()
	methods := append([]string(nil), state.methods...)
	state.mu.Unlock()
	if len(methods) == 0 {
		t.Fatal("top made no requests")
	}
	for _, method := range methods {
		if method != http.MethodGet {
			t.Fatalf("top issued non-GET request %q", method)
		}
	}

	// 可选端点缺失（旧服务 404）时必须优雅降级并列出 unavailable。
	missingSrv, _ := newTopTestServer(t, true)
	missingHost := strings.TrimPrefix(missingSrv.URL, "http://")
	var stdout, stderr bytes.Buffer
	code := runTopWithContext(context.Background(), []string{
		"--admin", missingHost, "--token", "viewer-token", "--json",
	}, &stdout, &stderr)
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("top missing endpoints code=%d stderr=%s", code, stderr.String())
	}
	var degraded topSnapshot
	if err := jsonx.Unmarshal(stdout.Bytes(), &degraded); err != nil {
		t.Fatalf("decode degraded snapshot: %v", err)
	}
	wantUnavailable := "dlq,egress,placement,plugins,spool"
	if strings.Join(degraded.Unavailable, ",") != wantUnavailable {
		t.Fatalf("unavailable = %v, want %s", degraded.Unavailable, wantUnavailable)
	}
	if degraded.Totals.Accounts != 2 || degraded.Totals.Owned != 1 {
		t.Fatalf("degraded totals = %+v", degraded.Totals)
	}
}

func TestTopHandlesMissingAdminAndAuthErrorsAndRenders(t *testing.T) {
	// 没有 admin URL 且配置不存在 -> 用法/配置错误退出码 2。
	var stdout, stderr bytes.Buffer
	missingConfig := filepath.Join(t.TempDir(), "missing.yaml")
	code := runTopWithContext(context.Background(), []string{"--config", missingConfig}, &stdout, &stderr)
	if code != 2 || (!strings.Contains(stderr.String(), "admin") && !strings.Contains(stderr.String(), "load config")) {
		t.Fatalf("missing admin code=%d stderr=%s", code, stderr.String())
	}

	srv, _ := newTopTestServer(t, false)
	host := strings.TrimPrefix(srv.URL, "http://")
	// token 错误 -> 401 明确失败。
	stdout.Reset()
	stderr.Reset()
	code = runTopWithContext(context.Background(), []string{
		"--admin", host, "--token", "wrong-token", "--json",
	}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "unauthorized") || strings.Contains(stderr.String(), "wrong-token") {
		t.Fatalf("wrong token code=%d stderr=%s", code, stderr.String())
	}
	if strings.Contains(stdout.String(), "wrong-token") {
		t.Fatalf("top stdout leaked token: %s", stdout.String())
	}

	// 纯文本一次渲染包含所有 TUI 段落且无 ANSI 控制码；重复渲染稳定。
	render := func() (int, string, string) {
		var out, errOut bytes.Buffer
		c := runTopWithContext(context.Background(), []string{
			"--admin", host, "--token", "viewer-token", "--once", "--width", "120",
		}, &out, &errOut)
		return c, out.String(), errOut.String()
	}
	code1, text1, errText1 := render()
	code2, text2, _ := render()
	if code1 != 0 || code2 != 0 || errText1 != "" {
		t.Fatalf("top render codes=(%d,%d) stderr=%q", code1, code2, errText1)
	}
	if text1 != text2 {
		t.Fatalf("top render not deterministic:\n%s\n%s", text1, text2)
	}
	for _, want := range []string{
		"REMILIA TOP node=node-top", "ACCOUNTS total=2 owned=1 ready=1",
		"t/p/a", "QUEUES spool_pending=4 outbox_pending=2",
		"QOS throttled_total=1", "DLQ egress_records=1 egress_dlq_total=1",
		"ERRORS handler_errors=2 source_errors=1 unhealthy_plugins=1",
		"PLACEMENT watch_enabled=true dry_run=true",
		"EGRESS name=audit", "DLQ_RECORD subscription=audit",
	} {
		if !strings.Contains(text1, want) {
			t.Fatalf("top output missing %q:\n%s", want, text1)
		}
	}
	if strings.Contains(text1, "\x1b[") {
		t.Fatalf("one-shot top output contains ANSI escapes: %q", text1)
	}

	// --width 非法 -> 退出码 2。
	stdout.Reset()
	stderr.Reset()
	if code := runTopWithContext(context.Background(), []string{"--width", "10"}, &stdout, &stderr); code != 2 {
		t.Fatalf("invalid width code=%d stderr=%s", code, stderr.String())
	}
}

type cancelOnWriteWriter struct {
	cancel context.CancelFunc
	buf    bytes.Buffer
}

func (w *cancelOnWriteWriter) Write(p []byte) (int, error) {
	n, err := w.buf.Write(p)
	if w.cancel != nil {
		w.cancel()
		w.cancel = nil
	}
	return n, err
}

func TestTopLiveLoopStopsOnContextCancel(t *testing.T) {
	srv, state := newTopTestServer(t, false)
	host := strings.TrimPrefix(srv.URL, "http://")
	ctx, cancel := context.WithCancel(context.Background())
	writer := &cancelOnWriteWriter{cancel: cancel}
	var stderr bytes.Buffer
	code := runTopWithContext(ctx, []string{
		"--admin", host, "--token", "viewer-token", "--interval", "100ms",
	}, writer, &stderr)
	if code != 0 {
		t.Fatalf("live top code = %d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(writer.buf.String(), "REMILIA TOP node=node-top") {
		t.Fatalf("live top output = %s", writer.buf.String())
	}
	state.mu.Lock()
	methods := append([]string(nil), state.methods...)
	state.mu.Unlock()
	for _, method := range methods {
		if method != http.MethodGet {
			t.Fatalf("live top issued %q", method)
		}
	}
}
