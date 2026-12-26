package ai

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// queryOverrideEmbeddingProvider 在 Embed 中对查询文本与块文本分别返回向量，
// 用于精确验证混合权重、过滤与排序。
type queryOverrideEmbeddingProvider struct {
	model     string
	dim       int
	queryText string
	queryVec  []float64
	vectors   map[string][]float64
	fail      error
	mu        sync.Mutex
	calls     int
	block     chan struct{}
	entered   chan struct{}
}

func (p *queryOverrideEmbeddingProvider) ModelInfo() EmbeddingModelInfo {
	return EmbeddingModelInfo{Provider: "override", Model: p.model, Dimension: p.dim}
}

func (p *queryOverrideEmbeddingProvider) Embed(ctx context.Context, texts []string) ([]EmbeddingVector, error) {
	p.mu.Lock()
	p.calls++
	fail := p.fail
	block := p.block
	entered := p.entered
	p.mu.Unlock()
	if block != nil {
		if entered != nil {
			select {
			case entered <- struct{}{}:
			default:
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-block:
		}
	}
	if fail != nil {
		return nil, fail
	}
	out := make([]EmbeddingVector, 0, len(texts))
	for _, text := range texts {
		var vec []float64
		if text == p.queryText {
			vec = append([]float64(nil), p.queryVec...)
		} else if v, ok := p.vectors[text]; ok {
			vec = append([]float64(nil), v...)
		} else {
			vec = make([]float64, p.dim)
			vec[p.dim-1] = 1
		}
		out = append(out, EmbeddingVector{Vector: vec, Model: p.model})
	}
	return out, nil
}

func (p *queryOverrideEmbeddingProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func (p *queryOverrideEmbeddingProvider) setFail(err error) {
	p.mu.Lock()
	p.fail = err
	p.mu.Unlock()
}

func (p *queryOverrideEmbeddingProvider) setBlock(block, entered chan struct{}) {
	p.mu.Lock()
	p.block = block
	p.entered = entered
	p.mu.Unlock()
}

func TestHybridWeightsAndDeterministicRanking(t *testing.T) {
	ctx := context.Background()
	provider := &queryOverrideEmbeddingProvider{
		model:     "m1",
		dim:       2,
		queryText: "query",
		queryVec:  []float64{1, 0},
		vectors: map[string][]float64{
			"topic":     {0, 1}, // 词面匹配，向量正交
			"unrelated": {1, 0}, // 词面不匹配，向量同向
		},
	}
	kb := newHybridKB(t, state.NewMemory(), provider, EmbeddingOnErrorFail)
	if _, err := kb.Ingest(ctx, IngestRequest{ID: "a", Format: FormatText, Content: []byte("topic")}); err != nil {
		t.Fatalf("Ingest a: %v", err)
	}
	if _, err := kb.Ingest(ctx, IngestRequest{ID: "b", Format: FormatText, Content: []byte("unrelated")}); err != nil {
		t.Fatalf("Ingest b: %v", err)
	}
	// 查询文本 "query" 不匹配任何文档词面，因此词面分均为 0，无法验证
	// lexical 权重；用 QueryOptions 的 query text "topic" 时 provider 会把
	// "topic" 当查询文本映射 [1,0]，同时块向量来自 vectors["topic"]。
	provider.queryText = "topic"
	provider.queryVec = []float64{1, 0}
	provider.vectors["topic"] = []float64{0, 1}
	// 文档 a 的块向量已在 Ingest 时写入 [0,1]；查询向量 [1,0]；词面匹配 a。
	lexicalHeavy := RetrievalWeights{Lexical: 1, Vector: 0.1}
	hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "topic", Mode: RetrievalHybrid, Weights: &lexicalHeavy})
	if err != nil {
		t.Fatalf("Query lexical-heavy: %v", err)
	}
	if len(hits) != 2 || hits[0].Document.ID != "a" || hits[1].Document.ID != "b" {
		t.Fatalf("lexical-heavy hits = %+v", hits)
	}
	if hits[0].RetrievalMode != "hybrid" || hits[0].LexicalScore <= 0 || hits[0].VectorScore != 0 {
		t.Fatalf("lexical-heavy first hit = %+v", hits[0])
	}
	vectorHeavy := RetrievalWeights{Lexical: 0.1, Vector: 1}
	hits, err = kb.QueryWithOptions(ctx, QueryOptions{Text: "topic", Mode: RetrievalHybrid, Weights: &vectorHeavy})
	if err != nil {
		t.Fatalf("Query vector-heavy: %v", err)
	}
	if len(hits) != 2 || hits[0].Document.ID != "b" || hits[1].Document.ID != "a" {
		t.Fatalf("vector-heavy hits = %+v", hits)
	}
	if hits[0].VectorScore != 1 || hits[0].LexicalScore != 0 {
		t.Fatalf("vector-heavy first hit = %+v", hits[0])
	}

	// 边界：vector 权重为 0 时与关键词检索完全一致且不调用嵌入。
	beforeCalls := provider.callCount()
	keywordOnly := RetrievalWeights{Lexical: 1, Vector: 0}
	keywordHitsResult, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "topic", Mode: RetrievalHybrid, Weights: &keywordOnly})
	if err != nil {
		t.Fatalf("Query keyword weight boundary: %v", err)
	}
	if provider.callCount() != beforeCalls {
		t.Fatalf("embedding provider called %d times with vector weight 0", provider.callCount()-beforeCalls)
	}
	baseline, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "topic", Mode: RetrievalKeyword})
	if err != nil {
		t.Fatalf("Query keyword baseline: %v", err)
	}
	if len(keywordHitsResult) != len(baseline) {
		t.Fatalf("keyword boundary len = %d, baseline %d", len(keywordHitsResult), len(baseline))
	}
	for i := range baseline {
		if keywordHitsResult[i].Document.ID != baseline[i].Document.ID || keywordHitsResult[i].Score != baseline[i].Score {
			t.Fatalf("keyword boundary differs at %d: %+v vs %+v", i, keywordHitsResult[i], baseline[i])
		}
	}
	// lexical 权重为 0 时只按向量分数排序，仍包含无词面命中的文档。
	beforeCalls = provider.callCount()
	vectorOnly := RetrievalWeights{Lexical: 0, Vector: 1}
	vectorHits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "topic", Mode: RetrievalHybrid, Weights: &vectorOnly})
	if err != nil || len(vectorHits) != 2 || vectorHits[0].Document.ID != "b" {
		t.Fatalf("vector-only hits = %+v, %v", vectorHits, err)
	}
	if provider.callCount() == beforeCalls {
		t.Fatal("vector-only query did not call embedding provider")
	}
	// 非法权重/配置。
	zero := RetrievalWeights{Lexical: 0, Vector: 0}
	if _, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "topic", Weights: &zero}); !errors.Is(err, ErrInvalidRetrievalConfig) {
		t.Fatalf("explicit zero weights error = %v, want ErrInvalidRetrievalConfig", err)
	}
	negative := RetrievalWeights{Lexical: -1, Vector: 1}
	if _, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "topic", Weights: &negative}); !errors.Is(err, ErrInvalidRetrievalConfig) {
		t.Fatalf("negative weight error = %v", err)
	}
	nan := RetrievalWeights{Lexical: math.NaN(), Vector: 1}
	if _, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "topic", Weights: &nan}); !errors.Is(err, ErrInvalidRetrievalConfig) {
		t.Fatalf("NaN weight error = %v", err)
	}
	if _, err := NewKnowledgeBaseWithConfig(state.NewMemory(), "kb", KnowledgeConfig{Retrieval: RetrievalConfig{Weights: negative}}); !errors.Is(err, ErrInvalidRetrievalConfig) {
		t.Fatalf("invalid config weights error = %v", err)
	}
	if _, err := NewKnowledgeBaseWithConfig(state.NewMemory(), "kb", KnowledgeConfig{Retrieval: RetrievalConfig{Mode: "nope"}}); !errors.Is(err, ErrInvalidRetrievalConfig) {
		t.Fatalf("invalid config mode error = %v", err)
	}
}

