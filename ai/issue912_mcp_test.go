package ai

// 回归 #912：MCP 持久 SSE 流不得因累计配额中断，且所有解码器限制错误
// 必须同时映射为 ErrMCPProtocol + ErrMCPLimit。

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/leaktest"
)

func mcpLongLivedBurst912(t *testing.T) string {
	t.Helper()
	const prefix = `data: {"jsonrpc":"2.0","method":"x","params":{"pad":"`
	const suffix = `"}}` + "\n\n"
	targetLen := maxMCPResponseBytes/(maxSSEEvents+1) + 1
	pad := max(targetLen-len(prefix)-len(suffix), 1)
	event := prefix + strings.Repeat("a", pad) + suffix
	burst := strings.Repeat(event, maxSSEEvents+1)
	if len(burst) <= maxMCPResponseBytes || len(burst) < len(event)*(maxSSEEvents+1) {
		t.Fatalf("test burst too small: len=%d event=%d count=%d", len(burst), len(event), maxSSEEvents+1)
	}
	return burst
}

func awaitMCPWatchOutput912(t *testing.T, ch <-chan struct{}, ended <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-ended:
		t.Fatalf("%s: watch stream ended unexpectedly", what)
	}
}

func awaitMCPChannel912(ch <-chan struct{}) {
	<-ch
}

func TestMCPHTTPWatchLongLivedStreamSurvivesCumulativeLimitsAndReconnects912(t *testing.T) {
	leaktest.Check(t)
	burst := mcpLongLivedBurst912(t)
	var initCount, watchRequests, delays, processed atomic.Int32
	watchReady := make(chan struct{}, 4)
	watchEnded := make(chan struct{}, 4)
	triggerDisconnect := make(chan struct{}, 1)
	notified := make(chan struct{}, 4)
	reconnected := make(chan struct{}, 1)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if r.Header.Get("Mcp-Session-Id") == "" || !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
				http.Error(w, "missing session/accept", http.StatusBadRequest)
				return
			}
			n := watchRequests.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			watchReady <- struct{}{}
			if n == 1 {
				if _, err := io.WriteString(w, burst); err != nil {
					watchEnded <- struct{}{}
					return
				}
				writeMCPTestSSE(w, "message", `{"jsonrpc":"2.0","method":"notifications/tools/list_changed","params":{"phase":1}}`)
				select {
				case <-triggerDisconnect:
					watchEnded <- struct{}{}
					return
				case <-r.Context().Done():
					watchEnded <- struct{}{}
					return
				}
			}
			writeMCPTestSSE(w, "message", `{"jsonrpc":"2.0","method":"notifications/tools/list_changed","params":{"phase":2}}`)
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
			n := initCount.Add(1)
			w.Header().Set("Mcp-Session-Id", "sess-"+strconv.Itoa(int(n)))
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

	client, err := NewMCPClient(MCPConfig{
		Name: "watch", URL: server.URL, Timeout: 5 * time.Second,
		Reconnect: MCPReconnectConfig{
			Enabled: true, MaxAttempts: 3, BaseDelay: time.Millisecond, MaxDelay: 2 * time.Millisecond,
			Sleep: func(ctx context.Context, _ time.Duration) error {
				delays.Add(1)
				return ctx.Err()
			},
		},
	})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	client.SetNotificationHandler(func(method string, _ jsonx.RawMessage) {
		if method == "x" {
			processed.Add(1)
		}
	})
	client.SetToolsChangedHandler(func() { notified <- struct{}{} })
	client.SetReconnectHandler(func() { reconnected <- struct{}{} })
	if _, err := client.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	awaitMCPChannel912(watchReady)
	awaitMCPWatchOutput912(t, notified, watchEnded, "long-lived watch notification")
	if got, want := processed.Load(), int32(maxSSEEvents+1); got != want {
		t.Fatalf("watch processed burst notifications = %d, want %d", got, want)
	}
	if got := watchRequests.Load(); got != 1 {
		t.Fatalf("watch requests after long-lived burst = %d, want 1", got)
	}
	if got := initCount.Load(); got != 1 {
		t.Fatalf("initialize count after long-lived burst = %d, want 1", got)
	}
	if got := delays.Load(); got != 0 {
		t.Fatalf("reconnect delays after long-lived burst = %d, want 0", got)
	}
	select {
	case <-reconnected:
		t.Fatal("long-lived watch unexpectedly reconnected after cumulative limits")
	default:
	}

	triggerDisconnect <- struct{}{}
	awaitMCPChannel912(watchEnded)
	awaitMCPChannel912(reconnected)
	awaitMCPChannel912(watchReady)
	awaitMCPWatchOutput912(t, notified, watchEnded, "notification after watch reconnect")
	if got := watchRequests.Load(); got != 2 {
		t.Fatalf("watch requests after reconnect = %d, want 2", got)
	}
	if got := initCount.Load(); got != 2 {
		t.Fatalf("initialize count after reconnect = %d, want 2", got)
	}
	if got := delays.Load(); got < 1 {
		t.Fatalf("reconnect delays after disconnect = %d, want >= 1", got)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	awaitMCPChannel912(watchEnded)
}

