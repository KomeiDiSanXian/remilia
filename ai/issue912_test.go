package ai

// 回归 #912：Provider/Embedding/MCP 端点 URL 校验、IPv6 回环媒体 URL、
// SSE BOM/CR 行结束、OpenAI streaming usage 语义与累计流限制。

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func decodeAllSSE912(t *testing.T, data []byte, chunkSize int) ([]sseFrame, error) {
	t.Helper()
	decoder := newSSEDecoder(&chunkReader{data: data, size: chunkSize})
	var frames []sseFrame
	for {
		frame, err := decoder.Next(context.Background())
		if errors.Is(err, io.EOF) {
			return frames, nil
		}
		if err != nil {
			return frames, err
		}
		frames = append(frames, frame)
	}
}

func openAIStreamProvider912(t *testing.T, transport http.RoundTripper) *OpenAIProvider {
	t.Helper()
	provider, err := NewOpenAIProvider(OpenAIConfig{
		BaseURL:    "http://127.0.0.1:1/v1",
		Model:      "m",
		HTTPClient: &http.Client{Transport: transport},
	})
	if err != nil {
		t.Fatalf("NewOpenAIProvider: %v", err)
	}
	return provider
}

func anthropicStreamProvider912(t *testing.T, transport http.RoundTripper) *AnthropicProvider {
	t.Helper()
	provider, err := NewAnthropicProvider(AnthropicConfig{
		BaseURL:    "http://127.0.0.1:1/v1",
		Model:      "m",
		HTTPClient: &http.Client{Transport: transport},
	})
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}
	return provider
}

func staticSSETransport912(body []byte, chunkSize int) http.RoundTripper {
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			return nil, err
		}
		header := make(http.Header)
		header.Set("Content-Type", "text/event-stream")
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     header,
			Body:       io.NopCloser(&chunkReader{data: body, size: chunkSize}),
		}, nil
	})
}

func TestEndpointBaseURLValidationMatrix912(t *testing.T) {
	constructors := []struct {
		name  string
		build func(string) error
	}{
		{
			name: "openai",
			build: func(base string) error {
				_, err := NewOpenAIProvider(OpenAIConfig{BaseURL: base, Model: "m"})
				return err
			},
		},
		{
			name: "anthropic",
			build: func(base string) error {
				_, err := NewAnthropicProvider(AnthropicConfig{BaseURL: base, Model: "m"})
				return err
			},
		},
		{
			name: "embedding",
			build: func(base string) error {
				_, err := NewOpenAIEmbeddingProvider(OpenAIEmbeddingConfig{BaseURL: base, Model: "m"})
				return err
			},
		},
	}
	valid := []string{
		"",
		"https://api.example.com/v1",
		"https://api.example.com/v1/",
		"https://[2001:db8::1]/v1",
		"http://127.0.0.1:8080/v1",
		"http://localhost:8080/v1",
		"http://[::1]:8080/v1",
		"http://[::1%25lo0]:8080/v1",
		"http://sub.localhost/v1",
		"HTTP://[::1]:8080/v1",
	}
	for _, ctor := range constructors {
		for _, base := range valid {
			if err := ctor.build(base); err != nil {
				t.Fatalf("%s accepted valid base %q: %v", ctor.name, base, err)
			}
		}
	}
	invalid := []struct {
		name    string
		base    string
		secrets []string
	}{
		{name: "query", base: "https://api.example.com/v1?tenant=abc", secrets: []string{"tenant=abc", "abc"}},
		{name: "empty query", base: "https://api.example.com/v1?"},
		{name: "fragment", base: "https://api.example.com/v1#fragmentsentinel912", secrets: []string{"fragmentsentinel912"}},
		{name: "empty fragment", base: "https://api.example.com/v1#"},
		{name: "credentials", base: "https://user:passsentinel912@api.example.com/v1", secrets: []string{"user", "passsentinel912"}},
		{name: "username only", base: "https://usersentinel912@api.example.com/v1", secrets: []string{"usersentinel912"}},
		{name: "remote http", base: "http://api.example.com/v1"},
		{name: "remote http with secret query", base: "http://api.example.com/v1?token=querysentinel912", secrets: []string{"querysentinel912"}},
		{name: "remote ipv6 http", base: "http://[2001:db8::1]/v1"},
		{name: "invalid scheme", base: "ftp://127.0.0.1/v1"},
		{name: "missing host", base: "https://"},
		{name: "malformed", base: "://bad"},
	}
	for _, ctor := range constructors {
		for _, tc := range invalid {
			err := ctor.build(tc.base)
			if err == nil {
				t.Fatalf("%s accepted invalid base %q", ctor.name, tc.base)
			}
			for _, secret := range tc.secrets {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("%s error for %q leaked %q: %v", ctor.name, tc.base, secret, err)
				}
			}
		}
	}
}

