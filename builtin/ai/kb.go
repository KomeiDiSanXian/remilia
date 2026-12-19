package ai

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

const kbUsage = "/ai kb add <title> <text> | query <text> | list [limit] [offset] | delete <id> | reindex | import <json> | stats | scope list|set <id> <json>|delete <id>|migrate [limit] [dry-run]"

func (p *Plugin) handleKB(c *engine.Context, args []string) error {
	if p.kb == nil {
		return p.replyText(c, "知识库不可用。")
	}
	if len(args) == 0 {
		return p.replyText(c, "用法："+kbUsage)
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	switch sub {
	case "add":
		return p.handleKBAdd(c, args[1:])
	case "query":
		return p.handleKBQuery(c, args[1:])
	case "list":
		return p.handleKBList(c, args[1:])
	case "delete":
		return p.handleKBDelete(c, args[1:])
	case "reindex":
		return p.handleKBReindex(c, args[1:])
	case "import":
		return p.handleKBImport(c, args[1:])
	case "stats":
		return p.handleKBStats(c, args[1:])
	case "scope":
		return p.handleKBScope(c, args[1:])
	default:
		p.auditKB(c, sub, "error", map[string]any{"error": "unknown subcommand"})
		return p.replyText(c, "未知 kb 子命令："+args[0])
	}
}

func (p *Plugin) handleKBAdd(c *engine.Context, args []string) error {
	if len(args) < 2 {
		p.auditKB(c, "add", "error", map[string]any{"error": "usage"})
		return p.replyText(c, "用法：/ai kb add <title> <text>")
	}
	title := strings.TrimSpace(args[0])
	text := strings.TrimSpace(strings.Join(args[1:], " "))
	if text == "" {
		p.auditKB(c, "add", "error", map[string]any{"error": "empty content"})
		return p.replyText(c, "正文不能为空。")
	}
	result, err := p.kb.Ingest(c.Context(), coreai.IngestRequest{
		Title:   title,
		Format:  coreai.FormatText,
		Content: []byte(text),
	})
	if err != nil {
		p.auditKB(c, "add", "error", map[string]any{"error": p.redactError(err)})
		return p.replyText(c, "写入知识库失败："+p.redactError(err))
	}
	meta := map[string]any{
		"document_id": result.Document.ID,
		"chunks":      result.ChunkCount,
		"created":     result.Created,
		"updated":     result.Updated,
		"unchanged":   result.Unchanged,
		"scope":       formatDocumentScope(result.Document.Scope, p.kbPolicyVisibility()),
	}
	status := "ok"
	if result.EmbeddingFallback {
		meta["embedding_fallback"] = true
	}
	p.auditKB(c, "add", status, meta)
	reply := "已写入知识库：" + result.Document.ID
	if result.EmbeddingFallback {
		reply += "（嵌入不可用，已回退为关键词模式）"
	}
	return p.replyText(c, reply)
}

func (p *Plugin) handleKBQuery(c *engine.Context, args []string) error {
	if len(args) < 1 {
		p.auditKB(c, "query", "error", map[string]any{"error": "usage"})
		return p.replyText(c, "用法：/ai kb query <text>")
	}
	query := strings.TrimSpace(strings.Join(args, " "))
	callerScope := p.kbScopeContext(c.Event())
	hits, err := p.kb.QueryWithOptions(c.Context(), coreai.QueryOptions{
		Text:  query,
		Limit: 5,
		Scope: &callerScope,
	})
	if err != nil {
		p.auditKB(c, "query", "error", map[string]any{"error": p.redactError(err)})
		return p.replyText(c, "检索知识库失败："+p.redactError(err))
	}
	meta := map[string]any{"hits": len(hits)}
	if len(hits) > 0 {
		meta["mode"] = hits[0].RetrievalMode
		meta["fallback"] = hits[0].Fallback
	}
	maps.Copy(meta, p.kbAuditMeta(callerScope, query, hits))
	p.auditKB(c, "query", "ok", meta)
	if len(hits) == 0 {
		return p.replyText(c, "知识库没有匹配结果。")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "知识库结果（%d）：", len(hits))
	for i, hit := range hits {
		fmt.Fprintf(&b, "\n[%d] %s（score=%.3f）\n%s\n%s",
			i+1, hit.Document.Title, hit.Score, hit.Citation.Trace(), truncateRunes(hit.Document.Text, 200))
	}
	return p.replyText(c, b.String())
}

func (p *Plugin) handleKBList(c *engine.Context, args []string) error {
	if len(args) > 2 {
		p.auditKB(c, "list", "error", map[string]any{"error": "usage"})
		return p.replyText(c, "用法：/ai kb list [limit] [offset]")
	}
	opts := coreai.ListOptions{}
	if len(args) >= 1 {
		limit, err := strconv.Atoi(strings.TrimSpace(args[0]))
		if err != nil || limit < 0 {
			p.auditKB(c, "list", "error", map[string]any{"error": "invalid limit"})
			return p.replyText(c, "limit 必须是非负整数。")
		}
		opts.Limit = limit
	}
	if len(args) >= 2 {
		offset, err := strconv.Atoi(strings.TrimSpace(args[1]))
		if err != nil || offset < 0 {
			p.auditKB(c, "list", "error", map[string]any{"error": "invalid offset"})
			return p.replyText(c, "offset 必须是非负整数。")
		}
		opts.Offset = offset
	}
	result, err := p.kb.List(c.Context(), opts)
	if err != nil {
		p.auditKB(c, "list", "error", map[string]any{"error": p.redactError(err)})
		return p.replyText(c, "列出知识库失败："+p.redactError(err))
	}
	p.auditKB(c, "list", "ok", map[string]any{
		"total":  result.Total,
		"offset": result.Offset,
		"limit":  result.Limit,
		"shown":  len(result.Documents),
	})
	if len(result.Documents) == 0 {
		return p.replyText(c, fmt.Sprintf("知识库文档：共 %d 篇（offset=%d）。", result.Total, result.Offset))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "知识库文档：共 %d 篇（offset=%d limit=%d）", result.Total, result.Offset, result.Limit)
	for _, doc := range result.Documents {
		title := strings.TrimSpace(doc.Title)
		if title != "" {
			title = " " + truncateRunes(title, 60)
		}
		fmt.Fprintf(&b, "\n- %s%s（chunks=%d format=%s scope=%s updated=%s）",
			doc.ID, title, doc.Chunks, doc.Format, doc.EffectiveScope.Format(), doc.UpdatedAt.UTC().Format(time.RFC3339))
	}
	return p.replyText(c, b.String())
}

func (p *Plugin) handleKBDelete(c *engine.Context, args []string) error {
	if len(args) != 1 {
		p.auditKB(c, "delete", "error", map[string]any{"error": "usage"})
		return p.replyText(c, "用法：/ai kb delete <id>")
	}
	id := strings.TrimSpace(args[0])
	if id == "" {
		p.auditKB(c, "delete", "error", map[string]any{"error": "empty id"})
		return p.replyText(c, "文档 ID 不能为空。")
	}
	if err := p.kb.Delete(c.Context(), id); err != nil {
		p.auditKB(c, "delete", "error", map[string]any{"document_id": id, "error": p.redactError(err)})
		return p.replyText(c, "删除知识库文档失败："+p.redactError(err))
	}
	p.auditKB(c, "delete", "ok", map[string]any{"document_id": id})
	return p.replyText(c, "已删除知识库文档："+id)
}

func (p *Plugin) handleKBReindex(c *engine.Context, args []string) error {
	if len(args) > 0 {
		p.auditKB(c, "reindex", "error", map[string]any{"error": "usage"})
		return p.replyText(c, "用法：/ai kb reindex")
	}
	stats, err := p.kb.Reindex(c.Context())
	if err != nil {
		p.auditKB(c, "reindex", "error", map[string]any{"error": p.redactError(err)})
		return p.replyText(c, "重建知识库索引失败："+p.redactError(err))
	}
	p.auditKB(c, "reindex", "ok", map[string]any{
		"documents":   stats.Documents,
		"chunks":      stats.Chunks,
		"index_state": stats.IndexState,
	})
	return p.replyText(c, "知识库索引已重建：\n"+formatKBStats(stats))
}

func (p *Plugin) handleKBStats(c *engine.Context, args []string) error {
	if len(args) > 0 {
		p.auditKB(c, "stats", "error", map[string]any{"error": "usage"})
		return p.replyText(c, "用法：/ai kb stats")
	}
	stats, err := p.kb.Stats(c.Context())
	if err != nil {
		p.auditKB(c, "stats", "error", map[string]any{"error": p.redactError(err)})
		return p.replyText(c, "读取知识库统计失败："+p.redactError(err))
	}
	p.auditKB(c, "stats", "ok", map[string]any{
		"documents":   stats.Documents,
		"chunks":      stats.Chunks,
		"index_state": stats.IndexState,
	})
	return p.replyText(c, formatKBStats(stats))
}

// kbImportRequest 是 /ai kb import 的显式格式单文档输入形状。
type kbImportRequest struct {
	ID       string            `json:"id,omitempty"`
	Title    string            `json:"title,omitempty"`
	Format   string            `json:"format"`
	Content  string            `json:"content,omitempty"`
	Text     string            `json:"text,omitempty"`
	Metadata map[string]string `json:"metadata,omitempty"`
	Scope    jsonx.RawMessage  `json:"scope,omitempty"`
}

func (p *Plugin) handleKBImport(c *engine.Context, args []string) error {
	payload, ok := rawImportPayload(c, args)
	if !ok || strings.TrimSpace(payload) == "" {
		p.auditKB(c, "import", "error", map[string]any{"error": "usage"})
		return p.replyText(c, "用法：/ai kb import <json>")
	}
	if len(payload) > coreai.MaxIngestBytes {
		p.auditKB(c, "import", "error", map[string]any{"error": "payload too large"})
		return p.replyText(c, fmt.Sprintf("导入内容过大（上限 %d 字节）。", coreai.MaxIngestBytes))
	}
	if req, ok := decodeKBImportRequest(payload); ok {
		content := req.Content
		if strings.TrimSpace(content) == "" {
			content = req.Text
		}
		var docScope *coreai.DocumentScope
		if rawScope := bytes.TrimSpace(req.Scope); len(rawScope) > 0 && string(rawScope) != "null" {
			parsedScope, scopeErr := coreai.ParseDocumentScopeJSON(rawScope)
			if scopeErr != nil {
				p.auditKB(c, "import", "error", map[string]any{"error": p.redactError(scopeErr)})
				return p.replyText(c, "导入知识库失败："+p.redactError(scopeErr))
			}
			docScope = &parsedScope
		}
		result, err := p.kb.Ingest(c.Context(), coreai.IngestRequest{
			ID:       strings.TrimSpace(req.ID),
			Title:    strings.TrimSpace(req.Title),
			Format:   coreai.IngestFormat(req.Format),
			Content:  []byte(content),
			Metadata: req.Metadata,
			Scope:    docScope,
		})
		if err != nil {
			p.auditKB(c, "import", "error", map[string]any{"error": p.redactError(err)})
			return p.replyText(c, "导入知识库失败："+p.redactError(err))
		}
		p.auditKB(c, "import", "ok", map[string]any{
			"document_id": result.Document.ID,
			"format":      result.Document.Format,
			"chunks":      result.ChunkCount,
			"imported":    1,
			"skipped":     0,
			"scope":       formatDocumentScope(result.Document.Scope, p.kbPolicyVisibility()),
		})
		reply := fmt.Sprintf("已导入 1 篇文档：%s（chunks=%d）", result.Document.ID, result.ChunkCount)
		if result.EmbeddingFallback {
			reply += "（嵌入不可用，已跳过向量）"
		}
		return p.replyText(c, reply)
	}
	result, err := p.kb.Import(c.Context(), []byte(payload))
	if err != nil {
		p.auditKB(c, "import", "error", map[string]any{
			"imported": result.Imported,
			"skipped":  result.Skipped,
			"error":    p.redactError(err),
		})
		return p.replyText(c, fmt.Sprintf("导入知识库失败（已导入 %d 篇）：%s", result.Imported, p.redactError(err)))
	}
	p.auditKB(c, "import", "ok", map[string]any{
		"imported": result.Imported,
		"skipped":  result.Skipped,
	})
	reply := fmt.Sprintf("已导入 %d 篇，跳过 %d 篇。", result.Imported, result.Skipped)
	if result.Imported > 0 {
		reply += "\n如需混合检索，请执行 /ai kb reindex 构建向量索引。"
	}
	return p.replyText(c, reply)
}

func decodeKBImportRequest(payload string) (kbImportRequest, bool) {
	trimmed := strings.TrimSpace(payload)
	if !strings.HasPrefix(trimmed, "{") {
		return kbImportRequest{}, false
	}
	var req kbImportRequest
	if err := jsonx.Unmarshal([]byte(trimmed), &req); err != nil {
		return kbImportRequest{}, false
	}
	if strings.TrimSpace(req.Format) == "" {
		return kbImportRequest{}, false
	}
	if strings.TrimSpace(req.Content) == "" && strings.TrimSpace(req.Text) == "" {
		return kbImportRequest{}, false
	}
	return req, true
}

// rawImportPayload 从原始消息正文中截取 JSON 载荷，避免命令分词器把 JSON
// 的双引号当作 shell 引号剥离、或压缩字符串内部空白。
func rawImportPayload(c *engine.Context, args []string) (string, bool) {
	content := strings.TrimSpace(event.Content(c.Event()))
	if payload, ok := rawCommandRemainder(content, 3); ok {
		return payload, true
	}
	if len(args) > 0 {
		return strings.Join(args, " "), true
	}
	return "", false
}

// rawCommandRemainder 跳过前 skip 个空白分隔的 token，原样返回剩余正文。
func rawCommandRemainder(content string, skip int) (string, bool) {
	pos := 0
	for range skip {
		for pos < len(content) {
			r, size := utf8.DecodeRuneInString(content[pos:])
			if !unicode.IsSpace(r) {
				break
			}
			pos += size
		}
		if pos >= len(content) {
			return "", false
		}
		for pos < len(content) {
			r, size := utf8.DecodeRuneInString(content[pos:])
			if unicode.IsSpace(r) {
				break
			}
			pos += size
		}
	}
	for pos < len(content) {
		r, size := utf8.DecodeRuneInString(content[pos:])
		if !unicode.IsSpace(r) {
			break
		}
		pos += size
	}
	if pos >= len(content) {
		return "", false
	}
	return content[pos:], true
}

func (p *Plugin) handleKBScope(c *engine.Context, args []string) error {
	if len(args) == 0 {
		p.auditKB(c, "scope", "error", map[string]any{"error": "usage"})
		return p.replyText(c, "用法：/ai kb scope list|set <id> <json>|delete <id>|migrate [limit] [dry-run]")
	}
	switch strings.ToLower(strings.TrimSpace(args[0])) {
	case "list", "show":
		return p.handleKBScopeList(c, args[1:])
	case "set", "update":
		return p.handleKBScopeSet(c, args[1:])
	case "delete", "remove", "clear":
		return p.handleKBScopeDelete(c, args[1:])
	case "migrate":
		return p.handleKBScopeMigrate(c, args[1:])
	default:
		p.auditKB(c, "scope", "error", map[string]any{"error": "unknown scope action"})
		return p.replyText(c, "未知 kb scope 子命令："+args[0])
	}
}

func (p *Plugin) handleKBScopeList(c *engine.Context, args []string) error {
	if len(args) > 2 {
		p.auditKB(c, "scope-list", "error", map[string]any{"error": "usage"})
		return p.replyText(c, "用法：/ai kb scope list [limit] [offset]")
	}
	opts := coreai.ListOptions{}
	if len(args) >= 1 {
		limit, err := strconv.Atoi(strings.TrimSpace(args[0]))
		if err != nil || limit < 0 {
			p.auditKB(c, "scope-list", "error", map[string]any{"error": "invalid limit"})
			return p.replyText(c, "limit 必须是非负整数。")
		}
		opts.Limit = limit
	}
	if len(args) >= 2 {
		offset, err := strconv.Atoi(strings.TrimSpace(args[1]))
		if err != nil || offset < 0 {
			p.auditKB(c, "scope-list", "error", map[string]any{"error": "invalid offset"})
			return p.replyText(c, "offset 必须是非负整数。")
		}
		opts.Offset = offset
	}
	result, err := p.kb.List(c.Context(), opts)
	if err != nil {
		p.auditKB(c, "scope-list", "error", map[string]any{"error": p.redactError(err)})
		return p.replyText(c, "列出知识库 scope 失败："+p.redactError(err))
	}
	legacy := 0
	for _, doc := range result.Documents {
		if doc.Scope == nil {
			legacy++
		}
	}
	p.auditKB(c, "scope-list", "ok", map[string]any{
		"total":              result.Total,
		"offset":             result.Offset,
		"limit":              result.Limit,
		"shown":              len(result.Documents),
		"legacy":             legacy,
		"default_visibility": string(p.kbPolicyVisibility()),
	})
	if len(result.Documents) == 0 {
		return p.replyText(c, fmt.Sprintf("知识库 scope：共 %d 篇（offset=%d，默认可见性=%s）。", result.Total, result.Offset, p.kbPolicyVisibility()))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "知识库 scope：共 %d 篇（offset=%d limit=%d，默认可见性=%s）",
		result.Total, result.Offset, result.Limit, p.kbPolicyVisibility())
	for _, doc := range result.Documents {
		title := strings.TrimSpace(doc.Title)
		if title != "" {
			title = " " + truncateRunes(title, 60)
		}
		rawScope := "legacy"
		if doc.Scope != nil {
			rawScope = doc.Scope.Format()
		}
		fmt.Fprintf(&b, "\n- %s%s（schema=%d scope=%s effective=%s）",
			doc.ID, title, doc.SchemaVersion, rawScope, doc.EffectiveScope.Format())
	}
	return p.replyText(c, b.String())
}

func (p *Plugin) handleKBScopeSet(c *engine.Context, args []string) error {
	if len(args) < 2 {
		p.auditKB(c, "scope-set", "error", map[string]any{"error": "usage"})
		return p.replyText(c, "用法：/ai kb scope set <id> <json>")
	}
	id := strings.TrimSpace(args[0])
	if id == "" {
		p.auditKB(c, "scope-set", "error", map[string]any{"error": "empty id"})
		return p.replyText(c, "文档 ID 不能为空。")
	}
	payload := rawKBScopePayload(c, args[1:])
	if strings.TrimSpace(payload) == "" {
		p.auditKB(c, "scope-set", "error", map[string]any{"document_id": id, "error": "usage"})
		return p.replyText(c, "用法：/ai kb scope set <id> <json>")
	}
	scope, err := coreai.ParseDocumentScopeJSON([]byte(payload))
	if err != nil {
		p.auditKB(c, "scope-set", "error", map[string]any{"document_id": id, "error": p.redactError(err)})
		return p.replyText(c, "无效的 scope："+p.redactError(err))
	}
	doc, err := p.kb.SetDocumentScope(c.Context(), id, scope)
	if err != nil {
		p.auditKB(c, "scope-set", "error", map[string]any{"document_id": id, "error": p.redactError(err)})
		return p.replyText(c, "更新知识库文档 scope 失败："+p.redactError(err))
	}
	normalized := formatDocumentScope(doc.Scope, p.kbPolicyVisibility())
	p.auditKB(c, "scope-set", "ok", map[string]any{
		"document_id":    doc.ID,
		"scope":          normalized,
		"schema_version": doc.SchemaVersion,
	})
	return p.replyText(c, fmt.Sprintf("已更新文档 scope：%s（%s）", doc.ID, normalized))
}

func (p *Plugin) handleKBScopeDelete(c *engine.Context, args []string) error {
	if len(args) != 1 {
		p.auditKB(c, "scope-delete", "error", map[string]any{"error": "usage"})
		return p.replyText(c, "用法：/ai kb scope delete <id>")
	}
	id := strings.TrimSpace(args[0])
	if id == "" {
		p.auditKB(c, "scope-delete", "error", map[string]any{"error": "empty id"})
		return p.replyText(c, "文档 ID 不能为空。")
	}
	doc, err := p.kb.DeleteDocumentScope(c.Context(), id)
	if err != nil {
		p.auditKB(c, "scope-delete", "error", map[string]any{"document_id": id, "error": p.redactError(err)})
		return p.replyText(c, "删除知识库文档 scope 失败："+p.redactError(err))
	}
	effective := formatDocumentScope(nil, p.kbPolicyVisibility())
	p.auditKB(c, "scope-delete", "ok", map[string]any{
		"document_id":     doc.ID,
		"scope":           "default",
		"effective_scope": effective,
		"schema_version":  doc.SchemaVersion,
	})
	return p.replyText(c, fmt.Sprintf("已删除文档 scope：%s（恢复默认可见性：%s）", doc.ID, effective))
}

func (p *Plugin) handleKBScopeMigrate(c *engine.Context, args []string) error {
	opts := coreai.ScopeMigrationOptions{}
	for _, raw := range args {
		value := strings.ToLower(strings.TrimSpace(raw))
		if value == "" {
			continue
		}
		if value == "dry-run" || value == "--dry-run" || value == "dryrun" {
			opts.DryRun = true
			continue
		}
		limit, err := strconv.Atoi(value)
		if err != nil || limit < 0 {
			p.auditKB(c, "scope-migrate", "error", map[string]any{"error": "invalid limit"})
			return p.replyText(c, "用法：/ai kb scope migrate [limit] [dry-run]")
		}
		opts.Limit = limit
	}
	result, err := p.kb.MigrateScopes(c.Context(), opts)
	meta := map[string]any{
		"scanned":   result.Scanned,
		"migrated":  result.Migrated,
		"unchanged": result.Unchanged,
		"skipped":   result.Skipped,
		"remaining": result.Remaining,
		"dry_run":   result.DryRun,
	}
	if err != nil {
		meta["error"] = p.redactError(err)
		p.auditKB(c, "scope-migrate", "error", meta)
		return p.replyText(c, "迁移知识库 scope 失败："+p.redactError(err))
	}
	if len(result.IDs) > 0 {
		ids := result.IDs
		truncated := false
		const auditIDLimit = 20
		if len(ids) > auditIDLimit {
			ids = ids[:auditIDLimit]
			truncated = true
		}
		meta["ids"] = append([]string(nil), ids...)
		meta["ids_truncated"] = truncated
	}
	p.auditKB(c, "scope-migrate", "ok", meta)
	reply := fmt.Sprintf("知识库 scope 迁移：扫描=%d 迁移=%d 未变=%d 跳过=%d 剩余=%d",
		result.Scanned, result.Migrated, result.Unchanged, result.Skipped, result.Remaining)
	if result.DryRun {
		reply += "（dry-run，未写入）"
	}
	return p.replyText(c, reply)
}

// rawKBScopePayload 从原始消息正文中截取 `/ai kb scope set <id> <json>` 的
// JSON 载荷，避免命令分词器剥离引号或压缩空白；无法截取时回退到 args 拼接。
func rawKBScopePayload(c *engine.Context, args []string) string {
	if c != nil {
		content := strings.TrimSpace(event.Content(c.Event()))
		if payload, ok := rawCommandRemainder(content, 5); ok {
			trimmed := strings.TrimSpace(payload)
			if strings.HasPrefix(trimmed, "{") {
				return trimmed
			}
		}
	}
	return strings.TrimSpace(strings.Join(args, " "))
}

func formatDocumentScope(scope *coreai.DocumentScope, fallback coreai.ScopeVisibility) string {
	if scope == nil {
		if fallback == "" {
			fallback = coreai.ScopeVisibilityPublic
		}
		return coreai.DocumentScope{Visibility: fallback}.Format()
	}
	if strings.TrimSpace(string(scope.Visibility)) == "" {
		effective := *scope
		effective.Visibility = fallback
		return effective.Format()
	}
	return scope.Format()
}

func formatKBStats(stats coreai.KnowledgeStats) string {
	var b strings.Builder
	fmt.Fprintf(&b, "documents=%d chunks=%d\n", stats.Documents, stats.Chunks)
	fmt.Fprintf(&b, "index_state=%s index_version=%d generation=%s bytes=%d corrupt=%d stale_documents=%d\n",
		stats.IndexState, stats.IndexVersion, stats.IndexGeneration, stats.IndexBytes, stats.IndexCorrupt, stats.StaleDocuments)
	fmt.Fprintf(&b, "embedding_provider=%s embedding_model=%s dimension=%d\n",
		stats.EmbeddingProvider, stats.EmbeddingModel, stats.EmbeddingDimension)
	fmt.Fprintf(&b, "retrieval_mode=%s last_retrieval_mode=%s\n", stats.RetrievalMode, stats.LastRetrievalMode)
	fmt.Fprintf(&b, "queries=%d hybrid_queries=%d fallbacks=%d last_fallback_reason=%s\n",
		stats.Queries, stats.HybridQueries, stats.Fallbacks, stats.LastFallbackReason)
	fmt.Fprintf(&b, "ingestions=%d deletes=%d reindexes=%d\n", stats.Ingestions, stats.Deletes, stats.Reindexes)
	fmt.Fprintf(&b, "scoped_queries=%d scope_denied_documents=%d\n", stats.ScopedQueries, stats.ScopeDenied)
	fmt.Fprintf(&b, "last_query_latency_ms=%.3f avg_query_latency_ms=%.3f\n",
		stats.LastQueryLatencyMS, stats.AvgQueryLatencyMS)
	return strings.TrimSpace(b.String())
}

func (p *Plugin) auditKB(c *engine.Context, subcommand, status string, meta map[string]any) {
	if p == nil || p.audit == nil || c == nil {
		return
	}
	ev := c.Event()
	recordMeta := make(map[string]any, len(meta)+2)
	recordMeta["subcommand"] = subcommand
	recordMeta["status"] = status
	for key, value := range meta {
		recordMeta[key] = p.redactAuditValue(value)
	}
	now := time.Now()
	if p.now != nil {
		now = p.now()
	}
	p.audit(plugin.AuditRecord{
		Time:    now.UTC(),
		UserID:  ev.Sender.ID,
		ChatID:  ev.Chat.ID,
		Action:  "ai.kb",
		Content: subcommand,
		Account: ev.AccountRef().Key(),
		Meta:    recordMeta,
	})
}

// PluginStats 实现 plugin.StatsProvider：暴露知识库文档/块计数、索引状态、
// 查询/回退计数与延迟；仅读取本地 state，不发起网络请求、不包含密钥。
func (p *Plugin) PluginStats() plugin.Stats {
	stats := plugin.Stats{Healthy: true}
	if p == nil || p.kb == nil {
		stats.Healthy = false
		stats.State = "unavailable"
		return stats
	}
	kbStats, err := p.kb.Stats(context.Background())
	if err != nil {
		stats.Healthy = false
		stats.State = "error"
		stats.Metrics = map[string]float64{"kb_stats_error": 1}
		return stats
	}
	stats.State = kbStats.IndexState
	switch kbStats.IndexState {
	case coreai.IndexStateCorrupt, coreai.IndexStateIncompatible:
		stats.Healthy = false
	}
	fallbackFlag := 0.0
	if kbStats.Fallbacks > 0 {
		fallbackFlag = 1
	}
	metrics := map[string]float64{
		"kb_documents":              float64(kbStats.Documents),
		"kb_chunks":                 float64(kbStats.Chunks),
		"kb_index_bytes":            float64(kbStats.IndexBytes),
		"kb_index_corrupt":          float64(kbStats.IndexCorrupt),
		"kb_stale_documents":        float64(kbStats.StaleDocuments),
		"kb_embedding_dimension":    float64(kbStats.EmbeddingDimension),
		"kb_queries":                float64(kbStats.Queries),
		"kb_hybrid_queries":         float64(kbStats.HybridQueries),
		"kb_fallbacks":              float64(kbStats.Fallbacks),
		"kb_has_fallback":           fallbackFlag,
		"kb_ingestions":             float64(kbStats.Ingestions),
		"kb_deletes":                float64(kbStats.Deletes),
		"kb_reindexes":              float64(kbStats.Reindexes),
		"kb_scoped_queries":         float64(kbStats.ScopedQueries),
		"kb_scope_denied_documents": float64(kbStats.ScopeDenied),
		"kb_last_query_latency_ms":  kbStats.LastQueryLatencyMS,
		"kb_avg_query_latency_ms":   kbStats.AvgQueryLatencyMS,
	}
	p.addSessionMetrics(metrics)
	stats.Metrics = metrics
	return stats
}

// addSessionMetrics 填充 #434 会话记忆/策略/预算指标；不包含会话内容、密钥
// 或高基数 chat 标签，存储读取失败只降级为错误计数。
func (p *Plugin) addSessionMetrics(metrics map[string]float64) {
	if p == nil || metrics == nil {
		return
	}
	if p.sessionCfg.enabled {
		metrics["session_enabled"] = 1
	}
	metrics["session_storage_errors"] = float64(p.metrics.storageErrors.Load())
	metrics["session_corrupt_records"] = float64(p.metrics.corruptRecords.Load())
	metrics["session_corrupt_policies"] = float64(p.metrics.corruptPolicies.Load())
	metrics["session_corrupt_budgets"] = float64(p.metrics.corruptBudgets.Load())
	metrics["session_resets"] = float64(p.metrics.resets.Load())
	metrics["session_undos"] = float64(p.metrics.undos.Load())
	metrics["session_retries"] = float64(p.metrics.retries.Load())
	metrics["session_stops"] = float64(p.metrics.stops.Load())
	metrics["session_summaries"] = float64(p.metrics.summaries.Load())
	metrics["session_commands"] = float64(p.metrics.sessionCommands())
	metrics["budget_denied"] = float64(p.metrics.budgetDenied.Load())
	metrics["rate_limited"] = float64(p.metrics.rateLimited.Load())
	metrics["model_override_rejected"] = float64(p.metrics.modelRejected.Load())
	metrics["session_cleanup_runs"] = float64(p.metrics.cleanupRuns.Load())
	metrics["session_cleanup_deleted"] = float64(p.metrics.cleanupDeleted.Load())
	metrics["session_cleanup_released_pending"] = float64(p.metrics.cleanupReleased.Load())
	metrics["approvals_expired"] = float64(p.metrics.approvalsExpired.Load())
	metrics["budget_settled_after_expiry"] = float64(p.metrics.budgetSettledExpired.Load())
	metrics["policy_updates"] = float64(p.metrics.policyUpdates.Load())
	metrics["session_allowed_models"] = float64(len(p.sessionCfg.allowedModels))
	ctx := context.Background()
	if p.sessions != nil {
		if sessStats, err := p.sessions.Stats(ctx); err == nil {
			metrics["session_chats"] = float64(sessStats.Chats)
			metrics["session_messages"] = float64(sessStats.Entries)
			metrics["session_corrupt_chats"] = float64(sessStats.Corrupt)
		} else {
			metrics["session_stats_error"] = 1
		}
	}
	if p.policies != nil {
		if count, corrupt, err := p.policies.Stats(ctx); err == nil {
			metrics["session_policies"] = float64(count)
			metrics["session_corrupt_policy_records"] = float64(corrupt)
		} else {
			metrics["session_stats_error"] = 1
		}
	}
	if p.budgets != nil {
		if count, corrupt, err := p.budgets.Stats(ctx); err == nil {
			metrics["session_budgets"] = float64(count)
			metrics["session_corrupt_budget_records"] = float64(corrupt)
		} else {
			metrics["session_stats_error"] = 1
		}
	}
	metrics["account_quota_denied"] = float64(p.metrics.quotaDenied.Load())
	metrics["account_quota_overrun"] = float64(p.metrics.quotaOverrun.Load())
	metrics["account_quota_storage_errors"] = float64(p.metrics.quotaStorageErrors.Load())
	metrics["account_quota_corrupt_records"] = float64(p.metrics.quotaCorrupt.Load())
	metrics["account_quota_settled_after_expiry"] = float64(p.metrics.quotaSettledExpired.Load())
	metrics["account_quota_cleanup_released_pending"] = float64(p.metrics.quotaCleanupReleased.Load())
	metrics["account_quota_updates"] = float64(p.metrics.quotaUpdates.Load())
	if p.quotaCfg.Enabled {
		metrics["account_quota_enabled"] = 1
	}
	if p.quotas != nil {
		if status, err := p.quotas.Snapshot(ctx); err == nil {
			metrics["account_quota_max_tokens"] = float64(status.Policy.MaxTokens)
			metrics["account_quota_max_cost"] = status.Policy.MaxCost
			metrics["account_quota_max_requests"] = float64(status.Policy.MaxRequests)
			metrics["account_quota_max_tool_calls"] = float64(status.Policy.MaxToolCalls)
			metrics["account_quota_tokens_used"] = float64(status.Usage.TokensUsed)
			metrics["account_quota_cost_used"] = status.Usage.CostUsed
			metrics["account_quota_requests_used"] = float64(status.Usage.RequestsUsed)
			metrics["account_quota_tool_calls_used"] = float64(status.Usage.ToolCallsUsed)
			metrics["account_quota_pending_reservations"] = float64(status.Usage.PendingCount)
		} else {
			metrics["account_quota_stats_error"] = 1
		}
	}
}