func TestHybridTieBreakAndKeywordModeUnchanged(t *testing.T) {
	ctx := context.Background()
	provider := &queryOverrideEmbeddingProvider{
		model:     "m1",
		dim:       2,
		queryText: "same",
		queryVec:  []float64{1, 0},
		vectors:   map[string][]float64{"same": {1, 0}},
	}
	kb := newHybridKB(t, state.NewMemory(), provider, EmbeddingOnErrorFail)
	for _, id := range []string{"c", "a", "b"} {
		if _, err := kb.Ingest(ctx, IngestRequest{ID: id, Title: "same", Format: FormatText, Content: []byte("same")}); err != nil {
			t.Fatalf("Ingest %s: %v", id, err)
		}
	}
	first, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "same", Mode: RetrievalHybrid})
	if err != nil {
		t.Fatalf("Query hybrid: %v", err)
	}
	second, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "same", Mode: RetrievalHybrid})
	if err != nil {
		t.Fatalf("Query hybrid second: %v", err)
	}
	if len(first) != 3 {
		t.Fatalf("hits = %d", len(first))
	}
	for i := range first {
		if first[i].Document.ID != second[i].Document.ID || first[i].Score != second[i].Score {
			t.Fatalf("hybrid ranking not deterministic at %d", i)
		}
		if first[i].Document.ID != []string{"a", "b", "c"}[i] {
			t.Fatalf("tie order = %s,%s,%s", first[0].Document.ID, first[1].Document.ID, first[2].Document.ID)
		}
		if first[i].RetrievalMode != "hybrid" || len(first[i].Chunks) != 1 {
			t.Fatalf("hit %d = %+v", i, first[i])
		}
	}
	// keyword 模式即使配置了 provider 也不调用嵌入，且分数与无 provider KB 一致。
	beforeCalls := provider.callCount()
	keywordHits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "same", Mode: RetrievalKeyword})
	if err != nil {
		t.Fatalf("Query keyword: %v", err)
	}
	if provider.callCount() != beforeCalls {
		t.Fatalf("keyword mode called embedding provider %d times", provider.callCount()-beforeCalls)
	}
	plain := NewKnowledgeBase(state.NewMemory(), "plain")
	for _, id := range []string{"c", "a", "b"} {
		if _, err := plain.Upsert(ctx, Document{ID: id, Title: "same", Text: "same"}); err != nil {
			t.Fatalf("plain Upsert: %v", err)
		}
	}
	plainHits, err := plain.Query(ctx, "same", 5)
	if err != nil {
		t.Fatalf("plain Query: %v", err)
	}
	if len(keywordHits) != len(plainHits) {
		t.Fatalf("keyword hits = %d, plain = %d", len(keywordHits), len(plainHits))
	}
	for i := range plainHits {
		if keywordHits[i].Document.ID != plainHits[i].Document.ID || keywordHits[i].Score != plainHits[i].Score {
			t.Fatalf("keyword compatibility differs at %d: %+v vs %+v", i, keywordHits[i], plainHits[i])
		}
	}
}