func TestMCPEndpointURLValidationAndTokenRedaction912(t *testing.T) {
	valid := []MCPConfig{
		{Name: "srv", URL: "https://example.com/mcp?token=query-secret-912"},
		{Name: "srv", Transport: "sse", URL: "https://example.com/mcp?access_token=query-secret-912"},
		{Name: "srv", URL: "http://[::1]:8080/mcp"},
		{Name: "srv", URL: "http://localhost/mcp"},
		{Name: "srv", URL: "https://[2001:db8::1]/mcp"},
		{Name: "srv", URL: "http://example.com/mcp", AllowInsecureHTTP: true},
	}
	for _, cfg := range valid {
		client, err := NewMCPClient(cfg)
		if err != nil {
			t.Fatalf("NewMCPClient(%+v): %v", cfg, err)
		}
		if err := client.Close(); err != nil {
			t.Fatalf("Close(%+v): %v", cfg, err)
		}
		if err := ValidateMCPConfig(cfg); err != nil {
			t.Fatalf("ValidateMCPConfig(%+v): %v", cfg, err)
		}
	}

	redactor := newMCPRedactor(MCPConfig{
		Name: "srv",
		URL:  "https://example.com/mcp?access_token=query-secret-912",
	})
	redacted := redactor.redact("upstream failed token query-secret-912")
	if strings.Contains(redacted, "query-secret-912") || !strings.Contains(redacted, "[REDACTED]") {
		t.Fatalf("redacted text = %q, want query token hidden", redacted)
	}

	invalid := []struct {
		name    string
		cfg     MCPConfig
		secrets []string
	}{
		{name: "credentials", cfg: MCPConfig{Name: "srv", URL: "https://user:passsentinel912@example.com/mcp"}, secrets: []string{"user", "passsentinel912"}},
		{name: "username only", cfg: MCPConfig{Name: "srv", URL: "https://usersentinel912@example.com/mcp"}, secrets: []string{"usersentinel912"}},
		{name: "fragment", cfg: MCPConfig{Name: "srv", URL: "https://example.com/mcp#fragmentsentinel912"}, secrets: []string{"fragmentsentinel912"}},
		{name: "remote http", cfg: MCPConfig{Name: "srv", URL: "http://example.com/mcp"}},
		{name: "remote http query secret", cfg: MCPConfig{Name: "srv", URL: "http://example.com/mcp?token=querysentinel912"}, secrets: []string{"querysentinel912"}},
		{name: "remote ipv6 http", cfg: MCPConfig{Name: "srv", URL: "http://[2001:db8::1]/mcp"}},
		{name: "invalid scheme", cfg: MCPConfig{Name: "srv", URL: "ftp://example.com/mcp"}},
		{name: "missing host", cfg: MCPConfig{Name: "srv", URL: "https://"}},
		{name: "malformed", cfg: MCPConfig{Name: "srv", URL: "://bad"}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewMCPClient(tc.cfg); err == nil {
				t.Fatalf("NewMCPClient accepted invalid config %+v", tc.cfg)
			} else {
				for _, secret := range tc.secrets {
					if strings.Contains(err.Error(), secret) {
						t.Fatalf("NewMCPClient error leaked %q: %v", secret, err)
					}
				}
				if tc.name == "remote http" && !strings.Contains(err.Error(), "loopback") {
					t.Fatalf("remote http error = %v, want loopback guidance", err)
				}
			}
			if err := ValidateMCPConfig(tc.cfg); err == nil {
				t.Fatalf("ValidateMCPConfig accepted invalid config %+v", tc.cfg)
			} else {
				for _, secret := range tc.secrets {
					if strings.Contains(err.Error(), secret) {
						t.Fatalf("ValidateMCPConfig error leaked %q: %v", secret, err)
					}
				}
			}
		})
	}
}

