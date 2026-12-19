package ai

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func lastAudit(audits []plugin.AuditRecord, subcommand string) (plugin.AuditRecord, bool) {
	for _, audit := range slices.Backward(audits) {
		if audit.Action == "ai.kb" && audit.Meta["subcommand"] == subcommand {
			return audit, true
		}
	}
	return plugin.AuditRecord{}, false
}

func TestAIKBCommandsAuditPermissionsAndBounds(t *testing.T) {
	kbCfg := map[string]any{
		"chunk":     map[string]any{"max_runes": 64, "overlap_runes": 8, "max_chunks": 32},
		"retrieval": map[string]any{"mode": "auto", "lexical_weight": 0.5, "vector_weight": 0.5},
		"embedding": map[string]any{"provider": "fake", "model": "test-fake", "dimension": 16},
		"index":     map[string]any{"backend": "state"},
	}
	eng, host, em, p := startAIHost(t, map[string]any{
		"provider": "echo",
		"stream":   false,
		"kb":       kbCfg,
	}, nil)
	var audits []plugin.AuditRecord
	p.audit = func(record plugin.AuditRecord) { audits = append(audits, record) }

	processEvent(t, eng, em, aiEvent("kb-add-1", "g", "admin", "/ai kb add Notes alpha beta gamma"))
	if reply := em.text(); !strings.Contains(reply, "已写入知识库") {
		t.Fatalf("add reply = %q", reply)
	}
	addAudit, ok := lastAudit(audits, "add")
	if !ok || addAudit.Meta["status"] != "ok" || addAudit.Account == "" {
		t.Fatalf("add audit = %+v (ok=%v)", addAudit, ok)
	}
	notesID, _ := addAudit.Meta["document_id"].(string)
	if notesID == "" {
		t.Fatalf("add audit missing document id: %+v", addAudit)
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("kb-add-2", "g", "admin", "/ai kb add Guides delta epsilon"))
	if reply := em.text(); !strings.Contains(reply, "已写入知识库") {
		t.Fatalf("add second reply = %q", reply)
	}

	// list 输出和参数有界。
	em.reset()
	processEvent(t, eng, em, aiEvent("kb-list", "g", "admin", "/ai kb list 1 0"))
	listReply := em.text()
	if !strings.Contains(listReply, "共 2 篇") || strings.Count(listReply, "\n- ") != 1 {
		t.Fatalf("bounded list reply = %q", listReply)
	}
	listAudit, ok := lastAudit(audits, "list")
	if !ok || listAudit.Meta["total"] != 2 || listAudit.Meta["shown"] != 1 || listAudit.Meta["limit"] != 1 {
		t.Fatalf("list audit = %+v", listAudit)
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("kb-list-bad", "g", "admin", "/ai kb list -1"))
	if reply := em.text(); !strings.Contains(reply, "limit 必须是非负整数") {
		t.Fatalf("invalid list reply = %q", reply)
	}
	if a, ok := lastAudit(audits, "list"); !ok || a.Meta["status"] != "error" {
		t.Fatalf("invalid list audit = %+v", a)
	}

	// stats 暴露文档/块计数、索引状态与嵌入元数据。
	em.reset()
	processEvent(t, eng, em, aiEvent("kb-stats", "g", "admin", "/ai kb stats"))
	statsReply := em.text()
	for _, want := range []string{"documents=2", "chunks=", "index_state=ready", "embedding_provider=fake", "embedding_model=test-fake", "dimension=16", "queries=0"} {
		if !strings.Contains(statsReply, want) {
			t.Fatalf("stats reply missing %q: %q", want, statsReply)
		}
	}
	if a, ok := lastAudit(audits, "stats"); !ok || a.Meta["status"] != "ok" || a.Meta["documents"] != 2 {
		t.Fatalf("stats audit = %+v", a)
	}

	// 混合查询 + 审计。
	em.reset()
	processEvent(t, eng, em, aiEvent("kb-query", "g", "admin", "/ai kb query alpha"))
	if reply := em.text(); !strings.Contains(reply, "Notes") {
		t.Fatalf("query reply = %q", reply)
	}
	queryAudit, ok := lastAudit(audits, "query")
	if !ok || queryAudit.Meta["status"] != "ok" || queryAudit.Meta["mode"] != "hybrid" {
		t.Fatalf("query audit = %+v", queryAudit)
	}

	// delete 后文档与索引不可见。
	em.reset()
	processEvent(t, eng, em, aiEvent("kb-del", "g", "admin", "/ai kb delete "+notesID))
	if reply := em.text(); !strings.Contains(reply, "已删除知识库文档") {
		t.Fatalf("delete reply = %q", reply)
	}
	if _, err := p.kb.Get(context.Background(), notesID); err == nil {
		t.Fatal("deleted document still readable")
	}
	if a, ok := lastAudit(audits, "delete"); !ok || a.Meta["status"] != "ok" || a.Meta["document_id"] != notesID {
		t.Fatalf("delete audit = %+v", a)
	}

	// reindex 重建索引并输出统计。
	em.reset()
	processEvent(t, eng, em, aiEvent("kb-reindex", "g", "admin", "/ai kb reindex"))
	if reply := em.text(); !strings.Contains(reply, "知识库索引已重建") || !strings.Contains(reply, "index_state=ready") {
		t.Fatalf("reindex reply = %q", reply)
	}
	if a, ok := lastAudit(audits, "reindex"); !ok || a.Meta["status"] != "ok" {
		t.Fatalf("reindex audit = %+v", a)
	}

	// v1 JSON 导入兼容且幂等。
	v1Payload := `[{"id":"v1-doc","source":"legacy.md","heading":"Legacy","content":"legacy alpha beta","hash":"h1","updated_at":1700000000}]`
	em.reset()
	processEvent(t, eng, em, aiEvent("kb-import-v1", "g", "admin", "/ai kb import "+v1Payload))
	if reply := em.text(); !strings.Contains(reply, "已导入 1 篇") {
		t.Fatalf("v1 import reply = %q", reply)
	}
	v1Doc, err := p.kb.Get(context.Background(), "v1-doc")
	if err != nil || v1Doc.Title != "Legacy" || v1Doc.Metadata["source"] != "legacy.md" {
		t.Fatalf("v1 imported doc = %+v, %v", v1Doc, err)
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("kb-import-v1-repeat", "g", "admin", "/ai kb import "+v1Payload))
	if reply := em.text(); !strings.Contains(reply, "已导入 1 篇") {
		t.Fatalf("repeat v1 import reply = %q", reply)
	}
	if count, err := p.kb.Count(context.Background()); err != nil || count != 2 {
		t.Fatalf("count after repeated import = %d, %v; want 2", count, err)
	}
	if a, ok := lastAudit(audits, "import"); !ok || a.Meta["status"] != "ok" || a.Meta["imported"] != 1 {
		t.Fatalf("import audit = %+v", a)
	}

	// 显式格式（Markdown）导入保留原始 JSON 引号与内部空白。
	mdPayload := `{"id":"md-doc","title":"MD Guide","format":"markdown","content":"# Intro\nhello  markdown world\n## Details\nmore text"}`
	em.reset()
	processEvent(t, eng, em, aiEvent("kb-import-md", "g", "admin", "/ai kb import "+mdPayload))
	if reply := em.text(); !strings.Contains(reply, "已导入 1 篇文档：md-doc") {
		t.Fatalf("markdown import reply = %q", reply)
	}
	mdDoc, err := p.kb.Get(context.Background(), "md-doc")
	if err != nil || mdDoc.Format != string(coreai.FormatMarkdown) || !strings.Contains(mdDoc.Text, "hello  markdown world") {
		t.Fatalf("markdown doc = %+v, %v", mdDoc, err)
	}
	chunks, err := p.kb.Chunks(context.Background(), "md-doc")
	if err != nil || len(chunks) < 2 || chunks[0].Metadata["heading"] == "" {
		t.Fatalf("markdown chunks = %+v, %v", chunks, err)
	}

	// 非法/超大导入返回清晰错误并审计。
	em.reset()
	processEvent(t, eng, em, aiEvent("kb-import-bad", "g", "admin", "/ai kb import not-json"))
	if reply := em.text(); !strings.Contains(reply, "导入知识库失败") {
		t.Fatalf("invalid import reply = %q", reply)
	}
	if a, ok := lastAudit(audits, "import"); !ok || a.Meta["status"] != "error" {
		t.Fatalf("invalid import audit = %+v", a)
	}
	em.reset()
	huge := `{"title":"huge","content":"` + strings.Repeat("x", coreai.MaxIngestBytes+1) + `"}`
	processEvent(t, eng, em, aiEvent("kb-import-huge", "g", "admin", "/ai kb import "+huge))
	if reply := em.text(); !strings.Contains(reply, "导入内容过大") {
		t.Fatalf("oversize import reply = %q", reply)
	}

	// 非管理员被拒绝并记录 denied 审计。
	em.reset()
	processEvent(t, eng, em, aiEvent("kb-denied", "g", "u", "/ai kb list"))
	if reply := em.text(); !strings.Contains(reply, "权限不足") {
		t.Fatalf("denied reply = %q", reply)
	}
	deniedAudit, ok := lastAudit(audits, "list")
	if !ok || deniedAudit.Meta["status"] != "denied" || deniedAudit.UserID != "u" {
		t.Fatalf("denied audit = %+v", deniedAudit)
	}

	// /ai status 与 plugin.Host.PluginStats 暴露知识库指标。
	em.reset()
	processEvent(t, eng, em, aiEvent("kb-status", "g", "admin", "/ai status"))
	statusReply := em.text()
	for _, want := range []string{"kb_documents=3", "kb_index_state=", "kb_embedding=fake/test-fake"} {
		if !strings.Contains(statusReply, want) {
			t.Fatalf("status reply missing %q: %q", want, statusReply)
		}
	}
	stats := p.PluginStats()
	if !stats.Healthy || stats.State == "" || stats.Metrics["kb_documents"] != 3 || stats.Metrics["kb_chunks"] == 0 {
		t.Fatalf("PluginStats = %+v", stats)
	}
	var hostAI *plugin.Stats
	for _, item := range host.PluginStats() {
		if item.Plugin == "ai" {
			hostAI = &item
			break
		}
	}
	if hostAI == nil || hostAI.Account.Account != "a" || hostAI.Metrics["kb_documents"] != 3 {
		t.Fatalf("Host.PluginStats ai = %+v", hostAI)
	}
	if p.KnowledgeBase() != p.kb {
		t.Fatal("KnowledgeBase getter mismatch")
	}
}

