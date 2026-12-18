package ai

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", raw, err)
	}
	return parsed
}

func TestOpenAIProviderStreamJSONFallback(t *testing.T) {
	var gotBody openAIRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := jsonx.Unmarshal(readBody(t, r), &gotBody); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = io.WriteString(w, `{
			"model":"fallback-model",
			"choices":[{"message":{"role":"assistant","content":"json answer","tool_calls":[{"id":"","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"x\"}"}}]},"finish_reason":"tool_calls"}],
			"usage":{"prompt_tokens":4,"completion_tokens":5,"total_tokens":9}
		}`)
	}))
	t.Cleanup(server.Close)

	provider, err := NewOpenAIProvider(OpenAIConfig{BaseURL: server.URL + "/v1", Model: "default", MaxTokens: 99})
	if err != nil {
		t.Fatalf("NewOpenAIProvider: %v", err)
	}
	var deltas []Delta
	err = provider.Stream(context.Background(), Request{
		Model:    "override-model",
		Messages: []Message{{Role: RoleUser, Content: "hi"}},
	}, func(delta Delta) error {
		deltas = append(deltas, delta)
		return nil
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if !gotBody.Stream || gotBody.Model != "override-model" || gotBody.MaxTokens != 99 {
		t.Fatalf("request body = %+v", gotBody)
	}
	if len(deltas) != 2 {
		t.Fatalf("deltas = %+v, want content + final", deltas)
	}
	if deltas[0].Content != "json answer" || deltas[0].Done {
		t.Fatalf("content delta = %+v", deltas[0])
	}
	last := deltas[1]
	if !last.Done || last.Content != "" || last.Usage == nil || last.Usage.TotalTokens != 9 {
		t.Fatalf("final delta = %+v", last)
	}
	if len(last.ToolCalls) != 1 || last.ToolCalls[0].Name != "lookup" || string(last.ToolCalls[0].Arguments) != `{"q":"x"}` || last.ToolCalls[0].ID != "call_1" {
		t.Fatalf("final tool calls = %+v", last.ToolCalls)
	}
}

func TestOpenAIProviderStreamJSONErrors(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{name: "empty choices", body: `{"choices":[]}`, want: "no choices"},
		{name: "error payload", body: `{"error":{"message":"quota exceeded"}}`, want: "quota exceeded"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(server.Close)
			provider, err := NewOpenAIProvider(OpenAIConfig{BaseURL: server.URL + "/v1", Model: "m"})
			if err != nil {
				t.Fatalf("NewOpenAIProvider: %v", err)
			}
			err = provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(Delta) error { return nil })
			var providerErr *ProviderError
			if !errors.As(err, &providerErr) || !strings.Contains(providerErr.Message, tc.want) {
				t.Fatalf("error = %v, want ProviderError containing %q", err, tc.want)
			}
		})
	}
}