func TestMediaURLValidationIPv6Loopback912(t *testing.T) {
	validate := func(raw string) error {
		part := ContentPart{
			Type:      PartImage,
			URL:       raw,
			MIME:      "image/png",
			MediaHash: strings.Repeat("a", 64),
		}
		return ValidateRequestContent(Request{Messages: []Message{{
			Role:    RoleUser,
			Content: "describe",
			Parts:   []ContentPart{part},
		}}}, DefaultContentLimits())
	}
	valid := []string{
		"http://[::1]:8080/a.png",
		"http://[::1]/a.png",
		"http://[::1%25lo0]:8080/a.png",
		"HTTP://[::1]:8080/a.png",
		"http://127.0.0.1:8080/a.png",
		"http://localhost/a.png",
		"http://sub.localhost/a.png",
		"https://[::1]:8080/a.png",
		"https://example.com/a.png",
	}
	for _, raw := range valid {
		if err := validate(raw); err != nil {
			t.Fatalf("media URL %q rejected: %v", raw, err)
		}
	}
	invalid := []string{
		"http://[2001:db8::1]/a.png",
		"http://[::ffff:2001:db8::1]/a.png",
		"http://192.168.1.10/a.png",
		"http://example.com/a.png",
		"https://",
		"http://[::1",
		"http://::1/a.png",
		"ftp://[::1]/a.png",
		"javascript:alert(1)",
	}
	for _, raw := range invalid {
		if err := validate(raw); !errors.Is(err, ErrInvalidContent) {
			t.Fatalf("media URL %q error = %v, want ErrInvalidContent", raw, err)
		}
	}
	dataPart := ContentPart{Type: PartImage, URL: "data:image/png;base64,AAAA", MIME: "image/png"}
	if err := ValidateRequestContent(Request{Messages: []Message{{
		Role:    RoleUser,
		Content: "x",
		Parts:   []ContentPart{dataPart},
	}}}, DefaultContentLimits()); !errors.Is(err, ErrRawMediaNotAllowed) {
		t.Fatalf("data URL error = %v, want ErrRawMediaNotAllowed", err)
	}
}

func TestSSEDecoderBOMAndLineEndings912(t *testing.T) {
	lines := []string{
		": comment",
		"event: alpha",
		"id: 7",
		"data: line1",
		"data: line2",
		"",
		"event: beta",
		"data: tail",
	}
	want := []sseFrame{
		{Event: "alpha", Data: "line1\nline2", ID: "7"},
		{Event: "beta", Data: "tail", ID: "7"},
	}
	terms := []struct {
		name string
		sep  string
	}{
		{name: "LF", sep: "\n"},
		{name: "CRLF", sep: "\r\n"},
		{name: "CR", sep: "\r"},
	}
	for _, term := range terms {
		for _, bom := range []bool{false, true} {
			name := term.name
			if bom {
				name += "+BOM"
			}
			t.Run(name, func(t *testing.T) {
				body := strings.Join(lines, term.sep)
				if bom {
					body = "\xef\xbb\xbf" + body
				}
				for _, size := range []int{len(body), 1, 2, 3, 7} {
					frames, err := decodeAllSSE912(t, []byte(body), size)
					if err != nil {
						t.Fatalf("chunk %d: %v", size, err)
					}
					if len(frames) != len(want) {
						t.Fatalf("chunk %d frames = %+v, want %+v", size, frames, want)
					}
					for i := range want {
						if frames[i] != want[i] {
							t.Fatalf("chunk %d frame[%d] = %+v, want %+v", size, i, frames[i], want[i])
						}
					}
				}
			})
		}
	}

	for _, body := range [][]byte{nil, []byte("\xef\xbb\xbf")} {
		frames, err := decodeAllSSE912(t, body, 1)
		if err != nil || len(frames) != 0 {
			t.Fatalf("BOM/empty body %q = (%+v, %v), want no frames and nil error", body, frames, err)
		}
	}
	frames, err := decodeAllSSE912(t, []byte("\xef\xbb\xbfdata: tail"), 1)
	if err != nil || len(frames) != 1 || frames[0].Data != "tail" {
		t.Fatalf("BOM EOF frame = (%+v, %v), want tail", frames, err)
	}
}