func TestMCPLegacySSELongLivedStreamSurvivesCumulativeLimitsAndReconnects912(t *testing.T) {
	leaktest.Check(t)
	burst := mcpLongLivedBurst912(t)
	var initCount, streams, delays, processed atomic.Int32
	streamReady := make(chan struct{}, 4)
	streamEnded := make(chan struct{}, 4)
	triggerDisconnect := make(chan struct{}, 1)
	notified := make(chan struct{}, 4)
	reconnected := make(chan struct{}, 1)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sse":
			n := streams.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			writeMCPTestSSE(w, "endpoint", "/messages?sessionId=sess-"+strconv.Itoa(int(n)))
			streamReady <- struct{}{}
			if n == 1 {
				if _, err := io.WriteString(w, burst); err != nil {
					streamEnded <- struct{}{}
					return
				}
				writeMCPTestSSE(w, "message", `{"jsonrpc":"2.0","method":"notifications/tools/list_changed","params":{"phase":1}}`)
				select {
				case <-triggerDisconnect:
					streamEnded <- struct{}{}
					return
				case <-r.Context().Done():
					streamEnded <- struct{}{}
					return
				}
			}
			writeMCPTestSSE(w, "message", `{"jsonrpc":"2.0","method":"notifications/tools/list_changed","params":{"phase":2}}`)
			<-r.Context().Done()
			streamEnded <- struct{}{}
			return
		case "/messages":
			if r.Method != http.MethodPost {
				http.Error(w, "post only", http.StatusMethodNotAllowed)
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
			var result any
			switch req.Method {
			case "initialize":
				initCount.Add(1)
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
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	client, err := NewMCPClient(MCPConfig{
		Name: "sse", Transport: MCPTransportSSE, URL: server.URL + "/sse", Timeout: 5 * time.Second,
		Reconnect: MCPReconnectConfig{
			Enabled: true, MaxAttempts: 3, BaseDelay: time.Millisecond, MaxDelay: 2 * time.Millisecond,
			Sleep: func(ctx context.Context, _ time.Duration) error {
				delays.Add(1)
				return ctx.Err()
			},
		},
	})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	client.SetNotificationHandler(func(method string, _ jsonx.RawMessage) {
		if method == "x" {
			processed.Add(1)
		}
	})
	client.SetToolsChangedHandler(func() { notified <- struct{}{} })
	client.SetReconnectHandler(func() { reconnected <- struct{}{} })
	if _, err := client.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	awaitMCPChannel912(streamReady)
	awaitMCPWatchOutput912(t, notified, streamEnded, "long-lived legacy sse notification")
	if got, want := processed.Load(), int32(maxSSEEvents+1); got != want {
		t.Fatalf("legacy sse processed burst notifications = %d, want %d", got, want)
	}
	if got := streams.Load(); got != 1 {
		t.Fatalf("legacy streams after burst = %d, want 1", got)
	}
	if got := initCount.Load(); got != 1 {
		t.Fatalf("legacy initialize count after burst = %d, want 1", got)
	}
	if got := delays.Load(); got != 0 {
		t.Fatalf("legacy reconnect delays after burst = %d, want 0", got)
	}
	select {
	case <-reconnected:
		t.Fatal("long-lived legacy sse unexpectedly reconnected after cumulative limits")
	default:
	}

	triggerDisconnect <- struct{}{}
	awaitMCPChannel912(streamEnded)
	awaitMCPChannel912(reconnected)
	awaitMCPChannel912(streamReady)
	awaitMCPWatchOutput912(t, notified, streamEnded, "legacy sse notification after reconnect")
	if got := streams.Load(); got != 2 {
		t.Fatalf("legacy streams after reconnect = %d, want 2", got)
	}
	if got := initCount.Load(); got != 2 {
		t.Fatalf("legacy initialize count after reconnect = %d, want 2", got)
	}
	if got := delays.Load(); got < 1 {
		t.Fatalf("legacy reconnect delays after disconnect = %d, want >= 1", got)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	awaitMCPChannel912(streamEnded)
}

func TestMCPSSEDecoderLimitClassification912(t *testing.T) {
	for _, limitErr := range []error{errSSELineTooLong, errSSEStreamTooLarge, errSSETooManyEvents} {
		wrapped := wrapMCPSSEDecoderError(limitErr)
		if !errors.Is(wrapped, ErrMCPProtocol) || !errors.Is(wrapped, ErrMCPLimit) ||
			!errors.Is(wrapped, ErrStreamProtocol) || !strings.Contains(wrapped.Error(), "read sse stream") {
			t.Fatalf("wrap(%v) = %v, want ErrMCPProtocol+ErrMCPLimit+ErrStreamProtocol", limitErr, wrapped)
		}
	}
	nonLimit := wrapMCPSSEDecoderError(errors.New("boom"))
	if !errors.Is(nonLimit, ErrMCPProtocol) || errors.Is(nonLimit, ErrMCPLimit) {
		t.Fatalf("non-limit wrap = %v, want ErrMCPProtocol only", nonLimit)
	}
}

func TestMCPEventStreamDecoderLimitErrorsCarryErrMCPLimit912(t *testing.T) {
	client, err := NewMCPClient(MCPConfig{Name: "srv", URL: "https://example.com/mcp"})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	client.resourceLimits.maxResponseBytes = 64
	transport := &streamableHTTPTransport{client: client}
	cases := []struct {
		name string
		body string
	}{
		{name: "line limit", body: strings.Repeat("x", 200)},
		{name: "cumulative stream limit", body: strings.Repeat("data: {}\n\n", 20)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := transport.decodeEventStream(context.Background(), strings.NewReader(tc.body), 1)
			if !errors.Is(err, ErrMCPProtocol) || !errors.Is(err, ErrMCPLimit) ||
				!strings.Contains(err.Error(), "read sse stream") {
				t.Fatalf("decodeEventStream error = %v, want ErrMCPProtocol+ErrMCPLimit", err)
			}
		})
	}
}

func TestMCPDecoderScannerLimitCarriesErrMCPLimit912(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{name: "stream bytes", body: strings.Repeat(": keepalive\n", maxMCPResponseBytes/4+1024)},
		{name: "line bytes", body: "data: " + strings.Repeat("q", maxMCPResponseBytes+1) + "\n\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeSSEResponse(strings.NewReader(tc.body), 1)
			if !errors.Is(err, ErrMCPProtocol) || !errors.Is(err, ErrMCPLimit) ||
				!strings.Contains(err.Error(), "read sse stream") {
				t.Fatalf("decodeSSEResponse error = %v, want ErrMCPProtocol+ErrMCPLimit", err)
			}
		})
	}
}

