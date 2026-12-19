package ai

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/messagelog"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// #530 安全回归：legacy history_chats 与 policy history_mode=messagelog|hybrid
// 读取的存储消息必须和会话历史一样，先经配置秘密脱敏再进入模型请求/日志/审计。
const (
	legacyRedactionAPISecret = "custom-provider-cred-987654321"
	legacyRedactionMCPSecret = "custom-mcp-header-987654321"
)

type auditRecorder530 struct {
	mu      sync.Mutex
	records []plugin.AuditRecord
}

func (a *auditRecorder530) record(rec plugin.AuditRecord) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.records = append(a.records, rec)
}

func (a *auditRecorder530) text(t *testing.T) string {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	var b strings.Builder
	for _, rec := range a.records {
		raw, err := jsonx.Marshal(rec)
		if err != nil {
			t.Fatalf("marshal audit record: %v", err)
		}
		b.Write(raw)
		b.WriteByte('\n')
	}
	return b.String()
}

func historyEntriesFromRequest530(t *testing.T, req coreai.Request) []historyPromptEntry {
	t.Helper()
	var entries []historyPromptEntry
	for _, msg := range req.Messages {
		if msg.Role != coreai.RoleSystem || !strings.HasPrefix(msg.Content, historyContextHeader) {
			continue
		}
		body := strings.TrimPrefix(msg.Content, historyContextHeader)
		for line := range strings.SplitSeq(body, "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			var entry historyPromptEntry
			if err := jsonx.Unmarshal([]byte(line), &entry); err != nil {
				t.Fatalf("decode history line %q: %v", line, err)
			}
			entries = append(entries, entry)
		}
	}
	return entries
}

func historyEntryByEvent530(entries []historyPromptEntry, eventID string) (historyPromptEntry, bool) {
	for _, entry := range entries {
		if entry.EventID == eventID {
			return entry, true
		}
	}
	return historyPromptEntry{}, false
}

func decodeRenderedHistory530(t *testing.T, lines []renderedHistory) []historyPromptEntry {
	t.Helper()
	out := make([]historyPromptEntry, 0, len(lines))
	for _, line := range lines {
		var entry historyPromptEntry
		if err := jsonx.Unmarshal([]byte(line.line), &entry); err != nil {
			t.Fatalf("decode rendered history %q: %v", line.line, err)
		}
		out = append(out, entry)
	}
	return out
}

func assertNoSecret530(t *testing.T, label, text string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if strings.Contains(text, secret) {
			t.Fatalf("%s leaked configured secret %q: %s", label, secret, text)
		}
	}
}

