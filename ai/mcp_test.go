package ai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

type mcpTestServer struct {
	mu      sync.Mutex
	session string
	sseList bool
	calls   []string
}

func (s *mcpTestServer) handler(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var req struct {
		JSONRPC string         `json:"jsonrpc"`
		ID      int64          `json:"id"`
		Method  string         `json:"method"`
		Params  map[string]any `json:"params"`
	}
	if err := jsonx.Unmarshal(raw, &req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.calls = append(s.calls, req.Method)
	session := s.session
	s.mu.Unlock()
	if req.Method == "initialize" {
		s.mu.Lock()
		s.session = "session-1"
		s.mu.Unlock()
		w.Header().Set("Mcp-Session-Id", "session-1")
		writeRPC(w, req.ID, map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "test", "version": "1.0.0"},
		}, nil)
		return
	}
	if req.Method == "notifications/initialized" {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if session == "" || r.Header.Get("Mcp-Session-Id") != session {
		http.Error(w, "missing session", http.StatusBadRequest)
		return
	}
	switch req.Method {
	case "tools/list":
		result := map[string]any{
			"tools": []map[string]any{
				{
					"name":        "echo",
					"description": "echo text",
					"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}},
				},
			},
		}
		if s.sseList {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			data, _ := jsonx.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
			_, _ = io.WriteString(w, "event: message\n")
			_, _ = io.WriteString(w, "data: "+string(data)+"\n\n")
			return
		}
		writeRPC(w, req.ID, result, nil)
	case "tools/call":
		name, _ := req.Params["name"].(string)
		args, _ := req.Params["arguments"].(map[string]any)
		switch name {
		case "echo":
			text, _ := args["text"].(string)
			writeRPC(w, req.ID, map[string]any{
				"content": []map[string]any{{"type": "text", "text": "remote:" + text}},
				"isError": false,
			}, nil)
		case "fail":
			writeRPC(w, req.ID, map[string]any{
				"content": []map[string]any{{"type": "text", "text": "tool failed"}},
				"isError": true,
			}, nil)
		default:
			writeRPC(w, req.ID, nil, map[string]any{"code": -32602, "message": "unknown tool"})
		}
	default:
		writeRPC(w, req.ID, nil, map[string]any{"code": -32601, "message": "method not found"})
	}
}

func writeRPC(w http.ResponseWriter, id int64, result, rpcErr any) {
	payload := map[string]any{"jsonrpc": "2.0", "id": id}
	if rpcErr != nil {
		payload["error"] = rpcErr
	} else {
		payload["result"] = result
	}
	raw, _ := jsonx.Marshal(payload)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}