func TestSSEDecoderCumulativeLimitsAndRecovery912(t *testing.T) {
	decoder := newSSEDecoder(strings.NewReader("data: a\n\ndata: b\n\n"))
	decoder.maxLine = 64
	decoder.maxTotal = 10
	frame, err := decoder.Next(context.Background())
	if err != nil || frame.Data != "a" {
		t.Fatalf("first frame = (%+v, %v), want a", frame, err)
	}
	if _, err := decoder.Next(context.Background()); !errors.Is(err, ErrStreamProtocol) || !errors.Is(err, errSSEStreamTooLarge) {
		t.Fatalf("total byte limit error = %v, want typed stream protocol limit", err)
	}

	decoder = newSSEDecoder(strings.NewReader("data: 1\n\ndata: 2\n\ndata: 3\n\n"))
	decoder.maxEvents = 2
	for i := range 2 {
		if _, err := decoder.Next(context.Background()); err != nil {
			t.Fatalf("event %d: %v", i, err)
		}
	}
	if _, err := decoder.Next(context.Background()); !errors.Is(err, ErrStreamProtocol) || !errors.Is(err, errSSETooManyEvents) {
		t.Fatalf("event limit error = %v, want typed event limit", err)
	}

	decoder = newSSEDecoder(strings.NewReader("data: " + strings.Repeat("x", 32) + "\n\n"))
	decoder.maxLine = 16
	if _, err := decoder.Next(context.Background()); !errors.Is(err, errSSELineTooLong) ||
		!errors.Is(err, ErrStreamProtocol) || !strings.Contains(err.Error(), "token too long") {
		t.Fatalf("line limit error = %v, want typed token too long error", err)
	}

	// 失败后重新创建解析器状态可正常解析新流。
	fresh := newSSEDecoder(strings.NewReader("data: ok\n\n"))
	if frame, err := fresh.Next(context.Background()); err != nil || frame.Data != "ok" {
		t.Fatalf("fresh decoder = (%+v, %v), want ok", frame, err)
	}
}

