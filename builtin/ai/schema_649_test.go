package ai

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func TestAIStateSchemaGoldenLegacyMigrationAndFuturePreservation649(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	store := state.NewMemory()

	// #679：缺少 schema_version（0）的预发布会话/策略/预算记录不再兼容，
	// 必须 typed 拒绝并保留原字节。

	// 1) 会话：schema 0 拒绝；future 99 保留原字节。
	legacySession := []byte(`{"chat_id":"legacy","revision":1,"created_at":"2026-12-19T09:00:00Z","updated_at":"2026-12-19T09:00:00Z","entries":[{"id":"u1","role":"user","content":"old"}]}`)
	if err := store.Put(ctx, SessionNamespace, "chat:legacy", legacySession); err != nil {
		t.Fatal(err)
	}
	sessions, err := NewSessionStore(store, SessionStoreConfig{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessions.Load(ctx, "legacy"); !errors.Is(err, ErrSessionIncompatible) {
		t.Fatalf("schema-0 session load err = %v, want ErrSessionIncompatible", err)
	}
	if _, _, err := sessions.Append(ctx, "legacy", SessionEntry{ID: "u2", Role: roleUser, Content: "new"}); !errors.Is(err, ErrSessionIncompatible) {
		t.Fatalf("schema-0 session append err = %v, want ErrSessionIncompatible", err)
	}
	if raw, _ := store.Get(ctx, SessionNamespace, "chat:legacy"); string(raw) != string(legacySession) {
		t.Fatalf("schema-0 session bytes changed: %q", raw)
	}
	futureSession := []byte(`{"schema_version":99,"chat_id":"future","revision":1}`)
	if err := store.Put(ctx, SessionNamespace, "chat:future", futureSession); err != nil {
		t.Fatal(err)
	}
	if _, _, err := sessions.Append(ctx, "future", SessionEntry{ID: "x", Role: roleUser, Content: "x"}); !errors.Is(err, ErrSessionIncompatible) {
		t.Fatalf("future session append err = %v, want ErrSessionIncompatible", err)
	}
	if raw, _ := store.Get(ctx, SessionNamespace, "chat:future"); string(raw) != string(futureSession) {
		t.Fatalf("future session bytes changed: %q", raw)
	}

	// 2) 策略：schema 0 拒绝；future 99 保留原字节。
	legacyPolicy := []byte(`{"chat_id":"p-old","enabled":true,"history_mode":"off","history_limit":0,"rate_window":"1m0s"}`)
	if err := store.Put(ctx, PolicyNamespace, "chat:p-old", legacyPolicy); err != nil {
		t.Fatal(err)
	}
	policies, err := NewPolicyStore(store, ChatPolicy{SchemaVersion: PolicySchemaVersion, HistoryMode: HistoryModeOff, RateWindow: "1m0s"}, PolicyStoreConfig{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := policies.Get(ctx, "p-old"); !errors.Is(err, ErrPolicyIncompatible) {
		t.Fatalf("schema-0 policy get err = %v, want ErrPolicyIncompatible", err)
	}
	if _, err := policies.Update(ctx, "p-old", func(p *ChatPolicy) error { p.Model = "m"; return nil }); !errors.Is(err, ErrPolicyIncompatible) {
		t.Fatalf("schema-0 policy update err = %v, want ErrPolicyIncompatible", err)
	}
	if raw, _ := store.Get(ctx, PolicyNamespace, "chat:p-old"); string(raw) != string(legacyPolicy) {
		t.Fatalf("schema-0 policy bytes changed: %q", raw)
	}
	futurePolicy := []byte(`{"schema_version":99,"chat_id":"p-future","enabled":true}`)
	if err := store.Put(ctx, PolicyNamespace, "chat:p-future", futurePolicy); err != nil {
		t.Fatal(err)
	}
	if _, err := policies.Update(ctx, "p-future", func(p *ChatPolicy) error { p.Enabled = true; return nil }); !errors.Is(err, ErrPolicyIncompatible) {
		t.Fatalf("future policy update err = %v, want ErrPolicyIncompatible", err)
	}
	if raw, _ := store.Get(ctx, PolicyNamespace, "chat:p-future"); string(raw) != string(futurePolicy) {
		t.Fatalf("future policy bytes changed: %q", raw)
	}

	// 3) 预算：schema 0 拒绝；future 99 保留原字节。
	legacyBudget := []byte(`{"chat_id":"b-old","revision":1,"tokens_used":5,"window_count":1,"window_start":"2026-12-19T09:00:00Z"}`)
	if err := store.Put(ctx, BudgetNamespace, "chat:b-old:state", legacyBudget); err != nil {
		t.Fatal(err)
	}
	budgets, err := NewBudgetStore(store, BudgetStoreConfig{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	policy := ChatPolicy{SchemaVersion: PolicySchemaVersion, Enabled: true, HistoryMode: HistoryModeOff, RateWindow: "1m", BudgetTokens: 100}
	if _, err := budgets.Reserve(ctx, "b-old", "r1", policy, 1, 1, 0, now, time.Minute); !errors.Is(err, ErrBudgetIncompatible) {
		t.Fatalf("schema-0 budget reserve err = %v, want ErrBudgetIncompatible", err)
	}
	if raw, _ := store.Get(ctx, BudgetNamespace, "chat:b-old:state"); string(raw) != string(legacyBudget) {
		t.Fatalf("schema-0 budget bytes changed: %q", raw)
	}
	futureBudget := []byte(`{"schema_version":99,"chat_id":"b-future","revision":1}`)
	if err := store.Put(ctx, BudgetNamespace, "chat:b-future:state", futureBudget); err != nil {
		t.Fatal(err)
	}
	if _, err := budgets.Reserve(ctx, "b-future", "r2", policy, 1, 1, 0, now, time.Minute); !errors.Is(err, ErrBudgetIncompatible) {
		t.Fatalf("future budget reserve err = %v, want ErrBudgetIncompatible", err)
	}
	if raw, _ := store.Get(ctx, BudgetNamespace, "chat:b-future:state"); string(raw) != string(futureBudget) {
		t.Fatalf("future budget bytes changed: %q", raw)
	}
}
