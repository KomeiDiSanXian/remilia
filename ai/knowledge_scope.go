package ai

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	// DocumentSchemaVersion 是知识库文档记录（含 Scope 元数据）的当前持久化
	// schema 版本。旧记录缺失该字段时按 legacy 记录只读兼容，默认可见性由
	// 知识库 ScopePolicy 决定；迁移会补写当前版本与显式 scope。
	DocumentSchemaVersion = 2

	maxScopeEntries    = 64
	maxScopeValueRunes = 128
)

var (
	// ErrInvalidScope 表示文档/调用方 scope 非法（未知可见性、public 携带
	// ACL、空/控制字符/超长/过多条目或畸形 JSON）。
	ErrInvalidScope = errors.New("ai: invalid knowledgebase scope")
	// ErrDocumentSchemaIncompatible 是 #556 公开哨兵，与 #649 的
	// ErrDocumentIncompatible 指向同一错误值（errors.Is 两者均成立）。
	ErrDocumentSchemaIncompatible = ErrDocumentIncompatible
)

// ScopeVisibility 是文档默认可见性。
type ScopeVisibility string

const (
	// ScopeVisibilityPublic 表示任何持有知识库检索权限的调用方都可见。
	ScopeVisibilityPublic ScopeVisibility = "public"
	// ScopeVisibilityRestricted 表示仅当调用方匹配全部非空 ACL 维度时可见；
	// 所有 ACL 维度均为空时对任何调用方都不可见（fail closed）。
	ScopeVisibilityRestricted ScopeVisibility = "restricted"
)

// DocumentScope 是知识库文档的持久化可见性/ACL 元数据。
//
// 语义：public 文档不携带 ACL（校验拒绝 public + ACL 组合，避免歧义）；
// restricted 文档按 Namespaces/Chats/Users/Roles 四个维度求值——每个非空维度
// 都必须匹配调用方上下文（维度内任一值命中即可），所有维度均为空则拒绝所有
// 调用方。Roles 大小写不敏感并规范化为小写；列表在持久化前去空白、去重且
// 排序，保证相同 scope 幂等且序列化确定。
type DocumentScope struct {
	Visibility ScopeVisibility `json:"visibility,omitempty"`
	Namespaces []string        `json:"namespaces,omitempty"`
	Chats      []string        `json:"chats,omitempty"`
	Users      []string        `json:"users,omitempty"`
	Roles      []string        `json:"roles,omitempty"`
}

// ScopeContext 是直接 API/工具调用方的显式检索身份上下文。
//
// 空字段表示调用方不具备该维度身份；nil 上下文等价于空上下文（仅可见
// public 或按策略降级为 public 的文档）。ChatID/UserID 精确匹配，Roles
// 大小写不敏感，Namespaces 与文档 Namespaces 求交集。
type ScopeContext struct {
	ChatID     string   `json:"chat_id,omitempty"`
	UserID     string   `json:"user_id,omitempty"`
	Roles      []string `json:"roles,omitempty"`
	Namespaces []string `json:"namespaces,omitempty"`
}

// Citation 是可追溯的检索引用元数据；不包含文档正文或标题，可安全写入
// 工具结果与审计记录。
type Citation struct {
	DocumentID    string        `json:"document_id"`
	Source        string        `json:"source,omitempty"`
	Namespace     string        `json:"namespace"`
	Scope         DocumentScope `json:"scope"`
	Score         float64       `json:"score"`
	RetrievalMode string        `json:"retrieval_mode,omitempty"`
	Fallback      bool          `json:"fallback,omitempty"`
}

// Trace 返回确定性的引用追踪串（用于工具结果展示/审计摘要）。
func (c Citation) Trace() string {
	source := strings.TrimSpace(c.Source)
	if source == "" {
		source = "-"
	}
	return fmt.Sprintf("document_id=%s source=%s namespace=%s scope=%s score=%.3f",
		c.DocumentID, source, c.Namespace, c.Scope.Format(), c.Score)
}