func TestAILegacyHistoryRedactsConfiguredSecrets530(t *testing.T) {
	t.Run("legacy history_chats opt-in redacts api key sentinel", func(t *testing.T) {
		secret := legacyRedactionAPISecret
		eng, _, em, p, logs := startAISecurityHost(t, map[string]any{
			"provider":      "echo",
			"stream":        false,
			"api_key":       secret,
			"history_limit": 10,
			"history_chats": []any{"g"},
		}, nil)
		processEvent(t, eng, em, aiEvent("h-secret-530", "g", "u2", "normal prefix "+secret+" suffix"))
		processEvent(t, eng, em, aiEvent("h-safe-530", "g", "u2", "plain prior message"))
		grantPermission(t, eng, em, "u", permissionUse)
		rec := &recordingProvider{inner: coreai.NewEchoProvider()}
		p.provider = rec
		audits := &auditRecorder530{}
		p.audit = audits.record

		processEvent(t, eng, em, aiEvent("ask-legacy-530", "g", "u", "/ai summarize"))

		req, ok := rec.last()
		if !ok {
			t.Fatal("provider not called")
		}
		joined := joinRequestMessages(req.Messages)
		assertNoSecret530(t, "provider request", joined, secret)
		assertNoSecret530(t, "reply", em.text(), secret)
		assertNoSecret530(t, "logs", logs.String(), secret)
		assertNoSecret530(t, "audit", audits.text(t), secret)

		if !strings.Contains(em.text(), "echo: summarize") {
			t.Fatalf("reply = %q", em.text())
		}
		entries := historyEntriesFromRequest530(t, req)
		secretEntry, ok := historyEntryByEvent530(entries, "h-secret-530")
		if !ok {
			t.Fatalf("history missing secret sentinel entry: %+v", entries)
		}
		if secretEntry.Content != "normal prefix [REDACTED] suffix" {
			t.Fatalf("legacy history content = %q, want redacted sentinel", secretEntry.Content)
		}
		if secretEntry.ChatID != "g" || secretEntry.SenderID != "u2" || secretEntry.Kind != "group_message" || secretEntry.Time == "" {
			t.Fatalf("legacy history metadata changed: %+v", secretEntry)
		}
		safeEntry, ok := historyEntryByEvent530(entries, "h-safe-530")
		if !ok || safeEntry.Content != "plain prior message" {
			t.Fatalf("safe legacy history = (%+v, %v), want unchanged normal text", safeEntry, ok)
		}
		if _, ok := historyEntryByEvent530(entries, "ask-legacy-530"); ok {
			t.Fatalf("current event included in legacy history: %+v", entries)
		}
	})

	t.Run("legacy history_chats opt-in redacts custom MCP header value", func(t *testing.T) {
		secret := legacyRedactionMCPSecret
		server := httptest.NewServer(newFakeBuiltinMCPServer())
		t.Cleanup(server.Close)
		eng, _, em, p, logs := startAISecurityHost(t, map[string]any{
			"provider":      "echo",
			"stream":        false,
			"history_limit": 10,
			"history_chats": []any{"g"},
			"mcp": map[string]any{"servers": []any{map[string]any{
				"name":    "srv",
				"url":     server.URL,
				"timeout": "2s",
				"headers": map[string]any{"X-Custom-Auth": secret},
			}}},
		}, nil)
		processEvent(t, eng, em, aiEvent("h-mcp-530", "g", "u2", "mcp prior "+secret+" tail"))
		grantPermission(t, eng, em, "u", permissionUse)
		rec := &recordingProvider{inner: coreai.NewEchoProvider()}
		p.provider = rec
		audits := &auditRecorder530{}
		p.audit = audits.record

		processEvent(t, eng, em, aiEvent("ask-mcp-530", "g", "u", "/ai summarize"))

		req, ok := rec.last()
		if !ok {
			t.Fatal("provider not called")
		}
		joined := joinRequestMessages(req.Messages)
		assertNoSecret530(t, "provider request", joined, secret)
		assertNoSecret530(t, "reply", em.text(), secret)
		assertNoSecret530(t, "logs", logs.String(), secret)
		assertNoSecret530(t, "audit", audits.text(t), secret)
		entry, ok := historyEntryByEvent530(historyEntriesFromRequest530(t, req), "h-mcp-530")
		if !ok || entry.Content != "mcp prior [REDACTED] tail" {
			t.Fatalf("legacy history MCP sentinel entry = (%+v, %v), want redacted", entry, ok)
		}
	})

	t.Run("history read error logs redacted secret without history injection", func(t *testing.T) {
		secret := legacyRedactionAPISecret
		eng, _, em, p, logs := startAISecurityHost(t, map[string]any{
			"provider":      "echo",
			"stream":        false,
			"api_key":       secret,
			"history_limit": 5,
			"history_chats": []any{"g"},
		}, nil)
		p.history = &recordingHistoryFake{err: errors.New("history backend failed for " + secret)}
		p.resolveHistory = nil
		rec := &recordingProvider{inner: coreai.NewEchoProvider()}
		p.provider = rec
		audits := &auditRecorder530{}
		p.audit = audits.record
		grantPermission(t, eng, em, "u", permissionUse)

		processEvent(t, eng, em, aiEvent("ask-error-530", "g", "u", "/ai hello"))

		req, ok := rec.last()
		if !ok {
			t.Fatal("provider not called after history error")
		}
		if len(req.Messages) != 1 || req.Messages[0].Role != coreai.RoleUser {
			t.Fatalf("messages after history error = %+v, want no history", req.Messages)
		}
		assertNoSecret530(t, "provider request", joinRequestMessages(req.Messages), secret)
		assertNoSecret530(t, "reply", em.text(), secret)
		assertNoSecret530(t, "logs", logs.String(), secret)
		assertNoSecret530(t, "audit", audits.text(t), secret)
		if !strings.Contains(logs.String(), "load message history failed") || !strings.Contains(logs.String(), "[REDACTED]") {
			t.Fatalf("history error log not redacted: %s", logs.String())
		}
	})
}

