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
// token 持久化、重启后旧 handler 丢失安全拒绝、过期拒绝与新审批恢复（#435）。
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

	eng2, _, em2, _ := startAIToolHost(t, map[string]any{
		"provider": "echo", "stream": false, "max_tool_rounds": 2,
		"tools": map[string]any{"approval": map[string]any{"ttl": "5m"}},
	}, aiToolHostOptions{
		extras: []plugin.Factory{approvalTestFactory(func() { calls2.Add(1) })},
		store:  store, now: nowFn,
	})
	// 重启后旧 token 记录仍在 Redis，但进程内 handler 丢失：安全拒绝、不崩溃。
	processEvent(t, eng2, em2, aiInteractionEvent("redis-restart-click", "g", "u", oldToken))
	if calls1.Load() != 0 || calls2.Load() != 0 {
		t.Fatalf("old Redis approval token executed handler: %d/%d", calls1.Load(), calls2.Load())
	}
	// 推进过期时间后再次点击仍拒绝。
	nowMu.Lock()
	now = now.Add(10 * time.Minute)
	nowMu.Unlock()
	processEvent(t, eng2, em2, aiInteractionEvent("redis-expired-click", "g", "u", oldToken))
	if calls1.Load() != 0 || calls2.Load() != 0 {
		t.Fatalf("expired Redis approval token executed handler: %d/%d", calls1.Load(), calls2.Load())
	}
	// 重启后的新审批可正常发送并批准执行。
	grantPermission(t, eng2, em2, "u", permissionUse)
	grantPermission(t, eng2, em2, "u", "ai.tool.approvalp.danger")
	em2.reset()
	processEvent(t, eng2, em2, aiEvent("redis-call-2", "g", "u", `/ai [[tool:plugin_approvalp_danger {}]]`))
	newToken, _, _ := takeApprovalPrompt(t, em2)
	em2.reset()
	processEvent(t, eng2, em2, aiInteractionEvent("redis-new-click", "g", "u", newToken))
	if calls2.Load() != 1 {
		t.Fatalf("new Redis approval calls = %d, want 1", calls2.Load())
	}
	if !strings.Contains(em2.text(), "approved-result") {
		t.Fatalf("new Redis approval reply = %q", em2.text())
	}
}
