package ai

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
)

const (
	maxEmbeddingDimension     = 8192
	maxEmbeddingBatch         = 128
	defaultEmbeddingDimension = 64
	defaultEmbeddingBatchSize = 32
	fakeEmbeddingModel        = "fake-hash-v1"
)

var (
	// ErrEmbeddingDisabled 表示嵌入模式被禁用（no-embedding）。
	ErrEmbeddingDisabled = errors.New("ai: embedding is disabled")
	// ErrEmbeddingUnavailable 表示嵌入提供方不可用或调用失败。
	ErrEmbeddingUnavailable = errors.New("ai: embedding provider is unavailable")
	// ErrEmbeddingDimension 表示向量维度与配置或索引不一致。
	ErrEmbeddingDimension = errors.New("ai: embedding dimension mismatch")
	// ErrEmbeddingModel 表示嵌入模型元数据不一致。
	ErrEmbeddingModel = errors.New("ai: embedding model mismatch")
	// ErrEmbeddingInvalid 表示嵌入向量非法（空、NaN/Inf 或长度越界）。
	ErrEmbeddingInvalid = errors.New("ai: embedding vector is invalid")
	// ErrEmbeddingTooLarge 表示嵌入批大小超过上限。
	ErrEmbeddingTooLarge = errors.New("ai: embedding input exceeds limit")
)

// EmbeddingModelInfo 是嵌入提供方的模型元数据。
type EmbeddingModelInfo struct {
	Provider  string `json:"provider,omitempty"`
	Model     string `json:"model"`
	Dimension int    `json:"dimension"`
}

// EmbeddingVector 是单条文本的嵌入结果。
type EmbeddingVector struct {
	Vector []float64 `json:"vector"`
	Model  string    `json:"model,omitempty"`
}

// EmbeddingProvider 是嵌入提供方抽象。
//
// 实现必须确定性返回与 texts 等长的结果（或返回错误）；不得依赖包级可变
// 状态。ModelInfo 描述模型与期望维度（Dimension 为 0 表示由首次响应推断）；
// 调用方会校验维度、有限值、模型名与批大小。
type EmbeddingProvider interface {
	ModelInfo() EmbeddingModelInfo
	Embed(ctx context.Context, texts []string) ([]EmbeddingVector, error)
}

// EmbeddingError 是嵌入提供方的可读错误；不包含 API key 等凭据。
type EmbeddingError struct {
	Provider string
	Status   int
	Message  string
}

func (e *EmbeddingError) Error() string {
	if e == nil {
		return "ai: embedding error"
	}
	if e.Status > 0 {
		return fmt.Sprintf("ai: %s embedding http %d: %s", e.Provider, e.Status, e.Message)
	}
	if e.Provider != "" {
		return fmt.Sprintf("ai: %s embedding: %s", e.Provider, e.Message)
	}
	return "ai: embedding: " + e.Message
}

// Unwrap 让 errors.Is(err, ErrEmbeddingUnavailable) 成立。
func (e *EmbeddingError) Unwrap() error { return ErrEmbeddingUnavailable }

// DisabledEmbeddingProvider 是 no-embedding 模式：调用返回 ErrEmbeddingDisabled，
// KnowledgeBase 将其视为关键词检索模式。
type DisabledEmbeddingProvider struct{}

// NewDisabledEmbeddingProvider 创建禁用嵌入的提供方。
func NewDisabledEmbeddingProvider() *DisabledEmbeddingProvider {
	return &DisabledEmbeddingProvider{}
}

// ModelInfo 实现 EmbeddingProvider。
func (p *DisabledEmbeddingProvider) ModelInfo() EmbeddingModelInfo {
	return EmbeddingModelInfo{Provider: "none"}
}

// Embed 实现 EmbeddingProvider。
func (p *DisabledEmbeddingProvider) Embed(ctx context.Context, _ []string) ([]EmbeddingVector, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, ErrEmbeddingDisabled
}

// EmbeddingEnabled 报告提供方是否启用；KnowledgeBase 用它区分 no-embedding。
func (p *DisabledEmbeddingProvider) EmbeddingEnabled() bool { return false }

// FakeEmbeddingProvider 是确定性的本地特征哈希嵌入提供方，用于测试、离线
// 演练和无需外部服务的混合检索。
//
// 算法：对分词结果做 SHA-256 特征哈希到 Dim 维、按符号累加并 L2 归一化。
// 相同文本在任意进程/平台得到完全相同的向量。
type FakeEmbeddingProvider struct {
	ModelName string
	Dim       int
}

// NewFakeEmbeddingProvider 创建确定性 fake 嵌入提供方；空模型名使用
// "fake-hash-v1"，dim <= 0 使用默认 64。
func NewFakeEmbeddingProvider(model string, dim int) *FakeEmbeddingProvider {
	model = strings.TrimSpace(model)
	if model == "" {
		model = fakeEmbeddingModel
	}
	if dim <= 0 {
		dim = defaultEmbeddingDimension
	}
	return &FakeEmbeddingProvider{ModelName: model, Dim: dim}
}

// ModelInfo 实现 EmbeddingProvider。
func (p *FakeEmbeddingProvider) ModelInfo() EmbeddingModelInfo {
	if p == nil {
		return EmbeddingModelInfo{Provider: "fake", Model: fakeEmbeddingModel, Dimension: defaultEmbeddingDimension}
	}
	model := strings.TrimSpace(p.ModelName)
	if model == "" {
		model = fakeEmbeddingModel
	}
	dim := p.Dim
	if dim <= 0 {
		dim = defaultEmbeddingDimension
	}
	return EmbeddingModelInfo{Provider: "fake", Model: model, Dimension: dim}
}

