package ai

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

type mcpCapturedRequest struct {
	method  string
	headers http.Header
	params  map[string]any
}

type mcpCaptureServer struct {
	mu       sync.Mutex
	requests []mcpCapturedRequest
	handler  func(w http.ResponseWriter, r *http.Request, id int64, method string, params map[string]any)
}

func (s *mcpCaptureServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	var req struct {
		ID     int64          `json:"id"`
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	if err := jsonx.Unmarshal(raw, &req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.requests = append(s.requests, mcpCapturedRequest{method: req.Method, headers: r.Header.Clone(), params: req.Params})
	s.mu.Unlock()
	s.handler(w, r, req.ID, req.Method, req.Params)
}

func (s *mcpCaptureServer) snapshot() []mcpCapturedRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]mcpCapturedRequest(nil), s.requests...)
}

func writeMCPJSONRPC(w http.ResponseWriter, id int64, result, rpcErr any) {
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

func TestMCPClientPropagatesConfiguredHeadersAndSession(t *testing.T) {
	server := &mcpCaptureServer{}
	server.handler = func(w http.ResponseWriter, r *http.Request, id int64, method string, params map[string]any) {
		switch method {
		case "initialize":
			if params["protocolVersion"] != "2025-11-25" {
				t.Errorf("protocolVersion = %v", params["protocolVersion"])
			}
			info, _ := params["clientInfo"].(map[string]any)
			if info["name"] != "remilia-test" || info["version"] != "2.6.0" {
				t.Errorf("clientInfo = %+v", params["clientInfo"])
			}
			w.Header().Set("Mcp-Session-Id", "sess-42")
			writeMCPJSONRPC(w, id, map[string]any{
				"protocolVersion": "2025-11-25",
				"capabilities":    map[string]any{},
				"serverInfo":      map[string]any{"name": "srv", "version": "1"},
			}, nil)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			writeMCPJSONRPC(w, id, map[string]any{"tools": []map[string]any{{
				"name":        "echo",
				"description": "echo",
				"inputSchema": map[string]any{"type": "object"},
			}}}, nil)
		case "tools/call":
			writeMCPJSONRPC(w, id, map[string]any{
				"content": []map[string]any{{"type": "text", "text": "ok"}},
			}, nil)
		default:
			writeMCPJSONRPC(w, id, nil, map[string]any{"code": -32601, "message": "not found"})
		}
	}
	httpServer := httptest.NewServer(server)
	t.Cleanup(httpServer.Close)

	client, err := NewMCPClient(MCPConfig{
		Name:            "srv",
		URL:             httpServer.URL,
		Timeout:         2 * time.Second,
		Headers:         map[string]string{"Authorization": "Bearer MCP-HEADER-SENTINEL", "X-Custom": "custom-value", " ": "ignored"},
		ClientName:      "remilia-test",
		ClientVersion:   "2.6.0",
		ProtocolVersion: "2025-11-25",
	})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	ctx := context.Background()
	if _, err := client.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if _, err := client.Tools(ctx); err != nil {
		t.Fatalf("Tools: %v", err)
	}
	if out, err := client.CallTool(ctx, "echo", jsonx.RawMessage(`{"text":"hi"}`)); err != nil || out != "ok" {
		t.Fatalf("CallTool = %q, %v", out, err)
	}

	requests := server.snapshot()
	if len(requests) != 4 {
		t.Fatalf("requests = %d, want 4 (initialize, notify, tools/list, tools/call)", len(requests))
	}
	wantMethods := []string{"initialize", "notifications/initialized", "tools/list", "tools/call"}
	for i, req := range requests {
		if req.method != wantMethods[i] {
			t.Fatalf("request[%d] method = %q, want %q", i, req.method, wantMethods[i])
		}
		if got := req.headers.Get("Authorization"); got != "Bearer MCP-HEADER-SENTINEL" {
			t.Fatalf("request[%d] Authorization = %q", i, got)
		}
		if got := req.headers.Get("X-Custom"); got != "custom-value" {
			t.Fatalf("request[%d] X-Custom = %q", i, got)
		}
		if got := req.headers.Get("Accept"); !strings.Contains(got, "application/json") || !strings.Contains(got, "text/event-stream") {
			t.Fatalf("request[%d] Accept = %q", i, got)
		}
		if got := req.headers.Get("Content-Type"); got != "application/json" {
			t.Fatalf("request[%d] Content-Type = %q", i, got)
		}
		session := req.headers.Get("Mcp-Session-Id")
		if i == 0 && session != "" {
			t.Fatalf("initialize sent Mcp-Session-Id %q before session existed", session)
		}
		if i > 0 && session != "sess-42" {
			t.Fatalf("request[%d] Mcp-Session-Id = %q, want sess-42", i, session)
		}
	}
}

func TestMCPClientMultiEventSSE(t *testing.T) {
	t.Run("ignores other ids and reads target event", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var req struct {
				ID     int64  `json:"id"`
				Method string `json:"method"`
			}
			if err := jsonx.Unmarshal(raw, &req); err != nil {
				t.Errorf("decode: %v", err)
			}
			switch req.Method {
			case "initialize":
				w.Header().Set("Mcp-Session-Id", "s1")
				writeMCPJSONRPC(w, req.ID, map[string]any{
					"protocolVersion": "2025-06-18",
					"capabilities":    map[string]any{},
					"serverInfo":      map[string]any{"name": "s", "version": "1"},
				}, nil)
			case "notifications/initialized":
				w.WriteHeader(http.StatusAccepted)
			case "tools/list":
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, ": keepalive\n\n")
				_, _ = io.WriteString(w, "event: message\nid: 1\n")
				other, _ := jsonx.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID + 100, "result": map[string]any{"tools": []any{}}})
				_, _ = io.WriteString(w, "data: "+string(other)+"\n\n")
				target, _ := jsonx.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"tools": []map[string]any{{
					"name":        "sse_tool",
					"description": "from second event",
					"inputSchema": map[string]any{"type": "object"},
				}}}})
				_, _ = io.WriteString(w, "event: message\n")
				_, _ = io.WriteString(w, "data: "+string(target)+"\n\n")
			default:
				writeMCPJSONRPC(w, req.ID, nil, map[string]any{"code": -32601, "message": "no"})
			}
		}))
		t.Cleanup(server.Close)
		client, err := NewMCPClient(MCPConfig{Name: "srv", URL: server.URL})
		if err != nil {
			t.Fatalf("NewMCPClient: %v", err)
		}
		ctx := context.Background()
		if _, err := client.Initialize(ctx); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		tools, err := client.Tools(ctx)
		if err != nil {
			t.Fatalf("Tools: %v", err)
		}
		if len(tools) != 1 || tools[0].Name != "sse_tool" {
			t.Fatalf("tools = %+v", tools)
		}
	})

	t.Run("sse without matching response", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var req struct {
				ID     int64  `json:"id"`
				Method string `json:"method"`
			}
			_ = jsonx.Unmarshal(raw, &req)
			switch req.Method {
			case "initialize":
				w.Header().Set("Mcp-Session-Id", "s1")
				writeMCPJSONRPC(w, req.ID, map[string]any{"protocolVersion": "2025-06-18"}, nil)
			case "notifications/initialized":
				w.WriteHeader(http.StatusAccepted)
			case "tools/list":
				w.Header().Set("Content-Type", "text/event-stream")
				other, _ := jsonx.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID + 5, "result": map[string]any{}})
				_, _ = io.WriteString(w, "data: "+string(other)+"\n\n")
			}
		}))
		t.Cleanup(server.Close)
		client, err := NewMCPClient(MCPConfig{Name: "srv", URL: server.URL})
		if err != nil {
			t.Fatalf("NewMCPClient: %v", err)
		}
		ctx := context.Background()
		if _, err := client.Initialize(ctx); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		_, err = client.Tools(ctx)
		if !errors.Is(err, ErrMCPProtocol) || !strings.Contains(err.Error(), "without response") {
			t.Fatalf("Tools error = %v, want ErrMCPProtocol without response", err)
		}
	})
}

