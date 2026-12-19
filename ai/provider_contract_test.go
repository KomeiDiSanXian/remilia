package ai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

type contractFixture struct {
	provider Provider
	setMode  func(int)
	raw      func() string
	hits     *atomic.Int32
	entered  chan struct{}
	apiKey   string
	close    func()
}

type providerContractCase struct {
	name                string
	newFixture          func(t *testing.T, mode *atomic.Int32) contractFixture
	multimodalSupported bool
	toolMediaSupported  bool
	wantOpenAI          bool
	wantAnthropic       bool
}

func newEchoContractFixture(_ *testing.T, _ *atomic.Int32) contractFixture {
	hits := &atomic.Int32{}
	return contractFixture{
		provider: NewEchoProvider(),
		setMode:  func(int) {},
		raw:      func() string { return "" },
		hits:     hits,
		close:    func() {},
	}
}

func newOpenAIContractFixture(t *testing.T, mode *atomic.Int32) contractFixture {
	t.Helper()
	const apiKey = "sk-contract-openai-secret"
	var (
		mu          sync.Mutex
		lastRaw     string
		entered     = make(chan struct{})
		enteredOnce sync.Once
		hits        atomic.Int32
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		lastRaw = string(raw)
		mu.Unlock()
		switch mode.Load() {
		case 0:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"model":"m","choices":[{"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`)
		case 1:
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hel\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"lo\"},\"finish_reason\":\"stop\"}],\"usage\":{\"total_tokens\":2}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case 2:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"model":"m","choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"x\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"total_tokens":4}}`)
		case 3:
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{\\\"q\\\":\"}}]}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"\\\"x\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"total_tokens\":4}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case 4:
			enteredOnce.Do(func() { close(entered) })
			<-r.Context().Done()
		case 5:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"message":"invalid key `+apiKey+` for prompt PROMPT-CONTRACT-SENTINEL","type":"invalid_request_error"}}`)
		case 6:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"model":"m","choices":[{"message":{"role":"assistant","content":"multimodal-ok"},"finish_reason":"stop"}]}`)
		}
	}))
	provider, err := NewOpenAIProvider(OpenAIConfig{
		BaseURL:         server.URL + "/v1",
		APIKey:          apiKey,
		Model:           "m",
		StreamToolCalls: true,
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewOpenAIProvider: %v", err)
	}
	return contractFixture{
		provider: provider,
		setMode:  func(v int) { mode.Store(int32(v)) },
		raw: func() string {
			mu.Lock()
			defer mu.Unlock()
			return lastRaw
		},
		hits:    &hits,
		entered: entered,
		apiKey:  apiKey,
		close:   server.Close,
	}
}

func newAnthropicContractFixture(t *testing.T, mode *atomic.Int32) contractFixture {
	t.Helper()
	const apiKey = "sk-contract-anthropic-secret"
	var (
		mu          sync.Mutex
		lastRaw     string
		entered     = make(chan struct{})
		enteredOnce sync.Once
		hits        atomic.Int32
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		lastRaw = string(raw)
		mu.Unlock()
		switch mode.Load() {
		case 0:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"msg","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"hello"}],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":1}}`)
		case 1:
			w.Header().Set("Content-Type", "text/event-stream")
			events := []string{
				"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"m\",\"usage\":{\"input_tokens\":1}}}\n\n",
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hel\"}}\n\n",
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"lo\"}}\n\n",
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n",
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			}
			for _, e := range events {
				_, _ = io.WriteString(w, e)
			}
		case 2:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"msg","type":"message","role":"assistant","model":"m","content":[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"x"}}],"stop_reason":"tool_use","usage":{"input_tokens":2,"output_tokens":1}}`)
		case 3:
			w.Header().Set("Content-Type", "text/event-stream")
			events := []string{
				"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1}}}\n\n",
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"lookup\",\"input\":{}}}\n\n",
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"q\\\":\"}}\n\n",
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"\\\"x\\\"}\"}}\n\n",
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":2}}\n\n",
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			}
			for _, e := range events {
				_, _ = io.WriteString(w, e)
			}
		case 4:
			enteredOnce.Do(func() { close(entered) })
			<-r.Context().Done()
		case 5:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid key `+apiKey+` for prompt PROMPT-CONTRACT-SENTINEL"}}`)
		case 6:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"multimodal-ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
		}
	}))
	provider, err := NewAnthropicProvider(AnthropicConfig{
		BaseURL: server.URL + "/v1",
		APIKey:  apiKey,
		Model:   "m",
		Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}
	return contractFixture{
		provider: provider,
		setMode:  func(v int) { mode.Store(int32(v)) },
		raw: func() string {
			mu.Lock()
			defer mu.Unlock()
			return lastRaw
		},
		hits:    &hits,
		entered: entered,
		apiKey:  apiKey,
		close:   server.Close,
	}
}

