package ai

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func TestOpenAIProviderStreamToolAndReasoningDeltasWhenConfigured(t *testing.T) {
	const apiKey = "sk-openai-stream-secret"
	sse := strings.Join([]string{
		`data: {"choices":[{"delta":{"reasoning_content":"think "}}]}`,
		"",
		`data: {"choices":[{"delta":{"reasoning":"more"}}]}`,
		"",
		`data: {"choices":[{"delta":{"content":"Hel"}}]}`,
		"",
		`data: {"choices":[{"delta":{"content":"lo"}}]}`,
		"",
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":"}}]}}]}`,
		"",
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"x\"}"}}]}}]}`,
		"",
		`data: {"choices":[{"delta":{"reasoning_content":" end"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":6,"total_tokens":11}}`,
		"",
		"data: [DONE]",
		"",
		"",
	}, "\n")
	var gotBody openAIRequest
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		if err := jsonx.Unmarshal(raw, &gotBody); err != nil {
			return nil, err
		}
		header := make(http.Header)
		header.Set("Content-Type", "text/event-stream")
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     header,
			Body:       io.NopCloser(&chunkReader{data: []byte(sse), size: 3}),
		}, nil
	})}
	provider, err := NewOpenAIProvider(OpenAIConfig{
		BaseURL:         "http://127.0.0.1:1/v1",
		APIKey:          apiKey,
		Model:           "default-model",
		StreamToolCalls: true,
		ReasoningEffort: "medium",
		HTTPClient:      client,
	})
	if err != nil {
		t.Fatalf("NewOpenAIProvider: %v", err)
	}
	type collected struct {
		content, reasoning string
		toolDeltas         []ToolCallDelta
		finals             []Delta
	}
	run := func(ctx context.Context, req Request) (collected, error) {
		var out collected
		var content, reasoning strings.Builder
		err := provider.Stream(ctx, req, func(d Delta) error {
			content.WriteString(d.Content)
			reasoning.WriteString(d.Reasoning)
			out.toolDeltas = append(out.toolDeltas, d.ToolCallDeltas...)
			if d.Done {
				out.finals = append(out.finals, d)
			}
			return nil
		})
		out.content = content.String()
		out.reasoning = reasoning.String()
		return out, err
	}
	req := Request{
		Model:          "override-model",
		MaxTokens:      321,
		Messages:       []Message{{Role: RoleUser, Content: "hi"}},
		ResponseFormat: &ResponseFormat{Type: "json_schema", Name: "answer", Schema: jsonx.RawMessage(`{"type":"object"}`), Strict: true},
		Reasoning:      &ReasoningConfig{Effort: "high"},
	}
	got, err := run(context.Background(), req)
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if got.content != "Hello" || got.reasoning != "think more end" {
		t.Fatalf("content/reasoning = %q/%q", got.content, got.reasoning)
	}
	if len(got.finals) != 1 {
		t.Fatalf("final deltas = %+v", got.finals)
	}
	final := got.finals[0]
	if !final.Done || final.Usage == nil || final.Usage.PromptTokens != 5 || final.Usage.CompletionTokens != 6 || final.Usage.TotalTokens != 11 {
		t.Fatalf("final = %+v", final)
	}
	if len(final.ToolCalls) != 1 || final.ToolCalls[0].ID != "call_1" || final.ToolCalls[0].Name != "lookup" || string(final.ToolCalls[0].Arguments) != `{"q":"x"}` {
		t.Fatalf("final tool calls = %+v", final.ToolCalls)
	}
	var assembled strings.Builder
	sawStart := false
	for _, d := range got.toolDeltas {
		if d.ID == "call_1" && d.Name == "lookup" {
			sawStart = true
		}
		assembled.WriteString(d.Arguments)
	}
	if !sawStart || assembled.String() != `{"q":"x"}` {
		t.Fatalf("tool deltas = %+v (args=%q)", got.toolDeltas, assembled.String())
	}
	if gotBody.Model != "override-model" || gotBody.MaxTokens != 321 || !gotBody.Stream {
		t.Fatalf("request = %+v", gotBody)
	}
	if gotBody.ReasoningEffort != "high" {
		t.Fatalf("reasoning_effort = %q, want request override high", gotBody.ReasoningEffort)
	}
	if gotBody.ResponseFormat == nil || gotBody.ResponseFormat.Type != "json_schema" || gotBody.ResponseFormat.JSONSchema == nil ||
		gotBody.ResponseFormat.JSONSchema.Name != "answer" || !gotBody.ResponseFormat.JSONSchema.Strict || string(gotBody.ResponseFormat.JSONSchema.Schema) != `{"type":"object"}` {
		t.Fatalf("response_format = %+v", gotBody.ResponseFormat)
	}

	// 默认配置（StreamToolCalls=false）保持旧行为：不发送工具增量，但最终 ToolCalls 完整。
	defaultProvider, err := NewOpenAIProvider(OpenAIConfig{BaseURL: "http://127.0.0.1:1/v1", Model: "default-model", HTTPClient: client})
	if err != nil {
		t.Fatalf("NewOpenAIProvider default: %v", err)
	}
	var defaultDeltas []ToolCallDelta
	var defaultFinal []Delta
	err = defaultProvider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(d Delta) error {
		defaultDeltas = append(defaultDeltas, d.ToolCallDeltas...)
		if d.Done {
			defaultFinal = append(defaultFinal, d)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Stream default: %v", err)
	}
	if len(defaultDeltas) != 0 {
		t.Fatalf("default provider emitted tool deltas: %+v", defaultDeltas)
	}
	if len(defaultFinal) != 1 || len(defaultFinal[0].ToolCalls) != 1 || string(defaultFinal[0].ToolCalls[0].Arguments) != `{"q":"x"}` {
		t.Fatalf("default final = %+v", defaultFinal)
	}
}

