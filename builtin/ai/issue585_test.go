package ai

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/leaktest"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

type fakeMCPPrimitiveServer struct {
	mu sync.Mutex

	session   string
	initCount int

	tools     []coreai.MCPTool
	resources []coreai.MCPResource
	templates []coreai.MCPResourceTemplate
	prompts   []coreai.MCPPrompt

	resourceTexts map[string]string
	promptTexts   map[string]string
	readCalls     []string
	promptCalls   []string

	failResourcesList bool
	failPromptsList   bool
	invalidateRead    bool
	blockRead         bool

	watchReady chan struct{}
	watchEnded chan struct{}
	notifyCh   chan string
	readEnter  chan struct{}

	readInFlight    atomic.Int32
	maxReadInFlight atomic.Int32
}

func newFakeMCPPrimitiveServer() *fakeMCPPrimitiveServer {
	return &fakeMCPPrimitiveServer{
		resourceTexts: map[string]string{},
		promptTexts:   map[string]string{},
		watchReady:    make(chan struct{}, 8),
		watchEnded:    make(chan struct{}, 8),
		notifyCh:      make(chan string, 8),
		readEnter:     make(chan struct{}, 4),
	}
}

func (s *fakeMCPPrimitiveServer) setResources(items ...coreai.MCPResource) {
	s.mu.Lock()
	s.resources = append([]coreai.MCPResource(nil), items...)
	s.mu.Unlock()
}

func (s *fakeMCPPrimitiveServer) setTemplates(items ...coreai.MCPResourceTemplate) {
	s.mu.Lock()
	s.templates = append([]coreai.MCPResourceTemplate(nil), items...)
	s.mu.Unlock()
}

func (s *fakeMCPPrimitiveServer) setPrompts(items ...coreai.MCPPrompt) {
	s.mu.Lock()
	s.prompts = append([]coreai.MCPPrompt(nil), items...)
	s.mu.Unlock()
}

func (s *fakeMCPPrimitiveServer) setFailResourcesList(v bool) {
	s.mu.Lock()
	s.failResourcesList = v
	s.mu.Unlock()
}

func (s *fakeMCPPrimitiveServer) setFailPromptsList(v bool) {
	s.mu.Lock()
	s.failPromptsList = v
	s.mu.Unlock()
}

func (s *fakeMCPPrimitiveServer) setInvalidateRead(v bool) {
	s.mu.Lock()
	s.invalidateRead = v
	s.mu.Unlock()
}

func (s *fakeMCPPrimitiveServer) setBlockRead(v bool) {
	s.mu.Lock()
	s.blockRead = v
	s.mu.Unlock()
}

func (s *fakeMCPPrimitiveServer) snapshotCounts() (initCount, readCalls, promptCalls int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.initCount, len(s.readCalls), len(s.promptCalls)
}

func (s *fakeMCPPrimitiveServer) lastReadCall() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.readCalls) == 0 {
		return ""
	}
	return s.readCalls[len(s.readCalls)-1]
}

func (s *fakeMCPPrimitiveServer) lastPromptCall() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.promptCalls) == 0 {
		return ""
	}
	return s.promptCalls[len(s.promptCalls)-1]
}

func (s *fakeMCPPrimitiveServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		if r.Header.Get("Mcp-Session-Id") == "" || !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
			http.Error(w, "missing session/accept", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case s.watchReady <- struct{}{}:
		default:
		}
		for {
			select {
			case method := <-s.notifyCh:
				_, _ = fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":%q}\n\n", method)
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
			case <-r.Context().Done():
				select {
				case s.watchEnded <- struct{}{}:
				default:
				}
				return
			}
		}
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	raw, _ := io.ReadAll(r.Body)
	var req struct {
		ID     int64          `json:"id"`
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	if err := jsonx.Unmarshal(raw, &req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	switch req.Method {
	case "initialize":
		s.mu.Lock()
		s.initCount++
		s.session = fmt.Sprintf("sess-%d", s.initCount)
		session := s.session
		s.mu.Unlock()
		w.Header().Set("Mcp-Session-Id", session)
		writeTestRPC(w, req.ID, map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities": map[string]any{
				"tools":     map[string]any{},
				"resources": map[string]any{},
				"prompts":   map[string]any{},
			},
			"serverInfo": map[string]any{"name": "primitive-fake", "version": "1"},
		}, nil)
		return
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
		return
	}
	s.mu.Lock()
	validSession := s.session != "" && r.Header.Get("Mcp-Session-Id") == s.session
	s.mu.Unlock()
	if !validSession {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","error":{"code":-32001,"message":"session expired"}}`)
		return
	}
	switch req.Method {
	case "tools/list":
		s.mu.Lock()
		tools := append([]coreai.MCPTool(nil), s.tools...)
		s.mu.Unlock()
		items := make([]map[string]any, 0, len(tools))
		for _, tool := range tools {
			items = append(items, map[string]any{
				"name": tool.Name, "description": tool.Description, "inputSchema": tool.InputSchema,
			})
		}
		writeTestRPC(w, req.ID, map[string]any{"tools": items}, nil)
	case "tools/call":
		name, _ := req.Params["name"].(string)
		writeTestRPC(w, req.ID, map[string]any{
			"content": []any{map[string]any{"type": "text", "text": "remote:" + name}},
		}, nil)
	case "resources/list":
		s.mu.Lock()
		if s.failResourcesList {
			s.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","error":{"code":-32000,"message":"resources list failed"}}`)
			return
		}
		resources := append([]coreai.MCPResource(nil), s.resources...)
		s.mu.Unlock()
		writeTestRPC(w, req.ID, map[string]any{"resources": resources}, nil)
	case "resources/templates/list":
		s.mu.Lock()
		if s.failResourcesList {
			s.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","error":{"code":-32000,"message":"templates list failed"}}`)
			return
		}
		templates := append([]coreai.MCPResourceTemplate(nil), s.templates...)
		s.mu.Unlock()
		writeTestRPC(w, req.ID, map[string]any{"resourceTemplates": templates}, nil)
	case "resources/read":
		uri, _ := req.Params["uri"].(string)
		s.mu.Lock()
		s.readCalls = append(s.readCalls, uri)
		if s.invalidateRead {
			s.invalidateRead = false
			s.session = "expired"
			s.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","error":{"code":-32001,"message":"session expired"}}`)
			return
		}
		block := s.blockRead
		text := s.resourceTexts[uri]
		if text == "" {
			text = "resource-content:" + uri
		}
		s.mu.Unlock()
		if block {
			s.readEnter <- struct{}{}
			<-r.Context().Done()
			return
		}
		inflight := s.readInFlight.Add(1)
		for {
			max := s.maxReadInFlight.Load()
			if inflight <= max || s.maxReadInFlight.CompareAndSwap(max, inflight) {
				break
			}
		}
		defer s.readInFlight.Add(-1)
		writeTestRPC(w, req.ID, map[string]any{"contents": []any{
			map[string]any{"uri": uri, "mimeType": "text/plain", "text": text},
		}}, nil)
	case "prompts/list":
		s.mu.Lock()
		if s.failPromptsList {
			s.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","error":{"code":-32000,"message":"prompts list failed"}}`)
			return
		}
		prompts := append([]coreai.MCPPrompt(nil), s.prompts...)
		s.mu.Unlock()
		writeTestRPC(w, req.ID, map[string]any{"prompts": prompts}, nil)
	case "prompts/get":
		name, _ := req.Params["name"].(string)
		args, _ := req.Params["arguments"].(map[string]any)
		s.mu.Lock()
		s.promptCalls = append(s.promptCalls, name)
		text := s.promptTexts[name]
		if text == "" {
			text = "prompt:" + name
		}
		if topic, ok := args["topic"].(string); ok {
			text += " topic=" + topic
		}
		s.mu.Unlock()
		writeTestRPC(w, req.ID, map[string]any{
			"messages": []any{
				map[string]any{"role": "user", "content": map[string]any{"type": "text", "text": text}},
			},
		}, nil)
	default:
		writeTestRPC(w, req.ID, nil, map[string]any{"code": -32601, "message": "unknown method"})
	}
}

