package ai

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/leaktest"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func waitAIMCPCondition(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s (deadlock guard)", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

type fakeBuiltinMCPServer struct {
	mu             sync.Mutex
	tools          []string
	failList       bool
	session        string
	initCount      int
	listCount      int
	callCount      int
	invalidateNext bool
	watchReady     chan struct{}
	triggerNotify  chan struct{}
	watchEnded     chan struct{}
}

func newFakeBuiltinMCPServer(tools ...string) *fakeBuiltinMCPServer {
	return &fakeBuiltinMCPServer{
		tools:         append([]string(nil), tools...),
		watchReady:    make(chan struct{}, 16),
		triggerNotify: make(chan struct{}, 16),
		watchEnded:    make(chan struct{}, 16),
	}
}

func (s *fakeBuiltinMCPServer) setTools(tools ...string) {
	s.mu.Lock()
	s.tools = append([]string(nil), tools...)
	s.mu.Unlock()
}

func (s *fakeBuiltinMCPServer) setFailList(fail bool) {
	s.mu.Lock()
	s.failList = fail
	s.mu.Unlock()
}

func (s *fakeBuiltinMCPServer) setInvalidateNext() {
	s.mu.Lock()
	s.invalidateNext = true
	s.mu.Unlock()
}

func (s *fakeBuiltinMCPServer) snapshot() (initCount, listCount, callCount int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.initCount, s.listCount, s.callCount
}

func (s *fakeBuiltinMCPServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		if !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
			http.Error(w, "accept", http.StatusBadRequest)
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
			case <-s.triggerNotify:
				_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/tools/list_changed\",\"params\":{}}\n\n")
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
	var req struct {
		ID     int64          `json:"id"`
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	raw, _ := io.ReadAll(r.Body)
	if err := jsonx.Unmarshal(raw, &req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	write := func(result, rpcErr any) {
		writeTestRPC(w, req.ID, result, rpcErr)
	}
	s.mu.Lock()
	switch req.Method {
	case "initialize":
		s.initCount++
		s.session = fmt.Sprintf("sess-%d", s.initCount)
		session := s.session
		s.mu.Unlock()
		w.Header().Set("Mcp-Session-Id", session)
		write(map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "fake", "version": "1"},
		}, nil)
		return
	case "notifications/initialized":
		s.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
		return
	}
	session := s.session
	if headerSession := r.Header.Get("Mcp-Session-Id"); headerSession != session {
		session = ""
	}
	switch req.Method {
	case "tools/list":
		if session == "" {
			s.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","error":{"code":-32001,"message":"session expired"}}`)
			return
		}
		s.listCount++
		if s.failList {
			s.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","error":{"code":-32000,"message":"list failed"}}`)
			return
		}
		tools := make([]map[string]any, 0, len(s.tools))
		for _, name := range s.tools {
			tools = append(tools, map[string]any{
				"name":        name,
				"description": "tool " + name,
				"inputSchema": map[string]any{"type": "object"},
			})
		}
		s.mu.Unlock()
		write(map[string]any{"tools": tools}, nil)
	case "tools/call":
		if s.invalidateNext {
			s.invalidateNext = false
			s.session = "expired"
			s.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","error":{"code":-32001,"message":"session expired"}}`)
			return
		}
		if session == "" {
			s.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","error":{"code":-32001,"message":"session expired"}}`)
			return
		}
		s.callCount++
		s.mu.Unlock()
		name, _ := req.Params["name"].(string)
		args, _ := req.Params["arguments"].(map[string]any)
		text, _ := args["text"].(string)
		write(map[string]any{
			"content": []any{map[string]any{"type": "text", "text": "remote:" + name + ":" + text}},
		}, nil)
	default:
		s.mu.Unlock()
		write(nil, map[string]any{"code": -32601, "message": "unknown method"})
	}
}

func startBuiltinMCPHost(t *testing.T, cfg map[string]any) (*Plugin, *plugin.Host, *lockedBuffer) {
	t.Helper()
	_, host, _, p, logs := startAISecurityHost(t, cfg, nil)
	return p, host, logs
}

