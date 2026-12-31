package ai

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/leaktest"
)

// TestMCPStdioHelperProcess 是 stdio 契约测试的子进程入口；只有父测试通过显式
// 环境变量启用时才运行，并用 os.Exit 避免 Go 测试框架向 stdout 打印 PASS 干扰
// JSON-RPC 流。
func TestMCPStdioHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_MCP_STDIO_HELPER") != "1" {
		return
	}
	var listener net.Listener
	if os.Getenv("MCP_HELPER_LISTEN") == "1" {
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
	protocolVersion := strings.TrimSpace(os.Getenv("MCP_HELPER_PROTOCOL"))
	if protocolVersion == "" {
		protocolVersion = "2025-06-18"
	}
	expectedProtocol := strings.TrimSpace(os.Getenv("MCP_HELPER_EXPECT_PROTOCOL"))
	var helperArgs []string
	for i, arg := range os.Args {
		if arg == "--" {
			helperArgs = append([]string(nil), os.Args[i+1:]...)
			break
		}
	}
	notified := false
	writeJSON := func(value any) {
		raw, err := jsonx.Marshal(value)
		if err != nil {
			fmt.Fprintln(os.Stderr, "marshal:", err)
			return
		}
		_, _ = fmt.Fprintf(os.Stdout, "%s\n", raw)
	}
	toolDef := func(name string) map[string]any {
		return map[string]any{
			"name":        name,
			"description": "helper " + name,
			"inputSchema": map[string]any{"type": "object"},
		}
	}
	listTools := func() []any {
		tools := []any{
			toolDef("echo"),
			toolDef("env"),
			toolDef("cwd"),
			toolDef("args"),
			toolDef("trigger_notify"),
			toolDef("hang"),
			toolDef("crash"),
			toolDef("crash_log"),
			toolDef("malformed"),
		}
		if listener != nil {
			tools = append(tools, toolDef("addr"))
		}
		if notified {
			tools = append(tools, toolDef("refreshed"))
		}
		return tools
	}
	reader := bufio.NewReader(os.Stdin)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			// 父进程关闭 stdin 或被终止；直接退出避免测试框架输出污染协议流。
			if listener != nil {
				_ = listener.Close()
			}
			os.Exit(0)
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var req struct {
			ID     int64            `json:"id"`
			Method string           `json:"method"`
			Params jsonx.RawMessage `json:"params"`
		}
		if err := jsonx.Unmarshal([]byte(line), &req); err != nil {
			fmt.Fprintln(os.Stderr, "decode:", err)
			continue
		}
		switch req.Method {
		case "initialize":
			var params struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			_ = jsonx.Unmarshal(req.Params, &params)
			if expectedProtocol != "" && params.ProtocolVersion != expectedProtocol {
				writeJSON(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"error": map[string]any{"code": -32602, "message": "unexpected protocol " + params.ProtocolVersion},
				})
				continue
			}
			writeJSON(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"protocolVersion": protocolVersion,
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]any{"name": "stdio-helper", "version": "1"},
				},
			})
		case "notifications/initialized":
			continue
		case "tools/list":
			writeJSON(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"tools": listTools()}})
		case "tools/call":
			var params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = jsonx.Unmarshal(req.Params, &params)
			respondText := func(text string) {
				writeJSON(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"result": map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}},
				})
			}
			switch params.Name {
			case "echo":
				text, _ := params.Arguments["text"].(string)
				respondText("remote:" + text)
			case "env":
				var lines []string
				if keys, ok := params.Arguments["keys"].([]any); ok {
					for _, rawKey := range keys {
						key, _ := rawKey.(string)
						lines = append(lines, key+"="+os.Getenv(key))
					}
				}
				respondText(strings.Join(lines, "\n"))
			case "cwd":
				dir, err := os.Getwd()
				if err != nil {
					respondText("error:" + err.Error())
				} else {
					respondText(dir)
				}
			case "args":
				respondText(strings.Join(helperArgs, "\n"))
			case "addr":
				if listener != nil {
					respondText(listener.Addr().String())
				} else {
					respondText("no-listener")
				}
			case "trigger_notify":
				notified = true
				writeJSON(map[string]any{
					"jsonrpc": "2.0", "method": "notifications/tools/list_changed", "params": map[string]any{"source": "stdio"},
				})
				respondText("notified")
			case "hang":
				if url := strings.TrimSpace(os.Getenv("MCP_HELPER_NOTIFY_URL")); url != "" {
					if resp, err := http.Get(url); err == nil {
						_, _ = io.Copy(io.Discard, resp.Body)
						_ = resp.Body.Close()
					}
				}
				// 明确的子进程阻塞模拟（真实时间边界，仅用于取消/清理测试）。
				time.Sleep(time.Hour)
				respondText("unreachable")
			case "crash":
				os.Exit(7)
			case "crash_log":
				fmt.Fprintln(os.Stderr, "stderr leaked "+os.Getenv("MCP_TEST_EXPLICIT"))
				os.Exit(9)
			case "malformed":
				_, _ = fmt.Fprintln(os.Stdout, "{not-json")
			default:
				writeJSON(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"error": map[string]any{"code": -32602, "message": "unknown tool " + params.Name},
				})
			}
		case "resources/list":
			writeJSON(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"resources": []any{
					map[string]any{"uri": "docs://helper/readme", "name": "readme", "description": "stdio helper resource", "mimeType": "text/plain"},
				}},
			})
		case "resources/templates/list":
			writeJSON(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"resourceTemplates": []any{
					map[string]any{"uriTemplate": "docs://helper/{id}", "name": "helper"},
				}},
			})
		case "resources/read":
			var params struct {
				URI string `json:"uri"`
			}
			_ = jsonx.Unmarshal(req.Params, &params)
			writeJSON(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"contents": []any{
					map[string]any{"uri": params.URI, "mimeType": "text/plain", "text": "stdio-resource:" + params.URI},
				}},
			})
		case "prompts/list":
			writeJSON(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"prompts": []any{
					map[string]any{"name": "summarize", "description": "stdio prompt", "arguments": []any{
						map[string]any{"name": "topic", "required": true},
					}},
				}},
			})
		case "prompts/get":
			var params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = jsonx.Unmarshal(req.Params, &params)
			topic, _ := params.Arguments["topic"].(string)
			writeJSON(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"messages": []any{
					map[string]any{"role": "user", "content": map[string]any{"type": "text", "text": "prompt:" + topic}},
				}},
			})
		}
	}
}