func TestAIPolicyMessagelogAndHybridHistoryRedactsConfiguredSecrets530(t *testing.T) {
	t.Run("stored policy history_mode=messagelog redacts legacy history", func(t *testing.T) {
		secret := legacyRedactionAPISecret
		eng, _, em, p, logs := startAISecurityHost(t, map[string]any{
			"provider": "echo",
			"stream":   false,
			"api_key":  secret,
			"session":  map[string]any{"enabled": false},
		}, nil)
		audits := &auditRecorder530{}
		p.audit = audits.record
		processEvent(t, eng, em, aiEvent("policy-enable-530", "g", "admin", "/ai policy enable"))
		processEvent(t, eng, em, aiEvent("policy-mode-530", "g", "admin", "/ai policy history messagelog 10"))
		policy, found, err := p.Policies().Get(context.Background(), "g")
		if err != nil || !found || policy.HistoryMode != HistoryModeMessagelog || policy.HistoryLimit != 10 {
			t.Fatalf("stored policy = (%+v, found=%v, err=%v), want messagelog limit 10", policy, found, err)
		}
		grantPermission(t, eng, em, "u", permissionUse)
		processEvent(t, eng, em, aiEvent("ml-secret-530", "g", "u2", "policy prefix "+secret+" suffix"))
		processEvent(t, eng, em, aiEvent("ml-safe-530", "g", "u2", "policy safe message"))
		rec := &recordingProvider{inner: coreai.NewEchoProvider()}
		p.provider = rec

		processEvent(t, eng, em, aiEvent("ask-policy-ml-530", "g", "u", "/ai summarize policy"))

		req, ok := rec.last()
		if !ok {
			t.Fatal("provider not called")
		}
		joined := joinRequestMessages(req.Messages)
		assertNoSecret530(t, "provider request", joined, secret)
		assertNoSecret530(t, "reply", em.text(), secret)
		assertNoSecret530(t, "logs", logs.String(), secret)
		assertNoSecret530(t, "audit", audits.text(t), secret)
		entries := historyEntriesFromRequest530(t, req)
		secretEntry, ok := historyEntryByEvent530(entries, "ml-secret-530")
		if !ok {
			t.Fatalf("messagelog history missing secret entry: %+v", entries)
		}
		if secretEntry.Content != "policy prefix [REDACTED] suffix" {
			t.Fatalf("messagelog history content = %q, want redacted sentinel", secretEntry.Content)
		}
		safeEntry, ok := historyEntryByEvent530(entries, "ml-safe-530")
		if !ok || safeEntry.Content != "policy safe message" {
			t.Fatalf("safe messagelog history = (%+v, %v)", safeEntry, ok)
		}
	})

	t.Run("stored policy history_mode=hybrid redacts legacy and keeps session entries", func(t *testing.T) {
		secret := legacyRedactionAPISecret
		eng, _, em, p, logs := startAISecurityHost(t, map[string]any{
			"provider": "echo",
			"stream":   false,
			"api_key":  secret,
			"session":  map[string]any{"enabled": false},
		}, nil)
		audits := &auditRecorder530{}
		p.audit = audits.record
		processEvent(t, eng, em, aiEvent("policy-enable-hybrid-530", "g", "admin", "/ai policy enable"))
		processEvent(t, eng, em, aiEvent("policy-mode-hybrid-530", "g", "admin", "/ai policy history hybrid 10"))
		policy, found, err := p.Policies().Get(context.Background(), "g")
		if err != nil || !found || policy.HistoryMode != HistoryModeHybrid || policy.HistoryLimit != 10 {
			t.Fatalf("stored policy = (%+v, found=%v, err=%v), want hybrid limit 10", policy, found, err)
		}
		grantPermission(t, eng, em, "u", permissionUse)
		processEvent(t, eng, em, aiEvent("hybrid-secret-530", "g", "u2", "hybrid legacy "+secret+" tail"))
		processEvent(t, eng, em, aiEvent("hybrid-safe-530", "g", "u2", "hybrid safe legacy"))

		p.provider = &usageProvider{reply: "assistant prior reply 530"}
		processEvent(t, eng, em, aiEvent("hybrid-turn-530", "g", "u", "/ai prior hybrid prompt 530"))
		em.reset()
		final := &scriptedProvider{responses: []coreai.Response{{
			Message: coreai.Message{Role: coreai.RoleAssistant, Content: "hybrid final reply 530"},
		}}}
		p.provider = final

		processEvent(t, eng, em, aiEvent("hybrid-final-530", "g", "u", "/ai final hybrid ask 530"))

		req, ok := final.lastRequest()
		if !ok {
			t.Fatal("provider not called for hybrid final request")
		}
		if !strings.Contains(em.text(), "hybrid final reply 530") {
			t.Fatalf("reply = %q", em.text())
		}
		joined := joinRequestMessages(req.Messages)
		assertNoSecret530(t, "provider request", joined, secret)
		assertNoSecret530(t, "reply", em.text(), secret)
		assertNoSecret530(t, "logs", logs.String(), secret)
		assertNoSecret530(t, "audit", audits.text(t), secret)
		entries := historyEntriesFromRequest530(t, req)
		secretEntry, ok := historyEntryByEvent530(entries, "hybrid-secret-530")
		if !ok {
			t.Fatalf("hybrid history missing legacy secret entry: %+v", entries)
		}
		if secretEntry.Content != "hybrid legacy [REDACTED] tail" {
			t.Fatalf("hybrid legacy content = %q, want redacted sentinel", secretEntry.Content)
		}
		safeEntry, ok := historyEntryByEvent530(entries, "hybrid-safe-530")
		if !ok || safeEntry.Content != "hybrid safe legacy" {
			t.Fatalf("hybrid safe legacy entry = (%+v, %v)", safeEntry, ok)
		}
		if strings.Count(joined, "hybrid safe legacy") != 1 {
			t.Fatalf("hybrid history duplicated legacy safe entry: %s", joined)
		}
		for _, want := range []string{"prior hybrid prompt 530", "assistant prior reply 530"} {
			if !strings.Contains(joined, want) {
				t.Fatalf("hybrid history missing session entry %q: %s", want, joined)
			}
		}
		if strings.Count(joined, "final hybrid ask 530") != 1 {
			t.Fatalf("current hybrid prompt duplicated or injected into history: %s", joined)
		}
	})

	t.Run("config session history_mode=messagelog redacts without history_chats", func(t *testing.T) {
		secret := legacyRedactionAPISecret
		eng, _, em, p, logs := startAISecurityHost(t, map[string]any{
			"provider": "echo",
			"stream":   false,
			"api_key":  secret,
			"session": map[string]any{
				"enabled":       true,
				"history_mode":  "messagelog",
				"history_limit": 10,
			},
		}, nil)
		processEvent(t, eng, em, aiEvent("cfg-ml-secret-530", "g", "u2", "config prefix "+secret+" suffix"))
		processEvent(t, eng, em, aiEvent("cfg-ml-safe-530", "g", "u2", "config safe message"))
		grantPermission(t, eng, em, "u", permissionUse)
		rec := &recordingProvider{inner: coreai.NewEchoProvider()}
		p.provider = rec
		audits := &auditRecorder530{}
		p.audit = audits.record

		processEvent(t, eng, em, aiEvent("ask-config-ml-530", "g", "u", "/ai summarize config"))

		req, ok := rec.last()
		if !ok {
			t.Fatal("provider not called")
		}
		joined := joinRequestMessages(req.Messages)
		assertNoSecret530(t, "provider request", joined, secret)
		assertNoSecret530(t, "reply", em.text(), secret)
		assertNoSecret530(t, "logs", logs.String(), secret)
		assertNoSecret530(t, "audit", audits.text(t), secret)
		entries := historyEntriesFromRequest530(t, req)
		secretEntry, ok := historyEntryByEvent530(entries, "cfg-ml-secret-530")
		if !ok || secretEntry.Content != "config prefix [REDACTED] suffix" {
			t.Fatalf("config messagelog secret entry = (%+v, %v), want redacted", secretEntry, ok)
		}
		safeEntry, ok := historyEntryByEvent530(entries, "cfg-ml-safe-530")
		if !ok || safeEntry.Content != "config safe message" {
			t.Fatalf("config safe messagelog entry = (%+v, %v)", safeEntry, ok)
		}
	})
}