func waitMCPTestChannel(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s (deadlock guard)", what)
	}
}

func waitMCPRefreshMask(t *testing.T, ch <-chan mcpRefreshMask, want mcpRefreshMask) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case got := <-ch:
			if got&want == want {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for MCP refresh mask %d", want)
		}
	}
}

func primitiveMCPConfig(url string, secret string) map[string]any {
	return map[string]any{
		"provider": "echo",
		"stream":   false,
		"session":  map[string]any{"enabled": false, "cleanup_interval": "0s", "cost_per_1k_tokens": 0.01},
		"tools": map[string]any{
			"permissions": map[string]any{
				"mcp.srv.resource.guide": "ai.tool.custom.guide",
			},
		},
		"mcp": map[string]any{
			"reconnect": map[string]any{"enabled": true, "max_attempts": 2, "base_delay": "5ms", "max_delay": "10ms"},
			"servers": []any{
				map[string]any{
					"name":    "srv",
					"url":     url,
					"timeout": "2s",
					"headers": map[string]any{"Authorization": "Bearer " + secret},
					"resources": map[string]any{
						"allowed_schemes":   []any{"docs"},
						"allow":             []any{"docs://*"},
						"deny":              []any{"docs://blocked/*"},
						"allow_templates":   []any{"docs://docs/{id}"},
						"deny_templates":    []any{"docs://private/*"},
						"max_content_bytes": 65536,
						"max_lines":         50,
						"expose": []any{
							map[string]any{"name": "guide", "alias": "guide"},
							map[string]any{"uri": "docs://fixed", "alias": "fixed", "description": "fixed tool desc"},
							map[string]any{"uri": "docs://large", "alias": "large", "description": "large resource tool"},
						},
					},
					"prompts": map[string]any{
						"allow":             []any{"summarize", "plan-*", "huge"},
						"deny":              []any{"plan-danger"},
						"max_content_bytes": 4096,
						"max_lines":         50,
						"max_arguments":     3,
					},
				},
			},
		},
	}
}

func testPrimitivePrompts() []coreai.MCPPrompt {
	return []coreai.MCPPrompt{
		{Name: "summarize", Description: "summarize prompt", Arguments: []coreai.MCPPromptArgument{
			{Name: "topic", Required: true},
			{Name: "style"},
		}},
		{Name: "plan-ok"},
		{Name: "plan-danger"},
		{Name: "hidden"},
		{Name: "huge"},
	}
}

func testPrimitiveResources(secret string) []coreai.MCPResource {
	return []coreai.MCPResource{
		{URI: "docs://guide/v1", Name: "guide", Title: "Guide", Description: "guide desc " + secret, MIMEType: "text/plain", Size: 10},
		{URI: "docs://fixed", Name: "fixed"},
		{URI: "docs://large", Name: "large"},
		{URI: "docs://blocked/x", Name: "blocked"},
	}
}

func testPrimitiveTemplates() []coreai.MCPResourceTemplate {
	return []coreai.MCPResourceTemplate{
		{URITemplate: "docs://docs/{id}", Name: "docs"},
		{URITemplate: "docs://private/{id}", Name: "private"},
	}
}