func TestHybridFallbackPaths(t *testing.T) {
	ctx := context.Background()
	newCorpus := func(t *testing.T, provider EmbeddingProvider) (*KnowledgeBase, *state.Memory) {
		t.Helper()
		store := state.NewMemory()
		kb := newHybridKB(t, store, provider, EmbeddingOnErrorFail)
		if _, err := kb.Ingest(ctx, IngestRequest{ID: "a", Format: FormatText, Content: []byte("alpha beta")}); err != nil {
			t.Fatalf("Ingest: %v", err)
		}
		return kb, store
	}
	assertFallback := func(t *testing.T, kb *KnowledgeBase, text, wantReason string) []Hit {
		t.Helper()
		hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: text, Mode: RetrievalHybrid})
		if err != nil {
			t.Fatalf("Query hybrid: %v", err)
		}
		if len(hits) == 0 || !hits[0].Fallback || hits[0].RetrievalMode != "keyword" {
			t.Fatalf("hits = %+v, want keyword fallback", hits)
		}
		keywordHits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: text, Mode: RetrievalKeyword})
		if err != nil {
			t.Fatalf("Query keyword: %v", err)
		}
		if len(keywordHits) != len(hits) || keywordHits[0].Score != hits[0].Score || keywordHits[0].Document.ID != hits[0].Document.ID {
			t.Fatalf("fallback results differ from keyword: %+v vs %+v", hits, keywordHits)
		}
		stats, err := kb.Stats(ctx)
		if err != nil {
			t.Fatalf("Stats: %v", err)
		}
		if stats.Fallbacks == 0 || stats.LastFallbackReason != wantReason {
			t.Fatalf("fallback stats = %+v, want reason %q", stats, wantReason)
		}
		return hits
	}

	t.Run("provider unavailable", func(t *testing.T) {
		provider := &queryOverrideEmbeddingProvider{model: "m1", dim: 2, queryText: "alpha", queryVec: []float64{1, 0}, vectors: map[string][]float64{"alpha beta": {1, 0}}}
		kb, _ := newCorpus(t, provider)
		provider.setFail(fmt.Errorf("%w: down", ErrEmbeddingUnavailable))
		assertFallback(t, kb, "alpha", "embedding_unavailable")
	})
	t.Run("provider dimension mismatch", func(t *testing.T) {
		provider := &queryOverrideEmbeddingProvider{model: "m1", dim: 2, queryText: "alpha", queryVec: []float64{1, 0}, vectors: map[string][]float64{"alpha beta": {1, 0}}}
		kb, _ := newCorpus(t, provider)
		provider.dim = 3
		assertFallback(t, kb, "alpha", "embedding_dimension")
	})
	t.Run("provider model mismatch", func(t *testing.T) {
		provider := &queryOverrideEmbeddingProvider{model: "m1", dim: 2, queryText: "alpha", queryVec: []float64{1, 0}, vectors: map[string][]float64{"alpha beta": {1, 0}}}
		kb, _ := newCorpus(t, provider)
		provider.model = "m2"
		assertFallback(t, kb, "alpha", "embedding_model")
	})
	t.Run("index missing", func(t *testing.T) {
		provider := &queryOverrideEmbeddingProvider{model: "m1", dim: 2, queryText: "alpha", queryVec: []float64{1, 0}, vectors: map[string][]float64{"alpha beta": {1, 0}}}
		store := state.NewMemory()
		legacy := NewKnowledgeBase(store, "kb")
		if _, err := legacy.Upsert(ctx, Document{ID: "a", Title: "alpha", Text: "alpha beta"}); err != nil {
			t.Fatalf("Upsert: %v", err)
		}
		kb := newHybridKB(t, store, provider, EmbeddingOnErrorFail)
		assertFallback(t, kb, "alpha", "index_missing")
	})
	t.Run("disabled provider explicit hybrid", func(t *testing.T) {
		kb := NewKnowledgeBase(state.NewMemory(), "kb")
		if _, err := kb.Upsert(ctx, Document{ID: "a", Title: "alpha", Text: "alpha beta"}); err != nil {
			t.Fatalf("Upsert: %v", err)
		}
		hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalHybrid})
		if err != nil || len(hits) == 0 || !hits[0].Fallback {
			t.Fatalf("disabled hybrid hits = %+v, %v", hits, err)
		}
		stats, err := kb.Stats(ctx)
		if err != nil || stats.LastFallbackReason != "embedding_disabled" {
			t.Fatalf("disabled fallback stats = %+v, %v", stats, err)
		}
	})
	t.Run("provider timeout falls back", func(t *testing.T) {
		provider := &queryOverrideEmbeddingProvider{model: "m1", dim: 2, queryText: "alpha", queryVec: []float64{1, 0}, vectors: map[string][]float64{"alpha beta": {1, 0}}}
		store := state.NewMemory()
		cfg := DefaultKnowledgeConfig()
		cfg.Embedding.Provider = provider
		cfg.Embedding.OnError = EmbeddingOnErrorFail
		cfg.Embedding.Timeout = 30 * time.Millisecond
		kb, err := NewKnowledgeBaseWithConfig(store, "kb", cfg)
		if err != nil {
			t.Fatalf("NewKnowledgeBaseWithConfig: %v", err)
		}
		if _, err := kb.Ingest(ctx, IngestRequest{ID: "a", Format: FormatText, Content: []byte("alpha beta")}); err != nil {
			t.Fatalf("Ingest: %v", err)
		}
		block := make(chan struct{})
		defer close(block)
		entered := make(chan struct{}, 1)
		provider.setBlock(block, entered)
		assertFallback(t, kb, "alpha", "embedding_unavailable")
	})
}

