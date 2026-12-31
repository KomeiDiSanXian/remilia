// #911 回归测试：知识库索引元数据兼容性、无词元查询、Stats 块计数、
// 极端向量数值稳定性以及索引元数据去重/大小上限。
package ai

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"strings"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// issue911Provider 是可配置 provider/model/dimension 与固定向量的确定性
// 测试嵌入提供方，用于覆盖提供方切换、极端向量和超大索引记录。
type issue911Provider struct {
	provider string
	model    string
	dim      int
	vectors  map[string][]float64
	fallback []float64
	mu       sync.Mutex
	calls    int
}

func newIssue911Provider(provider, model string, dim int, fallback []float64) *issue911Provider {
	return &issue911Provider{
		provider: provider,
		model:    model,
		dim:      dim,
		vectors:  map[string][]float64{},
		fallback: append([]float64(nil), fallback...),
	}
}

func (p *issue911Provider) ModelInfo() EmbeddingModelInfo {
	return EmbeddingModelInfo{Provider: p.provider, Model: p.model, Dimension: p.dim}
}

func (p *issue911Provider) Embed(ctx context.Context, texts []string) ([]EmbeddingVector, error) {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make([]EmbeddingVector, 0, len(texts))
	for _, text := range texts {
		var vector []float64
		if configured, ok := p.vectors[text]; ok {
			vector = append([]float64(nil), configured...)
		} else if p.fallback != nil {
			vector = append([]float64(nil), p.fallback...)
		} else {
			vector = make([]float64, p.dim)
		}
		out = append(out, EmbeddingVector{Vector: vector, Model: p.model})
	}
	return out, nil
}