func TestMCPClientInitializeNotificationFailure(t *testing.T) {
	var failNotify, inited atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		_ = jsonx.Unmarshal(raw, &req)
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "sess-init")
			writeMCPJSONRPC(w, req.ID, map[string]any{
				"protocolVersion": "2025-06-18",
				"serverInfo":      map[string]any{"name": "srv", "version": "1"},
			}, nil)
		case "notifications/initialized":
			if failNotify.Load() {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":0,"error":{"code":-32000,"message":"denied"}}`)
				return
			}
			inited.Store(true)
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			if !inited.Load() {
				writeMCPJSONRPC(w, req.ID, nil, map[string]any{"code": -32002, "message": "not initialized"})
				return
			}
			writeMCPJSONRPC(w, req.ID, map[string]any{"tools": []any{}}, nil)
		}
	}))
	t.Cleanup(server.Close)

	client, err := NewMCPClient(MCPConfig{Name: "srv", URL: server.URL})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	ctx := context.Background()
	failNotify.Store(true)
	result, err := client.Initialize(ctx)
	if err == nil {
		t.Fatal("Initialize succeeded despite notification failure")
	}
	var mcpErr *MCPError
	if !errors.As(err, &mcpErr) || mcpErr.Status != http.StatusInternalServerError {
		t.Fatalf("notification error = %#v, want MCPError status 500", err)
	}
	if result.ServerInfo.Name != "srv" {
		t.Fatalf("initialize result lost on notification failure: %+v", result)
	}
	if client.Initialized() {
		t.Fatal("client marked initialized after notification failure")
	}
	if _, err := client.Tools(ctx); !errors.Is(err, ErrMCPNotInitialized) {
		t.Fatalf("Tools after failed init = %v, want ErrMCPNotInitialized", err)
	}
	if _, err := client.CallTool(ctx, "echo", nil); !errors.Is(err, ErrMCPNotInitialized) {
		t.Fatalf("CallTool after failed init = %v, want ErrMCPNotInitialized", err)
	}

	failNotify.Store(false)
	if _, err := client.Initialize(ctx); err != nil {
		t.Fatalf("second Initialize: %v", err)
	}
	if !client.Initialized() || client.SessionID() != "sess-init" {
		t.Fatalf("initialized=%v session=%q", client.Initialized(), client.SessionID())
	}
	if _, err := client.Tools(ctx); err != nil {
		t.Fatalf("Tools after recovery: %v", err)
	}
}

