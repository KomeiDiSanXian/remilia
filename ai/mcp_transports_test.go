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

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/leaktest"
)

func waitMCP(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s (deadlock guard)", what)
	}
}

func TestMCPConfigTransportValidation(t *testing.T) {
	valid := []MCPConfig{
		{Name: "srv", URL: "https://example.com/mcp"},
		{Name: "srv", Transport: "streamable-http", URL: "https://example.com/mcp"},
		{Name: "srv", Transport: "http", URL: "http://127.0.0.1:8080/mcp"},
		{Name: "srv", Transport: "sse", URL: "https://example.com/sse"},
		{Name: "srv", Transport: "legacy-sse", URL: "http://[::1]:8080/sse"},
		{Name: "srv", Transport: "stdio", Command: "helper", Args: []string{"--flag", "a b"}, Env: map[string]string{"TOKEN": "x"}, EnvAllowlist: []string{}, Cwd: "."},
	}
	for _, cfg := range valid {
		client, err := NewMCPClient(cfg)
		if err != nil {
			t.Fatalf("NewMCPClient(%+v): %v", cfg, err)
		}
		if client.Transport() == "" {
			t.Fatalf("empty transport for %+v", cfg)
		}
	}
	if client, err := NewMCPClient(MCPConfig{Name: "srv", URL: "http://127.0.0.1:9/mcp"}); err != nil || client.Transport() != MCPTransportStreamableHTTP {
		t.Fatalf("default transport = %v, %v", client, err)
	}

	invalid := []struct {
		name string
		cfg  MCPConfig
		want string
	}{
		{"unknown transport", MCPConfig{Name: "srv", Transport: "ws", URL: "https://example.com"}, "transport"},
		{"stdio missing command", MCPConfig{Name: "srv", Transport: "stdio"}, "command is required"},
		{"stdio with url", MCPConfig{Name: "srv", Transport: "stdio", Command: "x", URL: "https://example.com"}, "http fields"},
		{"stdio with headers", MCPConfig{Name: "srv", Transport: "stdio", Command: "x", Headers: map[string]string{"X": "y"}}, "http fields"},
		{"stdio wildcard allowlist", MCPConfig{Name: "srv", Transport: "stdio", Command: "x", EnvAllowlist: []string{"*"}}, "env_allowlist"},
		{"stdio bad env key", MCPConfig{Name: "srv", Transport: "stdio", Command: "x", Env: map[string]string{"A=B": "x"}}, "env key"},
		{"stdio bad args count", MCPConfig{Name: "srv", Transport: "stdio", Command: "x", Args: make([]string, 129)}, "too many args"},
		{"http with command", MCPConfig{Name: "srv", URL: "https://example.com", Command: "x"}, "stdio fields"},
		{"http missing url", MCPConfig{Name: "srv"}, "url is required"},
		{"http insecure non-loopback", MCPConfig{Name: "srv", URL: "http://192.168.1.20/mcp"}, "loopback"},
		{"http header newline", MCPConfig{Name: "srv", URL: "https://example.com", Headers: map[string]string{"X": "a\r\nb"}}, "invalid header"},
		{"timeout too large", MCPConfig{Name: "srv", URL: "https://example.com", Timeout: maxMCPTimeout + time.Second}, "timeout"},
		{"protocol version whitespace", MCPConfig{Name: "srv", URL: "https://example.com", ProtocolVersion: "2025 06"}, "protocol version"},
		{"reconnect attempts", MCPConfig{Name: "srv", URL: "https://example.com", Reconnect: MCPReconnectConfig{Enabled: true, MaxAttempts: 9}}, "max_attempts"},
		{"reconnect max delay", MCPConfig{Name: "srv", URL: "https://example.com", Reconnect: MCPReconnectConfig{Enabled: true, BaseDelay: time.Second, MaxDelay: time.Millisecond}}, "max_delay"},
	}
	for _, tc := range invalid {
		if _, err := NewMCPClient(tc.cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: error = %v, want contains %q", tc.name, err, tc.want)
		}
		if err := ValidateMCPConfig(tc.cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: ValidateMCPConfig = %v, want contains %q", tc.name, err, tc.want)
		}
	}
}

func TestBuildStdioEnvAllowlistAndOverrides(t *testing.T) {
	parent := []string{
		"PATH=/bin",
		"SECRET_PARENT=leak",
		"MCP_ALLOWED=parent-value",
		"HOME=/home/tester",
	}
	explicit := map[string]string{
		"MCP_ALLOWED":  "explicit-override",
		"MCP_EXPLICIT": "explicit-value",
		"EMPTY_VALUE":  "",
	}
	got := buildStdioEnv([]string{"PATH", "MCP_ALLOWED"}, explicit, parent)
	joined := strings.Join(got, "\n")
	if !strings.Contains(joined, "PATH=/bin") || !strings.Contains(joined, "MCP_ALLOWED=explicit-override") ||
		!strings.Contains(joined, "MCP_EXPLICIT=explicit-value") || !strings.Contains(joined, "EMPTY_VALUE=") {
		t.Fatalf("buildStdioEnv = %q", got)
	}
	if strings.Contains(joined, "SECRET_PARENT") || strings.Contains(joined, "HOME=") || strings.Contains(joined, "parent-value") {
		t.Fatalf("buildStdioEnv leaked non-allowlisted env: %q", got)
	}
	// 输出顺序确定且显式覆盖父进程。
	if len(got) != 4 || got[0] != "EMPTY_VALUE=" || got[1] != "MCP_ALLOWED=explicit-override" ||
		got[2] != "MCP_EXPLICIT=explicit-value" || got[3] != "PATH=/bin" {
		t.Fatalf("buildStdioEnv deterministic order = %q", got)
	}
	defaults := strings.Join(buildStdioEnv(nil, nil, parent), "\n")
	if !strings.Contains(defaults, "PATH=/bin") || !strings.Contains(defaults, "HOME=/home/tester") || strings.Contains(defaults, "SECRET_PARENT") {
		t.Fatalf("default allowlist env = %q", defaults)
	}
	none := buildStdioEnv([]string{}, map[string]string{"ONLY": "1"}, parent)
	if len(none) != 1 || none[0] != "ONLY=1" {
		t.Fatalf("empty allowlist env = %q, want only explicit", none)
	}
}

