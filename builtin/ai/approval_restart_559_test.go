package ai

// 回归/增强 #559：AI 敏感工具审批跨 Host 重启、插件重载与权限变化后的
// 可恢复行为；损坏描述符/状态安全拒绝；memory/file/sqlite/Redis 后端。

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/interaction"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/redisstore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

type approvalRecorder559 struct {
	mu   sync.Mutex
	args []string
}

func (r *approvalRecorder559) record(args string) {
	r.mu.Lock()
	r.args = append(r.args, args)
	r.mu.Unlock()
}

func (r *approvalRecorder559) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.args)
}

func (r *approvalRecorder559) last() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.args) == 0 {
		return ""
	}
	return r.args[len(r.args)-1]
}

func approvalArgFactory559(rec *approvalRecorder559) plugin.Factory {
	return aiToolTestPluginFactory("approvalp", func(pctx *plugin.Context) (any, error) {
		tool := coreai.Tool{
			Name:             "danger",
			Description:      "敏感工具",
			Schema:           jsonx.RawMessage(`{"type":"object","properties":{"secret":{"type":"string"}}}`),
			Permission:       "ai.tool.approvalp.danger",
			RequiresApproval: true,
		}
		if err := pctx.AITools.Register(tool, coreai.ToolExecutorFunc(func(_ context.Context, raw jsonx.RawMessage) (string, error) {
			rec.record(string(raw))
			return "approved-result", nil
		})); err != nil {
			return nil, err
		}
		return "approvalp", nil
	})
}

func auditCollector559(p *Plugin) func() []plugin.AuditRecord {
	var mu sync.Mutex
	var audits []plugin.AuditRecord
	p.audit = func(rec plugin.AuditRecord) {
		mu.Lock()
		audits = append(audits, rec)
		mu.Unlock()
	}
	return func() []plugin.AuditRecord {
		mu.Lock()
		defer mu.Unlock()
		out := append([]plugin.AuditRecord(nil), audits...)
		audits = nil
		return out
	}
}

func statusCounts559(audits []plugin.AuditRecord) map[string]int {
	out := map[string]int{}
	for _, rec := range audits {
		if rec.Action != "ai.tool" {
			continue
		}
		status, _ := rec.Meta["status"].(string)
		out[status]++
	}
	return out
}

func approvalRequestKey559(t *testing.T, eng *engine.Engine, token string) string {
	t.Helper()
	router, ok := eng.InteractionService().(*interaction.Router)
	if !ok || router == nil {
		t.Fatal("interaction router missing")
	}
	rec, err := router.Registry().Get(context.Background(), token)
	if err != nil {
		t.Fatalf("Get approval token %s: %v", token, err)
	}
	if rec.HandlerDescriptor == nil || rec.HandlerDescriptor.Kind != ApprovalHandlerKind {
		t.Fatalf("approval descriptor = %+v", rec.HandlerDescriptor)
	}
	key := rec.HandlerDescriptor.Params["request_key"]
	if key == "" {
		t.Fatalf("approval request key missing: %+v", rec.HandlerDescriptor)
	}
	return key
}

type approvalBackend559 struct {
	name string
	open func(t *testing.T) (state.Store, func() state.Store)
}