func TestMCPClientResponseSizeAndProtocolLimits(t *testing.T) {
	newInitialized := func(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, id int64, method string)) *MCPClient {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var req struct {
				ID     int64  `json:"id"`
				Method string `json:"method"`
			}
			_ = jsonx.Unmarshal(raw, &req)
			if req.Method == "initialize" {
				w.Header().Set("Mcp-Session-Id", "s1")
				writeMCPJSONRPC(w, req.ID, map[string]any{"protocolVersion": "2025-06-18"}, nil)
				return
			}
			if req.Method == "notifications/initialized" {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			handler(w, r, req.ID, req.Method)
		}))
		t.Cleanup(server.Close)
		client, err := NewMCPClient(MCPConfig{Name: "srv", URL: server.URL, Timeout: 5 * time.Second})
		if err != nil {
			t.Fatalf("NewMCPClient: %v", err)
		}
		if _, err := client.Initialize(context.Background()); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		return client
	}

	t.Run("json body exceeds limit", func(t *testing.T) {
		client := newInitialized(t, func(w http.ResponseWriter, r *http.Request, id int64, method string) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"text":"`, id))
			chunk := strings.Repeat("x", 1<<20)
			for written := 0; written <= maxMCPResponseBytes; written += len(chunk) {
				_, _ = io.WriteString(w, chunk)
			}
			_, _ = io.WriteString(w, `"}}`)
		})
		_, err := client.Tools(context.Background())
		if !errors.Is(err, ErrMCPProtocol) || !strings.Contains(err.Error(), "response exceeds") {
			t.Fatalf("Tools error = %v, want ErrMCPProtocol response exceeds", err)
		}
	})

	t.Run("empty body", func(t *testing.T) {
		client := newInitialized(t, func(w http.ResponseWriter, r *http.Request, id int64, method string) {
			w.Header().Set("Content-Type", "application/json")
		})
		_, err := client.Tools(context.Background())
		if !errors.Is(err, ErrMCPProtocol) || !strings.Contains(err.Error(), "empty body") {
			t.Fatalf("Tools error = %v, want ErrMCPProtocol empty body", err)
		}
	})

	t.Run("id mismatch and malformed json", func(t *testing.T) {
		client := newInitialized(t, func(w http.ResponseWriter, r *http.Request, id int64, method string) {
			writeMCPJSONRPC(w, id+42, map[string]any{"tools": []any{}}, nil)
		})
		if _, err := client.Tools(context.Background()); !errors.Is(err, ErrMCPProtocol) || !strings.Contains(err.Error(), "id mismatch") {
			t.Fatalf("id mismatch error = %v", err)
		}

		bad := newInitialized(t, func(w http.ResponseWriter, r *http.Request, id int64, method string) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{not json`)
		})
		if _, err := bad.Tools(context.Background()); !errors.Is(err, ErrMCPProtocol) || !strings.Contains(err.Error(), "decode") {
			t.Fatalf("malformed json error = %v", err)
		}
	})

	t.Run("sse line exceeds scanner limit", func(t *testing.T) {
		client := newInitialized(t, func(w http.ResponseWriter, r *http.Request, id int64, method string) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: "+strings.Repeat("y", maxMCPResponseBytes+1)+"\n\n")
		})
		_, err := client.Tools(context.Background())
		if !errors.Is(err, ErrMCPProtocol) || !strings.Contains(err.Error(), "read sse stream") {
			t.Fatalf("oversized SSE error = %v, want ErrMCPProtocol read sse stream", err)
		}
	})

	t.Run("sse malformed event", func(t *testing.T) {
		client := newInitialized(t, func(w http.ResponseWriter, r *http.Request, id int64, method string) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {not-json}\n\n")
		})
		_, err := client.Tools(context.Background())
		if !errors.Is(err, ErrMCPProtocol) || !strings.Contains(err.Error(), "decode sse message") {
			t.Fatalf("malformed SSE error = %v", err)
		}
	})
}

func TestMCPClientNonTextContentAndTruncation(t *testing.T) {
	var payloadMu sync.Mutex
	var payload map[string]any
	setPayload := func(value map[string]any) {
		payloadMu.Lock()
		payload = value
		payloadMu.Unlock()
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		_ = jsonx.Unmarshal(raw, &req)
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "s1")
			writeMCPJSONRPC(w, req.ID, map[string]any{"protocolVersion": "2025-06-18"}, nil)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/call":
			payloadMu.Lock()
			current := payload
			payloadMu.Unlock()
			writeMCPJSONRPC(w, req.ID, current, nil)
		default:
			writeMCPJSONRPC(w, req.ID, nil, map[string]any{"code": -32601, "message": "no"})
		}
	}))
	t.Cleanup(server.Close)
	client, err := NewMCPClient(MCPConfig{Name: "srv", URL: server.URL})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	ctx := context.Background()
	if _, err := client.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	t.Run("non-text and empty content", func(t *testing.T) {
		setPayload(map[string]any{"content": []map[string]any{
			{"type": "text", "text": "first"},
			{"type": "image", "data": "aGVsbG8=", "mimeType": "image/png"},
		}})
		out, err := client.CallTool(ctx, "mixed", nil)
		if err != nil {
			t.Fatalf("CallTool: %v", err)
		}
		if !strings.Contains(out, "first") || !strings.Contains(out, `[image]`) || !strings.Contains(out, `"mimeType":"image/png"`) {
			t.Fatalf("rendered output = %q", out)
		}

		setPayload(map[string]any{"content": []any{}})
		out, err = client.CallTool(ctx, "empty", nil)
		if err != nil || out != "（工具没有返回文本内容）" {
			t.Fatalf("empty content output = %q, %v", out, err)
		}
	})

	t.Run("long utf8 content truncates on rune boundary", func(t *testing.T) {
		setPayload(map[string]any{"content": []map[string]any{
			{"type": "text", "text": strings.Repeat("中", maxMCPToolOutputBytes)},
		}})
		out, err := client.CallTool(ctx, "big", nil)
		if err != nil {
			t.Fatalf("CallTool: %v", err)
		}
		suffix := "\n…（结果已截断）"
		if !strings.HasSuffix(out, suffix) {
			t.Fatalf("truncated output suffix missing: %q", out[len(out)-min(len(out), 64):])
		}
		if !utf8.ValidString(out) {
			t.Fatal("truncated output is not valid UTF-8")
		}
		if len(out) > maxMCPToolOutputBytes+len(suffix) {
			t.Fatalf("truncated output length = %d, want <= %d", len(out), maxMCPToolOutputBytes+len(suffix))
		}
	})

	t.Run("isError preserves rendered content and returns error", func(t *testing.T) {
		setPayload(map[string]any{
			"content": []map[string]any{{"type": "text", "text": "remote failure detail"}},
			"isError": true,
		})
		out, err := client.CallTool(ctx, "fail", nil)
		if !errors.Is(err, ErrMCPToolError) || !strings.Contains(out, "remote failure detail") {
			t.Fatalf("CallTool isError = %q, %v", out, err)
		}
	})
}

func TestMCPClientRecoveryAfterNotFoundAndAuthFailure(t *testing.T) {
	var requireAuth, dropSession atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		_ = jsonx.Unmarshal(raw, &req)
		if requireAuth.Load() && r.Header.Get("Authorization") != "Bearer allowed" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32001,"message":"unauthorized"}}`)
			return
		}
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "sess-recover")
			writeMCPJSONRPC(w, req.ID, map[string]any{"protocolVersion": "2025-06-18"}, nil)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			if dropSession.Load() {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			writeMCPJSONRPC(w, req.ID, map[string]any{"tools": []any{}}, nil)
		case "tools/call":
			if dropSession.Load() && r.Header.Get("Mcp-Session-Id") != "" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			writeMCPJSONRPC(w, req.ID, map[string]any{"content": []any{}}, nil)
		default:
			writeMCPJSONRPC(w, req.ID, nil, map[string]any{"code": -32601, "message": "no"})
		}
	}))
	t.Cleanup(server.Close)
	ctx := context.Background()

	t.Run("auth failure", func(t *testing.T) {
		requireAuth.Store(true)
		defer requireAuth.Store(false)
		bad, err := NewMCPClient(MCPConfig{Name: "srv", URL: server.URL, Headers: map[string]string{"Authorization": "Bearer wrong"}})
		if err != nil {
			t.Fatalf("NewMCPClient: %v", err)
		}
		_, err = bad.Initialize(ctx)
		var mcpErr *MCPError
		if !errors.As(err, &mcpErr) || mcpErr.Status != http.StatusUnauthorized || mcpErr.Code != -32001 {
			t.Fatalf("auth failure error = %#v", err)
		}
		if bad.Initialized() {
			t.Fatal("client initialized after auth failure")
		}
		good, err := NewMCPClient(MCPConfig{Name: "srv", URL: server.URL, Headers: map[string]string{"Authorization": "Bearer allowed"}})
		if err != nil {
			t.Fatalf("NewMCPClient good: %v", err)
		}
		if _, err := good.Initialize(ctx); err != nil {
			t.Fatalf("Initialize with valid auth: %v", err)
		}
	})

	t.Run("404 resets session and requires reinitialize", func(t *testing.T) {
		requireAuth.Store(false)
		client, err := NewMCPClient(MCPConfig{Name: "srv", URL: server.URL})
		if err != nil {
			t.Fatalf("NewMCPClient: %v", err)
		}
		if _, err := client.Initialize(ctx); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		// 强制服务端会话失效：下一次 tools/list 返回 404。
		dropSession.Store(true)
		_, err = client.Tools(ctx)
		dropSession.Store(false)
		var mcpErr *MCPError
		if !errors.As(err, &mcpErr) || mcpErr.Status != http.StatusNotFound {
			t.Fatalf("404 error = %#v", err)
		}
		if client.Initialized() || client.SessionID() != "" {
			t.Fatalf("after 404 initialized=%v session=%q, want false/empty", client.Initialized(), client.SessionID())
		}
		if _, err := client.CallTool(ctx, "echo", nil); !errors.Is(err, ErrMCPNotInitialized) {
			t.Fatalf("CallTool after 404 = %v, want ErrMCPNotInitialized", err)
		}
		if _, err := client.Initialize(ctx); err != nil {
			t.Fatalf("re-Initialize: %v", err)
		}
		if _, err := client.Tools(ctx); err != nil {
			t.Fatalf("Tools after re-Initialize: %v", err)
		}
	})
}

