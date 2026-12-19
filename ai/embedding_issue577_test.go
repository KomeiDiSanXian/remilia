package ai

// 回归 #577：对应修复的确定性回归测试。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

type embeddingRoundTripFunc func(*http.Request) (*http.Response, error)

func (f embeddingRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type failingReadCloser struct {
	err error
}

func (r failingReadCloser) Read([]byte) (int, error) { return 0, r.err }
func (r failingReadCloser) Close() error             { return nil }

func TestOpenAIEmbeddingProviderErrorsRedactInputsAndKey577(t *testing.T) {
	const (
		apiKey   = "sk-embed-issue577-secret-key"
		sentinel = "CONFIDENTIAL-DOCUMENT-577-ALPHA"
		query    = "CONFIDENTIAL-QUERY-577-BETA"
	)
	var mode atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Input []string `json:"input"`
		}
		_ = jsonx.Unmarshal(raw, &req)
		joined := strings.Join(req.Input, " | ")
		switch mode.Load() {
		case 0:
			w.WriteHeader(http.StatusBadRequest)
			resp, _ := jsonx.Marshal(map[string]any{
				"error": map[string]any{"message": "invalid input text: " + joined + " with key " + apiKey},
			})
			_, _ = w.Write(resp)
		case 1:
			w.Header().Set("Content-Type", "application/json")
			resp, _ := jsonx.Marshal(map[string]any{
				"error": map[string]any{"message": "embedding rejected " + joined + " key=" + apiKey},
			})
			_, _ = w.Write(resp)
		}
	}))
	defer server.Close()

	provider, err := NewOpenAIEmbeddingProvider(OpenAIEmbeddingConfig{
		BaseURL:   server.URL,
		APIKey:    apiKey,
		Model:     "text-embedding-test",
		Dimension: 3,
		Timeout:   time.Second,
	})
	if err != nil {
		t.Fatalf("NewOpenAIEmbeddingProvider: %v", err)
	}
	ctx := context.Background()

	mode.Store(0)
	_, err = provider.Embed(ctx, []string{sentinel, query})
	var embErr *EmbeddingError
	if !errors.As(err, &embErr) || embErr.Status != http.StatusBadRequest || !errors.Is(err, ErrEmbeddingUnavailable) {
		t.Fatalf("HTTP error = %+#v (%v), want *EmbeddingError status 400 wrapping ErrEmbeddingUnavailable", err, err)
	}
	for _, forbidden := range []string{apiKey, sentinel, query} {
		if strings.Contains(err.Error(), forbidden) {
			t.Fatalf("HTTP embedding error leaked %q: %v", forbidden, err)
		}
	}
	if !strings.Contains(err.Error(), "[REDACTED]") || !strings.Contains(err.Error(), "[REDACTED_PROMPT]") {
		t.Fatalf("HTTP embedding error markers missing: %v", err)
	}

	mode.Store(1)
	_, err = provider.Embed(ctx, []string{sentinel, query})
	embErr = nil
	if !errors.As(err, &embErr) || !errors.Is(err, ErrEmbeddingUnavailable) {
		t.Fatalf("decoded error = %+#v (%v), want *EmbeddingError", err, err)
	}
	for _, forbidden := range []string{apiKey, sentinel, query} {
		if strings.Contains(err.Error(), forbidden) {
			t.Fatalf("decoded embedding error leaked %q: %v", forbidden, err)
		}
	}
	if !strings.Contains(err.Error(), "[REDACTED]") || !strings.Contains(err.Error(), "[REDACTED_PROMPT]") {
		t.Fatalf("decoded embedding error markers missing: %v", err)
	}

	transportErr := fmt.Errorf("custom transport failed key=%s input=%s", apiKey, sentinel)
	transportProvider, err := NewOpenAIEmbeddingProvider(OpenAIEmbeddingConfig{
		BaseURL: server.URL,
		APIKey:  apiKey,
		Model:   "text-embedding-test",
		HTTPClient: &http.Client{Transport: embeddingRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, transportErr
		})},
	})
	if err != nil {
		t.Fatalf("transport provider: %v", err)
	}
	_, err = transportProvider.Embed(ctx, []string{sentinel})
	if !errors.Is(err, ErrEmbeddingUnavailable) {
		t.Fatalf("transport error = %v, want ErrEmbeddingUnavailable", err)
	}
	for _, forbidden := range []string{apiKey, sentinel} {
		if strings.Contains(err.Error(), forbidden) {
			t.Fatalf("transport embedding error leaked %q: %v", forbidden, err)
		}
	}
	if !strings.Contains(err.Error(), "[REDACTED]") || !strings.Contains(err.Error(), "[REDACTED_PROMPT]") {
		t.Fatalf("transport embedding error markers missing: %v", err)
	}

	decodeErr := fmt.Errorf("reader failed key=%s input=%s", apiKey, sentinel)
	decodeProvider, err := NewOpenAIEmbeddingProvider(OpenAIEmbeddingConfig{
		BaseURL: server.URL,
		APIKey:  apiKey,
		Model:   "text-embedding-test",
		HTTPClient: &http.Client{Transport: embeddingRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       failingReadCloser{err: decodeErr},
			}, nil
		})},
	})
	if err != nil {
		t.Fatalf("decode provider: %v", err)
	}
	_, err = decodeProvider.Embed(ctx, []string{sentinel})
	if !errors.Is(err, ErrEmbeddingUnavailable) {
		t.Fatalf("decode error = %v, want ErrEmbeddingUnavailable", err)
	}
	for _, forbidden := range []string{apiKey, sentinel} {
		if strings.Contains(err.Error(), forbidden) {
			t.Fatalf("decode embedding error leaked %q: %v", forbidden, err)
		}
	}
	if !strings.Contains(err.Error(), "[REDACTED]") || !strings.Contains(err.Error(), "[REDACTED_PROMPT]") {
		t.Fatalf("decode embedding error markers missing: %v", err)
	}
}