func approvalBackends559() []approvalBackend559 {
	return []approvalBackend559{
		{
			name: "memory",
			open: func(t *testing.T) (state.Store, func() state.Store) {
				st := state.NewMemory()
				return st, func() state.Store { return st }
			},
		},
		{
			name: "file",
			open: func(t *testing.T) (state.Store, func() state.Store) {
				dir := t.TempDir()
				st, err := filestore.Open(filestore.Config{Dir: dir})
				if err != nil {
					t.Fatalf("filestore.Open: %v", err)
				}
				return st, func() state.Store {
					st2, err := filestore.Open(filestore.Config{Dir: dir})
					if err != nil {
						t.Fatalf("filestore.Open reopen: %v", err)
					}
					return st2
				}
			},
		},
		{
			name: "sqlite",
			open: func(t *testing.T) (state.Store, func() state.Store) {
				path := filepath.Join(t.TempDir(), "ai-approval-559.db")
				st, err := sqlitestore.Open(sqlitestore.Config{Path: path})
				if err != nil {
					t.Fatalf("sqlitestore.Open: %v", err)
				}
				return st, func() state.Store {
					if err := st.Close(); err != nil {
						t.Fatalf("sqlitestore.Close: %v", err)
					}
					st2, err := sqlitestore.Open(sqlitestore.Config{Path: path})
					if err != nil {
						t.Fatalf("sqlitestore.Open reopen: %v", err)
					}
					t.Cleanup(func() { _ = st2.Close() })
					return st2
				}
			},
		},
		{
			name: "redis",
			open: func(t *testing.T) (state.Store, func() state.Store) {
				raw := strings.TrimSpace(os.Getenv("REDIS_URL"))
				if raw == "" {
					t.Skip("REDIS_URL not set; Redis approval restart integration skipped (CI service runs it)")
				}
				opt, err := redis.ParseURL(raw)
				if err != nil {
					t.Fatalf("redis.ParseURL: %v", err)
				}
				client := redis.NewClient(opt)
				pingCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := client.Ping(pingCtx).Err(); err != nil {
					_ = client.Close()
					t.Fatalf("redis ping: %v", err)
				}
				prefix := testutil.UniqueName(t, "testaiapproval559:") + ":"
				openStore := func() state.Store {
					st, err := redisstore.Open(context.Background(), redisstore.Config{Client: client, Prefix: prefix})
					if err != nil {
						t.Fatalf("redisstore.Open: %v", err)
					}
					return st
				}
				st := openStore()
				t.Cleanup(func() {
					cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cleanupCancel()
					iter := client.Scan(cleanupCtx, 0, escapeApprovalRedisGlob(prefix)+"*", 128).Iterator()
					var keys []string
					for key := range iter.Vals(cleanupCtx) {
						keys = append(keys, key)
					}
					if len(keys) > 0 {
						_ = client.Del(cleanupCtx, keys...).Err()
					}
					_ = client.Close()
				})
				return st, openStore
			},
		},
	}
}