func writeMCPTestSSE(w http.ResponseWriter, event, data string) {
	if event != "" {
		_, _ = io.WriteString(w, "event: "+event+"\n")
	}
	_, _ = io.WriteString(w, "data: "+data+"\n\n")
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func TestMCPClientHandshakeProtocolVersionsAndHeaders(t *testing.T) {
	for _, version := range []string{"2024-11-05", "2025-06-18", "2025-11-25"} {
		t.Run(version, func(t *testing.T) {
			var mu sync.Mutex
			var initParams map[string]any
			var seenHeaders []http.Header
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				var req struct {
					ID     int64          `json:"id"`
					Method string         `json:"method"`
					Params map[string]any `json:"params"`
				}
				if err := jsonx.Unmarshal(raw, &req); err != nil {
					t.Errorf("decode request: %v", err)
					return
				}
				mu.Lock()
				seenHeaders = append(seenHeaders, r.Header.Clone())
				switch req.Method {
				case "initialize":
					initParams = req.Params
				}
				mu.Unlock()
				switch req.Method {
				case "initialize":
					w.Header().Set("Mcp-Session-Id", "sess-"+version)
					writeMCPJSONRPC(w, req.ID, map[string]any{
						"protocolVersion": version,
						"capabilities":    map[string]any{},
						"serverInfo":      map[string]any{"name": "fake", "version": "1"},
					}, nil)
				case "notifications/initialized":
					w.WriteHeader(http.StatusAccepted)
				case "tools/list":
					writeMCPJSONRPC(w, req.ID, map[string]any{"tools": []any{}}, nil)
				default:
					writeMCPJSONRPC(w, req.ID, nil, map[string]any{"code": -32601, "message": "missing"})
				}
			}))
			t.Cleanup(server.Close)
			client, err := NewMCPClient(MCPConfig{
				Name:            "srv",
				URL:             server.URL,
				ProtocolVersion: version,
				ClientName:      "remilia-test",
				ClientVersion:   "2.9.0",
				Timeout:         2 * time.Second,
			})
			if err != nil {
				t.Fatalf("NewMCPClient: %v", err)
			}
			t.Cleanup(func() { _ = client.Close() })
			ctx := context.Background()
			result, err := client.Initialize(ctx)
			if err != nil {
				t.Fatalf("Initialize: %v", err)
			}
			if result.ProtocolVersion != version || client.SessionID() != "sess-"+version {
				t.Fatalf("init result = %+v, session = %q", result, client.SessionID())
			}
			if _, err := client.Tools(ctx); err != nil {
				t.Fatalf("Tools: %v", err)
			}
			mu.Lock()
			gotParams := initParams
			headers := append([]http.Header(nil), seenHeaders...)
			mu.Unlock()
			if gotParams["protocolVersion"] != version {
				t.Fatalf("initialize protocolVersion = %v", gotParams["protocolVersion"])
			}
			info, _ := gotParams["clientInfo"].(map[string]any)
			if info["name"] != "remilia-test" || info["version"] != "2.9.0" {
				t.Fatalf("clientInfo = %+v", info)
			}
			if len(headers) != 3 {
				t.Fatalf("headers count = %d, want 3", len(headers))
			}
			if headers[0].Get("Mcp-Session-Id") != "" || headers[0].Get("MCP-Protocol-Version") != "" {
				t.Fatalf("initialize sent session/protocol headers: %+v", headers[0])
			}
			for i := 1; i < len(headers); i++ {
				if headers[i].Get("Mcp-Session-Id") != "sess-"+version {
					t.Fatalf("request[%d] session = %q", i, headers[i].Get("Mcp-Session-Id"))
				}
				if headers[i].Get("MCP-Protocol-Version") != version {
					t.Fatalf("request[%d] protocol header = %q", i, headers[i].Get("MCP-Protocol-Version"))
				}
			}
		})
	}
}