func TestAIMCPNotificationRefreshFiltersPermissionsAndAtomicFallback(t *testing.T) {
	fake := newFakeBuiltinMCPServer("echo", "collide/x", "collide?x", "danger", "extra")
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	p, host, logs := startBuiltinMCPHost(t, map[string]any{
		"provider": "echo",
		"stream":   false,
		"tools": map[string]any{
			"permissions": map[string]any{"srv_echo": "ai.tool.custom.echo"},
		},
		"mcp": map[string]any{
			"servers": []any{map[string]any{
				"name":        "srv",
				"url":         server.URL,
				"timeout":     "2s",
				"allow_tools": []any{"echo", "collide/x", "collide?x", "danger", "fresh", "fresh2"},
				"deny_tools":  []any{"danger"},
				"headers":     map[string]any{"X-Test": "ok"},
			}},
		},
	})
	// 默认启用重连；测试中注入即时等待，避免失败刷新依赖真实计时。
	p.setMCPRetryWait(func(ctx context.Context, _ time.Duration) error { return ctx.Err() })

	spec, ok := toolByName(p.registry.List(), "srv_echo")
	if !ok || spec.Permission != "ai.tool.custom.echo" {
		t.Fatalf("srv_echo tool = %+v (ok=%v), want permission override", spec, ok)
	}
	spec1, ok1 := toolByName(p.registry.List(), "srv_collide_x")
	spec2, ok2 := toolByName(p.registry.List(), "srv_collide_x_2")
	if !ok1 || !ok2 {
		t.Fatalf("deterministic collision names missing: %+v", p.registry.List())
	}
	if spec1.Permission != "ai.tool.srv.collide/x" || spec2.Permission != "ai.tool.srv.collide?x" {
		t.Fatalf("collision permissions = %q / %q", spec1.Permission, spec2.Permission)
	}
	for _, excluded := range []string{"srv_danger", "srv_extra"} {
		if p.registry.Has(excluded) {
			t.Fatalf("filtered tool %q was registered: %+v", excluded, p.registry.List())
		}
	}
	if !p.registry.Has(kbSearchToolName) {
		t.Fatal("built-in kb_search missing")
	}
	// 等待 Streamable HTTP 通知监听流建立。
	waitAIMCPCondition(t, "MCP watch stream", func() bool {
		select {
		case <-fake.watchReady:
			return true
		default:
			return false
		}
	})

	// 服务器工具集变化后通过 tools/list_changed 实时刷新（无需 reload）。
	fake.setTools("echo", "collide/x", "fresh")
	fake.triggerNotify <- struct{}{}
	waitAIMCPCondition(t, "tools/list_changed refresh", func() bool {
		return p.registry.Has("srv_fresh") && !p.registry.Has("srv_collide_x_2") && !p.registry.Has("srv_fresh2")
	})
	freshSpec, ok := toolByName(p.registry.List(), "srv_fresh")
	if !ok || freshSpec.Permission != "ai.tool.srv.fresh" {
		t.Fatalf("refreshed tool = %+v, %v", freshSpec, ok)
	}
	if echoSpec, ok := toolByName(p.registry.List(), "srv_echo"); !ok || echoSpec.Permission != "ai.tool.custom.echo" {
		t.Fatalf("refresh lost permission override: %+v", echoSpec)
	}
	if !p.registry.Has("srv_collide_x") {
		t.Fatal("unchanged collision tool disappeared during refresh")
	}

	// 刷新失败保留旧工具集合，不出现半更新。
	before := p.registry.List()
	fake.setFailList(true)
	fake.setTools("broken")
	fake.triggerNotify <- struct{}{}
	waitAIMCPCondition(t, "failed refresh log", func() bool {
		return strings.Contains(logs.String(), "mcp tools refresh failed")
	})
	afterFail := p.registry.List()
	if !p.registry.Has("srv_fresh") || p.registry.Has("srv_broken") || len(afterFail) != len(before) {
		t.Fatalf("failed refresh mutated registry: before=%+v after=%+v", before, afterFail)
	}

	// 恢复后再次刷新成功。
	fake.setFailList(false)
	fake.setTools("echo", "fresh2")
	fake.triggerNotify <- struct{}{}
	waitAIMCPCondition(t, "recovered refresh", func() bool {
		return p.registry.Has("srv_fresh2") && !p.registry.Has("srv_fresh")
	})
	if spec, ok := toolByName(p.registry.List(), "srv_fresh2"); !ok || spec.Permission != "ai.tool.srv.fresh2" {
		t.Fatalf("recovered tool = %+v, %v", spec, ok)
	}

	if err := host.Stop(context.Background()); err != nil {
		t.Fatalf("host.Stop: %v", err)
	}
	waitAIMCPCondition(t, "watch stream close on teardown", func() bool {
		select {
		case <-fake.watchEnded:
			return true
		default:
			return false
		}
	})
	if err := p.Close(); err != nil {
		t.Fatalf("Plugin.Close idempotent: %v", err)
	}
}