func escapeApprovalRedisGlob(value string) string {
	var b strings.Builder
	for _, r := range value {
		switch r {
		case '*', '?', '[', ']', '\\':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func TestAIApprovalRestartResumesPersistedRequestBackends559(t *testing.T) {
	for _, backend := range approvalBackends559() {
		t.Run(backend.name, func(t *testing.T) {
			ctx := context.Background()
			base := time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC)
			var nowMu sync.Mutex
			now := base
			nowFn := func() time.Time {
				nowMu.Lock()
				defer nowMu.Unlock()
				return now
			}
			advance := func(d time.Duration) {
				nowMu.Lock()
				now = now.Add(d)
				nowMu.Unlock()
			}
			store1, reopen := backend.open(t)
			rec1 := &approvalRecorder559{}
			cfg := map[string]any{
				"provider": "echo", "stream": false, "max_tool_rounds": 2,
				"tools": map[string]any{"approval": map[string]any{"ttl": "5m"}},
			}
			eng1, h1, em1, _ := startAIToolHost(t, cfg, aiToolHostOptions{
				extras: []plugin.Factory{approvalArgFactory559(rec1)}, store: store1, now: nowFn,
			})
			grantPermission(t, eng1, em1, "u", permissionUse)
			grantPermission(t, eng1, em1, "u", "ai.tool.approvalp.danger")
			const secretArg = "ARG-SECRET-RESTART-559"
			em1.reset()
			processEvent(t, eng1, em1, aiEvent("restart-arg-call", "g", "u", `/ai [[tool:plugin_approvalp_danger {\"secret\":\"`+secretArg+`\"}]]`))
			approveToken, denyToken, _ := takeApprovalPrompt(t, em1)

			// 持久化 token 只带 kind/request_key/decision 描述符，不包含工具参数。
			requestKey := approvalRequestKey559(t, eng1, approveToken)
			router1, _ := eng1.InteractionService().(*interaction.Router)
			rec, err := router1.Registry().Get(ctx, approveToken)
			if err != nil {
				t.Fatalf("Get approve token: %v", err)
			}
			if rec.HandlerDescriptor.Version != interaction.HandlerDescriptorVersion ||
				rec.HandlerDescriptor.Kind != ApprovalHandlerKind ||
				rec.HandlerDescriptor.Params["decision"] != "approve" ||
				rec.HandlerDescriptor.Params["request_key"] != requestKey {
				t.Fatalf("approve descriptor = %+v", rec.HandlerDescriptor)
			}
			if len(rec.HandlerDescriptor.Params) != 2 {
				t.Fatalf("approval descriptor params = %+v", rec.HandlerDescriptor.Params)
			}
			rawToken, err := store1.Get(ctx, interaction.Namespace, interaction.Key(approveToken))
			if err != nil {
				t.Fatalf("get raw token: %v", err)
			}
			if strings.Contains(string(rawToken), secretArg) {
				t.Fatalf("token record leaked tool arguments: %s", rawToken)
			}
			rawApproval, err := store1.Get(ctx, interaction.Namespace, "approval:"+requestKey)
			if err != nil {
				t.Fatalf("persisted approval record missing: %v", err)
			}
			var persisted map[string]any
			if err := jsonx.Unmarshal(rawApproval, &persisted); err != nil {
				t.Fatalf("decode persisted approval: %v", err)
			}
			if persisted["schema_version"] != float64(approvalRecordSchemaVersion) ||
				persisted["status"] != approvalStatusPending ||
				persisted["request_key"] != requestKey {
				t.Fatalf("persisted approval = %v", persisted)
			}

			if err := h1.Stop(ctx); err != nil {
				t.Fatalf("Stop h1: %v", err)
			}
			store2 := reopen()
			rec2 := &approvalRecorder559{}
			eng2, _, em2, p2 := startAIToolHost(t, cfg, aiToolHostOptions{
				extras: []plugin.Factory{approvalArgFactory559(rec2)}, store: store2, now: nowFn,
			})
			takeAudits := auditCollector559(p2)

			// 权限授权已持久化，重启后正确用户点击批准执行一次并带原参数。
			em2.reset()
			processEvent(t, eng2, em2, aiInteractionEvent("restart-arg-approve", "g", "u", approveToken))
			if rec1.count() != 0 || rec2.count() != 1 {
				t.Fatalf("restart approval executions rec1=%d rec2=%d, want 0/1", rec1.count(), rec2.count())
			}
			if got := rec2.last(); got != `{"secret":"`+secretArg+`"}` {
				t.Fatalf("restart approval args = %q", got)
			}
			if !strings.Contains(em2.text(), "approved-result") {
				t.Fatalf("restart approval reply = %q", em2.text())
			}
			audits := takeAudits()
			if counts := statusCounts559(audits); counts["ok"] != 1 || len(audits) != 1 {
				t.Fatalf("restart approval audits = %+v (%v)", audits, counts)
			}
			// 同 token 重放：不执行，审计 approval_replayed（重启后无内存映射也生效）。
			em2.reset()
			processEvent(t, eng2, em2, aiInteractionEvent("restart-arg-replay", "g", "u", approveToken))
			if rec2.count() != 1 {
				t.Fatalf("replayed restart token executed: %d", rec2.count())
			}
			if strings.Contains(em2.text(), "approved-result") {
				t.Fatalf("replayed restart token replied result: %q", em2.text())
			}
			if counts := statusCounts559(takeAudits()); counts["approval_replayed"] != 1 {
				t.Fatalf("restart replay audits = %+v", counts)
			}
			// 批准后点击拒绝按钮：请求已终态，不执行，回复已处理。
			em2.reset()
			processEvent(t, eng2, em2, aiInteractionEvent("restart-arg-deny-late", "g", "u", denyToken))
			if rec2.count() != 1 {
				t.Fatalf("deny after approve executed: %d", rec2.count())
			}
			if !strings.Contains(em2.text(), "已处理") {
				t.Fatalf("deny after approve reply = %q", em2.text())
			}
			if counts := statusCounts559(takeAudits()); counts["approval_replayed"] != 1 {
				t.Fatalf("deny-after-approve audits = %+v", counts)
			}

			// 重启后新审批过期点击：不执行且审计 approval_expired。
			em2.reset()
			processEvent(t, eng2, em2, aiEvent("restart-expire-call", "g", "u", `/ai [[tool:plugin_approvalp_danger {}]]`))
			expireToken, _, _ := takeApprovalPrompt(t, em2)
			_ = takeAudits()
			advance(10 * time.Minute)
			em2.reset()
			processEvent(t, eng2, em2, aiInteractionEvent("restart-expire-click", "g", "u", expireToken))
			if rec2.count() != 1 {
				t.Fatalf("expired approval executed: %d", rec2.count())
			}
			if strings.Contains(em2.text(), "approved-result") {
				t.Fatalf("expired approval replied result: %q", em2.text())
			}
			if counts := statusCounts559(takeAudits()); counts["approval_expired"] != 1 {
				t.Fatalf("expired approval audits = %+v", counts)
			}
		})
	}
}

func TestAIApprovalRestartPersistedExpiryAudit559(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }
	store := state.NewMemory()
	rec1 := &approvalRecorder559{}
	cfg := map[string]any{
		"provider": "echo", "stream": false, "max_tool_rounds": 2,
		"tools": map[string]any{"approval": map[string]any{"ttl": "5m"}},
	}
	eng1, h1, em1, _ := startAIToolHost(t, cfg, aiToolHostOptions{
		extras: []plugin.Factory{approvalArgFactory559(rec1)}, store: store, now: nowFn,
	})
	grantPermission(t, eng1, em1, "u", permissionUse)
	grantPermission(t, eng1, em1, "u", "ai.tool.approvalp.danger")
	em1.reset()
	processEvent(t, eng1, em1, aiEvent("expire-restart-call", "g", "u", `/ai [[tool:plugin_approvalp_danger {}]]`))
	token, _, _ := takeApprovalPrompt(t, em1)
	if err := h1.Stop(ctx); err != nil {
		t.Fatalf("Stop h1: %v", err)
	}
	now = now.Add(10 * time.Minute)
	rec2 := &approvalRecorder559{}
	eng2, h2, em2, p2 := startAIToolHost(t, cfg, aiToolHostOptions{
		extras: []plugin.Factory{approvalArgFactory559(rec2)}, store: store, now: nowFn,
	})
	t.Cleanup(func() { _ = h2.Stop(context.Background()) })
	takeAudits := auditCollector559(p2)
	em2.reset()
	processEvent(t, eng2, em2, aiInteractionEvent("expire-restart-click", "g", "u", token))
	if rec1.count() != 0 || rec2.count() != 0 {
		t.Fatalf("expired restart approval executed: %d/%d", rec1.count(), rec2.count())
	}
	if counts := statusCounts559(takeAudits()); counts["approval_expired"] != 1 {
		t.Fatalf("expired restart audits = %+v", counts)
	}
}

func TestAIApprovalRestartRevokedPermissionDenies559(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }
	store := state.NewMemory()
	rec1 := &approvalRecorder559{}
	cfg := map[string]any{
		"provider": "echo", "stream": false, "max_tool_rounds": 2,
		"tools": map[string]any{"approval": map[string]any{"ttl": "5m"}},
	}
	eng1, h1, em1, _ := startAIToolHost(t, cfg, aiToolHostOptions{
		extras: []plugin.Factory{approvalArgFactory559(rec1)}, store: store, now: nowFn,
	})
	grantPermission(t, eng1, em1, "u", permissionUse)
	grantPermission(t, eng1, em1, "u", "ai.tool.approvalp.danger")
	em1.reset()
	processEvent(t, eng1, em1, aiEvent("revoke-restart-call", "g", "u", `/ai [[tool:plugin_approvalp_danger {\"secret\":\"x\"}]]`))
	token, _, _ := takeApprovalPrompt(t, em1)
	grantPermission(t, eng1, em1, "admin", "ai.tool.approvalp.danger")
	processEvent(t, eng1, em1, aiEvent("revoke-restart-perm", "g", "admin", "/perm revoke u ai.tool.approvalp.danger"))
	if err := h1.Stop(ctx); err != nil {
		t.Fatalf("Stop h1: %v", err)
	}
	rec2 := &approvalRecorder559{}
	eng2, h2, em2, p2 := startAIToolHost(t, cfg, aiToolHostOptions{
		extras: []plugin.Factory{approvalArgFactory559(rec2)}, store: store, now: nowFn,
	})
	t.Cleanup(func() { _ = h2.Stop(context.Background()) })
	takeAudits := auditCollector559(p2)
	em2.reset()
	processEvent(t, eng2, em2, aiInteractionEvent("revoke-restart-click", "g", "u", token))
	if rec2.count() != 0 {
		t.Fatalf("revoked permission approval executed after restart: %d", rec2.count())
	}
	if !strings.Contains(em2.text(), "被拒绝") {
		t.Fatalf("revoked permission reply = %q", em2.text())
	}
	if counts := statusCounts559(takeAudits()); counts["denied"] != 1 {
		t.Fatalf("revoked permission audits = %+v", counts)
	}
}

