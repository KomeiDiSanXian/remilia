package ai

// #909: AI Provider 传输/解码错误脱敏、MCP CallTool 成功输出脱敏与 MCP 脱敏器
// 敏感名称/长度策略的确定性回归测试。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

type issue909RoundTripFunc func(*http.Request) (*http.Response, error)

func (f issue909RoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type issue909FailingBody struct {
	err error
}

func (b issue909FailingBody) Read([]byte) (int, error) { return 0, b.err }
func (b issue909FailingBody) Close() error             { return nil }

type issue909Provider interface {
	callChat(ctx context.Context, req Request) error
	callStream(ctx context.Context, req Request) error
	callListModels(ctx context.Context) error
}

type issue909OpenAIProvider struct{ p *OpenAIProvider }

func (w issue909OpenAIProvider) callChat(ctx context.Context, req Request) error {
	_, err := w.p.Chat(ctx, req)
	return err
}

func (w issue909OpenAIProvider) callStream(ctx context.Context, req Request) error {
	return w.p.Stream(ctx, req, func(Delta) error { return nil })
}

func (w issue909OpenAIProvider) callListModels(ctx context.Context) error {
	_, err := w.p.ListModels(ctx)
	return err
}

type issue909AnthropicProvider struct{ p *AnthropicProvider }

func (w issue909AnthropicProvider) callChat(ctx context.Context, req Request) error {
	_, err := w.p.Chat(ctx, req)
	return err
}

func (w issue909AnthropicProvider) callStream(ctx context.Context, req Request) error {
	return w.p.Stream(ctx, req, func(Delta) error { return nil })
}

func (w issue909AnthropicProvider) callListModels(ctx context.Context) error {
	_, err := w.p.ListModels(ctx)
	return err
}

func issue909OpenAIProviderForTest(t *testing.T, apiKey string, rt http.RoundTripper) issue909Provider {
	t.Helper()
	provider, err := NewOpenAIProvider(OpenAIConfig{
		BaseURL:        "https://example.invalid/v1",
		APIKey:         apiKey,
		Model:          "chat-model",
		EmbeddingModel: "embed-model",
		HTTPClient:     &http.Client{Transport: rt},
	})
	if err != nil {
		t.Fatalf("NewOpenAIProvider: %v", err)
	}
	return issue909OpenAIProvider{p: provider}
}

func issue909AnthropicProviderForTest(t *testing.T, apiKey string, rt http.RoundTripper) issue909Provider {
	t.Helper()
	provider, err := NewAnthropicProvider(AnthropicConfig{
		BaseURL:    "https://example.invalid/v1",
		APIKey:     apiKey,
		Model:      "chat-model",
		HTTPClient: &http.Client{Transport: rt},
	})
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}
	return issue909AnthropicProvider{p: provider}
}

func assertIssue909ErrorRedacted(t *testing.T, err error, secrets []string, markers ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("error = nil, want redacted error")
	}
	text := err.Error()
	for _, secret := range secrets {
		if strings.Contains(text, secret) {
			t.Fatalf("error leaked %q: %q", secret, text)
		}
	}
	for _, marker := range markers {
		if !strings.Contains(text, marker) {
			t.Fatalf("error missing marker %q: %q", marker, text)
		}
	}
}

