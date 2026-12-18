package ai

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type fuzzRoundTripFunc func(*http.Request) (*http.Response, error)

func (f fuzzRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func fuzzHTTPResponse(status int, contentType string, body []byte) *http.Response {
	header := make(http.Header)
	if contentType != "" {
		header.Set("Content-Type", contentType)
	}
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Header:     header,
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
}

func newFuzzOpenAIProvider(t *testing.T, body []byte, contentType string) *OpenAIProvider {
	t.Helper()
	provider, err := NewOpenAIProvider(OpenAIConfig{
		BaseURL: "http://127.0.0.1:1/v1",
		Model:   "fuzz-model",
		HTTPClient: &http.Client{Transport: fuzzRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if err := r.Context().Err(); err != nil {
				return nil, err
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 1<<20))
			return fuzzHTTPResponse(http.StatusOK, contentType, body), nil
		})},
	})
	if err != nil {
		t.Fatalf("NewOpenAIProvider: %v", err)
	}
	return provider
}

func FuzzOpenAIJSONResponses(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte(`{"model":"m1","choices":[{"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`),
		[]byte(`{"model":"m1","choices":[{"message":{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"search","arguments":"{\"q\":\"x\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"total_tokens":3}}`),
		[]byte(`{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"","function":{"name":"f","arguments":"not json"}}]}}]}`),
		[]byte(`{"choices":[]}`),
		[]byte(`{"error":{"message":"bad request","type":"invalid_request_error"}}`),
		[]byte(`{"choices":[{"message":{"role":"","content":"\u0000\u202e"}}]}`),
		[]byte(`{"choices":null}`),
		[]byte(`null`),
		[]byte(`[]`),
		[]byte(`{`),
		[]byte(``),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 128<<10 {
			return
		}
		provider := newFuzzOpenAIProvider(t, data, "application/json")
		ctx := context.Background()
		resp, chatErr := provider.Chat(ctx, Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
		var (
			streamContent strings.Builder
			streamCalls   []ToolCall
			streamCount   int
			done          bool
		)
		streamErr := provider.Stream(ctx, Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(d Delta) error {
			streamCount++
			streamContent.WriteString(d.Content)
			if len(d.ToolCalls) > 0 {
				streamCalls = append(streamCalls, d.ToolCalls...)
			}
			if d.Done {
				done = true
			}
			return nil
		})
		if (chatErr == nil) != (streamErr == nil) {
			t.Fatalf("Chat/Stream JSON decode disagreement: chat=%v stream=%v body=%s", chatErr, streamErr, data)
		}
		if chatErr != nil {
			return
		}
		if streamCount == 0 || !done {
			t.Fatalf("JSON stream did not emit a final Done delta: count=%d done=%v", streamCount, done)
		}
		if streamContent.String() != resp.Message.Content {
			t.Fatalf("stream content %q != chat content %q", streamContent.String(), resp.Message.Content)
		}
		if len(streamCalls) != len(resp.Message.ToolCalls) {
			t.Fatalf("stream tool calls %d != chat tool calls %d", len(streamCalls), len(resp.Message.ToolCalls))
		}
		for i := range streamCalls {
			if streamCalls[i].Name != resp.Message.ToolCalls[i].Name || streamCalls[i].ID != resp.Message.ToolCalls[i].ID {
				t.Fatalf("tool call[%d] mismatch: stream=%+v chat=%+v", i, streamCalls[i], resp.Message.ToolCalls[i])
			}
			if !streamCalls[i].Arguments.IsValid() {
				t.Fatalf("tool call[%d] arguments invalid: %q", i, streamCalls[i].Arguments)
			}
		}
	})
}

func FuzzOpenAISSEStreams(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hello \"},\"finish_reason\":null}]}\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"world\"},\"finish_reason\":\"stop\"}],\"usage\":{\"total_tokens\":2}}\n\ndata: [DONE]\n\n"),
		[]byte("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"function\":{\"name\":\"search\",\"arguments\":\"{\\\"q\\\":\"}}]}}]}\n\ndata: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"\",\"function\":{\"name\":\"\",\"arguments\":\"x\\\"}\"}}]}}]}\n\ndata: [DONE]"),
		[]byte("data: {\"error\":{\"message\":\"boom\"}}\n\n"),
		[]byte(": comment\nevent: message\nid: 1\ndata: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"),
		[]byte("data: not-json\n\n"),
		[]byte("data: [DONE]\n\n"),
		[]byte("event: ping\n\n"),
		[]byte("not sse at all"),
		[]byte(""),
		[]byte("data: {\"choices\":[{\"delta\":{\"content\":\"\u0000\u202e\"}}]}\n\ndata: [DONE]"),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 128<<10 {
			return
		}
		provider := newFuzzOpenAIProvider(t, data, "text/event-stream")
		run := func() (string, []ToolCall, bool, error) {
			var content strings.Builder
			var calls []ToolCall
			done := false
			err := provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(d Delta) error {
				content.WriteString(d.Content)
				if len(d.ToolCalls) > 0 {
					calls = append(calls, d.ToolCalls...)
				}
				if d.Done {
					done = true
				}
				return nil
			})
			return content.String(), calls, done, err
		}
		content1, calls1, done1, err1 := run()
		content2, calls2, done2, err2 := run()
		if (err1 == nil) != (err2 == nil) || content1 != content2 || done1 != done2 || len(calls1) != len(calls2) {
			t.Fatalf("SSE Stream not deterministic: (%q,%d,%v,%v) vs (%q,%d,%v,%v)", content1, len(calls1), done1, err1, content2, len(calls2), done2, err2)
		}
		for i := range calls1 {
			if calls1[i].Name != calls2[i].Name || calls1[i].ID != calls2[i].ID || string(calls1[i].Arguments) != string(calls2[i].Arguments) {
				t.Fatalf("SSE tool calls not deterministic at %d: %+v vs %+v", i, calls1[i], calls2[i])
			}
			if !calls1[i].Arguments.IsValid() {
				t.Fatalf("SSE tool call[%d] arguments invalid: %q", i, calls1[i].Arguments)
			}
		}
		if err1 == nil && !done1 {
			t.Fatalf("SSE Stream returned nil error without Done delta: %q", data)
		}
	})
}

func TestOpenAIProviderHonorsCanceledContext(t *testing.T) {
	provider := newFuzzOpenAIProvider(t, []byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`), "application/json")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := provider.Chat(ctx, Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Chat canceled error = %v, want context.Canceled", err)
	}
	if err := provider.Stream(ctx, Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(Delta) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stream canceled error = %v, want context.Canceled", err)
	}
}