func TestMCPClientToolsPaginationDedupeAndLimits(t *testing.T) {
	newServer := func(t *testing.T, handler func(w http.ResponseWriter, id int64, params map[string]any)) (*MCPClient, *httptest.Server) {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if err := jsonx.Unmarshal(raw, &req); err != nil {
				t.Errorf("decode: %v", err)
				return
			}
			switch req.Method {
			case "initialize":
				w.Header().Set("Mcp-Session-Id", "s1")
				writeMCPJSONRPC(w, req.ID, map[string]any{"protocolVersion": "2025-06-18"}, nil)
			case "notifications/initialized":
				w.WriteHeader(http.StatusAccepted)
			case "tools/list":
				handler(w, req.ID, req.Params)
			default:
				writeMCPJSONRPC(w, req.ID, nil, map[string]any{"code": -32601, "message": "no"})
			}
		}))
		t.Cleanup(server.Close)
		client, err := NewMCPClient(MCPConfig{Name: "srv", URL: server.URL, Timeout: 2 * time.Second})
		if err != nil {
			t.Fatalf("NewMCPClient: %v", err)
		}
		t.Cleanup(func() { _ = client.Close() })
		if _, err := client.Initialize(context.Background()); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		return client, server
	}

	t.Run("follows cursors dedupes and sorts", func(t *testing.T) {
		var cursors []string
		var mu sync.Mutex
		client, _ := newServer(t, func(w http.ResponseWriter, id int64, params map[string]any) {
			cursor, _ := params["cursor"].(string)
			mu.Lock()
			cursors = append(cursors, cursor)
			mu.Unlock()
			switch cursor {
			case "":
				writeMCPJSONRPC(w, id, map[string]any{
					"nextCursor": "c1",
					"tools": []any{
						map[string]any{"name": "b", "description": "B", "inputSchema": map[string]any{"type": "object"}},
						map[string]any{"name": "a", "description": "A1", "inputSchema": map[string]any{"type": "object"}},
						map[string]any{"name": "a", "description": "A2", "inputSchema": map[string]any{"type": "object"}},
						map[string]any{"name": "  "},
					},
				}, nil)
			case "c1":
				writeMCPJSONRPC(w, id, map[string]any{
					"nextCursor": "c2",
					"tools": []any{
						map[string]any{"name": "c", "inputSchema": "not-object"},
					},
				}, nil)
			default:
				writeMCPJSONRPC(w, id, map[string]any{"tools": []any{}}, nil)
			}
		})
		tools, err := client.Tools(context.Background())
		if err != nil {
			t.Fatalf("Tools: %v", err)
		}
		if len(tools) != 3 || tools[0].Name != "a" || tools[1].Name != "b" || tools[2].Name != "c" {
			t.Fatalf("tools = %+v", tools)
		}
		if tools[0].Description != "A1" {
			t.Fatalf("duplicate tool canonical = %+v, want first deterministic entry", tools[0])
		}
		if string(tools[2].InputSchema) != `{"type":"object"}` {
			t.Fatalf("non-object schema = %s", tools[2].InputSchema)
		}
		mu.Lock()
		gotCursors := append([]string(nil), cursors...)
		mu.Unlock()
		if len(gotCursors) != 3 || gotCursors[0] != "" || gotCursors[1] != "c1" || gotCursors[2] != "c2" {
			t.Fatalf("cursors = %+v", gotCursors)
		}
	})

	t.Run("malformed cursor rejected", func(t *testing.T) {
		client, _ := newServer(t, func(w http.ResponseWriter, id int64, _ map[string]any) {
			writeMCPJSONRPC(w, id, map[string]any{"tools": []any{}, "nextCursor": 123}, nil)
		})
		_, err := client.Tools(context.Background())
		if !errors.Is(err, ErrMCPProtocol) || !strings.Contains(err.Error(), "nextCursor") {
			t.Fatalf("malformed cursor error = %v", err)
		}
	})

	t.Run("looping cursor rejected bounded", func(t *testing.T) {
		var calls atomic.Int32
		client, _ := newServer(t, func(w http.ResponseWriter, id int64, params map[string]any) {
			n := calls.Add(1)
			if n > 10 {
				t.Errorf("looping cursor was not detected; calls=%d", n)
			}
			writeMCPJSONRPC(w, id, map[string]any{"tools": []any{}, "nextCursor": "same"}, nil)
		})
		_, err := client.Tools(context.Background())
		if !errors.Is(err, ErrMCPProtocol) || !strings.Contains(err.Error(), "cursor loop") {
			t.Fatalf("cursor loop error = %v", err)
		}
		if calls.Load() > 2 {
			t.Fatalf("cursor loop made %d calls, want <=2", calls.Load())
		}
	})

	t.Run("page bound enforced", func(t *testing.T) {
		var calls atomic.Int32
		client, _ := newServer(t, func(w http.ResponseWriter, id int64, params map[string]any) {
			n := calls.Add(1)
			writeMCPJSONRPC(w, id, map[string]any{
				"tools":      []any{map[string]any{"name": fmt.Sprintf("t%03d", n)}},
				"nextCursor": fmt.Sprintf("c%d", n),
			}, nil)
		})
		_, err := client.Tools(context.Background())
		if !errors.Is(err, ErrMCPProtocol) || !errors.Is(err, ErrMCPLimit) || !strings.Contains(err.Error(), "page count") {
			t.Fatalf("page limit error = %v", err)
		}
		if got := calls.Load(); got != maxMCPToolPages {
			t.Fatalf("page requests = %d, want %d", got, maxMCPToolPages)
		}
	})

	t.Run("tool count bound enforced", func(t *testing.T) {
		client, _ := newServer(t, func(w http.ResponseWriter, id int64, _ map[string]any) {
			tools := make([]map[string]any, maxMCPTools+1)
			for i := range tools {
				tools[i] = map[string]any{"name": fmt.Sprintf("t%04d", i)}
			}
			writeMCPJSONRPC(w, id, map[string]any{"tools": tools}, nil)
		})
		_, err := client.Tools(context.Background())
		if !errors.Is(err, ErrMCPProtocol) || !errors.Is(err, ErrMCPLimit) || !strings.Contains(err.Error(), "tool count") {
			t.Fatalf("tool limit error = %v", err)
		}
	})

	t.Run("not initialized remains compatible", func(t *testing.T) {
		client, err := NewMCPClient(MCPConfig{Name: "srv", URL: "https://example.com/mcp"})
		if err != nil {
			t.Fatalf("NewMCPClient: %v", err)
		}
		if _, err := client.Tools(context.Background()); !errors.Is(err, ErrMCPNotInitialized) {
			t.Fatalf("Tools error = %v, want ErrMCPNotInitialized", err)
		}
	})
}