func TestMCPWatchLineLimitErrorCarriesErrMCPLimit912(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: "+strings.Repeat("y", 1000)+"\n\n")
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
			w.Header().Set("Mcp-Session-Id", "sess-watch-limit")
			writeMCPJSONRPC(w, req.ID, map[string]any{"protocolVersion": "2025-06-18"}, nil)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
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
	if _, err := client.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	client.resourceLimits.maxResponseBytes = 128
	err, retry := client.runHTTPWatch(context.Background())
	if !retry || !errors.Is(err, ErrMCPProtocol) || !errors.Is(err, ErrMCPLimit) ||
		!strings.Contains(err.Error(), "read sse stream") {
		t.Fatalf("runHTTPWatch error = (%v, retry=%v), want ErrMCPProtocol+ErrMCPLimit", err, retry)
	}
}

func TestMCPLegacySSEStartLimitErrorCarriesErrMCPLimit912(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sse" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: "+strings.Repeat("z", 1000)+"\n\n")
	}))
	t.Cleanup(server.Close)
	client, err := NewMCPClient(MCPConfig{
		Name: "sse", Transport: MCPTransportSSE, URL: server.URL + "/sse", Timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	client.resourceLimits.maxResponseBytes = 128
	_, err = client.Initialize(context.Background())
	if !errors.Is(err, ErrMCPProtocol) || !errors.Is(err, ErrMCPLimit) ||
		!strings.Contains(err.Error(), "read sse stream") {
		t.Fatalf("legacy Start error = %v, want ErrMCPProtocol+ErrMCPLimit", err)
	}
}

func TestMCPLegacySSEConsumeStreamLimitErrorCarriesErrMCPLimit912(t *testing.T) {
	streamReady := make(chan struct{}, 1)
	triggerOversized := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sse":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			writeMCPTestSSE(w, "endpoint", "/messages?sessionId=sess-consume-limit")
			streamReady <- struct{}{}
			select {
			case <-triggerOversized:
				_, _ = io.WriteString(w, "data: "+strings.Repeat("w", 1000)+"\n\n")
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
			case <-r.Context().Done():
				return
			}
			<-r.Context().Done()
			return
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
			if req.Method == "tools/list" {
				triggerOversized <- struct{}{}
				w.WriteHeader(http.StatusAccepted)
				return
			}
			result := map[string]any{
				"protocolVersion": "2024-11-05",
				"serverInfo":      map[string]any{"name": "sse", "version": "1"},
			}
			payload, _ := jsonx.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	client, err := NewMCPClient(MCPConfig{
		Name: "sse", Transport: MCPTransportSSE, URL: server.URL + "/sse", Timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	client.resourceLimits.maxResponseBytes = 512
	if _, err := client.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	waitMCP(t, streamReady, "legacy sse stream start")
	_, err = client.Tools(context.Background())
	if !errors.Is(err, ErrMCPProtocol) || !errors.Is(err, ErrMCPLimit) ||
		!strings.Contains(err.Error(), "read sse stream") {
		t.Fatalf("legacy consumeStream error = %v, want ErrMCPProtocol+ErrMCPLimit", err)
	}
}
