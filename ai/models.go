package ai

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

// ModelInfo 是模型列表中的一条元数据。
type ModelInfo struct {
	ID          string    `json:"id"`
	Provider    string    `json:"provider,omitempty"`
	DisplayName string    `json:"display_name,omitempty"`
	CreatedAt   time.Time `json:"created_at,omitzero"`
}

// ModelLister 是可选接口：Provider 实现它以声明支持 CapabilityModelListing。
type ModelLister interface {
	ListModels(ctx context.Context) ([]ModelInfo, error)
}

// EmbedTextsRequest 是 Provider 内嵌嵌入接口的请求。
type EmbedTextsRequest struct {
	Model  string   `json:"model,omitempty"`
	Inputs []string `json:"input"`
}

// EmbedTextsResponse 是 Provider 内嵌嵌入接口的响应。
type EmbedTextsResponse struct {
	Model   string            `json:"model,omitempty"`
	Vectors []EmbeddingVector `json:"vectors"`
}

// TextEmbedder 是可选接口：Provider 实现它以声明支持 CapabilityEmbeddings。
type TextEmbedder interface {
	EmbedTexts(ctx context.Context, req EmbedTextsRequest) (EmbedTextsResponse, error)
}

// ListModels 查询 Provider 的模型列表；不支持的 Provider 返回 *CapabilityError，
// 在发送网络请求前失败。结果按 ID 稳定排序。
func ListModels(ctx context.Context, provider Provider) ([]ModelInfo, error) {
	if provider == nil {
		return nil, &CapabilityError{Provider: "provider", Capability: CapabilityModelListing, Detail: "provider is nil"}
	}
	if err := RequireCapability(provider, CapabilityModelListing); err != nil {
		return nil, err
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	lister, ok := provider.(ModelLister)
	if !ok {
		return nil, &CapabilityError{
			Provider:   ProviderNameOf(provider),
			Capability: CapabilityModelListing,
			Detail:     "provider declares model listing but has no adapter",
		}
	}
	models, err := lister.ListModels(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ModelInfo, 0, len(models))
	for _, model := range models {
		model.ID = strings.TrimSpace(model.ID)
		if model.ID == "" {
			continue
		}
		if strings.TrimSpace(model.Provider) == "" {
			model.Provider = ProviderNameOf(provider)
		}
		out = append(out, model)
	}
	slices.SortFunc(out, func(a, b ModelInfo) int {
		if c := strings.Compare(a.ID, b.ID); c != 0 {
			return c
		}
		return strings.Compare(a.Provider, b.Provider)
	})
	return out, nil
}

// EmbedTexts 通过 Provider 的内嵌嵌入接口生成向量；不支持的 Provider 返回
// *CapabilityError，在发送网络请求前失败。结果按输入顺序校验数量、维度、
// 有限值与模型名。
func EmbedTexts(ctx context.Context, provider Provider, req EmbedTextsRequest) (EmbedTextsResponse, error) {
	if provider == nil {
		return EmbedTextsResponse{}, &CapabilityError{Provider: "provider", Capability: CapabilityEmbeddings, Detail: "provider is nil"}
	}
	if err := RequireCapability(provider, CapabilityEmbeddings); err != nil {
		return EmbedTextsResponse{}, err
	}
	if err := checkContext(ctx); err != nil {
		return EmbedTextsResponse{}, err
	}
	if len(req.Inputs) > maxEmbeddingBatch {
		return EmbedTextsResponse{}, fmt.Errorf("%w: %d inputs exceeds batch limit %d", ErrEmbeddingTooLarge, len(req.Inputs), maxEmbeddingBatch)
	}
	embedder, ok := provider.(TextEmbedder)
	if !ok {
		return EmbedTextsResponse{}, &CapabilityError{
			Provider:   ProviderNameOf(provider),
			Capability: CapabilityEmbeddings,
			Detail:     "provider declares embeddings but has no adapter",
		}
	}
	if len(req.Inputs) == 0 {
		return EmbedTextsResponse{}, nil
	}
	resp, err := embedder.EmbedTexts(ctx, req)
	if err != nil {
		return EmbedTextsResponse{}, err
	}
	info := EmbeddingModelInfo{Provider: ProviderNameOf(provider), Model: strings.TrimSpace(resp.Model)}
	if info.Model == "" && len(resp.Vectors) > 0 {
		info.Model = strings.TrimSpace(resp.Vectors[0].Model)
	}
	vectors, err := validateEmbeddingResults(info, req.Inputs, resp.Vectors, 0, info.Model)
	if err != nil {
		return EmbedTextsResponse{}, err
	}
	out := EmbedTextsResponse{Model: info.Model, Vectors: make([]EmbeddingVector, 0, len(vectors))}
	for i, vector := range vectors {
		model := info.Model
		if model == "" && i < len(resp.Vectors) {
			model = resp.Vectors[i].Model
		}
		out.Vectors = append(out.Vectors, EmbeddingVector{Vector: vector, Model: model})
	}
	return out, nil
}

// ListModels 实现 ModelLister：Echo 离线提供确定性的单模型列表。
func (p *EchoProvider) ListModels(ctx context.Context) ([]ModelInfo, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	return []ModelInfo{{ID: "echo", Provider: "echo", DisplayName: "Echo (offline)"}}, nil
}