func TestOpenAIProviderStreamErrorFramesAndMalformed(t *testing.T) {
	t.Run("malformed chunk after content", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, ": keepalive\n")
			_, _ = io.WriteString(w, "event: message\n")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {not-json}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		t.Cleanup(server.Close)
		provider, err := NewOpenAIProvider(OpenAIConfig{BaseURL: server.URL + "/v1", Model: "m"})
		if err != nil {
			t.Fatalf("NewOpenAIProvider: %v", err)
		}
		var got strings.Builder
		err = provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(delta Delta) error {
			got.WriteString(delta.Content)
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "decode stream chunk") {
			t.Fatalf("error = %v, want decode stream chunk", err)
		}
		if got.String() != "ok" {
			t.Fatalf("content before error = %q, want ok", got.String())
		}
	})

	t.Run("error frame", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"upstream exploded\"}}\n\n")
		}))
		t.Cleanup(server.Close)
		provider, err := NewOpenAIProvider(OpenAIConfig{BaseURL: server.URL + "/v1", Model: "m"})
		if err != nil {
			t.Fatalf("NewOpenAIProvider: %v", err)
		}
		err = provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(Delta) error { return nil })
		var providerErr *ProviderError
		if !errors.As(err, &providerErr) || providerErr.Message != "upstream exploded" {
			t.Fatalf("error = %v, want ProviderError upstream exploded", err)
		}
	})

	t.Run("stream without data", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, ": comment only\n\n")
			_, _ = io.WriteString(w, "data: \n\n")
		}))
		t.Cleanup(server.Close)
		provider, err := NewOpenAIProvider(OpenAIConfig{BaseURL: server.URL + "/v1", Model: "m"})
		if err != nil {
			t.Fatalf("NewOpenAIProvider: %v", err)
		}
		err = provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(Delta) error { return nil })
		var providerErr *ProviderError
		if !errors.As(err, &providerErr) || !strings.Contains(providerErr.Message, "without data") {
			t.Fatalf("error = %v, want stream ended without data", err)
		}
	})

	t.Run("missing done marker still finalizes", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		}))
		t.Cleanup(server.Close)
		provider, err := NewOpenAIProvider(OpenAIConfig{BaseURL: server.URL + "/v1", Model: "m"})
		if err != nil {
			t.Fatalf("NewOpenAIProvider: %v", err)
		}
		var text strings.Builder
		var final *Delta
		err = provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(delta Delta) error {
			text.WriteString(delta.Content)
			if delta.Done {
				copy := delta
				final = &copy
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		if text.String() != "partial" || final == nil {
			t.Fatalf("text=%q final=%+v", text.String(), final)
		}
	})
}