func TestProvidersStreamBOMAndLineEndings912(t *testing.T) {
	terms := []struct {
		name string
		sep  string
	}{
		{name: "LF", sep: "\n"},
		{name: "CRLF", sep: "\r\n"},
		{name: "CR", sep: "\r"},
	}
	for _, term := range terms {
		t.Run(term.name, func(t *testing.T) {
			openAILines := []string{
				`data: {"choices":[{"delta":{"content":"ok"}}]}`,
				"",
				"data: [DONE]",
				"",
			}
			openAIBody := []byte("\xef\xbb\xbf" + strings.Join(openAILines, term.sep))
			for _, size := range []int{len(openAIBody), 1, 5} {
				provider := openAIStreamProvider912(t, staticSSETransport912(openAIBody, size))
				var content strings.Builder
				var final *Delta
				var doneCount int
				err := provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(d Delta) error {
					content.WriteString(d.Content)
					if d.Done {
						doneCount++
						copied := d
						final = &copied
					}
					return nil
				})
				if err != nil {
					t.Fatalf("OpenAI chunk %d: %v", size, err)
				}
				if content.String() != "ok" || doneCount != 1 || final == nil || final.Usage != nil {
					t.Fatalf("OpenAI chunk %d content=%q done=%d final=%+v", size, content.String(), doneCount, final)
				}
			}

			anthropicLines := []string{
				"event: message_start",
				`data: {"type":"message_start","message":{"model":"m"}}`,
				"",
				"event: content_block_start",
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
				"",
				"event: content_block_delta",
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`,
				"",
				"event: message_stop",
				`data: {"type":"message_stop"}`,
			}
			anthropicBody := []byte("\xef\xbb\xbf" + strings.Join(anthropicLines, term.sep))
			for _, size := range []int{len(anthropicBody), 1, 5} {
				provider := anthropicStreamProvider912(t, staticSSETransport912(anthropicBody, size))
				var content strings.Builder
				var final *Delta
				var doneCount int
				err := provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(d Delta) error {
					content.WriteString(d.Content)
					if d.Done {
						doneCount++
						copied := d
						final = &copied
					}
					return nil
				})
				if err != nil {
					t.Fatalf("Anthropic chunk %d: %v", size, err)
				}
				if content.String() != "hi" || doneCount != 1 || final == nil || final.Usage != nil {
					t.Fatalf("Anthropic chunk %d content=%q done=%d final=%+v", size, content.String(), doneCount, final)
				}
			}
		})
	}
}

func TestOpenAIStreamUsageOptionsAndDeltaSemantics912(t *testing.T) {
	t.Run("stream requests include_usage and no synthetic zero usage", func(t *testing.T) {
		var mu sync.Mutex
		var rawRequest string
		var request openAIRequest
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw := readBody(t, r)
			var decoded openAIRequest
			if err := jsonx.Unmarshal(raw, &decoded); err != nil {
				t.Errorf("decode request: %v", err)
			}
			mu.Lock()
			rawRequest = string(raw)
			request = decoded
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		t.Cleanup(server.Close)
		provider, err := NewOpenAIProvider(OpenAIConfig{BaseURL: server.URL + "/v1", Model: "m"})
		if err != nil {
			t.Fatalf("NewOpenAIProvider: %v", err)
		}
		var content strings.Builder
		var finals []Delta
		err = provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(d Delta) error {
			content.WriteString(d.Content)
			if d.Usage != nil && !d.Done {
				t.Errorf("non-final delta carried usage: %+v", d)
			}
			if d.Done {
				finals = append(finals, d)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		mu.Lock()
		capturedRaw, captured := rawRequest, request
		mu.Unlock()
		if !captured.Stream || captured.StreamOptions == nil || !captured.StreamOptions.IncludeUsage || !strings.Contains(capturedRaw, `"include_usage":true`) {
			t.Fatalf("stream request missing include_usage: raw=%s decoded=%+v", capturedRaw, captured)
		}
		if content.String() != "a" || len(finals) != 1 || !finals[0].Done || finals[0].Usage != nil {
			t.Fatalf("content=%q finals=%+v, want done once with nil usage", content.String(), finals)
		}
	})

	t.Run("non-stream request omits stream_options", func(t *testing.T) {
		var mu sync.Mutex
		var rawRequest string
		var request openAIRequest
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw := readBody(t, r)
			var decoded openAIRequest
			if err := jsonx.Unmarshal(raw, &decoded); err != nil {
				t.Errorf("decode request: %v", err)
			}
			mu.Lock()
			rawRequest = string(raw)
			request = decoded
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"chat"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`)
		}))
		t.Cleanup(server.Close)
		provider, err := NewOpenAIProvider(OpenAIConfig{BaseURL: server.URL + "/v1", Model: "m"})
		if err != nil {
			t.Fatalf("NewOpenAIProvider: %v", err)
		}
		resp, err := provider.Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
		if err != nil {
			t.Fatalf("Chat: %v", err)
		}
		mu.Lock()
		capturedRaw, captured := rawRequest, request
		mu.Unlock()
		if captured.Stream || captured.StreamOptions != nil || strings.Contains(capturedRaw, "stream_options") {
			t.Fatalf("non-stream request contains stream_options: raw=%s decoded=%+v", capturedRaw, captured)
		}
		if resp.Message.Content != "chat" || resp.Usage.TotalTokens != 3 {
			t.Fatalf("chat response = %+v", resp)
		}
	})

	t.Run("partial usage chunks merged into final delta", func(t *testing.T) {
		body := strings.Join([]string{
			"data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}",
			"",
			"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":5}}",
			"",
			"data: {\"choices\":[{\"delta\":{\"content\":\"b\"}}]}",
			"",
			"data: {\"choices\":[],\"usage\":{\"completion_tokens\":6,\"total_tokens\":11}}",
			"",
			"data: [DONE]",
			"",
		}, "\n")
		provider := openAIStreamProvider912(t, staticSSETransport912([]byte(body), 3))
		var content strings.Builder
		var final *Delta
		var doneCount int
		err := provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(d Delta) error {
			content.WriteString(d.Content)
			if d.Done {
				doneCount++
				copied := d
				final = &copied
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		if content.String() != "ab" || doneCount != 1 || final == nil || final.Usage == nil ||
			final.Usage.PromptTokens != 5 || final.Usage.CompletionTokens != 6 || final.Usage.TotalTokens != 11 {
			t.Fatalf("content=%q final=%+v", content.String(), final)
		}
	})

	t.Run("json fallback usage presence", func(t *testing.T) {
		cases := []struct {
			name string
			body string
			want *Usage
		}{
			{
				name: "absent",
				body: `{"choices":[{"message":{"role":"assistant","content":"fb"},"finish_reason":"stop"}]}`,
				want: nil,
			},
			{
				name: "present",
				body: `{"choices":[{"message":{"role":"assistant","content":"fb"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`,
				want: &Usage{PromptTokens: 1, CompletionTokens: 2, TotalTokens: 3},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if _, err := io.Copy(io.Discard, r.Body); err != nil {
						return nil, err
					}
					header := make(http.Header)
					header.Set("Content-Type", "application/json")
					return &http.Response{
						StatusCode: http.StatusOK,
						Status:     "200 OK",
						Header:     header,
						Body:       io.NopCloser(strings.NewReader(tc.body)),
					}, nil
				})
				provider := openAIStreamProvider912(t, transport)
				var final *Delta
				err := provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(d Delta) error {
					if d.Done {
						copied := d
						final = &copied
					}
					return nil
				})
				if err != nil {
					t.Fatalf("Stream: %v", err)
				}
				if final == nil || !final.Done {
					t.Fatalf("final = %+v", final)
				}
				if tc.want == nil {
					if final.Usage != nil {
						t.Fatalf("final usage = %+v, want nil", final.Usage)
					}
					return
				}
				if final.Usage == nil || *final.Usage != *tc.want {
					t.Fatalf("final usage = %+v, want %+v", final.Usage, *tc.want)
				}
			})
		}
	})
}