// Embed 实现 EmbeddingProvider。
func (p *FakeEmbeddingProvider) Embed(ctx context.Context, texts []string) ([]EmbeddingVector, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(texts) == 0 {
		return nil, nil
	}
	if len(texts) > maxEmbeddingBatch {
		return nil, fmt.Errorf("%w: %d texts exceeds batch limit %d", ErrEmbeddingTooLarge, len(texts), maxEmbeddingBatch)
	}
	info := p.ModelInfo()
	if info.Dimension <= 0 || info.Dimension > maxEmbeddingDimension {
		return nil, fmt.Errorf("%w: dimension %d is out of range [1, %d]", ErrEmbeddingDimension, info.Dimension, maxEmbeddingDimension)
	}
	out := make([]EmbeddingVector, 0, len(texts))
	for _, text := range texts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out = append(out, EmbeddingVector{
			Vector: fakeEmbeddingVector(text, info.Dimension),
			Model:  info.Model,
		})
	}
	return out, nil
}

// EmbeddingEnabled 报告提供方是否启用。
func (p *FakeEmbeddingProvider) EmbeddingEnabled() bool { return true }

func fakeEmbeddingVector(text string, dim int) []float64 {
	if dim <= 0 {
		dim = defaultEmbeddingDimension
	}
	vec := make([]float64, dim)
	tokens := tokenize(text)
	if len(tokens) == 0 {
		tokens = []string{strings.ToLower(strings.TrimSpace(text))}
	}
	for _, token := range tokens {
		sum := sha256.Sum256([]byte(token))
		idx := int(binary.BigEndian.Uint32(sum[:4])) % dim
		sign := 1.0
		if sum[4]&1 == 1 {
			sign = -1
		}
		vec[idx] += sign
	}
	var norm float64
	for _, v := range vec {
		norm += v * v
	}
	if norm == 0 {
		sum := sha256.Sum256([]byte(text))
		vec[int(binary.BigEndian.Uint32(sum[:4]))%dim] = 1
		norm = 1
	}
	norm = math.Sqrt(norm)
	for i := range vec {
		vec[i] /= norm
	}
	return vec
}

func embeddingProviderEnabled(provider EmbeddingProvider) bool {
	if provider == nil {
		return false
	}
	if enabler, ok := provider.(interface{ EmbeddingEnabled() bool }); ok {
		return enabler.EmbeddingEnabled()
	}
	return true
}

func embeddingProviderInfo(provider EmbeddingProvider) EmbeddingModelInfo {
	if !embeddingProviderEnabled(provider) {
		return EmbeddingModelInfo{Provider: "none"}
	}
	info := provider.ModelInfo()
	if strings.TrimSpace(info.Provider) == "" {
		info.Provider = "custom"
	}
	return info
}

func validateEmbeddingResults(info EmbeddingModelInfo, texts []string, results []EmbeddingVector, expectedDim int, expectedModel string) ([][]float64, error) {
	if len(results) != len(texts) {
		return nil, fmt.Errorf("%w: provider returned %d vectors for %d inputs", ErrEmbeddingInvalid, len(results), len(texts))
	}
	expectedModel = strings.TrimSpace(expectedModel)
	if expectedModel == "" {
		expectedModel = strings.TrimSpace(info.Model)
	}
	if expectedModel != "" && strings.TrimSpace(info.Model) != "" && strings.TrimSpace(info.Model) != expectedModel {
		return nil, fmt.Errorf("%w: provider model %q, want %q", ErrEmbeddingModel, info.Model, expectedModel)
	}
	dim := expectedDim
	if dim == 0 {
		dim = info.Dimension
	}
	if dim < 0 || dim > maxEmbeddingDimension {
		return nil, fmt.Errorf("%w: configured dimension %d is out of range", ErrEmbeddingDimension, dim)
	}
	vectors := make([][]float64, 0, len(results))
	for i, result := range results {
		if result.Model != "" && strings.TrimSpace(info.Model) != "" && strings.TrimSpace(result.Model) != strings.TrimSpace(info.Model) {
			return nil, fmt.Errorf("%w: result %d model %q, want %q", ErrEmbeddingModel, i, result.Model, info.Model)
		}
		if result.Model != "" && expectedModel != "" && strings.TrimSpace(result.Model) != expectedModel {
			return nil, fmt.Errorf("%w: result %d model %q, want %q", ErrEmbeddingModel, i, result.Model, expectedModel)
		}
		vector := result.Vector
		if len(vector) == 0 {
			return nil, fmt.Errorf("%w: result %d vector is empty", ErrEmbeddingInvalid, i)
		}
		if len(vector) > maxEmbeddingDimension {
			return nil, fmt.Errorf("%w: result %d dimension %d exceeds %d", ErrEmbeddingDimension, i, len(vector), maxEmbeddingDimension)
		}
		if dim > 0 && len(vector) != dim {
			return nil, fmt.Errorf("%w: result %d dimension %d, want %d", ErrEmbeddingDimension, i, len(vector), dim)
		}
		for j, value := range vector {
			if math.IsNaN(value) || math.IsInf(value, 0) {
				return nil, fmt.Errorf("%w: result %d component %d is not finite", ErrEmbeddingInvalid, i, j)
			}
		}
		if dim == 0 {
			dim = len(vector)
		}
		vectors = append(vectors, append([]float64(nil), vector...))
	}
	return vectors, nil
}

func finiteVector(vector []float64) bool {
	if len(vector) == 0 || len(vector) > maxEmbeddingDimension {
		return false
	}
	for _, value := range vector {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return false
		}
	}
	return true
}