func TestMCPClientValidationAndRedirectPolicy(t *testing.T) {
	valid := []MCPConfig{
		{Name: "srv", URL: "https://example.com/mcp"},
		{Name: "srv", URL: "https://[2001:db8::1]/mcp"},
		{Name: "srv", URL: "http://[::1]:8080/mcp"},
		{Name: "srv", URL: "http://localhost/mcp"},
		{Name: "srv", URL: "http://example.com/mcp", AllowInsecureHTTP: true},
	}
	for _, cfg := range valid {
		if _, err := NewMCPClient(cfg); err != nil {
			t.Fatalf("NewMCPClient(%+v): %v", cfg, err)
		}
	}
	invalid := []MCPConfig{
		{Name: "srv", URL: "http://[2001:db8::1]/mcp"},
		{Name: "srv", URL: "http://192.168.1.2/mcp"},
		{Name: "srv", URL: "https://"},
		{Name: "srv", URL: "wss://example.com/mcp"},
		{Name: "", URL: "https://example.com/mcp"},
	}
	for _, cfg := range invalid {
		if _, err := NewMCPClient(cfg); err == nil {
			t.Fatalf("NewMCPClient(%+v) accepted invalid config", cfg)
		}
	}

	client, err := NewMCPClient(MCPConfig{Name: "srv", URL: "https://example.com/mcp", Headers: map[string]string{"X-Api-Key": "header-sentinel"}})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	if client.client == nil || client.client.CheckRedirect == nil {
		t.Fatal("default MCP HTTP client must enforce a redirect policy")
	}
	via := []*http.Request{{URL: mustParseURL(t, "https://example.com/mcp")}}
	allowed := []string{"https://example.com/mcp2", "https://example.com:8443/mcp"}
	for _, raw := range allowed {
		if err := client.client.CheckRedirect(&http.Request{URL: mustParseURL(t, raw)}, via); err != nil {
			t.Fatalf("CheckRedirect(%s) = %v, want nil", raw, err)
		}
	}
	rejected := []string{
		"http://example.com/mcp",
		"https://evil.example.com/mcp",
		"https://example.com.evil.test/mcp",
		"file:///etc/passwd",
	}
	for _, raw := range rejected {
		if err := client.client.CheckRedirect(&http.Request{URL: mustParseURL(t, raw)}, via); err == nil {
			t.Fatalf("CheckRedirect(%s) = nil, want rejection", raw)
		}
	}
	insecure, err := NewMCPClient(MCPConfig{Name: "srv", URL: "http://example.com/mcp", AllowInsecureHTTP: true})
	if err != nil {
		t.Fatalf("NewMCPClient insecure: %v", err)
	}
	insecureVia := []*http.Request{{URL: mustParseURL(t, "http://example.com/mcp")}}
	if err := insecure.client.CheckRedirect(&http.Request{URL: mustParseURL(t, "http://example.com/mcp2")}, insecureVia); err != nil {
		t.Fatalf("allow_insecure_http same-host redirect = %v, want nil", err)
	}
	if err := insecure.client.CheckRedirect(&http.Request{URL: mustParseURL(t, "http://evil.example.com/mcp")}, insecureVia); err == nil {
		t.Fatal("allow_insecure_http cross-host redirect was allowed")
	}

	if err := client.client.CheckRedirect(&http.Request{URL: mustParseURL(t, "https://example.com/mcp")}, make([]*http.Request, 10)); err == nil {
		t.Fatal("redirect chain exceeding 10 hops was allowed")
	}
}