func TestProviderTransportAndDecodeErrorsRedactKeyAndPrompt909(t *testing.T) {
	const (
		openAIKey    = "sk-openai-issue909-secret"
		anthropicKey = "sk-anthropic-issue909-secret"
		prompt       = "AUDIT-PROMPT-SENTINEL-909"
	)
	req := Request{Messages: []Message{{Role: RoleUser, Content: prompt}}}
	ctx := context.Background()

	providers := []struct {
		name    string
		apiKey  string
		factory func(*testing.T, string, http.RoundTripper) issue909Provider
	}{
		{name: "openai", apiKey: openAIKey, factory: issue909OpenAIProviderForTest},
		{name: "anthropic", apiKey: anthropicKey, factory: issue909AnthropicProviderForTest},
	}
	methods := []struct {
		name string
		call func(issue909Provider, context.Context, Request) error
	}{
		{name: "chat", call: func(p issue909Provider, ctx context.Context, req Request) error { return p.callChat(ctx, req) }},
		{name: "stream", call: func(p issue909Provider, ctx context.Context, req Request) error { return p.callStream(ctx, req) }},
		{name: "list_models", call: func(p issue909Provider, ctx context.Context, _ Request) error { return p.callListModels(ctx) }},
	}

	for _, providerCase := range providers {
		for _, methodCase := range methods {
			t.Run(providerCase.name+"/transport/"+methodCase.name, func(t *testing.T) {
				baseErr := errors.New("issue909 transport base")
				transportErr := fmt.Errorf("injected transport key=%s prompt=%s: %w", providerCase.apiKey, prompt, baseErr)
				provider := providerCase.factory(t, providerCase.apiKey, issue909RoundTripFunc(func(*http.Request) (*http.Response, error) {
					return nil, transportErr
				}))
				err := methodCase.call(provider, ctx, req)
				if !errors.Is(err, baseErr) {
					t.Fatalf("error chain lost base transport error: %v", err)
				}
				assertIssue909ErrorRedacted(t, err, []string{providerCase.apiKey, prompt}, "[REDACTED]", "[REDACTED_PROMPT]")
			})

			t.Run(providerCase.name+"/decode/"+methodCase.name, func(t *testing.T) {
				baseErr := errors.New("issue909 decode base")
				decodeErr := fmt.Errorf("injected decode key=%s prompt=%s: %w", providerCase.apiKey, prompt, baseErr)
				provider := providerCase.factory(t, providerCase.apiKey, issue909RoundTripFunc(func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Status:     "200 OK",
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       issue909FailingBody{err: decodeErr},
						Request:    req,
					}, nil
				}))
				err := methodCase.call(provider, ctx, req)
				if !errors.Is(err, baseErr) {
					t.Fatalf("error chain lost base decode error: %v", err)
				}
				assertIssue909ErrorRedacted(t, err, []string{providerCase.apiKey, prompt}, "[REDACTED]", "[REDACTED_PROMPT]")
			})
		}
	}
}

func TestProviderCanceledRequestsDoNotLeakTransportError909(t *testing.T) {
	const (
		apiKey = "sk-cancel-issue909-secret"
		prompt = "CANCELED-PROMPT-SENTINEL-909"
	)
	providers := []struct {
		name    string
		apiKey  string
		factory func(*testing.T, string, http.RoundTripper) issue909Provider
	}{
		{name: "openai", apiKey: apiKey, factory: issue909OpenAIProviderForTest},
		{name: "anthropic", apiKey: apiKey, factory: issue909AnthropicProviderForTest},
	}
	methods := []struct {
		name string
		call func(issue909Provider, context.Context, Request) error
	}{
		{name: "chat", call: func(p issue909Provider, ctx context.Context, req Request) error { return p.callChat(ctx, req) }},
		{name: "stream", call: func(p issue909Provider, ctx context.Context, req Request) error { return p.callStream(ctx, req) }},
		{name: "list_models", call: func(p issue909Provider, ctx context.Context, _ Request) error { return p.callListModels(ctx) }},
	}
	req := Request{Messages: []Message{{Role: RoleUser, Content: prompt}}}
	for _, providerCase := range providers {
		for _, methodCase := range methods {
			t.Run(providerCase.name+"/"+methodCase.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				provider := providerCase.factory(t, providerCase.apiKey, issue909RoundTripFunc(func(*http.Request) (*http.Response, error) {
					cancel()
					return nil, fmt.Errorf("canceled transport key=%s prompt=%s", providerCase.apiKey, prompt)
				}))
				err := methodCase.call(provider, ctx, req)
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("canceled error = %v, want context.Canceled", err)
				}
				assertIssue909ErrorRedacted(t, err, []string{providerCase.apiKey, prompt})
			})
		}
	}
}