func TestAIApprovalPluginReloadResumesPending559(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }
	store := state.NewMemory()
	rec := &approvalRecorder559{}
	cfg := map[string]any{
		"provider": "echo", "stream": false, "max_tool_rounds": 2,
		"tools": map[string]any{"approval": map[string]any{"ttl": "5m"}},
	}
	eng, host, em, pOld := startAIToolHost(t, cfg, aiToolHostOptions{
		extras: []plugin.Factory{approvalArgFactory559(rec)}, store: store, now: nowFn,
	})
	grantPermission(t, eng, em, "u", permissionUse)
	grantPermission(t, eng, em, "u", "ai.tool.approvalp.danger")
	var oldAudits atomic.Int32
	em.reset()
	processEvent(t, eng, em, aiEvent("reload-approval-call", "g", "u", `/ai [[tool:plugin_approvalp_danger {\"secret\":\"reload\"}]]`))
	token, _, _ := takeApprovalPrompt(t, em)
	pOld.audit = func(plugin.AuditRecord) { oldAudits.Add(1) }
	if err := host.ReloadPlugin(context.Background(), "ai"); err != nil {
		t.Fatalf("ReloadPlugin ai: %v", err)
	}
	inst, ok := host.Get("ai")
	if !ok {
		t.Fatal("ai instance missing after reload")
	}
	pNew, ok := inst.(*Plugin)
	if !ok || pNew == pOld {
		t.Fatalf("ai reloaded instance = %T, want new *Plugin", inst)
	}
	takeNewAudits := auditCollector559(pNew)
	em.reset()
	processEvent(t, eng, em, aiInteractionEvent("reload-approval-click", "g", "u", token))
	if oldAudits.Load() != 0 || rec.count() != 1 {
		t.Fatalf("reload approval oldAudits=%d handlers=%d, want 0/1", oldAudits.Load(), rec.count())
	}
	if got := rec.last(); got != `{"secret":"reload"}` {
		t.Fatalf("reload approval args = %q", got)
	}
	if !strings.Contains(em.text(), "approved-result") {
		t.Fatalf("reload approval reply = %q", em.text())
	}
	if counts := statusCounts559(takeNewAudits()); counts["ok"] != 1 {
		t.Fatalf("reload approval audits = %+v", counts)
	}
}

