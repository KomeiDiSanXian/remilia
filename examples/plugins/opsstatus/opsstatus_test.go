package opsstatus_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/doctor"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"

	"github.com/KomeiDiSanXian/remilia/v2/examples/plugins/opsstatus"
)

const (
	viewerToken   = "example-viewer-token"
	operatorToken = "example-operator-token"
	ownerToken    = "example-owner-token"
)

func exampleRequest(t *testing.T, method, url, token, body string) (int, string) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, string(raw)
}

func TestOperationalExamplePlugin(t *testing.T) {
	ctx := context.Background()
	ext := plugin.NewExtensionRegistry()
	registry := plugin.NewRegistry()
	if err := registry.Register(opsstatus.New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope:      plugin.ScopeNode,
		Registry:   registry,
		Config:     map[string]map[string]any{"opsstatus": {"max_pending": 10}},
		Extensions: ext,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = host.Stop(context.Background()) })
	inst, ok := host.Get("opsstatus")
	if !ok {
		t.Fatal("opsstatus instance missing")
	}
	p := inst.(*opsstatus.Plugin)

	server, err := control.New(control.Config{
		Node: "node-a",
		Addr: "127.0.0.1:0",
		Tokens: []control.TokenRule{
			{Name: "viewer", Token: viewerToken, Role: control.RoleViewer},
			{Name: "operator", Token: operatorToken, Role: control.RoleOperator},
			{Name: "owner", Token: ownerToken, Role: control.RoleOwner},
		},
		Accounts:   func() []runtime.AccountStatus { return nil },
		Extensions: ext,
		Doctor: func(ctx context.Context) doctor.Report {
			return doctor.Run(ctx, doctor.Input{
				Extensions: ext,
				Config: &doctor.Config{
					Node:  "node-a",
					State: doctor.StateBackend{Backend: "memory"},
					Lease: doctor.LeaseBackend{Backend: "memory"},
				},
			})
		},
	})
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	if err := server.Start(); err != nil {
		t.Fatalf("admin Start: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = server.Stop(stopCtx)
	})
	base := "http://" + server.Addr()

	// 1) 指标出现在 /metrics，带命名空间与插件标签。
	if err := p.SetPending(3); err != nil {
		t.Fatalf("SetPending(3): %v", err)
	}
	status, metricsBody := exampleRequest(t, http.MethodGet, base+"/metrics", viewerToken, "")
	if status != http.StatusOK ||
		!strings.Contains(metricsBody, `remilia_v2_plugin_opsstatus_pending_jobs{`) ||
		!strings.Contains(metricsBody, `plugin="opsstatus"`) ||
		!strings.Contains(metricsBody, `scope="node"`) ||
		!strings.Contains(metricsBody, " 3") {
		t.Fatalf("metrics = %d %s", status, metricsBody)
	}
	if strings.Contains(metricsBody, viewerToken) {
		t.Fatalf("metrics leaked token: %s", metricsBody)
	}

	// 2) 健康读接口反映结构化的 healthy/degraded/unhealthy 与原因。
	status, healthBody := exampleRequest(t, http.MethodGet, base+"/api/v1/plugins/health", viewerToken, "")
	if status != http.StatusOK || !strings.Contains(healthBody, `"state":"healthy"`) {
		t.Fatalf("health = %d %s", status, healthBody)
	}
	if err := p.SetPending(15); err != nil {
		t.Fatalf("SetPending(15): %v", err)
	}
	_, healthBody = exampleRequest(t, http.MethodGet, base+"/api/v1/plugins/health", viewerToken, "")
	if !strings.Contains(healthBody, `"state":"degraded"`) || !strings.Contains(healthBody, "exceeds soft limit 10") {
		t.Fatalf("degraded health = %s", healthBody)
	}
	if err := p.SetPending(25); err != nil {
		t.Fatalf("SetPending(25): %v", err)
	}
	_, healthBody = exampleRequest(t, http.MethodGet, base+"/api/v1/plugins/health", viewerToken, "")
	if !strings.Contains(healthBody, `"state":"unhealthy"`) || !strings.Contains(healthBody, "exceeds hard limit 20") {
		t.Fatalf("unhealthy health = %s", healthBody)
	}
	// 默认不影响 /readyz（显式配置才生效）。
	if status, body := exampleRequest(t, http.MethodGet, base+"/readyz", "", ""); status != http.StatusOK {
		t.Fatalf("readyz with default config = %d %s", status, body)
	}

	// 3) RBAC admin 路由：viewer 读、operator/owner 写，viewer 写被拒绝。
	status, body := exampleRequest(t, http.MethodGet, base+"/api/v1/plugins/opsstatus/status", viewerToken, "")
	if status != http.StatusOK || !strings.Contains(body, `"pending":25`) {
		t.Fatalf("viewer GET status = %d %s", status, body)
	}
	if status, _ := exampleRequest(t, http.MethodGet, base+"/api/v1/plugins/opsstatus/status", "", ""); status != http.StatusUnauthorized {
		t.Fatalf("anonymous GET status = %d, want 401", status)
	}
	if status, _ := exampleRequest(t, http.MethodPost, base+"/api/v1/plugins/opsstatus/pending", viewerToken, `{"pending":4}`); status != http.StatusForbidden {
		t.Fatalf("viewer POST pending = %d, want 403", status)
	}
	status, body = exampleRequest(t, http.MethodPost, base+"/api/v1/plugins/opsstatus/pending", operatorToken, `{"pending":3}`)
	if status != http.StatusOK || !strings.Contains(body, `"pending":3`) {
		t.Fatalf("operator POST pending = %d %s", status, body)
	}
	if status, _ := exampleRequest(t, http.MethodPost, base+"/api/v1/plugins/opsstatus/pending", ownerToken, `{"pending":12}`); status != http.StatusOK {
		t.Fatalf("owner POST pending = %d, want 200", status)
	}
	if status, _ := exampleRequest(t, http.MethodPost, base+"/api/v1/plugins/opsstatus/pending", operatorToken, `{"pending":-1}`); status != http.StatusBadRequest {
		t.Fatalf("negative pending = %d, want 400", status)
	}

	// 4) doctor 检查：超过软上限时 fail 且报告稳定条目；恢复后 pass。
	status, doctorBody := exampleRequest(t, http.MethodGet, base+"/api/v1/doctor", operatorToken, "")
	if status != http.StatusServiceUnavailable || !strings.Contains(doctorBody, `"name":"plugin.opsstatus.backlog"`) ||
		!strings.Contains(doctorBody, `"status":"fail"`) {
		t.Fatalf("doctor with backlog = %d %s", status, doctorBody)
	}
	if status, _ := exampleRequest(t, http.MethodPost, base+"/api/v1/plugins/opsstatus/pending", operatorToken, `{"pending":2}`); status != http.StatusOK {
		t.Fatalf("operator POST pending reset = %d", status)
	}
	status, doctorBody = exampleRequest(t, http.MethodGet, base+"/api/v1/doctor", operatorToken, "")
	if status != http.StatusOK || !strings.Contains(doctorBody, `"name":"plugin.opsstatus.backlog"`) ||
		!strings.Contains(doctorBody, `"status":"pass"`) {
		t.Fatalf("doctor recovered = %d %s", status, doctorBody)
	}

	// 5) Disable/Enable 原子移除/恢复全部扩展，无重复条目。
	if err := host.DisablePlugin(ctx, "opsstatus"); err != nil {
		t.Fatalf("DisablePlugin: %v", err)
	}
	if status, _ := exampleRequest(t, http.MethodGet, base+"/api/v1/plugins/opsstatus/status", viewerToken, ""); status != http.StatusNotFound {
		t.Fatalf("route after disable = %d, want 404", status)
	}
	_, metricsBody = exampleRequest(t, http.MethodGet, base+"/metrics", viewerToken, "")
	if strings.Contains(metricsBody, "remilia_v2_plugin_opsstatus_") {
		t.Fatalf("metric survived disable: %s", metricsBody)
	}
	if _, doctorBody = exampleRequest(t, http.MethodGet, base+"/api/v1/doctor", operatorToken, ""); strings.Contains(doctorBody, "plugin.opsstatus.backlog") {
		t.Fatalf("doctor check survived disable: %s", doctorBody)
	}
	if err := host.EnablePlugin(ctx, "opsstatus"); err != nil {
		t.Fatalf("EnablePlugin: %v", err)
	}
	if status, _ := exampleRequest(t, http.MethodGet, base+"/api/v1/plugins/opsstatus/status", viewerToken, ""); status != http.StatusOK {
		t.Fatalf("route after enable = %d, want 200", status)
	}
	_, metricsBody = exampleRequest(t, http.MethodGet, base+"/metrics", viewerToken, "")
	if got := strings.Count(metricsBody, "remilia_v2_plugin_opsstatus_pending_jobs{"); got != 1 {
		t.Fatalf("metric series after enable = %d, want 1", got)
	}
	if err := host.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if status, _ := exampleRequest(t, http.MethodGet, base+"/api/v1/plugins/opsstatus/status", viewerToken, ""); status != http.StatusNotFound {
		t.Fatalf("route after stop = %d, want 404", status)
	}
}