func TestOpenAIProviderRequestEncodingMultimodalValidation(t *testing.T) {
	const apiKey = "sk-openai-multimodal-secret"
	var (
		mu       sync.Mutex
		lastRaw  string
		hitCount atomic.Int32
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitCount.Add(1)
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		lastRaw = string(raw)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"m","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"total_tokens":1}}`)
	}))
	t.Cleanup(server.Close)
	provider, err := NewOpenAIProvider(OpenAIConfig{
		BaseURL:       server.URL + "/v1",
		APIKey:        apiKey,
		Model:         "m",
		ContentLimits: &ContentLimits{MaxImageBytes: 1024, MaxAudioBytes: 1024, MaxFileBytes: 1024},
	})
	if err != nil {
		t.Fatalf("NewOpenAIProvider: %v", err)
	}
	imageData := []byte("PNG-DATA-IMAGE")
	audioData := []byte("MP3-DATA-AUDIO")
	fileData := []byte("PDF-DATA-FILE")
	imagePart, err := NewMediaPart(PartImage, imageData, "image/png", "a.png")
	if err != nil {
		t.Fatalf("NewMediaPart image: %v", err)
	}
	audioPart, err := NewMediaPart(PartAudio, audioData, "audio/mpeg", "a.mp3")
	if err != nil {
		t.Fatalf("NewMediaPart audio: %v", err)
	}
	filePart, err := NewMediaPart(PartFile, fileData, "application/pdf", "a.pdf")
	if err != nil {
		t.Fatalf("NewMediaPart file: %v", err)
	}
	req := Request{
		Messages: []Message{{Role: RoleUser, Content: "analyze", Parts: []ContentPart{imagePart, audioPart, filePart}}},
	}
	if _, err := provider.Chat(context.Background(), req); err != nil {
		t.Fatalf("Chat multimodal: %v", err)
	}
	mu.Lock()
	raw := lastRaw
	mu.Unlock()
	var body struct {
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type     string `json:"type"`
				Text     string `json:"text,omitempty"`
				ImageURL *struct {
					URL string `json:"url"`
				} `json:"image_url,omitempty"`
				InputAudio *struct {
					Data   string `json:"data"`
					Format string `json:"format"`
				} `json:"input_audio,omitempty"`
				File *struct {
					FileName string `json:"filename"`
					FileData string `json:"file_data"`
				} `json:"file,omitempty"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := jsonx.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatalf("decode openai multimodal request: %v (%s)", err, raw)
	}
	if len(body.Messages) != 1 || len(body.Messages[0].Content) != 4 {
		t.Fatalf("messages = %+v", body.Messages)
	}
	parts := body.Messages[0].Content
	if parts[0].Type != "text" || parts[0].Text != "analyze" {
		t.Fatalf("text part = %+v", parts[0])
	}
	wantImageURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(imageData)
	if parts[1].Type != "image_url" || parts[1].ImageURL == nil || parts[1].ImageURL.URL != wantImageURL {
		t.Fatalf("image part = %+v", parts[1])
	}
	if parts[2].Type != "input_audio" || parts[2].InputAudio == nil || parts[2].InputAudio.Format != "mp3" ||
		parts[2].InputAudio.Data != base64.StdEncoding.EncodeToString(audioData) {
		t.Fatalf("audio part = %+v", parts[2])
	}
	if parts[3].Type != "file" || parts[3].File == nil || parts[3].File.FileName != "a.pdf" ||
		parts[3].File.FileData != "data:application/pdf;base64,"+base64.StdEncoding.EncodeToString(fileData) {
		t.Fatalf("file part = %+v", parts[3])
	}

	// URL-only image 可编码；URL-only audio/file 返回可操作错误且不触达服务器。
	urlImage := Request{Messages: []Message{{Role: RoleUser, Content: "see", Parts: []ContentPart{{
		Type: PartImage, URL: "https://example.com/a.png", MIME: "image/png", MediaHash: strings.Repeat("a", 64),
	}}}}}
	if _, err := provider.Chat(context.Background(), urlImage); err != nil {
		t.Fatalf("Chat url image: %v", err)
	}
	mu.Lock()
	rawImage := lastRaw
	mu.Unlock()
	if !strings.Contains(rawImage, `"type":"image_url"`) || !strings.Contains(rawImage, "https://example.com/a.png") {
		t.Fatalf("url image request = %s", rawImage)
	}
	hits := hitCount.Load()
	urlAudio := Request{Messages: []Message{{Role: RoleUser, Content: "listen", Parts: []ContentPart{{
		Type: PartAudio, URL: "https://example.com/a.mp3", MIME: "audio/mpeg", MediaHash: strings.Repeat("b", 64),
	}}}}}
	if _, err := provider.Chat(context.Background(), urlAudio); !errors.Is(err, ErrMediaReferenceMissing) {
		t.Fatalf("url audio error = %v, want ErrMediaReferenceMissing", err)
	}
	urlFile := Request{Messages: []Message{{Role: RoleUser, Content: "read", Parts: []ContentPart{{
		Type: PartFile, URL: "https://example.com/a.pdf", MIME: "application/pdf", MediaHash: strings.Repeat("c", 64),
	}}}}}
	if _, err := provider.Chat(context.Background(), urlFile); !errors.Is(err, ErrMediaReferenceMissing) {
		t.Fatalf("url file error = %v, want ErrMediaReferenceMissing", err)
	}
	// 不支持音频格式（ogg）在请求前返回 CapabilityError。
	oggPart, err := NewMediaPart(PartAudio, audioData, "audio/ogg", "a.ogg")
	if err != nil {
		t.Fatalf("NewMediaPart ogg: %v", err)
	}
	oggReq := Request{Messages: []Message{{Role: RoleUser, Content: "listen", Parts: []ContentPart{oggPart}}}}
	if _, err := provider.Chat(context.Background(), oggReq); !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatalf("ogg audio error = %v, want ErrUnsupportedCapability", err)
	}
	// 大小限制在请求前失败。
	oversizeImage := Request{Messages: []Message{{Role: RoleUser, Content: "big", Parts: []ContentPart{{
		Type: PartImage, MIME: "image/png", MediaHash: strings.Repeat("d", 64), Size: 2048,
	}}}}}
	if _, err := provider.Chat(context.Background(), oversizeImage); !errors.Is(err, ErrContentTooLarge) {
		t.Fatalf("oversize image error = %v, want ErrContentTooLarge", err)
	}
	if hitCount.Load() != hits {
		t.Fatalf("invalid media requests reached server: before=%d after=%d", hits, hitCount.Load())
	}
}

func TestOpenAIProviderEmbeddingsAndModelListing(t *testing.T) {
	const apiKey = "sk-openai-extras-secret"
	var (
		mu           sync.Mutex
		modelMethod  string
		modelAuth    string
		embedRequest struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		embedAuth string
		embedHit  atomic.Int32
		failMode  atomic.Int32
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			mu.Lock()
			modelMethod = r.Method
			modelAuth = r.Header.Get("Authorization")
			mu.Unlock()
			if failMode.Load() == 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":{"message":"invalid key `+apiKey+`"}}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"id":"m2","created":1700000000},{"id":"m1","created":1700000100},{"id":""}]}`)
		case "/v1/embeddings":
			embedHit.Add(1)
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			_ = jsonx.Unmarshal(raw, &embedRequest)
			embedAuth = r.Header.Get("Authorization")
			mu.Unlock()
			switch failMode.Load() {
			case 1:
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":{"message":"invalid key `+apiKey+`"}}`)
			case 2:
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"model":"embed-model","data":[{"index":0,"embedding":[1,2],"model":"embed-model"}]}`)
			default:
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"model":"embed-model","data":[
					{"index":1,"embedding":[3,4],"model":"embed-model"},
					{"index":0,"embedding":[1,2],"model":"embed-model"}
				]}`)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	provider, err := NewOpenAIProvider(OpenAIConfig{
		BaseURL:        server.URL + "/v1",
		APIKey:         apiKey,
		Model:          "chat-model",
		EmbeddingModel: "embed-model",
	})
	if err != nil {
		t.Fatalf("NewOpenAIProvider: %v", err)
	}
	models, err := ListModels(context.Background(), provider)
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if modelMethod != http.MethodGet || modelAuth != "Bearer "+apiKey {
		t.Fatalf("models request = method %q auth %q", modelMethod, modelAuth)
	}
	if len(models) != 2 || models[0].ID != "m1" || models[1].ID != "m2" || models[0].Provider != "openai" ||
		models[0].CreatedAt != time.Unix(1700000100, 0).UTC() {
		t.Fatalf("models = %+v", models)
	}
	// 重复调用排序确定。
	modelsAgain, err := ListModels(context.Background(), provider)
	if err != nil || len(modelsAgain) != 2 || modelsAgain[0].ID != "m1" || modelsAgain[1].ID != "m2" {
		t.Fatalf("models again = %+v, %v", modelsAgain, err)
	}
	emb, err := EmbedTexts(context.Background(), provider, EmbedTextsRequest{Inputs: []string{"alpha", "beta"}})
	if err != nil {
		t.Fatalf("EmbedTexts: %v", err)
	}
	if embedAuth != "Bearer "+apiKey || embedRequest.Model != "embed-model" || len(embedRequest.Input) != 2 ||
		embedRequest.Input[0] != "alpha" || embedRequest.Input[1] != "beta" {
		t.Fatalf("embedding request = auth %q body %+v", embedAuth, embedRequest)
	}
	if emb.Model != "embed-model" || len(emb.Vectors) != 2 || emb.Vectors[0].Vector[0] != 1 || emb.Vectors[0].Vector[1] != 2 ||
		emb.Vectors[1].Vector[0] != 3 || emb.Vectors[1].Vector[1] != 4 || emb.Vectors[0].Model != "embed-model" {
		t.Fatalf("embeddings = %+v", emb)
	}
	// 维度不匹配。
	failMode.Store(2)
	if _, err := EmbedTexts(context.Background(), provider, EmbedTextsRequest{Inputs: []string{"alpha", "beta"}}); !errors.Is(err, ErrEmbeddingInvalid) {
		t.Fatalf("count mismatch error = %v, want ErrEmbeddingInvalid", err)
	}
	// 认证错误映射并脱敏 API key。
	failMode.Store(1)
	_, err = ListModels(context.Background(), provider)
	var providerErr *ProviderError
	if !errors.As(err, &providerErr) || providerErr.Status != http.StatusUnauthorized || strings.Contains(err.Error(), apiKey) {
		t.Fatalf("models 401 error = %+v (%v)", providerErr, err)
	}
	if _, err := EmbedTexts(context.Background(), provider, EmbedTextsRequest{Inputs: []string{"alpha"}}); !errors.As(err, &providerErr) || providerErr.Status != http.StatusUnauthorized || strings.Contains(err.Error(), apiKey) {
		t.Fatalf("embedding 401 error = %+v (%v)", providerErr, err)
	}
	// 缺少嵌入模型在请求前失败。
	noEmbedModel, err := NewOpenAIProvider(OpenAIConfig{BaseURL: server.URL + "/v1", Model: "chat-model"})
	if err != nil {
		t.Fatalf("NewOpenAIProvider no embedding model: %v", err)
	}
	beforeEmbedHits := embedHit.Load()
	if _, err := noEmbedModel.EmbedTexts(context.Background(), EmbedTextsRequest{Inputs: []string{"x"}}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("missing embedding model error = %v", err)
	}
	if embedHit.Load() != beforeEmbedHits {
		t.Fatal("missing embedding model request reached server")
	}
}

