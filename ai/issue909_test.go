package ai

// #909: AI Provider 传输/解码错误脱敏、MCP CallTool 成功输出脱敏与 MCP 脱敏器
// 敏感名称/长度策略的确定性回归测试。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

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

func issue909LowerPercent(text string) string {
	raw := []byte(text)
	for i := 0; i+2 < len(raw); i++ {
		if raw[i] != '%' {
			continue
		}
		for k := i + 1; k <= i+2; k++ {
			if raw[k] >= 'A' && raw[k] <= 'F' {
				raw[k] = raw[k] - 'A' + 'a'
			}
		}
		i += 2
	}
	return string(raw)
}

type issue909EncodedURLForm struct {
	name  string
	value string
}

func issue909URLForms(secret string) []issue909EncodedURLForm {
	query := url.QueryEscape(secret)
	query20 := strings.ReplaceAll(query, "+", "%20")
	path := url.PathEscape(secret)
	raw := []issue909EncodedURLForm{
		{name: "query_escape", value: query},
		{name: "query_pct20", value: query20},
		{name: "path_escape", value: path},
		{name: "query_raw_slash", value: strings.ReplaceAll(query, "%2F", "/")},
		{name: "query_pct20_raw_slash", value: strings.ReplaceAll(query20, "%2F", "/")},
		{name: "path_raw_slash", value: strings.ReplaceAll(path, "%2F", "/")},
	}
	seen := make(map[string]bool)
	out := make([]issue909EncodedURLForm, 0, len(raw)*2)
	add := func(name, value string) {
		if value == "" || seen[value] {
			return
		}
		seen[value] = true
		out = append(out, issue909EncodedURLForm{name: name, value: value})
	}
	for _, form := range raw {
		add(form.name, form.value)
		add(form.name+"_lower_percent", issue909LowerPercent(form.value))
	}
	return out
}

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
		argSecret      = "arg secret/909"
		eqSecret       = "eq-secret-909"
		querySecret    = "query secret/909"
		explicitSecret = "EXPLICIT-ENV-SECRET-437"
		longExtra      = "long-non-sensitive-value-909"
		specialSecret  = "line1\nline2\"quoted\""
		urlHeader      = "HEADER SECRET/909+<&>"
		urlEnv         = "env secret/909+<&>"
	)
	cfg := MCPConfig{
		Name: "srv",
		URL:  "https://example.com/mcp?access_token=" + url.QueryEscape(querySecret) + "&mode=prod",
		Headers: map[string]string{
			"Authorization": "Bearer " + authSecret,
			"X-Api-Key":     apiKeySecret,
			"X-Version":     "1",
			"X-Mode":        "prod",
			"X-Long-Note":   longExtra,
			"X-Url-Token":   urlHeader,
			"X-Max-Tokens":  "100",
		},
		Env: map[string]string{
			"API_TOKEN":         envSecret,
			"MODE":              "debug",
			"BATCH_FLAG":        "yes",
			"MCP_TEST_EXPLICIT": explicitSecret,
			"SPECIAL_TOKEN":     specialSecret,
			"URL_TOKEN":         urlEnv,
			"MAX_TOKENS":        "100",
		},
		Args: []string{"--api-key", argSecret, "--token=" + eqSecret},
	}
	redactor := newMCPRedactor(cfg)

	normal := "version 1.2 is ready; mode=prod debug yes max_tokens 100"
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
	for _, secret := range []string{urlHeader, urlEnv, argSecret, querySecret} {
		for _, form := range issue909URLForms(secret) {
			if got := redactor.redact("prefix " + form.value + " suffix"); strings.Contains(got, form.value) || !strings.Contains(got, "[REDACTED]") {
				t.Fatalf("URL/query-escaped secret variant %s leaked for %q: %q", form.name, secret, got)
			}
		}
	}
	htmlEscaped := strings.NewReplacer("<", `\u003c`, ">", `\u003e`, "&", `\u0026`).Replace(urlHeader)
	htmlUpper := strings.NewReplacer("<", `\u003C`, ">", `\u003E`, "&", `\u0026`).Replace(urlHeader)
	for _, variant := range []string{htmlEscaped, htmlUpper} {
		if got := redactor.redact(`{"field":"` + variant + `"}`); strings.Contains(got, `\u003`) || strings.Contains(got, `\u0026`) ||
			!strings.Contains(got, "[REDACTED]") {
			t.Fatalf("HTML-JSON escaped secret leaked: %q", got)
		}
	}
}