func TestAIMCPResourceToolsPromptsExposurePermissionsPolicyAndAudit585(t *testing.T) {
	leaktest.Check(t)
	const secret = "ISSUE585-HEADER-SECRET"
	fake := newFakeMCPPrimitiveServer()
	fake.setResources(testPrimitiveResources(secret)...)
	fake.setTemplates(testPrimitiveTemplates()...)
	fake.setPrompts(testPrimitivePrompts()...)
	fake.resourceTexts["docs://guide/v1"] = "guide-content secret=" + secret
	fake.resourceTexts["docs://fixed"] = "fixed-content"
	fake.resourceTexts["docs://large"] = strings.Repeat("长", 20000)
	fake.promptTexts["summarize"] = "summarize-content secret=" + secret
	fake.promptTexts["huge"] = strings.Repeat("x", 5000)
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)

	eng, host, em, p, logs := startAISecurityHost(t, primitiveMCPConfig(server.URL, secret), nil)
	waitMCPTestChannel(t, fake.watchReady, "initial MCP watch stream")
	var auditMu sync.Mutex
	var audits []plugin.AuditRecord
	p.audit = func(rec plugin.AuditRecord) {
		auditMu.Lock()
		audits = append(audits, rec)
		auditMu.Unlock()
	}
	takeAudits := func() []plugin.AuditRecord {
		auditMu.Lock()
		defer auditMu.Unlock()
		out := append([]plugin.AuditRecord(nil), audits...)
		audits = nil
		return out
	}
	hasAudit := func(records []plugin.AuditRecord, action, content, status string) bool {
		for _, rec := range records {
			if rec.Action == action && rec.Content == content && rec.Meta["status"] == status {
				return true
			}
		}
		return false
	}

	// 默认仅 opt-in 暴露的资源工具被注册；deny 的 URI 与未暴露资源不注册。
	for _, want := range []string{"mcp.srv.resource.guide", "mcp.srv.resource.fixed", "mcp.srv.resource.large"} {
		if !p.registry.Has(want) {
			t.Fatalf("exposed resource tool %q missing: %+v", want, p.registry.List())
		}
	}
	if p.registry.Has("mcp.srv.resource.blocked") || p.registry.Has("mcp.srv.resource.hidden") {
		t.Fatalf("denied/unconfigured resource exposed: %+v", p.registry.List())
	}
	guideSpec, ok := toolByName(p.registry.List(), "mcp.srv.resource.guide")
	if !ok || guideSpec.Permission != "ai.tool.custom.guide" {
		t.Fatalf("guide tool spec = (%+v, %v), want permission override", guideSpec, ok)
	}
	fixedSpec, _ := toolByName(p.registry.List(), "mcp.srv.resource.fixed")
	if fixedSpec.Permission != "ai.tool.mcp%2Esrv.resource%2Efixed" {
		t.Fatalf("fixed tool default permission = %q", fixedSpec.Permission)
	}
	if strings.Contains(guideSpec.Description, secret) || !strings.Contains(guideSpec.Description, "[REDACTED]") {
		t.Fatalf("resource tool description not redacted: %q", guideSpec.Description)
	}
	runtime := p.mcpRuntimeByName("srv")
	if runtime == nil {
		t.Fatal("MCP runtime missing")
	}
	cachedResources, cachedTemplates := runtime.resourceSnapshot()
	if len(cachedResources) != 2 || cachedResources[0].URI != "docs://fixed" || cachedResources[1].URI != "docs://guide/v1" {
		// 客户端按 URI 排序；docs://fixed < docs://guide/v1，blocked/large? large 也在 allow 内，应按 URI 排序包含 large。
		// 仅断言 blocked 未进入缓存且允许资源存在。
		foundGuide, foundLarge, foundBlocked := false, false, false
		for _, res := range cachedResources {
			switch res.URI {
			case "docs://guide/v1":
				foundGuide = true
			case "docs://large":
				foundLarge = true
			case "docs://blocked/x":
				foundBlocked = true
			}
		}
		if !foundGuide || !foundLarge || foundBlocked {
			t.Fatalf("filtered resource cache = %+v", cachedResources)
		}
	}
	if len(cachedTemplates) != 1 || cachedTemplates[0].URITemplate != "docs://docs/{id}" {
		t.Fatalf("filtered template cache = %+v", cachedTemplates)
	}
	prompts := runtime.promptSnapshot()
	allowedPrompts := make(map[string]bool)
	for _, prompt := range prompts {
		allowedPrompts[prompt.Name] = true
	}
	if len(prompts) != 3 || !allowedPrompts["summarize"] || !allowedPrompts["plan-ok"] || !allowedPrompts["huge"] ||
		allowedPrompts["plan-danger"] || allowedPrompts["hidden"] {
		t.Fatalf("filtered prompt cache = %+v", prompts)
	}

	grantPermission(t, eng, em, "u", permissionUse)
	grantPermission(t, eng, em, "u", "ai.tool.custom.guide")
	grantPermission(t, eng, em, "u", "ai.tool.mcp%2Esrv.resource%2Efixed")
	grantPermission(t, eng, em, "u", "ai.tool.mcp%2Esrv.resource%2Elarge")

	// 工具通过统一权限/审计执行，输出脱敏。
	recProvider := &recordingProvider{inner: coreai.NewEchoProvider()}
	p.provider = recProvider
	em.reset()
	processEvent(t, eng, em, aiEvent("guide-tool", "g", "u", `/ai [[tool:mcp.srv.resource.guide {}]]`))
	if !strings.Contains(em.text(), "guide-content") || strings.Contains(em.text(), secret) || !strings.Contains(em.text(), "[REDACTED]") {
		t.Fatalf("resource tool reply = %q", em.text())
	}
	if got := fake.lastReadCall(); got != "docs://guide/v1" {
		t.Fatalf("resource tool read uri = %q", got)
	}
	if !hasAudit(takeAudits(), "ai.tool", "mcp.srv.resource.guide", "ok") {
		t.Fatal("missing resource tool ok audit")
	}

	// 大资源工具输出有界截断（直接检查工具执行结果，避免 echo 200 rune 展示截断掩盖）。
	largeResult, err := p.registry.ExecuteResult(context.Background(), "mcp.srv.resource.large", jsonx.RawMessage(`{}`), coreai.AuthorizerFunc(func(context.Context, string) bool { return true }))
	if err != nil || !strings.Contains(largeResult.Content, "结果已截断") || len(largeResult.Content) > maxMCPResourceToolOutputBytes+256 {
		t.Fatalf("large resource tool output unbounded: len=%d err=%v", len(largeResult.Content), err)
	}

	// 未授权工具调用被拒绝且不触达服务器。
	grantPermission(t, eng, em, "u2", permissionUse)
	_, beforeReads, _ := fake.snapshotCounts()
	em.reset()
	processEvent(t, eng, em, aiEvent("guide-denied", "g", "u2", `/ai [[tool:mcp.srv.resource.guide {}]]`))
	if !strings.Contains(em.text(), "工具调用被拒绝") {
		t.Fatalf("denied resource tool reply = %q", em.text())
	}
	_, afterReads, _ := fake.snapshotCounts()
	if afterReads != beforeReads {
		t.Fatalf("denied resource tool reached server: %d -> %d", beforeReads, afterReads)
	}
	if !hasAudit(takeAudits(), "ai.tool", "mcp.srv.resource.guide", "denied") {
		t.Fatal("missing resource tool denied audit")
	}

	// 运行时直接调用被 deny 的 URI 也不得触达服务器。
	if _, err := p.executeMCPResourceTool(context.Background(), runtime, mcpResourceExposeConfig{URI: "docs://blocked/x", Alias: "blocked"}); err == nil {
		t.Fatal("denied resource URI was readable")
	}
	_, afterDeniedRead, _ := fake.snapshotCounts()
	if afterDeniedRead != afterReads {
		t.Fatalf("denied URI fetch reached server: %d -> %d", afterReads, afterDeniedRead)
	}

	// /ai tools 显示脱敏描述与权限。
	em.reset()
	processEvent(t, eng, em, aiEvent("tools-list", "g", "admin", "/ai tools"))
	if !strings.Contains(em.text(), "mcp.srv.resource.guide") || strings.Contains(em.text(), secret) {
		t.Fatalf("/ai tools = %q", em.text())
	}

	// /ai mcp list 仅 admin 可用；展示过滤后的资源/模板/提示词且脱敏。
	em.reset()
	processEvent(t, eng, em, aiEvent("mcp-list-denied", "g", "u", "/ai mcp list srv"))
	if !strings.Contains(em.text(), "admin") {
		t.Fatalf("non-admin mcp list reply = %q", em.text())
	}
	if !hasAudit(takeAudits(), "ai.mcp", "list", "denied") {
		t.Fatal("missing mcp list denied audit")
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("mcp-list", "g", "admin", "/ai mcp list srv"))
	listText := em.text()
	if !strings.Contains(listText, "MCP srv") || !strings.Contains(listText, "docs://guide/v1") ||
		!strings.Contains(listText, "docs://docs/{id}") || !strings.Contains(listText, "summarize") ||
		strings.Contains(listText, "blocked") || strings.Contains(listText, "hidden") || strings.Contains(listText, secret) {
		t.Fatalf("mcp list = %q", listText)
	}
	if !hasAudit(takeAudits(), "ai.mcp", "list", "ok") {
		t.Fatal("missing mcp list ok audit")
	}

	// prompt 命令：成功调用提示词并注入 AI 轮次，参数校验/允许列表/权限均审计。
	em.reset()
	processEvent(t, eng, em, aiEvent("prompt-ok", "g", "u", "/ai mcp prompt srv summarize topic=oss"))
	promptReply := em.text()
	if !strings.Contains(promptReply, "summarize-content") || !strings.Contains(promptReply, "topic=oss") ||
		strings.Contains(promptReply, secret) {
		t.Fatalf("prompt command reply = %q", promptReply)
	}
	if got := fake.lastPromptCall(); got != "summarize" {
		t.Fatalf("prompts/get call = %q", got)
	}
	promptRecords := takeAudits()
	if !hasAudit(promptRecords, "ai.mcp", "prompt", "ok") {
		t.Fatalf("missing prompt ok audit: %+v", promptRecords)
	}
	for _, rec := range promptRecords {
		if rec.Action != "ai.mcp" {
			continue
		}
		for key, value := range rec.Meta {
			text := fmt.Sprint(value)
			if strings.Contains(text, secret) || strings.Contains(text, "summarize-content") || strings.Contains(text, "topic=oss") {
				t.Fatalf("prompt audit leaked content/secret meta[%s]=%q", key, text)
			}
		}
	}
	// recording provider received injected prompt.
	lastReq, _ := recProvider.last()
	if !strings.Contains(allRequestText(lastReq), "summarize-content") || !strings.Contains(allRequestText(lastReq), "topic=oss") {
		t.Fatalf("provider request missing injected prompt: %+v", lastReq.Messages)
	}

	_, _, promptCallsStart := fake.snapshotCounts()

	// 缺少必填参数、未知参数、重复参数、格式错误、过多参数都在调用服务器前拒绝。
	invalidCommands := []struct {
		cmd       string
		wantReply string
		wantCode  string
	}{
		{"/ai mcp prompt srv summarize", "缺少", "missing_argument"},
		{"/ai mcp prompt srv summarize topic=oss extra=1", "不被该提示词定义允许", "unknown_argument"},
		{"/ai mcp prompt srv summarize topic=a topic=b", "不能重复", "duplicate_argument"},
		{"/ai mcp prompt srv summarize noequals", "格式", "invalid_arguments"},
		{"/ai mcp prompt srv summarize a=1 b=2 c=3 d=4", "参数过多", "too_many_arguments"},
		{"/ai mcp prompt srv summarize bad?name=x", "无效", "invalid_argument_name"},
	}
	for i, tc := range invalidCommands {
		em.reset()
		processEvent(t, eng, em, aiEvent(fmt.Sprintf("prompt-invalid-%d", i), "g", "u", tc.cmd))
		if !strings.Contains(em.text(), tc.wantReply) {
			t.Fatalf("%q reply = %q, want %q", tc.cmd, em.text(), tc.wantReply)
		}
		if !hasAudit(takeAudits(), "ai.mcp", "prompt", "error") {
			t.Fatalf("%q missing error audit", tc.cmd)
		}
	}
	// 不在 allow/被 deny 的提示词在调用服务器前拒绝。
	for i, cmd := range []string{
		"/ai mcp prompt srv hidden",
		"/ai mcp prompt srv plan-danger",
	} {
		em.reset()
		processEvent(t, eng, em, aiEvent(fmt.Sprintf("prompt-denied-%d", i), "g", "u", cmd))
		if !strings.Contains(em.text(), "未启用") {
			t.Fatalf("%q reply = %q", cmd, em.text())
		}
	}
	_, _, promptCallsAfter := fake.snapshotCounts()
	if promptCallsAfter != promptCallsStart {
		t.Fatalf("invalid/denied prompt commands reached server: %d -> %d", promptCallsStart, promptCallsAfter)
	}
	if !hasAudit(takeAudits(), "ai.mcp", "prompt", "denied") {
		t.Fatal("missing prompt denied audit")
	}
	// 超大提示词响应被边界拒绝且不泄漏内容。
	em.reset()
	processEvent(t, eng, em, aiEvent("prompt-huge", "g", "u", "/ai mcp prompt srv huge"))
	if !strings.Contains(em.text(), "获取提示词失败") || strings.Contains(em.text(), strings.Repeat("x", 100)) {
		t.Fatalf("huge prompt reply = %q", em.text())
	}
	_, _, promptCallsHuge := fake.snapshotCounts()
	if promptCallsHuge != promptCallsStart+1 {
		t.Fatalf("huge prompt server calls = %d, want %d", promptCallsHuge, promptCallsStart+1)
	}
	if !hasAudit(takeAudits(), "ai.mcp", "prompt", "error") {
		t.Fatal("missing huge prompt error audit")
	}
	// 无 ai.use 权限的用户被拒绝并审计。
	em.reset()
	processEvent(t, eng, em, aiEvent("prompt-no-perm", "g", "stranger", "/ai mcp prompt srv summarize topic=x"))
	if !strings.Contains(em.text(), "ai.use") {
		t.Fatalf("prompt permission denied reply = %q", em.text())
	}
	if !hasAudit(takeAudits(), "ai.mcp", "prompt", "denied") {
		t.Fatal("missing prompt permission denied audit")
	}

	// tools.allowed 白名单同样过滤资源工具。
	allowedCfg := primitiveMCPConfig(server.URL, secret)
	allowedCfg["tools"] = map[string]any{"allowed": []any{"mcp.srv.resource.guide"}}
	_, hostFiltered, _, pFiltered, _ := startAISecurityHost(t, allowedCfg, nil)
	if !pFiltered.registry.Has("mcp.srv.resource.guide") || pFiltered.registry.Has("mcp.srv.resource.fixed") {
		t.Fatalf("tools.allowed did not filter resource tools: %+v", pFiltered.registry.List())
	}
	if err := hostFiltered.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitMCPTestChannel(t, fake.watchEnded, "filtered host watch ended")
	if err := host.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitMCPTestChannel(t, fake.watchEnded, "watch ended on host stop")
	_ = logs
}