// Format 返回 scope 的确定性紧凑文本（如 public 或
// restricted(chats=a,b;roles=admin)）；缺失可见性显示 inherit。
func (s DocumentScope) Format() string {
	visibility := strings.ToLower(strings.TrimSpace(string(s.Visibility)))
	if visibility == "" {
		visibility = "inherit"
	}
	if visibility == string(ScopeVisibilityPublic) {
		return visibility
	}
	var parts []string
	appendList := func(name string, values []string, lower bool) {
		if len(values) == 0 {
			return
		}
		normalized := append([]string(nil), values...)
		if lower {
			for i := range normalized {
				normalized[i] = strings.ToLower(strings.TrimSpace(normalized[i]))
			}
		}
		sort.Strings(normalized)
		formatted := make([]string, 0, len(normalized))
		for _, value := range normalized {
			if value == "" {
				continue
			}
			formatted = append(formatted, formatScopeToken(value))
		}
		if len(formatted) > 0 {
			parts = append(parts, name+"="+strings.Join(formatted, ","))
		}
	}
	appendList("namespaces", s.Namespaces, false)
	appendList("chats", s.Chats, false)
	appendList("users", s.Users, false)
	appendList("roles", s.Roles, true)
	if len(parts) == 0 {
		return visibility
	}
	return visibility + "(" + strings.Join(parts, ";") + ")"
}

func formatScopeToken(value string) string {
	if value == "" {
		return `""`
	}
	for _, r := range value {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("_-.:/@+", r) {
			continue
		}
		return strconv.Quote(value)
	}
	return value
}

func normalizeVisibility(raw ScopeVisibility) (ScopeVisibility, error) {
	value := ScopeVisibility(strings.ToLower(strings.TrimSpace(string(raw))))
	switch value {
	case "", ScopeVisibilityPublic:
		return ScopeVisibilityPublic, nil
	case ScopeVisibilityRestricted:
		return ScopeVisibilityRestricted, nil
	default:
		return "", fmt.Errorf("%w: visibility must be public|restricted, got %q", ErrInvalidScope, raw)
	}
}

