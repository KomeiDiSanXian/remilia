package ai

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/leaktest"
)

func newLeakSafeHTTPClient() *http.Client {
	return &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
}

// TestMCPClientRequestsLeaveNoGoroutines 验证 MCP Streamable HTTP 客户端在
// initialize/tools/call 请求完成、服务端关闭后不留下连接或后台 goroutine。
func TestMCPClientRequestsLeaveNoGoroutines(t *testing.T) {
	leaktest.Check(t)
	server := &mcpTestServer{}
	httpServer := httptest.NewServer(http.HandlerFunc(server.handler))
	t.Cleanup(httpServer.Close)
	client, err := NewMCPClient(MCPConfig{
		Name:       "srv",
		URL:        httpServer.URL,
		Timeout:    2 * time.Second,
		HTTPClient: newLeakSafeHTTPClient(),
	})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	ctx := context.Background()
	if _, err := client.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	tools, err := client.Tools(ctx)
	if err != nil || len(tools) != 1 || tools[0].Name != "echo" {
		t.Fatalf("Tools = (%+v, %v)", tools, err)
	}
	out, err := client.CallTool(ctx, "echo", jsonx.RawMessage(`{"text":"hi"}`))
	if err != nil || out != "remote:hi" {
		t.Fatalf("CallTool = (%q, %v)", out, err)
	}
}

// TestMCPClientTimeoutCleanupLeavesNoGoroutines 验证请求超时/取消时客户端
// 返回 ErrMCPTimeout、服务端 handler 观察到请求取消并退出，随后无 goroutine 泄漏。
func TestMCPClientTimeoutCleanupLeavesNoGoroutines(t *testing.T) {
	leaktest.Check(t)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var once sync.Once
	closeRelease := func() { once.Do(func() { close(release) }) }
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
			return
		case <-release:
			http.Error(w, "released", http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(httpServer.Close)
	t.Cleanup(closeRelease)
	client, err := NewMCPClient(MCPConfig{
		Name:       "slow",
		URL:        httpServer.URL,
		Timeout:    200 * time.Millisecond,
		HTTPClient: newLeakSafeHTTPClient(),
	})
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
		t.Fatal("server handler never received request")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, ErrMCPTimeout) {
			t.Fatalf("Initialize error = %v, want ErrMCPTimeout", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Initialize did not return after cancel (deadlock guard)")
	}
	closeRelease()
}
