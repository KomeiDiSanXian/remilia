package app

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func e2eRequest(t *testing.T, method, url, token, key string) (int, []byte, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if key != "" {
		req.Header.Set(control.HeaderIdempotencyKey, key)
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
	return resp.StatusCode, raw, resp.Header
}

// TestWriteAPIE2E 用真实账号 Host/FSM/Scheduler 跑通 admin 写 API 的完整链路。
func TestWriteAPIE2E(t *testing.T) {
	fixture := newAdminFixture(t)
	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
	audit, err := control.OpenFileAuditLog(auditPath)
	if err != nil {
		t.Fatalf("OpenFileAuditLog: %v", err)
	}
	t.Cleanup(func() { _ = audit.Close() })
	server, err := control.New(control.Config{
		Node: "node-e2e",
		Addr: "127.0.0.1:0",
		Tokens: []control.TokenRule{
			{Name: "viewer", Token: "viewer-token", Role: control.RoleViewer},
			{Name: "operator", Token: "operator-token", Role: control.RoleOperator},
			{Name: "owner", Token: "owner-token", Role: control.RoleOwner},
		},
		Plugins:     fixture.admin.Plugins,
		FSMCancel:   fixture.admin.FSMCancel,
		JobAction:   fixture.admin.JobAction,
		AuditStore:  audit,
		Idempotency: control.NewMemoryIdempotencyStore(time.Hour),
	})
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	if err := server.Start(); err != nil {
		t.Fatalf("server.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = server.Stop(ctx)
	})
	base := "http://" + server.Addr()

	// 插件 disable：operator + Idempotency-Key。
	pluginURL := base + "/api/v1/plugins/ping/disable?account=default/onebot/10001"
	status, raw, header := e2eRequest(t, http.MethodPost, pluginURL, "operator-token", "e2e-plugin")
	if status != http.StatusOK {
		t.Fatalf("plugin disable = %d %s", status, raw)
	}
	var mutation control.MutationResponse
	if err := jsonx.Unmarshal(raw, &mutation); err != nil {
		t.Fatalf("decode plugin: %v", err)
	}
	if mutation.Plugin == nil || mutation.Plugin.Enabled || mutation.Plugin.Loaded {
		t.Fatalf("plugin state = %+v", mutation.Plugin)
	}
	status, replayRaw, replayHeader := e2eRequest(t, http.MethodPost, pluginURL, "operator-token", "e2e-plugin")
	if status != http.StatusOK || replayHeader.Get(control.HeaderIdempotent) != "true" {
		t.Fatalf("plugin replay = %d headers=%v", status, replayHeader)
	}
	if string(raw) != string(replayRaw) {
		t.Fatalf("replay body mismatch: %s vs %s", raw, replayRaw)
	}
	if header.Get(control.HeaderRequestID) == "" {
		t.Fatal("missing request id header")
	}

	// 任务 run：幂等重放不能重复执行。
	jobURL := base + "/api/v1/jobs/default/onebot/10001/plugin/job/run"
	status, raw, _ = e2eRequest(t, http.MethodPost, jobURL, "operator-token", "e2e-job")
	if status != http.StatusOK {
		t.Fatalf("job run = %d %s", status, raw)
	}
	var first control.MutationResponse
	if err := jsonx.Unmarshal(raw, &first); err != nil {
		t.Fatalf("decode job: %v", err)
	}
	if first.Job == nil || first.Job.Runs != 1 {
		t.Fatalf("job run state = %+v", first.Job)
	}
	status, raw, _ = e2eRequest(t, http.MethodPost, jobURL, "operator-token", "e2e-job")
	if status != http.StatusOK {
		t.Fatalf("job replay = %d %s", status, raw)
	}
	var replayed control.MutationResponse
	if err := jsonx.Unmarshal(raw, &replayed); err != nil {
		t.Fatalf("decode job replay: %v", err)
	}
	if replayed.Job == nil || replayed.Job.Runs != 1 {
		t.Fatalf("job replayed state = %+v", replayed.Job)
	}

	// FSM：先创建会话，再通过 admin 取消。
	ctx := context.Background()
	evt := event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Chat: event.Chat{ID: "group-1"}, Sender: event.User{ID: "user-1"},
	}
	if _, err := fixture.fsm.Begin(ctx, engine.NewContext(ctx, evt, nil), "flip"); err != nil {
		t.Fatalf("fsm.Begin: %v", err)
	}
	fsmURL := base + "/api/v1/fsm/default/onebot/10001/flip/group-1/user-1/cancel"
	status, raw, _ = e2eRequest(t, http.MethodPost, fsmURL, "operator-token", "")
	if status != http.StatusOK {
		t.Fatalf("fsm cancel = %d %s", status, raw)
	}
	if err := jsonx.Unmarshal(raw, &mutation); err != nil {
		t.Fatalf("decode fsm: %v", err)
	}
	if mutation.FSM == nil || !mutation.FSM.Canceled {
		t.Fatalf("fsm state = %+v", mutation.FSM)
	}

	// 读路径与审计查询保持可用；viewer 不能写。
	if status, _, _ := e2eRequest(t, http.MethodGet, base+"/api/v1/accounts", "viewer-token", ""); status != http.StatusOK {
		t.Fatalf("viewer accounts = %d", status)
	}
	if status, _, _ := e2eRequest(t, http.MethodPost, pluginURL, "viewer-token", ""); status != http.StatusForbidden {
		t.Fatalf("viewer write = %d", status)
	}
	if status, _, _ := e2eRequest(t, http.MethodPost, pluginURL, "", ""); status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated write = %d", status)
	}
	status, raw, _ = e2eRequest(t, http.MethodGet, base+"/api/v1/logs?limit=20", "viewer-token", "")
	if status != http.StatusOK {
		t.Fatalf("logs = %d %s", status, raw)
	}
	var logs struct {
		Events []control.AuditEvent `json:"events"`
	}
	if err := jsonx.Unmarshal(raw, &logs); err != nil {
		t.Fatalf("decode logs: %v", err)
	}
	if len(logs.Events) == 0 {
		t.Fatal("no audit events")
	}
	data, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatalf("read audit: %v", err)
	}
	for _, token := range []string{"viewer-token", "operator-token", "owner-token"} {
		if strings.Contains(string(data), token) {
			t.Fatalf("audit file leaked token %q", token)
		}
	}
}