func (p *issue911Provider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func (p *issue911Provider) resetCalls() {
	p.mu.Lock()
	p.calls = 0
	p.mu.Unlock()
}

func issue911SetupIngest(t *testing.T, provider EmbeddingProvider, metadata map[string]string) (state.Store, *KnowledgeBase) {
	t.Helper()
	store := state.NewMemory()
	kb := newHybridKB(t, store, provider, EmbeddingOnErrorFail)
	if _, err := kb.Ingest(context.Background(), IngestRequest{
		ID:       "a",
		Title:    "alpha",
		Format:   FormatText,
		Content:  []byte("alpha beta"),
		Metadata: metadata,
	}); err != nil {
		t.Fatalf("Ingest: %v", err)
	}
	return store, kb
}

func TestKnowledgeIndexMetadataCompatibility911(t *testing.T) {
	ctx := context.Background()

	t.Run("matching provider chunker model dimension passes", func(t *testing.T) {
		provider := newIssue911Provider("alpha", "shared", 2, []float64{1, 0})
		provider.vectors["alpha beta"] = []float64{1, 0}
		_, kb := issue911SetupIngest(t, provider, nil)
		meta, err := kb.Index().Meta(ctx)
		if err != nil {
			t.Fatalf("Meta: %v", err)
		}
		if meta.EmbeddingProvider != "alpha" || meta.EmbeddingModel != "shared" ||
			meta.Dimension != 2 || meta.ChunkerVersion != ChunkerVersion {
			t.Fatalf("meta = %+v", meta)
		}
		stats, err := kb.Stats(ctx)
		if err != nil || stats.IndexState != IndexStateReady || stats.StaleDocuments != 0 {
			t.Fatalf("Stats = %+v, %v", stats, err)
		}
		hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalHybrid})
		if err != nil || len(hits) != 1 || hits[0].Fallback || hits[0].RetrievalMode != "hybrid" {
			t.Fatalf("hybrid hits = %+v, %v", hits, err)
		}
		if math.IsNaN(hits[0].Score) || math.IsInf(hits[0].Score, 0) || hits[0].VectorScore != 1 {
			t.Fatalf("hit score = %+v", hits[0])
		}

		// 未命名 provider 归一化为 custom，空 provider 名称的相同配置仍兼容。
		unnamed := newIssue911Provider("", "shared", 2, []float64{0, 1})
		unnamed.vectors["alpha beta"] = []float64{0, 1}
		unnamedStore, unnamedKB := issue911SetupIngest(t, unnamed, nil)
		unnamedMeta, err := unnamedKB.Index().Meta(ctx)
		if err != nil || unnamedMeta.EmbeddingProvider != "custom" {
			t.Fatalf("unnamed meta = %+v, %v", unnamedMeta, err)
		}
		unnamedAgain := newIssue911Provider("", "shared", 2, []float64{0, 1})
		unnamedAgain.vectors["alpha beta"] = []float64{0, 1}
		reloaded, err := NewKnowledgeBaseWithConfig(unnamedStore, "kb", KnowledgeConfig{
			Chunk:     ChunkConfig{MaxRunes: 64, OverlapRunes: 8, MaxChunks: 64},
			Embedding: EmbeddingConfig{Provider: unnamedAgain, OnError: EmbeddingOnErrorFail},
		})
		if err != nil {
			t.Fatalf("NewKnowledgeBaseWithConfig: %v", err)
		}
		stats, err = reloaded.Stats(ctx)
		if err != nil || stats.IndexState != IndexStateReady {
			t.Fatalf("unnamed same provider stats = %+v, %v", stats, err)
		}
		if hits, err := reloaded.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalHybrid}); err != nil || len(hits) != 1 || hits[0].Fallback {
			t.Fatalf("unnamed same provider hits = %+v, %v", hits, err)
		}
	})

	t.Run("provider mismatch same model and dimension falls back and stats incompatible", func(t *testing.T) {
		alpha := newIssue911Provider("alpha", "shared", 2, []float64{1, 0})
		alpha.vectors["alpha beta"] = []float64{1, 0}
		store, _ := issue911SetupIngest(t, alpha, nil)

		beta := newIssue911Provider("beta", "shared", 2, []float64{1, 0})
		beta.vectors["alpha beta"] = []float64{1, 0}
		kbBeta, err := NewKnowledgeBaseWithConfig(store, "kb", KnowledgeConfig{
			Chunk:     ChunkConfig{MaxRunes: 64, OverlapRunes: 8, MaxChunks: 64},
			Embedding: EmbeddingConfig{Provider: beta, OnError: EmbeddingOnErrorFail},
		})
		if err != nil {
			t.Fatalf("NewKnowledgeBaseWithConfig beta: %v", err)
		}
		stats, err := kbBeta.Stats(ctx)
		if err != nil || stats.IndexState != IndexStateIncompatible {
			t.Fatalf("beta Stats = %+v, %v; want incompatible", stats, err)
		}
		hits, err := kbBeta.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalHybrid})
		if err != nil || len(hits) != 1 || !hits[0].Fallback || hits[0].RetrievalMode != "keyword" {
			t.Fatalf("beta hybrid hits = %+v, %v; want keyword fallback", hits, err)
		}
		if beta.callCount() != 0 {
			t.Fatalf("beta embedding provider called %d times before metadata check", beta.callCount())
		}
		stats, err = kbBeta.Stats(ctx)
		if err != nil || stats.LastFallbackReason != "embedding_provider" {
			t.Fatalf("beta fallback stats = %+v, %v", stats, err)
		}

		// 显式 reindex 使用当前 provider 修复元数据后恢复混合检索。
		beta.resetCalls()
		stats, err = kbBeta.Reindex(ctx)
		if err != nil {
			t.Fatalf("Reindex beta: %v", err)
		}
		if stats.IndexState != IndexStateReady || stats.StaleDocuments != 0 {
			t.Fatalf("reindexed stats = %+v", stats)
		}
		meta, err := kbBeta.Index().Meta(ctx)
		if err != nil || meta.EmbeddingProvider != "beta" || meta.EmbeddingModel != "shared" || meta.Dimension != 2 {
			t.Fatalf("reindexed meta = %+v, %v", meta, err)
		}
		hits, err = kbBeta.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalHybrid})
		if err != nil || len(hits) != 1 || hits[0].Fallback || hits[0].RetrievalMode != "hybrid" {
			t.Fatalf("repaired hybrid hits = %+v, %v", hits, err)
		}
	})

	t.Run("model mismatch", func(t *testing.T) {
		alpha := newIssue911Provider("alpha", "shared", 2, []float64{1, 0})
		alpha.vectors["alpha beta"] = []float64{1, 0}
		store, _ := issue911SetupIngest(t, alpha, nil)
		changed := newIssue911Provider("alpha", "other", 2, []float64{1, 0})
		changed.vectors["alpha beta"] = []float64{1, 0}
		kb, err := NewKnowledgeBaseWithConfig(store, "kb", KnowledgeConfig{
			Chunk:     ChunkConfig{MaxRunes: 64, OverlapRunes: 8, MaxChunks: 64},
			Embedding: EmbeddingConfig{Provider: changed, OnError: EmbeddingOnErrorFail},
		})
		if err != nil {
			t.Fatalf("NewKnowledgeBaseWithConfig: %v", err)
		}
		if stats, err := kb.Stats(ctx); err != nil || stats.IndexState != IndexStateIncompatible {
			t.Fatalf("model mismatch stats = %+v, %v", stats, err)
		}
		hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalHybrid})
		if err != nil || len(hits) != 1 || !hits[0].Fallback || changed.callCount() != 0 {
			t.Fatalf("model mismatch hits = %+v, calls=%d, err=%v", hits, changed.callCount(), err)
		}
		if stats, err := kb.Stats(ctx); err != nil || stats.LastFallbackReason != "embedding_model" {
			t.Fatalf("model mismatch fallback stats = %+v, %v", stats, err)
		}
	})

	t.Run("dimension mismatch", func(t *testing.T) {
		alpha := newIssue911Provider("alpha", "shared", 2, []float64{1, 0})
		alpha.vectors["alpha beta"] = []float64{1, 0}
		store, _ := issue911SetupIngest(t, alpha, nil)
		changed := newIssue911Provider("alpha", "shared", 3, []float64{1, 0, 0})
		changed.vectors["alpha beta"] = []float64{1, 0, 0}
		kb, err := NewKnowledgeBaseWithConfig(store, "kb", KnowledgeConfig{
			Chunk:     ChunkConfig{MaxRunes: 64, OverlapRunes: 8, MaxChunks: 64},
			Embedding: EmbeddingConfig{Provider: changed, OnError: EmbeddingOnErrorFail},
		})
		if err != nil {
			t.Fatalf("NewKnowledgeBaseWithConfig: %v", err)
		}
		if stats, err := kb.Stats(ctx); err != nil || stats.IndexState != IndexStateIncompatible {
			t.Fatalf("dimension mismatch stats = %+v, %v", stats, err)
		}
		hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalHybrid})
		if err != nil || len(hits) != 1 || !hits[0].Fallback || changed.callCount() != 0 {
			t.Fatalf("dimension mismatch hits = %+v, calls=%d, err=%v", hits, changed.callCount(), err)
		}
		if stats, err := kb.Stats(ctx); err != nil || stats.LastFallbackReason != "embedding_dimension" {
			t.Fatalf("dimension mismatch fallback stats = %+v, %v", stats, err)
		}
	})

	t.Run("chunker version mismatch", func(t *testing.T) {
		provider := newIssue911Provider("alpha", "shared", 2, []float64{1, 0})
		provider.vectors["alpha beta"] = []float64{1, 0}
		store, kb := issue911SetupIngest(t, provider, nil)
		meta, err := kb.Index().Meta(ctx)
		if err != nil {
			t.Fatalf("Meta: %v", err)
		}
		badMeta := meta
		badMeta.ChunkerVersion = ChunkerVersion + 1
		rawMeta, err := jsonx.Marshal(badMeta)
		if err != nil {
			t.Fatalf("marshal bad meta: %v", err)
		}
		if err := store.Put(ctx, "kb", "idx:meta", rawMeta); err != nil {
			t.Fatalf("Put bad meta: %v", err)
		}
		if _, err := kb.Index().Meta(ctx); !errors.Is(err, ErrIndexIncompatible) {
			t.Fatalf("Meta chunker mismatch = %v, want ErrIndexIncompatible", err)
		}
		indexStats, err := kb.Index().Stats(ctx)
		if err != nil || indexStats.State != IndexStateIncompatible || indexStats.ChunkerVersion != ChunkerVersion+1 {
			t.Fatalf("index Stats chunker mismatch = %+v, %v", indexStats, err)
		}
		if stats, err := kb.Stats(ctx); err != nil || stats.IndexState != IndexStateIncompatible {
			t.Fatalf("KB Stats chunker mismatch = %+v, %v", stats, err)
		}
		provider.resetCalls()
		hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalHybrid})
		if err != nil || len(hits) != 1 || !hits[0].Fallback || provider.callCount() != 0 {
			t.Fatalf("chunker mismatch hits = %+v, calls=%d, err=%v", hits, provider.callCount(), err)
		}
		if stats, err := kb.Stats(ctx); err != nil || stats.LastFallbackReason != "index_incompatible" {
			t.Fatalf("chunker mismatch fallback stats = %+v, %v", stats, err)
		}
		// Reindex 使用当前 ChunkerVersion 修复元数据。
		stats, err := kb.Reindex(ctx)
		if err != nil || stats.IndexState != IndexStateReady {
			t.Fatalf("Reindex repair = %+v, %v", stats, err)
		}
	})
}