func TestOpenAIProviderStreamToolCallDeltaAssembly(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":1,\"id\":\"call_b\",\"type\":\"function\",\"function\":{\"name\":\"second\",\"arguments\":\"{\\\"y\\\":\"}}]}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"name\":\"first\",\"arguments\":\"{\\\"x\\\":1}\"}}]}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":1,\"function\":{\"arguments\":\"2}\"}}]}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":-1,\"id\":\"bad\",\"function\":{\"name\":\"bad\",\"arguments\":\"{}\"}},{\"index\":99,\"id\":\"bad2\",\"function\":{\"name\":\"bad2\",\"arguments\":\"{}\"}}]}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":2,\"function\":{\"name\":\"third\",\"arguments\":\"not-json\"}}]},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"total_tokens\":7}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(server.Close)
	provider, err := NewOpenAIProvider(OpenAIConfig{BaseURL: server.URL + "/v1", Model: "m"})
	if err != nil {
		t.Fatalf("NewOpenAIProvider: %v", err)
	}
	var final *Delta
	err = provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(delta Delta) error {
		if delta.Done {
			copy := delta
			final = &copy
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if final == nil || final.Usage == nil || final.Usage.TotalTokens != 7 {
		t.Fatalf("final = %+v", final)
	}
	if len(final.ToolCalls) != 3 {
		t.Fatalf("tool calls = %+v, want 3", final.ToolCalls)
	}
	want := []struct {
		id, name, args string
	}{
		{id: "call_1", name: "first", args: `{"x":1}`},
		{id: "call_b", name: "second", args: `{"y":2}`},
		{id: "call_3", name: "third", args: `{}`},
	}
	for i, got := range final.ToolCalls {
		if got.ID != want[i].id || got.Name != want[i].name || string(got.Arguments) != want[i].args {
			t.Fatalf("tool call[%d] = %+v, want %+v", i, got, want[i])
		}
	}
}

func TestOpenAIProviderStreamCallbackErrorStops(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"one\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"two\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(server.Close)
	provider, err := NewOpenAIProvider(OpenAIConfig{BaseURL: server.URL + "/v1", Model: "m"})
	if err != nil {
		t.Fatalf("NewOpenAIProvider: %v", err)
	}
	stop := errors.New("stop streaming")
	var calls int
	err = provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(delta Delta) error {
		calls++
		return stop
	})
	if !errors.Is(err, stop) {
		t.Fatalf("error = %v, want callback error", err)
	}
	if calls != 1 {
		t.Fatalf("callback calls = %d, want 1", calls)
	}
}

func TestOpenAIProviderResponseSizeLimits(t *testing.T) {
	t.Run("response exceeds max", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"`)
			chunk := bytes.Repeat([]byte("a"), 1<<20)
			for written := 0; written <= maxResponseBytes; written += len(chunk) {
				_, _ = w.Write(chunk)
			}
			_, _ = io.WriteString(w, `"}}]}`)
		}))
		t.Cleanup(server.Close)
		provider, err := NewOpenAIProvider(OpenAIConfig{BaseURL: server.URL + "/v1", Model: "m"})
		if err != nil {
			t.Fatalf("NewOpenAIProvider: %v", err)
		}
		_, err = provider.Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
		if err == nil || !strings.Contains(err.Error(), "exceeds size limit") {
			t.Fatalf("Chat error = %v, want size limit error", err)
		}
		err = provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(Delta) error { return nil })
		if err == nil || !strings.Contains(err.Error(), "exceeds size limit") {
			t.Fatalf("Stream error = %v, want size limit error", err)
		}
	})

	t.Run("sse large chunk under limit accepted", func(t *testing.T) {
		payload := strings.Repeat("x", 128<<10)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"`+payload+`"}}]}`+"\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		t.Cleanup(server.Close)
		provider, err := NewOpenAIProvider(OpenAIConfig{BaseURL: server.URL + "/v1", Model: "m"})
		if err != nil {
			t.Fatalf("NewOpenAIProvider: %v", err)
		}
		var text strings.Builder
		err = provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(delta Delta) error {
			text.WriteString(delta.Content)
			return nil
		})
		if err != nil {
			t.Fatalf("Stream large chunk: %v", err)
		}
		if text.String() != payload {
			t.Fatalf("streamed content len = %d, want %d", text.Len(), len(payload))
		}
	})

	t.Run("sse line over limit rejected", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: "+strings.Repeat("y", maxResponseBytes+1)+"\n\n")
		}))
		t.Cleanup(server.Close)
		provider, err := NewOpenAIProvider(OpenAIConfig{BaseURL: server.URL + "/v1", Model: "m"})
		if err != nil {
			t.Fatalf("NewOpenAIProvider: %v", err)
		}
		err = provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(Delta) error { return nil })
		if err == nil || !strings.Contains(err.Error(), "token too long") {
			t.Fatalf("Stream oversized SSE line error = %v, want scanner limit error", err)
		}
	})

	t.Run("error body is truncated", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, strings.Repeat("e", maxErrorBodyBytes*2)+"TAIL-SENTINEL", http.StatusBadGateway)
		}))
		t.Cleanup(server.Close)
		provider, err := NewOpenAIProvider(OpenAIConfig{BaseURL: server.URL + "/v1", Model: "m"})
		if err != nil {
			t.Fatalf("NewOpenAIProvider: %v", err)
		}
		_, err = provider.Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
		var providerErr *ProviderError
		if !errors.As(err, &providerErr) {
			t.Fatalf("error = %v, want ProviderError", err)
		}
		if len(providerErr.Message) > maxErrorBodyBytes {
			t.Fatalf("error message length = %d, want <= %d", len(providerErr.Message), maxErrorBodyBytes)
		}
		if strings.Contains(providerErr.Message, "TAIL-SENTINEL") {
			t.Fatalf("error message included untruncated tail: %q", providerErr.Message)
		}
	})
}

func TestOpenAIProviderCancellationAndDeadline(t *testing.T) {
	t.Run("cancel in-flight stream", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		finished := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(entered)
			<-release
			close(finished)
		}))
		t.Cleanup(server.Close)
		provider, err := NewOpenAIProvider(OpenAIConfig{BaseURL: server.URL + "/v1", Model: "m"})
		if err != nil {
			t.Fatalf("NewOpenAIProvider: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			<-entered
			cancel()
		}()
		err = provider.Stream(ctx, Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(Delta) error { return nil })
		if !errors.Is(err, context.Canceled) {
			close(release)
			<-finished
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		close(release)
		<-finished
	})

	t.Run("pre-canceled context does not call server", func(t *testing.T) {
		var hits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
		}))
		t.Cleanup(server.Close)
		provider, err := NewOpenAIProvider(OpenAIConfig{BaseURL: server.URL + "/v1", Model: "m"})
		if err != nil {
			t.Fatalf("NewOpenAIProvider: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := provider.Chat(ctx, Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}); !errors.Is(err, context.Canceled) {
			t.Fatalf("Chat error = %v, want context.Canceled", err)
		}
		deadline := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
		ctx, cancel = context.WithDeadline(context.Background(), deadline)
		defer cancel()
		err = provider.Stream(ctx, Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(Delta) error { return nil })
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Stream error = %v, want context.DeadlineExceeded", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("canceled request reached server %d times", hits.Load())
		}
	})
}

func TestOpenAIProviderModelAndTokenOverrides(t *testing.T) {
	var rawRequests []string
	var models, auths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := readBody(t, r)
		rawRequests = append(rawRequests, string(raw))
		var body openAIRequest
		if err := jsonx.Unmarshal(raw, &body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		models = append(models, body.Model)
		auths = append(auths, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	t.Cleanup(server.Close)

	provider, err := NewOpenAIProvider(OpenAIConfig{BaseURL: server.URL + "/v1", Model: "default-model", MaxTokens: 128})
	if err != nil {
		t.Fatalf("NewOpenAIProvider: %v", err)
	}
	ctx := context.Background()
	if _, err := provider.Chat(ctx, Request{Messages: []Message{{Role: RoleUser, Content: "a"}}}); err != nil {
		t.Fatalf("Chat default: %v", err)
	}
	if _, err := provider.Chat(ctx, Request{Model: "override-model", MaxTokens: 7, Messages: []Message{{Role: RoleUser, Content: "b"}}}); err != nil {
		t.Fatalf("Chat override: %v", err)
	}
	if len(models) != 2 || models[0] != "default-model" || models[1] != "override-model" {
		t.Fatalf("models = %v", models)
	}
	for i, auth := range auths {
		if auth != "" {
			t.Fatalf("request %d sent Authorization without APIKey: %q", i, auth)
		}
	}
	var first, second openAIRequest
	if err := jsonx.Unmarshal([]byte(rawRequests[0]), &first); err != nil {
		t.Fatalf("decode first: %v", err)
	}
	if err := jsonx.Unmarshal([]byte(rawRequests[1]), &second); err != nil {
		t.Fatalf("decode second: %v", err)
	}
	if first.MaxTokens != 128 || second.MaxTokens != 7 {
		t.Fatalf("max_tokens = %d/%d, want 128/7", first.MaxTokens, second.MaxTokens)
	}

	noDefault, err := NewOpenAIProvider(OpenAIConfig{BaseURL: server.URL + "/v1"})
	if err != nil {
		t.Fatalf("NewOpenAIProvider no model: %v", err)
	}
	if _, err := noDefault.Chat(ctx, Request{Messages: []Message{{Role: RoleUser, Content: "a"}}}); err == nil || !strings.Contains(err.Error(), "model is empty") {
		t.Fatalf("empty model error = %v", err)
	}

	zeroTokens, err := NewOpenAIProvider(OpenAIConfig{BaseURL: server.URL + "/v1", Model: "m", MaxTokens: 0})
	if err != nil {
		t.Fatalf("NewOpenAIProvider zero tokens: %v", err)
	}
	rawRequests = nil
	if _, err := zeroTokens.Chat(ctx, Request{Messages: []Message{{Role: RoleUser, Content: "a"}}}); err != nil {
		t.Fatalf("Chat zero tokens: %v", err)
	}
	if len(rawRequests) != 1 || strings.Contains(rawRequests[0], "max_tokens") {
		t.Fatalf("zero max_tokens request = %s, want field omitted", strings.Join(rawRequests, ""))
	}
}

func TestOpenAIProviderEndpointValidation(t *testing.T) {
	valid := []string{
		"https://api.openai.com/v1",
		"https://[2001:db8::1]/v1",
		"http://127.0.0.1:8080/v1",
		"http://localhost:8080/v1",
		"http://[::1]:8080/v1",
		"http://sub.localhost/v1",
	}
	for _, raw := range valid {
		if _, err := NewOpenAIProvider(OpenAIConfig{BaseURL: raw, Model: "m"}); err != nil {
			t.Fatalf("NewOpenAIProvider(%q): %v", raw, err)
		}
	}
	invalid := []string{
		"http://example.com/v1",
		"http://192.168.1.10/v1",
		"http://[2001:db8::1]/v1",
		"ftp://localhost/v1",
		"://bad",
		"https://",
	}
	for _, raw := range invalid {
		if _, err := NewOpenAIProvider(OpenAIConfig{BaseURL: raw, Model: "m"}); err == nil {
			t.Fatalf("NewOpenAIProvider(%q) accepted invalid endpoint", raw)
		}
	}
}

func TestOpenAIProviderRedirectPolicy(t *testing.T) {
	provider, err := NewOpenAIProvider(OpenAIConfig{BaseURL: "https://api.example.com/v1", Model: "m"})
	if err != nil {
		t.Fatalf("NewOpenAIProvider: %v", err)
	}
	client := provider.client
	if client == nil || client.CheckRedirect == nil {
		t.Fatal("default HTTP client must enforce a redirect policy")
	}
	via := []*http.Request{{URL: mustParseURL(t, "https://api.example.com/v1/chat/completions")}}

	allowed := []string{
		"https://api.example.com/v1/chat/completions",
		"https://api.example.com/other",
	}
	for _, raw := range allowed {
		req := &http.Request{URL: mustParseURL(t, raw)}
		if err := client.CheckRedirect(req, via); err != nil {
			t.Fatalf("CheckRedirect(%s) = %v, want nil", raw, err)
		}
	}
	rejected := []string{
		"http://api.example.com/v1/chat/completions", // https -> http downgrade
		"https://evil.example.com/v1/chat/completions",
		"ftp://api.example.com/v1",
	}
	for _, raw := range rejected {
		req := &http.Request{URL: mustParseURL(t, raw)}
		if err := client.CheckRedirect(req, via); err == nil {
			t.Fatalf("CheckRedirect(%s) = nil, want rejection", raw)
		}
	}

	// loopback http is allowed for local compatible endpoints.
	local, err := NewOpenAIProvider(OpenAIConfig{BaseURL: "http://127.0.0.1:8720/v1", Model: "m"})
	if err != nil {
		t.Fatalf("NewOpenAIProvider local: %v", err)
	}
	localVia := []*http.Request{{URL: mustParseURL(t, "http://127.0.0.1:8720/v1/chat/completions")}}
	if err := local.client.CheckRedirect(&http.Request{URL: mustParseURL(t, "http://127.0.0.1:8721/v1/chat/completions")}, localVia); err != nil {
		t.Fatalf("loopback redirect = %v, want allowed", err)
	}
	if err := local.client.CheckRedirect(&http.Request{URL: mustParseURL(t, "http://example.com/v1")}, localVia); err == nil {
		t.Fatal("loopback endpoint redirected to non-loopback plaintext http was allowed")
	}
}

func TestOpenAIProviderInjectedClientKeepsOwnRedirectPolicy(t *testing.T) {
	called := false
	injected := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		called = true
		return nil
	}}
	provider, err := NewOpenAIProvider(OpenAIConfig{BaseURL: "http://127.0.0.1:1/v1", Model: "m", HTTPClient: injected})
	if err != nil {
		t.Fatalf("NewOpenAIProvider: %v", err)
	}
	if provider.client != injected || provider.client.CheckRedirect == nil {
		t.Fatal("injected HTTP client was replaced or its CheckRedirect cleared")
	}
	if err := provider.client.CheckRedirect(&http.Request{}, nil); err != nil || !called {
		t.Fatalf("injected CheckRedirect = %v called=%v", err, called)
	}
}