func stdioHelperConfig(t *testing.T, extraEnv map[string]string, allowlist []string) MCPConfig {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	env := map[string]string{
		"GO_WANT_MCP_STDIO_HELPER": "1",
	}
	maps.Copy(env, extraEnv)
	return MCPConfig{
		Name:         "local",
		Transport:    "stdio",
		Command:      exe,
		Args:         []string{"-test.run=^TestMCPStdioHelperProcess$", "--", "arg with spaces", "$(echo injected)", "a;b"},
		Env:          env,
		EnvAllowlist: allowlist,
		Timeout:      2 * time.Second,
	}
}

func TestMCPStdioTransportContractAllowlistCwdArgsAndCleanup(t *testing.T) {
	leaktest.Check(t)
	t.Setenv("MCP_TEST_ALLOWED", "allowed-value-437")
	t.Setenv("MCP_TEST_BLOCKED", "blocked-secret-437")
	const explicitSecret = "EXPLICIT-ENV-SECRET-437"
	workDir := t.TempDir()
	cfg := stdioHelperConfig(t, map[string]string{
		"MCP_HELPER_LISTEN":          "1",
		"MCP_TEST_EXPLICIT":          explicitSecret,
		"MCP_HELPER_EXPECT_PROTOCOL": "2025-11-25",
	}, []string{"PATH", "MCP_TEST_ALLOWED", "TMP", "TEMP", "SYSTEMROOT", "HOME", "USERPROFILE"})
	cfg.Cwd = workDir
	cfg.ProtocolVersion = "2025-11-25"
	client, err := NewMCPClient(cfg)
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	ctx := context.Background()
	tools, err := client.Tools(ctx)
	if err != nil {
		t.Fatalf("Tools: %v", err)
	}
	names := make(map[string]bool)
	for _, tool := range tools {
		names[tool.Name] = true
	}
	for _, want := range []string{"echo", "env", "cwd", "args", "addr", "trigger_notify"} {
		if !names[want] {
			t.Fatalf("missing stdio tool %q in %+v", want, tools)
		}
	}
	out, err := client.CallTool(ctx, "echo", jsonx.RawMessage(`{"text":"hi"}`))
	if err != nil || out != "remote:hi" {
		t.Fatalf("echo = (%q, %v)", out, err)
	}
	envOut, err := client.CallTool(ctx, "env", jsonx.RawMessage(`{"keys":["MCP_TEST_ALLOWED","MCP_TEST_BLOCKED","MCP_TEST_EXPLICIT","PATH"]}`))
	if err != nil {
		t.Fatalf("env tool: %v", err)
	}
	if !strings.Contains(envOut, "MCP_TEST_ALLOWED=allowed-value-437") ||
		!strings.Contains(envOut, "MCP_TEST_EXPLICIT=[REDACTED]") ||
		strings.Contains(envOut, explicitSecret) ||
		!strings.Contains(envOut, "PATH=") ||
		strings.Contains(envOut, "blocked-secret-437") ||
		!strings.Contains(envOut, "MCP_TEST_BLOCKED=\n") && !strings.HasSuffix(envOut, "MCP_TEST_BLOCKED=") {
		t.Fatalf("env allowlist output = %q", envOut)
	}
	cwdOut, err := client.CallTool(ctx, "cwd", nil)
	if err != nil {
		t.Fatalf("cwd tool: %v", err)
	}
	if filepath.Clean(cwdOut) != filepath.Clean(workDir) {
		t.Fatalf("cwd = %q, want %q", cwdOut, workDir)
	}
	argsOut, err := client.CallTool(ctx, "args", nil)
	if err != nil {
		t.Fatalf("args tool: %v", err)
	}
	for _, literal := range []string{"arg with spaces", "$(echo injected)", "a;b"} {
		if !strings.Contains(argsOut, literal) {
			t.Fatalf("literal arg %q missing/expanded in %q", literal, argsOut)
		}
	}
	if strings.Contains(argsOut, "\ninjected") {
		t.Fatalf("shell interpolation occurred in args: %q", argsOut)
	}
	addr, err := client.CallTool(ctx, "addr", nil)
	if err != nil || addr == "" || addr == "no-listener" {
		t.Fatalf("addr tool = (%q, %v)", addr, err)
	}
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("helper listener not reachable before Close: %v", err)
	}
	_ = conn.Close()
	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if client.Initialized() {
		t.Fatal("client still initialized after Close")
	}
	if _, err := client.CallTool(ctx, "echo", nil); !errors.Is(err, ErrMCPClosed) {
		t.Fatalf("CallTool after Close = %v, want ErrMCPClosed", err)
	}
	if conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
		_ = conn.Close()
		t.Fatal("stdio child process still listening after Close")
	}
}

