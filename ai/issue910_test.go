package ai

// 回归 #910：MCP 客户端生命周期、会话恢复与工具身份缺陷。
//
// 覆盖：旧版 SSE 握手/endpoint 发现遵守 MCPConfig.Timeout；通知处理器在
// 有界队列 worker 上异步执行（可嵌套 RPC/Close、阻塞处理器不阻塞读取循环）；
// 会话过期与并发重连等待/取消协调；ToolPermission/MCPToolName 无歧义编码。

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

func awaitMCPError910(t *testing.T, ch <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s (deadlock guard)", what)
		return nil
	}
}

func TestMCPLegacySSEInitializeHonorsConfiguredTimeout910(t *testing.T) {
	leaktest.Check(t)
	started := make(chan struct{}, 1)
	handlerDone := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerDone)
		select {
		case started <- struct{}{}:
		default:
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		// 返回 200 text/event-stream 但永不发送 endpoint 帧。
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	client, err := NewMCPClient(MCPConfig{
		Name:      "sse-timeout",
		Transport: MCPTransportSSE,
		URL:       server.URL + "/sse",
		Timeout:   250 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	done := make(chan error, 1)
	go func() {
		_, err := client.Initialize(context.Background())
		done <- err
	}()
	waitMCP(t, started, "legacy sse request")
	err = awaitMCPError910(t, done, "legacy sse Initialize timeout")
	if !errors.Is(err, ErrMCPTimeout) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Initialize missing endpoint frame error = %v, want ErrMCPTimeout wrapping DeadlineExceeded", err)
	}
	if _, ok := errors.AsType[*mcpCallTimeoutError](err); !ok {
		t.Fatalf("Initialize error type = %T, want *mcpCallTimeoutError", err)
	}
	if client.Initialized() || client.SessionID() != "" {
		t.Fatalf("client state after timeout: initialized=%v session=%q", client.Initialized(), client.SessionID())
	}
	waitMCP(t, handlerDone, "legacy sse request cleanup after timeout")
	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestMCPLegacySSEInitializeCancelCleansTransportAndAllowsRetry910(t *testing.T) {
	leaktest.Check(t)
	var streams atomic.Int32
	firstStarted := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sse":
			n := streams.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			if n == 1 {
				select {
				case firstStarted <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				return
			}
			writeMCPTestSSE(w, "endpoint", "/messages?sessionId=sess-retry")
			<-r.Context().Done()
		case "/messages":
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
			var result any
			switch req.Method {
			case "initialize":
				result = map[string]any{
					"protocolVersion": "2024-11-05",
					"serverInfo":      map[string]any{"name": "sse", "version": "1"},
				}
			case "tools/list":
				result = map[string]any{"tools": []any{map[string]any{"name": "echo"}}}
			default:
				result = map[string]any{}
			}
			payload, _ := jsonx.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	client, err := NewMCPClient(MCPConfig{
		Name:      "sse-retry",
		Transport: MCPTransportSSE,
		URL:       server.URL + "/sse",
		Timeout:   5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := client.Initialize(ctx)
		done <- err
	}()
	waitMCP(t, firstStarted, "first legacy sse handshake")
	cancel()
	err = awaitMCPError910(t, done, "canceled legacy sse handshake")
	if !errors.Is(err, ErrMCPTimeout) || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Initialize error = %v, want ErrMCPTimeout wrapping context.Canceled", err)
	}
	if client.isClosed() {
		t.Fatal("canceled Initialize unexpectedly closed healthy client")
	}
	retryDone := make(chan error, 1)
	go func() {
		_, err := client.Initialize(context.Background())
		retryDone <- err
	}()
	if err := awaitMCPError910(t, retryDone, "legacy sse retry Initialize"); err != nil {
		t.Fatalf("Initialize after cancel: %v", err)
	}
	if !client.Initialized() || client.SessionID() != "sess-retry" {
		t.Fatalf("state after retry: initialized=%v session=%q", client.Initialized(), client.SessionID())
	}
	tools, err := client.Tools(context.Background())
	if err != nil || len(tools) != 1 || tools[0].Name != "echo" {
		t.Fatalf("Tools after retry = (%+v, %v)", tools, err)
	}
	if got := streams.Load(); got != 2 {
		t.Fatalf("legacy sse streams = %d, want 2", got)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestMCPLegacySSENotificationHandlerNestedCalls910(t *testing.T) {
	leaktest.Check(t)
	out := make(chan string, 8)
	streamReady := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sse":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			writeMCPTestSSE(w, "endpoint", "/messages?sessionId=sess-nested")
			streamReady <- struct{}{}
			for {
				select {
				case msg := <-out:
					writeMCPTestSSE(w, "message", msg)
				case <-r.Context().Done():
					return
				}
			}
		case "/messages":
			raw, _ := io.ReadAll(r.Body)
			var req struct {
				ID     int64            `json:"id"`
				Method string           `json:"method"`
				Params jsonx.RawMessage `json:"params"`
			}
			if err := jsonx.Unmarshal(raw, &req); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			if req.Method == "notifications/initialized" {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			w.WriteHeader(http.StatusAccepted)
			encode := func(v any) string {
				rawMsg, _ := jsonx.Marshal(v)
				return string(rawMsg)
			}
			respond := func(result any) {
				out <- encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
			}
			switch req.Method {
			case "initialize":
				respond(map[string]any{"protocolVersion": "2024-11-05", "serverInfo": map[string]any{"name": "sse", "version": "1"}})
			case "tools/list":
				respond(map[string]any{"tools": []any{map[string]any{"name": "echo"}}})
			case "tools/call":
				var params struct {
					Name string `json:"name"`
				}
				_ = jsonx.Unmarshal(req.Params, &params)
				if params.Name == "trigger" {
					out <- `{"jsonrpc":"2.0","method":"notifications/tools/list_changed","params":{"source":"legacy-sse"}}`
					respond(map[string]any{"content": []any{map[string]any{"type": "text", "text": "triggered"}}})
					return
				}
				respond(map[string]any{"content": []any{map[string]any{"type": "text", "text": "nested-ok"}}})
			default:
				respond(map[string]any{})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	client, err := NewMCPClient(MCPConfig{
		Name:      "sse-nested",
		Transport: MCPTransportSSE,
		URL:       server.URL + "/sse",
		Timeout:   2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	handlerResult := make(chan error, 1)
	client.SetNotificationHandler(func(method string, _ jsonx.RawMessage) {
		if method != "notifications/tools/list_changed" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		tools, err := client.Tools(ctx)
		if err == nil && (len(tools) != 1 || tools[0].Name != "echo") {
			err = fmt.Errorf("nested Tools = %+v", tools)
		}
		if err == nil {
			out, callErr := client.CallTool(ctx, "echo", jsonx.RawMessage(`{}`))
			if callErr != nil {
				err = callErr
			} else if out != "nested-ok" {
				err = fmt.Errorf("nested CallTool = %q", out)
			}
		}
		select {
		case handlerResult <- err:
		default:
		}
	})
	if _, err := client.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	waitMCP(t, streamReady, "legacy sse stream start")
	outResult := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		out, err := client.CallTool(context.Background(), "trigger", nil)
		if err != nil {
			errCh <- err
			return
		}
		outResult <- out
	}()
	select {
	case err := <-errCh:
		t.Fatalf("trigger CallTool: %v", err)
	case got := <-outResult:
		if got != "triggered" {
			t.Fatalf("trigger CallTool = %q, want triggered", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("trigger CallTool timed out (deadlock guard)")
	}
	if err := awaitMCPError910(t, handlerResult, "legacy sse notification handler nested RPC"); err != nil {
		t.Fatalf("notification handler nested RPC: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestMCPStdioNotificationHandlerNestedCalls910(t *testing.T) {
	leaktest.Check(t)
	cfg := stdioHelperConfig(t, map[string]string{}, []string{"PATH", "TMP", "TEMP", "SYSTEMROOT", "HOME", "USERPROFILE"})
	client, err := NewMCPClient(cfg)
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	handlerResult := make(chan error, 1)
	var once sync.Once
	client.SetToolsChangedHandler(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		tools, err := client.Tools(ctx)
		if err == nil {
			found := false
			for _, tool := range tools {
				if tool.Name == "echo" {
					found = true
				}
			}
			if !found {
				err = fmt.Errorf("nested Tools missing echo: %+v", tools)
			}
		}
		if err == nil {
			out, callErr := client.CallTool(ctx, "echo", jsonx.RawMessage(`{"text":"nested"}`))
			if callErr != nil {
				err = callErr
			} else if out != "remote:nested" {
				err = fmt.Errorf("nested CallTool = %q", out)
			}
		}
		once.Do(func() { handlerResult <- err })
	})
	if _, err := client.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	out, err := client.CallTool(context.Background(), "trigger_notify", nil)
	if err != nil || out != "notified" {
		t.Fatalf("trigger_notify = (%q, %v)", out, err)
	}
	if err := awaitMCPError910(t, handlerResult, "stdio notification handler nested RPC"); err != nil {
		t.Fatalf("notification handler nested RPC: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestMCPStdioBlockingNotificationHandlerDoesNotStallRPCs910(t *testing.T) {
	leaktest.Check(t)
	cfg := stdioHelperConfig(t, map[string]string{}, []string{"PATH", "TMP", "TEMP", "SYSTEMROOT", "HOME", "USERPROFILE"})
	client, err := NewMCPClient(cfg)
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	handlerEntered := make(chan struct{}, 1)
	handlerDone := make(chan struct{}, 1)
	gate := make(chan struct{})
	var gateOnce sync.Once
	releaseHandler := func() { gateOnce.Do(func() { close(gate) }) }
	t.Cleanup(releaseHandler)
	client.SetNotificationHandler(func(method string, _ jsonx.RawMessage) {
		if method != "notifications/tools/list_changed" {
			return
		}
		select {
		case handlerEntered <- struct{}{}:
		default:
		}
		<-gate
		handlerDone <- struct{}{}
	})
	if _, err := client.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	type callResult struct {
		out string
		err error
	}
	triggerResult := make(chan callResult, 1)
	go func() {
		out, err := client.CallTool(context.Background(), "trigger_notify", nil)
		triggerResult <- callResult{out: out, err: err}
	}()
	waitMCP(t, handlerEntered, "blocking stdio notification handler entered")
	select {
	case res := <-triggerResult:
		if res.err != nil || res.out != "notified" {
			t.Fatalf("trigger_notify while handler blocked = (%q, %v), want notified", res.out, res.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("trigger_notify stalled behind blocked notification handler (deadlock guard)")
	}
	out, err := client.CallTool(context.Background(), "echo", jsonx.RawMessage(`{"text":"while-blocked"}`))
	if err != nil || out != "remote:while-blocked" {
		t.Fatalf("unrelated RPC while handler blocked = (%q, %v)", out, err)
	}
	releaseHandler()
	waitMCP(t, handlerDone, "blocking stdio notification handler exit")
	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestMCPHTTPWatchNotificationHandlerNestedCallsAndSafeClose910(t *testing.T) {
	leaktest.Check(t)
	watchReady := make(chan struct{}, 1)
	watchEnded := make(chan struct{}, 1)
	trigger := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if r.Header.Get("Mcp-Session-Id") == "" {
				http.Error(w, "missing session", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			watchReady <- struct{}{}
			select {
			case <-trigger:
				writeMCPTestSSE(w, "message", `{"jsonrpc":"2.0","method":"notifications/tools/list_changed","params":{"source":"http-watch"}}`)
			case <-r.Context().Done():
				watchEnded <- struct{}{}
				return
			}
			<-r.Context().Done()
			watchEnded <- struct{}{}
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var req rpcRequest
		if err := jsonx.Unmarshal(raw, &req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "sess-watch-close")
			writeMCPJSONRPC(w, req.ID, map[string]any{"protocolVersion": "2025-06-18"}, nil)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			writeMCPJSONRPC(w, req.ID, map[string]any{"tools": []any{map[string]any{"name": "echo"}}}, nil)
		case "tools/call":
			writeMCPJSONRPC(w, req.ID, map[string]any{"content": []any{map[string]any{"type": "text", "text": "http-ok"}}}, nil)
		default:
			writeMCPJSONRPC(w, req.ID, nil, map[string]any{"code": -32601, "message": "no"})
		}
	}))
	t.Cleanup(server.Close)
	client, err := NewMCPClient(MCPConfig{Name: "watch", URL: server.URL, Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	handlerResult := make(chan error, 1)
	client.SetNotificationHandler(func(method string, _ jsonx.RawMessage) {
		if method != "notifications/tools/list_changed" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		tools, err := client.Tools(ctx)
		if err == nil && (len(tools) != 1 || tools[0].Name != "echo") {
			err = fmt.Errorf("nested Tools = %+v", tools)
		}
		if err == nil {
			out, callErr := client.CallTool(ctx, "echo", nil)
			if callErr != nil {
				err = callErr
			} else if out != "http-ok" {
				err = fmt.Errorf("nested CallTool = %q", out)
			}
		}
		if err == nil {
			err = client.Close()
		}
		select {
		case handlerResult <- err:
		default:
		}
	})
	if _, err := client.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	waitMCP(t, watchReady, "http watch stream start")
	trigger <- struct{}{}
	if err := awaitMCPError910(t, handlerResult, "http watch notification handler nested calls/Close"); err != nil {
		t.Fatalf("notification handler nested calls/Close: %v", err)
	}
	waitMCP(t, watchEnded, "http watch stream ended on handler Close")
	if err := client.Close(); err != nil {
		t.Fatalf("idempotent Close: %v", err)
	}
}

func TestMCPNotificationQueueBoundedAndFIFO910(t *testing.T) {
	leaktest.Check(t)
	client, err := NewMCPClient(MCPConfig{Name: "queue", URL: "http://127.0.0.1:1/mcp"})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	entered := make(chan struct{}, 1)
	gate := make(chan struct{})
	var gateOnce sync.Once
	releaseGate := func() { gateOnce.Do(func() { close(gate) }) }
	t.Cleanup(releaseGate)
	delivered := make(chan string, mcpNotificationQueueSize+4)
	var calls atomic.Int32
	client.SetNotificationHandler(func(_ string, params jsonx.RawMessage) {
		delivered <- string(params)
		if calls.Add(1) == 1 {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-gate
		}
	})
	client.dispatchNotification("notify", jsonx.RawMessage(`"0"`))
	waitMCP(t, entered, "notification handler entered")
	const extra = 5
	for i := 1; i <= mcpNotificationQueueSize+extra; i++ {
		client.dispatchNotification("notify", jsonx.RawMessage(fmt.Sprintf(`"%d"`, i)))
	}
	if got, want := client.notifDropped.Load(), uint64(extra); got != want {
		t.Fatalf("dropped notifications = %d, want %d", got, want)
	}
	releaseGate()
	for i := 0; i <= mcpNotificationQueueSize; i++ {
		select {
		case got := <-delivered:
			want := fmt.Sprintf(`"%d"`, i)
			if got != want {
				t.Fatalf("delivery[%d] = %s, want %s (FIFO order)", i, got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for notification delivery %d (deadlock guard)", i)
		}
	}
	select {
	case got := <-delivered:
		t.Fatalf("unexpected extra notification delivery %s", got)
	default:
	}
	if got := client.notifDropped.Load(); got != extra {
		t.Fatalf("dropped notifications after drain = %d, want %d", got, extra)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	client.notifQueueMu.Lock()
	done := client.notifDone
	client.notifQueueMu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("notification worker did not exit after Close (deadlock guard)")
		}
	}
}

func TestMCPLeaderCancellationDoesNotPoisonHealthyWaiter910(t *testing.T) {
	leaktest.Check(t)
	type testRoleKey struct{}
	const (
		roleLeader = "leader"
		roleWaiter = "waiter"
	)
	var initCount atomic.Int32
	var mu sync.Mutex
	currentSession := ""
	reinitStarted := make(chan struct{}, 1)
	releaseSecond := make(chan struct{})
	var releaseSecondOnce sync.Once
	releaseSecondInit := func() { releaseSecondOnce.Do(func() { close(releaseSecond) }) }
	expiredArrived := make(chan struct{}, 2)
	expiredGate := make(chan struct{})
	var expiredGateOnce sync.Once
	releaseExpired := func() { expiredGateOnce.Do(func() { close(expiredGate) }) }
	t.Cleanup(releaseExpired)
	t.Cleanup(releaseSecondInit)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req rpcRequest
		if err := jsonx.Unmarshal(raw, &req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "initialize":
			n := initCount.Add(1)
			if n == 2 {
				select {
				case reinitStarted <- struct{}{}:
				default:
				}
				// 第二次握手被取消，模拟 leader 取消毒化共享失败状态。
				select {
				case <-r.Context().Done():
					return
				case <-releaseSecond:
					return
				}
			}
			session := fmt.Sprintf("sess-leader-%d", n)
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
				// 让两个并发调用都先拿到 404（均已通过 ensureCallable）再各自重试。
				expiredArrived <- struct{}{}
				select {
				case <-expiredGate:
				case <-r.Context().Done():
					return
				}
				http.Error(w, "session expired", http.StatusNotFound)
				return
			}
			writeMCPJSONRPC(w, req.ID, map[string]any{"tools": []any{map[string]any{"name": "echo"}}}, nil)
		default:
			writeMCPJSONRPC(w, req.ID, nil, map[string]any{"code": -32601, "message": "no"})
		}
	}))
	t.Cleanup(server.Close)

	leaderSleepEntered := make(chan struct{}, 1)
	waiterSleepEntered := make(chan struct{}, 1)
	leaderGo := make(chan struct{})
	waiterGo := make(chan struct{})
	var leaderGoOnce, waiterGoOnce sync.Once
	releaseLeaderGo := func() { leaderGoOnce.Do(func() { close(leaderGo) }) }
	releaseWaiterGo := func() { waiterGoOnce.Do(func() { close(waiterGo) }) }
	t.Cleanup(releaseLeaderGo)
	t.Cleanup(releaseWaiterGo)
	client, err := NewMCPClient(MCPConfig{
		Name: "leader-cancel", URL: server.URL, Timeout: 2 * time.Second,
		Reconnect: MCPReconnectConfig{
			Enabled: true, MaxAttempts: 5, BaseDelay: time.Millisecond, MaxDelay: 2 * time.Millisecond,
			Sleep: func(ctx context.Context, _ time.Duration) error {
				switch ctx.Value(testRoleKey{}) {
				case roleLeader:
					leaderSleepEntered <- struct{}{}
					select {
					case <-leaderGo:
					case <-ctx.Done():
						return ctx.Err()
					}
				case roleWaiter:
					waiterSleepEntered <- struct{}{}
					select {
					case <-waiterGo:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				return ctx.Err()
			},
		},
	})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	mu.Lock()
	currentSession = "expired"
	mu.Unlock()

	leaderCancelCtx, cancelLeader := context.WithCancel(context.Background())
	defer cancelLeader()
	leaderCtx := context.WithValue(leaderCancelCtx, testRoleKey{}, roleLeader)
	waiterCtx := context.WithValue(context.Background(), testRoleKey{}, roleWaiter)

	leaderDone := make(chan error, 1)
	go func() {
		_, err := client.Tools(leaderCtx)
		leaderDone <- err
	}()
	waiterDone := make(chan error, 1)
	go func() {
		_, err := client.Tools(waiterCtx)
		waiterDone <- err
	}()
	waitMCP(t, expiredArrived, "leader 404 response arrived")
	waitMCP(t, expiredArrived, "healthy waiter 404 response arrived")
	releaseExpired()
	waitMCP(t, leaderSleepEntered, "leader entered 404 retry backoff")
	waitMCP(t, waiterSleepEntered, "healthy waiter entered 404 retry backoff")
	releaseLeaderGo()
	waitMCP(t, reinitStarted, "blocked leader reinit handshake")

	initWaits := make(chan struct{}, 4)
	client.testInitWaitHook = func() {
		select {
		case initWaits <- struct{}{}:
		default:
		}
	}
	releaseWaiterGo()
	waitMCP(t, initWaits, "healthy waiter blocked on leader reinit")
	cancelLeader()
	leaderErr := awaitMCPError910(t, leaderDone, "canceled leader Tools")
	if !errors.Is(leaderErr, ErrMCPTimeout) || !errors.Is(leaderErr, context.Canceled) {
		t.Fatalf("canceled leader error = %v, want ErrMCPTimeout wrapping context.Canceled", leaderErr)
	}
	if err := awaitMCPError910(t, waiterDone, "healthy waiter after leader cancel"); err != nil {
		t.Fatalf("healthy waiter failed because leader was canceled: %v", err)
	}
	if got := initCount.Load(); got != 3 {
		t.Fatalf("initialize count = %d, want 3 (initial + canceled leader + healthy waiter retry)", got)
	}
	if !client.Initialized() {
		t.Fatal("client not initialized after healthy waiter recovery")
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestMCPInitLockWaitRespectsContextCancellation910(t *testing.T) {
	client, err := NewMCPClient(MCPConfig{Name: "lock", URL: "http://127.0.0.1:1/mcp"})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	if err := client.lockInit(context.Background()); err != nil {
		t.Fatalf("lockInit: %v", err)
	}
	defer client.unlockInit()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan error, 1)
	go func() {
		_, err := client.reinitializeForGen(ctx, 0)
		done <- err
	}()
	err = awaitMCPError910(t, done, "canceled init lock wait")
	if !errors.Is(err, ErrMCPTimeout) || !errors.Is(err, context.Canceled) {
		t.Fatalf("reinitializeForGen canceled while waiting lock = %v, want ErrMCPTimeout+context.Canceled", err)
	}
}

func TestMCPCallAfterSessionExpiryReinitializesConcurrently910(t *testing.T) {
	leaktest.Check(t)
	var initCount atomic.Int32
	var mu sync.Mutex
	currentSession := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req rpcRequest
		if err := jsonx.Unmarshal(raw, &req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "initialize":
			n := initCount.Add(1)
			session := fmt.Sprintf("sess-call-%d", n)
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
				http.Error(w, "session expired", http.StatusNotFound)
				return
			}
			writeMCPJSONRPC(w, req.ID, map[string]any{"tools": []any{map[string]any{"name": "echo"}}}, nil)
		default:
			writeMCPJSONRPC(w, req.ID, nil, map[string]any{"code": -32601, "message": "no"})
		}
	}))
	t.Cleanup(server.Close)
	client, err := NewMCPClient(MCPConfig{
		Name: "call-expiry", URL: server.URL, Timeout: 2 * time.Second,
		Reconnect: MCPReconnectConfig{
			Enabled: true, MaxAttempts: 5, BaseDelay: time.Millisecond, MaxDelay: 2 * time.Millisecond,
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
	gen, initialized, transport := client.generationSnapshot()
	if !initialized || transport == nil {
		t.Fatalf("initial state: initialized=%v transport=%v", initialized, transport)
	}
	// 模拟会话恰在 ensureCallable 与 call 之间被其他协程标记过期。
	client.markSessionExpired(gen)
	const callers = 8
	start := make(chan struct{})
	errs := make(chan error, callers)
	var wg sync.WaitGroup
	for range callers {
		wg.Go(func() {
			<-start
			_, err := client.call(context.Background(), "tools/list", struct{}{})
			errs <- err
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent call after expiry = %v", err)
		}
	}
	if got := initCount.Load(); got != 2 {
		t.Fatalf("initialize count = %d, want 2 (single coordinated reinit)", got)
	}
	if !client.Initialized() {
		t.Fatal("client not initialized after coordinated reinit")
	}
}

func TestMCPConcurrentCallersWaitForCoordinatedReinitAndCancel910(t *testing.T) {
	leaktest.Check(t)
	var initCount atomic.Int32
	var mu sync.Mutex
	currentSession := ""
	var blockReinit atomic.Bool
	reinitStarted := make(chan struct{}, 1)
	reinitRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseReinit := func() { releaseOnce.Do(func() { close(reinitRelease) }) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req rpcRequest
		if err := jsonx.Unmarshal(raw, &req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "initialize":
			n := initCount.Add(1)
			if n > 1 && blockReinit.Load() {
				select {
				case reinitStarted <- struct{}{}:
				default:
				}
				select {
				case <-reinitRelease:
				case <-r.Context().Done():
					return
				}
			}
			session := fmt.Sprintf("sess-wait-%d", n)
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
				http.Error(w, "session expired", http.StatusNotFound)
				return
			}
			writeMCPJSONRPC(w, req.ID, map[string]any{"tools": []any{map[string]any{"name": "echo"}}}, nil)
		case "tools/call":
			mu.Lock()
			want := currentSession
			mu.Unlock()
			if r.Header.Get("Mcp-Session-Id") != want {
				http.Error(w, "session expired", http.StatusNotFound)
				return
			}
			writeMCPJSONRPC(w, req.ID, map[string]any{"content": []any{map[string]any{"type": "text", "text": "ok"}}}, nil)
		default:
			writeMCPJSONRPC(w, req.ID, nil, map[string]any{"code": -32601, "message": "no"})
		}
	}))
	t.Cleanup(releaseReinit)
	t.Cleanup(server.Close)
	client, err := NewMCPClient(MCPConfig{
		Name: "wait-reinit", URL: server.URL, Timeout: 2 * time.Second,
		Reconnect: MCPReconnectConfig{
			Enabled: true, MaxAttempts: 5, BaseDelay: time.Millisecond, MaxDelay: 2 * time.Millisecond,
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
	mu.Lock()
	currentSession = "expired"
	mu.Unlock()
	blockReinit.Store(true)

	leaderDone := make(chan error, 1)
	go func() {
		_, err := client.Tools(context.Background())
		leaderDone <- err
	}()
	waitMCP(t, reinitStarted, "blocked coordinated reinit")

	initWaits := make(chan struct{}, 4)
	client.testInitWaitHook = func() {
		select {
		case initWaits <- struct{}{}:
		default:
		}
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	canceledDone := make(chan error, 1)
	go func() {
		_, err := client.CallTool(canceledCtx, "echo", nil)
		canceledDone <- err
	}()
	// 等待取消方确实阻塞在初始化信号量上后再取消，避免测试依赖调度时机。
	waitMCP(t, initWaits, "canceled waiter entered init lock wait")
	cancel()
	err = awaitMCPError910(t, canceledDone, "canceled caller waiting for reinit")
	if !errors.Is(err, ErrMCPTimeout) || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled waiter error = %v, want ErrMCPTimeout wrapping context.Canceled", err)
	}
	if errors.Is(err, ErrMCPNotInitialized) {
		t.Fatalf("canceled waiter returned spurious ErrMCPNotInitialized: %v", err)
	}
	if client.isClosed() {
		t.Fatal("canceled waiter unexpectedly closed healthy client")
	}
	healthyDone := make(chan error, 1)
	go func() {
		_, err := client.Tools(context.Background())
		healthyDone <- err
	}()
	waitMCP(t, initWaits, "healthy waiter entered init lock wait")
	releaseReinit()
	if err := awaitMCPError910(t, leaderDone, "leader reconnect"); err != nil {
		t.Fatalf("leader Tools after reinit: %v", err)
	}
	if err := awaitMCPError910(t, healthyDone, "healthy waiter reconnect"); err != nil {
		t.Fatalf("healthy waiter Tools after reinit: %v", err)
	}
	if got := initCount.Load(); got != 2 {
		t.Fatalf("initialize count = %d, want 2 (single coordinated reinit)", got)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestMCPToolIdentityEscapingIsInjective910(t *testing.T) {
	permissionPairs := []struct {
		server string
		name   string
	}{
		{"srv", "echo"},
		{"a", "b.c"},
		{"a.b", "c"},
		{"a%2Eb", "c"},
		{"a", "b%2Ec"},
		{"a.b.c", "d"},
		{"mcp.srv", "resource.runbook"},
		{"mcp", "srv.resource.runbook"},
		{"weather-api", "get_weather"},
		{" a", "b"},
		{"a", "b"},
		{"", ""},
		{"", "a"},
		{"a", ""},
	}
	seenPermissions := make(map[string]string, len(permissionPairs))
	for _, pair := range permissionPairs {
		got := ToolPermission(pair.server, pair.name)
		key := fmt.Sprintf("(%q,%q)", pair.server, pair.name)
		if prev, ok := seenPermissions[got]; ok {
			t.Fatalf("ToolPermission collision: %s and %s both = %q", prev, key, got)
		}
		seenPermissions[got] = key
	}
	if got := ToolPermission("srv", "echo"); got != "ai.tool.srv.echo" {
		t.Fatalf("simple ToolPermission = %q, want unchanged ai.tool.srv.echo", got)
	}
	if got := ToolPermission("weather-api", "get_weather"); got != "ai.tool.weather-api.get_weather" {
		t.Fatalf("simple ToolPermission with dash/underscore = %q", got)
	}
	if ToolPermission("a", "b.c") == ToolPermission("a.b", "c") {
		t.Fatal("ToolPermission dotted component collision still present")
	}
	if ToolPermission("mcp.srv", "resource.runbook") == ToolPermission("mcp", "srv.resource.runbook") {
		t.Fatal("ToolPermission mcp resource dotted collision still present")
	}

	toolPairs := []struct {
		server string
		name   string
	}{
		{"srv", "echo"},
		{"a_b", "c"},
		{"a", "b_c"},
		{"a_b", "c_d"},
		{"my server", "do/thing"},
		{"my_server", "do_thing"},
		{"a/b", "c"},
		{"a", "b.c"},
		{"a.b", "c"},
		{"a-z", "b"},
		{"a", "z"},
		{"-z", "x"},
		{"-", "z"},
		{"ex", "ample"},
		{"", ""},
		{"", "a"},
		{"a", ""},
		{"_", "a"},
		{"a", "_"},
		{"a", strings.Repeat("x", 220) + "1"},
		{"a", strings.Repeat("x", 220) + "2"},
	}
	seenNames := make(map[string]string, len(toolPairs))
	for _, pair := range toolPairs {
		got := MCPToolName(pair.server, pair.name)
		key := fmt.Sprintf("(%q,%q)", pair.server, pair.name)
		if got == "" || len(got) > maxMCPToolNameLength {
			t.Fatalf("MCPToolName%s = %q (len=%d), want 1..%d bytes", key, got, len(got), maxMCPToolNameLength)
		}
		for _, r := range got {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
				continue
			}
			t.Fatalf("MCPToolName%s = %q contains invalid character %q", key, got, r)
		}
		if prev, ok := seenNames[got]; ok {
			t.Fatalf("MCPToolName collision: %s and %s both = %q", prev, key, got)
		}
		seenNames[got] = key
		if again := MCPToolName(pair.server, pair.name); again != got {
			t.Fatalf("MCPToolName%s not deterministic: %q vs %q", key, got, again)
		}
	}
	if got := MCPToolName("srv", "echo"); got != "srv_echo" {
		t.Fatalf("simple MCPToolName = %q, want unchanged srv_echo", got)
	}
	if got := MCPToolName("weather-api", "get-weather"); got != "weather-api_get-weather" {
		t.Fatalf("simple hyphenated MCPToolName = %q", got)
	}
	if MCPToolName("a_b", "c") == MCPToolName("a", "b_c") {
		t.Fatal("MCPToolName underscore delimiter collision still present")
	}
	if MCPToolName("my server", "do/thing") == MCPToolName("my_server", "do_thing") {
		t.Fatal("MCPToolName sanitized-character collision still present")
	}

	// 两个旧实现会碰撞的 (server,tool) 工具必须注册为不同工具和权限，
	// 且授权其中一个不会授权另一个。
	first := MCPTool{Name: "b.c"}.AsTool("a")
	second := MCPTool{Name: "c"}.AsTool("a.b")
	if first.Name == second.Name || first.Permission == second.Permission {
		t.Fatalf("colliding tools share identity: first=%+v second=%+v", first, second)
	}
	registry := NewRegistry()
	var firstCalls, secondCalls atomic.Int32
	if err := registry.Register(first, ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
		firstCalls.Add(1)
		return "first", nil
	})); err != nil {
		t.Fatalf("register first: %v", err)
	}
	if err := registry.Register(second, ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
		secondCalls.Add(1)
		return "second", nil
	})); err != nil {
		t.Fatalf("register second: %v", err)
	}
	authorizer := AuthorizerFunc(func(_ context.Context, permission string) bool {
		return permission == first.Permission
	})
	if out, err := registry.Execute(context.Background(), first.Name, nil, authorizer); err != nil || out != "first" {
		t.Fatalf("Execute first = (%q, %v)", out, err)
	}
	if _, err := registry.Execute(context.Background(), second.Name, nil, authorizer); !errors.Is(err, ErrToolDenied) {
		t.Fatalf("Execute second error = %v, want ErrToolDenied (no shared permission)", err)
	}
	if firstCalls.Load() != 1 || secondCalls.Load() != 0 {
		t.Fatalf("executor calls = first:%d second:%d, want 1/0", firstCalls.Load(), secondCalls.Load())
	}
}

func TestMCPToolNameTruncationDomainSeparation910(t *testing.T) {
	truncated := MCPToolName(strings.Repeat("a", 120), strings.Repeat("b", 20))
	if len(truncated) > maxMCPToolNameLength {
		t.Fatalf("truncated name len = %d, want <= %d", len(truncated), maxMCPToolNameLength)
	}
	if !strings.Contains(truncated, "__") {
		t.Fatalf("truncated name %q missing __ marker", truncated)
	}
	for _, r := range truncated {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			continue
		}
		t.Fatalf("truncated name %q contains invalid character %q", truncated, r)
	}
	oldCollision := MCPToolName(strings.Repeat("a", 115), "b3fd7c2a301c")
	if truncated == oldCollision {
		t.Fatalf("truncated name collides with legal untruncated name: %q", truncated)
	}
	if strings.Contains(oldCollision, "__") {
		t.Fatalf("untruncated name unexpectedly contains marker: %q", oldCollision)
	}
	boundaryUntruncated := MCPToolName(strings.Repeat("a", 110), strings.Repeat("b", 17))
	if len(boundaryUntruncated) != 128 || strings.Contains(boundaryUntruncated, "__") {
		t.Fatalf("boundary untruncated name = %q (len=%d), want 128 without marker", boundaryUntruncated, len(boundaryUntruncated))
	}
	if truncated == boundaryUntruncated {
		t.Fatalf("truncated name collides with 128-byte untruncated name: %q", truncated)
	}
	if strings.Count(MCPToolName("srv", "echo"), "_") != 1 {
		t.Fatal("untruncated encoded name must contain exactly one delimiter underscore")
	}

	// 截断不能切断 -zHH 转义序列：在第 110 字节预算处 "__" 换成 -z5f 的中间。
	server := strings.Repeat("a", 108) + "_" + strings.Repeat("c", 20)
	escaped := MCPToolName(server, "b")
	before, after, ok := strings.Cut(escaped, "__")
	if !ok || len(escaped) > maxMCPToolNameLength {
		t.Fatalf("escaped truncation result = %q (len=%d)", escaped, len(escaped))
	}
	prefix := before
	if prefix != strings.Repeat("a", 108) {
		t.Fatalf("truncated escape prefix = %q, want %q", prefix, strings.Repeat("a", 108))
	}
	if !strings.HasPrefix(escapeMCPNameComponent(server)+"_b", prefix) {
		t.Fatalf("prefix %q is not a prefix of full encoding", prefix)
	}
	suffix := after
	if len(suffix) != 16 {
		t.Fatalf("truncation hash suffix len = %d, want 16: %q", len(suffix), escaped)
	}
	for _, r := range suffix {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') {
			continue
		}
		t.Fatalf("truncation hash suffix %q contains invalid character %q", suffix, r)
	}
	if got := MCPToolName(strings.Repeat("a", 120), strings.Repeat("b", 20)); got != truncated {
		t.Fatalf("truncated name not deterministic: %q vs %q", truncated, got)
	}
}

func TestMCPTransientHTTPErrorRehandshakesAndNotifiesReconnect910(t *testing.T) {
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusTooManyRequests} {
		t.Run(fmt.Sprintf("status_%d", status), func(t *testing.T) {
			leaktest.Check(t)
			var initCount atomic.Int32
			var mu sync.Mutex
			currentSession := ""
			var failOnce atomic.Bool
			failOnce.Store(true)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				var req rpcRequest
				if err := jsonx.Unmarshal(raw, &req); err != nil {
					http.Error(w, "bad json", http.StatusBadRequest)
					return
				}
				switch req.Method {
				case "initialize":
					n := initCount.Add(1)
					session := fmt.Sprintf("sess-transient-%d", n)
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
						http.Error(w, "session expired", http.StatusNotFound)
						return
					}
					if failOnce.Swap(false) {
						http.Error(w, "transient failure", status)
						return
					}
					writeMCPJSONRPC(w, req.ID, map[string]any{"tools": []any{map[string]any{"name": "echo"}}}, nil)
				default:
					writeMCPJSONRPC(w, req.ID, nil, map[string]any{"code": -32601, "message": "no"})
				}
			}))
			t.Cleanup(server.Close)
			client, err := NewMCPClient(MCPConfig{
				Name: "transient", URL: server.URL, Timeout: 2 * time.Second,
				Reconnect: MCPReconnectConfig{
					Enabled: true, MaxAttempts: 3, BaseDelay: time.Millisecond, MaxDelay: 2 * time.Millisecond,
					Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
				},
			})
			if err != nil {
				t.Fatalf("NewMCPClient: %v", err)
			}
			t.Cleanup(func() { _ = client.Close() })
			reconnected := make(chan struct{}, 2)
			client.SetReconnectHandler(func() {
				select {
				case reconnected <- struct{}{}:
				default:
				}
			})
			if _, err := client.Initialize(context.Background()); err != nil {
				t.Fatalf("Initialize: %v", err)
			}
			tools, err := client.Tools(context.Background())
			if err != nil || len(tools) != 1 || tools[0].Name != "echo" {
				t.Fatalf("Tools after transient %d = (%+v, %v)", status, tools, err)
			}
			if got := initCount.Load(); got != 2 {
				t.Fatalf("initialize count = %d, want 2 (same-generation transient re-handshake)", got)
			}
			if got := client.SessionID(); got != "sess-transient-2" {
				t.Fatalf("session after transient %d = %q, want sess-transient-2", status, got)
			}
			select {
			case <-reconnected:
			case <-time.After(5 * time.Second):
				t.Fatalf("reconnect callback not invoked after transient %d (deadlock guard)", status)
			}
			if err := client.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
		})
	}
}

func TestMCPNotificationQueueByteBound910(t *testing.T) {
	type byteQueueHarness struct {
		client    *MCPClient
		delivered chan string
		release   func()
	}
	newHarness := func(t *testing.T) *byteQueueHarness {
		t.Helper()
		client, err := NewMCPClient(MCPConfig{Name: "byte-queue", URL: "http://127.0.0.1:1/mcp"})
		if err != nil {
			t.Fatalf("NewMCPClient: %v", err)
		}
		t.Cleanup(func() { _ = client.Close() })
		entered := make(chan struct{}, 1)
		gate := make(chan struct{})
		var gateOnce sync.Once
		release := func() { gateOnce.Do(func() { close(gate) }) }
		t.Cleanup(release)
		delivered := make(chan string, 8)
		var calls atomic.Int32
		digest := func(params jsonx.RawMessage) string {
			if len(params) <= 16 {
				return string(params)
			}
			return fmt.Sprintf("%d:%c", len(params), params[0])
		}
		client.SetNotificationHandler(func(_ string, params jsonx.RawMessage) {
			delivered <- digest(params)
			if calls.Add(1) == 1 {
				select {
				case entered <- struct{}{}:
				default:
				}
				<-gate
			}
		})
		client.dispatchNotification("n", jsonx.RawMessage(`"0"`))
		waitMCP(t, entered, "byte queue handler entered")
		return &byteQueueHarness{client: client, delivered: delivered, release: release}
	}
	expectDeliveries := func(t *testing.T, delivered <-chan string, wants ...string) {
		t.Helper()
		for i, want := range wants {
			select {
			case got := <-delivered:
				if got != want {
					t.Fatalf("delivery[%d] = %q, want %q", i, got, want)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("timed out waiting for delivery %d (deadlock guard)", i)
			}
		}
		select {
		case got := <-delivered:
			t.Fatalf("unexpected extra delivery %q", got)
		default:
		}
	}
	closeAndCheck := func(t *testing.T, client *MCPClient) {
		t.Helper()
		if err := client.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		client.notifQueueMu.Lock()
		queueLen := len(client.notifQueue)
		queuedBytes := client.notifQueuedBytes
		done := client.notifDone
		client.notifQueueMu.Unlock()
		if queueLen != 0 || queuedBytes != 0 {
			t.Fatalf("notification queue not cleared on Close: len=%d bytes=%d", queueLen, queuedBytes)
		}
		if done != nil {
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("notification worker did not exit after Close (deadlock guard)")
			}
		}
	}

	t.Run("single oversized payload dropped without blocking or enqueue", func(t *testing.T) {
		leaktest.Check(t)
		h := newHarness(t)
		oversized := jsonx.RawMessage(strings.Repeat("x", mcpNotificationQueueBytes+1))
		h.client.dispatchNotification("n", oversized)
		if got := h.client.notifDropped.Load(); got != 1 {
			t.Fatalf("dropped after oversized notification = %d, want 1", got)
		}
		h.client.dispatchNotification("n", jsonx.RawMessage(`"keep"`))
		if got := h.client.notifDropped.Load(); got != 1 {
			t.Fatalf("dropped after accepted small notification = %d, want 1", got)
		}
		h.release()
		expectDeliveries(t, h.delivered, `"0"`, `"keep"`)
		if got := h.client.notifDropped.Load(); got != 1 {
			t.Fatalf("dropped after drain = %d, want 1", got)
		}
		closeAndCheck(t, h.client)
	})

	t.Run("cumulative payloads stop at byte bound while below count bound", func(t *testing.T) {
		leaktest.Check(t)
		h := newHarness(t)
		perPayload := mcpNotificationQueueBytes / 4
		payloads := make([]jsonx.RawMessage, 4)
		for i := range payloads {
			payloads[i] = jsonx.RawMessage(strings.Repeat(string(rune('1'+i)), perPayload))
		}
		for _, payload := range payloads {
			h.client.dispatchNotification("n", payload)
		}
		if got := h.client.notifDropped.Load(); got != 1 {
			t.Fatalf("dropped after cumulative overflow = %d, want 1 (4th exceeds byte bound)", got)
		}
		h.client.notifQueueMu.Lock()
		queuedLen := len(h.client.notifQueue)
		queuedBytes := h.client.notifQueuedBytes
		h.client.notifQueueMu.Unlock()
		if queuedLen != 3 || queuedBytes <= 0 || queuedBytes > mcpNotificationQueueBytes {
			t.Fatalf("queued state = len:%d bytes:%d, want 3 items within %d bytes", queuedLen, queuedBytes, mcpNotificationQueueBytes)
		}
		h.client.dispatchNotification("n", jsonx.RawMessage(`"tail"`))
		if got := h.client.notifDropped.Load(); got != 1 {
			t.Fatalf("dropped after tail = %d, want 1 (tail fits remaining byte budget)", got)
		}
		h.release()
		expectDeliveries(t, h.delivered,
			`"0"`,
			fmt.Sprintf("%d:1", perPayload),
			fmt.Sprintf("%d:2", perPayload),
			fmt.Sprintf("%d:3", perPayload),
			`"tail"`,
		)
		if got := h.client.notifDropped.Load(); got != 1 {
			t.Fatalf("dropped after drain = %d, want 1", got)
		}
		closeAndCheck(t, h.client)
	})
}