func TestLoadConfigMCPResourcesPromptsValidation585(t *testing.T) {
	validCfg, err := loadConfig(map[string]any{
		"provider": "echo",
		"mcp": map[string]any{"servers": []any{map[string]any{
			"name": "srv",
			"url":  "https://example.com/mcp",
			"resources": map[string]any{
				"allowed_schemes":   []any{"docs", "https"},
				"allow":             []any{"docs://docs/*"},
				"deny":              []any{"docs://docs/secret/*"},
				"allow_templates":   []any{"docs://docs/{id}"},
				"deny_templates":    []any{"docs://docs/private/{id}"},
				"max_content_bytes": 8192,
				"max_lines":         120,
				"expose": []any{
					map[string]any{"alias": "guide", "name": "guide", "description": "guide desc"},
					map[string]any{"alias": "fixed", "uri": "docs://docs/fixed"},
				},
			},
			"prompts": map[string]any{
				"allow":             []any{"summarize", "plan-*"},
				"deny":              []any{"plan-danger"},
				"max_content_bytes": 4096,
				"max_lines":         80,
				"max_arguments":     4,
			},
		}}},
	})
	if err != nil {
		t.Fatalf("loadConfig valid primitives: %v", err)
	}
	server := validCfg.mcp.servers[0]
	if len(server.resources.AllowedSchemes) != 2 || server.resources.AllowedSchemes[0] != "docs" || server.resources.AllowedSchemes[1] != "https" {
		t.Fatalf("allowed schemes = %+v", server.resources.AllowedSchemes)
	}
	if server.resources.MaxContentBytes != 8192 || server.resources.MaxLines != 120 || len(server.resources.Expose) != 2 {
		t.Fatalf("resources config = %+v", server.resources)
	}
	if server.resources.Expose[0].Alias != "guide" || server.resources.Expose[0].Name != "guide" ||
		server.resources.Expose[1].URI != "docs://docs/fixed" {
		t.Fatalf("expose = %+v", server.resources.Expose)
	}
	if len(server.prompts.Allow) != 2 || len(server.prompts.Deny) != 1 || server.prompts.MaxContentBytes != 4096 ||
		server.prompts.MaxLines != 80 || server.prompts.MaxArguments != 4 {
		t.Fatalf("prompts config = %+v", server.prompts)
	}
	// 默认配置保持 tools-only 行为（允许方案默认 https，无 expose/allow/prompts）。
	defaultCfg, err := loadConfig(map[string]any{
		"provider": "echo",
		"mcp":      map[string]any{"servers": []any{map[string]any{"name": "srv", "url": "https://example.com/mcp"}}},
	})
	if err != nil {
		t.Fatalf("loadConfig default server: %v", err)
	}
	defaultServer := defaultCfg.mcp.servers[0]
	if len(defaultServer.resources.Allow) != 0 || len(defaultServer.resources.Expose) != 0 ||
		len(defaultServer.prompts.Allow) != 0 || len(defaultServer.resources.AllowedSchemes) != 1 ||
		defaultServer.resources.AllowedSchemes[0] != "https" {
		t.Fatalf("default resources/prompts = %+v / %+v", defaultServer.resources, defaultServer.prompts)
	}

	withServer := func(fields map[string]any) map[string]any {
		server := map[string]any{"name": "srv", "url": "https://example.com/mcp"}
		mapsCopy := make(map[string]any, len(server)+len(fields))
		maps.Copy(mapsCopy, server)
		maps.Copy(mapsCopy, fields)
		return map[string]any{"provider": "echo", "mcp": map[string]any{"servers": []any{mapsCopy}}}
	}
	invalid := []struct {
		name string
		vals map[string]any
		want string
	}{
		{"resources type", withServer(map[string]any{"resources": "bad"}), "resources must be a map"},
		{"resources unknown", withServer(map[string]any{"resources": map[string]any{"nope": true}}), "unknown key"},
		{"schemes empty", withServer(map[string]any{"resources": map[string]any{"allowed_schemes": []any{}}}), "at least one scheme"},
		{"scheme dangerous", withServer(map[string]any{"resources": map[string]any{"allowed_schemes": []any{"data"}}}), "not allowed"},
		{"scheme invalid", withServer(map[string]any{"resources": map[string]any{"allowed_schemes": []any{"bad scheme"}}}), "invalid scheme"},
		{"allow blank", withServer(map[string]any{"resources": map[string]any{"allow": []any{" "}}}), "pattern"},
		{"allow long", withServer(map[string]any{"resources": map[string]any{"allow": []any{strings.Repeat("a", maxMCPResourcePatternLen+1)}}}), "exceeds"},
		{"deny type", withServer(map[string]any{"resources": map[string]any{"deny": "x"}}), "deny"},
		{"max bytes zero", withServer(map[string]any{"resources": map[string]any{"max_content_bytes": 0}}), "max_content_bytes"},
		{"max bytes high", withServer(map[string]any{"resources": map[string]any{"max_content_bytes": maxMCPContentBytesLimit + 1}}), "max_content_bytes"},
		{"max lines zero", withServer(map[string]any{"resources": map[string]any{"max_lines": 0}}), "max_lines"},
		{"max lines high", withServer(map[string]any{"resources": map[string]any{"max_lines": maxMCPContentLinesLimit + 1}}), "max_lines"},
		{"expose type", withServer(map[string]any{"resources": map[string]any{"expose": "bad"}}), "expose must be a list"},
		{"expose item type", withServer(map[string]any{"resources": map[string]any{"expose": []any{"bad"}}}), "must be a map"},
		{"expose unknown", withServer(map[string]any{"resources": map[string]any{"expose": []any{map[string]any{"nope": 1}}}}), "unknown key"},
		{"expose both", withServer(map[string]any{"resources": map[string]any{
			"allow": []any{"docs://*"}, "allowed_schemes": []any{"docs"},
			"expose": []any{map[string]any{"alias": "x", "uri": "docs://a", "name": "a"}},
		}}), "exactly one"},
		{"expose neither", withServer(map[string]any{"resources": map[string]any{
			"allow": []any{"docs://*"}, "allowed_schemes": []any{"docs"},
			"expose": []any{map[string]any{"alias": "x"}},
		}}), "exactly one"},
		{"expose bad alias", withServer(map[string]any{"resources": map[string]any{
			"allow": []any{"docs://*"}, "allowed_schemes": []any{"docs"},
			"expose": []any{map[string]any{"alias": "bad alias", "uri": "docs://a"}},
		}}), "alias"},
		{"expose denied uri", withServer(map[string]any{"resources": map[string]any{
			"allow": []any{"docs://*"}, "deny": []any{"docs://secret/*"}, "allowed_schemes": []any{"docs"},
			"expose": []any{map[string]any{"alias": "x", "uri": "docs://secret/a"}},
		}}), "not allowed"},
		{"expose scheme denied", withServer(map[string]any{"resources": map[string]any{
			"allow": []any{"docs://*"}, "allowed_schemes": []any{"https"},
			"expose": []any{map[string]any{"alias": "x", "uri": "docs://a"}},
		}}), "not allowed"},
		{"expose dangerous uri", withServer(map[string]any{"resources": map[string]any{
			"allow": []any{"*"}, "allowed_schemes": []any{"https"},
			"expose": []any{map[string]any{"alias": "x", "uri": "javascript:alert(1)"}},
		}}), "not allowed"},
		{"expose name without allow", withServer(map[string]any{"resources": map[string]any{
			"allowed_schemes": []any{"docs"},
			"expose":          []any{map[string]any{"alias": "x", "name": "guide"}},
		}}), "resources.allow"},
		{"expose duplicate tool name", withServer(map[string]any{"resources": map[string]any{
			"allow": []any{"docs://*"}, "allowed_schemes": []any{"docs"},
			"expose": []any{map[string]any{"alias": "same", "uri": "docs://a"}, map[string]any{"alias": "same", "uri": "docs://b"}},
		}}), "duplicate exposed"},
		{"expose too long desc", withServer(map[string]any{"resources": map[string]any{
			"allow": []any{"docs://*"}, "allowed_schemes": []any{"docs"},
			"expose": []any{map[string]any{"alias": "x", "uri": "docs://a", "description": strings.Repeat("d", maxMCPResourceDescLen+1)}},
		}}), "description"},
		{"prompts type", withServer(map[string]any{"prompts": "bad"}), "prompts must be a map"},
		{"prompts unknown", withServer(map[string]any{"prompts": map[string]any{"nope": true}}), "unknown key"},
		{"prompts allow blank", withServer(map[string]any{"prompts": map[string]any{"allow": []any{""}}}), "pattern"},
		{"prompts allow long", withServer(map[string]any{"prompts": map[string]any{"allow": []any{strings.Repeat("p", maxMCPPromptPatternLen+1)}}}), "exceeds"},
		{"prompts max bytes", withServer(map[string]any{"prompts": map[string]any{"max_content_bytes": 0}}), "max_content_bytes"},
		{"prompts max lines", withServer(map[string]any{"prompts": map[string]any{"max_lines": 0}}), "max_lines"},
		{"prompts max args zero", withServer(map[string]any{"prompts": map[string]any{"max_arguments": 0}}), "max_arguments"},
		{"prompts max args high", withServer(map[string]any{"prompts": map[string]any{"max_arguments": maxMCPPromptArgumentsLimit + 1}}), "max_arguments"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := loadConfig(tc.vals); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("loadConfig error = %v, want substring %q", err, tc.want)
			}
		})
	}
	hook := New().ValidateConfig
	if hook == nil {
		t.Fatal("ValidateConfig hook missing")
	}
	if err := hook(map[string]any{
		"provider": "echo",
		"mcp": map[string]any{"servers": []any{map[string]any{
			"name": "srv", "url": "https://example.com/mcp",
			"resources": map[string]any{
				"allowed_schemes": []any{"docs"}, "allow": []any{"docs://*"},
				"expose": []any{map[string]any{"alias": "x", "uri": "docs://a"}},
			},
			"prompts": map[string]any{"allow": []any{"summarize"}},
		}}},
	}); err != nil {
		t.Fatalf("ValidateConfig valid resources/prompts: %v", err)
	}
	if err := hook(map[string]any{
		"provider": "echo",
		"mcp": map[string]any{"servers": []any{map[string]any{
			"name": "srv", "url": "https://example.com/mcp",
			"prompts": map[string]any{"max_arguments": 0},
		}}},
	}); err == nil {
		t.Fatal("ValidateConfig accepted invalid prompts.max_arguments")
	}
}

