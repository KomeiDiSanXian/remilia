package ai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func TestEchoProviderChatAndToolDirective(t *testing.T) {
	provider := NewEchoProvider()
	resp, err := provider.Chat(context.Background(), Request{
		Messages: []Message{{Role: RoleUser, Content: "hello"}},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.Message.Content != "echo: hello" {
		t.Fatalf("content = %q", resp.Message.Content)
	}

	resp, err = provider.Chat(context.Background(), Request{
		Messages: []Message{{Role: RoleUser, Content: `[[tool:search {"q":"x"}]]`}},
	})
	if err != nil {
		t.Fatalf("Chat tool: %v", err)
	}
	if len(resp.Message.ToolCalls) != 1 {
		t.Fatalf("tool calls = %+v", resp.Message.ToolCalls)
	}
	call := resp.Message.ToolCalls[0]
	if call.Name != "search" || string(call.Arguments) != `{"q":"x"}` {
		t.Fatalf("tool call = %+v", call)
	}

	resp, err = provider.Chat(context.Background(), Request{
		Messages: []Message{
			{Role: RoleUser, Content: "hello"},
			{Role: RoleAssistant, ToolCalls: []ToolCall{call}},
			{Role: RoleTool, Name: "search", Content: "result text"},
		},
	})
	if err != nil {
		t.Fatalf("Chat tool result: %v", err)
	}
	if !strings.Contains(resp.Message.Content, "工具结果") || !strings.Contains(resp.Message.Content, "result text") {
		t.Fatalf("tool summary = %q", resp.Message.Content)
	}
}

func TestEchoProviderStream(t *testing.T) {
	provider := NewEchoProvider()
	var chunks []string
	var done bool
	err := provider.Stream(context.Background(), Request{
		Messages: []Message{{Role: RoleUser, Content: "stream me"}},
	}, func(delta Delta) error {
		if delta.Content != "" {
			chunks = append(chunks, delta.Content)
		}
		if delta.Done {
			done = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if !done {
		t.Fatal("stream did not signal Done")
	}
	if len(chunks) < 2 {
		t.Fatalf("chunks = %v", chunks)
	}
	if got := strings.Join(chunks, ""); got != "echo: stream me" {
		t.Fatalf("joined chunks = %q", got)
	}
}

func TestOpenAIProviderChat(t *testing.T) {
	var gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		var body openAIRequest
		if err := jsonx.Unmarshal(readBody(t, r), &body); err != nil {
			t.Errorf("decode request: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if body.Model != "test-model" || len(body.Messages) != 1 || body.Stream {
			t.Errorf("request = %+v", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"model":"test-model",
			"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"search","arguments":"{\"q\":\"x\"}"}}]},"finish_reason":"tool_calls"}],
			"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}
		}`)
	}))
	defer server.Close()
	provider, err := NewOpenAIProvider(OpenAIConfig{
		BaseURL: server.URL + "/v1",
		APIKey:  "secret",
		Model:   "test-model",
	})
	if err != nil {
		t.Fatalf("NewOpenAIProvider: %v", err)
	}
	resp, err := provider.Chat(context.Background(), Request{
		Messages: []Message{{Role: RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if gotAuth != "Bearer secret" {
		t.Fatalf("authorization = %q", gotAuth)
	}
	if len(resp.Message.ToolCalls) != 1 {
		t.Fatalf("tool calls = %+v", resp.Message.ToolCalls)
	}
	if resp.Message.ToolCalls[0].Name != "search" || string(resp.Message.ToolCalls[0].Arguments) != `{"q":"x"}` {
		t.Fatalf("tool call = %+v", resp.Message.ToolCalls[0])
	}
	if resp.Usage.TotalTokens != 12 || resp.FinishReason != "tool_calls" {
		t.Fatalf("response = %+v", resp)
	}
}

func TestOpenAIProviderStreamSSE(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body openAIRequest
		if err := jsonx.Unmarshal(readBody(t, r), &body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if !body.Stream {
			t.Error("expected stream=true")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hel\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"lo\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"total_tokens\":3}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer server.Close()
	provider, err := NewOpenAIProvider(OpenAIConfig{BaseURL: server.URL + "/v1", Model: "m"})
	if err != nil {
		t.Fatalf("NewOpenAIProvider: %v", err)
	}
	var text strings.Builder
	var done bool
	err = provider.Stream(context.Background(), Request{
		Messages: []Message{{Role: RoleUser, Content: "hi"}},
	}, func(delta Delta) error {
		text.WriteString(delta.Content)
		if delta.Done {
			done = true
			if delta.Usage == nil || delta.Usage.TotalTokens != 3 {
				t.Errorf("usage = %+v", delta.Usage)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if !done || text.String() != "Hello" {
		t.Fatalf("done=%v text=%q", done, text.String())
	}
}

func TestOpenAIProviderHTTPError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"message":"bad key"}}`, http.StatusUnauthorized)
	}))
	defer server.Close()
	provider, err := NewOpenAIProvider(OpenAIConfig{BaseURL: server.URL + "/v1", Model: "m"})
	if err != nil {
		t.Fatalf("NewOpenAIProvider: %v", err)
	}
	_, err = provider.Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
	var providerErr *ProviderError
	if !errors.As(err, &providerErr) {
		t.Fatalf("error = %v", err)
	}
	if providerErr.Status != http.StatusUnauthorized || !strings.Contains(providerErr.Message, "bad key") {
		t.Fatalf("provider error = %+v", providerErr)
	}
}

func TestOpenAIProviderRejectsInsecureEndpoint(t *testing.T) {
	if _, err := NewOpenAIProvider(OpenAIConfig{BaseURL: "http://example.com/v1", Model: "m"}); err == nil {
		t.Fatal("expected insecure non-loopback endpoint to be rejected")
	}
}

func readBody(t *testing.T, r *http.Request) []byte {
	t.Helper()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Errorf("read body: %v", err)
	}
	return raw
}
