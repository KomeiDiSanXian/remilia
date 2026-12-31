package ai

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// ListModels 实现 ModelLister：OpenAI GET /models。
func (p *OpenAIProvider) ListModels(ctx context.Context) ([]ModelInfo, error) {
	if p == nil || p.client == nil {
		return nil, errors.New("ai: openai provider is not initialized")
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/models", nil)
	if err != nil {
		return nil, p.redactError(fmt.Errorf("ai: openai models request: %w", err), Request{})
	}
	httpReq.Header.Set("Accept", "application/json")
	if p.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	resp, err := p.client.Do(httpReq)
	if err != nil {
		if ctxErr := checkContext(ctx); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, p.redactError(wrapRequestError("openai", err), Request{})
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, p.httpError(resp, Request{})
	}
	var decoded struct {
		Data []struct {
			ID      string `json:"id"`
			Created int64  `json:"created,omitempty"`
		} `json:"data"`
		Error *openAIError `json:"error,omitempty"`
	}
	if err := decodeLimitedJSON(resp.Body, &decoded); err != nil {
		return nil, p.redactError(fmt.Errorf("ai: openai decode models response: %w", err), Request{})
	}
	if decoded.Error != nil {
		return nil, &ProviderError{Provider: "openai", Type: decoded.Error.Type, Message: p.redactMessage(decoded.Error.Message, Request{})}
	}
	out := make([]ModelInfo, 0, len(decoded.Data))
	for _, item := range decoded.Data {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			continue
		}
		info := ModelInfo{ID: id, Provider: "openai"}
		if item.Created > 0 {
			info.CreatedAt = time.Unix(item.Created, 0).UTC()
		}
		out = append(out, info)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// EmbedTexts 实现 TextEmbedder：OpenAI POST /embeddings。
func (p *OpenAIProvider) EmbedTexts(ctx context.Context, req EmbedTextsRequest) (EmbedTextsResponse, error) {
	if p == nil || p.client == nil {
		return EmbedTextsResponse{}, errors.New("ai: openai provider is not initialized")
	}
	if err := checkContext(ctx); err != nil {
		return EmbedTextsResponse{}, err
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = p.embeddingModel
	}
	if model == "" {
		return EmbedTextsResponse{}, fmt.Errorf("%w: openai embedding model is empty", ErrInvalidRequest)
	}
	if len(req.Inputs) > maxEmbeddingBatch {
		return EmbedTextsResponse{}, fmt.Errorf("%w: %d inputs exceeds batch limit %d", ErrEmbeddingTooLarge, len(req.Inputs), maxEmbeddingBatch)
	}
	if len(req.Inputs) == 0 {
		return EmbedTextsResponse{Model: model}, nil
	}
	redactionReq := embeddingRedactionRequest(req.Inputs)
	redactErr := func(text string) string {
		return redactProviderMessage(text, p.apiKey, redactionReq)
	}
	body := struct {
		Model string   `json:"model"`
		Input []string `json:"input"`
	}{Model: model, Input: req.Inputs}
	raw, err := jsonx.Marshal(body)
	if err != nil {
		return EmbedTextsResponse{}, redactErrorText(fmt.Errorf("ai: openai encode embedding request: %w", err), redactErr)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/embeddings", bytes.NewReader(raw))
	if err != nil {
		return EmbedTextsResponse{}, redactErrorText(fmt.Errorf("ai: openai embedding request: %w", err), redactErr)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	if p.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	resp, err := p.client.Do(httpReq)
	if err != nil {
		if ctxErr := checkContext(ctx); ctxErr != nil {
			return EmbedTextsResponse{}, ctxErr
		}
		return EmbedTextsResponse{}, redactErrorText(wrapRequestError("openai", err), redactErr)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		err := p.httpError(resp, redactionReq)
		return EmbedTextsResponse{}, err
	}
	var decoded struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float64 `json:"embedding"`
			Model     string    `json:"model,omitempty"`
		} `json:"data"`
		Model string       `json:"model,omitempty"`
		Error *openAIError `json:"error,omitempty"`
	}
	if err := decodeLimitedJSON(resp.Body, &decoded); err != nil {
		return EmbedTextsResponse{}, redactErrorText(fmt.Errorf("ai: openai decode embedding response: %w", err), redactErr)
	}
	if decoded.Error != nil {
		return EmbedTextsResponse{}, &ProviderError{Provider: "openai", Type: decoded.Error.Type, Message: p.redactMessage(decoded.Error.Message, redactionReq)}
	}
	if len(decoded.Data) != len(req.Inputs) {
		return EmbedTextsResponse{}, fmt.Errorf("%w: response returned %d embeddings for %d inputs", ErrEmbeddingInvalid, len(decoded.Data), len(req.Inputs))
	}
	sort.SliceStable(decoded.Data, func(i, j int) bool { return decoded.Data[i].Index < decoded.Data[j].Index })
	responseModel := strings.TrimSpace(decoded.Model)
	results := make([]EmbeddingVector, 0, len(decoded.Data))
	for i, item := range decoded.Data {
		if item.Index != i {
			return EmbedTextsResponse{}, fmt.Errorf("%w: response embedding index %d out of order (want %d)", ErrEmbeddingInvalid, item.Index, i)
		}
		itemModel := strings.TrimSpace(item.Model)
		if itemModel == "" {
			itemModel = responseModel
		}
		if itemModel == "" {
			itemModel = model
		}
		results = append(results, EmbeddingVector{Vector: item.Embedding, Model: itemModel})
	}
	info := EmbeddingModelInfo{Provider: "openai", Model: model}
	if _, err := validateEmbeddingResults(info, req.Inputs, results, 0, model); err != nil {
		return EmbedTextsResponse{}, err
	}
	if responseModel == "" {
		responseModel = model
	}
	return EmbedTextsResponse{Model: responseModel, Vectors: results}, nil
}