func TestKnowledgeTokenlessQueryReachesVectorSearch911(t *testing.T) {
	ctx := context.Background()
	provider := newIssue911Provider("p", "m", 2, []float64{1, 0})
	store := state.NewMemory()
	kb := newHybridKB(t, store, provider, EmbeddingOnErrorFail)
	if _, err := kb.Ingest(ctx, IngestRequest{
		ID:       "a",
		Title:    "alpha",
		Format:   FormatText,
		Content:  []byte("alpha beta"),
		Metadata: map[string]string{"channel": "ops"},
	}); err != nil {
		t.Fatalf("Ingest: %v", err)
	}
	direct, err := kb.Index().Query(ctx, []float64{1, 0}, 0)
	if err != nil || len(direct) != 1 {
		t.Fatalf("direct vector query = %+v, %v", direct, err)
	}

	vectorOnly := RetrievalWeights{Lexical: 0, Vector: 1}
	for _, query := range []string{"!!!", "??? ---", "🙂🙂", "……"} {
		t.Run("vector-only "+query, func(t *testing.T) {
			before := provider.callCount()
			hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: query, Mode: RetrievalHybrid, Weights: &vectorOnly})
			if err != nil {
				t.Fatalf("Query %q: %v", query, err)
			}
			if len(hits) != 1 || hits[0].Document.ID != "a" {
				t.Fatalf("hits for %q = %+v", query, hits)
			}
			hit := hits[0]
			if hit.Fallback || hit.RetrievalMode != "hybrid" || hit.LexicalScore != 0 ||
				hit.VectorScore != 1 || hit.Score != 1 || len(hit.Chunks) != 1 {
				t.Fatalf("hit for %q = %+v", query, hit)
			}
			if provider.callCount() == before {
				t.Fatalf("tokenless hybrid query %q did not call embedding provider", query)
			}
		})
	}

	// 默认混合权重下无词元查询同样通过向量分获得命中。
	hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "!!!", Mode: RetrievalHybrid})
	if err != nil || len(hits) != 1 || hits[0].Fallback || hits[0].RetrievalMode != "hybrid" ||
		hits[0].LexicalScore != 0 || hits[0].Score != 0.5 {
		t.Fatalf("default weight tokenless hits = %+v, %v", hits, err)
	}

	// 关键词模式与 vector weight=0 保持原有空词元行为且不调用嵌入。
	provider.resetCalls()
	if hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "!!!", Mode: RetrievalKeyword}); err != nil || len(hits) != 0 {
		t.Fatalf("keyword tokenless hits = %+v, %v", hits, err)
	}
	if hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "!!!", Mode: RetrievalHybrid, Weights: &RetrievalWeights{Lexical: 1, Vector: 0}}); err != nil || len(hits) != 0 {
		t.Fatalf("zero-vector-weight tokenless hits = %+v, %v", hits, err)
	}
	if provider.callCount() != 0 {
		t.Fatalf("keyword-only tokenless path called provider %d times", provider.callCount())
	}

	// 普通关键词查询行为不变。
	if hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalKeyword}); err != nil ||
		len(hits) != 1 || hits[0].RetrievalMode != "keyword" || hits[0].Score <= 0 {
		t.Fatalf("normal keyword query = %+v, %v", hits, err)
	}
	plain := NewKnowledgeBase(state.NewMemory(), "plain")
	if _, err := plain.Upsert(ctx, Document{ID: "p", Title: "alpha", Text: "alpha beta"}); err != nil {
		t.Fatalf("plain Upsert: %v", err)
	}
	if hits, err := plain.Query(ctx, "!!!", 5); err != nil || len(hits) != 0 {
		t.Fatalf("plain keyword tokenless query = %+v, %v", hits, err)
	}
}