func TestProviderErrorRedactionConcurrentAndIdempotent909(t *testing.T) {
	const (
		apiKey = "sk-concurrent-issue909-secret"
		prompt = "CONCURRENT-PROMPT-SENTINEL-909"
	)
	req := Request{Messages: []Message{{Role: RoleUser, Content: prompt}}}
	raw := fmt.Sprintf("transport failed key=%s prompt=%s", apiKey, prompt)
	first := redactProviderMessage(raw, apiKey, req)
	if first == raw || strings.Contains(first, apiKey) || strings.Contains(first, prompt) {
		t.Fatalf("redacted message = %q, want secrets hidden", first)
	}
	if again := redactProviderMessage(first, apiKey, req); again != first {
		t.Fatalf("redaction not idempotent: first=%q second=%q", first, again)
	}
	const workers = 16
	results := make([]string, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			results[index] = redactProviderMessage(raw, apiKey, req)
		}(i)
	}
	wg.Wait()
	for i, result := range results {
		if result != first {
			t.Fatalf("worker %d result = %q, want %q", i, result, first)
		}
	}
}

func TestMCPRedactorPolicySensitiveNamesLengthAndEncoding909(t *testing.T) {
	const (
		authSecret     = "TOP-SECRET-909"
		apiKeySecret   = "header-api-key-909"
		envSecret      = "env-token-909"
		argSecret      = "arg-secret-909"
		eqSecret       = "eq-secret-909"
		querySecret    = "query-secret-909"
		explicitSecret = "EXPLICIT-ENV-SECRET-437"
		longExtra      = "long-non-sensitive-value-909"
		specialSecret  = "line1\nline2\"quoted\""
	)
	cfg := MCPConfig{
		Name: "srv",
		URL:  "https://example.com/mcp?access_token=" + querySecret + "&mode=prod",
		Headers: map[string]string{
			"Authorization": "Bearer " + authSecret,
			"X-Api-Key":     apiKeySecret,
			"X-Version":     "1",
			"X-Mode":        "prod",
			"X-Long-Note":   longExtra,
		},
		Env: map[string]string{
			"API_TOKEN":         envSecret,
			"MODE":              "debug",
			"BATCH_FLAG":        "yes",
			"MCP_TEST_EXPLICIT": explicitSecret,
			"SPECIAL_TOKEN":     specialSecret,
		},
		Args: []string{"--api-key", argSecret, "--token=" + eqSecret},
	}
	redactor := newMCPRedactor(cfg)

	normal := "version 1.2 is ready; mode=prod debug yes"
	if got := redactor.redact(normal); got != normal {
		t.Fatalf("short non-sensitive values corrupted normal text: got %q, want %q", got, normal)
	}
	if got := redactor.redact("extra " + longExtra); strings.Contains(got, longExtra) || !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("long non-sensitive value not redacted: %q", got)
	}
	payload := strings.Join([]string{
		"Authorization: Bearer " + authSecret,
		"header " + apiKeySecret + " env " + envSecret + " query " + querySecret,
		"args " + argSecret + " eq " + eqSecret + " explicit " + explicitSecret,
	}, "\n")
	redacted := redactor.redact(payload)
	for _, secret := range []string{authSecret, apiKeySecret, envSecret, querySecret, argSecret, eqSecret, explicitSecret} {
		if strings.Contains(redacted, secret) {
			t.Fatalf("redactor leaked %q: %q", secret, redacted)
		}
	}
	if !strings.Contains(redacted, "[REDACTED]") {
		t.Fatalf("redacted payload missing marker: %q", redacted)
	}
	if again := redactor.redact(redacted); again != redacted {
		t.Fatalf("MCP redaction not idempotent: first=%q second=%q", redacted, again)
	}

	rawSpecial := "raw " + specialSecret
	if got := redactor.redact(rawSpecial); strings.Contains(got, "line2") || !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("raw special-character secret leaked: %q", got)
	}
	escapedSpecial, err := jsonx.Marshal(specialSecret)
	if err != nil {
		t.Fatalf("marshal special secret: %v", err)
	}
	structured := `{"field":` + string(escapedSpecial) + `}`
	if got := redactor.redact(structured); strings.Contains(got, "line2") || !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("JSON-escaped special-character secret leaked: %q", got)
	}
}