func TestAIMCPResourcePolicyHelpers585(t *testing.T) {
	resources := mcpResourcesConfig{
		AllowedSchemes:  []string{"docs", "https"},
		Allow:           []string{"docs://docs/*", "https://docs.example.com/?"},
		Deny:            []string{"docs://docs/secret/*"},
		AllowTemplates:  []string{"docs://docs/{id}", "https://docs.example.com/{id}"},
		DenyTemplates:   []string{"docs://docs/private/*"},
		MaxContentBytes: 1024,
		MaxLines:        10,
	}
	prompts := mcpPromptsConfig{Allow: []string{"plan-*", "summarize"}, Deny: []string{"plan-danger"}, MaxArguments: 3}
	cases := []struct {
		uri  string
		want bool
	}{
		{"docs://docs/a", true},
		{"docs://docs/sub/a", true},
		{"docs://docs/secret/a", false},
		{"docs://other/a", false},
		{"https://docs.example.com/x", true},
		{"https://docs.example.com/xy", false},
		{"https://evil.example.com/x", false},
		{"data:text/plain,x", false},
	}
	for _, tc := range cases {
		if got := mcpResourceURIAllowed(resources, tc.uri); got != tc.want {
			t.Fatalf("mcpResourceURIAllowed(%q) = %v, want %v", tc.uri, got, tc.want)
		}
	}
	for _, tc := range []struct {
		tmpl string
		want bool
	}{
		{"docs://docs/{id}", true},
		{"docs://docs/private/{id}", false},
		{"docs://other/{id}", false},
		{"https://docs.example.com/{id}", true},
		{"data:{id}", false},
	} {
		if got := mcpResourceTemplateAllowed(resources, tc.tmpl); got != tc.want {
			t.Fatalf("mcpResourceTemplateAllowed(%q) = %v, want %v", tc.tmpl, got, tc.want)
		}
	}
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"summarize", true},
		{"plan-ok", true},
		{"plan-danger", false},
		{"hidden", false},
	} {
		if got := mcpPromptAllowed(prompts, tc.name); got != tc.want {
			t.Fatalf("mcpPromptAllowed(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
	entry := mcpResourceExposeConfig{Alias: "runbook", URI: "docs://docs/runbook"}
	if got := resourceExposeToolName("srv", entry); got != "mcp.srv.resource.runbook" {
		t.Fatalf("expose tool name = %q", got)
	}
	if got := coreai.ToolPermission("mcp.srv", "resource.runbook"); got != "ai.tool.mcp%2Esrv.resource%2Erunbook" {
		t.Fatalf("expose permission = %q", got)
	}
	if got := resourceExposeAlias(mcpResourceExposeConfig{URI: "docs://docs/guide?x=1"}); got != "guide" {
		t.Fatalf("derived alias = %q", got)
	}
	long := resourceExposeToolName("srv", mcpResourceExposeConfig{Alias: strings.Repeat("a", 128), URI: "docs://a"})
	if len(long) > 128 || !strings.HasPrefix(long, "mcp.srv.resource.") {
		t.Fatalf("long expose tool name = %q (len=%d)", long, len(long))
	}
}

func TestAIMCPResourcePromptRefreshReconnectConcurrentCancelCleanup585(t *testing.T) {
	leaktest.Check(t)
	const secret = "ISSUE585-REFRESH-SECRET"
	fake := newFakeMCPPrimitiveServer()
	fake.setResources(coreai.MCPResource{URI: "docs://guide/v1", Name: "guide", Description: "v1 " + secret})
	fake.setTemplates(coreai.MCPResourceTemplate{URITemplate: "docs://docs/{id}", Name: "docs"})
	fake.setPrompts(
		coreai.MCPPrompt{Name: "summarize", Arguments: []coreai.MCPPromptArgument{{Name: "topic", Required: true}}},
	)
	fake.resourceTexts["docs://fixed"] = "fixed-content"
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)

	eng, host, em, p, logs := startAISecurityHost(t, primitiveMCPConfig(server.URL, secret), nil)
	waitMCPTestChannel(t, fake.watchReady, "initial watch stream")
	p.setMCPRetryWait(func(context.Context, time.Duration) error { return nil })
	refreshCh := make(chan mcpRefreshMask, 16)
	p.setMCPRefreshHook(func(server string, kind mcpRefreshMask) {
		if server == "srv" {
			refreshCh <- kind
		}
	})
	grantPermission(t, eng, em, "u", permissionUse)
	grantPermission(t, eng, em, "u", "ai.tool.custom.guide")
	runtime := p.mcpRuntimeByName("srv")
	if runtime == nil {
		t.Fatal("runtime missing")
	}
	if _, err := p.executeMCPResourceTool(context.Background(), runtime, mcpResourceExposeConfig{Name: "guide", Alias: "guide"}); err != nil {
		t.Fatalf("initial resource read: %v", err)
	}
	if got := fake.lastReadCall(); got != "docs://guide/v1" {
		t.Fatalf("initial read uri = %q", got)
	}

	// resources/list_changed：动态按名暴露的工具切换到新 URI。
	fake.setResources(
		coreai.MCPResource{URI: "docs://guide/v2", Name: "guide", Description: "v2 " + secret},
		coreai.MCPResource{URI: "docs://blocked/x", Name: "blocked"},
	)
	fake.setTemplates(
		coreai.MCPResourceTemplate{URITemplate: "docs://docs/{id}", Name: "docs-v2"},
		coreai.MCPResourceTemplate{URITemplate: "docs://private/{id}", Name: "private"},
	)
	fake.notifyCh <- "notifications/resources/list_changed"
	waitMCPRefreshMask(t, refreshCh, mcpRefreshResources)
	if _, err := p.executeMCPResourceTool(context.Background(), runtime, mcpResourceExposeConfig{Name: "guide", Alias: "guide"}); err != nil {
		t.Fatalf("resource read after refresh: %v", err)
	}
	if got := fake.lastReadCall(); got != "docs://guide/v2" {
		t.Fatalf("after resources list_changed read uri = %q, want v2", got)
	}
	cached, templates := runtime.resourceSnapshot()
	if len(cached) != 1 || cached[0].URI != "docs://guide/v2" || len(templates) != 1 || templates[0].Name != "docs-v2" {
		t.Fatalf("resource/template cache after refresh = %+v / %+v", cached, templates)
	}
	// 刷新失败保留旧有效条目（仍读 v2），并记录失败日志。
	fake.setFailResourcesList(true)
	fake.setResources(coreai.MCPResource{URI: "docs://guide/v3", Name: "guide"})
	fake.notifyCh <- "notifications/resources/list_changed"
	waitMCPRefreshMask(t, refreshCh, mcpRefreshResources)
	cached, _ = runtime.resourceSnapshot()
	if len(cached) != 1 || cached[0].URI != "docs://guide/v2" {
		t.Fatalf("failed resource refresh mutated cache: %+v", cached)
	}
	if !strings.Contains(logs.String(), "mcp resources refresh failed") {
		t.Fatalf("missing failed resource refresh log: %s", logs.String())
	}
	fake.setFailResourcesList(false)
	fake.notifyCh <- "notifications/resources/list_changed"
	waitMCPRefreshMask(t, refreshCh, mcpRefreshResources)
	if _, err := p.executeMCPResourceTool(context.Background(), runtime, mcpResourceExposeConfig{Name: "guide", Alias: "guide"}); err != nil {
		t.Fatalf("resource read after recovered refresh: %v", err)
	}
	if got := fake.lastReadCall(); got != "docs://guide/v3" {
		t.Fatalf("after recovered refresh read uri = %q, want v3", got)
	}

	// prompts/list_changed：刷新缓存；失败保留旧条目。
	fake.setPrompts(
		coreai.MCPPrompt{Name: "summarize", Arguments: []coreai.MCPPromptArgument{{Name: "topic", Required: true}}},
		coreai.MCPPrompt{Name: "plan-ok"},
	)
	fake.promptTexts["plan-ok"] = "plan-ok-content"
	fake.notifyCh <- "notifications/prompts/list_changed"
	waitMCPRefreshMask(t, refreshCh, mcpRefreshPrompts)
	prompts := runtime.promptSnapshot()
	if len(prompts) != 2 {
		t.Fatalf("prompts after list_changed = %+v logs=%s", prompts, logs.String())
	}
	fake.setFailPromptsList(true)
	fake.setPrompts(coreai.MCPPrompt{Name: "summarize"})
	fake.notifyCh <- "notifications/prompts/list_changed"
	waitMCPRefreshMask(t, refreshCh, mcpRefreshPrompts)
	prompts = runtime.promptSnapshot()
	hasPlanOK := false
	for _, prompt := range prompts {
		if prompt.Name == "plan-ok" {
			hasPlanOK = true
		}
	}
	if len(prompts) != 2 || !hasPlanOK {
		t.Fatalf("failed prompts refresh mutated cache: %+v", prompts)
	}
	if !strings.Contains(logs.String(), "mcp prompts refresh failed") {
		t.Fatalf("missing failed prompts refresh log: %s", logs.String())
	}
	fake.setFailPromptsList(false)
	// 新提示词立即通过 /ai mcp prompt 可用。
	em.reset()
	processEvent(t, eng, em, aiEvent("plan-prompt", "g", "u", "/ai mcp prompt srv plan-ok"))
	if !strings.Contains(em.text(), "plan-ok-content") {
		t.Fatalf("plan-ok prompt reply = %q", em.text())
	}

	// 会话失效导致 reconnect：客户端重试资源读取并重新握手，随后刷新工具/资源/提示词缓存。
	fake.setInvalidateRead(true)
	fake.setResources(coreai.MCPResource{URI: "docs://guide/v4", Name: "guide", Description: "v4 " + secret})
	fake.setPrompts(coreai.MCPPrompt{Name: "summarize", Arguments: []coreai.MCPPromptArgument{{Name: "topic", Required: true}}}, coreai.MCPPrompt{Name: "plan-v2"})
	fake.promptTexts["plan-v2"] = "plan-v2-content"
	initBefore, _, _ := fake.snapshotCounts()
	em.reset()
	processEvent(t, eng, em, aiEvent("guide-reconnect", "g", "u", `/ai [[tool:mcp.srv.resource.guide {}]]`))
	if !strings.Contains(em.text(), "resource-content:docs://guide/v3") {
		// 重试使用旧 URI（v3）成功响应；响应文本来自 resourceTexts（未设置则默认 resource-content:<uri>）。
		if !strings.Contains(em.text(), "resource-content:docs://guide/v3") {
			t.Fatalf("reconnect resource tool reply = %q", em.text())
		}
	}
	waitMCPRefreshMask(t, refreshCh, mcpRefreshTools)
	waitMCPRefreshMask(t, refreshCh, mcpRefreshResources)
	waitMCPRefreshMask(t, refreshCh, mcpRefreshPrompts)
	initAfter, _, _ := fake.snapshotCounts()
	if initAfter <= initBefore {
		t.Fatalf("reconnect did not reinitialize: init %d -> %d", initBefore, initAfter)
	}
	cached, _ = runtime.resourceSnapshot()
	if len(cached) != 1 || cached[0].URI != "docs://guide/v4" {
		t.Fatalf("cache after reconnect refresh = %+v", cached)
	}
	prompts = runtime.promptSnapshot()
	if len(prompts) != 2 || prompts[0].Name != "plan-v2" || prompts[1].Name != "summarize" {
		t.Fatalf("prompts after reconnect refresh = %+v", prompts)
	}
	if _, err := p.executeMCPResourceTool(context.Background(), runtime, mcpResourceExposeConfig{Name: "guide", Alias: "guide"}); err != nil {
		t.Fatalf("resource read after reconnect: %v", err)
	}
	if got := fake.lastReadCall(); got != "docs://guide/v4" {
		t.Fatalf("after reconnect read uri = %q, want v4", got)
	}

	// 并发调用共享缓存/客户端无竞态；取消阻塞读取立即返回且不泄漏。
	fake.setBlockRead(false)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 8 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			out, err := p.executeMCPResourceTool(context.Background(), runtime, mcpResourceExposeConfig{URI: "docs://fixed", Alias: "fixed"})
			if err != nil || !strings.Contains(out, "fixed-content") {
				errs <- fmt.Errorf("worker %d: out=%q err=%v", i, out, err)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got := fake.maxReadInFlight.Load(); got < 1 || got > 8 {
		t.Fatalf("max concurrent reads = %d", got)
	}
	fake.setBlockRead(true)
	hangCtx, cancel := context.WithCancel(context.Background())
	hangDone := make(chan error, 1)
	go func() {
		_, err := p.executeMCPResourceTool(hangCtx, runtime, mcpResourceExposeConfig{URI: "docs://fixed", Alias: "fixed"})
		hangDone <- err
	}()
	waitMCPTestChannel(t, fake.readEnter, "blocked resource read entered")
	cancel()
	select {
	case err := <-hangDone:
		if err == nil {
			t.Fatal("canceled resource read returned nil error")
		}
		if !errors.Is(err, context.Canceled) && !errors.Is(err, coreai.ErrMCPTimeout) {
			t.Fatalf("canceled resource read err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled resource read did not return (deadlock guard)")
	}
	fake.setBlockRead(false)

	// Close/Host.Stop 清理客户端、watch 与暴露工具。
	if err := host.Stop(context.Background()); err != nil {
		t.Fatalf("host.Stop: %v", err)
	}
	waitMCPTestChannel(t, fake.watchEnded, "watch stream ended on close")
	if p.registry.Has("mcp.srv.resource.guide") {
		t.Fatalf("resource tool survived Close: %+v", p.registry.List())
	}
	if err := p.Close(); err != nil {
		t.Fatalf("idempotent Plugin.Close: %v", err)
	}
	if strings.Contains(logs.String(), secret) {
		t.Fatalf("logs leaked MCP secret: %s", logs.String())
	}
}
