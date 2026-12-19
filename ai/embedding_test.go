package ai

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func TestFakeEmbeddingProviderDeterministicAndValidated(t *testing.T) {
	provider := NewFakeEmbeddingProvider("", 0)
	info := provider.ModelInfo()
	if info.Provider != "fake" || info.Model != fakeEmbeddingModel || info.Dimension != defaultEmbeddingDimension {
		t.Fatalf("default model info = %+v", info)
	}
	ctx := context.Background()
	first, err := provider.Embed(ctx, []string{"alpha beta", "并发 goroutine"})
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	second, err := provider.Embed(ctx, []string{"alpha beta", "并发 goroutine"})
	if err != nil {
		t.Fatalf("Embed second: %v", err)
	}
	if len(first) != 2 || len(second) != 2 {
		t.Fatalf("results = %d/%d", len(first), len(second))
	}
	for i := range first {
		if first[i].Model != info.Model {
			t.Fatalf("result %d model = %q", i, first[i].Model)
		}
		if len(first[i].Vector) != info.Dimension {
			t.Fatalf("result %d dimension = %d", i, len(first[i].Vector))
		}
		if !finiteVector(first[i].Vector) {
			t.Fatalf("result %d vector not finite", i)
		}
		for j := range first[i].Vector {
			if first[i].Vector[j] != second[i].Vector[j] {
				t.Fatalf("non-deterministic vector at %d/%d", i, j)
			}
		}
	}
	// 相似文本比无关文本更接近。
	near, err := provider.Embed(ctx, []string{"alpha beta gamma"})
	if err != nil {
		t.Fatalf("Embed near: %v", err)
	}
	unrelated, err := provider.Embed(ctx, []string{"completely unrelated cooking recipe"})
	if err != nil {
		t.Fatalf("Embed unrelated: %v", err)
	}
	nearScore := cosineSimilarity(first[0].Vector, vectorNorm(first[0].Vector), near[0].Vector)
	unrelatedScore := cosineSimilarity(first[0].Vector, vectorNorm(first[0].Vector), unrelated[0].Vector)
	if nearScore <= unrelatedScore {
		t.Fatalf("near score %.4f <= unrelated score %.4f", nearScore, unrelatedScore)
	}
}