func TestMCPClientCallToolResourcesAndPromptsRedaction909(t *testing.T) {
	const (
		authSecret   = "TOP-SECRET-909"
		apiKeySecret = "header-api-key-909"
		quoteSecret  = "quoted\"secret-909"
	)
	ctx := context.Background()
	client, _, _ := startIssue585MCPClient(t, MCPConfig{
		Headers: map[string]string{
			"Authorization":   "Bearer " + authSecret,
			"X-Api-Key":       apiKeySecret,
			"X-Version":       "1",
			"X-Mode":          "prod",
			"X-Special-Token": quoteSecret,
		},
	}, func(w http.ResponseWriter, r *http.Request, id int64, method string, params map[string]any) {
		switch method {
		case "resources/list":
			writeMCPJSONRPC(w, id, map[string]any{
				"resources": []any{map[string]any{
					"uri":         "docs://a",
					"name":        "doc",
					"description": "version 1.2 is ready mode=prod; Authorization: Bearer " + authSecret + " key=" + apiKeySecret,
				}},
			}, nil)
		case "resources/read":
			writeMCPJSONRPC(w, id, map[string]any{
				"contents": []any{map[string]any{
					"uri":      "docs://a",
					"mimeType": "text/plain",
					"text":     "version 1.2 is ready mode=prod Bearer " + authSecret + " key=" + apiKeySecret,
				}},
			}, nil)
		case "prompts/list":
			writeMCPJSONRPC(w, id, map[string]any{
				"prompts": []any{map[string]any{
					"name":        "p",
					"description": "version 1.2 is ready mode=prod Bearer " + authSecret,
				}},
			}, nil)
		case "prompts/get":
			writeMCPJSONRPC(w, id, map[string]any{
				"description": "version 1.2 is ready mode=prod key=" + apiKeySecret,
				"messages": []any{map[string]any{
					"role":    "user",
					"content": map[string]any{"type": "text", "text": "version 1.2 is ready mode=prod Bearer " + authSecret},
				}},
			}, nil)
		case "tools/call":
			name, _ := params["name"].(string)
			switch name {
			case "success":
				writeMCPJSONRPC(w, id, map[string]any{
					"content": []any{map[string]any{"type": "text", "text": "version 1.2 is ready mode=prod Bearer " + authSecret + " key=" + apiKeySecret}},
					"isError": false,
				}, nil)
			case "error":
				writeMCPJSONRPC(w, id, map[string]any{
					"content": []any{map[string]any{"type": "text", "text": "version 1.2 is ready Bearer " + authSecret}},
					"isError": true,
				}, nil)
			case "structured":
				writeMCPJSONRPC(w, id, map[string]any{
					"content": []any{map[string]any{"type": "image", "mimeType": "application/json", "data": "prefix " + quoteSecret}},
				}, nil)
			default:
				writeMCPJSONRPC(w, id, nil, map[string]any{"code": -32602, "message": "unknown tool"})
			}
		default:
			writeMCPJSONRPC(w, id, nil, map[string]any{"code": -32601, "message": "unknown method"})
		}
	})

	resources, err := client.Resources(ctx)
	if err != nil {
		t.Fatalf("Resources: %v", err)
	}
	if len(resources) != 1 || !strings.Contains(resources[0].Description, "version 1.2 is ready mode=prod") {
		t.Fatalf("resource description corrupted: %+v", resources)
	}
	for _, secret := range []string{authSecret, apiKeySecret} {
		if strings.Contains(resources[0].Description, secret) {
			t.Fatalf("resource description leaked %q: %q", secret, resources[0].Description)
		}
	}
	read, err := client.ReadResource(ctx, "docs://a")
	if err != nil {
		t.Fatalf("ReadResource: %v", err)
	}
	if len(read.Contents) != 1 || !strings.Contains(read.Contents[0].Text, "version 1.2 is ready mode=prod") ||
		strings.Contains(read.Contents[0].Text, authSecret) || strings.Contains(read.Contents[0].Text, apiKeySecret) {
		t.Fatalf("resource content = %+v", read.Contents)
	}
	prompts, err := client.Prompts(ctx)
	if err != nil {
		t.Fatalf("Prompts: %v", err)
	}
	if len(prompts) != 1 || !strings.Contains(prompts[0].Description, "version 1.2 is ready mode=prod") ||
		strings.Contains(prompts[0].Description, authSecret) {
		t.Fatalf("prompt metadata = %+v", prompts)
	}
	promptResult, err := client.GetPrompt(ctx, "p", nil)
	if err != nil {
		t.Fatalf("GetPrompt: %v", err)
	}
	if !strings.Contains(promptResult.Description, "version 1.2 is ready mode=prod") ||
		strings.Contains(promptResult.Description, apiKeySecret) ||
		!strings.Contains(promptResult.Messages[0].Content.Text, "version 1.2 is ready mode=prod") ||
		strings.Contains(promptResult.Messages[0].Content.Text, authSecret) {
		t.Fatalf("prompt result = %+v", promptResult)
	}

	successOut, err := client.CallTool(ctx, "success", nil)
	if err != nil {
		t.Fatalf("CallTool success: %v", err)
	}
	if !strings.Contains(successOut, "version 1.2 is ready mode=prod") ||
		strings.Contains(successOut, authSecret) || strings.Contains(successOut, apiKeySecret) {
		t.Fatalf("CallTool success output = %q", successOut)
	}
	errorOut, err := client.CallTool(ctx, "error", nil)
	if !errors.Is(err, ErrMCPToolError) {
		t.Fatalf("CallTool error type = %v, want ErrMCPToolError", err)
	}
	if !strings.Contains(errorOut, "version 1.2 is ready") ||
		strings.Contains(errorOut, authSecret) || !strings.Contains(errorOut, "[REDACTED]") {
		t.Fatalf("CallTool error output = %q", errorOut)
	}
	if strings.Contains(err.Error(), authSecret) {
		t.Fatalf("CallTool error leaked secret: %v", err)
	}
	structuredOut, err := client.CallTool(ctx, "structured", nil)
	if err != nil {
		t.Fatalf("CallTool structured: %v", err)
	}
	if strings.Contains(structuredOut, quoteSecret) || strings.Contains(structuredOut, `quoted\"secret-909`) ||
		!strings.Contains(structuredOut, `"type":"image"`) || !strings.Contains(structuredOut, "[REDACTED]") {
		t.Fatalf("structured CallTool output = %q", structuredOut)
	}
}

func TestMCPStdioCallToolRedactsEnvSecretsButKeepsShortValues909(t *testing.T) {
	const envSecret = "stdio-env-token-909"
	cfg := stdioHelperConfig(t, map[string]string{
		"MODE":      "prod",
		"API_TOKEN": envSecret,
	}, []string{"PATH", "TMP", "TEMP", "SYSTEMROOT", "HOME", "USERPROFILE"})
	client, err := NewMCPClient(cfg)
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()
	if _, err := client.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	out, err := client.CallTool(ctx, "echo", jsonx.RawMessage(`{"text":"version 1.2 is ready"}`))
	if err != nil || out != "remote:version 1.2 is ready" {
		t.Fatalf("echo CallTool = (%q, %v)", out, err)
	}
	envOut, err := client.CallTool(ctx, "env", jsonx.RawMessage(`{"keys":["MODE","API_TOKEN"]}`))
	if err != nil {
		t.Fatalf("env CallTool: %v", err)
	}
	if !strings.Contains(envOut, "MODE=prod") || !strings.Contains(envOut, "API_TOKEN=[REDACTED]") ||
		strings.Contains(envOut, envSecret) {
		t.Fatalf("stdio env output = %q", envOut)
	}
}