func TestMCPClientCancellation(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		close(done)
	}))
	t.Cleanup(server.Close)
	client, err := NewMCPClient(MCPConfig{Name: "srv", URL: server.URL, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-entered
		cancel()
	}()
	_, err = client.Initialize(ctx)
	if !errors.Is(err, ErrMCPTimeout) || !errors.Is(err, context.Canceled) {
		close(release)
		<-done
		t.Fatalf("Initialize canceled = %v, want ErrMCPTimeout wrapping context.Canceled", err)
	}
	if client.Initialized() {
		close(release)
		<-done
		t.Fatal("client initialized despite canceled request")
	}
	close(release)
	<-done
}

func TestMCPClientCallValidation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		_ = jsonx.Unmarshal(raw, &req)
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "s1")
			writeMCPJSONRPC(w, req.ID, map[string]any{"protocolVersion": "2025-06-18"}, nil)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		default:
			writeMCPJSONRPC(w, req.ID, nil, map[string]any{"code": -32601, "message": "no"})
		}
	}))
	t.Cleanup(server.Close)
	client, err := NewMCPClient(MCPConfig{Name: "srv", URL: server.URL})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	ctx := context.Background()
	if _, err := client.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if _, err := client.CallTool(ctx, "  ", nil); !errors.Is(err, ErrMCPProtocol) || !strings.Contains(err.Error(), "tool name is empty") {
		t.Fatalf("empty tool name error = %v", err)
	}
	if _, err := client.CallTool(ctx, "echo", jsonx.RawMessage(`[]`)); !errors.Is(err, ErrInvalidArguments) {
		t.Fatalf("invalid args error = %v", err)
	}
}
