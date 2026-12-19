package ai

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func TestAIStateSchemaGoldenLegacyMigrationAndFuturePreservation649(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	store := state.NewMemory()

	// 1) 会话：缺少 schema_version 的旧记录可读取，并在下次写入迁移到 1。
	legacySession := []byte(`{"chat_id":"legacy","revision":1,"created_at":"2026-12-19T09:00:00Z","updated_at":"2026-12-19T09:00:00Z","entries":[{"id":"u1","role":"user","content":"old"}]}`)
	if err := store.Put(ctx, SessionNamespace, "chat:legacy", legacySession); err != nil {
		t.Fatal(err)
	}
	sessions, err := NewSessionStore(store, SessionStoreConfig{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := sessions.Load(ctx, "legacy")
	if err != nil || loaded.SchemaVersion != SessionSchemaVersion || len(loaded.Entries) != 1 {
		t.Fatalf("legacy session load = (%+v, %v)", loaded, err)
	}
	if _, _, err := sessions.Append(ctx, "legacy", SessionEntry{ID: "u2", Role: roleUser, Content: "new"}); err != nil {
		t.Fatalf("legacy session append/migrate: %v", err)
	}
	migratedRaw, _ := store.Get(ctx, SessionNamespace, "chat:legacy")
	var migrated SessionRecord
	if err := jsonx.Unmarshal(migratedRaw, &migrated); err != nil || migrated.SchemaVersion != SessionSchemaVersion || len(migrated.Entries) != 2 {
		t.Fatalf("migrated session = (%s, %+v, %v)", migratedRaw, migrated, err)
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

	// 2) 策略：legacy 0 可读取并迁移；future 99 保留原字节。
	legacyPolicy := []byte(`{"chat_id":"p-old","enabled":true,"history_mode":"off","history_limit":0,"rate_window":"1m0s"}`)
	if err := store.Put(ctx, PolicyNamespace, "chat:p-old", legacyPolicy); err != nil {
		t.Fatal(err)
	}
	policies, err := NewPolicyStore(store, ChatPolicy{SchemaVersion: PolicySchemaVersion, HistoryMode: HistoryModeOff, RateWindow: "1m0s"}, PolicyStoreConfig{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	gotPolicy, found, err := policies.Get(ctx, "p-old")
	if err != nil || !found || gotPolicy.SchemaVersion != PolicySchemaVersion || !gotPolicy.Enabled {
		t.Fatalf("legacy policy get = (%+v, %v, %v)", gotPolicy, found, err)
	}
	if _, err := policies.Update(ctx, "p-old", func(p *ChatPolicy) error { p.Model = "m"; return nil }); err != nil {
		t.Fatalf("legacy policy migrate: %v", err)
	}
	migratedPolicyRaw, _ := store.Get(ctx, PolicyNamespace, "chat:p-old")
	if err := CheckPolicySchemaMigrated649(migratedPolicyRaw); err != nil {
		t.Fatal(err)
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

	// 3) 预算：legacy 0 可读取并迁移；future 99 保留原字节。
	legacyBudget := []byte(`{"chat_id":"b-old","revision":1,"tokens_used":5,"window_count":1,"window_start":"2026-12-19T09:00:00Z"}`)
	if err := store.Put(ctx, BudgetNamespace, "chat:b-old:state", legacyBudget); err != nil {
		t.Fatal(err)
	}
	budgets, err := NewBudgetStore(store, BudgetStoreConfig{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	policy := ChatPolicy{SchemaVersion: PolicySchemaVersion, Enabled: true, HistoryMode: HistoryModeOff, RateWindow: "1m", BudgetTokens: 100}
	res, err := budgets.Reserve(ctx, "b-old", "r1", policy, 1, 1, 0, now, time.Minute)
	if err != nil {
		t.Fatalf("legacy budget reserve/migrate: %v", err)
	}
	if _, err := res.Settle(ctx, 1, 0); err != nil {
		t.Fatal(err)
	}
	migratedBudgetRaw, _ := store.Get(ctx, BudgetNamespace, "chat:b-old:state")
	if err := CheckBudgetSchemaMigrated649(migratedBudgetRaw); err != nil {
		t.Fatal(err)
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

func CheckPolicySchemaMigrated649(raw []byte) error {
	var rec ChatPolicy
	if err := jsonx.Unmarshal(raw, &rec); err != nil {
		return err
	}
	if rec.SchemaVersion != PolicySchemaVersion {
		return errors.New("policy not migrated to current schema")
	}
	return nil
}

func CheckBudgetSchemaMigrated649(raw []byte) error {
	var rec BudgetRecord
	if err := jsonx.Unmarshal(raw, &rec); err != nil {
		return err
	}
	if rec.SchemaVersion != BudgetSchemaVersion {
		return errors.New("budget not migrated to current schema")
	}
	return nil
}
