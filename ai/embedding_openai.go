package ai

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

const (
	defaultOpenAIEmbeddingBaseURL = "https://api.openai.com/v1"
	defaultOpenAIEmbeddingTimeout = 30 * time.Second
)

// OpenAIEmbeddingConfig 是 OpenAI 兼容 /embeddings 端点的配置。
type OpenAIEmbeddingConfig struct {
	// BaseURL 是兼容端点前缀；空值使用 https://api.openai.com/v1。
	BaseURL string
	// APIKey 通过 Authorization: Bearer 发送；不会出现在错误/日志中。
	APIKey string
	// Model 是嵌入模型名（必填）。
	Model string
	// Dimension 是期望向量维度；0 表示由首次响应推断。
	Dimension int
	// Timeout 是单次请求超时，默认 30s。
	Timeout time.Duration
	// HTTPClient 可用于测试注入；为空时按 Timeout 构造。
	HTTPClient *http.Client
}

// OpenAIEmbeddingProvider 是 OpenAI 兼容 Embeddings API 客户端。
//
// 只有调用 Embed 时才访问网络；构造函数不做任何连接。
type OpenAIEmbeddingProvider struct {
	baseURL   string
	apiKey    string
	model     string
	client    *http.Client
	mu        sync.RWMutex
	dimension int
}

// NewOpenAIEmbeddingProvider 校验配置并创建提供方。
func NewOpenAIEmbeddingProvider(cfg OpenAIEmbeddingConfig) (*OpenAIEmbeddingProvider, error) {
	base := strings.TrimSpace(cfg.BaseURL)
	if base == "" {
		base = defaultOpenAIEmbeddingBaseURL
	}
	u, err := url.Parse(base)
	if err != nil {
		return nil, fmt.Errorf("ai: embedding base_url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("ai: embedding base_url must be http(s), got %q", u.Scheme)
	}
	if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		return nil, fmt.Errorf("ai: embedding base_url must use https unless it is loopback: %s", base)
	}
	if u.Host == "" {
		return nil, errors.New("ai: embedding base_url has no host")
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		return nil, errors.New("ai: embedding model is required")
	}
	if cfg.Dimension < 0 || cfg.Dimension > maxEmbeddingDimension {
		return nil, fmt.Errorf("ai: embedding dimension must be in [0, %d], got %d", maxEmbeddingDimension, cfg.Dimension)
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultOpenAIEmbeddingTimeout
	}
	client := cfg.HTTPClient
	if client == nil {
		client = newEndpointHTTPClient(timeout, false)
	}
	return &OpenAIEmbeddingProvider{
		baseURL:   strings.TrimRight(base, "/"),
		apiKey:    strings.TrimSpace(cfg.APIKey),
		model:     model,
		client:    client,
		dimension: cfg.Dimension,
	}, nil
}

// ModelInfo 实现 EmbeddingProvider。
func (p *OpenAIEmbeddingProvider) ModelInfo() EmbeddingModelInfo {
	if p == nil {
		return EmbeddingModelInfo{Provider: "openai"}
	}
	p.mu.RLock()
	dim := p.dimension
	p.mu.RUnlock()
	return EmbeddingModelInfo{Provider: "openai", Model: p.model, Dimension: dim}
}

// EmbeddingEnabled 报告提供方是否启用。
func (p *OpenAIEmbeddingProvider) EmbeddingEnabled() bool { return p != nil && p.client != nil }

// Embed 实现 EmbeddingProvider。
func (p *OpenAIEmbeddingProvider) Embed(ctx context.Context, texts []string) ([]EmbeddingVector, error) {
	if p == nil || p.client == nil {
		return nil, fmt.Errorf("%w: openai embedding provider is not initialized", ErrEmbeddingUnavailable)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(texts) == 0 {
		return nil, nil
	}
	if len(texts) > maxEmbeddingBatch {
		return nil, fmt.Errorf("%w: %d texts exceeds batch limit %d", ErrEmbeddingTooLarge, len(texts), maxEmbeddingBatch)
	}
	body := struct {
		Model string   `json:"model"`
		Input []string `json:"input"`
	}{
		Model: p.model,
		Input: texts,
	}
	raw, err := jsonx.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("ai: encode embedding request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/embeddings", bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("ai: embedding request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	if p.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	resp, err := p.client.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: %s", ErrEmbeddingUnavailable, p.redactInputs(err.Error(), texts))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, p.httpError(resp, texts)
	}
	var decoded struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float64 `json:"embedding"`
			Model     string    `json:"model,omitempty"`
		} `json:"data"`
		Model string `json:"model,omitempty"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error,omitempty"`
	}
	if err := decodeLimitedJSON(resp.Body, &decoded); err != nil {
		return nil, fmt.Errorf("%w: decode embedding response: %s", ErrEmbeddingUnavailable, p.redactInputs(err.Error(), texts))
	}
	if decoded.Error != nil {
		return nil, &EmbeddingError{Provider: "openai", Message: p.redactInputs(decoded.Error.Message, texts)}
	}
	if len(decoded.Data) != len(texts) {
		return nil, fmt.Errorf("%w: response returned %d embeddings for %d inputs", ErrEmbeddingInvalid, len(decoded.Data), len(texts))
	}
	sort.SliceStable(decoded.Data, func(i, j int) bool { return decoded.Data[i].Index < decoded.Data[j].Index })
	responseModel := strings.TrimSpace(decoded.Model)
	results := make([]EmbeddingVector, 0, len(decoded.Data))
	for i, item := range decoded.Data {
		if item.Index != i {
			return nil, fmt.Errorf("%w: response embedding index %d out of order (want %d)", ErrEmbeddingInvalid, item.Index, i)
		}
		model := strings.TrimSpace(item.Model)
		if model == "" {
			model = responseModel
		}
		if model == "" {
			model = p.model
		}
		results = append(results, EmbeddingVector{Vector: item.Embedding, Model: model})
	}
	info := p.ModelInfo()
	vectors, err := validateEmbeddingResults(info, texts, results, info.Dimension, p.model)
	if err != nil {
		return nil, err
	}
	if info.Dimension == 0 && len(vectors) > 0 {
		p.mu.Lock()
		if p.dimension == 0 {
			p.dimension = len(vectors[0])
		}
		p.mu.Unlock()
	}
	return results, nil
}

func (p *OpenAIEmbeddingProvider) httpError(resp *http.Response, texts []string) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	message := strings.TrimSpace(string(body))
	var decoded struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error,omitempty"`
	}
	if jsonx.Unmarshal(body, &decoded) == nil && decoded.Error != nil && decoded.Error.Message != "" {
		message = decoded.Error.Message
	}
	if message == "" {
		message = http.StatusText(resp.StatusCode)
	}
	return &EmbeddingError{Provider: "openai", Status: resp.StatusCode, Message: p.redactInputs(message, texts)}
}

func (p *OpenAIEmbeddingProvider) redactInputs(text string, texts []string) string {
	if p == nil || text == "" {
		return text
	}
	return redactPromptText(redactSecrets(text, p.apiKey), embeddingRedactionRequest(texts))
}