func TestOpenAIProviderSSEFragmentationMultilineCRLFAndUsageOnly(t *testing.T) {
	body := strings.Join([]string{
		": comment",
		"event: message",
		"id: 1",
		"retry: 1000",
		"data: {\"choices\":[",
		"data: {\"delta\":{\"content\":\"split\"}}]}",
		"",
		"data: {\"choices\":[{\"delta\":{}}]}",
		"",
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":2,\"total_tokens\":3}}",
		"",
		"data: [DONE]",
		"",
		"",
	}, "\r\n")
	type runResult struct {
		content string
		finals  []Delta
		err     error
	}
	run := func(chunkSize int) runResult {
		var out runResult
		var content strings.Builder
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			header := make(http.Header)
			header.Set("Content-Type", "text/event-stream; charset=utf-8")
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     header,
				Body:       io.NopCloser(&chunkReader{data: []byte(body), size: chunkSize}),
			}, nil
		})}
		provider, err := NewOpenAIProvider(OpenAIConfig{BaseURL: "http://127.0.0.1:1/v1", Model: "m", HTTPClient: client})
		if err != nil {
			out.err = err
			return out
		}
		out.err = provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(d Delta) error {
			content.WriteString(d.Content)
			if d.Done {
				out.finals = append(out.finals, d)
			}
			return nil
		})
		out.content = content.String()
		return out
	}
	whole := run(len(body))
	for _, size := range []int{1, 2, 3, 7, 13} {
		fragmented := run(size)
		if whole.err != nil || fragmented.err != nil {
			t.Fatalf("chunk %d: whole err=%v fragmented err=%v", size, whole.err, fragmented.err)
		}
		if fragmented.content != "split" || fragmented.content != whole.content {
			t.Fatalf("chunk %d content = %q", size, fragmented.content)
		}
		if len(fragmented.finals) != len(whole.finals) || len(fragmented.finals) != 1 {
			t.Fatalf("chunk %d finals = %+v", size, fragmented.finals)
		}
		final := fragmented.finals[0]
		if !final.Done || final.Usage == nil || final.Usage.TotalTokens != 3 {
			t.Fatalf("chunk %d final = %+v", size, final)
		}
	}
}

