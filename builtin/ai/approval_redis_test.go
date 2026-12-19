package ai

import (
	"context"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// TestAIApprovalRedisPersistenceAndRestart 使用真实 Redis state 后端验证审批
// token/请求持久化、重启后持久化描述符恢复执行一次、重放/过期拒绝与新审批恢复（#435/#559）。
// 未设置 REDIS_URL 时显式跳过（本地/Windows 由 CI service 执行）。
func TestAIApprovalRedisPersistenceAndRestart(t *testing.T) {
	store := openRedisTestStore(t, os.Getenv("REDIS_URL"))
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	var calls1, calls2 atomic.Int32
	eng1, h1, em1, _ := startAIToolHost(t, map[string]any{
		"provider": "echo", "stream": false, "max_tool_rounds": 2,
		"tools": map[string]any{"approval": map[string]any{"ttl": "5m"}},
	}, aiToolHostOptions{
		extras: []plugin.Factory{approvalTestFactory(func() { calls1.Add(1) })},
		store:  store, now: nowFn,
	})
	grantPermission(t, eng1, em1, "u", permissionUse)
	grantPermission(t, eng1, em1, "u", "ai.tool.approvalp.danger")
	em1.reset()
	processEvent(t, eng1, em1, aiEvent("redis-call-1", "g", "u", `/ai [[tool:plugin_approvalp_danger {}]]`))
	oldToken, _, _ := takeApprovalPrompt(t, em1)
	if err := h1.Stop(context.Background()); err != nil {
		t.Fatalf("Stop h1: %v", err)
	}

	eng2, _, em2, p2 := startAIToolHost(t, map[string]any{
		"provider": "echo", "stream": false, "max_tool_rounds": 2,
		"tools": map[string]any{"approval": map[string]any{"ttl": "5m"}},
	}, aiToolHostOptions{
		extras: []plugin.Factory{approvalTestFactory(func() { calls2.Add(1) })},
		store:  store, now: nowFn,
	})
	takeAudits := auditCollector559(p2)
	// 重启后持久化描述符由新实例重建：旧 token 执行一次（不再丢失 handler）。
	em2.reset()
	processEvent(t, eng2, em2, aiInteractionEvent("redis-restart-click", "g", "u", oldToken))
	if calls1.Load() != 0 || calls2.Load() != 1 {
		t.Fatalf("old Redis approval token calls1=%d calls2=%d, want 0/1", calls1.Load(), calls2.Load())
	}
	if !strings.Contains(em2.text(), "approved-result") {
		t.Fatalf("restart Redis approval reply = %q", em2.text())
	}
	if counts := statusCounts559(takeAudits()); counts["ok"] != 1 {
		t.Fatalf("restart Redis approval audits = %+v", counts)
	}
	// 同 token 重放：不执行、审计 approval_replayed。
	em2.reset()
	processEvent(t, eng2, em2, aiInteractionEvent("redis-replay-click", "g", "u", oldToken))
	if calls1.Load() != 0 || calls2.Load() != 1 {
		t.Fatalf("replayed Redis approval token executed: %d/%d", calls1.Load(), calls2.Load())
	}
	if counts := statusCounts559(takeAudits()); counts["approval_replayed"] != 1 {
		t.Fatalf("replay Redis approval audits = %+v", counts)
	}
	// 推进过期时间后再次点击仍拒绝。
	nowMu.Lock()
	now = now.Add(10 * time.Minute)
	nowMu.Unlock()
	processEvent(t, eng2, em2, aiInteractionEvent("redis-expired-click", "g", "u", oldToken))
	if calls1.Load() != 0 || calls2.Load() != 1 {
		t.Fatalf("expired Redis approval token executed handler: %d/%d", calls1.Load(), calls2.Load())
	}
	// 重启后的新审批可正常发送并批准执行。
	em2.reset()
	processEvent(t, eng2, em2, aiEvent("redis-call-2", "g", "u", `/ai [[tool:plugin_approvalp_danger {}]]`))
	newToken, _, _ := takeApprovalPrompt(t, em2)
	em2.reset()
	processEvent(t, eng2, em2, aiInteractionEvent("redis-new-click", "g", "u", newToken))
	if calls2.Load() != 2 {
		t.Fatalf("new Redis approval calls = %d, want 2", calls2.Load())
	}
	if !strings.Contains(em2.text(), "approved-result") {
		t.Fatalf("new Redis approval reply = %q", em2.text())
	}
}