func TestHybridFiltersNamespaceIsolationAndCancellation(t *testing.T) {
	// #729：查询取消路径放入 synctest 气泡，避免依赖真实时钟等待。
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		provider := &queryOverrideEmbeddingProvider{
			model:     "m1",
			dim:       2,
			queryText: "alpha",
			queryVec:  []float64{1, 0},
			vectors: map[string][]float64{
				"alpha a": {1, 0},
				"alpha b": {0, 1},
			},
		}
		store := state.NewMemory()
		kb := newHybridKB(t, store, provider, EmbeddingOnErrorFail)
		if _, err := kb.Ingest(ctx, IngestRequest{ID: "a", Title: "a", Format: FormatText, Content: []byte("alpha a"), Metadata: map[string]string{"channel": "a", "tenant": "t1"}}); err != nil {
			t.Fatalf("Ingest a: %v", err)
		}
		if _, err := kb.Ingest(ctx, IngestRequest{ID: "b", Title: "b", Format: FormatText, Content: []byte("alpha b"), Metadata: map[string]string{"channel": "b", "tenant": "t1"}}); err != nil {
			t.Fatalf("Ingest b: %v", err)
		}
		hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalHybrid, Filters: map[string]string{"channel": "a"}})
		if err != nil || len(hits) != 1 || hits[0].Document.ID != "a" {
			t.Fatalf("filtered hybrid hits = %+v, %v", hits, err)
		}
		hits, err = kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalKeyword, Filters: map[string]string{"channel": "b"}})
		if err != nil || len(hits) != 1 || hits[0].Document.ID != "b" {
			t.Fatalf("filtered keyword hits = %+v, %v", hits, err)
		}
		hits, err = kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalHybrid, Filters: map[string]string{"tenant": "missing"}})
		if err != nil || len(hits) != 0 {
			t.Fatalf("non-matching filter hits = %+v, %v", hits, err)
		}

		// 租户/渠道隔离：state.Scoped 与不同 namespace 均不可见。
		base := state.NewMemory()
		tenantA := newHybridKB(t, state.Scoped(base, "tenant/a"), provider, EmbeddingOnErrorFail)
		tenantB := newHybridKB(t, state.Scoped(base, "tenant/b"), provider, EmbeddingOnErrorFail)
		if _, err := tenantA.Ingest(ctx, IngestRequest{ID: "private", Title: "alpha", Format: FormatText, Content: []byte("alpha a")}); err != nil {
			t.Fatalf("tenantA Ingest: %v", err)
		}
		if hits, err := tenantB.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalHybrid}); err != nil || len(hits) != 0 {
			t.Fatalf("tenantB cross hits = %+v, %v", hits, err)
		}
		if _, err := tenantB.Get(ctx, "private"); !errors.Is(err, ErrDocumentNotFound) {
			t.Fatalf("tenantB Get = %v, want ErrDocumentNotFound", err)
		}
		channelA, err := NewKnowledgeBaseWithConfig(base, "kb-channel-a", DefaultKnowledgeConfig())
		if err != nil {
			t.Fatalf("NewKnowledgeBaseWithConfig channelA: %v", err)
		}
		channelB, err := NewKnowledgeBaseWithConfig(base, "kb-channel-b", DefaultKnowledgeConfig())
		if err != nil {
			t.Fatalf("NewKnowledgeBaseWithConfig channelB: %v", err)
		}
		if _, err := channelA.Upsert(ctx, Document{ID: "only-a", Title: "alpha", Text: "alpha channel"}); err != nil {
			t.Fatalf("channelA Upsert: %v", err)
		}
		if hits, err := channelB.Query(ctx, "alpha", 5); err != nil || len(hits) != 0 {
			t.Fatalf("channelB cross hits = %+v, %v", hits, err)
		}

		// 查询取消：返回 context.Canceled，不产生 fallback 结果。
		block := make(chan struct{})
		defer close(block)
		entered := make(chan struct{}, 1)
		provider.setBlock(block, entered)
		cancelCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			_, err := kb.QueryWithOptions(cancelCtx, QueryOptions{Text: "alpha", Mode: RetrievalHybrid})
			done <- err
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("query did not call embedding provider")
		}
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled query error = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("query did not return after cancel")
		}
		provider.setBlock(nil, nil)
	})
}

