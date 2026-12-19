package ai

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func kbScopeTestEvent(id, chat, user string, role event.GroupRole, text string) event.Event {
	ev := aiEvent(id, chat, user, text)
	ev.Sender.GroupRole = role
	return ev
}

func lastToolAudit(audits []plugin.AuditRecord, tool string) (plugin.AuditRecord, bool) {
	for _, audit := range slices.Backward(audits) {
		if audit.Action == "ai.tool" && audit.Content == tool {
			return audit, true
		}
	}
	return plugin.AuditRecord{}, false
}

// TestAIKBScopeIsolationSearchCitationsAuditAndAdminScope556 覆盖 #556 集成：
// /ai kb query 与 kb_search 工具按事件 chat/user/role/namespace 过滤、隐藏文档
// 不泄漏且与不存在查询一致、citation/审计脱敏与权限、工具拒绝审计、管理员
// scope list/set/delete/migrate 审计与校验、指标暴露。
func TestAIKBScopeIsolationSearchCitationsAuditAndAdminScope556(t *testing.T) {
	const secretSentinel = "sk-KB-AUDIT-556-SENTINEL"
	eng, _, em, p := startAIHost(t, map[string]any{
		"provider": "echo",
		"stream":   false,
		"api_key":  secretSentinel,
		"kb": map[string]any{
			"embedding": map[string]any{"provider": "fake", "model": "scope-test-fake", "dimension": 16},
			"retrieval": map[string]any{"mode": "keyword", "lexical_weight": 0.5, "vector_weight": 0.5},
		},
	}, nil)
	var audits []plugin.AuditRecord
	p.audit = func(record plugin.AuditRecord) { audits = append(audits, record) }

	// 默认 /ai kb add 走默认 public 策略。
	em.reset()
	processEvent(t, eng, em, kbScopeTestEvent("add-default", "chat-g", "admin", event.GroupRoleMember, "/ai kb add DefaultDoc alpha defaultbody"))
	if reply := em.text(); !strings.Contains(reply, "已写入知识库") {
		t.Fatalf("default add reply = %q", reply)
	}
	if addAudit, ok := lastAudit(audits, "add"); !ok || addAudit.Meta["scope"] != "public" || addAudit.Meta["status"] != "ok" {
		t.Fatalf("default add audit = %+v (ok=%v)", addAudit, ok)
	}

	imports := []string{
		`{"id":"public-scoped","title":"PublicScoped","format":"text","content":"zeta publictrace","metadata":{"source":"docs/` + secretSentinel + `.md"},"scope":{"visibility":"public"}}`,
		`{"id":"chat-doc","title":"ChatDoc","format":"text","content":"chatonlyterm chatprivatebody","metadata":{"source":"docs/chat.md"},"scope":{"visibility":"restricted","chats":["chat-a"]}}`,
		`{"id":"user-doc","title":"UserDoc","format":"text","content":"useronlyterm userprivatebody","metadata":{"source":"docs/user.md"},"scope":{"visibility":"restricted","users":["vip"]}}`,
		`{"id":"role-doc","title":"RoleDoc","format":"text","content":"roleonlyterm roleprivatebody","metadata":{"source":"docs/role.md"},"scope":{"visibility":"restricted","roles":["admin"]}}`,
		`{"id":"ns-account","title":"NsAccount","format":"text","content":"zeta nsaccountterm accountbody","metadata":{"source":"docs/account.md"},"scope":{"visibility":"restricted","namespaces":["t/p/a"]}}`,
		`{"id":"ns-other","title":"NsOther","format":"text","content":"zeta nsotherterm otherbody","metadata":{"source":"docs/other.md"},"scope":{"visibility":"restricted","namespaces":["team-ops"]}}`,
	}
	for i, payload := range imports {
		em.reset()
		processEvent(t, eng, em, kbScopeTestEvent(fmt.Sprintf("import-%d", i), "chat-g", "admin", event.GroupRoleMember, "/ai kb import "+payload))
		if reply := em.text(); !strings.Contains(reply, "已导入 1 篇文档") {
			t.Fatalf("import %d reply = %q", i, reply)
		}
	}
	// 畸形/非法 scope 导入被拒绝并审计，不写入文档。
	beforeCount, err := p.kb.Count(context.Background())
	if err != nil {
		t.Fatalf("Count before invalid import: %v", err)
	}
	for i, payload := range []string{
		`{"id":"bad-import","title":"Bad","format":"text","content":"x","scope":{"visibility":"weird"}}`,
		`{"id":"bad-public","title":"Bad","format":"text","content":"x","scope":{"visibility":"public","chats":["chat-a"]}}`,
		`{"id":"bad-unknown","title":"Bad","format":"text","content":"x","scope":{"visibility":"public","unknown":1}}`,
	} {
		em.reset()
		processEvent(t, eng, em, kbScopeTestEvent(fmt.Sprintf("bad-import-%d", i), "chat-g", "admin", event.GroupRoleMember, "/ai kb import "+payload))
		if reply := em.text(); !strings.Contains(reply, "导入知识库失败") || strings.Contains(reply, "bad-import") {
			t.Fatalf("invalid import %d reply = %q", i, reply)
		}
		if a, ok := lastAudit(audits, "import"); !ok || a.Meta["status"] != "error" {
			t.Fatalf("invalid import audit = %+v (ok=%v)", a, ok)
		}
	}
	if afterCount, err := p.kb.Count(context.Background()); err != nil || afterCount != beforeCount {
		t.Fatalf("invalid scope import changed count: %d -> %d (%v)", beforeCount, afterCount, err)
	}

	// 权限授予：admin 已有 admin 权限，仍需 ai.use/ai.tool.kb.search；vip 授予 admin 验证 user ACL。
	grantPermission(t, eng, em, "admin", permissionUse)
	grantPermission(t, eng, em, "admin", kbSearchPermission)
	grantPermission(t, eng, em, "vip", permissionAdmin)
	grantPermission(t, eng, em, "vip", permissionUse)
	grantPermission(t, eng, em, "vip", kbSearchPermission)
	grantPermission(t, eng, em, "tooluser", permissionUse)
	grantPermission(t, eng, em, "unauthuser", permissionUse)

	query := func(eventID, chat, user string, role event.GroupRole, text string) (string, plugin.AuditRecord, bool) {
		t.Helper()
		em.reset()
		processEvent(t, eng, em, kbScopeTestEvent(eventID, chat, user, role, text))
		audit, ok := lastAudit(audits, "query")
		return em.text(), audit, ok
	}

	// chat-b / member：仅 public/legacy/ns-account 可见；chat/user/role/ns-other 隐藏。
	reply, queryAudit, ok := query("query-b-member", "chat-b", "admin", event.GroupRoleMember, "/ai kb query zeta")
	if !ok || queryAudit.Meta["status"] != "ok" {
		t.Fatalf("query audit = %+v (ok=%v)", queryAudit, ok)
	}
	if !strings.Contains(reply, "PublicScoped") || !strings.Contains(reply, "document_id=public-scoped") ||
		!strings.Contains(reply, "scope=public") || !strings.Contains(reply, "source=docs/[REDACTED].md") {
		t.Fatalf("public query reply = %q", reply)
	}
	if !strings.Contains(reply, "NsAccount") || !strings.Contains(reply, "scope=restricted(namespaces=t/p/a)") {
		t.Fatalf("namespace-account query reply = %q", reply)
	}
	for _, forbidden := range []string{"ChatDoc", "UserDoc", "RoleDoc", "NsOther", "chatprivatebody", secretSentinel} {
		if strings.Contains(reply, forbidden) {
			t.Fatalf("chat-b query leaked %q: %q", forbidden, reply)
		}
	}
	if strings.Contains(fmt.Sprintf("%+v", queryAudit), secretSentinel) || strings.Contains(fmt.Sprintf("%+v", queryAudit), "zeta") {
		t.Fatalf("query audit leaked secret/query plaintext: %+v", queryAudit)
	}
	callerMeta, _ := queryAudit.Meta["caller"].(map[string]any)
	if callerMeta["chat_id"] != "chat-b" || callerMeta["user_id"] != "admin" {
		t.Fatalf("query audit caller = %+v", queryAudit.Meta["caller"])
	}
	scopeMeta, _ := queryAudit.Meta["scope"].(map[string]any)
	if scopeMeta["default_visibility"] != "public" {
		t.Fatalf("query audit scope = %+v", scopeMeta)
	}
	queryHash, _ := queryAudit.Meta["query_sha256"].(string)
	if queryHash == "" {
		t.Fatalf("query audit missing query digest: %+v", queryAudit.Meta)
	}
	if queryAudit.Meta["query_runes"] != 4 {
		t.Fatalf("query audit query_runes = %#v, want 4", queryAudit.Meta["query_runes"])
	}
	results, _ := queryAudit.Meta["results"].([]string)
	sortedResults := append([]string(nil), results...)
	slices.Sort(sortedResults)
	if !slices.Equal(sortedResults, []string{"ns-account", "public-scoped"}) {
		t.Fatalf("query audit results = %#v", queryAudit.Meta["results"])
	}
	citations, _ := queryAudit.Meta["citations"].([]map[string]any)
	if len(citations) != 2 {
		t.Fatalf("query audit citations = %#v", queryAudit.Meta["citations"])
	}
	citationByID := map[string]map[string]any{}
	for _, citation := range citations {
		id, _ := citation["document_id"].(string)
		citationByID[id] = citation
	}
	publicCitation := citationByID["public-scoped"]
	if publicCitation == nil || publicCitation["namespace"] != "ai.kb" ||
		publicCitation["source"] != "docs/[REDACTED].md" || publicCitation["scope"] != "public" {
		t.Fatalf("query audit public citation = %#v", publicCitation)
	}
	nsCitation := citationByID["ns-account"]
	if nsCitation == nil || nsCitation["scope"] != "restricted(namespaces=t/p/a)" {
		t.Fatalf("query audit namespace citation = %#v", nsCitation)
	}

	// chat-a / member：额外看到 chat-doc。
	reply, _, _ = query("query-a-member", "chat-a", "admin", event.GroupRoleMember, "/ai kb query chatonlyterm")
	if !strings.Contains(reply, "ChatDoc") || !strings.Contains(reply, "document_id=chat-doc") ||
		!strings.Contains(reply, "scope=restricted(chats=chat-a)") {
		t.Fatalf("chat-a turn reply = %q", reply)
	}
	// chat-b 查询隐藏词与不存在词返回完全一致，不泄漏存在性。
	hiddenReply, hiddenAudit, _ := query("query-hidden", "chat-b", "admin", event.GroupRoleMember, "/ai kb query chatonlyterm")
	absentReply, absentAudit, _ := query("query-absent", "chat-b", "admin", event.GroupRoleMember, "/ai kb query no-such-term-556")
	if strings.TrimSpace(hiddenReply) != "知识库没有匹配结果。" || hiddenReply != absentReply {
		t.Fatalf("hidden reply = %q, absent = %q", hiddenReply, absentReply)
	}
	if strings.Contains(fmt.Sprintf("%+v", hiddenAudit), "chat-doc") || strings.Contains(fmt.Sprintf("%+v", hiddenAudit), "ChatDoc") {
		t.Fatalf("hidden query audit leaked restricted doc: %+v", hiddenAudit)
	}
	for _, rec := range []plugin.AuditRecord{hiddenAudit, absentAudit} {
		results, _ := rec.Meta["results"].([]string)
		if len(results) != 0 {
			t.Fatalf("hidden/absent audit results = %#v", rec.Meta["results"])
		}
	}

	// user ACL：vip 在 chat-b 可见 user-doc；admin 不可见。
	reply, _, _ = query("query-vip", "chat-b", "vip", event.GroupRoleMember, "/ai kb query useronlyterm")
	if !strings.Contains(reply, "UserDoc") || !strings.Contains(reply, "scope=restricted(users=vip)") {
		t.Fatalf("vip query reply = %q", reply)
	}
	reply, _, _ = query("query-admin-user", "chat-b", "admin", event.GroupRoleMember, "/ai kb query useronlyterm")
	if strings.TrimSpace(reply) != "知识库没有匹配结果。" {
		t.Fatalf("non-vip query reply = %q", reply)
	}
	// role ACL：事件 GroupRoleAdmin 可见 role-doc；member 不可见。
	reply, _, _ = query("query-role-admin", "chat-b", "admin", event.GroupRoleAdmin, "/ai kb query roleonlyterm")
	if !strings.Contains(reply, "RoleDoc") || !strings.Contains(reply, "scope=restricted(roles=admin)") {
		t.Fatalf("role admin query reply = %q", reply)
	}
	reply, _, _ = query("query-role-member", "chat-b", "admin", event.GroupRoleMember, "/ai kb query roleonlyterm")
	if strings.TrimSpace(reply) != "知识库没有匹配结果。" {
		t.Fatalf("role member query reply = %q", reply)
	}
	// 未授权命名空间不可见。
	reply, _, _ = query("query-ns-other", "chat-b", "admin", event.GroupRoleMember, "/ai kb query nsotherterm")
	if strings.TrimSpace(reply) != "知识库没有匹配结果。" {
		t.Fatalf("ns-other query reply = %q", reply)
	}

	// kb_search 工具端到端：按调用方事件过滤、citation、审计与权限拒绝。
	em.reset()
	processEvent(t, eng, em, kbScopeTestEvent("tool-hidden", "chat-b", "admin", event.GroupRoleMember, `/ai [[tool:kb_search {\"query\":\"chatonlyterm\"}]]`))
	if reply := em.text(); !strings.Contains(reply, "知识库没有匹配结果") || strings.Contains(reply, "ChatDoc") {
		t.Fatalf("tool hidden reply = %q", reply)
	}
	toolAudit, ok := lastToolAudit(audits, kbSearchToolName)
	if !ok || toolAudit.Meta["status"] != "ok" {
		t.Fatalf("tool hidden audit = %+v (ok=%v)", toolAudit, ok)
	}
	toolResults, _ := toolAudit.Meta["results"].([]string)
	if len(toolResults) != 0 {
		t.Fatalf("tool hidden results = %#v", toolAudit.Meta["results"])
	}
	if strings.Contains(fmt.Sprintf("%+v", toolAudit), "chatonlyterm") {
		t.Fatalf("tool audit leaked query plaintext: %+v", toolAudit)
	}

	em.reset()
	processEvent(t, eng, em, kbScopeTestEvent("tool-allowed", "chat-a", "admin", event.GroupRoleMember, `/ai [[tool:kb_search {\"query\":\"chatonlyterm\"}]]`))
	toolReply := em.text()
	if !strings.Contains(toolReply, "ChatDoc") || !strings.Contains(toolReply, "document_id=chat-doc") ||
		!strings.Contains(toolReply, "source=docs/chat.md") || !strings.Contains(toolReply, "namespace=ai.kb") ||
		!strings.Contains(toolReply, "scope=restricted(chats=chat-a)") || !strings.Contains(toolReply, "score=") {
		t.Fatalf("tool allowed reply = %q", toolReply)
	}
	toolAudit, ok = lastToolAudit(audits, kbSearchToolName)
	if !ok || toolAudit.Meta["status"] != "ok" || toolAudit.Meta["result_count"] != 1 {
		t.Fatalf("tool allowed audit = %+v (ok=%v)", toolAudit, ok)
	}
	toolResults, _ = toolAudit.Meta["results"].([]string)
	if len(toolResults) != 1 || toolResults[0] != "chat-doc" {
		t.Fatalf("tool allowed results = %#v", toolAudit.Meta["results"])
	}
	toolCitations, _ := toolAudit.Meta["citations"].([]map[string]any)
	if len(toolCitations) != 1 || toolCitations[0]["document_id"] != "chat-doc" ||
		toolCitations[0]["scope"] != "restricted(chats=chat-a)" ||
		toolCitations[0]["namespace"] != "ai.kb" || toolCitations[0]["source"] != "docs/chat.md" {
		t.Fatalf("tool allowed citations = %#v", toolAudit.Meta["citations"])
	}
	if strings.Contains(fmt.Sprintf("%+v", toolAudit), "chatonlyterm") || strings.Contains(fmt.Sprintf("%+v", toolAudit), "chatprivatebody") {
		t.Fatalf("tool audit leaked query/content: %+v", toolAudit)
	}

	em.reset()
	processEvent(t, eng, em, kbScopeTestEvent("tool-denied", "chat-a", "unauthuser", event.GroupRoleMember, `/ai [[tool:kb_search {\"query\":\"chatonlyterm\"}]]`))
	if reply := em.text(); !strings.Contains(reply, "拒绝") || strings.Contains(reply, "ChatDoc") {
		t.Fatalf("tool denied reply = %q", reply)
	}
	deniedAudit, ok := lastToolAudit(audits, kbSearchToolName)
	if !ok || deniedAudit.Meta["status"] != "denied" {
		t.Fatalf("tool denied audit = %+v (ok=%v)", deniedAudit, ok)
	}
	deniedCaller, _ := deniedAudit.Meta["caller"].(map[string]any)
	if deniedCaller["user_id"] != "unauthuser" || deniedCaller["chat_id"] != "chat-a" {
		t.Fatalf("denied audit caller = %+v", deniedAudit.Meta["caller"])
	}
	deniedResults, _ := deniedAudit.Meta["results"].([]string)
	if len(deniedResults) != 0 {
		t.Fatalf("denied audit results = %#v", deniedAudit.Meta["results"])
	}

	// 管理员 scope 命令：list/set/delete/migrate，校验错误、权限拒绝与审计。
	em.reset()
	processEvent(t, eng, em, kbScopeTestEvent("scope-list", "chat-g", "admin", event.GroupRoleMember, "/ai kb scope list 20 0"))
	listReply := em.text()
	if !strings.Contains(listReply, "chat-doc") || !strings.Contains(listReply, "scope=restricted(chats=chat-a)") ||
		!strings.Contains(listReply, "effective=restricted(chats=chat-a)") || !strings.Contains(listReply, "schema=2") {
		t.Fatalf("scope list reply = %q", listReply)
	}
	if a, ok := lastAudit(audits, "scope-list"); !ok || a.Meta["status"] != "ok" || a.Meta["default_visibility"] != "public" {
		t.Fatalf("scope list audit = %+v (ok=%v)", a, ok)
	}

	em.reset()
	processEvent(t, eng, em, kbScopeTestEvent("scope-set", "chat-g", "admin", event.GroupRoleMember, `/ai kb scope set chat-doc {"visibility":"restricted","chats":["chat-b"]}`))
	setReply := em.text()
	if !strings.Contains(setReply, "已更新文档 scope") || !strings.Contains(setReply, "restricted(chats=chat-b)") {
		t.Fatalf("scope set reply = %q", setReply)
	}
	if a, ok := lastAudit(audits, "scope-set"); !ok || a.Meta["status"] != "ok" || a.Meta["document_id"] != "chat-doc" ||
		a.Meta["scope"] != "restricted(chats=chat-b)" || a.Meta["schema_version"] != 2 {
		t.Fatalf("scope set audit = %+v (ok=%v)", a, ok)
	}
	if reply, _, _ := query("query-after-set-b", "chat-b", "admin", event.GroupRoleMember, "/ai kb query chatonlyterm"); !strings.Contains(reply, "ChatDoc") {
		t.Fatalf("query chat-b after re-scope = %q", reply)
	}
	if reply, _, _ := query("query-after-set-a", "chat-a", "admin", event.GroupRoleMember, "/ai kb query chatonlyterm"); strings.TrimSpace(reply) != "知识库没有匹配结果。" {
		t.Fatalf("query chat-a after re-scope = %q", reply)
	}

	em.reset()
	processEvent(t, eng, em, kbScopeTestEvent("scope-set-bad", "chat-g", "admin", event.GroupRoleMember, `/ai kb scope set chat-doc {"visibility":"public","chats":["chat-b"]}`))
	if reply := em.text(); !strings.Contains(reply, "更新知识库文档 scope 失败") || !strings.Contains(reply, "public scope") {
		t.Fatalf("invalid scope set reply = %q", reply)
	}
	if a, ok := lastAudit(audits, "scope-set"); !ok || a.Meta["status"] != "error" || a.Meta["document_id"] != "chat-doc" {
		t.Fatalf("invalid scope set audit = %+v (ok=%v)", a, ok)
	}
	if doc, err := p.kb.Get(context.Background(), "chat-doc"); err != nil || doc.Scope == nil || doc.Scope.Format() != "restricted(chats=chat-b)" {
		t.Fatalf("doc scope changed by invalid set: %+v/%v", doc, err)
	}

	em.reset()
	processEvent(t, eng, em, kbScopeTestEvent("scope-delete", "chat-g", "admin", event.GroupRoleMember, "/ai kb scope delete chat-doc"))
	if reply := em.text(); !strings.Contains(reply, "已删除文档 scope") || !strings.Contains(reply, "public") {
		t.Fatalf("scope delete reply = %q", reply)
	}
	if a, ok := lastAudit(audits, "scope-delete"); !ok || a.Meta["status"] != "ok" || a.Meta["document_id"] != "chat-doc" ||
		a.Meta["effective_scope"] != "public" {
		t.Fatalf("scope delete audit = %+v (ok=%v)", a, ok)
	}
	if reply, _, _ := query("query-after-delete", "chat-a", "admin", event.GroupRoleMember, "/ai kb query chatonlyterm"); !strings.Contains(reply, "ChatDoc") {
		t.Fatalf("query after scope delete = %q", reply)
	}

	em.reset()
	processEvent(t, eng, em, kbScopeTestEvent("scope-migrate", "chat-g", "admin", event.GroupRoleMember, "/ai kb scope migrate"))
	if reply := em.text(); !strings.Contains(reply, "知识库 scope 迁移") || !strings.Contains(reply, "迁移=0") {
		t.Fatalf("scope migrate reply = %q", reply)
	}
	if a, ok := lastAudit(audits, "scope-migrate"); !ok || a.Meta["status"] != "ok" || a.Meta["migrated"] != 0 {
		t.Fatalf("scope migrate audit = %+v (ok=%v)", a, ok)
	}

	em.reset()
	processEvent(t, eng, em, kbScopeTestEvent("scope-denied", "chat-g", "member", event.GroupRoleMember, "/ai kb scope list"))
	if reply := em.text(); !strings.Contains(reply, "权限不足") {
		t.Fatalf("non-admin scope list reply = %q", reply)
	}
	if a, ok := lastAudit(audits, "scope"); !ok || a.Meta["status"] != "denied" || a.UserID != "member" {
		t.Fatalf("denied scope audit = %+v (ok=%v)", a, ok)
	}

	// 指标：scoped queries / denied docs 无标签计数器；/ai status、stats 与 PluginStats 暴露。
	kbStats, err := p.kb.Stats(context.Background())
	if err != nil || kbStats.ScopedQueries == 0 || kbStats.ScopeDenied == 0 {
		t.Fatalf("kb scope metrics = %+v/%v", kbStats, err)
	}
	em.reset()
	processEvent(t, eng, em, kbScopeTestEvent("kb-stats", "chat-g", "admin", event.GroupRoleMember, "/ai kb stats"))
	if reply := em.text(); !strings.Contains(reply, "scoped_queries=") || !strings.Contains(reply, "scope_denied_documents=") {
		t.Fatalf("kb stats scope reply = %q", reply)
	}
	em.reset()
	processEvent(t, eng, em, kbScopeTestEvent("ai-status", "chat-g", "admin", event.GroupRoleMember, "/ai status"))
	statusReply := em.text()
	if !strings.Contains(statusReply, "kb_scoped_queries=") || !strings.Contains(statusReply, "kb_scope_denied_documents=") ||
		!strings.Contains(statusReply, "kb_scope_default_visibility=public") {
		t.Fatalf("status scope reply = %q", statusReply)
	}
	statsProvider := p.PluginStats()
	if statsProvider.Metrics["kb_scoped_queries"] == 0 || statsProvider.Metrics["kb_scope_denied_documents"] == 0 {
		t.Fatalf("PluginStats metrics = %+v", statsProvider.Metrics)
	}
	if p.KnowledgeBase().Config().Scope.DefaultVisibility != coreai.ScopeVisibilityPublic {
		t.Fatalf("plugin kb config default visibility = %q", p.KnowledgeBase().Config().Scope.DefaultVisibility)
	}
}