func TestAIMCPSessionReconnectRefreshesToolsAndPreservesAuthorization(t *testing.T) {
	fake := newFakeBuiltinMCPServer("echo", "stale")
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	eng, host, em, p, _ := startAISecurityHost(t, map[string]any{
		"provider": "echo",
		"stream":   false,
		"mcp": map[string]any{
			"servers": []any{map[string]any{
				"name":    "srv",
				"url":     server.URL,
				"timeout": "2s",
			}},
		},
	}, nil)
	delays := make(chan time.Duration, 4)
	p.setMCPRetryWait(func(ctx context.Context, d time.Duration) error {
		delays <- d
		return ctx.Err()
	})
	if !p.registry.Has("srv_echo") || !p.registry.Has("srv_stale") {
		t.Fatalf("initial tools = %+v", p.registry.List())
	}
	fake.setTools("echo", "fresh")
	fake.setInvalidateNext()
	out, err := p.registry.Execute(context.Background(), "srv_echo", jsonx.RawMessage(`{"text":"hi"}`), coreai.AuthorizerFunc(func(context.Context, string) bool { return true }))
	if err != nil || out != "remote:echo:hi" {
		t.Fatalf("Execute after session expiry = (%q, %v), want reconnect retry", out, err)
	}
	select {
	case d := <-delays:
		if d != defaultMCPReconnectBase {
			t.Fatalf("reconnect delay = %v, want %v", d, defaultMCPReconnectBase)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reconnect did not invoke injected wait (deadlock guard)")
	}
	waitAIMCPCondition(t, "reconnect tool refresh", func() bool {
		return p.registry.Has("srv_fresh") && !p.registry.Has("srv_stale")
	})
	initCount, _, _ := fake.snapshot()
	if initCount < 2 {
		t.Fatalf("initialize count = %d, want >=2 after session invalidation", initCount)
	}
	// 刷新后的新工具继续经过统一授权/审计链路。
	var audits []plugin.AuditRecord
	p.audit = func(record plugin.AuditRecord) { audits = append(audits, record) }
	grantPermission(t, eng, em, "u", permissionUse)
	grantPermission(t, eng, em, "u", "ai.tool.srv.fresh")
	processEvent(t, eng, em, aiEvent("fresh-ok", "g", "u", `/ai [[tool:srv_fresh {\"text\":\"yo\"}]]`))
	if len(audits) != 1 || audits[0].Action != "ai.tool" || audits[0].Content != "srv_fresh" || audits[0].Meta["status"] != "ok" {
		t.Fatalf("refreshed tool audit = %+v", audits)
	}
	if !strings.Contains(em.text(), "remote:fresh:yo") {
		t.Fatalf("reply = %q", em.text())
	}
	grantPermission(t, eng, em, "u2", permissionUse)
	em.reset()
	processEvent(t, eng, em, aiEvent("fresh-denied", "g", "u2", `/ai [[tool:srv_fresh {\"text\":\"no\"}]]`))
	if len(audits) != 2 || audits[1].Meta["status"] != "denied" {
		t.Fatalf("denied audit = %+v", audits)
	}
	if err := host.Stop(context.Background()); err != nil {
		t.Fatalf("host.Stop: %v", err)
	}
}

func TestAIMCPMalformedServerDoesNotBlockOtherServersOrPlugin(t *testing.T) {
	good := newFakeBuiltinMCPServer("echo")
	goodServer := httptest.NewServer(good)
	t.Cleanup(goodServer.Close)
	badServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		_ = jsonx.Unmarshal(raw, &req)
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "s1")
			writeTestRPC(w, req.ID, map[string]any{"protocolVersion": "2025-06-18"}, nil)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			writeTestRPC(w, req.ID, map[string]any{"tools": "not-an-array"}, nil)
		default:
			writeTestRPC(w, req.ID, nil, map[string]any{"code": -32601, "message": "no"})
		}
	}))
	t.Cleanup(badServer.Close)
	p, host, logs := startBuiltinMCPHost(t, map[string]any{
		"provider": "echo",
		"stream":   false,
		"mcp": map[string]any{
			"reconnect": map[string]any{"enabled": false},
			"servers": []any{
				map[string]any{"name": "bad", "url": badServer.URL, "timeout": "2s"},
				map[string]any{"name": "good", "url": goodServer.URL, "timeout": "2s"},
			},
		},
	})
	if !p.enabled {
		t.Fatal("malformed MCP server disabled plugin")
	}
	if p.registry.Has("bad_echo") {
		t.Fatalf("malformed server produced tool: %+v", p.registry.List())
	}
	if !p.registry.Has("good_echo") || !p.registry.Has(kbSearchToolName) {
		t.Fatalf("good server/kb tool missing: %+v", p.registry.List())
	}
	if !strings.Contains(logs.String(), "mcp tools/list failed") {
		t.Fatalf("malformed server failure not logged: %s", logs.String())
	}
	out, err := p.registry.Execute(context.Background(), "good_echo", jsonx.RawMessage(`{"text":"ok"}`), coreai.AuthorizerFunc(func(context.Context, string) bool { return true }))
	if err != nil || out != "remote:echo:ok" {
		t.Fatalf("good tool = (%q, %v)", out, err)
	}
	if err := host.Stop(context.Background()); err != nil {
		t.Fatalf("host.Stop: %v", err)
	}
}