func normalizeScopeList(values []string, field string, lower bool) ([]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	if len(values) > maxScopeEntries {
		return nil, fmt.Errorf("%w: %s has %d entries (max %d)", ErrInvalidScope, field, len(values), maxScopeEntries)
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for i, raw := range values {
		value := strings.TrimSpace(raw)
		if value == "" {
			return nil, fmt.Errorf("%w: %s[%d] is empty", ErrInvalidScope, field, i)
		}
		if !utf8.ValidString(value) {
			return nil, fmt.Errorf("%w: %s[%d] is not valid UTF-8", ErrInvalidScope, field, i)
		}
		if utf8.RuneCountInString(value) > maxScopeValueRunes {
			return nil, fmt.Errorf("%w: %s[%d] exceeds %d runes", ErrInvalidScope, field, i, maxScopeValueRunes)
		}
		for _, r := range value {
			if unicode.IsControl(r) {
				return nil, fmt.Errorf("%w: %s[%d] contains control characters", ErrInvalidScope, field, i)
			}
		}
		if lower {
			value = strings.ToLower(value)
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	sort.Strings(out)
	return out, nil
}

// NormalizeDocumentScope 校验、去重并规范化 scope；空 visibility 使用
// defaultVisibility（defaultVisibility 为空时为 public）。public 携带 ACL
// 返回包装 [ErrInvalidScope] 的错误。
func NormalizeDocumentScope(scope DocumentScope, defaultVisibility ScopeVisibility) (DocumentScope, error) {
	visibility := scope.Visibility
	if strings.TrimSpace(string(visibility)) == "" {
		visibility = defaultVisibility
	}
	normalizedVisibility, err := normalizeVisibility(visibility)
	if err != nil {
		return DocumentScope{}, err
	}
	namespaces, err := normalizeScopeList(scope.Namespaces, "namespaces", false)
	if err != nil {
		return DocumentScope{}, err
	}
	chats, err := normalizeScopeList(scope.Chats, "chats", false)
	if err != nil {
		return DocumentScope{}, err
	}
	users, err := normalizeScopeList(scope.Users, "users", false)
	if err != nil {
		return DocumentScope{}, err
	}
	roles, err := normalizeScopeList(scope.Roles, "roles", true)
	if err != nil {
		return DocumentScope{}, err
	}
	if normalizedVisibility == ScopeVisibilityPublic &&
		(len(namespaces) > 0 || len(chats) > 0 || len(users) > 0 || len(roles) > 0) {
		return DocumentScope{}, fmt.Errorf("%w: public scope must not declare ACL entries", ErrInvalidScope)
	}
	return DocumentScope{
		Visibility: normalizedVisibility,
		Namespaces: namespaces,
		Chats:      chats,
		Users:      users,
		Roles:      roles,
	}, nil
}

func normalizeStoredDocumentScope(scope DocumentScope) (DocumentScope, error) {
	if strings.TrimSpace(string(scope.Visibility)) == "" {
		return DocumentScope{}, fmt.Errorf("%w: stored scope is missing visibility", ErrInvalidScope)
	}
	return NormalizeDocumentScope(scope, ScopeVisibilityPublic)
}

// ParseDocumentScopeJSON 严格解析 scope JSON：仅接受 visibility/namespaces/
// chats/users/roles 字段，拒绝未知字段、重复/畸形值与错误类型。
func ParseDocumentScopeJSON(data []byte) (DocumentScope, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return DocumentScope{}, fmt.Errorf("%w: scope must be a JSON object", ErrInvalidScope)
	}
	var fields map[string]jsonx.RawMessage
	if err := jsonx.Unmarshal(trimmed, &fields); err != nil {
		return DocumentScope{}, fmt.Errorf("%w: decode scope: %v", ErrInvalidScope, err)
	}
	for key := range fields {
		switch key {
		case "visibility", "namespaces", "chats", "users", "roles":
		default:
			return DocumentScope{}, fmt.Errorf("%w: unknown scope field %q", ErrInvalidScope, key)
		}
	}
	var scope DocumentScope
	if err := jsonx.Unmarshal(trimmed, &scope); err != nil {
		return DocumentScope{}, fmt.Errorf("%w: decode scope: %v", ErrInvalidScope, err)
	}
	return scope, nil
}

func cloneDocumentScope(scope *DocumentScope) *DocumentScope {
	if scope == nil {
		return nil
	}
	clone := DocumentScope{
		Visibility: scope.Visibility,
		Namespaces: append([]string(nil), scope.Namespaces...),
		Chats:      append([]string(nil), scope.Chats...),
		Users:      append([]string(nil), scope.Users...),
		Roles:      append([]string(nil), scope.Roles...),
	}
	return &clone
}

// NormalizeScopeContext 规范化调用方上下文：去空白、roles 转小写并去重，
// 列表排序；畸形/空项被跳过，不改变匹配语义。
func NormalizeScopeContext(scope ScopeContext) ScopeContext {
	out := ScopeContext{
		ChatID: strings.TrimSpace(scope.ChatID),
		UserID: strings.TrimSpace(scope.UserID),
	}
	out.Roles = normalizeCallerList(scope.Roles, true)
	out.Namespaces = normalizeCallerList(scope.Namespaces, false)
	return out
}

func normalizeCallerList(values []string, lower bool) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, raw := range values {
		if len(out) >= maxScopeEntries {
			break
		}
		value := strings.TrimSpace(raw)
		if value == "" || !utf8.ValidString(value) || utf8.RuneCountInString(value) > maxScopeValueRunes {
			continue
		}
		if lower {
			value = strings.ToLower(value)
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func scopeListContains(scopeValues []string, callerValues []string) bool {
	if len(scopeValues) == 0 {
		return true
	}
	for _, scopeValue := range scopeValues {
		if slices.Contains(callerValues, scopeValue) {
			return true
		}
	}
	return false
}

func scopeAllows(scope DocumentScope, caller *ScopeContext) bool {
	if scope.Visibility == ScopeVisibilityPublic {
		return true
	}
	if scope.Visibility != ScopeVisibilityRestricted || caller == nil {
		return false
	}
	normalizedCaller := NormalizeScopeContext(*caller)
	hasDimension := false
	if len(scope.Namespaces) > 0 {
		hasDimension = true
		if !scopeListContains(scope.Namespaces, normalizedCaller.Namespaces) {
			return false
		}
	}
	if len(scope.Chats) > 0 {
		hasDimension = true
		if normalizedCaller.ChatID == "" || !slices.Contains(scope.Chats, normalizedCaller.ChatID) {
			return false
		}
	}
	if len(scope.Users) > 0 {
		hasDimension = true
		if normalizedCaller.UserID == "" || !slices.Contains(scope.Users, normalizedCaller.UserID) {
			return false
		}
	}
	if len(scope.Roles) > 0 {
		hasDimension = true
		if !scopeListContains(scope.Roles, normalizedCaller.Roles) {
			return false
		}
	}
	return hasDimension
}

func validateStoredDocument(doc Document) error {
	if doc.SchemaVersion <= 0 {
		return fmt.Errorf("%w: missing schema_version (pre-2.0 knowledgebase records are unsupported; current %d)",
			ErrDocumentSchemaIncompatible, DocumentSchemaVersion)
	}
	if doc.SchemaVersion > DocumentSchemaVersion {
		return fmt.Errorf("%w: document schema version %d (current %d)",
			ErrDocumentSchemaIncompatible, doc.SchemaVersion, DocumentSchemaVersion)
	}
	if doc.Scope != nil {
		if _, err := normalizeStoredDocumentScope(*doc.Scope); err != nil {
			return err
		}
	}
	return nil
}

func (kb *KnowledgeBase) scopeDefaultVisibility() ScopeVisibility {
	if kb != nil && kb.cfg.Scope.DefaultVisibility != "" {
		return kb.cfg.Scope.DefaultVisibility
	}
	return ScopeVisibilityPublic
}

func (kb *KnowledgeBase) effectiveDocumentScope(doc Document) (DocumentScope, error) {
	defaultVisibility := ScopeVisibilityPublic
	if kb != nil {
		defaultVisibility = kb.scopeDefaultVisibility()
	}
	if doc.Scope == nil {
		return DocumentScope{Visibility: defaultVisibility}, nil
	}
	return NormalizeDocumentScope(*doc.Scope, defaultVisibility)
}

// EffectiveScope 返回文档在当前策略下的有效 scope（legacy 无 scope 记录按
// ScopePolicy 默认可见性解析）。
func (kb *KnowledgeBase) EffectiveScope(doc Document) DocumentScope {
	scope, err := kb.effectiveDocumentScope(doc)
	if err != nil {
		return DocumentScope{Visibility: kb.scopeDefaultVisibility()}
	}
	return scope
}

func (kb *KnowledgeBase) documentVisible(doc Document, caller *ScopeContext) (bool, error) {
	scope, err := kb.effectiveDocumentScope(doc)
	if err != nil {
		return false, err
	}
	return scopeAllows(scope, caller), nil
}

// SetDocumentScope 原子更新单篇文档的 scope 元数据（要求文档已存在）；
// 只重写文档记录，不修改分块/正文/向量索引，也不删除旧索引条目。
func (kb *KnowledgeBase) SetDocumentScope(ctx context.Context, id string, scope DocumentScope) (Document, error) {
	if kb == nil || kb.store == nil {
		return Document{}, ErrKnowledgeBaseUnavailable
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return Document{}, fmt.Errorf("%w: empty id", ErrDocumentNotFound)
	}
	normalized, err := NormalizeDocumentScope(scope, kb.scopeDefaultVisibility())
	if err != nil {
		return Document{}, err
	}
	if err := ctx.Err(); err != nil {
		return Document{}, err
	}
	kb.mu.Lock()
	defer kb.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Document{}, err
	}
	doc, err := kb.readDocumentForScopeUpdateLocked(ctx, id)
	if err != nil {
		return Document{}, err
	}
	doc.Scope = &normalized
	doc.SchemaVersion = DocumentSchemaVersion
	raw, err := encodeKnowledgeDocument(doc)
	if err != nil {
		return Document{}, err
	}
	if err := kb.store.Put(ctx, kb.namespace, "doc:"+id, raw); err != nil {
		return Document{}, fmt.Errorf("ai: persist knowledgebase document scope %q: %w", id, err)
	}
	kb.revision++
	doc.Scope = cloneDocumentScope(doc.Scope)
	return doc, nil
}

// DeleteDocumentScope 原子删除文档显式 scope（文档回到 ScopePolicy 默认
// 可见性）；重复调用幂等。只重写文档记录，不触碰分块/向量索引。
func (kb *KnowledgeBase) DeleteDocumentScope(ctx context.Context, id string) (Document, error) {
	if kb == nil || kb.store == nil {
		return Document{}, ErrKnowledgeBaseUnavailable
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return Document{}, fmt.Errorf("%w: empty id", ErrDocumentNotFound)
	}
	if err := ctx.Err(); err != nil {
		return Document{}, err
	}
	kb.mu.Lock()
	defer kb.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Document{}, err
	}
	doc, err := kb.readDocumentForScopeUpdateLocked(ctx, id)
	if err != nil {
		return Document{}, err
	}
	if doc.Scope == nil && doc.SchemaVersion == DocumentSchemaVersion {
		return doc, nil
	}
	doc.Scope = nil
	doc.SchemaVersion = DocumentSchemaVersion
	raw, err := encodeKnowledgeDocument(doc)
	if err != nil {
		return Document{}, err
	}
	if err := kb.store.Put(ctx, kb.namespace, "doc:"+id, raw); err != nil {
		return Document{}, fmt.Errorf("ai: persist knowledgebase document scope delete %q: %w", id, err)
	}
	kb.revision++
	return doc, nil
}

func (kb *KnowledgeBase) readDocumentForScopeUpdateLocked(ctx context.Context, id string) (Document, error) {
	raw, err := kb.store.Get(ctx, kb.namespace, "doc:"+id)
	if err != nil {
		if errors.Is(err, state.ErrNotFound) {
			return Document{}, fmt.Errorf("%w: %s", ErrDocumentNotFound, id)
		}
		return Document{}, fmt.Errorf("ai: read knowledgebase document %q: %w", id, err)
	}
	var doc Document
	if err := jsonx.Unmarshal(raw, &doc); err != nil {
		return Document{}, fmt.Errorf("ai: decode knowledgebase document %q: %w", id, err)
	}
	if doc.ID == "" {
		doc.ID = id
	}
	if doc.SchemaVersion <= 0 {
		return Document{}, fmt.Errorf("%w: missing schema_version (pre-2.0 knowledgebase records are unsupported; current %d)",
			ErrDocumentSchemaIncompatible, DocumentSchemaVersion)
	}
	if doc.SchemaVersion > DocumentSchemaVersion {
		return Document{}, fmt.Errorf("%w: document schema version %d (current %d)",
			ErrDocumentSchemaIncompatible, doc.SchemaVersion, DocumentSchemaVersion)
	}
	return doc, nil
}

// ScopeMigrationOptions 控制现有文档的增量 scope 迁移。
type ScopeMigrationOptions struct {
	// DefaultVisibility 为空时使用当前知识库 ScopePolicy 默认可见性；仅可为
	// public|restricted。
	DefaultVisibility ScopeVisibility
	// Limit 为单次最多迁移文档数；0 表示不限制。排序后按文档 ID 递增处理。
	Limit int
	// DryRun 为 true 时只计算/返回将迁移的 ID，不写入存储。
	DryRun bool
}

// ScopeMigrationResult 是增量 scope 迁移结果。
type ScopeMigrationResult struct {
	Scanned   int      `json:"scanned"`
	Migrated  int      `json:"migrated"` // DryRun 时为将要迁移的数量（未写入）
	Unchanged int      `json:"unchanged"`
	Skipped   int      `json:"skipped"` // 损坏/不兼容记录，隔离并继续
	Remaining int      `json:"remaining"`
	DryRun    bool     `json:"dry_run,omitempty"`
	IDs       []string `json:"ids,omitempty"`
}

// MigrateScopes 增量迁移显式 schema_version=1 的旧文档到当前版本：补写
// ScopePolicy 默认 scope（或保留已有有效 scope）与当前 schema_version；已为
// 当前版本的记录保持不变（幂等）。缺失 schema_version（版本 0）的预发布记录
// 不兼容并计入 Skipped，不阻断其他文档。当前 schema 下显式删除 scope 的记录
// 继续动态跟随默认策略，不会被迁移覆盖。损坏/不兼容文档计入 Skipped 并被隔离。
// 迁移不修改正文/分块/向量索引，也不删除任何旧嵌入条目。
func (kb *KnowledgeBase) MigrateScopes(ctx context.Context, opts ScopeMigrationOptions) (ScopeMigrationResult, error) {
	if kb == nil || kb.store == nil {
		return ScopeMigrationResult{}, ErrKnowledgeBaseUnavailable
	}
	if opts.Limit < 0 {
		return ScopeMigrationResult{}, fmt.Errorf("%w: migration limit must be >= 0", ErrInvalidDocument)
	}
	targetVisibility := opts.DefaultVisibility
	if strings.TrimSpace(string(targetVisibility)) == "" {
		targetVisibility = kb.scopeDefaultVisibility()
	}
	normalizedVisibility, err := normalizeVisibility(targetVisibility)
	if err != nil {
		return ScopeMigrationResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return ScopeMigrationResult{}, err
	}
	result := ScopeMigrationResult{DryRun: opts.DryRun}
	kb.mu.Lock()
	defer kb.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return result, err
	}
	items, err := kb.store.List(ctx, kb.namespace, "doc:", 0)
	if err != nil {
		return result, fmt.Errorf("ai: list knowledgebase documents for scope migration: %w", err)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Key < items[j].Key })
	wrote := false
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		result.Scanned++
		var doc Document
		if err := jsonx.Unmarshal(item.Value, &doc); err != nil {
			result.Skipped++
			continue
		}
		keyID := strings.TrimPrefix(item.Key, "doc:")
		if doc.ID == "" {
			doc.ID = keyID
		}
		if doc.ID != keyID {
			result.Skipped++
			continue
		}
		if err := validateStoredDocument(doc); err != nil {
			result.Skipped++
			continue
		}
		needsMigration := doc.SchemaVersion < DocumentSchemaVersion
		if !needsMigration {
			result.Unchanged++
			continue
		}
		if opts.Limit > 0 && result.Migrated >= opts.Limit {
			result.Remaining++
			continue
		}
		updated := doc
		updated.SchemaVersion = DocumentSchemaVersion
		if updated.Scope == nil {
			updated.Scope = &DocumentScope{Visibility: normalizedVisibility}
		} else {
			normalizedScope, scopeErr := normalizeStoredDocumentScope(*updated.Scope)
			if scopeErr != nil {
				result.Skipped++
				continue
			}
			updated.Scope = &normalizedScope
		}
		raw, encodeErr := encodeKnowledgeDocument(updated)
		if encodeErr != nil {
			return result, fmt.Errorf("ai: encode migrated knowledgebase document %q: %w", updated.ID, encodeErr)
		}
		if !opts.DryRun {
			if putErr := kb.store.Put(ctx, kb.namespace, "doc:"+updated.ID, raw); putErr != nil {
				return result, fmt.Errorf("ai: migrate knowledgebase document %q: %w", updated.ID, putErr)
			}
			wrote = true
		}
		result.Migrated++
		result.IDs = append(result.IDs, updated.ID)
	}
	if wrote {
		kb.revision++
	}
	return result, nil
}
