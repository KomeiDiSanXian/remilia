package ai

import (
	"context"
	"errors"
	"math"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/encrypted"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

func TestSessionRecordCodecSchemaBoundsAndCorruptionIsolation(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	store := state.NewMemory()
	sessions, err := NewSessionStore(store, SessionStoreConfig{
		MaxMessages:   3,
		MaxEntryRunes: 10,
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	ctx := context.Background()

	if _, err := sessions.Load(ctx, "chat-1"); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("Load missing err = %v, want ErrSessionNotFound", err)
	}
	rec, changed, err := sessions.Append(ctx, "chat-1", SessionEntry{
		ID: "u1", Role: roleUser, Content: "0123456789abcdef",
	})
	if err != nil || !changed {
		t.Fatalf("Append first = (%+v, %v, %v)", rec, changed, err)
	}
	if rec.SchemaVersion != SessionSchemaVersion || rec.ChatID != "chat-1" || rec.Revision != 1 {
		t.Fatalf("record header = %+v", rec)
	}
	if len(rec.Entries) != 1 || len([]rune(rec.Entries[0].Content)) != 11 || !strings.HasSuffix(rec.Entries[0].Content, "…") {
		t.Fatalf("entry truncation = %+v", rec.Entries)
	}

	// 相同 ID 幂等追加，不产生重复条目也不增加 revision。
	rec2, changed, err := sessions.Append(ctx, "chat-1", SessionEntry{ID: "u1", Role: roleUser, Content: "duplicate"})
	if err != nil || changed || rec2.Revision != rec.Revision || len(rec2.Entries) != 1 {
		t.Fatalf("idempotent append = (%+v, %v, %v)", rec2, changed, err)
	}

	// max_messages 裁剪最旧条目。
	now = now.Add(time.Minute)
	if _, _, err := sessions.Append(ctx, "chat-1",
		SessionEntry{ID: "a1", Role: roleAssistant, Content: "reply1"},
		SessionEntry{ID: "t1", Role: roleTool, ToolName: "lookup", Content: "tool1"},
		SessionEntry{ID: "u2", Role: roleUser, Content: "next"},
	); err != nil {
		t.Fatalf("Append trim: %v", err)
	}
	rec, err = sessions.Load(ctx, "chat-1")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(rec.Entries) != 3 || rec.Entries[0].ID != "a1" || rec.Entries[2].ID != "u2" {
		t.Fatalf("trimmed entries = %+v", rec.Entries)
	}

	// 损坏/不兼容记录安全报错且不影响其他 chat；写入 fail closed 并保留原始字节（#649）。
	if err := store.Put(ctx, SessionNamespace, "chat:bad-json", []byte("{not-json")); err != nil {
		t.Fatalf("Put corrupt: %v", err)
	}
	if _, err := sessions.Load(ctx, "bad-json"); !errors.Is(err, ErrSessionCorrupt) {
		t.Fatalf("Load corrupt err = %v, want ErrSessionCorrupt", err)
	}
	if err := store.Put(ctx, SessionNamespace, "chat:bad-version", []byte(`{"schema_version":99,"chat_id":"bad-version"}`)); err != nil {
		t.Fatalf("Put incompatible: %v", err)
	}
	if _, err := sessions.Load(ctx, "bad-version"); !errors.Is(err, ErrSessionIncompatible) {
		t.Fatalf("Load incompatible err = %v, want ErrSessionIncompatible", err)
	}
	if _, err := sessions.Load(ctx, "chat-1"); err != nil {
		t.Fatalf("unrelated chat affected by corrupt record: %v", err)
	}
	corruptBefore, _ := store.Get(ctx, SessionNamespace, "chat:bad-json")
	versionBefore, _ := store.Get(ctx, SessionNamespace, "chat:bad-version")
	if _, added, err := sessions.Append(ctx, "bad-json", SessionEntry{ID: "fresh", Role: roleUser, Content: "recovered"}); !errors.Is(err, ErrSessionCorrupt) || added {
		t.Fatalf("Append over corrupt = (added=%v, err=%v), want ErrSessionCorrupt", added, err)
	}
	if _, added, err := sessions.Append(ctx, "bad-version", SessionEntry{ID: "fresh", Role: roleUser, Content: "recovered"}); !errors.Is(err, ErrSessionIncompatible) || added {
		t.Fatalf("Append over incompatible = (added=%v, err=%v), want ErrSessionIncompatible", added, err)
	}
	if raw, _ := store.Get(ctx, SessionNamespace, "chat:bad-json"); string(raw) != string(corruptBefore) {
		t.Fatalf("corrupt record overwritten: %q, want %q", raw, corruptBefore)
	}
	if raw, _ := store.Get(ctx, SessionNamespace, "chat:bad-version"); string(raw) != string(versionBefore) {
		t.Fatalf("incompatible record overwritten: %q, want %q", raw, versionBefore)
	}
	stats, err := sessions.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.Chats != 1 || stats.Corrupt != 2 {
		t.Fatalf("Stats = %+v, want 1 chat 2 corrupt", stats)
	}
}

func TestSessionUndoRetryResetAtomicTransitions(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	sessions, err := NewSessionStore(state.NewMemory(), SessionStoreConfig{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	ctx := context.Background()
	if _, err := sessions.Undo(ctx, "g"); !errors.Is(err, ErrNothingToUndo) {
		t.Fatalf("Undo empty err = %v", err)
	}
	if _, err := sessions.PrepareRetry(ctx, "g"); !errors.Is(err, ErrNothingToRetry) {
		t.Fatalf("PrepareRetry empty err = %v", err)
	}
	if _, _, err := sessions.Append(ctx, "g",
		SessionEntry{ID: "u1", Role: roleUser, Content: "first"},
		SessionEntry{ID: "a1", Role: roleAssistant, Content: "answer1"},
		SessionEntry{ID: "t1", Role: roleTool, ToolName: "lookup", Content: "tool1"},
		SessionEntry{ID: "u2", Role: roleUser, Content: "second"},
		SessionEntry{ID: "a2", Role: roleAssistant, Content: "answer2"},
	); err != nil {
		t.Fatalf("Append: %v", err)
	}
	prompt, err := sessions.PrepareRetry(ctx, "g")
	if err != nil {
		t.Fatalf("PrepareRetry: %v", err)
	}
	if prompt.ID != "u2" || prompt.Content != "second" {
		t.Fatalf("retry prompt = %+v", prompt)
	}
	rec, err := sessions.Load(ctx, "g")
	if err != nil || len(rec.Entries) != 4 || rec.Entries[3].ID != "u2" {
		t.Fatalf("after PrepareRetry = (%+v, %v)", rec, err)
	}
	// 重试流程中重新追加该回复（唯一 ID 已被移除，可再次写入）不会重复用户消息。
	rec2, changed, err := sessions.Append(ctx, "g", SessionEntry{ID: "a2", Role: roleAssistant, Content: "answer2"})
	if err != nil || !changed || len(rec2.Entries) != 5 || rec2.Entries[3].ID != "u2" {
		t.Fatalf("append retry reply = (%+v,%v,%v)", rec2, changed, err)
	}
	removed, err := sessions.Undo(ctx, "g")
	if err != nil || removed != 2 {
		t.Fatalf("Undo = (%d, %v), want 2 entries", removed, err)
	}
	rec, _ = sessions.Load(ctx, "g")
	if len(rec.Entries) != 3 || rec.Entries[0].ID != "u1" || rec.Entries[1].ID != "a1" || rec.Entries[2].ID != "t1" {
		t.Fatalf("after Undo = %+v", rec.Entries)
	}
	res, err := sessions.Reset(ctx, "g")
	if err != nil || !res.Existed || res.RemovedEntries != 3 {
		t.Fatalf("Reset = (%+v, %v)", res, err)
	}
	if _, err := sessions.Load(ctx, "g"); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("Load after Reset err = %v", err)
	}
	res, err = sessions.Reset(ctx, "g")
	if err != nil || res.Existed || res.RemovedEntries != 0 {
		t.Fatalf("Reset idempotent = (%+v, %v)", res, err)
	}
}

func TestSessionConcurrentAppendCASNoLostUpdates(t *testing.T) {
	sessions, err := NewSessionStore(state.NewMemory(), SessionStoreConfig{MaxMessages: 200})
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	ctx := context.Background()
	const workers = 24
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			entry := SessionEntry{ID: "e-" + string(rune('A'+i)), Role: roleUser, Content: "msg"}
			if _, _, err := sessions.Append(ctx, "shared", entry); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Append: %v", err)
	}
	rec, err := sessions.Load(ctx, "shared")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(rec.Entries) != workers {
		t.Fatalf("entries = %d, want %d (lost updates)", len(rec.Entries), workers)
	}
	seen := make(map[string]bool)
	for _, entry := range rec.Entries {
		seen[entry.ID] = true
	}
	if len(seen) != workers {
		t.Fatalf("unique ids = %d, want %d", len(seen), workers)
	}
}

func TestSessionRetentionCleanupMaxChatsAndInterruptedRerun(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	mem := state.NewMemory()
	base, err := NewSessionStore(mem, SessionStoreConfig{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	ctx := context.Background()
	if _, _, err := base.Append(ctx, "old", SessionEntry{ID: "u", Role: roleUser, Content: "old"}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(48 * time.Hour)
	if _, _, err := base.Append(ctx, "recent", SessionEntry{ID: "u", Role: roleUser, Content: "recent"}); err != nil {
		t.Fatal(err)
	}
	stats, err := base.Cleanup(ctx, now, 24*time.Hour, 10, 0)
	if err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if stats.SessionsDeleted != 1 || stats.CorruptDeleted != 0 {
		t.Fatalf("cleanup stats = %+v", stats)
	}
	if _, err := base.Load(ctx, "old"); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("old session still present err=%v", err)
	}
	if _, err := base.Load(ctx, "recent"); err != nil {
		t.Fatalf("recent session removed: %v", err)
	}

	// max_chats 裁剪最旧会话。
	for i := range 3 {
		now = now.Add(time.Minute)
		if _, _, err := base.Append(ctx, "chat-"+string(rune('a'+i)), SessionEntry{ID: "u", Role: roleUser, Content: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	// 当前 recent + chat-a,b,c = 4；maxChats=2 删除最旧两条。
	if _, err := base.Cleanup(ctx, now, 0, 2, 0); err != nil {
		t.Fatalf("Cleanup maxChats: %v", err)
	}
	stats2, err := base.Stats(ctx)
	if err != nil || stats2.Chats != 2 {
		t.Fatalf("chats after maxChats cleanup = (%+v, %v), want 2", stats2, err)
	}

	// 中途取消后重跑：删除按单个 key 提交，不丢失已删进度。
	for i := range 4 {
		now = now.Add(time.Hour)
		if _, _, err := base.Append(ctx, "expire-"+string(rune('0'+i)), SessionEntry{ID: "u", Role: roleUser, Content: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(48 * time.Hour)
	cancelCtx, cancel := context.WithCancel(ctx)
	fault := &cancelAfterDeleteStore{Store: mem, cancel: cancel, after: 1}
	faultStore, err := NewSessionStore(fault, SessionStoreConfig{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	out, err := faultStore.Cleanup(cancelCtx, now, 24*time.Hour, 100, 0)
	if err == nil {
		t.Fatal("expected interrupted cleanup error")
	}
	if out.SessionsDeleted == 0 {
		t.Fatalf("partial cleanup deleted = %d, want >0", out.SessionsDeleted)
	}
	// 恢复后重跑清理剩余。
	finalStore, err := NewSessionStore(mem, SessionStoreConfig{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := finalStore.Cleanup(ctx, now, 24*time.Hour, 100, 0); err != nil {
		t.Fatalf("rerun cleanup: %v", err)
	}
	finalStats, err := finalStore.Stats(ctx)
	if err != nil || finalStats.Chats != 0 {
		t.Fatalf("remaining chats = (%+v, %v), want 0", finalStats, err)
	}
}

// cancelAfterDeleteStore 在删除指定次数后取消 context，用于确定性模拟清理中断。
type cancelAfterDeleteStore struct {
	state.Store
	mu      sync.Mutex
	deletes int
	after   int
	cancel  context.CancelFunc
}

func (s *cancelAfterDeleteStore) Delete(ctx context.Context, ns, key string) error {
	if err := s.Store.Delete(ctx, ns, key); err != nil {
		return err
	}
	s.afterDelete()
	return nil
}

func (s *cancelAfterDeleteStore) DeleteIf(ctx context.Context, ns, key string, old []byte) (bool, error) {
	ok, err := state.DeleteIf(ctx, s.Store, ns, key, old)
	if err != nil || !ok {
		return ok, err
	}
	s.afterDelete()
	return true, nil
}

func (s *cancelAfterDeleteStore) afterDelete() {
	s.mu.Lock()
	s.deletes++
	if s.deletes >= s.after && s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	s.mu.Unlock()
}

func TestSessionStoreBackendParityAndEncryptionScope(t *testing.T) {
	ctx := context.Background()
	type backend struct {
		name string
		open func(t *testing.T) state.Store
	}
	backends := []backend{
		{name: "memory", open: func(t *testing.T) state.Store { return state.NewMemory() }},
		{name: "file", open: func(t *testing.T) state.Store {
			s, err := filestore.Open(filestore.Config{Dir: t.TempDir()})
			if err != nil {
				t.Fatalf("filestore.Open: %v", err)
			}
			return s
		}},
		{name: "sqlite", open: func(t *testing.T) state.Store {
			s, err := sqlitestore.Open(sqlitestore.Config{Path: t.TempDir() + "/state.db"})
			if err != nil {
				t.Fatalf("sqlitestore.Open: %v", err)
			}
			t.Cleanup(func() { _ = s.Close() })
			return s
		}},
		{name: "encrypted", open: func(t *testing.T) state.Store {
			ring, err := envelope.NewKeyring("k1", envelope.Key{ID: "k1", Material: []byte("0123456789abcdef0123456789abcdef")})
			if err != nil {
				t.Fatalf("NewKeyring: %v", err)
			}
			enc, err := encrypted.New(state.NewMemory(), encrypted.Config{Scope: "t/p/a", Keyring: ring})
			if err != nil {
				t.Fatalf("encrypted.New: %v", err)
			}
			return enc
		}},
		{name: "redis", open: func(t *testing.T) state.Store {
			url := os.Getenv("REDIS_URL")
			if url == "" {
				t.Skip("REDIS_URL not set; Redis backend integration skipped")
			}
			return openRedisTestStore(t, url)
		}},
	}
	for _, tc := range backends {
		t.Run(tc.name, func(t *testing.T) {
			store := tc.open(t)
			sessions, err := NewSessionStore(store, SessionStoreConfig{MaxMessages: 50, Now: func() time.Time {
				return time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
			}})
			if err != nil {
				t.Fatalf("NewSessionStore: %v", err)
			}
			now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
			if _, _, err := sessions.Append(ctx, "chat-parity", SessionEntry{ID: "u1", Role: roleUser, Content: "hello parity", Time: now}); err != nil {
				t.Fatalf("Append: %v", err)
			}
			if _, _, err := sessions.Append(ctx, "chat-parity", SessionEntry{ID: "a1", Role: roleAssistant, Content: "answer parity", Time: now}); err != nil {
				t.Fatalf("Append assistant: %v", err)
			}
			rec, err := sessions.Load(ctx, "chat-parity")
			if err != nil || len(rec.Entries) != 2 || rec.Entries[0].Content != "hello parity" || rec.Entries[1].Role != roleAssistant {
				t.Fatalf("Load parity = (%+v, %v)", rec, err)
			}
			// 并发追加不丢更新。
			var wg sync.WaitGroup
			for i := range 8 {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					_, _, _ = sessions.Append(ctx, "chat-parity", SessionEntry{ID: "c" + string(rune('0'+i)), Role: roleUser, Content: "c"})
				}(i)
			}
			wg.Wait()
			rec, err = sessions.Load(ctx, "chat-parity")
			if err != nil || len(rec.Entries) != 10 {
				t.Fatalf("after concurrent append entries=%d err=%v", len(rec.Entries), err)
			}
			if _, err := sessions.Reset(ctx, "chat-parity"); err != nil {
				t.Fatalf("Reset: %v", err)
			}
			if _, err := sessions.Load(ctx, "chat-parity"); !errors.Is(err, ErrSessionNotFound) {
				t.Fatalf("Load after reset err=%v, want ErrSessionNotFound", err)
			}
		})
	}

	// 加密后端原始落盘字节不得包含会话明文。
	ring, err := envelope.NewKeyring("k1", envelope.Key{ID: "k1", Material: []byte("0123456789abcdef0123456789abcdef")})
	if err != nil {
		t.Fatal(err)
	}
	inner := state.NewMemory()
	enc, err := encrypted.New(inner, encrypted.Config{Scope: "t/p/a", Keyring: ring})
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := NewSessionStore(enc, SessionStoreConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := sessions.Append(ctx, "g", SessionEntry{ID: "u", Role: roleUser, Content: "PLAINTEXT-SESSION-SENTINEL-434"}); err != nil {
		t.Fatalf("Append encrypted: %v", err)
	}
	raw, err := inner.Get(ctx, SessionNamespace, "chat:g")
	if err != nil || strings.Contains(string(raw), "PLAINTEXT-SESSION-SENTINEL-434") {
		t.Fatalf("encrypted state leaked plaintext or missing: %q err=%v", raw, err)
	}
	loaded, err := sessions.Load(ctx, "g")
	if err != nil || !strings.Contains(loaded.Entries[0].Content, "PLAINTEXT-SESSION-SENTINEL-434") {
		t.Fatalf("decrypt load = (%+v, %v)", loaded, err)
	}

	// Scoped 账号隔离：同一底层 store、相同 chatID 互不可见。
	shared := state.NewMemory()
	storeA := state.Scoped(shared, "tenant/p/a")
	storeB := state.Scoped(shared, "tenant/p/b")
	sessA, _ := NewSessionStore(storeA, SessionStoreConfig{})
	sessB, _ := NewSessionStore(storeB, SessionStoreConfig{})
	if _, _, err := sessA.Append(ctx, "same", SessionEntry{ID: "u", Role: roleUser, Content: "account-a-secret"}); err != nil {
		t.Fatal(err)
	}
	if rec, err := sessB.Load(ctx, "same"); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("account B saw account A session: %+v err=%v", rec, err)
	}
}

func TestPolicyStoreValidationPersistenceAndCorruption(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	store := state.NewMemory()
	defaults := ChatPolicy{
		SchemaVersion: PolicySchemaVersion,
		Enabled:       false,
		HistoryMode:   HistoryModeSession,
		HistoryLimit:  20,
		RateWindow:    "1m0s",
	}
	policies, err := NewPolicyStore(store, defaults, PolicyStoreConfig{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("NewPolicyStore: %v", err)
	}
	ctx := context.Background()
	if _, found, err := policies.Get(ctx, "g"); err != nil || found {
		t.Fatalf("Get missing = (%v, %v)", found, err)
	}
	updated, err := policies.Update(ctx, "g", func(policy *ChatPolicy) error {
		policy.Enabled = true
		policy.HistoryMode = HistoryModeHybrid
		policy.HistoryLimit = 7
		policy.Model = "model-a"
		policy.BudgetTokens = 500
		policy.BudgetCost = 0.25
		policy.RateLimit = 4
		policy.RateWindow = "30s"
		policy.UpdatedBy = "admin"
		return nil
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if !updated.Enabled || updated.HistoryMode != HistoryModeHybrid || updated.HistoryLimit != 7 ||
		updated.Model != "model-a" || updated.BudgetTokens != 500 || updated.BudgetCost != 0.25 ||
		updated.RateLimit != 4 || updated.RateWindow != "30s" || updated.SchemaVersion != PolicySchemaVersion {
		t.Fatalf("updated policy = %+v", updated)
	}
	// 持久化 JSON 使用 schema_version/chat_id，可被新 Store 实例读取（模拟重启）。
	reloaded, err := NewPolicyStore(store, defaults, PolicyStoreConfig{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	got, found, err := reloaded.Get(ctx, "g")
	if err != nil || !found || got.Model != "model-a" || got.BudgetTokens != 500 || got.UpdatedBy != "admin" {
		t.Fatalf("reloaded policy = (%+v, %v, %v)", got, found, err)
	}
	// 校验失败不覆盖已持久化策略。
	badCases := []struct {
		name   string
		mutate func(*ChatPolicy)
	}{
		{"invalid mode", func(p *ChatPolicy) { p.HistoryMode = "bogus" }},
		{"negative limit", func(p *ChatPolicy) { p.HistoryLimit = -1 }},
		{"limit high", func(p *ChatPolicy) { p.HistoryLimit = maxHistoryLimit + 1 }},
		{"negative tokens", func(p *ChatPolicy) { p.BudgetTokens = -5 }},
		{"nan cost", func(p *ChatPolicy) { p.BudgetCost = math.NaN() }},
		{"negative rate", func(p *ChatPolicy) { p.RateLimit = -1 }},
		{"bad window", func(p *ChatPolicy) { p.RateWindow = "0s" }},
		{"long model", func(p *ChatPolicy) { p.Model = strings.Repeat("x", maxSessionModelNameRunes+1) }},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := policies.Update(ctx, "g", func(policy *ChatPolicy) error {
				tc.mutate(policy)
				return nil
			})
			if !errors.Is(err, ErrInvalidPolicy) {
				t.Fatalf("Update err = %v, want ErrInvalidPolicy", err)
			}
			current, _, _ := policies.Get(ctx, "g")
			if current.Model != "model-a" || current.HistoryLimit != 7 {
				t.Fatalf("invalid update corrupted persisted policy: %+v", current)
			}
		})
	}
	// 损坏策略记录报 ErrPolicyCorrupt，不破坏其他 chat；Update fail closed 保留原字节（#649）。
	if err := store.Put(ctx, PolicyNamespace, "chat:bad", []byte("{bad")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := policies.Get(ctx, "bad"); !errors.Is(err, ErrPolicyCorrupt) {
		t.Fatalf("Get corrupt err = %v, want ErrPolicyCorrupt", err)
	}
	if _, found, err := policies.Get(ctx, "g"); err != nil || !found {
		t.Fatalf("other chat policy affected: found=%v err=%v", found, err)
	}
	if _, err := policies.Update(ctx, "bad", func(p *ChatPolicy) error { p.Enabled = true; return nil }); !errors.Is(err, ErrPolicyCorrupt) {
		t.Fatalf("Update over corrupt err = %v, want ErrPolicyCorrupt", err)
	}
	if raw, err := store.Get(ctx, PolicyNamespace, "chat:bad"); err != nil || string(raw) != "{bad" {
		t.Fatalf("corrupt policy overwritten = (%q, %v), want preserved", raw, err)
	}
	if _, err := policies.Reset(ctx, "g"); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if _, found, _ := policies.Get(ctx, "g"); found {
		t.Fatal("policy still present after Reset")
	}
}

func TestBudgetAtomicConcurrentReservationNoOverspendOrOverallow(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	store := state.NewMemory()
	budgets, err := NewBudgetStore(store, BudgetStoreConfig{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	policy := ChatPolicy{
		SchemaVersion: PolicySchemaVersion,
		Enabled:       true,
		HistoryMode:   HistoryModeSession,
		BudgetTokens:  100,
		RateWindow:    "1m0s",
	}
	const workers = 20
	var wg sync.WaitGroup
	var mu sync.Mutex
	var reservations []*BudgetReservation
	denied := 0
	otherErrs := []error{}
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res, err := budgets.Reserve(ctx, "race-chat", "res-"+string(rune('A'+i)), policy, 10, 20, 0, now, time.Minute)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				reservations = append(reservations, res)
			case errors.Is(err, ErrBudgetExceeded):
				denied++
			default:
				otherErrs = append(otherErrs, err)
			}
		}(i)
	}
	wg.Wait()
	if len(otherErrs) != 0 {
		t.Fatalf("unexpected reserve errors under contention: %v", otherErrs)
	}
	if len(reservations) != 3 || denied != workers-3 {
		t.Fatalf("reservations=%d denied=%d, want 3/%d (reserve=10 prompt+20 completion each, budget=100)", len(reservations), denied, workers-3)
	}
	snap, err := budgets.Snapshot(ctx, "race-chat")
	if err != nil {
		t.Fatal(err)
	}
	if snap.TokensUsed > policy.BudgetTokens {
		t.Fatalf("overspend: used=%d budget=%d", snap.TokensUsed, policy.BudgetTokens)
	}
	if snap.PendingCount != 3 {
		t.Fatalf("pending=%d want 3", snap.PendingCount)
	}
	// 结算实际用量 10（小于预留 30），多余部分退回；重复结算幂等。
	for _, res := range reservations {
		settled, err := res.Settle(ctx, 10, 0)
		if err != nil || settled.Overrun || settled.Snapshot.TokensUsed > policy.BudgetTokens {
			t.Fatalf("Settle = (%+v, %v)", settled, err)
		}
		before := settled.Snapshot.TokensUsed
		again, err := res.Settle(ctx, 999, 0)
		if err != nil || again.Snapshot.TokensUsed != before {
			t.Fatalf("idempotent settle = (%+v, %v), want used %d", again, err, before)
		}
	}
	snap, _ = budgets.Snapshot(ctx, "race-chat")
	if snap.TokensUsed != 30 || snap.PendingCount != 0 {
		t.Fatalf("after settle snapshot = %+v, want used=30 pending=0", snap)
	}
	// 预算剩余 70：请求 prompt=10 + max=80 会被裁剪补全上限到 60（总预留 70），不得超预算。
	capped, err := budgets.Reserve(ctx, "race-chat", "capped", policy, 10, 80, 0, now, time.Minute)
	if err != nil {
		t.Fatalf("reserve with capped completion err = %v", err)
	}
	if capped.MaxTokens != 60 || capped.TokensReserved != 70 {
		t.Fatalf("capped reservation = maxTokens:%d reserved:%d, want 60/70", capped.MaxTokens, capped.TokensReserved)
	}
	snap, _ = budgets.Snapshot(ctx, "race-chat")
	if snap.TokensUsed > policy.BudgetTokens {
		t.Fatalf("capped reservation overspent: used=%d budget=%d", snap.TokensUsed, policy.BudgetTokens)
	}
	// 预算耗尽后下一次请求明确拒绝。
	if _, err := budgets.Reserve(ctx, "race-chat", "no-budget", policy, 1, 1, 0, now, time.Minute); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("reserve beyond exhausted budget err = %v, want ErrBudgetExceeded", err)
	}
	if _, err := capped.Release(ctx); err != nil {
		t.Fatalf("release capped: %v", err)
	}
}

func TestBudgetRateLimitWindowCostAndExpiredReservationRecovery(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	budgets, err := NewBudgetStore(state.NewMemory(), BudgetStoreConfig{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	ratePolicy := ChatPolicy{SchemaVersion: 1, RateLimit: 2, RateWindow: "1m", HistoryMode: HistoryModeSession}
	for i := range 2 {
		if _, err := budgets.Reserve(ctx, "rate-chat", "r"+string(rune('0'+i)), ratePolicy, 1, 10, 0, now, time.Minute); err != nil {
			t.Fatalf("Reserve %d: %v", i, err)
		}
	}
	_, err = budgets.Reserve(ctx, "rate-chat", "r2", ratePolicy, 1, 10, 0, now, time.Minute)
	var rateErr *RateLimitError
	if !errors.As(err, &rateErr) || rateErr.Limit != 2 || rateErr.RetryAfter != time.Minute {
		t.Fatalf("rate limit err = %#v, want RateLimitError limit=2 retry=1m", err)
	}
	// 其他 chat 不受速率窗口影响。
	if _, err := budgets.Reserve(ctx, "rate-other", "r-other", ratePolicy, 1, 10, 0, now, time.Minute); err != nil {
		t.Fatalf("other chat rate limited: %v", err)
	}
	now = now.Add(time.Minute)
	if _, err := budgets.Reserve(ctx, "rate-chat", "r-new", ratePolicy, 1, 10, 0, now, time.Minute); err != nil {
		t.Fatalf("Reserve after window reset: %v", err)
	}
	snap, _ := budgets.Snapshot(ctx, "rate-chat")
	if snap.WindowCount != 1 {
		t.Fatalf("window count after reset = %d, want 1", snap.WindowCount)
	}

	// 费用预算：cost_per_1k=1.0，budget_cost=0.05（即 50 token 额度）；预留 5+20=25 token=0.025。
	now = now.Add(time.Hour)
	costPolicy := ChatPolicy{SchemaVersion: 1, HistoryMode: HistoryModeSession, BudgetCost: 0.05, RateWindow: "1m"}
	r1, err := budgets.Reserve(ctx, "cost-chat", "c1", costPolicy, 5, 20, 1.0, now, time.Minute)
	if err != nil {
		t.Fatalf("cost Reserve 1: %v", err)
	}
	r2, err := budgets.Reserve(ctx, "cost-chat", "c2", costPolicy, 5, 20, 1.0, now, time.Minute)
	if err != nil {
		t.Fatalf("cost Reserve 2: %v", err)
	}
	if _, err := budgets.Reserve(ctx, "cost-chat", "c3", costPolicy, 5, 20, 1.0, now, time.Minute); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("cost Reserve 3 err = %v, want ErrBudgetExceeded", err)
	}
	settled1, err := r1.Settle(ctx, 10, 0.01)
	if err != nil || settled1.Snapshot.CostUsed > costPolicy.BudgetCost {
		t.Fatalf("cost settle 1 = (%+v, %v)", settled1, err)
	}
	settled2, err := r2.Settle(ctx, 10, 0.01)
	if err != nil || settled2.Snapshot.CostUsed > costPolicy.BudgetCost+1e-9 {
		t.Fatalf("cost settle 2 = (%+v, %v)", settled2, err)
	}
	if settled2.Snapshot.CostUsed > 0.05+1e-9 || settled2.Snapshot.CostUsed < 0.019 {
		t.Fatalf("cost used = %v, want ~0.02 within budget", settled2.Snapshot.CostUsed)
	}

	// 过期未结算预留自动释放；旧预留的迟到结算仍按实际用量补记，不重复退款。
	now = now.Add(time.Hour)
	budgetPolicy := ChatPolicy{SchemaVersion: 1, HistoryMode: HistoryModeSession, BudgetTokens: 100, RateWindow: "1m"}
	stale, err := budgets.Reserve(ctx, "expire-chat", "stale", budgetPolicy, 10, 30, 0, now, time.Minute)
	if err != nil {
		t.Fatalf("stale reserve: %v", err)
	}
	now = now.Add(2 * time.Minute)
	fresh, err := budgets.Reserve(ctx, "expire-chat", "fresh", budgetPolicy, 10, 30, 0, now, time.Minute)
	if err != nil {
		t.Fatalf("fresh reserve after stale expiry: %v", err)
	}
	snap, _ = budgets.Snapshot(ctx, "expire-chat")
	if snap.PendingCount != 1 || snap.TokensUsed != fresh.TokensReserved || snap.TokensUsed > budgetPolicy.BudgetTokens {
		t.Fatalf("after stale expiry snapshot = %+v (fresh=%d)", snap, fresh.TokensReserved)
	}
	staleSettled, err := stale.Settle(ctx, 5, 0)
	if err != nil {
		t.Fatalf("stale settle after expiry: %v", err)
	}
	if !staleSettled.Recovered || staleSettled.ChargedTokens != 5 {
		t.Fatalf("stale settlement = %+v, want recovered charged 5", staleSettled)
	}
	snap2, _ := budgets.Snapshot(ctx, "expire-chat")
	if snap2.TokensUsed != snap.TokensUsed+5 || snap2.PendingCount != 1 {
		t.Fatalf("stale settle usage = %+v, want used %d pending 1", snap2, snap.TokensUsed+5)
	}
	if again, err := stale.Settle(ctx, 10, 0); err != nil || again.ChargedTokens != 5 {
		t.Fatalf("idempotent stale settle = (%+v, %v)", again, err)
	}
	snap2b, _ := budgets.Snapshot(ctx, "expire-chat")
	if snap2b.TokensUsed != snap2.TokensUsed {
		t.Fatalf("stale settle repeated changed usage: %d -> %d", snap2.TokensUsed, snap2b.TokensUsed)
	}
	if _, err := fresh.Release(ctx); err != nil {
		t.Fatalf("fresh release: %v", err)
	}
	snap3, _ := budgets.Snapshot(ctx, "expire-chat")
	if snap3.TokensUsed != 5 || snap3.PendingCount != 0 {
		t.Fatalf("after release = %+v, want used 5 pending 0", snap3)
	}

	// 损坏预算记录返回 typed error，不阻断其他 chat；Reset 恢复。
	if err := budgets.store.Put(ctx, BudgetNamespace, "chat:bad:state", []byte("{bad")); err != nil {
		t.Fatal(err)
	}
	if _, err := budgets.Reserve(ctx, "bad", "r", budgetPolicy, 1, 1, 0, now, time.Minute); !errors.Is(err, ErrBudgetCorrupt) {
		t.Fatalf("corrupt reserve err = %v, want ErrBudgetCorrupt", err)
	}
	if _, err := budgets.Reserve(ctx, "expire-chat", "ok", budgetPolicy, 1, 1, 0, now, time.Minute); err != nil {
		t.Fatalf("other chat affected by corrupt budget: %v", err)
	}
	if _, err := budgets.Reset(ctx, "bad"); err != nil {
		t.Fatalf("Reset corrupt budget: %v", err)
	}
}

func TestConfigSessionDefaultsValidationAndSchema(t *testing.T) {
	cfg, err := loadConfig(map[string]any{"provider": "echo"})
	if err != nil {
		t.Fatalf("loadConfig default: %v", err)
	}
	if cfg.session.enabled || cfg.session.historyMode != HistoryModeSession || cfg.session.historyLimit != defaultSessionHistoryLimit ||
		cfg.session.maxMessages != defaultSessionMaxMessages || cfg.session.retentionDays != defaultSessionRetentionDays ||
		cfg.session.cleanupInterval != defaultSessionCleanupInterval || cfg.session.maxChats != defaultSessionMaxChats ||
		cfg.session.rateWindow != defaultSessionRateWindow || len(cfg.session.allowedModels) != 0 {
		t.Fatalf("default session config = %+v", cfg.session)
	}
	full, err := loadConfig(map[string]any{
		"provider": "echo",
		"session": map[string]any{
			"enabled":               true,
			"history_mode":          "hybrid",
			"history_limit":         12,
			"max_messages":          30,
			"retention_days":        7,
			"cleanup_interval":      "30m",
			"max_chats":             50,
			"allowed_models":        []any{"m1", "m1", "m2"},
			"cost_per_1k_tokens":    0.02,
			"default_budget_tokens": 1000,
			"default_budget_cost":   0.5,
			"default_rate_limit":    5,
			"rate_window":           "2m",
		},
	})
	if err != nil {
		t.Fatalf("loadConfig full session: %v", err)
	}
	if !full.session.enabled || full.session.historyMode != HistoryModeHybrid || full.session.historyLimit != 12 ||
		full.session.maxMessages != 30 || full.session.retentionDays != 7 || full.session.cleanupInterval != 30*time.Minute ||
		full.session.maxChats != 50 || len(full.session.allowedModels) != 2 || full.session.allowedModels[0] != "m1" ||
		full.session.costPer1KTokens != 0.02 || full.session.defaultBudgetToken != 1000 || full.session.defaultBudgetCost != 0.5 ||
		full.session.defaultRateLimit != 5 || full.session.rateWindow != 2*time.Minute {
		t.Fatalf("full session config = %+v", full.session)
	}
	schema := New().ConfigSchema
	if _, err := plugin.ValidateConfig(schema, map[string]any{
		"provider": "echo",
		"session":  map[string]any{"enabled": true, "history_limit": 5},
	}); err != nil {
		t.Fatalf("schema rejected valid session config: %v", err)
	}

	invalid := []struct {
		name  string
		value any
		want  string
	}{
		{"type", "nope", "session must be a map"},
		{"unknown", map[string]any{"nope": 1}, "unknown key"},
		{"enabled type", map[string]any{"enabled": "yes"}, "enabled must be a bool"},
		{"mode", map[string]any{"history_mode": "bogus"}, "history_mode"},
		{"history low", map[string]any{"history_limit": -1}, "history_limit"},
		{"history high", map[string]any{"history_limit": maxHistoryLimit + 1}, "history_limit"},
		{"messages low", map[string]any{"max_messages": 0}, "max_messages"},
		{"messages high", map[string]any{"max_messages": maxSessionMaxMessages + 1}, "max_messages"},
		{"retention low", map[string]any{"retention_days": -1}, "retention_days"},
		{"retention high", map[string]any{"retention_days": maxSessionRetentionDays + 1}, "retention_days"},
		{"cleanup negative", map[string]any{"cleanup_interval": "-1s"}, "cleanup_interval"},
		{"cleanup high", map[string]any{"cleanup_interval": "48h"}, "cleanup_interval"},
		{"chats low", map[string]any{"max_chats": 0}, "max_chats"},
		{"chats high", map[string]any{"max_chats": maxSessionMaxChats + 1}, "max_chats"},
		{"models type", map[string]any{"allowed_models": "m"}, "allowed_models"},
		{"models element", map[string]any{"allowed_models": []any{1}}, "allowed_models"},
		{"models blank", map[string]any{"allowed_models": []any{" "}}, "empty"},
		{"models long", map[string]any{"allowed_models": []any{strings.Repeat("m", 129)}}, "exceeds"},
		{"cost negative", map[string]any{"cost_per_1k_tokens": -0.1}, "cost_per_1k_tokens"},
		{"cost nan", map[string]any{"cost_per_1k_tokens": math.NaN()}, "cost_per_1k_tokens"},
		{"budget tokens negative", map[string]any{"default_budget_tokens": -1}, "default_budget_tokens"},
		{"budget cost negative", map[string]any{"default_budget_cost": -1.0}, "default_budget_cost"},
		{"budget cost requires rate", map[string]any{"default_budget_cost": 1.0, "cost_per_1k_tokens": 0.0}, "cost_per_1k_tokens"},
		{"rate negative", map[string]any{"default_rate_limit": -1}, "default_rate_limit"},
		{"window zero", map[string]any{"rate_window": "0s"}, "rate_window"},
		{"window high", map[string]any{"rate_window": "48h"}, "rate_window"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadConfig(map[string]any{"provider": "echo", "session": tc.value})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("loadConfig error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestHistoryFilterCoversSecretsCommandsPII(t *testing.T) {
	filter := newHistoryFilter()
	unsafe := []string{
		"/link redeem ABCDEFG",
		"please run /perm grant u admin",
		"我的密码是 hunter2",
		"api_key=sk-live-1234567890",
		"关联码 ABCD234567",
		"my password is 123",
		"user@example.com",
		"call 13800138000",
		"身份证 110101199001011234",
		"card 6222021234567890123",
		"code: 123456",
		"",
		"   ",
	}
	for _, text := range unsafe {
		if !filter.unsafe(text) {
			t.Errorf("unsafe(%q) = false, want true", text)
		}
	}
	for _, text := range []string{"hello", "今天天气不错", "echo: result", "version 2.9.0"} {
		if filter.unsafe(text) {
			t.Errorf("unsafe(%q) = true, want false", text)
		}
	}
}

// 确保编码往返使用 jsonx 且字段稳定。
func TestPolicyJSONRoundTripViaJSONX(t *testing.T) {
	policy := ChatPolicy{SchemaVersion: 1, ChatID: "g", Enabled: true, HistoryMode: HistoryModeSession, HistoryLimit: 5, RateWindow: "1m"}
	raw, err := jsonx.Marshal(policy)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var decoded ChatPolicy
	if err := jsonx.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if decoded.ChatID != "g" || !decoded.Enabled || decoded.HistoryLimit != 5 {
		t.Fatalf("roundtrip = %+v", decoded)
	}
}