func newTestMCPClient(t *testing.T, server *mcpTestServer) (*MCPClient, *httptest.Server) {
	t.Helper()
	httpServer := httptest.NewServer(http.HandlerFunc(server.handler))
	t.Cleanup(httpServer.Close)
	client, err := NewMCPClient(MCPConfig{Name: "srv", URL: httpServer.URL, Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	return client, httpServer
}

func TestMCPClientInitializeAndDiscoverTools(t *testing.T) {
	server := &mcpTestServer{}
	client, _ := newTestMCPClient(t, server)
	ctx := context.Background()
	result, err := client.Initialize(ctx)
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if result.ProtocolVersion != "2025-06-18" || result.ServerInfo.Name != "test" {
		t.Fatalf("initialize result = %+v", result)
	}
	if client.SessionID() != "session-1" || !client.Initialized() {
		t.Fatalf("session=%q initialized=%v", client.SessionID(), client.Initialized())
	}
	tools, err := client.Tools(ctx)
	if err != nil {
		t.Fatalf("Tools: %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "echo" {
		t.Fatalf("tools = %+v", tools)
	}
	spec := tools[0].AsTool("srv")
	if spec.Name != "srv_echo" || spec.Permission != "ai.tool.srv.echo" {
		t.Fatalf("tool spec = %+v", spec)
	}
	out, err := client.ToolExecutor("echo").Execute(ctx, jsonx.RawMessage(`{"text":"hi"}`))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if out != "remote:hi" {
		t.Fatalf("out = %q", out)
	}
}

func TestMCPClientToolErrors(t *testing.T) {
	server := &mcpTestServer{}
	client, _ := newTestMCPClient(t, server)
	ctx := context.Background()
	if _, err := client.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if _, err := client.CallTool(ctx, "fail", nil); !errors.Is(err, ErrMCPToolError) {
		t.Fatalf("tool error = %v", err)
	}
	_, err := client.CallTool(ctx, "missing", nil)
	var mcpErr *MCPError
	if !errors.As(err, &mcpErr) || mcpErr.Code != -32602 {
		t.Fatalf("rpc error = %#v", err)
	}
}

func TestMCPClientSSEResponse(t *testing.T) {
	server := &mcpTestServer{sseList: true}
	client, _ := newTestMCPClient(t, server)
	ctx := context.Background()
	if _, err := client.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	tools, err := client.Tools(ctx)
	if err != nil {
		t.Fatalf("Tools over SSE: %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "echo" {
		t.Fatalf("tools = %+v", tools)
	}
}

func TestMCPClientTimeout(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseHandler := func() { releaseOnce.Do(func() { close(release) }) }
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(httpServer.Close)
	t.Cleanup(releaseHandler)
	client, err := NewMCPClient(MCPConfig{Name: "srv", URL: httpServer.URL, Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := client.Initialize(ctx)
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("server handler did not receive request (deadlock guard)")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, ErrMCPTimeout) {
			t.Fatalf("timeout error = %v, want ErrMCPTimeout", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Initialize did not return after cancel (deadlock guard)")
	}
}

func TestMCPClientRequiresInitialization(t *testing.T) {
	server := &mcpTestServer{}
	client, _ := newTestMCPClient(t, server)
	if _, err := client.Tools(context.Background()); !errors.Is(err, ErrMCPNotInitialized) {
		t.Fatalf("Tools before initialize = %v", err)
	}
	if _, err := client.CallTool(context.Background(), "echo", nil); !errors.Is(err, ErrMCPNotInitialized) {
		t.Fatalf("CallTool before initialize = %v", err)
	}
}

func TestMCPConfigValidation(t *testing.T) {
	if _, err := NewMCPClient(MCPConfig{Name: "bad name", URL: "https://example.com/mcp"}); err == nil {
		t.Fatal("expected invalid name to fail")
	}
	if _, err := NewMCPClient(MCPConfig{Name: "srv", URL: ""}); err == nil {
		t.Fatal("expected empty url to fail")
	}
	if _, err := NewMCPClient(MCPConfig{Name: "srv", URL: "ftp://example.com"}); err == nil {
		t.Fatal("expected non-http url to fail")
	}
	if _, err := NewMCPClient(MCPConfig{Name: "srv", URL: "http://example.com/mcp"}); err == nil {
		t.Fatal("expected insecure non-loopback url to fail")
	}
	if _, err := NewMCPClient(MCPConfig{Name: "srv", URL: "http://example.com/mcp", AllowInsecureHTTP: true}); err != nil {
		t.Fatalf("allow insecure: %v", err)
	}
	if _, err := NewMCPClient(MCPConfig{Name: "srv", URL: "http://127.0.0.1:1/mcp"}); err != nil {
		t.Fatalf("loopback http: %v", err)
	}
}

func TestMCPToolName(t *testing.T) {
	if got := MCPToolName("my server", "do/thing"); got != "my-z20server_do-z2fthing" {
		t.Fatalf("MCPToolName = %q", got)
	}
	if got := ToolPermission("srv", "echo"); got != "ai.tool.srv.echo" {
		t.Fatalf("ToolPermission = %q", got)
	}
}