func TestKnowledgeStatsAndKeywordCompatibility(t *testing.T) {
	ctx := context.Background()
	provider := &queryOverrideEmbeddingProvider{
		model:     "m1",
		dim:       2,
		queryText: "alpha",
		queryVec:  []float64{1, 0},
		vectors: map[string][]float64{
			"alpha beta": {1, 0},
		},
	}
	kb := newHybridKB(t, state.NewMemory(), provider, EmbeddingOnErrorFail)
	if _, err := kb.Ingest(ctx, IngestRequest{ID: "a", Title: "alpha", Format: FormatText, Content: []byte("alpha beta")}); err != nil {
		t.Fatalf("Ingest: %v", err)
	}
	if _, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalHybrid}); err != nil {
		t.Fatalf("Query: %v", err)
	}
	stats, err := kb.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.Documents != 1 || stats.Chunks == 0 || stats.IndexState != IndexStateReady || stats.IndexVersion != IndexSchemaVersion {
		t.Fatalf("stats = %+v", stats)
	}
	if stats.EmbeddingProvider != "override" || stats.EmbeddingModel != "m1" || stats.EmbeddingDimension != 2 {
		t.Fatalf("stats embedding = %+v", stats)
	}
	if stats.Queries != 1 || stats.HybridQueries != 1 || stats.Fallbacks != 0 || stats.LastRetrievalMode != "hybrid" {
		t.Fatalf("stats counters = %+v", stats)
	}
	if stats.IndexBytes == 0 || stats.LastQueryLatencyMS < 0 || stats.AvgQueryLatencyMS < 0 || stats.IndexGeneration == "" {
		t.Fatalf("stats metrics = %+v", stats)
	}
	if stats.RetrievalMode != string(RetrievalAuto) {
		t.Fatalf("retrieval mode = %q", stats.RetrievalMode)
	}

	// 旧路径 Upsert 更新后索引过期，状态降级且向量被跳过，但关键词仍命中。
	if _, err := kb.Upsert(ctx, Document{ID: "a", Title: "alpha", Text: "alpha beta updated"}); err != nil {
		t.Fatalf("Upsert update: %v", err)
	}
	stats, err = kb.Stats(ctx)
	if err != nil || stats.IndexState != IndexStateDegraded || stats.StaleDocuments != 1 {
		t.Fatalf("stale stats = %+v, %v", stats, err)
	}
	hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalHybrid})
	if err != nil || len(hits) == 0 || hits[0].Document.ID != "a" {
		t.Fatalf("query with stale index = %+v, %v", hits, err)
	}
	// 删除后文档/索引计数下降。
	if err := kb.Delete(ctx, "a"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	stats, err = kb.Stats(ctx)
	if err != nil || stats.Documents != 0 || stats.Chunks != 0 || stats.Deletes != 1 {
		t.Fatalf("stats after delete = %+v, %v", stats, err)
	}

	// 关闭嵌入后统计不再沿用旧索引的嵌入元数据，索引状态为 keyword_only。
	sharedStore := state.NewMemory()
	enabledKB := newHybridKB(t, sharedStore, provider, EmbeddingOnErrorFail)
	if _, err := enabledKB.Ingest(ctx, IngestRequest{ID: "shared", Title: "alpha", Format: FormatText, Content: []byte("alpha beta")}); err != nil {
		t.Fatalf("enabled Ingest: %v", err)
	}
	disabledKB, err := NewKnowledgeBaseWithConfig(sharedStore, "kb", DefaultKnowledgeConfig())
	if err != nil {
		t.Fatalf("NewKnowledgeBaseWithConfig disabled: %v", err)
	}
	disabledStats, err := disabledKB.Stats(ctx)
	if err != nil || disabledStats.IndexState != IndexStateKeywordOnly ||
		disabledStats.EmbeddingProvider != "none" || disabledStats.EmbeddingModel != "" || disabledStats.EmbeddingDimension != 0 {
		t.Fatalf("disabled stats = %+v, %v", disabledStats, err)
	}
	disabledHits, err := disabledKB.Query(ctx, "alpha", 5)
	if err != nil || len(disabledHits) != 1 || disabledHits[0].RetrievalMode != "keyword" {
		t.Fatalf("disabled keyword query = %+v, %v", disabledHits, err)
	}

	// 纯关键词 KB（默认）保持旧 BM25 行为且状态为 keyword_only/empty。
	plain := NewKnowledgeBase(state.NewMemory(), "plain")
	emptyStats, err := plain.Stats(ctx)
	if err != nil || emptyStats.IndexState != IndexStateKeywordOnly || emptyStats.EmbeddingProvider != "none" {
		t.Fatalf("empty keyword stats = %+v, %v", emptyStats, err)
	}
	if _, err := plain.Upsert(ctx, Document{ID: "doc", Title: "alpha", Text: "alpha beta"}); err != nil {
		t.Fatalf("plain Upsert: %v", err)
	}
	hits, err = plain.Query(ctx, "alpha", 5)
	if err != nil || len(hits) != 1 || hits[0].Score <= 0 || hits[0].RetrievalMode != "keyword" {
		t.Fatalf("plain keyword query = %+v, %v", hits, err)
	}
	plainStats, err := plain.Stats(ctx)
	if err != nil || plainStats.Documents != 1 || plainStats.Chunks == 0 || plainStats.IndexState != IndexStateKeywordOnly {
		t.Fatalf("plain stats = %+v, %v", plainStats, err)
	}
}