func TestLoadConfigMCPTransportsReconnectAndValidation(t *testing.T) {
	cfg, err := loadConfig(map[string]any{
		"provider": "echo",
		"mcp": map[string]any{
			"reconnect": map[string]any{"max_attempts": 4, "base_delay": "25ms", "max_delay": "1s"},
			"servers": []any{
				map[string]any{"name": "http", "transport": "streamable_http", "url": "https://example.com/mcp", "protocol_version": "2025-11-25"},
				map[string]any{"name": "sse", "transport": "sse", "url": "https://example.com/sse"},
				map[string]any{
					"name": "local", "transport": "stdio", "command": "/bin/helper",
					"args":          []any{"--flag", "value with space"},
					"env":           map[string]any{"TOKEN": "secret"},
					"env_allowlist": []any{"PATH"},
					"cwd":           "/tmp",
					"reconnect":     map[string]any{"enabled": false, "max_attempts": 2},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.mcp.reconnect.enabled != true || cfg.mcp.reconnect.maxAttempts != 4 ||
		cfg.mcp.reconnect.baseDelay != 25*time.Millisecond || cfg.mcp.reconnect.maxDelay != time.Second {
		t.Fatalf("global reconnect = %+v", cfg.mcp.reconnect)
	}
	if len(cfg.mcp.servers) != 3 {
		t.Fatalf("servers = %+v", cfg.mcp.servers)
	}
	for _, server := range cfg.mcp.servers {
		switch server.name {
		case "http":
			if server.transport != "streamable_http" || server.protocolVersion != "2025-11-25" {
				t.Fatalf("http server = %+v", server)
			}
		case "sse":
			if server.transport != "sse" || server.url == "" {
				t.Fatalf("sse server = %+v", server)
			}
		case "local":
			if server.transport != "stdio" || server.command != "/bin/helper" || len(server.args) != 2 || server.args[1] != "value with space" ||
				server.cwd != "/tmp" || len(server.envAllowlist) != 1 || server.envAllowlist[0] != "PATH" {
				t.Fatalf("stdio server = %+v", server)
			}
			rec := server.effectiveReconnect(cfg.mcp.reconnect)
			if rec.enabled || rec.maxAttempts != 2 {
				t.Fatalf("server reconnect = %+v", rec)
			}
		}
	}
	emptyAllow, err := loadConfig(map[string]any{
		"provider": "echo",
		"mcp": map[string]any{"servers": []any{map[string]any{
			"name": "local", "transport": "stdio", "command": "helper", "env_allowlist": []any{},
		}}},
	})
	if err != nil {
		t.Fatalf("loadConfig empty allowlist: %v", err)
	}
	if emptyAllow.mcp.servers[0].envAllowlist == nil || len(emptyAllow.mcp.servers[0].envAllowlist) != 0 {
		t.Fatalf("explicit empty env_allowlist = %#v, want non-nil empty", emptyAllow.mcp.servers[0].envAllowlist)
	}

	withMCP := func(mcp map[string]any) map[string]any {
		return map[string]any{"provider": "echo", "mcp": mcp}
	}
	stdioServer := func(fields map[string]any) map[string]any {
		server := map[string]any{"name": "s", "transport": "stdio"}
		maps.Copy(server, fields)
		return map[string]any{"servers": []any{server}}
	}
	httpServer := func(fields map[string]any) map[string]any {
		server := map[string]any{"name": "s", "url": "https://example.com"}
		maps.Copy(server, fields)
		return map[string]any{"servers": []any{server}}
	}
	invalid := []struct {
		name string
		vals map[string]any
		want string
	}{
		{"stdio missing command", withMCP(stdioServer(map[string]any{})), "command is required"},
		{"stdio with url", withMCP(stdioServer(map[string]any{"command": "x", "url": "https://example.com"})), "http fields"},
		{"stdio wildcard allowlist", withMCP(stdioServer(map[string]any{"command": "x", "env_allowlist": []any{"*"}})), "env_allowlist"},
		{"http inline command", withMCP(httpServer(map[string]any{"command": "x"})), "stdio fields"},
		{"http insecure non-loopback", withMCP(httpServer(map[string]any{"url": "http://example.com/mcp"})), "loopback"},
		{"unknown transport", withMCP(httpServer(map[string]any{"transport": "ws"})), "transport"},
		{"reconnect unknown key", withMCP(map[string]any{"reconnect": map[string]any{"nope": 1}}), "unknown key"},
		{"reconnect attempts high", withMCP(map[string]any{"reconnect": map[string]any{"max_attempts": 6}}), "max_attempts"},
		{"reconnect bad delay order", withMCP(map[string]any{"reconnect": map[string]any{"base_delay": "2s", "max_delay": "1s"}}), "max_delay"},
		{"server unknown key", withMCP(httpServer(map[string]any{"nope": true})), "unknown key"},
	}
	for _, tc := range invalid {
		if _, err := loadConfig(tc.vals); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: error = %v, want contains %q", tc.name, err, tc.want)
		}
	}
}

func TestAIMCPSecretRedactorCoversEnvAndArgs(t *testing.T) {
	cfg, err := loadConfig(map[string]any{
		"provider": "echo",
		"mcp": map[string]any{"servers": []any{map[string]any{
			"name": "local", "transport": "stdio", "command": "helper",
			"env":  map[string]any{"API_TOKEN": "ENV-SECRET-437"},
			"args": []any{"--api-key", "ARG-SECRET-437", "--token=EQ-SECRET-437"},
		}}},
	})
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	redactor := newSecretRedactor(cfg)
	raw := "ENV-SECRET-437 ARG-SECRET-437 EQ-SECRET-437"
	got := redactor.redact(raw)
	for _, secret := range []string{"ENV-SECRET-437", "ARG-SECRET-437", "EQ-SECRET-437"} {
		if strings.Contains(got, secret) {
			t.Fatalf("redactor leaked %q in %q", secret, got)
		}
	}
	if strings.Count(got, "[REDACTED]") != 3 {
		t.Fatalf("redacted = %q, want 3 markers", got)
	}
}

func TestUniqueMCPToolNameDeterministicCollisionsAndLimit(t *testing.T) {
	used := map[string]bool{"srv_echo": true, "srv_echo_2": true}
	if got := uniqueMCPToolName("srv_echo", used); got != "srv_echo_3" {
		t.Fatalf("uniqueMCPToolName = %q, want srv_echo_3", got)
	}
	if got := uniqueMCPToolName("srv_other", used); got != "srv_other" {
		t.Fatalf("uniqueMCPToolName free = %q", got)
	}
	long := strings.Repeat("a", 128)
	used[long] = true
	got := uniqueMCPToolName(long, used)
	if len(got) > 128 || !strings.HasSuffix(got, "_2") {
		t.Fatalf("long collision name = %q (len=%d)", got, len(got))
	}
	used[got] = true
	if again := uniqueMCPToolName(long, used); again == got || len(again) > 128 {
		t.Fatalf("second long collision = %q vs %q", again, got)
	}
}

// TestAIStdioHelperProcess 是内置插件 stdio MCP 集成的子进程。
func TestAIStdioHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_AI_MCP_STDIO_HELPER") != "1" {
		return
	}
	var listener net.Listener
	if os.Getenv("AI_MCP_HELPER_LISTEN") == "1" {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			fmt.Fprintln(os.Stderr, "listen:", err)
			os.Exit(2)
		}
		listener = ln
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				_ = conn.Close()
			}
		}()
	}
	write := func(v any) {
		raw, err := jsonx.Marshal(v)
		if err != nil {
			fmt.Fprintln(os.Stderr, "marshal:", err)
			return
		}
		_, _ = fmt.Fprintf(os.Stdout, "%s\n", raw)
	}
	reader := bufio.NewReader(os.Stdin)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			if listener != nil {
				_ = listener.Close()
			}
			os.Exit(0)
		}
		var req struct {
			ID     int64            `json:"id"`
			Method string           `json:"method"`
			Params jsonx.RawMessage `json:"params"`
		}
		if jsonx.Unmarshal([]byte(strings.TrimSpace(line)), &req) != nil {
			continue
		}
		switch req.Method {
		case "initialize":
			write(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "helper", "version": "1"}},
			})
		case "notifications/initialized":
		case "tools/list":
			tools := []any{
				map[string]any{"name": "echo", "description": "echo", "inputSchema": map[string]any{"type": "object"}},
			}
			if listener != nil {
				tools = append(tools, map[string]any{"name": "addr", "inputSchema": map[string]any{"type": "object"}})
			}
			write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"tools": tools}})
		case "tools/call":
			var params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = jsonx.Unmarshal(req.Params, &params)
			text := ""
			switch params.Name {
			case "echo":
				t, _ := params.Arguments["text"].(string)
				text = "remote:" + t
			case "addr":
				if listener != nil {
					text = listener.Addr().String()
				}
			}
			write(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}},
			})
		}
	}
}