func TestMCPClientSSEMixedResponsesAndNotifications(t *testing.T) {
	var notifications atomic.Int32
	var notificationParams atomic.Value
	notified := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req rpcRequest
		_ = jsonx.Unmarshal(raw, &req)
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "sess-sse-mixed")
			writeMCPJSONRPC(w, req.ID, map[string]any{"protocolVersion": "2025-06-18"}, nil)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			writeMCPTestSSE(w, "message", `{"jsonrpc":"2.0","method":"notifications/tools/list_changed","params":{"reason":"mixed"}}`)
			_, _ = io.WriteString(w, ": keepalive\n\n")
			payload, _ := jsonx.Marshal(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"tools": []any{map[string]any{"name": "sse_tool", "inputSchema": map[string]any{"type": "object"}}}},
			})
			writeMCPTestSSE(w, "message", string(payload))
		case "tools/call":
			writeMCPJSONRPC(w, req.ID, map[string]any{"content": []any{map[string]any{"type": "text", "text": "ok"}}}, nil)
		}
	}))
	t.Cleanup(server.Close)
	client, err := NewMCPClient(MCPConfig{Name: "srv", URL: server.URL, Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	client.SetNotificationHandler(func(method string, params jsonx.RawMessage) {
		if method == "notifications/tools/list_changed" {
			notifications.Add(1)
			notificationParams.Store(string(params))
			notified <- struct{}{}
		}
	})
	if _, err := client.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	tools, err := client.Tools(context.Background())
	if err != nil || len(tools) != 1 || tools[0].Name != "sse_tool" {
		t.Fatalf("Tools = (%+v, %v)", tools, err)
	}
	waitMCP(t, notified, "mixed SSE response notification")
	if notifications.Load() != 1 {
		t.Fatalf("notifications = %d, want 1", notifications.Load())
	}
	if got, _ := notificationParams.Load().(string); !strings.Contains(got, `"reason":"mixed"`) {
		t.Fatalf("notification params = %q", got)
	}
	if out, err := client.CallTool(context.Background(), "sse_tool", nil); err != nil || out != "ok" {
		t.Fatalf("CallTool = (%q, %v)", out, err)
	}
}

func TestMCPClientHTTPWatchToolsListChangedAndReconnect(t *testing.T) {
	leaktest.Check(t)
	var initCount atomic.Int32
	watchReady := make(chan struct{}, 4)
	triggerNotify := make(chan struct{}, 4)
	disconnectWatch := make(chan struct{}, 4)
	watchEnded := make(chan struct{}, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			watchReady <- struct{}{}
			for {
				select {
				case <-triggerNotify:
					writeMCPTestSSE(w, "message", `{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`)
				case <-disconnectWatch:
					watchEnded <- struct{}{}
					return
				case <-r.Context().Done():
					watchEnded <- struct{}{}
					return
				}
			}
		}
		raw, _ := io.ReadAll(r.Body)
		var req rpcRequest
		_ = jsonx.Unmarshal(raw, &req)
		switch req.Method {
		case "initialize":
			n := initCount.Add(1)
			w.Header().Set("Mcp-Session-Id", fmt.Sprintf("sess-%d", n))
			writeMCPJSONRPC(w, req.ID, map[string]any{
				"protocolVersion": "2025-06-18",
				"serverInfo":      map[string]any{"name": "watch", "version": "1"},
			}, nil)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			writeMCPJSONRPC(w, req.ID, map[string]any{"tools": []any{map[string]any{"name": "echo"}}}, nil)
		default:
			writeMCPJSONRPC(w, req.ID, nil, map[string]any{"code": -32601, "message": "no"})
		}
	}))
	t.Cleanup(server.Close)

	delaysMu := sync.Mutex{}
	var delays []time.Duration
	var maxAttempts atomic.Int32
	maxAttempts.Store(3)
	client, err := NewMCPClient(MCPConfig{
		Name: "watch", URL: server.URL, Timeout: 2 * time.Second,
		Reconnect: MCPReconnectConfig{
			Enabled: true, MaxAttempts: 3, BaseDelay: 10 * time.Millisecond, MaxDelay: 25 * time.Millisecond,
			Sleep: func(ctx context.Context, d time.Duration) error {
				delaysMu.Lock()
				delays = append(delays, d)
				delaysMu.Unlock()
				return ctx.Err()
			},
		},
	})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	notified := make(chan struct{}, 4)
	reconnected := make(chan struct{}, 4)
	client.SetToolsChangedHandler(func() { notified <- struct{}{} })
	client.SetReconnectHandler(func() { reconnected <- struct{}{} })
	if _, err := client.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	waitMCP(t, watchReady, "first watch stream")

	triggerNotify <- struct{}{}
	waitMCP(t, notified, "tools/list_changed notification")
	if client.SessionID() != "sess-1" {
		t.Fatalf("session = %q", client.SessionID())
	}

	// 服务端断开 SSE watch 流 -> 自动重连、重新握手并重新打开监听流。
	disconnectWatch <- struct{}{}
	waitMCP(t, watchEnded, "first watch ended")
	waitMCP(t, reconnected, "reconnect handler")
	waitMCP(t, watchReady, "second watch stream after reconnect")
	if got := initCount.Load(); got != 2 {
		t.Fatalf("initialize count = %d, want 2", got)
	}
	if client.SessionID() != "sess-2" {
		t.Fatalf("session after reconnect = %q, want sess-2", client.SessionID())
	}
	triggerNotify <- struct{}{}
	waitMCP(t, notified, "notification after reconnect")
	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	waitMCP(t, watchEnded, "watch closed on Close")
}

func TestMCPClientRedactionAndTypedErrors(t *testing.T) {
	const (
		headerSecret = "HEADER-SECRET-437"
		querySecret  = "QUERY-SECRET-437"
	)
	var status atomic.Int32
	status.Store(http.StatusBadRequest)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req rpcRequest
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
		if req.Method == "tools/call" {
			writeMCPJSONRPC(w, req.ID, map[string]any{
				"content": []any{map[string]any{"type": "text", "text": "failed with Bearer " + headerSecret}},
				"isError": true,
			}, nil)
			return
		}
		code := int(status.Load())
		w.Header().Set("Content-Type", "application/json")
		if code == http.StatusBadRequest {
			w.WriteHeader(code)
			payload, _ := jsonx.Marshal(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"error": map[string]any{
					"code":    -32000,
					"message": "denied Authorization: Bearer " + headerSecret + " query=" + querySecret,
					"data":    map[string]any{"header": "Bearer " + headerSecret, "query": querySecret},
				},
			})
			_, _ = w.Write(payload)
			return
		}
		w.WriteHeader(code)
		_, _ = io.WriteString(w, "upstream failed for Authorization: Bearer "+headerSecret)
	}))
	t.Cleanup(server.Close)
	client, err := NewMCPClient(MCPConfig{
		Name:    "srv",
		URL:     server.URL + "/mcp?token=" + querySecret,
		Headers: map[string]string{"Authorization": "Bearer " + headerSecret},
		Timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	_, err = client.Tools(context.Background())
	var mcpErr *MCPError
	if !errors.As(err, &mcpErr) || mcpErr.Status != http.StatusBadRequest || mcpErr.Code != -32000 {
		t.Fatalf("Tools error = %#v, want MCPError status=400 code=-32000", err)
	}
	for _, text := range []string{err.Error(), mcpErr.Error(), string(mcpErr.Data)} {
		for _, secret := range []string{headerSecret, querySecret} {
			if strings.Contains(text, secret) {
				t.Fatalf("error/data leaked secret %q: %q", secret, text)
			}
		}
	}
	if !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("redacted error missing marker: %q", err.Error())
	}
	out, err := client.CallTool(context.Background(), "echo", nil)
	if !errors.Is(err, ErrMCPToolError) {
		t.Fatalf("tool error = %v, want ErrMCPToolError", err)
	}
	if strings.Contains(out, headerSecret) || strings.Contains(err.Error(), headerSecret) || !strings.Contains(out, "[REDACTED]") {
		t.Fatalf("tool error leaked header: out=%q err=%q", out, err)
	}

	status.Store(http.StatusInternalServerError)
	_, err = client.Tools(context.Background())
	if !errors.As(err, &mcpErr) || mcpErr.Status != http.StatusInternalServerError {
		t.Fatalf("plain 500 error = %v", err)
	}
	if strings.Contains(err.Error(), headerSecret) || !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("plain error not redacted: %q", err.Error())
	}
}