func TestEmbeddingProviderErrorAndLimits(t *testing.T) {
	ctx := context.Background()
	disabled := NewDisabledEmbeddingProvider()
	if disabled.EmbeddingEnabled() {
		t.Fatal("disabled provider reports enabled")
	}
	if _, err := disabled.Embed(ctx, []string{"x"}); !errors.Is(err, ErrEmbeddingDisabled) {
		t.Fatalf("disabled Embed = %v", err)
	}
	fake := NewFakeEmbeddingProvider("m", 8)
	if _, err := fake.Embed(ctx, make([]string, maxEmbeddingBatch+1)); !errors.Is(err, ErrEmbeddingTooLarge) {
		t.Fatalf("oversize batch = %v", err)
	}
	huge := NewFakeEmbeddingProvider("m", maxEmbeddingDimension+1)
	if _, err := huge.Embed(ctx, []string{"x"}); !errors.Is(err, ErrEmbeddingDimension) {
		t.Fatalf("oversize dimension = %v, want ErrEmbeddingDimension", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := fake.Embed(canceled, []string{"x"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Embed = %v", err)
	}

	// validateEmbeddingResults 覆盖数量、维度、模型、NaN/Inf 与空向量。
	info := EmbeddingModelInfo{Provider: "test", Model: "m1", Dimension: 2}
	bad := []struct {
		name    string
		results []EmbeddingVector
		want    error
	}{
		{"count", nil, ErrEmbeddingInvalid},
		{"empty", []EmbeddingVector{{Vector: nil}}, ErrEmbeddingInvalid},
		{"dimension", []EmbeddingVector{{Vector: []float64{1}}}, ErrEmbeddingDimension},
		{"model", []EmbeddingVector{{Vector: []float64{1, 0}, Model: "other"}}, ErrEmbeddingModel},
		{"nan", []EmbeddingVector{{Vector: []float64{math.NaN(), 0}}}, ErrEmbeddingInvalid},
		{"inf", []EmbeddingVector{{Vector: []float64{math.Inf(1), 0}}}, ErrEmbeddingInvalid},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validateEmbeddingResults(info, []string{"x"}, tc.results, info.Dimension, info.Model)
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
	good, err := validateEmbeddingResults(info, []string{"x"}, []EmbeddingVector{{Vector: []float64{0.5, 0.5}, Model: "m1"}}, info.Dimension, info.Model)
	if err != nil || len(good) != 1 || len(good[0]) != 2 {
		t.Fatalf("valid vector = %+v, %v", good, err)
	}
}

func TestOpenAIEmbeddingProviderSuccessAndValidation(t *testing.T) {
	const apiKey = "sk-embed-secret-sentinel"
	var authHeader string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/embeddings" {
			http.NotFound(w, r)
			return
		}
		authHeader = r.Header.Get("Authorization")
		var req struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		body, _ := io.ReadAll(r.Body)
		if err := jsonx.Unmarshal(body, &req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		data := make([]map[string]any, 0, len(req.Input))
		for i := range req.Input {
			// 故意乱序返回，验证按 index 排序。
			idx := len(req.Input) - 1 - i
			data = append(data, map[string]any{
				"index":     idx,
				"embedding": []float64{float64(idx + 1), 1, 0},
				"model":     req.Model,
			})
		}
		raw, _ := jsonx.Marshal(map[string]any{
			"model": req.Model,
			"data":  data,
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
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
	if info := provider.ModelInfo(); info.Provider != "openai" || info.Model != "text-embedding-test" || info.Dimension != 3 {
		t.Fatalf("ModelInfo = %+v", info)
	}
	results, err := provider.Embed(context.Background(), []string{"first", "second"})
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if authHeader != "Bearer "+apiKey {
		t.Fatalf("Authorization header = %q", authHeader)
	}
	if len(results) != 2 || results[0].Vector[0] != 1 || results[1].Vector[0] != 2 {
		t.Fatalf("results = %+v", results)
	}
	if results[0].Model != "text-embedding-test" {
		t.Fatalf("result model = %q", results[0].Model)
	}
}

func TestOpenAIEmbeddingProviderErrorsRedactKeyAndValidate(t *testing.T) {
	const apiKey = "sk-embed-secret-sentinel"
	mode := atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 0:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid api key ` + apiKey + `"}}`))
		case 1:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"model":"text-embedding-test","data":[{"index":0,"embedding":[1,2],"model":"text-embedding-test"}]}`))
		case 2:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"model":"text-embedding-test","data":[{"index":0,"embedding":[1,2,3],"model":"other-model"}]}`))
		case 3:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"model":"text-embedding-test","data":[{"index":0,"embedding":[1,2,3]},{"index":1,"embedding":[1,2,3]}]}`))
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
	_, err = provider.Embed(ctx, []string{"x"})
	if err == nil || !errors.Is(err, ErrEmbeddingUnavailable) {
		t.Fatalf("HTTP error = %v, want ErrEmbeddingUnavailable", err)
	}
	if strings.Contains(err.Error(), apiKey) {
		t.Fatalf("error leaked api key: %v", err)
	}

	mode.Store(1)
	if _, err := provider.Embed(ctx, []string{"x"}); !errors.Is(err, ErrEmbeddingDimension) {
		t.Fatalf("dimension mismatch = %v", err)
	}
	mode.Store(2)
	if _, err := provider.Embed(ctx, []string{"x"}); !errors.Is(err, ErrEmbeddingModel) {
		t.Fatalf("model mismatch = %v", err)
	}
	mode.Store(3)
	if _, err := provider.Embed(ctx, []string{"x"}); !errors.Is(err, ErrEmbeddingInvalid) {
		t.Fatalf("count mismatch = %v", err)
	}
}

func TestOpenAIEmbeddingProviderRejectsCrossHostRedirect(t *testing.T) {
	const apiKey = "sk-embed-redirect-sentinel"
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		if r.Header.Get("Authorization") != "" {
			t.Errorf("authorization header forwarded to redirect target")
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer target.Close()
	// 使用不同主机名（127.0.0.1 -> localhost）触发跨主机重定向策略。
	targetURL := strings.Replace(target.URL, "127.0.0.1", "localhost", 1)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetURL+"/embeddings", http.StatusTemporaryRedirect)
	}))
	defer origin.Close()

	provider, err := NewOpenAIEmbeddingProvider(OpenAIEmbeddingConfig{
		BaseURL: origin.URL,
		APIKey:  apiKey,
		Model:   "text-embedding-test",
		Timeout: time.Second,
	})
	if err != nil {
		t.Fatalf("NewOpenAIEmbeddingProvider: %v", err)
	}
	_, err = provider.Embed(context.Background(), []string{"x"})
	if err == nil {
		t.Fatal("expected cross-host redirect to fail")
	}
	if strings.Contains(err.Error(), apiKey) {
		t.Fatalf("redirect error leaked api key: %v", err)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("redirect target was contacted %d times", targetHits.Load())
	}
}

func TestOpenAIEmbeddingProviderConfigValidationAndTimeout(t *testing.T) {
	if _, err := NewOpenAIEmbeddingProvider(OpenAIEmbeddingConfig{Model: "m", BaseURL: "http://example.com/v1"}); err == nil {
		t.Fatal("expected non-loopback http to fail")
	}
	if _, err := NewOpenAIEmbeddingProvider(OpenAIEmbeddingConfig{BaseURL: "http://127.0.0.1:1/v1"}); err == nil {
		t.Fatal("expected missing model to fail")
	}
	if _, err := NewOpenAIEmbeddingProvider(OpenAIEmbeddingConfig{Model: "m", Dimension: -1}); err == nil {
		t.Fatal("expected negative dimension to fail")
	}

	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer server.Close()
	defer close(release)
	provider, err := NewOpenAIEmbeddingProvider(OpenAIEmbeddingConfig{
		BaseURL: server.URL,
		Model:   "m",
		Timeout: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewOpenAIEmbeddingProvider: %v", err)
	}
	if _, err := provider.Embed(context.Background(), []string{"x"}); !errors.Is(err, ErrEmbeddingUnavailable) {
		t.Fatalf("timeout error = %v, want ErrEmbeddingUnavailable", err)
	}
}