func TestMCPStdioTimeoutHangAndCleanup(t *testing.T) {
	leaktest.Check(t)
	hangSeen := make(chan struct{}, 1)
	callback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case hangSeen <- struct{}{}:
		default:
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(callback.Close)
	cfg := stdioHelperConfig(t, map[string]string{
		"MCP_HELPER_LISTEN":     "1",
		"MCP_HELPER_NOTIFY_URL": callback.URL,
	}, []string{"PATH", "TMP", "TEMP", "SYSTEMROOT", "HOME", "USERPROFILE"})
	cfg.Timeout = 100 * time.Millisecond
	client, err := NewMCPClient(cfg)
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()
	if _, err := client.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	addr, err := client.CallTool(ctx, "addr", nil)
	if err != nil || addr == "" {
		t.Fatalf("addr = (%q, %v)", addr, err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := client.CallTool(ctx, "hang", nil)
		done <- err
	}()
	waitMCP(t, hangSeen, "hung stdio tool request")
	select {
	case err := <-done:
		if !errors.Is(err, ErrMCPTimeout) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("hang CallTool error = %v, want ErrMCPTimeout", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("hung stdio call did not time out (deadlock guard)")
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
		_ = conn.Close()
		t.Fatal("hung stdio child stayed alive after Close")
	}
}

func TestMCPStdioMalformedCrashAndReconnect(t *testing.T) {
	leaktest.Check(t)

	t.Run("malformed chunk returns protocol error", func(t *testing.T) {
		cfg := stdioHelperConfig(t, map[string]string{"MCP_HELPER_LISTEN": "1"}, []string{"PATH", "TMP", "TEMP", "SYSTEMROOT", "HOME", "USERPROFILE"})
		client, err := NewMCPClient(cfg)
		if err != nil {
			t.Fatalf("NewMCPClient: %v", err)
		}
		t.Cleanup(func() { _ = client.Close() })
		if _, err := client.Initialize(context.Background()); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		_, err = client.CallTool(context.Background(), "malformed", nil)
		if !errors.Is(err, ErrMCPProtocol) || !strings.Contains(err.Error(), "decode stdio message") {
			t.Fatalf("malformed stdio error = %v, want ErrMCPProtocol decode stdio message", err)
		}
		if err := client.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})

	t.Run("stderr secret redacted on crash", func(t *testing.T) {
		const secret = "STDERR-ENV-SECRET-437"
		cfg := stdioHelperConfig(t, map[string]string{"MCP_TEST_EXPLICIT": secret}, []string{"PATH", "TMP", "TEMP", "SYSTEMROOT", "HOME", "USERPROFILE"})
		client, err := NewMCPClient(cfg)
		if err != nil {
			t.Fatalf("NewMCPClient: %v", err)
		}
		t.Cleanup(func() { _ = client.Close() })
		if _, err := client.Initialize(context.Background()); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		_, err = client.CallTool(context.Background(), "crash_log", nil)
		if !errors.Is(err, ErrMCPTransport) {
			t.Fatalf("crash error = %v, want ErrMCPTransport", err)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("stdio error leaked env secret: %q", err.Error())
		}
		if err := client.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})

	t.Run("child crash reconnects and refreshes", func(t *testing.T) {
		var reconnectSeen = make(chan struct{}, 2)
		cfg := stdioHelperConfig(t, map[string]string{"MCP_HELPER_LISTEN": "1"}, []string{"PATH", "TMP", "TEMP", "SYSTEMROOT", "HOME", "USERPROFILE"})
		cfg.Reconnect = MCPReconnectConfig{
			Enabled: true, MaxAttempts: 1, BaseDelay: time.Millisecond, MaxDelay: 2 * time.Millisecond,
			Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
		}
		client, err := NewMCPClient(cfg)
		if err != nil {
			t.Fatalf("NewMCPClient: %v", err)
		}
		t.Cleanup(func() { _ = client.Close() })
		client.SetReconnectHandler(func() { reconnectSeen <- struct{}{} })
		if _, err := client.Initialize(context.Background()); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		addrBefore, err := client.CallTool(context.Background(), "addr", nil)
		if err != nil {
			t.Fatalf("addr before: %v", err)
		}
		if _, err := client.CallTool(context.Background(), "crash", nil); err == nil {
			t.Fatal("crash tool unexpectedly succeeded")
		}
		waitMCP(t, reconnectSeen, "stdio child reconnect")
		if !client.Initialized() {
			t.Fatal("client not initialized after stdio reconnect")
		}
		out, err := client.CallTool(context.Background(), "echo", jsonx.RawMessage(`{"text":"after"}`))
		if err != nil || out != "remote:after" {
			t.Fatalf("CallTool after reconnect = (%q, %v)", out, err)
		}
		addrAfter, err := client.CallTool(context.Background(), "addr", nil)
		if err != nil || addrAfter == "" || addrAfter == addrBefore {
			t.Fatalf("addr after reconnect = (%q, %v), before=%q", addrAfter, err, addrBefore)
		}
		if err := client.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if conn, err := net.DialTimeout("tcp", addrAfter, 200*time.Millisecond); err == nil {
			_ = conn.Close()
			t.Fatal("reconnected stdio child stayed alive after Close")
		}
	})
}

func TestMCPStdioNotificationsRefreshTools(t *testing.T) {
	leaktest.Check(t)
	cfg := stdioHelperConfig(t, map[string]string{"MCP_HELPER_LISTEN": "1"}, []string{"PATH", "TMP", "TEMP", "SYSTEMROOT", "HOME", "USERPROFILE"})
	client, err := NewMCPClient(cfg)
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	notified := make(chan struct{}, 2)
	client.SetToolsChangedHandler(func() { notified <- struct{}{} })
	ctx := context.Background()
	if _, err := client.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	toolsBefore, err := client.Tools(ctx)
	if err != nil {
		t.Fatalf("Tools before: %v", err)
	}
	for _, tool := range toolsBefore {
		if tool.Name == "refreshed" {
			t.Fatal("refreshed tool existed before notification")
		}
	}
	out, err := client.CallTool(ctx, "trigger_notify", nil)
	if err != nil || out != "notified" {
		t.Fatalf("trigger_notify = (%q, %v)", out, err)
	}
	waitMCP(t, notified, "stdio tools/list_changed notification")
	toolsAfter, err := client.Tools(ctx)
	if err != nil {
		t.Fatalf("Tools after: %v", err)
	}
	found := false
	for _, tool := range toolsAfter {
		if tool.Name == "refreshed" {
			found = true
		}
	}
	if !found {
		t.Fatalf("refreshed tool missing after notification: %+v", toolsAfter)
	}
}

func TestMCPStdioCancelHangStopsCallAndChild(t *testing.T) {
	leaktest.Check(t)
	hangSeen := make(chan struct{}, 1)
	callback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case hangSeen <- struct{}{}:
		default:
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(callback.Close)
	cfg := stdioHelperConfig(t, map[string]string{
		"MCP_HELPER_LISTEN":     "1",
		"MCP_HELPER_NOTIFY_URL": callback.URL,
	}, []string{"PATH", "TMP", "TEMP", "SYSTEMROOT", "HOME", "USERPROFILE"})
	cfg.Timeout = 5 * time.Second
	client, err := NewMCPClient(cfg)
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := client.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	addr, err := client.CallTool(ctx, "addr", nil)
	if err != nil || addr == "" {
		t.Fatalf("addr = (%q, %v)", addr, err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := client.CallTool(ctx, "hang", nil)
		done <- err
	}()
	waitMCP(t, hangSeen, "hung stdio request before cancel")
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, ErrMCPTimeout) || !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled stdio CallTool error = %v, want ErrMCPTimeout wrapping context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled stdio call did not return (deadlock guard)")
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
		_ = conn.Close()
		t.Fatal("cancelled stdio child stayed alive after Close")
	}
}

func TestMCPStdioSpawnFailureAndInvalidCwd(t *testing.T) {
	leaktest.Check(t)
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	client, err := NewMCPClient(MCPConfig{
		Name: "missing", Transport: "stdio", Command: missing, Timeout: time.Second,
	})
	if err != nil {
		t.Fatalf("NewMCPClient should accept executable path before Start: %v", err)
	}
	if _, err := client.Initialize(context.Background()); !errors.Is(err, ErrMCPTransport) {
		t.Fatalf("missing command Initialize error = %v, want ErrMCPTransport", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	cfg := stdioHelperConfig(t, map[string]string{"MCP_HELPER_LISTEN": "1"}, []string{"PATH", "TMP", "TEMP", "SYSTEMROOT", "HOME", "USERPROFILE"})
	cfg.Cwd = filepath.Join(t.TempDir(), "missing-cwd")
	client2, err := NewMCPClient(cfg)
	if err != nil {
		t.Fatalf("NewMCPClient cwd: %v", err)
	}
	if _, err := client2.Initialize(context.Background()); !errors.Is(err, ErrMCPTransport) {
		t.Fatalf("invalid cwd Initialize error = %v, want ErrMCPTransport", err)
	}
	if err := client2.Close(); err != nil {
		t.Fatalf("Close2: %v", err)
	}
}