func TestAnthropicStreamUsageNullableAndAccumulated912(t *testing.T) {
	t.Run("absent usage final delta is nil", func(t *testing.T) {
		body := strings.Join([]string{
			"event: message_start",
			`data: {"type":"message_start","message":{"model":"m"}}`,
			"",
			"event: content_block_start",
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			"",
			"event: content_block_delta",
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`,
			"",
			"event: message_stop",
			`data: {"type":"message_stop"}`,
			"",
		}, "\n")
		provider := anthropicStreamProvider912(t, staticSSETransport912([]byte(body), 2))
		var content strings.Builder
		var finals []Delta
		err := provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(d Delta) error {
			content.WriteString(d.Content)
			if d.Done {
				finals = append(finals, d)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		if content.String() != "hi" || len(finals) != 1 || finals[0].Usage != nil {
			t.Fatalf("content=%q finals=%+v, want nil usage", content.String(), finals)
		}
	})

	t.Run("partial usage across events accumulated", func(t *testing.T) {
		body := strings.Join([]string{
			"event: message_start",
			`data: {"type":"message_start","message":{"usage":{"input_tokens":7}}}`,
			"",
			"event: content_block_start",
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			"",
			"event: content_block_delta",
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`,
			"",
			"event: message_delta",
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}`,
			"",
			"event: message_stop",
			`data: {"type":"message_stop"}`,
			"",
		}, "\n")
		provider := anthropicStreamProvider912(t, staticSSETransport912([]byte(body), 4))
		var final *Delta
		err := provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(d Delta) error {
			if d.Done {
				copied := d
				final = &copied
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		if final == nil || final.Usage == nil || final.Usage.PromptTokens != 7 || final.Usage.CompletionTokens != 3 || final.Usage.TotalTokens != 10 {
			t.Fatalf("final = %+v", final)
		}
	})

	t.Run("json fallback absent usage is nil", func(t *testing.T) {
		transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				return nil, err
			}
			header := make(http.Header)
			header.Set("Content-Type", "application/json")
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     header,
				Body:       io.NopCloser(strings.NewReader(`{"type":"message","role":"assistant","content":[{"type":"text","text":"json"}]}`)),
			}, nil
		})
		provider := anthropicStreamProvider912(t, transport)
		var final *Delta
		err := provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(d Delta) error {
			if d.Done {
				copied := d
				final = &copied
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		if final == nil || final.Usage != nil {
			t.Fatalf("final = %+v, want nil usage", final)
		}
	})
}

func TestOpenAIStreamRejectsOversizedToolArgumentsAndRecovers912(t *testing.T) {
	chunk := strings.Repeat("x", 64<<10)
	fragment := "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"" + chunk + "\"}}]}}]}\n\n"
	count := maxStreamBufferedBytes/len(chunk) + 2
	var oversized strings.Builder
	oversized.WriteString("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function\":{\"name\":\"tool\",\"arguments\":\"\"}}]}}]}\n\n")
	for range count {
		oversized.WriteString(fragment)
	}
	oversized.WriteString("data: [DONE]\n\n")
	oversizedBody := oversized.String()
	validBody := "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n"

	var calls atomic.Int32
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			return nil, err
		}
		header := make(http.Header)
		header.Set("Content-Type", "text/event-stream")
		body := validBody
		if calls.Add(1) == 1 {
			body = oversizedBody
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     header,
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})
	provider := openAIStreamProvider912(t, transport)
	var doneCount int
	err := provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(d Delta) error {
		if d.Done {
			doneCount++
		}
		return nil
	})
	if !errors.Is(err, ErrStreamProtocol) || !strings.Contains(err.Error(), "arguments") || doneCount != 0 {
		t.Fatalf("oversized args err=%v done=%d, want typed ErrStreamProtocol", err, doneCount)
	}

	// 限制错误后下一次 Stream 使用全新状态正常完成。
	var recovered strings.Builder
	var final *Delta
	err = provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(d Delta) error {
		recovered.WriteString(d.Content)
		if d.Done {
			copied := d
			final = &copied
		}
		return nil
	})
	if err != nil {
		t.Fatalf("recovery Stream: %v", err)
	}
	if recovered.String() != "ok" || final == nil || !final.Done || final.Usage != nil {
		t.Fatalf("recovery content=%q final=%+v", recovered.String(), final)
	}
}

func TestAnthropicStreamRejectsUnboundedBlockStateAndRecovers912(t *testing.T) {
	runInvalid := func(t *testing.T, body string, wantSubstring string) error {
		t.Helper()
		provider := anthropicStreamProvider912(t, staticSSETransport912([]byte(body), 4))
		var doneCount int
		err := provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(d Delta) error {
			if d.Done {
				doneCount++
			}
			return nil
		})
		if !errors.Is(err, ErrStreamProtocol) || doneCount != 0 {
			t.Fatalf("err=%v done=%d, want typed ErrStreamProtocol and no final", err, doneCount)
		}
		if wantSubstring != "" && !strings.Contains(err.Error(), wantSubstring) {
			t.Fatalf("err=%v, want substring %q", err, wantSubstring)
		}
		return err
	}

	t.Run("negative block index rejected", func(t *testing.T) {
		body := "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":-1,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"
		runInvalid(t, body, "index")
	})

	t.Run("huge block index rejected", func(t *testing.T) {
		body := "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1073741824,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"
		runInvalid(t, body, "index")
	})

	t.Run("out of range delta index rejected", func(t *testing.T) {
		body := "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1024,\"delta\":{\"type\":\"text_delta\",\"text\":\"x\"}}\n\n"
		runInvalid(t, body, "index")
	})

	t.Run("block map bounded by index limit", func(t *testing.T) {
		var body strings.Builder
		for index := 0; index <= maxAnthropicBlockIndex+1; index++ {
			body.WriteString("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":")
			body.WriteString(strconv.Itoa(index))
			body.WriteString(",\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		}
		runInvalid(t, body.String(), "index")
	})

	t.Run("oversized buffered tool and thinking content rejected", func(t *testing.T) {
		chunk := strings.Repeat("y", 64<<10)
		chunks := maxStreamBufferedBytes/len(chunk)/2 + 2
		var body strings.Builder
		body.WriteString("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"t1\",\"name\":\"tool\",\"input\":{}}}\n\n")
		argFragment := "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"" + chunk + "\"}}\n\n"
		for range chunks {
			body.WriteString(argFragment)
		}
		body.WriteString("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n")
		thinkingFragment := "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"" + chunk + "\"}}\n\n"
		for range chunks {
			body.WriteString(thinkingFragment)
		}
		body.WriteString("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		runInvalid(t, body.String(), "buffered")
	})

	t.Run("recovery after protocol error uses fresh parser state", func(t *testing.T) {
		var calls atomic.Int32
		transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				return nil, err
			}
			header := make(http.Header)
			header.Set("Content-Type", "text/event-stream")
			body := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"m\"}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
			if calls.Add(1) == 1 {
				body = "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":999999,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     header,
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		})
		provider := anthropicStreamProvider912(t, transport)
		err := provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(Delta) error { return nil })
		if !errors.Is(err, ErrStreamProtocol) {
			t.Fatalf("first Stream error = %v, want ErrStreamProtocol", err)
		}
		var content strings.Builder
		var final *Delta
		err = provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(d Delta) error {
			content.WriteString(d.Content)
			if d.Done {
				copied := d
				final = &copied
			}
			return nil
		})
		if err != nil {
			t.Fatalf("recovery Stream: %v", err)
		}
		if content.String() != "ok" || final == nil || !final.Done || final.Usage != nil {
			t.Fatalf("recovery content=%q final=%+v", content.String(), final)
		}
	})
}
