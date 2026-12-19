package ai

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/internal/leaktest"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// TestAISessionBoundedHistoryCleanupAndNoGoroutineLeak 覆盖性能与长期稳定性类别：
// 高频 /ai 调用下会话条数/状态大小有界、保留清理稳态幂等、Host Stop 无 goroutine 泄漏。
func TestAISessionBoundedHistoryCleanupAndNoGoroutineLeak(t *testing.T) {
	leaktest.Check(t)
	current := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	store := state.NewMemory()
	eng, _, em, p := startSessionHost(t, map[string]any{
		"provider": "echo",
		"stream":   false,
		"session": map[string]any{
			"enabled":          true,
			"history_limit":    5,
			"max_messages":     10,
			"retention_days":   1,
			"max_chats":        5,
			"cleanup_interval": "1h",
		},
	}, nil, store, nil)
	p.now = func() time.Time { return current }
	grantPermission(t, eng, em, "u", permissionUse)

	// 同一 chat 连续 30 轮：每轮 max_messages 裁剪，状态大小有界；注入历史不超过 history_limit。
	for i := range 30 {
		em.reset()
		processEvent(t, eng, em, aiEvent("steady-"+string(rune('a'+i%26))+"-"+string(rune('0'+i/26)), "steady-chat", "u", "/ai steady prompt"))
		if !strings.Contains(em.text(), "echo: steady prompt") {
			t.Fatalf("steady turn %d reply = %q", i, em.text())
		}
	}
	record, err := p.Sessions().Load(context.Background(), "steady-chat")
	if err != nil {
		t.Fatalf("Load steady chat: %v", err)
	}
	if len(record.Entries) > 10 {
		t.Fatalf("session entries = %d, want <= max_messages 10", len(record.Entries))
	}
	raw, err := store.Get(context.Background(), SessionNamespace, "chat:steady-chat")
	if err != nil || len(raw) > 32<<10 {
		t.Fatalf("session state size = %d bytes err=%v, want bounded (<32KiB)", len(raw), err)
	}
	// 下一次请求的 history 注入条数不超过 history_limit=5（解析 system 上下文行数）。
	rec := &recordingProvider{inner: coreai.NewEchoProvider()}
	p.provider = rec
	em.reset()
	processEvent(t, eng, em, aiEvent("steady-history-check", "steady-chat", "u", "/ai final prompt"))
	req, ok := rec.last()
	if !ok {
		t.Fatal("provider not called")
	}
	historyLines := 0
	for _, msg := range req.Messages {
		if msg.Role == "system" && strings.HasPrefix(msg.Content, historyContextHeader) {
			historyLines = strings.Count(strings.TrimPrefix(msg.Content, historyContextHeader), "\n") + 1
		}
	}
	if historyLines < 1 || historyLines > 5 {
		t.Fatalf("history lines = %d, want 1..5 (history_limit=5)", historyLines)
	}

	// max_chats=5：创建 7 个 chat 后清理裁剪最旧，剩余 <=5。
	for i := range 7 {
		current = current.Add(time.Minute)
		chatID := "cap-chat-" + string(rune('a'+i))
		processEvent(t, eng, em, aiEvent("cap-"+string(rune('0'+i)), chatID, "u", "/ai cap"))
	}
	if _, err := p.CleanupExpired(context.Background()); err != nil {
		t.Fatalf("CleanupExpired maxChats: %v", err)
	}
	stats, err := p.Sessions().Stats(context.Background())
	if err != nil || stats.Chats > 5 {
		t.Fatalf("chats after maxChats cleanup = (%+v, %v), want <=5", stats, err)
	}
	// 保留过期清理：推进 2 天后一次清空会话；再次清理幂等（删除 0）。
	current = current.Add(48 * time.Hour)
	out, err := p.CleanupExpired(context.Background())
	if err != nil || out.Sessions.SessionsDeleted == 0 {
		t.Fatalf("expiry cleanup = (%+v, %v), want deleted > 0", out, err)
	}
	out2, err := p.CleanupExpired(context.Background())
	if err != nil || out2.Sessions.SessionsDeleted != 0 || out2.Sessions.CorruptDeleted != 0 {
		t.Fatalf("steady-state cleanup = (%+v, %v), want no deletes", out2, err)
	}
}

func BenchmarkSessionStoreAppendSteadyState(b *testing.B) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	store := state.NewMemory()
	sessions, err := NewSessionStore(store, SessionStoreConfig{
		MaxMessages: 50,
		Now:         func() time.Time { return now },
	})
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	// 负载：单会话持续追加 user/assistant 交替轮次，max_messages=50 触发裁剪；目标：单次 Append 吞吐。
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		role := roleUser
		if i%2 == 1 {
			role = roleAssistant
		}
		if _, _, err := sessions.Append(ctx, "bench-chat", SessionEntry{
			ID:      "entry-" + strconv.Itoa(i),
			Role:    role,
			Content: "benchmark conversation message payload",
		}); err != nil {
			b.Fatalf("Append: %v", err)
		}
	}
}

func BenchmarkBudgetStoreReserveSettle(b *testing.B) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	budgets, err := NewBudgetStore(state.NewMemory(), BudgetStoreConfig{Now: func() time.Time { return now }})
	if err != nil {
		b.Fatal(err)
	}
	policy := ChatPolicy{
		SchemaVersion: PolicySchemaVersion, Enabled: true, HistoryMode: HistoryModeSession,
		BudgetTokens: 1_000_000, RateLimit: 100_000, RateWindow: "1m",
	}
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		res, err := budgets.Reserve(ctx, "bench-chat", "res-"+strconv.Itoa(i), policy, 10, 20, 0, now, time.Minute)
		if err != nil {
			b.Fatalf("Reserve: %v", err)
		}
		if _, err := res.Settle(ctx, 15, 0); err != nil {
			b.Fatalf("Settle: %v", err)
		}
	}
}