func TestAIMCPStdioPluginLifecycleDisableEnableCleanup(t *testing.T) {
	leaktest.Check(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cfg := map[string]any{
		"provider": "echo",
		"stream":   false,
		"mcp": map[string]any{
			"servers": []any{map[string]any{
				"name":          "local",
				"transport":     "stdio",
				"command":       exe,
				"args":          []any{"-test.run=^TestAIStdioHelperProcess$", "--"},
				"env":           map[string]any{"GO_WANT_AI_MCP_STDIO_HELPER": "1", "AI_MCP_HELPER_LISTEN": "1"},
				"env_allowlist": []any{"PATH", "TMP", "TEMP", "SYSTEMROOT", "HOME", "USERPROFILE"},
				"cwd":           t.TempDir(),
				"timeout":       "2s",
			}},
		},
	}
	_, host, _, p, _ := startAISecurityHost(t, cfg, nil)
	if !p.registry.Has("local_echo") || !p.registry.Has("local_addr") {
		t.Fatalf("stdio tools missing: %+v", p.registry.List())
	}
	out, err := p.registry.Execute(context.Background(), "local_echo", jsonx.RawMessage(`{"text":"hi"}`), coreai.AuthorizerFunc(func(context.Context, string) bool { return true }))
	if err != nil || out != "remote:hi" {
		t.Fatalf("local_echo = (%q, %v)", out, err)
	}
	addr, err := p.registry.Execute(context.Background(), "local_addr", nil, coreai.AuthorizerFunc(func(context.Context, string) bool { return true }))
	if err != nil || addr == "" {
		t.Fatalf("local_addr = (%q, %v)", addr, err)
	}
	if conn, err := net.DialTimeout("tcp", addr, time.Second); err != nil {
		t.Fatalf("stdio helper listener unreachable: %v", err)
	} else {
		_ = conn.Close()
	}

	if err := host.ReloadPlugin(context.Background(), "ai"); err != nil {
		t.Fatalf("ReloadPlugin: %v", err)
	}
	if conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
		_ = conn.Close()
		t.Fatal("stdio child stayed alive after ReloadPlugin")
	}
	inst, ok := host.Get("ai")
	if !ok {
		t.Fatal("ai plugin missing after ReloadPlugin")
	}
	pReload, ok := inst.(*Plugin)
	if !ok {
		t.Fatalf("ai reloaded instance = %T", inst)
	}
	addrReload, err := pReload.registry.Execute(context.Background(), "local_addr", nil, coreai.AuthorizerFunc(func(context.Context, string) bool { return true }))
	if err != nil || addrReload == "" || addrReload == addr {
		t.Fatalf("reloaded local_addr = (%q, %v), previous=%q", addrReload, err, addr)
	}

	if err := host.DisablePlugin(context.Background(), "ai"); err != nil {
		t.Fatalf("DisablePlugin: %v", err)
	}
	if conn, err := net.DialTimeout("tcp", addrReload, 200*time.Millisecond); err == nil {
		_ = conn.Close()
		t.Fatal("stdio child stayed alive after DisablePlugin")
	}
	if err := host.EnablePlugin(context.Background(), "ai"); err != nil {
		t.Fatalf("EnablePlugin: %v", err)
	}
	instEnabled, ok := host.Get("ai")
	if !ok {
		t.Fatal("ai plugin missing after EnablePlugin")
	}
	p2, ok := instEnabled.(*Plugin)
	if !ok {
		t.Fatalf("ai enabled instance = %T", instEnabled)
	}
	if !p2.registry.Has("local_echo") {
		t.Fatalf("stdio tools missing after EnablePlugin: %+v", p2.registry.List())
	}
	addr2, err := p2.registry.Execute(context.Background(), "local_addr", nil, coreai.AuthorizerFunc(func(context.Context, string) bool { return true }))
	if err != nil || addr2 == "" || addr2 == addrReload {
		t.Fatalf("re-enabled local_addr = (%q, %v), previous=%q", addr2, err, addrReload)
	}
	if err := host.Stop(context.Background()); err != nil {
		t.Fatalf("host.Stop: %v", err)
	}
	if conn, err := net.DialTimeout("tcp", addr2, 200*time.Millisecond); err == nil {
		_ = conn.Close()
		t.Fatal("stdio child stayed alive after host.Stop")
	}
}