type ctxCheckingHistoryFake530 struct {
	entries []messagelog.HistoryEntry
}

func (f *ctxCheckingHistoryFake530) RecentHistory(ctx context.Context, _ string, _ int) ([]messagelog.HistoryEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return append([]messagelog.HistoryEntry(nil), f.entries...), nil
}

func TestAILegacyHistoryRedactionContractAndEdgeCases530(t *testing.T) {
	longSecret := legacyRedactionAPISecret + "-extended"
	cfg, err := loadConfig(map[string]any{
		"provider": "echo",
		"api_key":  legacyRedactionAPISecret,
		"mcp": map[string]any{"servers": []any{map[string]any{
			"name": "srv",
			"url":  "https://mcp.example.invalid/rpc",
			"headers": map[string]any{
				"X-Custom-Auth": legacyRedactionMCPSecret,
				"X-Extended":    longSecret,
			},
		}}},
	})
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	p := &Plugin{redactor: newSecretRedactor(cfg)}

	rawContents := []string{
		"value " + legacyRedactionAPISecret + " and " + legacyRedactionMCPSecret,
		"repeat " + legacyRedactionAPISecret + " " + legacyRedactionAPISecret,
		`{"field":"` + legacyRedactionMCPSecret + `"}`,
		"long " + longSecret + " short " + legacyRedactionAPISecret,
		"already [REDACTED] stays",
		"safe normal message",
		"/link redeem ABCDE23456",
		"password: hunter2",
		"   ",
	}
	wantContents := []string{
		"value [REDACTED] and [REDACTED]",
		"repeat [REDACTED] [REDACTED]",
		`{"field":"[REDACTED]"}`,
		"long [REDACTED] short [REDACTED]",
		"already [REDACTED] stays",
		"safe normal message",
	}

	ts := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	fakeEntries := make([]messagelog.HistoryEntry, 0, len(rawContents))
	sessionEntries := make([]SessionEntry, 0, len(rawContents))
	for i, content := range rawContents {
		fakeEntries = append(fakeEntries, messagelog.HistoryEntry{
			Time: ts.Add(time.Duration(i) * time.Minute), EventID: "legacy-530-" + string(rune('a'+i)), ChatID: "g", UserID: "u2", Kind: "group_message", Text: content,
		})
		sessionEntries = append(sessionEntries, SessionEntry{
			ID: "session-530-" + string(rune('a'+i)), EventID: "session-530-" + string(rune('a'+i)), Role: roleUser, UserID: "u2", Content: content, Time: ts.Add(time.Duration(i) * time.Minute),
		})
	}
	p.history = &ctxCheckingHistoryFake530{entries: fakeEntries}
	p.resolveHistory = nil
	ctx := context.Background()
	c := engine.NewContext(ctx, aiEvent("cur-530", "g", "u", "/ai current"), nil)

	legacyLines := p.legacyHistoryLines(ctx, c, "g", 50, false)
	sessionLines := p.renderSessionHistoryLines("g", sessionEntries, 50)
	legacyParsed := decodeRenderedHistory530(t, legacyLines)
	sessionParsed := decodeRenderedHistory530(t, sessionLines)

	if len(legacyParsed) != len(wantContents) || len(sessionParsed) != len(wantContents) {
		t.Fatalf("parsed lengths legacy=%d session=%d, want %d", len(legacyParsed), len(sessionParsed), len(wantContents))
	}
	for i := range wantContents {
		if legacyParsed[i].Content != wantContents[i] {
			t.Fatalf("legacy content[%d] = %q, want %q", i, legacyParsed[i].Content, wantContents[i])
		}
		if sessionParsed[i].Content != wantContents[i] {
			t.Fatalf("session content[%d] = %q, want %q", i, sessionParsed[i].Content, wantContents[i])
		}
		if legacyParsed[i].Content != sessionParsed[i].Content {
			t.Fatalf("legacy/session content mismatch at %d: %q vs %q", i, legacyParsed[i].Content, sessionParsed[i].Content)
		}
	}
	var allRendered strings.Builder
	for _, line := range legacyLines {
		allRendered.WriteString(line.line)
	}
	for _, line := range sessionLines {
		allRendered.WriteString(line.line)
	}
	assertNoSecret530(t, "rendered history", allRendered.String(),
		legacyRedactionAPISecret, legacyRedactionMCPSecret, longSecret, "ABCDE23456", "hunter2")

	// 空配置秘密不应破坏普通文本；取消的读取上下文不产生历史。
	emptyCfg, err := loadConfig(map[string]any{"provider": "echo"})
	if err != nil {
		t.Fatalf("loadConfig empty: %v", err)
	}
	emptyPlugin := &Plugin{redactor: newSecretRedactor(emptyCfg)}
	if got := emptyPlugin.redact("safe normal message"); got != "safe normal message" {
		t.Fatalf("empty secret redaction = %q", got)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if lines := p.legacyHistoryLines(canceled, c, "g", 50, false); lines != nil {
		t.Fatalf("canceled legacy history = %+v, want nil", lines)
	}

	// 多会话并发读取：各自仅得到本会话内容且统一脱敏，-race 验证无共享状态竞争。
	chatIDs := []string{"chat-a", "chat-b", "chat-c", "chat-d"}
	perChat := make(map[string][]messagelog.HistoryEntry, len(chatIDs))
	for i, chatID := range chatIDs {
		perChat[chatID] = []messagelog.HistoryEntry{{
			Time: ts.Add(time.Duration(i) * time.Minute), EventID: "concurrent-" + chatID, ChatID: chatID, UserID: "u2", Kind: "group_message",
			Text: "normal " + chatID + " " + legacyRedactionAPISecret,
		}}
	}
	p.history = &perChatHistoryFake530{entries: perChat}
	p.resolveHistory = nil
	results := make([][]renderedHistory, len(chatIDs))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, chatID := range chatIDs {
		wg.Add(1)
		go func(i int, chatID string) {
			defer wg.Done()
			<-start
			evCtx := engine.NewContext(context.Background(), aiEvent("cur-"+chatID, chatID, "u", "/ai current"), nil)
			results[i] = p.legacyHistoryLines(context.Background(), evCtx, chatID, 10, false)
		}(i, chatID)
	}
	close(start)
	wg.Wait()
	for i, chatID := range chatIDs {
		parsed := decodeRenderedHistory530(t, results[i])
		if len(parsed) != 1 || parsed[0].Content != "normal "+chatID+" [REDACTED]" {
			t.Fatalf("concurrent chat %s history = %+v, want isolated redacted entry", chatID, parsed)
		}
		for _, other := range chatIDs {
			if other != chatID && strings.Contains(parsed[0].Content, other) {
				t.Fatalf("concurrent chat %s leaked %s history: %+v", chatID, other, parsed)
			}
		}
	}
}

type perChatHistoryFake530 struct {
	entries map[string][]messagelog.HistoryEntry
}

func (f *perChatHistoryFake530) RecentHistory(ctx context.Context, chatID string, _ int) ([]messagelog.HistoryEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return append([]messagelog.HistoryEntry(nil), f.entries[chatID]...), nil
}