func TestKnowledgeStateSizeBoundsForBenchmarkCorpus(t *testing.T) {
	ctx := context.Background()
	store := state.NewMemory()
	provider := NewFakeEmbeddingProvider("bench-fake", 64)
	kb := newHybridKB(t, store, provider, EmbeddingOnErrorFail)
	const docs = 60
	for i := range docs {
		id := fmt.Sprintf("doc-%03d", i)
		text := fmt.Sprintf("Document %d covers deployment rollout checks, permissions and troubleshooting for component %d.", i, i%7)
		if _, err := kb.Ingest(ctx, IngestRequest{ID: id, Title: "Guide " + id, Format: FormatText, Content: []byte(text)}); err != nil {
			t.Fatalf("Ingest %s: %v", id, err)
		}
	}
	items, err := store.List(ctx, "kb", "", 0)
	if err != nil {
		t.Fatalf("List state: %v", err)
	}
	totalBytes := 0
	for _, item := range items {
		totalBytes += len(item.Key) + len(item.Value)
	}
	const maxStateBytes = 4 << 20 // 60 篇文档的基准语料状态上限 4 MiB
	if totalBytes > maxStateBytes {
		t.Fatalf("state size %d exceeds documented bound %d", totalBytes, maxStateBytes)
	}
	stats, err := kb.Stats(ctx)
	if err != nil || stats.Documents != docs || stats.Chunks > docs*64 || stats.IndexState != IndexStateReady {
		t.Fatalf("stats = %+v, %v", stats, err)
	}
	hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "deployment rollout", Mode: RetrievalHybrid, Limit: 1000})
	if err != nil || len(hits) > maxQueryTop {
		t.Fatalf("bounded query = %d hits, %v", len(hits), err)
	}
	t.Logf("benchmark corpus: docs=%d chunks=%d state_bytes=%d", stats.Documents, stats.Chunks, totalBytes)
}