// TestProviderContractMatrix 是 Echo/OpenAI/Anthropic（httptest）的组件契约矩阵：
// 文本/流式/工具/工具增量/取消/错误映射/多模态支持与不支持路径都在同一套行为
// 断言下运行。
func TestProviderContractMatrix(t *testing.T) {
	cases := []providerContractCase{
		{
			name:                "echo",
			newFixture:          newEchoContractFixture,
			multimodalSupported: false,
			toolMediaSupported:  false,
		},
		{
			name:                "openai",
			newFixture:          newOpenAIContractFixture,
			multimodalSupported: true,
			toolMediaSupported:  false,
			wantOpenAI:          true,
		},
		{
			name:                "anthropic",
			newFixture:          newAnthropicContractFixture,
			multimodalSupported: true,
			toolMediaSupported:  true,
			wantAnthropic:       true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mode atomic.Int32
			fixture := tc.newFixture(t, &mode)
			t.Cleanup(fixture.close)
			provider := fixture.provider
			streamToolPrompt := "hello"
			if tc.name == "echo" {
				streamToolPrompt = `[[tool:lookup {"q":"x"}]]`
			}

			// Chat 文本。
			mode.Store(0)
			resp, err := provider.Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hello"}}})
			if err != nil {
				t.Fatalf("Chat text: %v", err)
			}
			if !strings.Contains(resp.Message.Content, "hello") {
				t.Fatalf("Chat text content = %q", resp.Message.Content)
			}

			// Stream 文本。
			mode.Store(1)
			var streamText strings.Builder
			doneCount := 0
			err = provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hello"}}}, func(d Delta) error {
				streamText.WriteString(d.Content)
				if d.Done {
					doneCount++
				}
				return nil
			})
			if err != nil {
				t.Fatalf("Stream text: %v", err)
			}
			if !strings.Contains(streamText.String(), "hello") || doneCount != 1 {
				t.Fatalf("Stream text = %q done=%d", streamText.String(), doneCount)
			}

			// Chat 工具调用。
			mode.Store(2)
			toolPrompt := "use tool"
			if tc.name == "echo" {
				toolPrompt = `[[tool:lookup {"q":"x"}]]`
			}
			resp, err = provider.Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: toolPrompt}}})
			if err != nil {
				t.Fatalf("Chat tool: %v", err)
			}
			if len(resp.Message.ToolCalls) != 1 {
				t.Fatalf("Chat tool calls = %+v", resp.Message.ToolCalls)
			}
			call := resp.Message.ToolCalls[0]
			if call.ID == "" || call.Name != "lookup" || string(call.Arguments) != `{"q":"x"}` {
				t.Fatalf("Chat tool call = %+v", call)
			}

			// Stream 工具调用 + 增量（声明的 Provider 必须完整不丢不重）。
			mode.Store(3)
			var (
				finalCalls []ToolCall
				argDeltas  strings.Builder
				toolDeltas []ToolCallDelta
			)
			err = provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: streamToolPrompt}}}, func(d Delta) error {
				if len(d.ToolCalls) > 0 {
					finalCalls = append([]ToolCall(nil), d.ToolCalls...)
				}
				for _, delta := range d.ToolCallDeltas {
					toolDeltas = append(toolDeltas, delta)
					argDeltas.WriteString(delta.Arguments)
				}
				return nil
			})
			if err != nil {
				t.Fatalf("Stream tool: %v", err)
			}
			if len(finalCalls) != 1 || finalCalls[0].ID == "" || finalCalls[0].Name != "lookup" || string(finalCalls[0].Arguments) != `{"q":"x"}` {
				t.Fatalf("Stream final tool calls = %+v", finalCalls)
			}
			caps := CapabilitiesOf(provider)
			if caps.ToolCallStreaming {
				if len(toolDeltas) < 1 || argDeltas.String() != `{"q":"x"}` {
					t.Fatalf("tool call deltas = %+v (args=%q)", toolDeltas, argDeltas.String())
				}
				sawIDorName := false
				for _, d := range toolDeltas {
					if d.ID == "toolu_1" || d.ID == "call_1" || d.Name == "lookup" {
						sawIDorName = true
					}
				}
				if !sawIDorName {
					t.Fatalf("tool deltas missing id/name start: %+v", toolDeltas)
				}
			} else if len(toolDeltas) != 0 {
				t.Fatalf("provider without tool-call streaming emitted deltas: %+v", toolDeltas)
			}

			// 取消：服务器阻塞时 cancel 必须及时返回 context.Canceled。
			if tc.name == "echo" {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				if _, err := provider.Chat(ctx, Request{Messages: []Message{{Role: RoleUser, Content: "hello"}}}); !errors.Is(err, context.Canceled) {
					t.Fatalf("echo canceled Chat error = %v", err)
				}
			} else {
				mode.Store(4)
				ctx, cancel := context.WithCancel(context.Background())
				resultCh := make(chan error, 1)
				go func() {
					resultCh <- provider.Stream(ctx, Request{Messages: []Message{{Role: RoleUser, Content: "hello"}}}, func(Delta) error { return nil })
				}()
				<-fixture.entered
				cancel()
				if err := <-resultCh; !errors.Is(err, context.Canceled) {
					t.Fatalf("canceled Stream error = %v", err)
				}
			}

			// 错误映射与脱敏（服务器 Provider）。
			if tc.name != "echo" {
				mode.Store(5)
				_, err := provider.Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "PROMPT-CONTRACT-SENTINEL"}}})
				var providerErr *ProviderError
				if !errors.As(err, &providerErr) || providerErr.Status != http.StatusUnauthorized {
					t.Fatalf("401 error = %+v (%v)", providerErr, err)
				}
				if strings.Contains(err.Error(), fixture.apiKey) || strings.Contains(err.Error(), "PROMPT-CONTRACT-SENTINEL") {
					t.Fatalf("401 error leaked key/prompt: %v", err)
				}
				if !strings.Contains(err.Error(), "[REDACTED]") {
					t.Fatalf("401 error missing redaction marker: %v", err)
				}
			}

			// 多模态输入支持/不支持路径。
			mode.Store(6)
			beforeHits := fixture.hits.Load()
			imagePart := ContentPart{Type: PartImage, URL: "https://example.com/contract.png", MIME: "image/png", MediaHash: strings.Repeat("e", 64)}
			multimodalReq := Request{Messages: []Message{{Role: RoleUser, Content: "describe image", Parts: []ContentPart{imagePart}}}}
			_, err = provider.Chat(context.Background(), multimodalReq)
			if tc.multimodalSupported {
				if err != nil {
					t.Fatalf("multimodal Chat: %v", err)
				}
				if tc.name != "echo" {
					raw := fixture.raw()
					if tc.wantOpenAI && (!strings.Contains(raw, `"type":"image_url"`) || !strings.Contains(raw, "https://example.com/contract.png")) {
						t.Fatalf("openai multimodal request encoding = %s", raw)
					}
					if tc.wantAnthropic && (!strings.Contains(raw, `"type":"image"`) || !strings.Contains(raw, `"type":"url"`) || !strings.Contains(raw, "https://example.com/contract.png")) {
						t.Fatalf("anthropic multimodal request encoding = %s", raw)
					}
				}
			} else {
				if !errors.Is(err, ErrUnsupportedCapability) {
					t.Fatalf("unsupported multimodal Chat error = %v", err)
				}
				if fixture.hits.Load() != beforeHits {
					t.Fatal("unsupported multimodal request reached server")
				}
			}

			// 多模态工具结果支持/不支持路径。
			mode.Store(6)
			beforeHits = fixture.hits.Load()
			toolMediaReq := Request{Messages: []Message{
				{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "call_1", Name: "lookup", Arguments: jsonx.RawMessage(`{"q":"x"}`)}}},
				{Role: RoleTool, ToolCallID: "call_1", Name: "lookup", Content: "result", Parts: []ContentPart{imagePart}},
			}}
			_, err = provider.Chat(context.Background(), toolMediaReq)
			if tc.toolMediaSupported {
				if err != nil {
					t.Fatalf("tool media Chat: %v", err)
				}
				if tc.wantAnthropic {
					raw := fixture.raw()
					if !strings.Contains(raw, `"type":"tool_result"`) || !strings.Contains(raw, `"type":"image"`) {
						t.Fatalf("anthropic tool result media encoding = %s", raw)
					}
				}
			} else {
				if !errors.Is(err, ErrUnsupportedCapability) {
					t.Fatalf("unsupported tool media Chat error = %v", err)
				}
				if fixture.hits.Load() != beforeHits {
					t.Fatal("unsupported tool media request reached server")
				}
			}
		})
	}
}
