package ai

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/cassette"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

type rejectAllTransport struct {
	calls atomic.Int32
}

func (r *rejectAllTransport) RoundTrip(*http.Request) (*http.Response, error) {
	r.calls.Add(1)
	return nil, errors.New("unexpected live call")
}

type cassetteMCPRequest struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      int64            `json:"id,omitempty"`
	Method  string           `json:"method"`
	Params  jsonx.RawMessage `json:"params,omitempty"`
}

func newCassetteTestServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/v1/chat/completions":
			raw, _ := io.ReadAll(r.Body)
			var req struct {
				Stream bool `json:"stream"`
			}
			_ = jsonx.Unmarshal(raw, &req)
			if req.Stream {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"he\"}}]}\n\n")
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"llo\"}}]}\n\n")
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"model":"m","choices":[{"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"total_tokens":3}}`)
		case "/mcp":
			if r.Header.Get("Mcp-Session-Id") == "" && r.URL.Query().Get("initialized") == "" {
				w.Header().Set("Mcp-Session-Id", "sess-sentinel")
			}
			raw, _ := io.ReadAll(r.Body)
			var req cassetteMCPRequest
			if err := jsonx.Unmarshal(raw, &req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			switch req.Method {
			case "initialize":
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Mcp-Session-Id", "sess-sentinel")
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18","serverInfo":{"name":"srv","version":"1"}}}`)
			case "notifications/initialized":
				w.WriteHeader(http.StatusAccepted)
			case "tools/list":
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"echo","description":"echo tool","inputSchema":{"type":"object","properties":{}}}]}}`)
			case "tools/call":
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":3,"result":{"content":[{"type":"text","text":"tool-ok"}]}}`)
			default:
				http.Error(w, "unknown method", http.StatusBadRequest)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	return server, &hits
}

func TestOpenAIAndMCPRecordReplayNoNetwork(t *testing.T) {
	server, hits := newCassetteTestServer(t)
	dir := t.TempDir()
	const apiKey = "cassette-api-key-sentinel"
	recordMgr, err := cassette.New(cassette.Options{Dir: dir, Mode: cassette.ModeRecord})
	if err != nil {
		t.Fatalf("New record: %v", err)
	}
	provider, err := NewOpenAIProvider(OpenAIConfig{
		BaseURL:    server.URL + "/v1",
		APIKey:     apiKey,
		Model:      "m",
		HTTPClient: recordMgr.Client("openai"),
	})
	if err != nil {
		t.Fatalf("NewOpenAIProvider: %v", err)
	}
	chatResp, err := provider.Chat(t.Context(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if chatResp.Message.Content != "hello" || chatResp.Usage.TotalTokens != 3 {
		t.Fatalf("chat response = %+v", chatResp)
	}
	var streamed strings.Builder
	if err := provider.Stream(t.Context(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(d Delta) error {
		streamed.WriteString(d.Content)
		return nil
	}); err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if streamed.String() != "hello" {
		t.Fatalf("streamed = %q", streamed.String())
	}

	mcp, err := NewMCPClient(MCPConfig{
		Name:       "docs",
		URL:        server.URL + "/mcp",
		Headers:    map[string]string{"Authorization": "Bearer mcp-secret-sentinel"},
		HTTPClient: recordMgr.Client("mcp:docs"),
	})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	if _, err := mcp.Initialize(t.Context()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	tools, err := mcp.Tools(t.Context())
	if err != nil {
		t.Fatalf("Tools: %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "echo" {
		t.Fatalf("tools = %+v", tools)
	}
	output, err := mcp.CallTool(t.Context(), "echo", jsonx.RawMessage(`{"q":"hi"}`))
	if err != nil || output != "tool-ok" {
		t.Fatalf("CallTool = %q, %v", output, err)
	}
	if hits.Load() == 0 {
		t.Fatal("record phase did not hit server")
	}
	if err := recordMgr.Close(); err != nil {
		t.Fatalf("Close record: %v", err)
	}
	// 秘密值不得出现在任何磁带文件中。
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, entry := range entries {
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatalf("ReadFile %s: %v", entry.Name(), err)
		}
		for _, secret := range []string{apiKey, "mcp-secret-sentinel", "sess-sentinel"} {
			if strings.Contains(string(raw), secret) {
				t.Fatalf("cassette %s leaked secret %q", entry.Name(), secret)
			}
		}
	}

	server.Close()
	reject := &rejectAllTransport{}
	replayMgr, err := cassette.New(cassette.Options{Dir: dir, Mode: cassette.ModeReplay, Base: reject})
	if err != nil {
		t.Fatalf("New replay: %v", err)
	}
	defer func() { _ = replayMgr.Close() }()
	replayProvider, err := NewOpenAIProvider(OpenAIConfig{
		BaseURL:    server.URL + "/v1",
		APIKey:     apiKey,
		Model:      "m",
		HTTPClient: replayMgr.Client("openai"),
	})
	if err != nil {
		t.Fatalf("NewOpenAIProvider replay: %v", err)
	}
	chatResp2, err := replayProvider.Chat(t.Context(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
	if err != nil {
		t.Fatalf("replay Chat: %v", err)
	}
	if chatResp2.Message.Content != "hello" || chatResp2.Usage.TotalTokens != 3 {
		t.Fatalf("replay chat = %+v", chatResp2)
	}
	streamed.Reset()
	if err := replayProvider.Stream(t.Context(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(d Delta) error {
		streamed.WriteString(d.Content)
		return nil
	}); err != nil {
		t.Fatalf("replay Stream: %v", err)
	}
	if streamed.String() != "hello" {
		t.Fatalf("replay streamed = %q", streamed.String())
	}
	replayMCP, err := NewMCPClient(MCPConfig{
		Name:       "docs",
		URL:        server.URL + "/mcp",
		Headers:    map[string]string{"Authorization": "Bearer mcp-secret-sentinel"},
		HTTPClient: replayMgr.Client("mcp:docs"),
	})
	if err != nil {
		t.Fatalf("NewMCPClient replay: %v", err)
	}
	if _, err := replayMCP.Initialize(t.Context()); err != nil {
		t.Fatalf("replay Initialize: %v", err)
	}
	tools2, err := replayMCP.Tools(t.Context())
	if err != nil || len(tools2) != 1 || tools2[0].Name != "echo" {
		t.Fatalf("replay Tools = %+v, %v", tools2, err)
	}
	output2, err := replayMCP.CallTool(t.Context(), "echo", jsonx.RawMessage(`{"q":"hi"}`))
	if err != nil || output2 != "tool-ok" {
		t.Fatalf("replay CallTool = %q, %v", output2, err)
	}
	if reject.calls.Load() != 0 {
		t.Fatalf("replay used live transport %d times", reject.calls.Load())
	}
	if stats := replayMgr.Stats(); stats.Replayed < 6 {
		t.Fatalf("replayed = %d, want >= 6", stats.Replayed)
	}
}