func TestMCPClientCallToolResourcesAndPromptsRedaction909(t *testing.T) {
	const (
		authSecret   = "TOP-SECRET-909"
		apiKeySecret = "header-api-key-909"
		quoteSecret  = "quoted\"secret-909"
		urlSecret    = "HEADER SECRET/909+<&>"
	)
	urlForms := issue909URLForms(urlSecret)
	urlEchoValues := make([]string, 0, len(urlForms))
	for _, form := range urlForms {
		urlEchoValues = append(urlEchoValues, form.value)
	}
	urlEcho := strings.Join(urlEchoValues, " ")
	ctx := context.Background()
	client, _, _ := startIssue585MCPClient(t, MCPConfig{
		Headers: map[string]string{
			"Authorization":   "Bearer " + authSecret,
			"X-Api-Key":       apiKeySecret,
			"X-Version":       "1",
			"X-Mode":          "prod",
			"X-Special-Token": quoteSecret,
			"X-Url-Token":     urlSecret,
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
					"content": []any{map[string]any{"type": "text", "text": "version 1.2 is ready mode=prod Bearer " + authSecret + " key=" + apiKeySecret + " url=" + urlEcho}},
					"isError": false,
				}, nil)
			case "error":
				writeMCPJSONRPC(w, id, map[string]any{
					"content": []any{map[string]any{"type": "text", "text": "version 1.2 is ready Bearer " + authSecret + " url=" + urlEcho}},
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
		strings.Contains(successOut, authSecret) || strings.Contains(successOut, apiKeySecret) ||
		strings.Contains(successOut, urlSecret) || !strings.Contains(successOut, "[REDACTED]") {
		t.Fatalf("CallTool success output = %q", successOut)
	}
	for _, form := range urlForms {
		if strings.Contains(successOut, form.value) {
			t.Fatalf("CallTool success output leaked URL form %s: %q", form.name, successOut)
		}
	}
	errorOut, err := client.CallTool(ctx, "error", nil)
	if !errors.Is(err, ErrMCPToolError) {
		t.Fatalf("CallTool error type = %v, want ErrMCPToolError", err)
	}
	if !strings.Contains(errorOut, "version 1.2 is ready") ||
		strings.Contains(errorOut, authSecret) || !strings.Contains(errorOut, "[REDACTED]") {
		t.Fatalf("CallTool error output = %q", errorOut)
	}
	for _, form := range urlForms {
		if strings.Contains(errorOut, form.value) {
			t.Fatalf("CallTool error output leaked URL form %s: %q", form.name, errorOut)
		}
	}
	if strings.Contains(err.Error(), authSecret) {
		t.Fatalf("CallTool error leaked secret: %v", err)
	}
	for _, form := range urlForms {
		if strings.Contains(err.Error(), form.value) {
			t.Fatalf("CallTool error text leaked URL form %s: %v", form.name, err)
		}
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
	const (
		envSecret = "stdio-env-token-909"
		urlEnv    = "env secret/909+<&>"
		argSecret = "arg secret/909+<&>"
	)
	cfg := stdioHelperConfig(t, map[string]string{
		"MODE":      "prod",
		"API_TOKEN": envSecret,
		"URL_TOKEN": urlEnv,
	}, []string{"PATH", "TMP", "TEMP", "SYSTEMROOT", "HOME", "USERPROFILE"})
	cfg.Args = append(cfg.Args, "--api-key", argSecret)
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
	envOut, err := client.CallTool(ctx, "env", jsonx.RawMessage(`{"keys":["MODE","API_TOKEN","URL_TOKEN"]}`))
	if err != nil {
		t.Fatalf("env CallTool: %v", err)
	}
	if !strings.Contains(envOut, "MODE=prod") || !strings.Contains(envOut, "API_TOKEN=[REDACTED]") ||
		!strings.Contains(envOut, "URL_TOKEN=[REDACTED]") ||
		strings.Contains(envOut, envSecret) || strings.Contains(envOut, urlEnv) {
		t.Fatalf("stdio env output = %q", envOut)
	}
	argsOut, err := client.CallTool(ctx, "args", nil)
	if err != nil {
		t.Fatalf("args CallTool: %v", err)
	}
	if strings.Contains(argsOut, argSecret) || !strings.Contains(argsOut, "[REDACTED]") {
		t.Fatalf("stdio args output = %q", argsOut)
	}
	for _, secret := range []string{urlEnv, argSecret} {
		for _, form := range issue909URLForms(secret) {
			payload, marshalErr := jsonx.Marshal(map[string]string{"text": form.value})
			if marshalErr != nil {
				t.Fatalf("marshal echo payload: %v", marshalErr)
			}
			echoOut, echoErr := client.CallTool(ctx, "echo", payload)
			if echoErr != nil {
				t.Fatalf("encoded env/arg echo CallTool: %v", echoErr)
			}
			if strings.Contains(echoOut, form.value) || !strings.Contains(echoOut, "[REDACTED]") {
				t.Fatalf("stdio env/arg URL form %s output = %q", form.name, echoOut)
			}
		}
	}
}

func TestListModelsPathEscapeRawSlashAssignmentTail909(t *testing.T) {
	prompts := []struct {
		name      string
		prompt    string
		forbidden string
	}{
		{name: "subdelim_amp", prompt: "AUDIT <PROMPT>&SENTINEL/909", forbidden: "SENTINEL/909"},
		{name: "subdelim_semicolon_amp", prompt: "DELIM; AND & PROMPT/909 SENTINEL", forbidden: "SENTINEL"},
	}
	providers := []struct {
		name    string
		factory func(*testing.T, string, http.RoundTripper) issue909Provider
	}{
		{name: "openai", factory: issue909OpenAIProviderForTest},
		{name: "anthropic", factory: issue909AnthropicProviderForTest},
	}
	ctx := context.Background()
	for _, promptCase := range prompts {
		form := strings.ReplaceAll(url.PathEscape(promptCase.prompt), "%2F", "/")
		errorText := "GET https://api.example.invalid/v1/models?prompt=" + form + "&limit=1"
		for _, providerCase := range providers {
			for _, mode := range []string{"transport", "decode", "http400"} {
				t.Run(providerCase.name+"/"+promptCase.name+"/"+mode, func(t *testing.T) {
					baseErr := errors.New("issue909 path assignment base")
					leakyErr := fmt.Errorf("injected %s: %w", errorText, baseErr)
					var rt http.RoundTripper
					switch mode {
					case "transport":
						rt = issue909RoundTripFunc(func(*http.Request) (*http.Response, error) {
							return nil, leakyErr
						})
					case "decode":
						rt = issue909RoundTripFunc(func(req *http.Request) (*http.Response, error) {
							return &http.Response{
								StatusCode: http.StatusOK,
								Status:     "200 OK",
								Header:     http.Header{"Content-Type": []string{"application/json"}},
								Body:       issue909FailingBody{err: leakyErr},
								Request:    req,
							}, nil
						})
					case "http400":
						rt = issue909RoundTripFunc(func(req *http.Request) (*http.Response, error) {
							return &http.Response{
								StatusCode: http.StatusBadRequest,
								Status:     "400 Bad Request",
								Header:     http.Header{"Content-Type": []string{"text/plain"}},
								Body:       io.NopCloser(strings.NewReader(errorText)),
								Request:    req,
							}, nil
						})
					}
					provider := providerCase.factory(t, "sk-key-909", rt)
					err := provider.callListModels(ctx)
					if err == nil {
						t.Fatal("error = nil")
					}
					if mode == "http400" {
						var providerErr *ProviderError
						if !errors.As(err, &providerErr) || providerErr.Status != http.StatusBadRequest {
							t.Fatalf("HTTP 400 error = %#v (%v)", err, err)
						}
					} else if !errors.Is(err, baseErr) {
						t.Fatalf("error chain lost base error: %v", err)
					}
					text := err.Error()
					for _, forbidden := range []string{form, promptCase.prompt, promptCase.forbidden, "&" + promptCase.forbidden} {
						if strings.Contains(text, forbidden) {
							t.Fatalf("ListModels error leaked %q: %q", forbidden, text)
						}
					}
					if !strings.Contains(text, "prompt=[REDACTED_PROMPT]") || !strings.Contains(text, "[REDACTED_PROMPT]") {
						t.Fatalf("ListModels error missing prompt marker: %q", text)
					}
					if !strings.Contains(text, "&limit=1") {
						t.Fatalf("ListModels error lost clear next query parameter: %q", text)
					}
				})
			}
		}
	}
}

func TestProviderPromptVariantRedaction909(t *testing.T) {
	const (
		spacedPrompt = "AUDIT PROMPT + SENTINEL/909"
		htmlPrompt   = "AUDIT <PROMPT>&SENTINEL/909"
		quotedPrompt = `AUDIT "PROMPT" SENTINEL/909`
		apiKey       = "sk issue/909+<&>secret"
	)
	apiKeyQuery := url.QueryEscape(apiKey)
	apiKeySpacePct := strings.ReplaceAll(apiKeyQuery, "+", "%20")
	apiKeyPath := url.PathEscape(apiKey)
	apiKeyPathRaw := strings.ReplaceAll(apiKeyPath, "%2F", "/")
	apiKeyQuery20Raw := strings.ReplaceAll(apiKeySpacePct, "%2F", "/")
	apiKeyPathRawLower := issue909LowerPercent(apiKeyPathRaw)
	apiKeyQuery20RawLower := issue909LowerPercent(apiKeyQuery20Raw)
	keyForms := []string{
		apiKeyQuery, apiKeySpacePct, apiKeyPath,
		apiKeyPathRaw, apiKeyQuery20Raw,
		issue909LowerPercent(apiKeyPath), apiKeyPathRawLower, apiKeyQuery20RawLower,
	}
	withKey := func(core string) string {
		return core + " note=" + strings.Join(keyForms, " ")
	}
	spacedQuery := url.QueryEscape(spacedPrompt)
	spacedSpacePct := strings.ReplaceAll(spacedQuery, "+", "%20")
	spacedPath := url.PathEscape(spacedPrompt)
	spacedPathRaw := strings.ReplaceAll(spacedPath, "%2F", "/")
	spacedQuery20Raw := strings.ReplaceAll(spacedSpacePct, "%2F", "/")
	spacedPathRawLower := issue909LowerPercent(spacedPathRaw)
	spacedQuery20RawLower := issue909LowerPercent(spacedQuery20Raw)
	for name, got := range map[string]string{
		"path_raw_slash":         spacedPathRaw,
		"query20_raw_slash":      spacedQuery20Raw,
		"api_key_path_raw_slash": apiKeyPathRaw,
	} {
		want := map[string]string{
			"path_raw_slash":         "AUDIT%20PROMPT%20+%20SENTINEL/909",
			"query20_raw_slash":      "AUDIT%20PROMPT%20%2B%20SENTINEL/909",
			"api_key_path_raw_slash": "sk%20issue/909+%3C&%3Esecret",
		}[name]
		if got != want {
			t.Fatalf("%s fixture = %q, want reviewer probe %q", name, got, want)
		}
	}
	variants := []struct {
		name      string
		prompt    string
		errorText string
		forbidden []string
	}{
		{
			name:      "quoted_spaces",
			prompt:    spacedPrompt,
			errorText: withKey(`prompt="` + spacedPrompt + `"`),
			forbidden: []string{spacedPrompt, "SENTINEL/909"},
		},
		{
			name:      "url_query_plus",
			prompt:    spacedPrompt,
			errorText: withKey("GET https://api.example.invalid/v1/models?prompt=" + spacedQuery + "&limit=1"),
			forbidden: []string{spacedQuery, "SENTINEL%2F909"},
		},
		{
			name:      "url_query_pct20",
			prompt:    spacedPrompt,
			errorText: withKey("GET https://api.example.invalid/v1/models?prompt=" + spacedSpacePct + "&limit=1"),
			forbidden: []string{spacedSpacePct, "SENTINEL%2F909"},
		},
		{
			name:      "url_path_raw_slash",
			prompt:    spacedPrompt,
			errorText: withKey("GET https://api.example.invalid/v1/models?prompt=" + spacedPathRaw + "&limit=1"),
			forbidden: []string{spacedPathRaw, "SENTINEL/909"},
		},
		{
			name:      "url_query_pct20_raw_slash",
			prompt:    spacedPrompt,
			errorText: withKey("GET https://api.example.invalid/v1/models?prompt=" + spacedQuery20Raw + "&limit=1"),
			forbidden: []string{spacedQuery20Raw, "SENTINEL/909"},
		},
		{
			name:      "url_path_raw_slash_lower_percent",
			prompt:    spacedPrompt,
			errorText: withKey("GET https://api.example.invalid/v1/models?prompt=" + spacedPathRawLower + "&limit=1"),
			forbidden: []string{spacedPathRawLower, "SENTINEL/909"},
		},
		{
			name:      "url_query_pct20_raw_slash_lower_percent",
			prompt:    spacedPrompt,
			errorText: withKey("GET https://api.example.invalid/v1/models?prompt=" + spacedQuery20RawLower + "&limit=1"),
			forbidden: []string{spacedQuery20RawLower, "SENTINEL/909"},
		},
		{
			name:      "bare_query",
			prompt:    spacedPrompt,
			errorText: withKey("?prompt=AUDIT-PROMPT-SENTINEL-909"),
			forbidden: []string{"AUDIT-PROMPT-SENTINEL-909"},
		},
		{
			name:      "json_quoted",
			prompt:    spacedPrompt,
			errorText: withKey(`{"prompt":"` + spacedPrompt + `"}`),
			forbidden: []string{spacedPrompt, "SENTINEL/909"},
		},
		{
			name:      "json_escaped_quotes",
			prompt:    quotedPrompt,
			errorText: withKey(`{"prompt":"AUDIT \"PROMPT\" SENTINEL/909"}`),
			forbidden: []string{`AUDIT \"PROMPT\" SENTINEL/909`, quotedPrompt, "SENTINEL/909"},
		},
		{
			name:      "json_html_lower",
			prompt:    htmlPrompt,
			errorText: withKey(`{"prompt":"AUDIT \u003cPROMPT\u003e\u0026SENTINEL/909"}`),
			forbidden: []string{"SENTINEL/909", `\u003cPROMPT`, `PROMPT\u003e`, `\u0026SENTINEL`},
		},
		{
			name:      "json_html_upper",
			prompt:    htmlPrompt,
			errorText: withKey(`{"prompt":"AUDIT \u003CPROMPT\u003E\u0026SENTINEL/909"}`),
			forbidden: []string{"SENTINEL/909", `\u003CPROMPT`, `PROMPT\u003E`, `\u0026SENTINEL`},
		},
		{
			name:      "json_html_mixed",
			prompt:    htmlPrompt,
			errorText: withKey(`{"prompt":"AUDIT \u003CPROMPT\u003e\u0026SENTINEL/909"}`),
			forbidden: []string{"SENTINEL/909", `\u003CPROMPT`, `PROMPT\u003e`, `\u0026SENTINEL`},
		},
	}
	providers := []struct {
		name    string
		factory func(*testing.T, string, http.RoundTripper) issue909Provider
	}{
		{name: "openai", factory: issue909OpenAIProviderForTest},
		{name: "anthropic", factory: issue909AnthropicProviderForTest},
	}
	methods := []struct {
		name string
		call func(issue909Provider, context.Context, Request) error
	}{
		{name: "chat", call: func(p issue909Provider, ctx context.Context, req Request) error { return p.callChat(ctx, req) }},
		{name: "stream", call: func(p issue909Provider, ctx context.Context, req Request) error { return p.callStream(ctx, req) }},
		{name: "list_models", call: func(p issue909Provider, ctx context.Context, _ Request) error { return p.callListModels(ctx) }},
	}
	modes := []string{"transport", "decode", "http400"}
	ctx := context.Background()
	for _, providerCase := range providers {
		for _, methodCase := range methods {
			for _, variant := range variants {
				for _, mode := range modes {
					t.Run(providerCase.name+"/"+methodCase.name+"/"+variant.name+"/"+mode, func(t *testing.T) {
						baseErr := errors.New("issue909 variant base")
						leakyErr := fmt.Errorf("injected %s: %w", variant.errorText, baseErr)
						var rt http.RoundTripper
						switch mode {
						case "transport":
							rt = issue909RoundTripFunc(func(*http.Request) (*http.Response, error) {
								return nil, leakyErr
							})
						case "decode":
							rt = issue909RoundTripFunc(func(req *http.Request) (*http.Response, error) {
								return &http.Response{
									StatusCode: http.StatusOK,
									Status:     "200 OK",
									Header:     http.Header{"Content-Type": []string{"application/json"}},
									Body:       issue909FailingBody{err: leakyErr},
									Request:    req,
								}, nil
							})
						case "http400":
							rt = issue909RoundTripFunc(func(req *http.Request) (*http.Response, error) {
								return &http.Response{
									StatusCode: http.StatusBadRequest,
									Status:     "400 Bad Request",
									Header:     http.Header{"Content-Type": []string{"text/plain"}},
									Body:       io.NopCloser(strings.NewReader(variant.errorText)),
									Request:    req,
								}, nil
							})
						}
						provider := providerCase.factory(t, apiKey, rt)
						req := Request{Messages: []Message{{Role: RoleUser, Content: variant.prompt}}}
						err := methodCase.call(provider, ctx, req)
						if err == nil {
							t.Fatal("error = nil, want redacted error")
						}
						if mode == "http400" {
							var providerErr *ProviderError
							if !errors.As(err, &providerErr) || providerErr.Status != http.StatusBadRequest {
								t.Fatalf("HTTP 400 error = %#v (%v), want *ProviderError status 400", err, err)
							}
						} else if !errors.Is(err, baseErr) {
							t.Fatalf("error chain lost base error: %v", err)
						}
						text := err.Error()
						forbidden := append([]string{apiKey}, keyForms...)
						forbidden = append(forbidden, variant.forbidden...)
						for _, secret := range forbidden {
							if strings.Contains(text, secret) {
								t.Fatalf("error leaked %q: %q", secret, text)
							}
						}
						for _, marker := range []string{"[REDACTED]", "[REDACTED_PROMPT]"} {
							if !strings.Contains(text, marker) {
								t.Fatalf("error missing marker %q: %q", marker, text)
							}
						}
					})
				}
			}
		}
	}
}

func TestProviderPromptVariantWithoutAssignment909(t *testing.T) {
	const (
		spacedPrompt = "AUDIT PROMPT + SENTINEL/909"
		htmlPrompt   = "AUDIT <PROMPT>&SENTINEL/909"
	)
	variants := []struct {
		name      string
		prompt    string
		errorText string
		forbidden []string
	}{
		{name: "url_plus", prompt: spacedPrompt, errorText: "echoed " + url.QueryEscape(spacedPrompt), forbidden: []string{url.QueryEscape(spacedPrompt)}},
		{name: "url_pct20", prompt: spacedPrompt, errorText: "echoed " + strings.ReplaceAll(url.QueryEscape(spacedPrompt), "+", "%20"), forbidden: []string{strings.ReplaceAll(url.QueryEscape(spacedPrompt), "+", "%20")}},
		{name: "path_escape", prompt: spacedPrompt, errorText: "echoed " + url.PathEscape(spacedPrompt), forbidden: []string{url.PathEscape(spacedPrompt)}},
		{name: "path_raw_slash", prompt: spacedPrompt, errorText: "echoed " + strings.ReplaceAll(url.PathEscape(spacedPrompt), "%2F", "/"), forbidden: []string{strings.ReplaceAll(url.PathEscape(spacedPrompt), "%2F", "/"), "SENTINEL/909"}},
		{name: "query_pct20_raw_slash", prompt: spacedPrompt, errorText: "echoed " + strings.ReplaceAll(strings.ReplaceAll(url.QueryEscape(spacedPrompt), "+", "%20"), "%2F", "/"), forbidden: []string{strings.ReplaceAll(strings.ReplaceAll(url.QueryEscape(spacedPrompt), "+", "%20"), "%2F", "/"), "SENTINEL/909"}},
		{name: "query_pct20_raw_slash_lower", prompt: spacedPrompt, errorText: "echoed " + issue909LowerPercent(strings.ReplaceAll(strings.ReplaceAll(url.QueryEscape(spacedPrompt), "+", "%20"), "%2F", "/")), forbidden: []string{issue909LowerPercent(strings.ReplaceAll(strings.ReplaceAll(url.QueryEscape(spacedPrompt), "+", "%20"), "%2F", "/")), "SENTINEL/909"}},
		{name: "json_html_lower", prompt: htmlPrompt, errorText: "echoed " + `AUDIT \u003cPROMPT\u003e\u0026SENTINEL/909`, forbidden: []string{"SENTINEL/909", `\u003cPROMPT`, `\u0026SENTINEL`}},
		{name: "json_html_upper", prompt: htmlPrompt, errorText: "echoed " + `AUDIT \u003CPROMPT\u003E\u0026SENTINEL/909`, forbidden: []string{"SENTINEL/909", `\u003CPROMPT`, `\u0026SENTINEL`}},
		{name: "json_html_mixed", prompt: htmlPrompt, errorText: "echoed " + `AUDIT \u003CPROMPT\u003e\u0026SENTINEL/909`, forbidden: []string{"SENTINEL/909", `\u003CPROMPT`, `\u0026SENTINEL`}},
	}
	providers := []struct {
		name    string
		factory func(*testing.T, string, http.RoundTripper) issue909Provider
	}{
		{name: "openai", factory: issue909OpenAIProviderForTest},
		{name: "anthropic", factory: issue909AnthropicProviderForTest},
	}
	ctx := context.Background()
	for _, providerCase := range providers {
		for _, method := range []string{"chat", "stream"} {
			for _, variant := range variants {
				t.Run(providerCase.name+"/"+method+"/"+variant.name, func(t *testing.T) {
					provider := providerCase.factory(t, "sk-key-909", issue909RoundTripFunc(func(*http.Request) (*http.Response, error) {
						return nil, fmt.Errorf("transport failed: %s", variant.errorText)
					}))
					req := Request{Messages: []Message{{Role: RoleUser, Content: variant.prompt}}}
					var err error
					if method == "chat" {
						err = provider.callChat(ctx, req)
					} else {
						err = provider.callStream(ctx, req)
					}
					if err == nil {
						t.Fatal("error = nil")
					}
					text := err.Error()
					for _, forbidden := range append([]string{variant.prompt}, variant.forbidden...) {
						if strings.Contains(text, forbidden) {
							t.Fatalf("prompt variant leaked %q: %q", forbidden, text)
						}
					}
					if !strings.Contains(text, "[REDACTED_PROMPT]") {
						t.Fatalf("missing prompt redaction marker: %q", text)
					}
				})
			}
		}
	}
}

func TestProviderAssignmentDelimiterMatrix909(t *testing.T) {
	const (
		token  = "AUDIT-PROMPT-SENTINEL-909"
		prompt = "AUDIT PROMPT SENTINEL 909"
	)
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{name: "semicolon", input: "x=1;prompt=" + token + ";y=2", want: "x=1;prompt=[REDACTED_PROMPT];y=2"},
		{name: "comma", input: "x=1,prompt=" + token + ",y=2", want: "x=1,prompt=[REDACTED_PROMPT],y=2"},
		{name: "brackets", input: "[prompt=" + token + "] {prompt=" + token + "}", want: "[prompt=[REDACTED_PROMPT]] {prompt=[REDACTED_PROMPT]}"},
		{name: "query_delimiters", input: "https://example.invalid/?a=1&prompt=" + token + "&b=2", want: "https://example.invalid/?a=1&prompt=[REDACTED_PROMPT]&b=2"},
		{name: "quoted_spaces", input: `prompt="` + prompt + `" tail`, want: `prompt="[REDACTED_PROMPT]" tail`},
		{name: "quoted_escaped", input: `prompt="AUDIT \"PROMPT\" SENTINEL 909" tail`, want: `prompt="[REDACTED_PROMPT]" tail`},
		{name: "json_spaced", input: `{"prompt" : "` + prompt + `", "x": 1}`, want: `{"prompt" : "[REDACTED_PROMPT]", "x": 1}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := redactSensitiveErrorAssignments(tc.input); got != tc.want {
				t.Fatalf("redacted = %q, want %q", got, tc.want)
			}
			if again := redactSensitiveErrorAssignments(tc.want); again != tc.want {
				t.Fatalf("not idempotent: %q", again)
			}
		})
	}
}

func TestOpenAIEmbeddingErrorChainAndRedaction909(t *testing.T) {
	const (
		apiKey   = "sk embed/909+<&> secret"
		sentinel = "EMBED-INPUT-SENTINEL-909"
	)
	ctx := context.Background()

	transportBase := errors.New("embed909 transport base")
	transportErr := fmt.Errorf("transport failed key=%s input=%s: %w", apiKey, sentinel, transportBase)
	transportProvider, err := NewOpenAIEmbeddingProvider(OpenAIEmbeddingConfig{
		BaseURL: "https://example.invalid/v1",
		APIKey:  apiKey,
		Model:   "embed-test",
		HTTPClient: &http.Client{Transport: issue909RoundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, transportErr
		})},
	})
	if err != nil {
		t.Fatalf("NewOpenAIEmbeddingProvider transport: %v", err)
	}
	_, err = transportProvider.Embed(ctx, []string{sentinel})
	if !errors.Is(err, ErrEmbeddingUnavailable) || !errors.Is(err, transportBase) {
		t.Fatalf("transport error chain = %v, want ErrEmbeddingUnavailable and base cause", err)
	}
	assertIssue909ErrorRedacted(t, err, []string{apiKey, sentinel}, "[REDACTED]", "[REDACTED_PROMPT]")

	decodeBase := errors.New("embed909 decode base")
	decodeErr := fmt.Errorf("reader failed key=%s input=%s: %w", apiKey, sentinel, decodeBase)
	decodeProvider, err := NewOpenAIEmbeddingProvider(OpenAIEmbeddingConfig{
		BaseURL: "https://example.invalid/v1",
		APIKey:  apiKey,
		Model:   "embed-test",
		HTTPClient: &http.Client{Transport: issue909RoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       issue909FailingBody{err: decodeErr},
				Request:    req,
			}, nil
		})},
	})
	if err != nil {
		t.Fatalf("NewOpenAIEmbeddingProvider decode: %v", err)
	}
	_, err = decodeProvider.Embed(ctx, []string{sentinel})
	if !errors.Is(err, ErrEmbeddingUnavailable) || !errors.Is(err, decodeBase) {
		t.Fatalf("decode error chain = %v, want ErrEmbeddingUnavailable and base cause", err)
	}
	assertIssue909ErrorRedacted(t, err, []string{apiKey, sentinel}, "[REDACTED]", "[REDACTED_PROMPT]")

	requestProvider, err := NewOpenAIEmbeddingProvider(OpenAIEmbeddingConfig{
		BaseURL: "https://example.invalid/v1",
		APIKey:  apiKey,
		Model:   "embed-test",
		HTTPClient: &http.Client{Transport: issue909RoundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Fatal("request error path unexpectedly performed HTTP request")
			return nil, nil
		})},
	})
	if err != nil {
		t.Fatalf("NewOpenAIEmbeddingProvider request: %v", err)
	}
	requestProvider.baseURL = "https://example.invalid/" + sentinel + "/?key=" + apiKey + "\n"
	_, err = requestProvider.Embed(ctx, []string{sentinel})
	if !errors.Is(err, ErrEmbeddingUnavailable) {
		t.Fatalf("request error = %v, want ErrEmbeddingUnavailable", err)
	}
	assertIssue909ErrorRedacted(t, err, []string{apiKey, sentinel})
}

func TestRenderMCPContentTruncatesByUTF8Boundary909(t *testing.T) {
	rawInput := []MCPContent{{Type: "text", Text: strings.Repeat("x", maxMCPToolOutputBytes+16)}}
	out := renderMCPContent(rawInput, maxMCPToolOutputBytes)
	const suffix = "\n…（结果已截断）"
	if !strings.HasSuffix(out, suffix) {
		t.Fatalf("renderMCPContent did not truncate over-limit output")
	}
	raw := renderMCPContentRaw(rawInput)
	if len(out) != maxMCPToolOutputBytes+len(suffix) || !strings.HasPrefix(out, raw[:maxMCPToolOutputBytes]) {
		t.Fatalf("truncated length = %d, want %d with exact prefix", len(out), maxMCPToolOutputBytes+len(suffix))
	}

	multibyte := []MCPContent{{Type: "text", Text: strings.Repeat("x", maxMCPToolOutputBytes-1) + "界" + strings.Repeat("y", 32)}}
	cut := renderMCPContent(multibyte, maxMCPToolOutputBytes)
	if !strings.HasSuffix(cut, suffix) {
		t.Fatal("multibyte output not truncated")
	}
	if !utf8.ValidString(cut) || strings.ContainsRune(cut, utf8.RuneError) {
		t.Fatalf("truncation produced invalid UTF-8: %q", cut[len(cut)-16:])
	}
	if strings.Contains(cut, "界") {
		t.Fatalf("truncation split/corrupted multibyte rune across boundary: %q", cut[len(cut)-16:])
	}
	if len(cut) > maxMCPToolOutputBytes+len(suffix) {
		t.Fatalf("multibyte truncated length = %d exceeds limit+suffix %d", len(cut), maxMCPToolOutputBytes+len(suffix))
	}
}

type issue909StaticMCPTransport struct {
	result RawMessage
}

func (t issue909StaticMCPTransport) Start(context.Context, *MCPClient) error { return nil }

func (t issue909StaticMCPTransport) RoundTrip(_ context.Context, req rpcRequest, _ []byte, _ bool) (RawMessage, error) {
	if req.Method == "tools/call" {
		return t.result, nil
	}
	return RawMessage("null"), nil
}

func (t issue909StaticMCPTransport) Close() error { return nil }

func newIssue909MCPClientWithResult(cfg MCPConfig, result RawMessage) *MCPClient {
	initSem := make(chan struct{}, 1)
	initSem <- struct{}{}
	return &MCPClient{
		name:            "srv",
		cfg:             MCPConfig{Name: "srv", Timeout: time.Second},
		redactor:        newMCPRedactor(cfg),
		resourceLimits:  defaultMCPLimits(),
		transport:       issue909StaticMCPTransport{result: result},
		initialized:     true,
		everInitialized: true,
		initSem:         initSem,
		lifeCtx:         context.Background(),
	}
}

func issue909MCPBoundaryResult(t *testing.T, form, field string, isError bool) RawMessage {
	t.Helper()
	const leakPrefix = 3
	item := map[string]any{}
	switch field {
	case "text":
		pad := maxMCPToolOutputBytes - leakPrefix
		if pad <= 0 {
			t.Fatal("invalid text boundary")
		}
		item["type"] = "text"
		item["text"] = strings.Repeat("A", pad) + form
	case "type":
		pad := maxMCPToolOutputBytes - leakPrefix - len("[")
		if pad <= 0 {
			t.Fatal("invalid type boundary")
		}
		item["type"] = strings.Repeat("x", pad) + form
	default:
		t.Fatalf("unknown boundary field %q", field)
	}
	result := map[string]any{"content": []any{item}}
	if isError {
		result["isError"] = true
	}
	raw, err := jsonx.Marshal(result)
	if err != nil {
		t.Fatalf("marshal boundary result: %v", err)
	}
	return RawMessage(raw)
}

func TestMCPCallToolAllCategoriesRawSlashVariantsAndBoundary909(t *testing.T) {
	const (
		headerSecret = "HEADER SECRET/909+<&>"
		envSecret    = "ENV SECRET/909+<&>"
		argSecret    = "ARG SECRET/909+<&>"
		querySecret  = "QUERY SECRET/909+<&>"
	)
	cfg := MCPConfig{
		Name:    "srv",
		URL:     "https://example.invalid/mcp?access_token=" + url.QueryEscape(querySecret),
		Headers: map[string]string{"X-Header-Token": headerSecret},
		Env:     map[string]string{"ENV_TOKEN": envSecret},
		Args:    []string{"--api-key", argSecret},
	}
	categories := []struct {
		name   string
		secret string
	}{
		{name: "header", secret: headerSecret},
		{name: "env", secret: envSecret},
		{name: "arg", secret: argSecret},
		{name: "query", secret: querySecret},
	}
	type namedForm struct {
		category string
		form     issue909EncodedURLForm
	}
	var allForms []namedForm
	for _, category := range categories {
		for _, form := range issue909URLForms(category.secret) {
			allForms = append(allForms, namedForm{category: category.name, form: form})
		}
	}
	echoValues := make([]string, 0, len(allForms))
	for _, item := range allForms {
		echoValues = append(echoValues, item.form.value)
	}
	echoText := strings.Join(echoValues, " ")

	ctx := context.Background()
	for _, isError := range []bool{false, true} {
		name := "success"
		if isError {
			name = "error"
		}
		t.Run("calltool_"+name, func(t *testing.T) {
			result := map[string]any{
				"content": []any{map[string]any{"type": "text", "text": echoText}},
				"isError": isError,
			}
			raw, err := jsonx.Marshal(result)
			if err != nil {
				t.Fatalf("marshal result: %v", err)
			}
			client := newIssue909MCPClientWithResult(cfg, RawMessage(raw))
			out, err := client.CallTool(ctx, "echo", nil)
			if isError {
				if !errors.Is(err, ErrMCPToolError) {
					t.Fatalf("error type = %v, want ErrMCPToolError", err)
				}
			} else if err != nil {
				t.Fatalf("CallTool: %v", err)
			}
			for _, secret := range []string{headerSecret, envSecret, argSecret, querySecret} {
				if strings.Contains(out, secret) {
					t.Fatalf("CallTool output leaked raw secret %q: %q", secret, out)
				}
				if err != nil && strings.Contains(err.Error(), secret) {
					t.Fatalf("CallTool error leaked raw secret %q: %v", secret, err)
				}
			}
			for _, item := range allForms {
				if strings.Contains(out, item.form.value) {
					t.Fatalf("CallTool output leaked %s %s form: %q", item.category, item.form.name, out)
				}
				if err != nil && strings.Contains(err.Error(), item.form.value) {
					t.Fatalf("CallTool error leaked %s %s form: %v", item.category, item.form.name, err)
				}
			}
			if !strings.Contains(out, "[REDACTED]") {
				t.Fatalf("CallTool output missing redaction marker: %q", out)
			}
		})
	}

	for _, item := range allForms {
		for _, field := range []string{"text", "type"} {
			for _, isError := range []bool{false, true} {
				t.Run("boundary/"+item.category+"/"+item.form.name+"/"+field+"/error="+fmt.Sprintf("%t", isError), func(t *testing.T) {
					client := newIssue909MCPClientWithResult(cfg, issue909MCPBoundaryResult(t, item.form.value, field, isError))
					out, err := client.CallTool(ctx, "echo", nil)
					if isError {
						if !errors.Is(err, ErrMCPToolError) {
							t.Fatalf("error type = %v, want ErrMCPToolError", err)
						}
					} else if err != nil {
						t.Fatalf("CallTool: %v", err)
					}
					if !strings.Contains(out, "结果已截断") {
						t.Fatalf("output not truncated: len=%d", len(out))
					}
					prefix := item.form.value[:min(4, len(item.form.value))]
					if strings.Contains(out, item.form.value) || strings.Contains(out, prefix) {
						t.Fatalf("truncation leaked %s %s prefix %q: tail=%q", item.category, item.form.name, prefix, out[max(0, len(out)-80):])
					}
					if err != nil && (strings.Contains(err.Error(), item.form.value) || strings.Contains(err.Error(), prefix)) {
						t.Fatalf("error text leaked prefix %q: %v", prefix, err)
					}
				})
			}
		}
	}
}

func TestMCPCallToolTruncationBoundaryDoesNotLeakSecretPrefix909(t *testing.T) {
	const (
		secret     = "TOP-SECRET-909"
		leakPrefix = 3
		offsetPad  = "QQQQ"
	)
	if len(secret) <= leakPrefix {
		t.Fatalf("test secret %q must exceed leak prefix %d", secret, leakPrefix)
	}
	prefixLen := func(item MCPContent) int {
		raw, err := jsonx.Marshal(item)
		if err != nil {
			t.Fatalf("marshal prefix item: %v", err)
		}
		idx := strings.Index(string(raw), offsetPad)
		if idx < 0 {
			t.Fatalf("marker not found in %s", raw)
		}
		return len("["+item.Type+"] ") + idx
	}
	padFor := func(prefix int) int {
		n := maxMCPToolOutputBytes - leakPrefix - prefix
		if n <= 0 {
			t.Fatalf("invalid boundary padding for prefix %d", prefix)
		}
		return n
	}
	boundaryText := strings.Repeat("A", padFor(0)) + secret
	dataPrefix := prefixLen(MCPContent{Type: "image", Data: offsetPad})
	boundaryData := strings.Repeat("A", padFor(dataPrefix)) + secret
	mimePrefix := prefixLen(MCPContent{Type: "image", MIMEType: offsetPad})
	boundaryMIME := strings.Repeat("A", padFor(mimePrefix)) + secret
	typePrefix := len("[")
	boundaryType := strings.Repeat("x", padFor(typePrefix)) + secret

	client, _, _ := startIssue585MCPClient(t, MCPConfig{
		Headers: map[string]string{"Authorization": "Bearer " + secret},
	}, func(w http.ResponseWriter, r *http.Request, id int64, method string, params map[string]any) {
		if method != "tools/call" {
			writeMCPJSONRPC(w, id, nil, map[string]any{"code": -32601, "message": "unknown method"})
			return
		}
		name, _ := params["name"].(string)
		switch name {
		case "text":
			writeMCPJSONRPC(w, id, map[string]any{
				"content": []any{map[string]any{"type": "text", "text": boundaryText}},
			}, nil)
		case "data":
			writeMCPJSONRPC(w, id, map[string]any{
				"content": []any{map[string]any{"type": "image", "mimeType": "image/png", "data": boundaryData}},
			}, nil)
		case "mime":
			writeMCPJSONRPC(w, id, map[string]any{
				"content": []any{map[string]any{"type": "image", "mimeType": boundaryMIME}},
			}, nil)
		case "type":
			writeMCPJSONRPC(w, id, map[string]any{
				"content": []any{map[string]any{"type": boundaryType}},
			}, nil)
		case "error":
			writeMCPJSONRPC(w, id, map[string]any{
				"content": []any{map[string]any{"type": "text", "text": boundaryText}},
				"isError": true,
			}, nil)
		default:
			writeMCPJSONRPC(w, id, nil, map[string]any{"code": -32602, "message": "unknown tool"})
		}
	})

	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		isError bool
	}{
		{name: "text"},
		{name: "data"},
		{name: "mime"},
		{name: "type"},
		{name: "error", isError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := client.CallTool(ctx, tc.name, nil)
			if tc.isError {
				if !errors.Is(err, ErrMCPToolError) {
					t.Fatalf("error output type = %v, want ErrMCPToolError", err)
				}
			} else if err != nil {
				t.Fatalf("CallTool: %v", err)
			}
			if !strings.Contains(out, "结果已截断") {
				t.Fatalf("output not truncated: len=%d tail=%q", len(out), out[max(0, len(out)-80):])
			}
			if strings.Contains(out, secret) || strings.Contains(out, secret[:leakPrefix]) {
				t.Fatalf("truncation leaked secret/prefix %q: tail=%q", secret[:leakPrefix], out[max(0, len(out)-80):])
			}
			if err != nil && (strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), secret[:leakPrefix])) {
				t.Fatalf("error text leaked secret/prefix: %v", err)
			}
		})
	}
}