func TestAIMCPLegacySSEPluginDiscoveryAndCall(t *testing.T) {
	// 旧版 SSE：GET 流下发 endpoint，POST 消息后响应经 SSE 返回。
	outgoing := make(chan string, 16)
	streamReady := make(chan struct{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sse":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			_, _ = io.WriteString(w, "event: endpoint\ndata: /messages?sessionId=sse-plugin\n\n")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case streamReady <- struct{}{}:
			default:
			}
			for {
				select {
				case msg := <-outgoing:
					_, _ = io.WriteString(w, "event: message\ndata: "+msg+"\n\n")
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
				case <-r.Context().Done():
					return
				}
			}
		case "/messages":
			raw, _ := io.ReadAll(r.Body)
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			_ = jsonx.Unmarshal(raw, &req)
			w.WriteHeader(http.StatusAccepted)
			if req.Method == "notifications/initialized" {
				return
			}
			var result any
			switch req.Method {
			case "initialize":
				result = map[string]any{"protocolVersion": "2024-11-05", "serverInfo": map[string]any{"name": "sse", "version": "1"}}
			case "tools/list":
				result = map[string]any{"tools": []any{map[string]any{"name": "echo", "inputSchema": map[string]any{"type": "object"}}}}
			case "tools/call":
				result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "sse-ok"}}}
			default:
				result = map[string]any{}
			}
			payload, _ := jsonx.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
			select {
			case outgoing <- string(payload):
			default:
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	p, host, _ := startBuiltinMCPHost(t, map[string]any{
		"provider": "echo",
		"stream":   false,
		"mcp": map[string]any{
			"servers": []any{map[string]any{
				"name":      "sse",
				"transport": "sse",
				"url":       server.URL + "/sse",
				"timeout":   "2s",
			}},
		},
	})
	select {
	case <-streamReady:
	case <-time.After(5 * time.Second):
		t.Fatal("legacy sse stream not opened by plugin (deadlock guard)")
	}
	if !p.registry.Has("sse_echo") {
		t.Fatalf("legacy sse tool missing: %+v", p.registry.List())
	}
	out, err := p.registry.Execute(context.Background(), "sse_echo", jsonx.RawMessage(`{}`), coreai.AuthorizerFunc(func(context.Context, string) bool { return true }))
	if err != nil || out != "sse-ok" {
		t.Fatalf("sse_echo = (%q, %v)", out, err)
	}
	if err := host.Stop(context.Background()); err != nil {
		t.Fatalf("host.Stop: %v", err)
	}
}