func TestMCPClientPerRequestTimeoutMapping(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var once sync.Once
	releaseOnce := func() { once.Do(func() { close(release) }) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req rpcRequest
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
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(releaseOnce)
	client, err := NewMCPClient(MCPConfig{Name: "srv", URL: server.URL, Timeout: 80 * time.Millisecond})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := client.Tools(context.Background())
		done <- err
	}()
	waitMCP(t, started, "slow tools/list request")
	select {
	case err := <-done:
		if !errors.Is(err, ErrMCPTimeout) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("timeout error = %v, want ErrMCPTimeout wrapping DeadlineExceeded", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Tools did not time out (deadlock guard)")
	}
	releaseOnce()
}

func TestMCPClientReconnectBackoffSessionAndRecovery(t *testing.T) {
	var mu sync.Mutex
	var sessions []string
	var initializeCalls int
	var listCalls int
	var failMode atomic.Int32 // 0 ok, 1 session 404, 2 status 503, 3 status 401
	var failRemaining atomic.Int32
	var currentSession atomic.Value
	currentSession.Store("")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req rpcRequest
		_ = jsonx.Unmarshal(raw, &req)
		switch req.Method {
		case "initialize":
			mu.Lock()
			initializeCalls++
			session := fmt.Sprintf("sess-%d", initializeCalls)
			sessions = append(sessions, session)
			mu.Unlock()
			currentSession.Store(session)
			w.Header().Set("Mcp-Session-Id", session)
			writeMCPJSONRPC(w, req.ID, map[string]any{"protocolVersion": "2025-06-18"}, nil)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			mu.Lock()
			listCalls++
			mu.Unlock()
			if mode := failMode.Load(); mode != 0 {
				if failRemaining.Load() > 0 {
					failRemaining.Add(-1)
					switch mode {
					case 1:
						http.Error(w, "session expired", http.StatusNotFound)
					case 2:
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusServiceUnavailable)
						_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":0,"error":{"code":-32000,"message":"busy"}}`)
					case 3:
						http.Error(w, "unauthorized", http.StatusUnauthorized)
					}
					return
				}
			}
			if r.Header.Get("Mcp-Session-Id") != currentSession.Load().(string) {
				http.Error(w, "wrong session", http.StatusNotFound)
				return
			}
			writeMCPJSONRPC(w, req.ID, map[string]any{"tools": []any{map[string]any{"name": "echo"}}}, nil)
		}
	}))
	t.Cleanup(server.Close)

	var delaysMu sync.Mutex
	var delays []time.Duration
	sleep := func(ctx context.Context, d time.Duration) error {
		delaysMu.Lock()
		delays = append(delays, d)
		delaysMu.Unlock()
		return ctx.Err()
	}
	snapshotDelays := func() []time.Duration {
		delaysMu.Lock()
		defer delaysMu.Unlock()
		return append([]time.Duration(nil), delays...)
	}
	newClient := func(t *testing.T, attempts int) *MCPClient {
		t.Helper()
		client, err := NewMCPClient(MCPConfig{
			Name: "srv", URL: server.URL, Timeout: 2 * time.Second,
			Reconnect: MCPReconnectConfig{
				Enabled: true, MaxAttempts: attempts,
				BaseDelay: 10 * time.Millisecond, MaxDelay: 25 * time.Millisecond,
				Sleep: sleep,
			},
		})
		if err != nil {
			t.Fatalf("NewMCPClient: %v", err)
		}
		t.Cleanup(func() { _ = client.Close() })
		return client
	}

	t.Run("session 404 reinitializes and retries", func(t *testing.T) {
		failMode.Store(1)
		failRemaining.Store(1)
		client := newClient(t, 3)
		reconnected := make(chan struct{}, 2)
		client.SetReconnectHandler(func() { reconnected <- struct{}{} })
		if _, err := client.Initialize(context.Background()); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		firstSession := client.SessionID()
		tools, err := client.Tools(context.Background())
		if err != nil || len(tools) != 1 || tools[0].Name != "echo" {
			t.Fatalf("Tools = (%+v, %v)", tools, err)
		}
		waitMCP(t, reconnected, "reconnect callback")
		if client.SessionID() == firstSession || client.SessionID() == "" {
			t.Fatalf("session not reinitialized: first=%q now=%q", firstSession, client.SessionID())
		}
		if got := snapshotDelays(); len(got) != 1 || got[0] != 10*time.Millisecond {
			t.Fatalf("delays = %v, want [10ms]", got)
		}
		failMode.Store(0)
	})

	t.Run("transient 503 retries with exponential backoff", func(t *testing.T) {
		delaysMu.Lock()
		delays = nil
		delaysMu.Unlock()
		failMode.Store(2)
		failRemaining.Store(2)
		client := newClient(t, 3)
		if _, err := client.Initialize(context.Background()); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		if _, err := client.Tools(context.Background()); err != nil {
			t.Fatalf("Tools: %v", err)
		}
		got := snapshotDelays()
		if len(got) != 2 || got[0] != 10*time.Millisecond || got[1] != 20*time.Millisecond {
			t.Fatalf("backoff delays = %v, want [10ms 20ms]", got)
		}
		failMode.Store(0)
	})

	t.Run("non-transient 401 not retried", func(t *testing.T) {
		delaysMu.Lock()
		delays = nil
		delaysMu.Unlock()
		failMode.Store(3)
		failRemaining.Store(10)
		client := newClient(t, 3)
		if _, err := client.Initialize(context.Background()); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		_, err := client.Tools(context.Background())
		var mcpErr *MCPError
		if !errors.As(err, &mcpErr) || mcpErr.Status != http.StatusUnauthorized {
			t.Fatalf("Tools error = %v, want 401 MCPError", err)
		}
		if got := snapshotDelays(); len(got) != 0 {
			t.Fatalf("401 retried with delays %v", got)
		}
		failMode.Store(0)
	})

	t.Run("retry exhaustion bounded", func(t *testing.T) {
		delaysMu.Lock()
		delays = nil
		delaysMu.Unlock()
		failMode.Store(2)
		failRemaining.Store(100)
		client := newClient(t, 3)
		if _, err := client.Initialize(context.Background()); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		_, err := client.Tools(context.Background())
		if err == nil || !strings.Contains(err.Error(), "503") {
			t.Fatalf("Tools error = %v, want 503 after exhaustion", err)
		}
		got := snapshotDelays()
		if len(got) != 2 {
			t.Fatalf("exhaustion delays = %v, want 2 reconnects", got)
		}
		failMode.Store(0)
	})

	t.Run("canceled reconnect stops retries", func(t *testing.T) {
		delaysMu.Lock()
		delays = nil
		delaysMu.Unlock()
		failMode.Store(2)
		failRemaining.Store(100)
		ctx, cancel := context.WithCancel(context.Background())
		client, err := NewMCPClient(MCPConfig{
			Name: "srv", URL: server.URL, Timeout: 2 * time.Second,
			Reconnect: MCPReconnectConfig{
				Enabled: true, MaxAttempts: 5, BaseDelay: 10 * time.Millisecond, MaxDelay: 25 * time.Millisecond,
				Sleep: func(ctx context.Context, d time.Duration) error {
					delaysMu.Lock()
					delays = append(delays, d)
					delaysMu.Unlock()
					cancel()
					return ctx.Err()
				},
			},
		})
		if err != nil {
			t.Fatalf("NewMCPClient: %v", err)
		}
		t.Cleanup(func() { _ = client.Close() })
		if _, err := client.Initialize(ctx); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		_, err = client.Tools(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Tools cancel error = %v, want context.Canceled", err)
		}
		if got := snapshotDelays(); len(got) != 1 {
			t.Fatalf("delays after cancel = %v, want 1 attempt", got)
		}
		failMode.Store(0)
	})

	t.Run("initialize retries transient failure", func(t *testing.T) {
		failMode.Store(0)
		delaysMu.Lock()
		delays = nil
		delaysMu.Unlock()
		// 第一个 initialize 返回 503，然后成功。
		var failInit atomic.Bool
		failInit.Store(true)
		server2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var req rpcRequest
			_ = jsonx.Unmarshal(raw, &req)
			if req.Method == "initialize" && failInit.Swap(false) {
				http.Error(w, "warming up", http.StatusServiceUnavailable)
				return
			}
			if req.Method == "initialize" {
				w.Header().Set("Mcp-Session-Id", "s2")
				writeMCPJSONRPC(w, req.ID, map[string]any{"protocolVersion": "2025-06-18"}, nil)
				return
			}
			if req.Method == "notifications/initialized" {
				w.WriteHeader(http.StatusAccepted)
			}
		}))
		t.Cleanup(server2.Close)
		c2, err := NewMCPClient(MCPConfig{
			Name: "srv2", URL: server2.URL, Timeout: 2 * time.Second,
			Reconnect: MCPReconnectConfig{
				Enabled: true, MaxAttempts: 3, BaseDelay: 10 * time.Millisecond, MaxDelay: 25 * time.Millisecond,
				Sleep: sleep,
			},
		})
		if err != nil {
			t.Fatalf("NewMCPClient: %v", err)
		}
		t.Cleanup(func() { _ = c2.Close() })
		if _, err := c2.Initialize(context.Background()); err != nil {
			t.Fatalf("Initialize retry: %v", err)
		}
		if got := snapshotDelays(); len(got) != 1 || got[0] != 10*time.Millisecond {
			t.Fatalf("Initialize delays = %v, want [10ms]", got)
		}
	})
}