func TestOpenAIProviderFaultsCancelBodyCloseAndNoGoroutineLeak(t *testing.T) {
	sseSuccess := "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n"
	sseMalformed := "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\ndata: {bad-json}\n\n"
	sseToolFinal := "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"function\":{\"name\":\"tool\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n"
	newProvider := func(transport http.RoundTripper) *OpenAIProvider {
		provider, err := NewOpenAIProvider(OpenAIConfig{BaseURL: "http://127.0.0.1:1/v1", Model: "m", HTTPClient: &http.Client{Transport: transport}})
		if err != nil {
			t.Fatalf("NewOpenAIProvider: %v", err)
		}
		return provider
	}

	// 回调错误/畸形流/连接重置：响应体必须关闭，错误可识别，且不发送最终回调。
	t.Run("body closed on callback error malformed and reset", func(t *testing.T) {
		stop := errors.New("stop callback")
		body := newTrackingBody([]byte(sseSuccess))
		provider := newProvider(roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: body}, nil
		}))
		err := provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(Delta) error { return stop })
		if !errors.Is(err, stop) || !body.closed.Load() {
			t.Fatalf("callback error = %v closed=%v", err, body.closed.Load())
		}

		malformedBody := newTrackingBody([]byte(sseMalformed))
		provider = newProvider(roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: malformedBody}, nil
		}))
		var finals int
		err = provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(d Delta) error {
			if d.Done {
				finals++
			}
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "decode stream chunk") || finals != 0 || !malformedBody.closed.Load() {
			t.Fatalf("malformed stream err=%v finals=%d closed=%v", err, finals, malformedBody.closed.Load())
		}

		// 中途截断（工具调用帧不完整）不会执行/发出最终工具调用。
		partialToolBody := newTrackingBody([]byte("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"function\":{\"name\":\"tool\",\"arguments\":\"{\\\"x\\\":\"}}]}}]}\n\ndata: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"1\"}}]}}]}\n\ndata: {truncated"))
		provider = newProvider(roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: partialToolBody}, nil
		}))
		finals = 0
		err = provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(d Delta) error {
			if d.Done {
				finals++
			}
			return nil
		})
		if err == nil || finals != 0 || !partialToolBody.closed.Load() {
			t.Fatalf("truncated tool stream err=%v finals=%d closed=%v", err, finals, partialToolBody.closed.Load())
		}

		resetErr := &netOpError{err: syscall.ECONNRESET}
		provider = newProvider(roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, resetErr
		}))
		_, err = provider.Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
		if err == nil || !strings.Contains(err.Error(), "connection reset") || !IsTransientError(err) {
			t.Fatalf("connection reset error = %v transient=%v", err, IsTransientError(err))
		}
	})

	// 取消阻塞中的 body：promptly 返回 context.Canceled 并关闭 body。
	t.Run("cancel closes blocking body", func(t *testing.T) {
		entered := make(chan struct{})
		var body *trackingBody
		provider := newProvider(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			body = newBlockingTrackingBody(make(chan struct{}), r.Context().Done())
			close(entered)
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: body}, nil
		}))
		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() {
			result <- provider.Stream(ctx, Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(Delta) error { return nil })
		}()
		<-entered
		cancel()
		select {
		case err := <-result:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel error = %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Stream did not return after cancel")
		}
		if body == nil || !body.closed.Load() {
			t.Fatal("blocking response body was not closed after cancel")
		}
	})

	// 大规模流式响应：回调负责消费，Provider 不累计正文；内容完整且只依赖流式回调。
	t.Run("large response bounded streaming", func(t *testing.T) {
		const chunks = 2000
		var builder strings.Builder
		expected := sha256.New()
		chunkText := strings.Repeat("x", 1024)
		for range chunks {
			_, _ = expected.Write([]byte(chunkText))
			builder.WriteString("data: {\"choices\":[{\"delta\":{\"content\":\"")
			builder.WriteString(chunkText)
			builder.WriteString("\"}}]}\n\n")
		}
		builder.WriteString("data: [DONE]\n\n")
		body := newTrackingBody([]byte(builder.String()))
		provider := newProvider(roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: body}, nil
		}))
		got := sha256.New()
		deltas := 0
		var finals int
		err := provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(d Delta) error {
			if d.Content != "" {
				deltas++
				got.Write([]byte(d.Content))
			}
			if d.Done {
				finals++
			}
			return nil
		})
		if err != nil || deltas != chunks || finals != 1 || !body.closed.Load() {
			t.Fatalf("large stream err=%v deltas=%d finals=%d closed=%v", err, deltas, finals, body.closed.Load())
		}
		if hex.EncodeToString(got.Sum(nil)) != hex.EncodeToString(expected.Sum(nil)) {
			t.Fatal("large stream content digest mismatch")
		}
	})

	// 多次成功/失败/取消后无 goroutine 泄漏且所有 body 均关闭。
	t.Run("no goroutine leak and concurrent streams", func(t *testing.T) {
		baseline := runtime.NumGoroutine()
		var bodies []*trackingBody
		var bodiesMu sync.Mutex
		provider := newProvider(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			body := newTrackingBody([]byte(sseSuccess))
			if bytes.Contains(raw, []byte("malformed")) {
				body = newTrackingBody([]byte(sseMalformed))
			} else if bytes.Contains(raw, []byte("tool")) {
				body = newTrackingBody([]byte(sseToolFinal))
			}
			bodiesMu.Lock()
			bodies = append(bodies, body)
			bodiesMu.Unlock()
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: body}, nil
		}))
		for i := range 40 {
			switch i % 4 {
			case 0:
				if err := provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "ok"}}}, func(Delta) error { return nil }); err != nil {
					t.Fatalf("sequential stream %d: %v", i, err)
				}
			case 1:
				stop := errors.New("stop")
				if err := provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "ok"}}}, func(Delta) error { return stop }); !errors.Is(err, stop) {
					t.Fatalf("sequential stop %d: %v", i, err)
				}
			case 2:
				if err := provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "malformed"}}}, func(Delta) error { return nil }); err == nil {
					t.Fatalf("sequential malformed %d accepted", i)
				}
			case 3:
				// 该 fixture 的 tool 帧是 SSE，Chat 解码 JSON 失败属预期；只要求不挂起。
				_, _ = provider.Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "tool"}}})
			}
		}
		// 并发共享同一 Provider 实例（-race 验证无共享可变状态），并并发取消其中一部分。
		const workers = 16
		var wg sync.WaitGroup
		errCh := make(chan error, workers)
		barrier := make(chan struct{})
		for i := range workers {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-barrier
				if i%3 == 0 {
					ctx, cancel := context.WithCancel(context.Background())
					cancel()
					err := provider.Stream(ctx, Request{Messages: []Message{{Role: RoleUser, Content: "ok"}}}, func(Delta) error { return nil })
					if !errors.Is(err, context.Canceled) {
						errCh <- err
					}
					return
				}
				var content strings.Builder
				err := provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "ok"}}}, func(d Delta) error {
					content.WriteString(d.Content)
					return nil
				})
				if err != nil || content.String() != "ok" {
					errCh <- errors.New("concurrent stream mismatch")
				}
			}(i)
		}
		close(barrier)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("concurrent stream: %v", err)
		}
		bodiesMu.Lock()
		allBodies := append([]*trackingBody(nil), bodies...)
		bodiesMu.Unlock()
		for i, body := range allBodies {
			if !body.closed.Load() {
				t.Fatalf("body %d not closed", i)
			}
		}
		// 等所有测试 goroutine 已 Join；若实现泄漏后台 goroutine 会高于基线。
		deadline := time.Now().Add(2 * time.Second)
		for runtime.NumGoroutine() > baseline && time.Now().Before(deadline) {
			runtime.Gosched()
		}
		if after := runtime.NumGoroutine(); after > baseline {
			t.Fatalf("goroutines leaked: before=%d after=%d", baseline, after)
		}
	})
}

type netOpError struct {
	err error
}

func (e *netOpError) Error() string   { return "read tcp: " + e.err.Error() }
func (e *netOpError) Timeout() bool   { return false }
func (e *netOpError) Temporary() bool { return false }
func (e *netOpError) Unwrap() error   { return e.err }