func TestKnowledgeStatsChunksAuthoritative911(t *testing.T) {
	ctx := context.Background()

	t.Run("stale upsert keeps document chunk count", func(t *testing.T) {
		provider := newIssue911Provider("p", "m", 2, []float64{1, 0})
		_, kb := issue911SetupIngest(t, provider, nil)
		if _, err := kb.Upsert(ctx, Document{ID: "b", Title: "beta", Text: "beta gamma"}); err != nil {
			t.Fatalf("Upsert b: %v", err)
		}
		docA, err := kb.Get(ctx, "a")
		if err != nil {
			t.Fatalf("Get a: %v", err)
		}
		docB, err := kb.Get(ctx, "b")
		if err != nil {
			t.Fatalf("Get b: %v", err)
		}
		wantChunks := len(docA.ChunkRefs) + len(docB.ChunkRefs)
		if wantChunks != 2 {
			t.Fatalf("document chunks = %d, want 2", wantChunks)
		}
		indexStats, err := kb.Index().Stats(ctx)
		if err != nil || indexStats.Chunks != 1 {
			t.Fatalf("index stats before Upsert = %+v, %v; want 1 indexed chunk", indexStats, err)
		}
		stats, err := kb.Stats(ctx)
		if err != nil {
			t.Fatalf("Stats: %v", err)
		}
		if stats.Documents != 2 || stats.Chunks != wantChunks || stats.StaleDocuments != 1 || stats.IndexState != IndexStateDegraded {
			t.Fatalf("stale stats = %+v, want docs=2 chunks=%d stale=1 degraded", stats, wantChunks)
		}
	})

	t.Run("multi chunk stale document remains authoritative", func(t *testing.T) {
		store := state.NewMemory()
		provider := newIssue911Provider("p", "m", 2, []float64{1, 0})
		cfg := DefaultKnowledgeConfig()
		cfg.Chunk = ChunkConfig{MaxRunes: 16, OverlapRunes: 0, MaxChunks: 64}
		cfg.Embedding.Provider = provider
		cfg.Embedding.OnError = EmbeddingOnErrorFail
		kb, err := NewKnowledgeBaseWithConfig(store, "kb", cfg)
		if err != nil {
			t.Fatalf("NewKnowledgeBaseWithConfig: %v", err)
		}
		if _, err := kb.Ingest(ctx, IngestRequest{ID: "a", Title: "a", Format: FormatText, Content: []byte("alpha beta gamma delta epsilon zeta")}); err != nil {
			t.Fatalf("Ingest a: %v", err)
		}
		if _, err := kb.Upsert(ctx, Document{ID: "b", Title: "b", Text: strings.Repeat("beta gamma delta ", 4)}); err != nil {
			t.Fatalf("Upsert b: %v", err)
		}
		docA, _ := kb.Get(ctx, "a")
		docB, _ := kb.Get(ctx, "b")
		wantChunks := len(docA.ChunkRefs) + len(docB.ChunkRefs)
		if len(docA.ChunkRefs) < 2 || len(docB.ChunkRefs) < 2 {
			t.Fatalf("setup chunks a=%d b=%d, want multi-chunk", len(docA.ChunkRefs), len(docB.ChunkRefs))
		}
		indexStats, err := kb.Index().Stats(ctx)
		if err != nil || indexStats.Chunks >= wantChunks {
			t.Fatalf("index stats = %+v, %v; want fewer than document chunks %d", indexStats, err, wantChunks)
		}
		stats, err := kb.Stats(ctx)
		if err != nil || stats.Chunks != wantChunks || stats.Documents != 2 || stats.IndexState != IndexStateDegraded {
			t.Fatalf("multi-chunk stale stats = %+v, %v; want chunks=%d degraded", stats, err, wantChunks)
		}
	})

	t.Run("corrupt index record and meta keep document chunk count", func(t *testing.T) {
		provider := newIssue911Provider("p", "m", 2, []float64{1, 0})
		store, kb := issue911SetupIngest(t, provider, nil)
		if _, err := kb.Ingest(ctx, IngestRequest{ID: "b", Title: "b", Format: FormatText, Content: []byte("beta gamma")}); err != nil {
			t.Fatalf("Ingest b: %v", err)
		}
		meta, err := kb.Index().Meta(ctx)
		if err != nil {
			t.Fatalf("Meta: %v", err)
		}
		if err := store.Put(ctx, "kb", "idx:g:"+meta.Generation+":doc:a", []byte("{broken")); err != nil {
			t.Fatalf("Put corrupt index record: %v", err)
		}
		stats, err := kb.Stats(ctx)
		if err != nil || stats.Documents != 2 || stats.Chunks != 2 || stats.IndexState != IndexStateCorrupt || stats.IndexCorrupt == 0 {
			t.Fatalf("corrupt record stats = %+v, %v", stats, err)
		}
		if err := store.Put(ctx, "kb", "idx:meta", []byte("{broken-meta")); err != nil {
			t.Fatalf("Put corrupt meta: %v", err)
		}
		stats, err = kb.Stats(ctx)
		if err != nil || stats.Documents != 2 || stats.Chunks != 2 || stats.IndexState != IndexStateCorrupt || stats.IndexCorrupt == 0 {
			t.Fatalf("corrupt meta stats = %+v, %v", stats, err)
		}
	})

	t.Run("partial index and keyword only keep document chunk count", func(t *testing.T) {
		provider := newIssue911Provider("p", "m", 2, []float64{1, 0})
		store, kb := issue911SetupIngest(t, provider, nil)
		if _, err := kb.Ingest(ctx, IngestRequest{ID: "b", Title: "b", Format: FormatText, Content: []byte("beta gamma")}); err != nil {
			t.Fatalf("Ingest b: %v", err)
		}
		if err := kb.Index().DeleteDocument(ctx, "b"); err != nil {
			t.Fatalf("DeleteDocument b: %v", err)
		}
		stats, err := kb.Stats(ctx)
		if err != nil || stats.Documents != 2 || stats.Chunks != 2 || stats.StaleDocuments != 1 || stats.IndexState != IndexStateDegraded {
			t.Fatalf("partial index stats = %+v, %v", stats, err)
		}
		// 关闭嵌入后索引状态为 keyword_only，仍不得用索引块数覆盖权威文档块数。
		keyword := NewKnowledgeBase(store, "kb")
		stats, err = keyword.Stats(ctx)
		if err != nil || stats.Documents != 2 || stats.Chunks != 2 || stats.IndexState != IndexStateKeywordOnly {
			t.Fatalf("keyword-only stats = %+v, %v", stats, err)
		}
	})
}