// TestAIKBScopeConfiguredRestrictedPolicy556 覆盖 #556 配置策略：默认
// restricted 时新摄入/未显式 scope 文档 fail closed，显式 public 可见，删除
// scope 恢复 restricted，故事命令输出明确 scope。
func TestAIKBScopeConfiguredRestrictedPolicy556(t *testing.T) {
	eng, _, em, p := startAIHost(t, map[string]any{
		"provider": "echo",
		"stream":   false,
		"kb": map[string]any{
			"scope": map[string]any{"default_visibility": "restricted"},
		},
	}, nil)
	var audits []plugin.AuditRecord
	p.audit = func(record plugin.AuditRecord) { audits = append(audits, record) }
	if got := p.kb.Config().Scope.DefaultVisibility; got != coreai.ScopeVisibilityRestricted {
		t.Fatalf("configured policy = %q", got)
	}

	em.reset()
	processEvent(t, eng, em, kbScopeTestEvent("restricted-add", "chat-g", "admin", event.GroupRoleMember, "/ai kb add Hidden alpha hiddenbody"))
	if reply := em.text(); !strings.Contains(reply, "已写入知识库") {
		t.Fatalf("restricted add reply = %q", reply)
	}
	if a, ok := lastAudit(audits, "add"); !ok || a.Meta["scope"] != "restricted" {
		t.Fatalf("restricted add audit = %+v (ok=%v)", a, ok)
	}
	em.reset()
	processEvent(t, eng, em, kbScopeTestEvent("restricted-query", "chat-g", "admin", event.GroupRoleMember, "/ai kb query hiddenbody"))
	if reply := em.text(); strings.TrimSpace(reply) != "知识库没有匹配结果。" {
		t.Fatalf("restricted default query = %q", reply)
	}
	em.reset()
	processEvent(t, eng, em, kbScopeTestEvent("restricted-list", "chat-g", "admin", event.GroupRoleMember, "/ai kb list"))
	if reply := em.text(); !strings.Contains(reply, "scope=restricted") {
		t.Fatalf("restricted list reply = %q", reply)
	}

	em.reset()
	processEvent(t, eng, em, kbScopeTestEvent("restricted-import-public", "chat-g", "admin", event.GroupRoleMember,
		`/ai kb import {"id":"visible","title":"Visible","format":"text","content":"publicvisible body","scope":{"visibility":"public"}}`))
	if reply := em.text(); !strings.Contains(reply, "已导入 1 篇文档") {
		t.Fatalf("public import under restricted policy reply = %q", reply)
	}
	em.reset()
	processEvent(t, eng, em, kbScopeTestEvent("restricted-query-public", "chat-g", "admin", event.GroupRoleMember, "/ai kb query publicvisible"))
	if reply := em.text(); !strings.Contains(reply, "Visible") || !strings.Contains(reply, "scope=public") {
		t.Fatalf("public query under restricted policy = %q", reply)
	}
	em.reset()
	processEvent(t, eng, em, kbScopeTestEvent("restricted-clear", "chat-g", "admin", event.GroupRoleMember, "/ai kb scope delete visible"))
	if reply := em.text(); !strings.Contains(reply, "restricted") {
		t.Fatalf("delete scope under restricted policy reply = %q", reply)
	}
	em.reset()
	processEvent(t, eng, em, kbScopeTestEvent("restricted-query-after-clear", "chat-g", "admin", event.GroupRoleMember, "/ai kb query publicvisible"))
	if reply := em.text(); strings.TrimSpace(reply) != "知识库没有匹配结果。" {
		t.Fatalf("query after scope delete under restricted policy = %q", reply)
	}
}