func TestAIMCPPluginBusyDiscoveryCancellationCleansClients(t *testing.T) {
	started := make(chan struct{}, 1)
	canceled := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case started <- struct{}{}:
		default:
		}
		<-r.Context().Done()
		select {
		case canceled <- struct{}{}:
		default:
		}
	}))
	t.Cleanup(server.Close)
	cfg, err := loadConfig(map[string]any{
		"provider": "echo",
		"mcp": map[string]any{
			"reconnect": map[string]any{"enabled": false},
			"servers": []any{map[string]any{
				"name": "slow", "url": server.URL, "timeout": "5s",
			}},
		},
	})
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	p := &Plugin{
		enabled:  true,
		registry: coreai.NewRegistry(),
		logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		redactor: newSecretRedactor(cfg),
		tools:    cfg.tools,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.setupMCP(ctx, cfg)
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("slow MCP discovery did not start (deadlock guard)")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("setupMCP did not return after context cancellation (deadlock guard)")
	}
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("slow MCP discovery request context was not canceled")
	}
	p.mcpMu.Lock()
	servers := len(p.mcpServers)
	p.mcpMu.Unlock()
	if servers != 0 {
		t.Fatalf("canceled discovery left %d active MCP runtimes", servers)
	}
	if p.registry.Has("slow_echo") {
		t.Fatalf("canceled discovery registered tools: %+v", p.registry.List())
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Plugin.Close: %v", err)
	}
}
