package ai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync"
	"unicode/utf8"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

// kbCallState 通过 context 把调用方 scope（与可选审计收集器）传给 kb_search
// 执行器；模型参数无法伪造该上下文。
type kbCallState struct {
	scope   coreai.ScopeContext
	capture *kbSearchAudit
}

type kbCallStateKey struct{}

func withKBCallState(ctx context.Context, state *kbCallState) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, kbCallStateKey{}, state)
}

func kbCallStateFromContext(ctx context.Context) *kbCallState {
	if ctx == nil {
		return nil
	}
	state, _ := ctx.Value(kbCallStateKey{}).(*kbCallState)
	return state
}

// kbScopeContext 从事件派生检索调用方身份：chat/sender/群角色，以及调用方
// 逻辑命名空间（知识库 namespace 与 tenant/platform/account key）。未知群角色
// 不授予任何角色；未设置角色的调用方无法匹配 roles ACL。
func (p *Plugin) kbScopeContext(ev event.Event) coreai.ScopeContext {
	var roles []string
	if role := strings.ToLower(strings.TrimSpace(string(ev.Sender.GroupRole))); role != "" &&
		role != string(event.GroupRoleUnknown) {
		roles = append(roles, role)
	}
	var namespaces []string
	if p != nil && p.kb != nil {
		if namespace := strings.TrimSpace(p.kb.Namespace()); namespace != "" {
			namespaces = append(namespaces, namespace)
		}
	}
	if ev.Tenant != "" && ev.Platform != "" && ev.Account != "" {
		namespaces = append(namespaces, ev.AccountRef().Key())
	}
	return coreai.NormalizeScopeContext(coreai.ScopeContext{
		ChatID:     ev.Chat.ID,
		UserID:     ev.Sender.ID,
		Roles:      roles,
		Namespaces: namespaces,
	})
}

func (p *Plugin) kbPolicyVisibility() coreai.ScopeVisibility {
	if p != nil && p.kb != nil {
		if visibility := p.kb.Config().Scope.DefaultVisibility; visibility != "" {
			return visibility
		}
	}
	return coreai.ScopeVisibilityPublic
}

// kbSearchAudit 收集 kb_search 的脱敏审计证据：仅调用方/scope、查询摘要、
// 返回文档 ID 与 citation 元数据；绝不包含查询明文、正文、提示词或密钥。
type kbSearchAudit struct {
	mu         sync.Mutex
	caller     coreai.ScopeContext
	queryHash  string
	queryRunes int
	results    []string
	citations  []coreai.Citation
}

func newKBSearchAudit(caller coreai.ScopeContext) *kbSearchAudit {
	return &kbSearchAudit{caller: coreai.NormalizeScopeContext(caller)}
}

func (a *kbSearchAudit) setQuery(query string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.setQueryLocked(query)
	a.mu.Unlock()
}

func (a *kbSearchAudit) setQueryLocked(query string) {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		a.queryHash = ""
		a.queryRunes = 0
		return
	}
	sum := sha256.Sum256([]byte(trimmed))
	a.queryHash = hex.EncodeToString(sum[:16])
	a.queryRunes = utf8.RuneCountInString(trimmed)
}

func (a *kbSearchAudit) recordQuery(query string, hits []coreai.Hit) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.setQueryLocked(query)
	a.results = make([]string, 0, len(hits))
	a.citations = make([]coreai.Citation, 0, len(hits))
	for _, hit := range hits {
		a.results = append(a.results, hit.Document.ID)
		a.citations = append(a.citations, hit.Citation)
	}
}

func kbCallerAudit(caller coreai.ScopeContext) map[string]any {
	caller = coreai.NormalizeScopeContext(caller)
	roles := append([]string(nil), caller.Roles...)
	if roles == nil {
		roles = []string{}
	}
	namespaces := append([]string(nil), caller.Namespaces...)
	if namespaces == nil {
		namespaces = []string{}
	}
	return map[string]any{
		"chat_id":    caller.ChatID,
		"user_id":    caller.UserID,
		"roles":      roles,
		"namespaces": namespaces,
	}
}

func kbCitationAudit(citation coreai.Citation) map[string]any {
	return map[string]any{
		"document_id":    citation.DocumentID,
		"source":         citation.Source,
		"namespace":      citation.Namespace,
		"scope":          citation.Scope.Format(),
		"visibility":     string(citation.Scope.Visibility),
		"score":          citation.Score,
		"retrieval_mode": citation.RetrievalMode,
		"fallback":       citation.Fallback,
	}
}

func (a *kbSearchAudit) auditMeta(policy coreai.ScopeVisibility) map[string]any {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	caller := kbCallerAudit(a.caller)
	results := append([]string(nil), a.results...)
	if results == nil {
		results = []string{}
	}
	citations := make([]map[string]any, 0, len(a.citations))
	for _, citation := range a.citations {
		citations = append(citations, kbCitationAudit(citation))
	}
	return map[string]any{
		"caller":       caller,
		"scope":        map[string]any{"default_visibility": string(policy), "caller": caller},
		"query_sha256": a.queryHash,
		"query_runes":  a.queryRunes,
		"result_count": len(results),
		"results":      results,
		"citations":    citations,
	}
}

func (p *Plugin) kbAuditMeta(caller coreai.ScopeContext, query string, hits []coreai.Hit) map[string]any {
	audit := newKBSearchAudit(caller)
	audit.recordQuery(query, hits)
	return audit.auditMeta(p.kbPolicyVisibility())
}

// redactAuditValue 递归脱敏审计 Meta 中的字符串/切片/映射，确保嵌套
// citation/source/caller 字段同样不泄漏配置密钥或一次性关联码。
func (p *Plugin) redactAuditValue(value any) any {
	switch v := value.(type) {
	case string:
		return p.redact(v)
	case []string:
		out := make([]string, len(v))
		for i, item := range v {
			out[i] = p.redact(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = p.redactAuditValue(item)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(v))
		for i, item := range v {
			out[i] = p.redactAuditMap(item)
		}
		return out
	case map[string]string:
		out := make(map[string]string, len(v))
		for key, item := range v {
			out[key] = p.redact(item)
		}
		return out
	case map[string]any:
		return p.redactAuditMap(v)
	default:
		return value
	}
}

func (p *Plugin) redactAuditMap(values map[string]any) map[string]any {
	if values == nil {
		return nil
	}
	out := make(map[string]any, len(values))
	for key, item := range values {
		out[key] = p.redactAuditValue(item)
	}
	return out
}