func TestMCPClientLegacySSETransportContract(t *testing.T) {
	leaktest.Check(t)
	type testSSEState struct {
		mu             sync.Mutex
		streams        int
		streamsChanged chan struct{}
		outgoing       chan string
		malformed      atomic.Bool
	}
	state := &testSSEState{streamsChanged: make(chan struct{}, 8), outgoing: make(chan string, 32)}
	signalStream := func() {
		select {
		case state.streamsChanged <- struct{}{}:
		default:
		}
	}
	var requestNotify atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sse":
			state.mu.Lock()
			state.streams++
			state.mu.Unlock()
			signalStream()
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			writeMCPTestSSE(w, "endpoint", "/messages?sessionId=sess-legacy-"+fmt.Sprint(state.streams))
			for {
				select {
				case msg, ok := <-state.outgoing:
					if !ok {
						return
					}
					writeMCPTestSSE(w, "message", msg)
				case <-r.Context().Done():
					return
				}
			}
		case "/messages":
			if r.Method != http.MethodPost {
				http.Error(w, "post only", http.StatusMethodNotAllowed)
				return
			}
			if r.URL.Query().Get("sessionId") == "" {
				http.Error(w, "missing session", http.StatusBadRequest)
				return
			}
			raw, _ := io.ReadAll(r.Body)
			var req rpcRequest
			if err := jsonx.Unmarshal(raw, &req); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			if req.Method == "notifications/initialized" {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			go func() {
				var result any
				switch req.Method {
				case "initialize":
					result = map[string]any{"protocolVersion": "2024-11-05", "serverInfo": map[string]any{"name": "sse", "version": "1"}}
				case "tools/list":
					result = map[string]any{"tools": []any{
						map[string]any{"name": "echo", "description": "echo", "inputSchema": map[string]any{"type": "object"}},
						map[string]any{"name": "help", "inputSchema": map[string]any{"type": "object"}},
					}}
				case "tools/call":
					if state.malformed.Load() {
						state.outgoing <- "{not-json"
						return
					}
					result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "legacy-ok"}}}
				default:
					payload, _ := jsonx.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "no"}})
					state.outgoing <- string(payload)
					return
				}
				if requestNotify.Swap(false) {
					state.outgoing <- `{"jsonrpc":"2.0","method":"notifications/tools/list_changed","params":{}}`
				}
				payload, _ := jsonx.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
				state.outgoing <- string(payload)
			}()
			w.WriteHeader(http.StatusAccepted)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		server.Close()
	})
	client, err := NewMCPClient(MCPConfig{Name: "sse", Transport: "sse", URL: server.URL + "/sse", Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	notified := make(chan struct{}, 4)
	client.SetToolsChangedHandler(func() { notified <- struct{}{} })
	ctx := context.Background()
	result, err := client.Initialize(ctx)
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if result.ProtocolVersion != "2024-11-05" || client.SessionID() == "" || !strings.HasPrefix(client.SessionID(), "sess-legacy-") {
		t.Fatalf("result=%+v session=%q", result, client.SessionID())
	}
	tools, err := client.Tools(ctx)
	if err != nil || len(tools) != 2 || tools[0].Name != "echo" || tools[1].Name != "help" {
		t.Fatalf("Tools = (%+v, %v)", tools, err)
	}
	requestNotify.Store(true)
	out, err := client.CallTool(ctx, "echo", jsonx.RawMessage(`{"x":1}`))
	if err != nil || out != "legacy-ok" {
		t.Fatalf("CallTool = (%q, %v)", out, err)
	}
	waitMCP(t, notified, "legacy sse tools/list_changed")

	// 畸形 SSE 分片映射为 typed ErrMCPProtocol。
	state.malformed.Store(true)
	_, err = client.CallTool(ctx, "echo", nil)
	if !errors.Is(err, ErrMCPProtocol) || !strings.Contains(err.Error(), "decode sse message") {
		t.Fatalf("malformed chunk error = %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// 关闭后服务端 SSE 流应观察到 context 取消。
	deadline := time.Now().Add(5 * time.Second)
	for {
		state.mu.Lock()
		streams := state.streams
		state.mu.Unlock()
		if streams >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("legacy sse stream never started")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestMCPClientLegacySSEStreamCloseAndReconnect(t *testing.T) {
	var initCount atomic.Int32
	var streams atomic.Int32
	streamReady := make(chan struct{}, 4)
	type streamState struct {
		out   chan string
		close chan struct{}
	}
	var mu sync.Mutex
	current := &streamState{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sse" {
			n := streams.Add(1)
			st := &streamState{out: make(chan string, 16), close: make(chan struct{})}
			mu.Lock()
			current = st
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			writeMCPTestSSE(w, "endpoint", "/messages?sessionId=s"+fmt.Sprint(n))
			streamReady <- struct{}{}
			for {
				select {
				case msg := <-st.out:
					writeMCPTestSSE(w, "message", msg)
				case <-st.close:
					return
				case <-r.Context().Done():
					return
				}
			}
		}
		if r.URL.Path == "/messages" {
			raw, _ := io.ReadAll(r.Body)
			var req struct {
				ID     int64  `json:"id"`
				Method string `json:"method"`
			}
			_ = jsonx.Unmarshal(raw, &req)
			w.WriteHeader(http.StatusAccepted)
			if req.Method == "notifications/initialized" {
				return
			}
			var result any
			switch req.Method {
			case "initialize":
				initCount.Add(1)
				result = map[string]any{"protocolVersion": "2025-06-18", "serverInfo": map[string]any{"name": "sse", "version": "1"}}
			case "tools/list":
				result = map[string]any{"tools": []any{map[string]any{"name": "echo"}}}
			}
			payload, _ := jsonx.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
			mu.Lock()
			st := current
			mu.Unlock()
			select {
			case st.out <- string(payload):
			default:
			}
		}
	}))
	t.Cleanup(server.Close)
	reconnected := make(chan struct{}, 4)
	client, err := NewMCPClient(MCPConfig{
		Name: "sse", Transport: "sse", URL: server.URL + "/sse", Timeout: 2 * time.Second,
		Reconnect: MCPReconnectConfig{
			Enabled: true, MaxAttempts: 3, BaseDelay: 5 * time.Millisecond, MaxDelay: 10 * time.Millisecond,
			Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
		},
	})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	client.SetReconnectHandler(func() { reconnected <- struct{}{} })
	if _, err := client.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	waitMCP(t, streamReady, "first stream")
	if tools, err := client.Tools(context.Background()); err != nil || len(tools) != 1 {
		t.Fatalf("Tools before disconnect = (%+v, %v)", tools, err)
	}
	// 关闭当前 SSE 流，触发客户端后台重连并重新握手。
	mu.Lock()
	first := current
	mu.Unlock()
	close(first.close)
	waitMCP(t, reconnected, "legacy sse reconnect")
	waitMCP(t, streamReady, "second stream")
	if got := initCount.Load(); got < 2 {
		t.Fatalf("legacy sse did not reinitialize after stream close (init=%d)", got)
	}
	if tools, err := client.Tools(context.Background()); err != nil || len(tools) != 1 {
		t.Fatalf("Tools after reconnect = (%+v, %v)", tools, err)
	}
}

func TestMCPClientRepeatedSessionReconnectCyclesNoLeaks(t *testing.T) {
	leaktest.Check(t)
	var initCount atomic.Int32
	var currentSession atomic.Value
	currentSession.Store("")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req rpcRequest
		_ = jsonx.Unmarshal(raw, &req)
		switch req.Method {
		case "initialize":
			n := initCount.Add(1)
			session := fmt.Sprintf("sess-cycle-%d", n)
			currentSession.Store(session)
			w.Header().Set("Mcp-Session-Id", session)
			writeMCPJSONRPC(w, req.ID, map[string]any{"protocolVersion": "2025-06-18"}, nil)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			if r.Header.Get("Mcp-Session-Id") != currentSession.Load().(string) {
				http.Error(w, "expired", http.StatusNotFound)
				return
			}
			// 每次成功列出后轮换期望会话，下一次调用会触发 404 重连。
			currentSession.Store("rotate")
			writeMCPJSONRPC(w, req.ID, map[string]any{"tools": []any{map[string]any{"name": "echo"}}}, nil)
		}
	}))
	t.Cleanup(server.Close)
	client, err := NewMCPClient(MCPConfig{
		Name: "srv", URL: server.URL, Timeout: 2 * time.Second,
		Reconnect: MCPReconnectConfig{
			Enabled: true, MaxAttempts: 3, BaseDelay: 1 * time.Millisecond, MaxDelay: 2 * time.Millisecond,
			Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
		},
	})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	for i := range 10 {
		tools, err := client.Tools(context.Background())
		if err != nil || len(tools) != 1 {
			t.Fatalf("cycle %d Tools = (%+v, %v)", i, tools, err)
		}
	}
	if got := initCount.Load(); got != 10 {
		t.Fatalf("initialize count = %d, want 10 (1 initial + 9 reconnect cycles)", got)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestMCPClientConcurrentReconnectToolsCoordination(t *testing.T) {
	leaktest.Check(t)
	const callers = 5
	arrived := make(chan struct{}, callers)
	gate := make(chan struct{})
	var gateActive atomic.Bool
	gateActive.Store(true)
	var initCount atomic.Int32
	var mu sync.Mutex
	currentSession := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req rpcRequest
		_ = jsonx.Unmarshal(raw, &req)
		switch req.Method {
		case "initialize":
			n := initCount.Add(1)
			session := fmt.Sprintf("sess-%d", n)
			mu.Lock()
			currentSession = session
			mu.Unlock()
			w.Header().Set("Mcp-Session-Id", session)
			writeMCPJSONRPC(w, req.ID, map[string]any{"protocolVersion": "2025-06-18"}, nil)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			mu.Lock()
			want := currentSession
			mu.Unlock()
			if r.Header.Get("Mcp-Session-Id") != want {
				if gateActive.Load() {
					arrived <- struct{}{}
					<-gate
				}
				http.Error(w, "session expired", http.StatusNotFound)
				return
			}
			writeMCPJSONRPC(w, req.ID, map[string]any{"tools": []any{map[string]any{"name": "echo"}}}, nil)
		}
	}))
	t.Cleanup(server.Close)
	client, err := NewMCPClient(MCPConfig{
		Name: "srv", URL: server.URL, Timeout: 2 * time.Second,
		Reconnect: MCPReconnectConfig{
			Enabled: true, MaxAttempts: 3, BaseDelay: time.Millisecond, MaxDelay: 2 * time.Millisecond,
			Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
		},
	})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	// 让当前会话失效；所有并发调用在收到 404 前先汇聚，强制并发重连竞争。
	mu.Lock()
	currentSession = "expired"
	mu.Unlock()

	errs := make(chan error, callers)
	var wg sync.WaitGroup
	for range callers {
		wg.Go(func() {
			_, err := client.Tools(context.Background())
			errs <- err
		})
	}
	for range callers {
		waitMCP(t, arrived, "concurrent session-expired request")
	}
	gateActive.Store(false)
	close(gate)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Tools after session expiry = %v", err)
		}
	}
	if got := initCount.Load(); got != 2 {
		t.Fatalf("initialize count = %d, want 2 (single coordinated reconnect)", got)
	}
	if !client.Initialized() {
		t.Fatal("client not initialized after concurrent reconnect")
	}
}