func TestAIKBScopeConfigParsing556(t *testing.T) {
	defaults, err := loadConfig(map[string]any{"provider": "echo"})
	if err != nil || defaults.kb.scope.defaultVisibility != "public" {
		t.Fatalf("default kb.scope = %+v/%v", defaults.kb.scope, err)
	}
	restricted, err := loadConfig(map[string]any{
		"provider": "echo",
		"kb":       map[string]any{"scope": map[string]any{"default_visibility": " Restricted "}},
	})
	if err != nil || restricted.kb.scope.defaultVisibility != "restricted" {
		t.Fatalf("restricted kb.scope = %+v/%v", restricted.kb.scope, err)
	}
	for _, tc := range []struct {
		name string
		raw  map[string]any
		want string
	}{
		{"invalid value", map[string]any{"scope": map[string]any{"default_visibility": "secret"}}, "default_visibility"},
		{"invalid type", map[string]any{"scope": map[string]any{"default_visibility": 1}}, "default_visibility"},
		{"unknown key", map[string]any{"scope": map[string]any{"mode": "public"}}, "unknown key"},
		{"not map", map[string]any{"scope": "public"}, "scope must be a map"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadConfig(map[string]any{"provider": "echo", "kb": tc.raw})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("loadConfig error = %v, want substring %q", err, tc.want)
			}
		})
	}
}