func TestAIApprovalRestartCorruptDescriptorAndStateFailsClosed559(t *testing.T) {
	cases := []struct {
		name      string
		mutate    func(t *testing.T, store state.Store, token string, requestKey string)
		wantError error
	}{
		{
			name: "descriptor version unsupported",
			mutate: func(t *testing.T, store state.Store, token, _ string) {
				raw, err := store.Get(context.Background(), interaction.Namespace, interaction.Key(token))
				if err != nil {
					t.Fatalf("get token: %v", err)
				}
				var rec interaction.Record
				if err := jsonx.Unmarshal(raw, &rec); err != nil {
					t.Fatalf("decode token: %v", err)
				}
				rec.HandlerDescriptor.Version = 99
				tampered, err := jsonx.Marshal(rec)
				if err != nil {
					t.Fatalf("marshal token: %v", err)
				}
				if err := store.Put(context.Background(), interaction.Namespace, interaction.Key(token), tampered); err != nil {
					t.Fatalf("put token: %v", err)
				}
			},
			wantError: interaction.ErrUnsupportedHandlerDescriptor,
		},
		{
			name: "descriptor kind unknown",
			mutate: func(t *testing.T, store state.Store, token, _ string) {
				raw, err := store.Get(context.Background(), interaction.Namespace, interaction.Key(token))
				if err != nil {
					t.Fatalf("get token: %v", err)
				}
				var rec interaction.Record
				if err := jsonx.Unmarshal(raw, &rec); err != nil {
					t.Fatalf("decode token: %v", err)
				}
				rec.HandlerDescriptor.Kind = "unknown.kind"
				tampered, err := jsonx.Marshal(rec)
				if err != nil {
					t.Fatalf("marshal token: %v", err)
				}
				if err := store.Put(context.Background(), interaction.Namespace, interaction.Key(token), tampered); err != nil {
					t.Fatalf("put token: %v", err)
				}
			},
			wantError: interaction.ErrHandlerKindUnregistered,
		},
		{
			name: "descriptor field wrong type",
			mutate: func(t *testing.T, store state.Store, token, requestKey string) {
				raw, err := store.Get(context.Background(), interaction.Namespace, interaction.Key(token))
				if err != nil {
					t.Fatalf("get token: %v", err)
				}
				var m map[string]any
				if err := jsonx.Unmarshal(raw, &m); err != nil {
					t.Fatalf("decode token map: %v", err)
				}
				m["handler_descriptor"] = "not-an-object"
				tampered, err := jsonx.Marshal(m)
				if err != nil {
					t.Fatalf("marshal token map: %v", err)
				}
				if err := store.Put(context.Background(), interaction.Namespace, interaction.Key(token), tampered); err != nil {
					t.Fatalf("put token: %v", err)
				}
			},
			wantError: interaction.ErrInvalidHandlerDescriptor,
		},
		{
			name: "approval state corrupt json",
			mutate: func(t *testing.T, store state.Store, _, requestKey string) {
				if err := store.Put(context.Background(), interaction.Namespace, "approval:"+requestKey, []byte("{corrupt")); err != nil {
					t.Fatalf("put corrupt approval: %v", err)
				}
			},
			wantError: interaction.ErrInvalidHandlerDescriptor,
		},
		{
			name: "approval state scheme mismatch",
			mutate: func(t *testing.T, store state.Store, _, requestKey string) {
				raw, err := store.Get(context.Background(), interaction.Namespace, "approval:"+requestKey)
				if err != nil {
					t.Fatalf("get approval: %v", err)
				}
				var m map[string]any
				if err := jsonx.Unmarshal(raw, &m); err != nil {
					t.Fatalf("decode approval: %v", err)
				}
				m["schema_version"] = 99
				tampered, err := jsonx.Marshal(m)
				if err != nil {
					t.Fatalf("marshal approval: %v", err)
				}
				if err := store.Put(context.Background(), interaction.Namespace, "approval:"+requestKey, tampered); err != nil {
					t.Fatalf("put approval: %v", err)
				}
			},
			wantError: interaction.ErrInvalidHandlerDescriptor,
		},
		{
			name: "approval state missing base event",
			mutate: func(t *testing.T, store state.Store, _, requestKey string) {
				raw, err := store.Get(context.Background(), interaction.Namespace, "approval:"+requestKey)
				if err != nil {
					t.Fatalf("get approval: %v", err)
				}
				var m map[string]any
				if err := jsonx.Unmarshal(raw, &m); err != nil {
					t.Fatalf("decode approval: %v", err)
				}
				delete(m, "base_event")
				tampered, err := jsonx.Marshal(m)
				if err != nil {
					t.Fatalf("marshal approval: %v", err)
				}
				if err := store.Put(context.Background(), interaction.Namespace, "approval:"+requestKey, tampered); err != nil {
					t.Fatalf("put approval: %v", err)
				}
			},
			wantError: interaction.ErrInvalidHandlerDescriptor,
		},
		{
			name: "approval state missing",
			mutate: func(t *testing.T, store state.Store, _, requestKey string) {
				if err := store.Delete(context.Background(), interaction.Namespace, "approval:"+requestKey); err != nil {
					t.Fatalf("delete approval: %v", err)
				}
			},
			wantError: interaction.ErrInvalidHandlerDescriptor,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
			nowFn := func() time.Time { return now }
			store := state.NewMemory()
			rec1 := &approvalRecorder559{}
			cfg := map[string]any{
				"provider": "echo", "stream": false, "max_tool_rounds": 2,
				"tools": map[string]any{"approval": map[string]any{"ttl": "5m"}},
			}
			eng1, h1, em1, _ := startAIToolHost(t, cfg, aiToolHostOptions{
				extras: []plugin.Factory{approvalArgFactory559(rec1)}, store: store, now: nowFn,
			})
			grantPermission(t, eng1, em1, "u", permissionUse)
			grantPermission(t, eng1, em1, "u", "ai.tool.approvalp.danger")
			em1.reset()
			processEvent(t, eng1, em1, aiEvent("corrupt-call", "g", "u", `/ai [[tool:plugin_approvalp_danger {}]]`))
			token, _, _ := takeApprovalPrompt(t, em1)
			requestKey := approvalRequestKey559(t, eng1, token)
			if err := h1.Stop(ctx); err != nil {
				t.Fatalf("Stop h1: %v", err)
			}
			tc.mutate(t, store, token, requestKey)

			rec2 := &approvalRecorder559{}
			eng2, h2, em2, _ := startAIToolHost(t, cfg, aiToolHostOptions{
				extras: []plugin.Factory{approvalArgFactory559(rec2)}, store: store, now: nowFn,
			})
			t.Cleanup(func() { _ = h2.Stop(context.Background()) })
			router2, ok := eng2.InteractionService().(*interaction.Router)
			if !ok || router2 == nil {
				t.Fatal("router missing after restart")
			}
			ev := aiInteractionEvent("corrupt-click", "g", "u", token)
			res, err := router2.Route(engine.NewContext(ctx, ev, em2))
			if err != nil {
				t.Fatalf("corrupt approval route error = %v", err)
			}
			if res.Handled || res.Outcome != interaction.OutcomeNoHandler || !errors.Is(res.Err, interaction.ErrNoHandler) {
				t.Fatalf("corrupt approval route = %+v, want no_handler", res)
			}
			if tc.wantError != nil && !errors.Is(res.Err, tc.wantError) {
				t.Fatalf("corrupt approval error = %v, want %v", res.Err, tc.wantError)
			}
			if rec1.count() != 0 || rec2.count() != 0 {
				t.Fatalf("corrupt approval executed handlers: %d/%d", rec1.count(), rec2.count())
			}
			// 被拒绝的记录不被消费，允许修复状态后重试（此处仅验证未消费）。
			raw, err := store.Get(ctx, interaction.Namespace, interaction.Key(token))
			if err != nil {
				t.Fatalf("get token after reject: %v", err)
			}
			var stored interaction.Record
			if err := jsonx.Unmarshal(raw, &stored); err != nil {
				t.Fatalf("decode token after reject: %v", err)
			}
			if !stored.ConsumedAt.IsZero() {
				t.Fatalf("corrupt approval token was consumed: %+v", stored)
			}
		})
	}
}