func TestVectorMathExtremeFiniteAndInvalidVectors911(t *testing.T) {
	max := math.MaxFloat64
	assertFinite := func(t *testing.T, label string, value float64) {
		t.Helper()
		if math.IsNaN(value) || math.IsInf(value, 0) {
			t.Fatalf("%s = %v, want finite", label, value)
		}
	}

	t.Run("scaled norm and cosine", func(t *testing.T) {
		normSingle := vectorNorm([]float64{max, 0})
		assertFinite(t, "vectorNorm([MaxFloat64,0])", normSingle)
		if normSingle <= 0 {
			t.Fatalf("vectorNorm([MaxFloat64,0]) = %v, want > 0", normSingle)
		}
		normBoth := vectorNorm([]float64{max, max})
		assertFinite(t, "vectorNorm([MaxFloat64,MaxFloat64])", normBoth)
		if normBoth <= 0 {
			t.Fatalf("vectorNorm([MaxFloat64,MaxFloat64]) = %v, want > 0", normBoth)
		}
		assertFinite(t, "cosine same", cosineSimilarity([]float64{max, 0}, normSingle, []float64{max, 0}))
		if score := cosineSimilarity([]float64{max, 0}, normSingle, []float64{max, 0}); score != 1 {
			t.Fatalf("same extreme score = %v, want 1", score)
		}
		if score := cosineSimilarity([]float64{max, 0}, normSingle, []float64{0, max}); score != 0 {
			t.Fatalf("orthogonal extreme score = %v, want 0", score)
		}
		if score := cosineSimilarity([]float64{max, 0}, normSingle, []float64{-max, 0}); score != -1 {
			t.Fatalf("opposite extreme score = %v, want -1", score)
		}
		score := cosineSimilarity([]float64{max, max}, normBoth, []float64{max, max})
		assertFinite(t, "cosine all max", score)
		if score < 0.99 || score > 1 {
			t.Fatalf("all-max score = %v, want ~1", score)
		}
		for _, invalid := range [][]float64{{math.NaN(), 0}, {math.Inf(1), 0}, {math.Inf(-1), 0}} {
			assertFinite(t, "invalid vectorNorm", vectorNorm(invalid))
			assertFinite(t, "invalid cosine", cosineSimilarity(invalid, 1, []float64{1, 0}))
			assertFinite(t, "invalid cosine b", cosineSimilarity([]float64{1, 0}, 1, invalid))
		}
	})

	t.Run("index rejects invalid vectors and scores extreme finite vectors", func(t *testing.T) {
		ctx := context.Background()
		index := NewStateVectorIndex(state.NewMemory(), "kb")
		meta := testIndexMeta()
		extreme := []float64{max, 0}
		if err := index.PutDocument(ctx, meta, testIndexDoc("a", "hash-a", extreme)); err != nil {
			t.Fatalf("PutDocument extreme: %v", err)
		}
		matches, err := index.Query(ctx, []float64{max, 0}, 0)
		if err != nil || len(matches) != 1 {
			t.Fatalf("Query extreme = %+v, %v", matches, err)
		}
		assertFinite(t, "extreme match score", matches[0].Score)
		if matches[0].Score != 1 {
			t.Fatalf("extreme match score = %v, want 1", matches[0].Score)
		}
		for _, name := range []string{"nan", "inf"} {
			bad := []float64{math.Inf(1), 0}
			if name == "nan" {
				bad = []float64{math.NaN(), 0}
			}
			if err := index.PutDocument(ctx, meta, testIndexDoc("bad-"+name, "hash", bad)); !errors.Is(err, ErrEmbeddingInvalid) {
				t.Fatalf("PutDocument %s = %v, want ErrEmbeddingInvalid", name, err)
			}
			if _, err := index.Query(ctx, bad, 0); !errors.Is(err, ErrEmbeddingInvalid) {
				t.Fatalf("Query %s = %v, want ErrEmbeddingInvalid", name, err)
			}
		}
		if err := validateIndexDocument(testIndexDoc("bad", "hash", []float64{math.NaN(), 0}), meta); !errors.Is(err, ErrEmbeddingInvalid) {
			t.Fatalf("validateIndexDocument NaN = %v, want ErrEmbeddingInvalid", err)
		}
	})

	t.Run("hybrid query with extreme provider vectors stays finite and deterministic", func(t *testing.T) {
		ctx := context.Background()
		provider := newIssue911Provider("p", "m", 2, nil)
		provider.vectors["alpha doc"] = []float64{max, 0}
		provider.vectors["beta doc"] = []float64{0, max}
		provider.vectors["alpha"] = []float64{max, 0}
		kb := newHybridKB(t, state.NewMemory(), provider, EmbeddingOnErrorFail)
		for _, req := range []IngestRequest{
			{ID: "a", Title: "alpha", Format: FormatText, Content: []byte("alpha doc")},
			{ID: "b", Title: "beta", Format: FormatText, Content: []byte("beta doc")},
		} {
			if _, err := kb.Ingest(ctx, req); err != nil {
				t.Fatalf("Ingest %s: %v", req.ID, err)
			}
		}
		first, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalHybrid})
		if err != nil || len(first) == 0 {
			t.Fatalf("hybrid query extreme = %+v, %v", first, err)
		}
		for i, hit := range first {
			assertFinite(t, fmt.Sprintf("hit[%d].Score", i), hit.Score)
			assertFinite(t, fmt.Sprintf("hit[%d].LexicalScore", i), hit.LexicalScore)
			assertFinite(t, fmt.Sprintf("hit[%d].VectorScore", i), hit.VectorScore)
			for j, chunk := range hit.Chunks {
				assertFinite(t, fmt.Sprintf("hit[%d].Chunks[%d].Score", i, j), chunk.Score)
			}
		}
		if first[0].Document.ID != "a" || first[0].Fallback || first[0].VectorScore != 1 {
			t.Fatalf("extreme ranking first = %+v", first[0])
		}
		second, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalHybrid})
		if err != nil || len(second) != len(first) {
			t.Fatalf("second query = %+v, %v", second, err)
		}
		for i := range first {
			if first[i].Document.ID != second[i].Document.ID || first[i].Score != second[i].Score {
				t.Fatalf("extreme ranking not deterministic at %d: %+v vs %+v", i, first[i], second[i])
			}
		}
		stats, err := kb.Stats(ctx)
		if err != nil || stats.IndexState != IndexStateReady {
			t.Fatalf("extreme stats = %+v, %v", stats, err)
		}
	})

	t.Run("provider NaN and Inf vectors rejected with keyword fallback", func(t *testing.T) {
		ctx := context.Background()
		provider := newIssue911Provider("p", "m", 2, []float64{1, 0})
		store := state.NewMemory()
		kb := newHybridKB(t, store, provider, EmbeddingOnErrorFail)
		if _, err := kb.Ingest(ctx, IngestRequest{ID: "a", Title: "alpha", Format: FormatText, Content: []byte("alpha beta")}); err != nil {
			t.Fatalf("Ingest: %v", err)
		}
		provider.vectors["alpha"] = []float64{math.NaN(), 0}
		hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalHybrid})
		if err != nil || len(hits) != 1 || !hits[0].Fallback || hits[0].RetrievalMode != "keyword" {
			t.Fatalf("NaN provider query hits = %+v, %v", hits, err)
		}
		assertFinite(t, "fallback hit score", hits[0].Score)
		if stats, err := kb.Stats(ctx); err != nil || stats.LastFallbackReason != "embedding_invalid" {
			t.Fatalf("NaN provider fallback stats = %+v, %v", stats, err)
		}
		provider.vectors["gamma"] = []float64{math.Inf(1), 0}
		if _, err := kb.Ingest(ctx, IngestRequest{ID: "bad", Title: "bad", Format: FormatText, Content: []byte("gamma")}); !errors.Is(err, ErrEmbeddingInvalid) {
			t.Fatalf("Ingest Inf vector error = %v, want ErrEmbeddingInvalid", err)
		}
		if _, err := kb.Get(ctx, "bad"); !errors.Is(err, ErrDocumentNotFound) {
			t.Fatalf("Get failed ingest doc = %v, want ErrDocumentNotFound", err)
		}
		if stats, err := kb.Stats(ctx); err != nil || stats.Documents != 1 {
			t.Fatalf("stats after invalid ingest = %+v, %v", stats, err)
		}
	})
}