func TestAIKBEmbeddingFailureFallbackAndSecretRedaction(t *testing.T) {
	const embedSecret = "sk-EMBED-SECRET-SENTINEL-42"
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"message":"invalid key `+embedSecret+`"}}`)
	}))
	t.Cleanup(server.Close)
	embeddingCfg := map[string]any{
		"provider": "openai",
		"model":    "embed-test",
		"api_key":  embedSecret,
		"base_url": server.URL,
		"timeout":  "2s",
	}
	eng, _, em, p, logs := startAISecurityHost(t, map[string]any{
		"provider": "echo",
		"stream":   false,
		"kb":       map[string]any{"embedding": embeddingCfg},
	}, nil)
	var audits []plugin.AuditRecord
	p.audit = func(record plugin.AuditRecord) { audits = append(audits, record) }

	em.reset()
	processEvent(t, eng, em, aiEvent("embed-fallback-add", "g", "admin", "/ai kb add Notes alpha beta"))
	addReply := em.text()
	if !strings.Contains(addReply, "已写入知识库") || !strings.Contains(addReply, "关键词模式") {
		t.Fatalf("fallback add reply = %q", addReply)
	}
	if addAudit, ok := lastAudit(audits, "add"); !ok || addAudit.Meta["embedding_fallback"] != true {
		t.Fatalf("fallback add audit = %+v", addAudit)
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("embed-fallback-query", "g", "admin", "/ai kb query alpha"))
	if reply := em.text(); !strings.Contains(reply, "Notes") {
		t.Fatalf("fallback query reply = %q", reply)
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("embed-fallback-stats", "g", "admin", "/ai kb stats"))
	statsReply := em.text()
	for _, want := range []string{"index_state=degraded", "last_fallback_reason=index_no_vectors", "fallbacks=1"} {
		if !strings.Contains(statsReply, want) {
			t.Fatalf("fallback stats missing %q: %q", want, statsReply)
		}
	}
	processEvent(t, eng, em, aiEvent("embed-fallback-status", "g", "admin", "/ai status"))
	combined := addReply + statsReply + em.text() + logs.String()
	for _, record := range audits {
		combined += record.Content
		if errText, ok := record.Meta["error"].(string); ok {
			combined += " " + errText
		}
	}
	if strings.Contains(combined, embedSecret) {
		t.Fatalf("embedding api key leaked: %q", combined)
	}
	if hits.Load() == 0 {
		t.Fatal("embedding provider was never called")
	}

	// on_error=fail：摄入失败、旧文档保持不变（此处尚未写入）并返回脱敏错误。
	failCfg := map[string]any{
		"provider": "openai",
		"model":    "embed-test",
		"api_key":  embedSecret,
		"base_url": server.URL,
		"timeout":  "2s",
		"on_error": "fail",
	}
	eng2, _, em2, p2 := startAIHost(t, map[string]any{
		"provider": "echo",
		"stream":   false,
		"kb":       map[string]any{"embedding": failCfg},
	}, nil)
	var audits2 []plugin.AuditRecord
	p2.audit = func(record plugin.AuditRecord) { audits2 = append(audits2, record) }
	processEvent(t, eng2, em2, aiEvent("embed-fail-add", "g", "admin", "/ai kb add Notes alpha beta"))
	reply := em2.text()
	if !strings.Contains(reply, "写入知识库失败") || strings.Contains(reply, embedSecret) {
		t.Fatalf("fail-mode add reply = %q", reply)
	}
	if count, err := p2.kb.Count(context.Background()); err != nil || count != 0 {
		t.Fatalf("fail-mode count = %d, %v; want 0", count, err)
	}
	if a, ok := lastAudit(audits2, "add"); !ok || a.Meta["status"] != "error" || strings.Contains(a.Meta["error"].(string), embedSecret) {
		t.Fatalf("fail-mode add audit = %+v", a)
	}
}

func TestAIKBOpenAIEmbeddingHybridIntegration(t *testing.T) {
	const apiKey = "sk-OPENAI-EMBED-KEY-7"
	var authSeen atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/embeddings" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") == "Bearer "+apiKey {
			authSeen.Store(true)
		}
		var req struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		body, _ := io.ReadAll(r.Body)
		if err := jsonx.Unmarshal(body, &req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		data := make([]map[string]any, 0, len(req.Input))
		for i, text := range req.Input {
			vec := []float64{0, 1, 0}
			if strings.Contains(strings.ToLower(text), "alpha") {
				vec = []float64{1, 0, 0}
			}
			data = append(data, map[string]any{"index": i, "embedding": vec, "model": req.Model})
		}
		raw, _ := jsonx.Marshal(map[string]any{"model": req.Model, "data": data})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	}))
	t.Cleanup(server.Close)

	eng, _, em, p := startAIHost(t, map[string]any{
		"provider": "echo",
		"stream":   false,
		"kb": map[string]any{
			"embedding": map[string]any{
				"provider":  "openai",
				"model":     "embed-test",
				"api_key":   apiKey,
				"base_url":  server.URL,
				"dimension": 3,
				"timeout":   "2s",
			},
			"retrieval": map[string]any{"mode": "hybrid", "lexical_weight": 0.2, "vector_weight": 1.0},
		},
	}, nil)
	processEvent(t, eng, em, aiEvent("openai-add-a", "g", "admin", "/ai kb add A alpha beta"))
	em.reset()
	processEvent(t, eng, em, aiEvent("openai-add-b", "g", "admin", "/ai kb add B gamma delta"))
	em.reset()
	processEvent(t, eng, em, aiEvent("openai-query", "g", "admin", "/ai kb query alpha"))
	reply := em.text()
	if !strings.Contains(reply, "[1] A") {
		t.Fatalf("hybrid query reply = %q", reply)
	}
	if !authSeen.Load() {
		t.Fatal("embedding endpoint did not receive Authorization header")
	}
	stats, err := p.kb.Stats(context.Background())
	if err != nil || stats.IndexState != coreai.IndexStateReady || stats.EmbeddingProvider != "openai" ||
		stats.EmbeddingModel != "embed-test" || stats.EmbeddingDimension != 3 || stats.HybridQueries == 0 || stats.Fallbacks != 0 {
		t.Fatalf("stats = %+v, %v", stats, err)
	}
}

func TestAIKBEmbeddingOfflineReplayDisablesOpenAI(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	eng, _, em, p := startAIHost(t, map[string]any{
		"provider": "echo",
		"stream":   false,
		"kb": map[string]any{
			"embedding": map[string]any{
				"provider": "openai",
				"model":    "embed-test",
				"api_key":  "sk-offline-key",
				"base_url": server.URL,
			},
		},
	}, map[string]any{plugin.ServiceOffline: true})
	processEvent(t, eng, em, aiEvent("offline-add", "g", "admin", "/ai kb add Notes alpha beta"))
	em.reset()
	processEvent(t, eng, em, aiEvent("offline-query", "g", "admin", "/ai kb query alpha"))
	if reply := em.text(); !strings.Contains(reply, "Notes") {
		t.Fatalf("offline query reply = %q", reply)
	}
	if hits.Load() != 0 {
		t.Fatalf("offline replay contacted embedding endpoint %d times", hits.Load())
	}
	stats, err := p.kb.Stats(context.Background())
	if err != nil || stats.EmbeddingProvider != "none" || stats.IndexState != coreai.IndexStateKeywordOnly {
		t.Fatalf("offline stats = %+v, %v", stats, err)
	}
}