func TestMCPRedactorCoversEnvArgsQueryAndHeaders(t *testing.T) {
	const (
		headerSecret = "HDR-SECRET-437"
		envSecret    = "ENV-SECRET-437"
		argSecret    = "ARG-SECRET-437"
		eqSecret     = "EQ-SECRET-437"
		querySecret  = "QUERY-SECRET-437"
	)
	redactor := newMCPRedactor(MCPConfig{
		Name:    "srv",
		URL:     "https://example.com/mcp?access_token=" + querySecret,
		Headers: map[string]string{"Authorization": "Bearer " + headerSecret},
		Env:     map[string]string{"API_TOKEN": envSecret},
		Args:    []string{"--api-key", argSecret, "--token=" + eqSecret},
	})
	text := strings.Join([]string{headerSecret, envSecret, argSecret, eqSecret, querySecret}, " ")
	got := redactor.redact(text)
	for _, secret := range []string{headerSecret, envSecret, argSecret, eqSecret, querySecret} {
		if strings.Contains(got, secret) {
			t.Fatalf("redactor leaked %q in %q", secret, got)
		}
	}
	if strings.Count(got, "[REDACTED]") != 5 {
		t.Fatalf("redacted text = %q, want 5 markers", got)
	}
}

func TestMCPClientTransportCleanupAfterCanceledSSEHandshake(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var once sync.Once
	releaseOnce := func() { once.Do(func() { close(release) }) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-release
	}))
	t.Cleanup(server.Close)
	t.Cleanup(releaseOnce)
	client, err := NewMCPClient(MCPConfig{Name: "sse", Transport: "sse", URL: server.URL, Timeout: 2 * time.Second})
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
	waitMCP(t, started, "legacy sse handshake request")
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Initialize error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Initialize did not return after cancel (deadlock guard)")
	}
	releaseOnce()
	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