func TestIndexMetadataDeduplicationAndEncodedSizeBounds911(t *testing.T) {
	ctx := context.Background()

	metadata := make(map[string]string, 50)
	for i := range 50 {
		metadata[fmt.Sprintf("meta-%02d", i)] = fmt.Sprintf("value-%02d-%s", i, strings.Repeat("x", 90))
	}
	sentinel := metadata["meta-00"]

	newMetadataKB := func(t *testing.T, provider EmbeddingProvider) (*KnowledgeBase, state.Store) {
		t.Helper()
		store := state.NewMemory()
		cfg := DefaultKnowledgeConfig()
		cfg.Chunk = ChunkConfig{MaxRunes: 16, OverlapRunes: 0, MaxChunks: 128}
		cfg.Embedding.Provider = provider
		cfg.Embedding.OnError = EmbeddingOnErrorFail
		kb, err := NewKnowledgeBaseWithConfig(store, "kb", cfg)
		if err != nil {
			t.Fatalf("NewKnowledgeBaseWithConfig: %v", err)
		}
		return kb, store
	}

	t.Run("metadata stored once and hit metadata reconstructed", func(t *testing.T) {
		provider := newIssue911Provider("p", "m", 2, []float64{1, 0})
		kb, store := newMetadataKB(t, provider)
		result, err := kb.Ingest(ctx, IngestRequest{
			ID:       "big",
			Title:    "big",
			Format:   FormatText,
			Content:  []byte(strings.Repeat("alpha beta gamma ", 10)),
			Metadata: metadata,
		})
		if err != nil {
			t.Fatalf("Ingest: %v", err)
		}
		if result.ChunkCount < 5 {
			t.Fatalf("chunk count = %d, want >= 5", result.ChunkCount)
		}
		meta, err := kb.Index().Meta(ctx)
		if err != nil {
			t.Fatalf("Meta: %v", err)
		}
		raw, err := store.Get(ctx, "kb", "idx:g:"+meta.Generation+":doc:big")
		if err != nil {
			t.Fatalf("Get raw index record: %v", err)
		}
		if len(raw) > maxIndexDocumentBytes {
			t.Fatalf("raw index record size = %d, exceeds %d", len(raw), maxIndexDocumentBytes)
		}
		var indexed IndexDocument
		if err := jsonx.Unmarshal(raw, &indexed); err != nil {
			t.Fatalf("Unmarshal index record: %v", err)
		}
		if len(indexed.Metadata) != len(metadata) || !maps.Equal(indexed.Metadata, metadata) {
			t.Fatalf("document metadata stored once mismatch: got %d keys, want %d", len(indexed.Metadata), len(metadata))
		}
		if len(indexed.Chunks) != result.ChunkCount {
			t.Fatalf("index chunks = %d, want %d", len(indexed.Chunks), result.ChunkCount)
		}
		for i, chunk := range indexed.Chunks {
			if len(chunk.Metadata) != 0 {
				t.Fatalf("chunk %d stored duplicated metadata: %d keys", i, len(chunk.Metadata))
			}
		}
		if count := strings.Count(string(raw), sentinel); count != 1 {
			t.Fatalf("metadata sentinel encoded %d times in index record, want 1", count)
		}
		stored, ok, err := kb.Index().GetDocument(ctx, "big")
		if err != nil || !ok || !maps.Equal(stored.Metadata, metadata) {
			t.Fatalf("GetDocument = ok=%v metadata=%d err=%v", ok, len(stored.Metadata), err)
		}
		for i, chunk := range stored.Chunks {
			if len(chunk.Metadata) != 0 {
				t.Fatalf("GetDocument chunk %d metadata duplicated: %d keys", i, len(chunk.Metadata))
			}
		}

		hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalHybrid})
		if err != nil || len(hits) != 1 || hits[0].Fallback {
			t.Fatalf("hybrid query = %+v, %v", hits, err)
		}
		if len(hits[0].Chunks) == 0 {
			t.Fatalf("hybrid hit missing chunks: %+v", hits[0])
		}
		chunkMeta := hits[0].Chunks[0].Metadata
		if chunkMeta["meta-00"] != sentinel || chunkMeta["document_id"] != "big" ||
			chunkMeta["chunk_id"] == "" || chunkMeta["format"] != "text" {
			t.Fatalf("reconstructed hit chunk metadata = %+v", chunkMeta)
		}
	})

	t.Run("legacy duplicated record readable and reindex compacts", func(t *testing.T) {
		provider := newIssue911Provider("p", "m", 2, []float64{1, 0})
		kb, store := newMetadataKB(t, provider)
		if _, err := kb.Ingest(ctx, IngestRequest{
			ID:       "legacy",
			Title:    "legacy",
			Format:   FormatText,
			Content:  []byte("alpha beta gamma delta epsilon"),
			Metadata: metadata,
		}); err != nil {
			t.Fatalf("Ingest: %v", err)
		}
		doc, err := kb.Get(ctx, "legacy")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		meta, err := kb.Index().Meta(ctx)
		if err != nil {
			t.Fatalf("Meta: %v", err)
		}
		key := "idx:g:" + meta.Generation + ":doc:legacy"
		raw, err := store.Get(ctx, "kb", key)
		if err != nil {
			t.Fatalf("Get raw: %v", err)
		}
		var legacy IndexDocument
		if err := jsonx.Unmarshal(raw, &legacy); err != nil {
			t.Fatalf("Unmarshal raw: %v", err)
		}
		legacy.Metadata = nil
		for i := range legacy.Chunks {
			legacy.Chunks[i].Metadata = chunkMetadata(doc, doc.ChunkRefs[i], len(doc.ChunkRefs))
		}
		legacyRaw, err := jsonx.Marshal(legacy)
		if err != nil {
			t.Fatalf("Marshal legacy: %v", err)
		}
		if err := store.Put(ctx, "kb", key, legacyRaw); err != nil {
			t.Fatalf("Put legacy: %v", err)
		}
		if strings.Count(string(legacyRaw), sentinel) != len(legacy.Chunks) {
			t.Fatalf("legacy fixture should duplicate metadata per chunk")
		}
		stats, err := kb.Stats(ctx)
		if err != nil || stats.IndexState != IndexStateReady || stats.Chunks != len(doc.ChunkRefs) {
			t.Fatalf("legacy stats = %+v, %v", stats, err)
		}
		hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalHybrid})
		if err != nil || len(hits) != 1 || hits[0].Fallback || hits[0].Chunks[0].Metadata["meta-00"] != sentinel {
			t.Fatalf("legacy hybrid query = %+v, %v", hits, err)
		}
		if _, err := kb.Reindex(ctx); err != nil {
			t.Fatalf("Reindex legacy: %v", err)
		}
		meta, err = kb.Index().Meta(ctx)
		if err != nil {
			t.Fatalf("Meta after reindex: %v", err)
		}
		raw, err = store.Get(ctx, "kb", "idx:g:"+meta.Generation+":doc:legacy")
		if err != nil {
			t.Fatalf("Get compacted raw: %v", err)
		}
		var compacted IndexDocument
		if err := jsonx.Unmarshal(raw, &compacted); err != nil {
			t.Fatalf("Unmarshal compacted: %v", err)
		}
		if !maps.Equal(compacted.Metadata, metadata) || strings.Count(string(raw), sentinel) != 1 {
			t.Fatalf("compacted metadata mismatch: keys=%d sentinel_count=%d",
				len(compacted.Metadata), strings.Count(string(raw), sentinel))
		}
		for i, chunk := range compacted.Chunks {
			if len(chunk.Metadata) != 0 {
				t.Fatalf("compacted chunk %d metadata = %+v, want empty", i, chunk.Metadata)
			}
		}
	})

	t.Run("oversized encoded records rejected on write with rollback", func(t *testing.T) {
		index := NewStateVectorIndex(state.NewMemory(), "kb")
		meta := testIndexMeta()
		oversized := testIndexDoc("big", "hash-big", []float64{1, 0})
		oversized.Metadata = map[string]string{"blob": strings.Repeat("z", maxIndexDocumentBytes+1024)}
		if err := index.PutDocument(ctx, meta, oversized); !errors.Is(err, ErrDocumentTooLarge) {
			t.Fatalf("PutDocument oversized = %v, want ErrDocumentTooLarge", err)
		}
		if _, err := index.Meta(ctx); !errors.Is(err, ErrIndexNotBuilt) {
			t.Fatalf("Meta after oversized fresh PutDocument = %v, want ErrIndexNotBuilt", err)
		}

		// 已有索引在拒绝超大写入/重建后保持不变。
		small := testIndexDoc("a", "hash-a", []float64{1, 0})
		if err := index.PutDocument(ctx, meta, small); err != nil {
			t.Fatalf("PutDocument small: %v", err)
		}
		before, err := index.Meta(ctx)
		if err != nil {
			t.Fatalf("Meta before oversized: %v", err)
		}
		if err := index.PutDocument(ctx, meta, oversized); !errors.Is(err, ErrDocumentTooLarge) {
			t.Fatalf("PutDocument oversized existing = %v, want ErrDocumentTooLarge", err)
		}
		if err := index.Rebuild(ctx, meta, []IndexDocument{small, oversized}); !errors.Is(err, ErrDocumentTooLarge) {
			t.Fatalf("Rebuild oversized = %v, want ErrDocumentTooLarge", err)
		}
		after, err := index.Meta(ctx)
		if err != nil || after.Generation != before.Generation {
			t.Fatalf("meta changed after rejected oversized writes: %+v -> %+v, %v", before, after, err)
		}
		matches, err := index.Query(ctx, []float64{1, 0}, 0)
		if err != nil || len(matches) != 1 || matches[0].DocumentID != "a" {
			t.Fatalf("existing index lost after oversized rejection: %+v, %v", matches, err)
		}
	})

	t.Run("knowledgebase ingest rejects oversized index record and rolls back", func(t *testing.T) {
		dim := maxEmbeddingDimension
		extreme := make([]float64, dim)
		for i := range extreme {
			extreme[i] = 0.123456789
		}
		provider := newIssue911Provider("p", "m", dim, extreme)
		store := state.NewMemory()
		cfg := DefaultKnowledgeConfig()
		cfg.Chunk = ChunkConfig{MaxRunes: 16, OverlapRunes: 0, MaxChunks: 128}
		cfg.Embedding.Provider = provider
		cfg.Embedding.OnError = EmbeddingOnErrorFail
		kb, err := NewKnowledgeBaseWithConfig(store, "kb", cfg)
		if err != nil {
			t.Fatalf("NewKnowledgeBaseWithConfig: %v", err)
		}
		content := strings.Repeat("alpha beta gamma ", 40)
		_, err = kb.Ingest(ctx, IngestRequest{ID: "huge-index", Title: "huge", Format: FormatText, Content: []byte(content)})
		if !errors.Is(err, ErrDocumentTooLarge) {
			t.Fatalf("oversized index ingest error = %v, want ErrDocumentTooLarge", err)
		}
		if count, err := kb.Count(ctx); err != nil || count != 0 {
			t.Fatalf("Count after oversized index ingest = %d, %v", count, err)
		}
		if _, err := kb.Get(ctx, "huge-index"); !errors.Is(err, ErrDocumentNotFound) {
			t.Fatalf("Get after oversized rollback = %v, want ErrDocumentNotFound", err)
		}
		if _, err := kb.Index().Meta(ctx); !errors.Is(err, ErrIndexNotBuilt) {
			t.Fatalf("Meta after oversized rollback = %v, want ErrIndexNotBuilt", err)
		}
	})

	t.Run("oversized stored index record treated as corrupt and reindex repairs", func(t *testing.T) {
		provider := newIssue911Provider("p", "m", 2, []float64{1, 0})
		kb, store := newMetadataKB(t, provider)
		if _, err := kb.Ingest(ctx, IngestRequest{ID: "a", Title: "alpha", Format: FormatText, Content: []byte("alpha beta")}); err != nil {
			t.Fatalf("Ingest: %v", err)
		}
		meta, err := kb.Index().Meta(ctx)
		if err != nil {
			t.Fatalf("Meta: %v", err)
		}
		key := "idx:g:" + meta.Generation + ":doc:a"
		oversizedRaw := []byte(`{"schema_version":1,"document_id":"a","chunks":[],"padding":"` + strings.Repeat("x", maxIndexDocumentBytes) + `"}`)
		if err := store.Put(ctx, "kb", key, oversizedRaw); err != nil {
			t.Fatalf("Put oversized raw: %v", err)
		}
		index := kb.Index()
		if _, ok, err := index.GetDocument(ctx, "a"); !errors.Is(err, ErrIndexCorrupt) || ok {
			t.Fatalf("GetDocument oversized raw = ok=%v err=%v, want ErrIndexCorrupt", ok, err)
		}
		docs, err := index.ListDocuments(ctx)
		if !errors.Is(err, ErrIndexCorrupt) || len(docs) != 0 {
			t.Fatalf("ListDocuments oversized raw = %d docs, %v, want ErrIndexCorrupt", len(docs), err)
		}
		if _, err := index.Query(ctx, []float64{1, 0}, 0); !errors.Is(err, ErrIndexCorrupt) {
			t.Fatalf("Query oversized raw = %v, want ErrIndexCorrupt", err)
		}
		stats, err := kb.Stats(ctx)
		if err != nil || stats.IndexState != IndexStateCorrupt || stats.IndexCorrupt == 0 || stats.Chunks != 1 {
			t.Fatalf("Stats oversized raw = %+v, %v", stats, err)
		}
		hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalHybrid})
		if err != nil || len(hits) != 1 || !hits[0].Fallback || hits[0].RetrievalMode != "keyword" {
			t.Fatalf("hybrid query oversized raw = %+v, %v", hits, err)
		}
		if stats, err = kb.Stats(ctx); err != nil || stats.LastFallbackReason != "index_corrupt" {
			t.Fatalf("oversized raw fallback stats = %+v, %v", stats, err)
		}
		stats, err = kb.Reindex(ctx)
		if err != nil || stats.IndexState != IndexStateReady || stats.IndexCorrupt != 0 {
			t.Fatalf("Reindex repair oversized raw = %+v, %v", stats, err)
		}
	})
}