func TestOpenAIProviderEmbedTextsErrorsRedactInputsAndKey577(t *testing.T) {
	const (
		apiKey   = "sk-openai-issue577-secret"
		sentinel = "CONFIDENTIAL-EMBED-INPUT-577-GAMMA"
	)
	var mode atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Input []string `json:"input"`
		}
		_ = jsonx.Unmarshal(raw, &req)
		joined := strings.Join(req.Input, " | ")
		switch mode.Load() {
		case 0:
			w.WriteHeader(http.StatusUnauthorized)
			resp, _ := jsonx.Marshal(map[string]any{
				"error": map[string]any{"type": "authentication_error", "message": "bad key " + apiKey + " input " + joined},
			})
			_, _ = w.Write(resp)
		case 1:
			w.Header().Set("Content-Type", "application/json")
			resp, _ := jsonx.Marshal(map[string]any{
				"error": map[string]any{"type": "invalid_request_error", "message": "embedding input rejected " + joined + " key " + apiKey},
			})
			_, _ = w.Write(resp)
		}
	}))
	defer server.Close()

	provider, err := NewOpenAIProvider(OpenAIConfig{
		BaseURL:        server.URL + "/v1",
		APIKey:         apiKey,
		Model:          "chat-model",
		EmbeddingModel: "embed-model",
		Timeout:        time.Second,
	})
	if err != nil {
		t.Fatalf("NewOpenAIProvider: %v", err)
	}
	ctx := context.Background()
	mode.Store(0)
	_, err = EmbedTexts(ctx, provider, EmbedTextsRequest{Inputs: []string{sentinel}})
	var providerErr *ProviderError
	if !errors.As(err, &providerErr) || providerErr.Status != http.StatusUnauthorized {
		t.Fatalf("401 EmbedTexts error = %+#v (%v)", err, err)
	}
	for _, forbidden := range []string{apiKey, sentinel} {
		if strings.Contains(err.Error(), forbidden) {
			t.Fatalf("401 EmbedTexts error leaked %q: %v", forbidden, err)
		}
	}
	if !strings.Contains(err.Error(), "[REDACTED]") || !strings.Contains(err.Error(), "[REDACTED_PROMPT]") {
		t.Fatalf("401 EmbedTexts error markers missing: %v", err)
	}

	mode.Store(1)
	_, err = EmbedTexts(ctx, provider, EmbedTextsRequest{Inputs: []string{sentinel}})
	providerErr = nil
	if !errors.As(err, &providerErr) || providerErr.Type != "invalid_request_error" {
		t.Fatalf("decoded EmbedTexts error = %+#v (%v)", err, err)
	}
	for _, forbidden := range []string{apiKey, sentinel} {
		if strings.Contains(err.Error(), forbidden) {
			t.Fatalf("decoded EmbedTexts error leaked %q: %v", forbidden, err)
		}
	}
	if !strings.Contains(err.Error(), "[REDACTED]") || !strings.Contains(err.Error(), "[REDACTED_PROMPT]") {
		t.Fatalf("decoded EmbedTexts error markers missing: %v", err)
	}

	// 传输错误保留原始错误链（分类不变），同时脱敏文本。
	baseTransportErr := errors.New("connection reset")
	leakyTransportErr := fmt.Errorf("transport failed key=%s input=%s: %w", apiKey, sentinel, baseTransportErr)
	transportProvider, err := NewOpenAIProvider(OpenAIConfig{
		BaseURL:        server.URL + "/v1",
		APIKey:         apiKey,
		Model:          "chat-model",
		EmbeddingModel: "embed-model",
		HTTPClient: &http.Client{Transport: embeddingRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, leakyTransportErr
		})},
	})
	if err != nil {
		t.Fatalf("transport provider: %v", err)
	}
	_, err = EmbedTexts(ctx, transportProvider, EmbedTextsRequest{Inputs: []string{sentinel}})
	if err == nil || !errors.Is(err, baseTransportErr) {
		t.Fatalf("transport EmbedTexts error = %v, want wrapping base transport error", err)
	}
	for _, forbidden := range []string{apiKey, sentinel} {
		if strings.Contains(err.Error(), forbidden) {
			t.Fatalf("transport EmbedTexts error leaked %q: %v", forbidden, err)
		}
	}
	if !strings.Contains(err.Error(), "[REDACTED]") || !strings.Contains(err.Error(), "[REDACTED_PROMPT]") {
		t.Fatalf("transport EmbedTexts error markers missing: %v", err)
	}
	if !IsTransientError(err) {
		// baseTransportErr 是普通错误，应保持非瞬态分类。
		t.Logf("non-transient transport error classified as expected: %v", err)
	} else {
		t.Fatalf("plain transport error unexpectedly classified transient: %v", err)
	}
}
