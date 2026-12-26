package ai

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

// switchEmbeddingProvider 是可控的测试嵌入提供方：支持阻塞、失败和恢复。
type switchEmbeddingProvider struct {
	mu      sync.Mutex
	model   string
	dim     int
	fail    error
	block   chan struct{}
	entered chan struct{}
	calls   int
}

func newSwitchEmbeddingProvider(dim int) *switchEmbeddingProvider {
	return &switchEmbeddingProvider{model: "test-embed", dim: dim}
}

func (p *switchEmbeddingProvider) ModelInfo() EmbeddingModelInfo {
	return EmbeddingModelInfo{Provider: "test", Model: p.model, Dimension: p.dim}
}

func (p *switchEmbeddingProvider) Embed(ctx context.Context, texts []string) ([]EmbeddingVector, error) {
	p.mu.Lock()
	p.calls++
	fail := p.fail
	block := p.block
	entered := p.entered
	model := p.model
	dim := p.dim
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
		out = append(out, EmbeddingVector{Vector: fakeEmbeddingVector(text, dim), Model: model})
	}
	return out, nil
}

func (p *switchEmbeddingProvider) setFail(err error) {
	p.mu.Lock()
	p.fail = err
	p.mu.Unlock()
}

func (p *switchEmbeddingProvider) setBlock(block, entered chan struct{}) {
	p.mu.Lock()
	p.block = block
	p.entered = entered
	p.mu.Unlock()
}

// atomicHookPutStore 支持在 Put 前后注入失败或取消，用于验证摄入原子性。
type atomicHookPutStore struct {
	state.Store
	mu        sync.Mutex
	calls     int
	listCalls atomic.Int64
	beforePut func(call int, namespace, key string) error
	afterPut  func(call int, namespace, key string)
}

func (s *atomicHookPutStore) List(ctx context.Context, namespace, prefix string, limit int) ([]state.KV, error) {
	s.listCalls.Add(1)
	return s.Store.List(ctx, namespace, prefix, limit)
}

func (s *atomicHookPutStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	s.mu.Lock()
	s.calls++
	call := s.calls
	before := s.beforePut
	after := s.afterPut
	s.mu.Unlock()
	if before != nil {
		if err := before(call, namespace, key); err != nil {
			return err
		}
	}
	if err := s.Store.Put(ctx, namespace, key, value, opts...); err != nil {
		return err
	}
	if after != nil {
		after(call, namespace, key)
	}
	return nil
}

func newHybridKB(t *testing.T, store state.Store, provider EmbeddingProvider, onError EmbeddingOnError) *KnowledgeBase {
	t.Helper()
	cfg := DefaultKnowledgeConfig()
	cfg.Chunk = ChunkConfig{MaxRunes: 64, OverlapRunes: 8, MaxChunks: 64}
	cfg.Embedding.Provider = provider
	cfg.Embedding.OnError = onError
	cfg.Retrieval.Mode = RetrievalAuto
	kb, err := NewKnowledgeBaseWithConfig(store, "kb", cfg)
	if err != nil {
		t.Fatalf("NewKnowledgeBaseWithConfig: %v", err)
	}
	return kb
}

func TestIngestDuplicateUpdateAtomicAndIdempotent(t *testing.T) {
	ctx := context.Background()
	provider := newSwitchEmbeddingProvider(16)
	kb := newHybridKB(t, state.NewMemory(), provider, EmbeddingOnErrorFail)
	fixed := time.Date(2026, 12, 19, 2, 0, 0, 0, time.UTC)
	kb.now = func() time.Time { return fixed }

	first, err := kb.Ingest(ctx, IngestRequest{
		ID:      "doc-1",
		Title:   "Deploy",
		Format:  FormatMarkdown,
		Content: []byte("# Deploy\nalpha beta gamma\n## Rollback\nstop old process"),
		Metadata: map[string]string{
			"channel": "ops",
			"source":  "docs/deploy.md",
		},
	})
	if err != nil {
		t.Fatalf("Ingest first: %v", err)
	}
	if !first.Created || first.Updated || first.ChunkCount == 0 || len(first.Chunks) != first.ChunkCount {
		t.Fatalf("first result = %+v", first)
	}
	if !first.Embedded {
		t.Fatal("expected embedded=true")
	}
	metaBefore, err := kb.Index().Meta(ctx)
	if err != nil {
		t.Fatalf("Meta: %v", err)
	}
	indexBefore, ok, err := kb.Index().GetDocument(ctx, "doc-1")
	if err != nil || !ok {
		t.Fatalf("GetDocument before = %+v, %v, %v", indexBefore, ok, err)
	}

	// 重复相同摄入幂等：不重写文档/索引，返回相同分块 ID。
	again, err := kb.Ingest(ctx, IngestRequest{
		ID:      "doc-1",
		Title:   "Deploy",
		Format:  FormatMarkdown,
		Content: []byte("# Deploy\nalpha beta gamma\n## Rollback\nstop old process"),
		Metadata: map[string]string{
			"channel": "ops",
			"source":  "docs/deploy.md",
		},
	})
	if err != nil {
		t.Fatalf("Ingest again: %v", err)
	}
	if !again.Unchanged || again.Created || again.Updated || again.ChunkCount != first.ChunkCount {
		t.Fatalf("repeat result = %+v", again)
	}
	for i := range first.Chunks {
		if first.Chunks[i].ID != again.Chunks[i].ID || first.Chunks[i].Text != again.Chunks[i].Text {
			t.Fatalf("chunk %d changed on repeat: %+v vs %+v", i, first.Chunks[i], again.Chunks[i])
		}
	}
	got, err := kb.Get(ctx, "doc-1")
	if err != nil || !got.UpdatedAt.Equal(fixed) {
		t.Fatalf("doc after repeat = %+v, %v", got, err)
	}
	if stats, err := kb.Stats(ctx); err != nil || stats.Ingestions != 1 {
		t.Fatalf("stats after repeat = %+v, %v", stats, err)
	}

	// 更新同一 ID：原子替换文档、分块与索引。
	updated, err := kb.Ingest(ctx, IngestRequest{
		ID:      "doc-1",
		Title:   "Deploy v2",
		Format:  FormatText,
		Content: []byte("delta epsilon only new content"),
		Metadata: map[string]string{
			"channel": "ops",
		},
	})
	if err != nil {
		t.Fatalf("Ingest update: %v", err)
	}
	if updated.Created || !updated.Updated || updated.Unchanged || updated.ChunkCount == 0 {
		t.Fatalf("update result = %+v", updated)
	}
	for _, oldChunk := range first.Chunks {
		for _, newChunk := range updated.Chunks {
			if oldChunk.ID == newChunk.ID {
				t.Fatalf("old chunk id reused after content update: %s", oldChunk.ID)
			}
		}
	}
	got, err = kb.Get(ctx, "doc-1")
	if err != nil || got.Text != "delta epsilon only new content" || got.Title != "Deploy v2" {
		t.Fatalf("doc after update = %+v, %v", got, err)
	}
	if count, err := kb.Count(ctx); err != nil || count != 1 {
		t.Fatalf("Count = %d, %v", count, err)
	}
	indexAfter, ok, err := kb.Index().GetDocument(ctx, "doc-1")
	if err != nil || !ok {
		t.Fatalf("GetDocument after = %+v, %v, %v", indexAfter, ok, err)
	}
	if indexAfter.ContentHash != got.ContentHash || len(indexAfter.Chunks) != len(updated.Chunks) {
		t.Fatalf("index after update = %+v, doc hash = %q", indexAfter, got.ContentHash)
	}
	metaAfter, err := kb.Index().Meta(ctx)
	if err != nil {
		t.Fatalf("Meta after: %v", err)
	}
	if metaAfter.Generation != metaBefore.Generation {
		t.Fatalf("incremental update changed generation %q -> %q", metaBefore.Generation, metaAfter.Generation)
	}
}

func TestIngestCancelMidEmbeddingLeavesPreviousIntact(t *testing.T) {
	// #729：嵌入阻塞与取消使用 synctest 虚拟时钟，避免真实超时等待。
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		provider := newSwitchEmbeddingProvider(16)
		kb := newHybridKB(t, state.NewMemory(), provider, EmbeddingOnErrorFail)
		first, err := kb.Ingest(ctx, IngestRequest{ID: "doc-1", Title: "v1", Format: FormatText, Content: []byte("alpha beta gamma")})
		if err != nil {
			t.Fatalf("Ingest v1: %v", err)
		}
		indexBefore, _, err := kb.Index().GetDocument(ctx, "doc-1")
		if err != nil {
			t.Fatalf("GetDocument v1: %v", err)
		}

		block := make(chan struct{})
		entered := make(chan struct{}, 1)
		provider.setBlock(block, entered)
		cancelCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			_, err := kb.Ingest(cancelCtx, IngestRequest{ID: "doc-1", Title: "v2", Format: FormatText, Content: []byte("completely different")})
			done <- err
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("embedding provider was not called")
		}
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled ingest error = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("ingest did not return after cancel")
		}
		provider.setBlock(nil, nil)
		got, err := kb.Get(ctx, "doc-1")
		if err != nil || got.Text != "alpha beta gamma" || got.Title != "v1" || got.ContentHash != first.Document.ContentHash {
			t.Fatalf("document changed after canceled ingest: %+v, %v", got, err)
		}
		indexAfter, _, err := kb.Index().GetDocument(ctx, "doc-1")
		if err != nil {
			t.Fatalf("GetDocument after cancel: %v", err)
		}
		if indexAfter.ContentHash != indexBefore.ContentHash || len(indexAfter.Chunks) != len(indexBefore.Chunks) {
			t.Fatalf("index changed after canceled ingest: %+v vs %+v", indexAfter, indexBefore)
		}
	})
}

func TestIngestCancelBetweenDocumentAndIndexWritesRollsBack(t *testing.T) {
	ctx := context.Background()
	base := state.NewMemory()
	hook := &atomicHookPutStore{Store: base}
	provider := newSwitchEmbeddingProvider(16)
	cfg := DefaultKnowledgeConfig()
	cfg.Embedding.Provider = provider
	cfg.Embedding.OnError = EmbeddingOnErrorFail
	kb, err := NewKnowledgeBaseWithConfig(hook, "kb", cfg)
	if err != nil {
		t.Fatalf("NewKnowledgeBaseWithConfig: %v", err)
	}
	if _, err := kb.Ingest(ctx, IngestRequest{ID: "doc-1", Title: "v1", Format: FormatText, Content: []byte("alpha beta")}); err != nil {
		t.Fatalf("Ingest v1: %v", err)
	}
	indexBefore, _, err := kb.Index().GetDocument(ctx, "doc-1")
	if err != nil {
		t.Fatalf("GetDocument v1: %v", err)
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	hook.mu.Lock()
	hook.calls = 0
	hook.beforePut = nil
	hook.afterPut = func(call int, namespace, key string) {
		if strings.HasPrefix(key, "doc:") {
			cancel()
		}
	}
	hook.mu.Unlock()
	_, err = kb.Ingest(cancelCtx, IngestRequest{ID: "doc-1", Title: "v2", Format: FormatText, Content: []byte("new content")})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel between writes = %v, want context.Canceled", err)
	}
	hook.mu.Lock()
	hook.afterPut = nil
	hook.mu.Unlock()
	got, err := kb.Get(ctx, "doc-1")
	if err != nil || got.Title != "v1" || got.Text != "alpha beta" {
		t.Fatalf("doc after rollback = %+v, %v", got, err)
	}
	indexAfter, _, err := kb.Index().GetDocument(ctx, "doc-1")
	if err != nil || indexAfter.ContentHash != indexBefore.ContentHash {
		t.Fatalf("index after rollback = %+v, %v", indexAfter, err)
	}
}

func TestIngestIndexWriteFailureRollsBackDocument(t *testing.T) {
	ctx := context.Background()
	base := state.NewMemory()
	hook := &atomicHookPutStore{Store: base}
	provider := newSwitchEmbeddingProvider(16)
	cfg := DefaultKnowledgeConfig()
	cfg.Embedding.Provider = provider
	cfg.Embedding.OnError = EmbeddingOnErrorFail
	kb, err := NewKnowledgeBaseWithConfig(hook, "kb", cfg)
	if err != nil {
		t.Fatalf("NewKnowledgeBaseWithConfig: %v", err)
	}
	if _, err := kb.Ingest(ctx, IngestRequest{ID: "doc-1", Title: "v1", Format: FormatText, Content: []byte("alpha beta")}); err != nil {
		t.Fatalf("Ingest v1: %v", err)
	}
	indexBefore, _, err := kb.Index().GetDocument(ctx, "doc-1")
	if err != nil {
		t.Fatalf("GetDocument v1: %v", err)
	}
	backendErr := errors.New("index write failed")
	hook.mu.Lock()
	hook.calls = 0
	hook.beforePut = func(call int, namespace, key string) error {
		if strings.HasPrefix(key, "idx:g:") {
			return backendErr
		}
		return nil
	}
	hook.mu.Unlock()
	_, err = kb.Ingest(ctx, IngestRequest{ID: "doc-1", Title: "v2", Format: FormatText, Content: []byte("new content")})
	if !errors.Is(err, backendErr) {
		t.Fatalf("index write failure = %v, want backend error", err)
	}
	hook.mu.Lock()
	hook.beforePut = nil
	hook.mu.Unlock()
	got, err := kb.Get(ctx, "doc-1")
	if err != nil || got.Title != "v1" || got.Text != "alpha beta" {
		t.Fatalf("doc after index failure rollback = %+v, %v", got, err)
	}
	indexAfter, _, err := kb.Index().GetDocument(ctx, "doc-1")
	if err != nil || indexAfter.ContentHash != indexBefore.ContentHash {
		t.Fatalf("index after failed write = %+v, %v", indexAfter, err)
	}
}

func TestIngestEmbeddingFailureContractFailAndFallback(t *testing.T) {
	ctx := context.Background()
	provider := newSwitchEmbeddingProvider(16)
	providerErr := fmt.Errorf("%w: upstream down", ErrEmbeddingUnavailable)

	t.Run("fail preserves previous", func(t *testing.T) {
		provider.setFail(nil)
		kb := newHybridKB(t, state.NewMemory(), provider, EmbeddingOnErrorFail)
		first, err := kb.Ingest(ctx, IngestRequest{ID: "doc-1", Title: "v1", Format: FormatText, Content: []byte("alpha beta")})
		if err != nil {
			t.Fatalf("Ingest v1: %v", err)
		}
		indexBefore, _, _ := kb.Index().GetDocument(ctx, "doc-1")
		provider.setFail(providerErr)
		defer provider.setFail(nil)
		_, err = kb.Ingest(ctx, IngestRequest{ID: "doc-1", Title: "v2", Format: FormatText, Content: []byte("new content")})
		if !errors.Is(err, ErrEmbeddingUnavailable) {
			t.Fatalf("fail-mode ingest error = %v, want ErrEmbeddingUnavailable", err)
		}
		got, err := kb.Get(ctx, "doc-1")
		if err != nil || got.Title != "v1" || got.ContentHash != first.Document.ContentHash {
			t.Fatalf("doc changed after failed ingest: %+v, %v", got, err)
		}
		indexAfter, _, err := kb.Index().GetDocument(ctx, "doc-1")
		if err != nil || indexAfter.ContentHash != indexBefore.ContentHash {
			t.Fatalf("index changed after failed ingest: %+v, %v", indexAfter, err)
		}
		// 关键词查询仍可用。
		hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalKeyword})
		if err != nil || len(hits) == 0 || hits[0].Document.ID != "doc-1" {
			t.Fatalf("keyword query after failure = %+v, %v", hits, err)
		}
	})

	t.Run("fallback stores without vectors then reindex recovers", func(t *testing.T) {
		provider.setFail(nil)
		kb := newHybridKB(t, state.NewMemory(), provider, EmbeddingOnErrorFallback)
		if _, err := kb.Ingest(ctx, IngestRequest{ID: "doc-1", Title: "v1", Format: FormatText, Content: []byte("alpha beta")}); err != nil {
			t.Fatalf("Ingest v1: %v", err)
		}
		provider.setFail(providerErr)
		result, err := kb.Ingest(ctx, IngestRequest{ID: "doc-1", Title: "v2", Format: FormatText, Content: []byte("alpha beta gamma")})
		if err != nil {
			t.Fatalf("fallback ingest: %v", err)
		}
		if !result.EmbeddingFallback || result.Embedded {
			t.Fatalf("fallback result = %+v", result)
		}
		got, err := kb.Get(ctx, "doc-1")
		if err != nil || got.Title != "v2" || got.Text != "alpha beta gamma" {
			t.Fatalf("doc after fallback ingest = %+v, %v", got, err)
		}
		stats, err := kb.Stats(ctx)
		if err != nil {
			t.Fatalf("Stats: %v", err)
		}
		if stats.IndexState != IndexStateDegraded || stats.IndexCorrupt != 0 {
			t.Fatalf("stats after fallback ingest = %+v", stats)
		}
		hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalHybrid})
		if err != nil || len(hits) == 0 || !hits[0].Fallback {
			t.Fatalf("hybrid query while provider down = %+v, %v", hits, err)
		}
		if stats, err = kb.Stats(ctx); err != nil || stats.Fallbacks == 0 || stats.LastFallbackReason != "embedding_unavailable" {
			t.Fatalf("fallback stats = %+v, %v", stats, err)
		}
		provider.setFail(nil)
		stats, err = kb.Reindex(ctx)
		if err != nil {
			t.Fatalf("Reindex: %v", err)
		}
		if stats.IndexState != IndexStateReady || stats.StaleDocuments != 0 {
			t.Fatalf("stats after reindex = %+v", stats)
		}
		hits, err = kb.QueryWithOptions(ctx, QueryOptions{Text: "gamma", Mode: RetrievalHybrid})
		if err != nil || len(hits) == 0 || hits[0].Fallback || hits[0].RetrievalMode != "hybrid" {
			t.Fatalf("hybrid query after reindex = %+v, %v", hits, err)
		}
	})

	t.Run("recovery on next identical ingest after provider outage", func(t *testing.T) {
		provider.setFail(nil)
		kb := newHybridKB(t, state.NewMemory(), provider, EmbeddingOnErrorFallback)
		fixed := time.Date(2026, 12, 19, 2, 0, 0, 0, time.UTC)
		kb.now = func() time.Time { return fixed }
		req := IngestRequest{ID: "doc-1", Title: "v1", Format: FormatText, Content: []byte("alpha beta gamma")}
		first, err := kb.Ingest(ctx, req)
		if err != nil {
			t.Fatalf("Ingest v1: %v", err)
		}
		if err := kb.Delete(ctx, "doc-1"); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		provider.setFail(providerErr)
		if _, err := kb.Ingest(ctx, IngestRequest{ID: "doc-1", Title: "v2", Format: FormatText, Content: []byte("alpha beta delta")}); err != nil {
			t.Fatalf("fallback ingest: %v", err)
		}
		provider.setFail(nil)
		recovered, err := kb.Ingest(ctx, IngestRequest{ID: "doc-1", Title: "v2", Format: FormatText, Content: []byte("alpha beta delta")})
		if err != nil {
			t.Fatalf("recovery ingest: %v", err)
		}
		if recovered.Unchanged || !recovered.Embedded {
			t.Fatalf("recovery result = %+v", recovered)
		}
		got, err := kb.Get(ctx, "doc-1")
		if err != nil || !got.UpdatedAt.Equal(fixed) || got.ContentHash == first.Document.ContentHash {
			t.Fatalf("doc after recovery = %+v, %v", got, err)
		}
		stats, err := kb.Stats(ctx)
		if err != nil || stats.IndexState != IndexStateReady || stats.StaleDocuments != 0 {
			t.Fatalf("stats after recovery = %+v, %v", stats, err)
		}
		hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "delta", Mode: RetrievalHybrid})
		if err != nil || len(hits) == 0 || hits[0].Fallback || hits[0].RetrievalMode != "hybrid" {
			t.Fatalf("hybrid query after recovery = %+v, %v", hits, err)
		}
		// 索引新鲜后重复摄入仍幂等。
		again, err := kb.Ingest(ctx, IngestRequest{ID: "doc-1", Title: "v2", Format: FormatText, Content: []byte("alpha beta delta")})
		if err != nil || !again.Unchanged {
			t.Fatalf("repeat after recovery = %+v, %v", again, err)
		}
	})
}

func TestIngestKeywordFallbackAfterDisablingEmbeddings(t *testing.T) {
	ctx := context.Background()
	store := state.NewMemory()
	provider := newSwitchEmbeddingProvider(16)
	hybrid := newHybridKB(t, store, provider, EmbeddingOnErrorFail)
	if _, err := hybrid.Ingest(ctx, IngestRequest{ID: "embedded", Title: "Embedded", Format: FormatText, Content: []byte("alpha beta")}); err != nil {
		t.Fatalf("Ingest embedded: %v", err)
	}
	if _, err := hybrid.Reindex(ctx); err != nil {
		t.Fatalf("Reindex: %v", err)
	}

	// 回滚到关键词模式（provider=none）后继续摄入新文档仍应成功，
	// 旧文档可读，关键词检索包含新旧文档。
	keyword := NewKnowledgeBase(store, "kb")
	if _, err := keyword.Ingest(ctx, IngestRequest{ID: "keyword", Title: "Keyword", Format: FormatText, Content: []byte("alpha gamma")}); err != nil {
		t.Fatalf("Ingest while embeddings disabled: %v", err)
	}
	got, err := keyword.Get(ctx, "keyword")
	if err != nil || got.Title != "Keyword" || len(got.ChunkRefs) == 0 {
		t.Fatalf("keyword doc = %+v, %v", got, err)
	}
	hits, err := keyword.Query(ctx, "alpha", 5)
	if err != nil || len(hits) != 2 {
		t.Fatalf("keyword query = %+v, %v", hits, err)
	}
	if stats, err := keyword.Stats(ctx); err != nil || stats.Documents != 2 || stats.IndexState != IndexStateKeywordOnly {
		t.Fatalf("keyword stats = %+v, %v", stats, err)
	}

	// 重新启用嵌入需要显式 reindex；重建后混合检索覆盖全部文档。
	reenabled := newHybridKB(t, store, provider, EmbeddingOnErrorFail)
	stats, err := reenabled.Reindex(ctx)
	if err != nil || stats.Documents != 2 || stats.IndexState != IndexStateReady {
		t.Fatalf("reindex after re-enable = %+v, %v", stats, err)
	}
	hits, err = reenabled.QueryWithOptions(ctx, QueryOptions{Text: "gamma", Mode: RetrievalHybrid})
	if err != nil || len(hits) == 0 || hits[0].Fallback {
		t.Fatalf("hybrid after re-enable = %+v, %v", hits, err)
	}
}

func TestIngestPersistenceAndMigrationAcrossBackends(t *testing.T) {
	ctx := context.Background()
	for _, backend := range []string{"filestore", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			dir := t.TempDir()
			var store state.Store
			var reopen func() state.Store
			closeStore := func() {}
			if backend == "filestore" {
				fs, err := filestore.Open(filestore.Config{Dir: dir})
				if err != nil {
					t.Fatalf("filestore.Open: %v", err)
				}
				store = fs
				reopen = func() state.Store {
					fs2, err := filestore.Open(filestore.Config{Dir: dir})
					if err != nil {
						t.Fatalf("filestore.Open reopen: %v", err)
					}
					return fs2
				}
			} else {
				path := filepath.Join(dir, "state.db")
				ss, err := sqlitestore.Open(sqlitestore.Config{Path: path})
				if err != nil {
					t.Fatalf("sqlitestore.Open: %v", err)
				}
				store = ss
				closeStore = func() { _ = ss.Close() }
				reopen = func() state.Store {
					ss2, err := sqlitestore.Open(sqlitestore.Config{Path: path})
					if err != nil {
						t.Fatalf("sqlitestore.Open reopen: %v", err)
					}
					closeStore = func() { _ = ss2.Close() }
					return ss2
				}
			}
			defer func() { closeStore() }()

			// 旧文档（无索引）迁移：先以默认关键词 KB Upsert。
			legacy := NewKnowledgeBase(store, "kb")
			if _, err := legacy.Upsert(ctx, Document{ID: "legacy", Title: "Legacy", Text: "old document about deployment"}); err != nil {
				t.Fatalf("legacy Upsert: %v", err)
			}
			provider := newSwitchEmbeddingProvider(16)
			kb := newHybridKB(t, store, provider, EmbeddingOnErrorFail)
			stats, err := kb.Stats(ctx)
			if err != nil {
				t.Fatalf("Stats: %v", err)
			}
			if stats.IndexState != IndexStateMissing {
				t.Fatalf("legacy stats index state = %q, want missing (%+v)", stats.IndexState, stats)
			}
			if _, err := kb.Ingest(ctx, IngestRequest{ID: "fresh", Title: "Fresh", Format: FormatText, Content: []byte("new document about deployment rollout")}); err != nil {
				t.Fatalf("Ingest fresh: %v", err)
			}
			if _, err := kb.Reindex(ctx); err != nil {
				t.Fatalf("Reindex: %v", err)
			}
			// 旧文档数据无损。
			legacyDoc, err := kb.Get(ctx, "legacy")
			if err != nil || legacyDoc.Title != "Legacy" || legacyDoc.Text != "old document about deployment" {
				t.Fatalf("legacy doc after reindex = %+v, %v", legacyDoc, err)
			}
			queryText := "deployment rollout"
			firstHits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: queryText, Mode: RetrievalHybrid})
			if err != nil || len(firstHits) < 2 {
				t.Fatalf("hybrid query before restart = %+v, %v", firstHits, err)
			}
			stats, err = kb.Stats(ctx)
			if err != nil || stats.IndexState != IndexStateReady || stats.Documents != 2 {
				t.Fatalf("stats before restart = %+v, %v", stats, err)
			}

			closeStore()
			store2 := reopen()
			kb2 := newHybridKB(t, store2, newSwitchEmbeddingProvider(16), EmbeddingOnErrorFail)
			secondHits, err := kb2.QueryWithOptions(ctx, QueryOptions{Text: queryText, Mode: RetrievalHybrid})
			if err != nil {
				t.Fatalf("hybrid query after restart: %v", err)
			}
			if len(secondHits) != len(firstHits) {
				t.Fatalf("hits count after restart = %d, want %d", len(secondHits), len(firstHits))
			}
			for i := range firstHits {
				if secondHits[i].Document.ID != firstHits[i].Document.ID || secondHits[i].Score != firstHits[i].Score || secondHits[i].RetrievalMode != "hybrid" {
					t.Fatalf("ranking differs after restart at %d: %+v vs %+v", i, firstHits[i], secondHits[i])
				}
			}
			stats2, err := kb2.Stats(ctx)
			if err != nil || stats2.IndexState != IndexStateReady || stats2.Documents != 2 || stats2.Chunks != stats.Chunks {
				t.Fatalf("stats after restart = %+v (before %+v), %v", stats2, stats, err)
			}
			// 重复 reindex 幂等且不丢数据。
			stats3, err := kb2.Reindex(ctx)
			if err != nil || stats3.Documents != 2 || stats3.Chunks != stats.Chunks || stats3.IndexState != IndexStateReady {
				t.Fatalf("reindex idempotent = %+v, %v", stats3, err)
			}
			thirdHits, err := kb2.QueryWithOptions(ctx, QueryOptions{Text: queryText, Mode: RetrievalHybrid})
			if err != nil || len(thirdHits) != len(firstHits) {
				t.Fatalf("hits after reindex = %+v, %v", thirdHits, err)
			}
			for i := range firstHits {
				if thirdHits[i].Document.ID != firstHits[i].Document.ID || thirdHits[i].Score != firstHits[i].Score {
					t.Fatalf("ranking changed after reindex at %d", i)
				}
			}
		})
	}
}

func TestReindexCorruptionIncompatibilityAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		base := state.NewMemory()
		provider := newSwitchEmbeddingProvider(16)
		kb := newHybridKB(t, base, provider, EmbeddingOnErrorFail)
		for _, id := range []string{"a", "b"} {
			if _, err := kb.Ingest(ctx, IngestRequest{ID: id, Title: id, Format: FormatText, Content: []byte("alpha beta " + id)}); err != nil {
				t.Fatalf("Ingest %s: %v", id, err)
			}
		}
		if _, err := kb.Reindex(ctx); err != nil {
			t.Fatalf("Reindex: %v", err)
		}
		meta, err := kb.Index().Meta(ctx)
		if err != nil {
			t.Fatalf("Meta: %v", err)
		}
		// 损坏单个索引文档记录。
		corruptKey := "idx:g:" + meta.Generation + ":doc:a"
		if err := base.Put(ctx, "kb", corruptKey, []byte("{corrupt")); err != nil {
			t.Fatalf("Put corrupt: %v", err)
		}
		stats, err := kb.Stats(ctx)
		if err != nil || stats.IndexState != IndexStateCorrupt || stats.IndexCorrupt == 0 {
			t.Fatalf("stats after corrupt = %+v, %v", stats, err)
		}
		hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalHybrid})
		if err != nil || len(hits) == 0 || !hits[0].Fallback {
			t.Fatalf("hybrid query corrupt = %+v, %v", hits, err)
		}
		stats, err = kb.Stats(ctx)
		if err != nil || stats.LastFallbackReason != "index_corrupt" {
			t.Fatalf("fallback reason after corrupt = %+v, %v", stats, err)
		}
		if _, err := kb.Reindex(ctx); err != nil {
			t.Fatalf("Reindex repair: %v", err)
		}
		stats, err = kb.Stats(ctx)
		if err != nil || stats.IndexState != IndexStateReady || stats.IndexCorrupt != 0 {
			t.Fatalf("stats after repair = %+v, %v", stats, err)
		}

		// 不兼容索引版本。
		badMeta := meta
		badMeta.SchemaVersion = IndexSchemaVersion + 99
		rawMeta, _ := jsonx.Marshal(badMeta)
		if err := base.Put(ctx, "kb", "idx:meta", rawMeta); err != nil {
			t.Fatalf("Put bad meta: %v", err)
		}
		stats, err = kb.Stats(ctx)
		if err != nil || stats.IndexState != IndexStateIncompatible {
			t.Fatalf("stats incompatible = %+v, %v", stats, err)
		}
		hits, err = kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalHybrid})
		if err != nil || len(hits) == 0 || !hits[0].Fallback {
			t.Fatalf("hybrid query incompatible = %+v, %v", hits, err)
		}
		stats, err = kb.Stats(ctx)
		if err != nil || stats.LastFallbackReason != "index_incompatible" {
			t.Fatalf("fallback reason incompatible = %+v, %v", stats, err)
		}
		if _, err := kb.Reindex(ctx); err != nil {
			t.Fatalf("Reindex incompatible repair: %v", err)
		}

		// Reindex 取消/失败保留旧索引。
		metaBefore, err := kb.Index().Meta(ctx)
		if err != nil {
			t.Fatalf("Meta before cancel: %v", err)
		}
		block := make(chan struct{})
		entered := make(chan struct{}, 1)
		provider.setBlock(block, entered)
		cancelCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			_, err := kb.Reindex(cancelCtx)
			done <- err
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("reindex did not call embedding provider")
		}
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled reindex = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("reindex did not return after cancel")
		}
		provider.setBlock(nil, nil)
		metaAfter, err := kb.Index().Meta(ctx)
		if err != nil || metaAfter.Generation != metaBefore.Generation {
			t.Fatalf("meta changed after canceled reindex: %+v -> %+v, %v", metaBefore, metaAfter, err)
		}
		stats, err = kb.Stats(ctx)
		if err != nil || stats.IndexState != IndexStateReady {
			t.Fatalf("stats after canceled reindex = %+v, %v", stats, err)
		}
		hits, err = kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha", Mode: RetrievalHybrid})
		if err != nil || len(hits) == 0 || hits[0].Fallback {
			t.Fatalf("hybrid query after canceled reindex = %+v, %v", hits, err)
		}
	})
}

func TestIngestConcurrentOperationsNoLostUpdates(t *testing.T) {
	ctx := context.Background()
	store := state.NewMemory()
	provider := newSwitchEmbeddingProvider(8)
	kb := newHybridKB(t, store, provider, EmbeddingOnErrorFail)
	for i := range 4 {
		if _, err := kb.Ingest(ctx, IngestRequest{
			ID:      fmt.Sprintf("old-%d", i),
			Title:   "old",
			Format:  FormatText,
			Content: []byte("legacy alpha document"),
		}); err != nil {
			t.Fatalf("Ingest old: %v", err)
		}
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, 64)
	for w := range 4 {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			<-start
			for i := range 4 {
				id := fmt.Sprintf("new-%d-%d", w, i)
				if _, err := kb.Ingest(ctx, IngestRequest{
					ID:      id,
					Title:   id,
					Format:  FormatText,
					Content: []byte("concurrent alpha beta document " + id),
				}); err != nil {
					errCh <- fmt.Errorf("ingest %s: %w", id, err)
				}
			}
		}(w)
	}
	wg.Go(func() {
		<-start
		for i := range 4 {
			if err := kb.Delete(ctx, fmt.Sprintf("old-%d", i)); err != nil {
				errCh <- fmt.Errorf("delete old-%d: %w", i, err)
			}
		}
	})
	for r := range 3 {
		wg.Add(1)
		go func(r int) {
			defer wg.Done()
			<-start
			for i := range 12 {
				if _, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "alpha beta", Mode: RetrievalHybrid}); err != nil {
					errCh <- fmt.Errorf("query %d/%d: %w", r, i, err)
				}
			}
		}(r)
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent error: %v", err)
	}
	count, err := kb.Count(ctx)
	if err != nil || count != 16 {
		t.Fatalf("Count after concurrency = %d, %v; want 16", count, err)
	}
	for w := range 4 {
		for i := range 4 {
			id := fmt.Sprintf("new-%d-%d", w, i)
			doc, err := kb.Get(ctx, id)
			if err != nil || doc.ID != id {
				t.Fatalf("lost document %s: %+v, %v", id, doc, err)
			}
			if _, ok, err := kb.Index().GetDocument(ctx, id); err != nil || !ok {
				t.Fatalf("lost index document %s: ok=%v err=%v", id, ok, err)
			}
		}
	}
	stats, err := kb.Stats(ctx)
	if err != nil || stats.Documents != 16 || stats.IndexState != IndexStateReady || stats.StaleDocuments != 0 {
		t.Fatalf("stats after concurrency = %+v, %v", stats, err)
	}
}

type dynamicDimEmbeddingProvider struct {
	mu     sync.Mutex
	dim    int
	fail   error
	output int
}

func (p *dynamicDimEmbeddingProvider) ModelInfo() EmbeddingModelInfo {
	p.mu.Lock()
	defer p.mu.Unlock()
	return EmbeddingModelInfo{Provider: "dynamic", Model: "dyn-model", Dimension: p.dim}
}

func (p *dynamicDimEmbeddingProvider) Embed(ctx context.Context, texts []string) ([]EmbeddingVector, error) {
	p.mu.Lock()
	fail := p.fail
	output := p.output
	p.mu.Unlock()
	if fail != nil {
		return nil, fail
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make([]EmbeddingVector, 0, len(texts))
	for _, text := range texts {
		out = append(out, EmbeddingVector{Vector: fakeEmbeddingVector(text, output), Model: "dyn-model"})
	}
	p.mu.Lock()
	if p.dim == 0 {
		p.dim = output
	}
	p.mu.Unlock()
	return out, nil
}

// TestIngestDimensionZeroFallbackRecovery 覆盖 OpenAI 默认 dimension=0 的恢复与
// 回退路径：未知维度 fallback 建索引后恢复，既可升级维度，也可在 provider
// 维度未知时向已有维度索引写入 fallback 文档而不被误判不兼容。
func TestIngestDimensionZeroFallbackRecovery(t *testing.T) {
	ctx := context.Background()
	provider := &dynamicDimEmbeddingProvider{output: 4}
	cfg := DefaultKnowledgeConfig()
	cfg.Chunk = ChunkConfig{MaxRunes: 64, OverlapRunes: 8, MaxChunks: 64}
	cfg.Embedding.Provider = provider
	cfg.Embedding.OnError = EmbeddingOnErrorFallback
	kb, err := NewKnowledgeBaseWithConfig(state.NewMemory(), "kb", cfg)
	if err != nil {
		t.Fatalf("NewKnowledgeBaseWithConfig: %v", err)
	}
	provider.mu.Lock()
	provider.fail = fmt.Errorf("%w: down", ErrEmbeddingUnavailable)
	provider.mu.Unlock()
	req := IngestRequest{ID: "doc-1", Title: "Doc", Format: FormatText, Content: []byte("alpha beta gamma")}
	if _, err := kb.Ingest(ctx, req); err != nil {
		t.Fatalf("fallback Ingest: %v", err)
	}
	meta, err := kb.Index().Meta(ctx)
	if err != nil || meta.Dimension != 0 {
		t.Fatalf("meta after unknown-dimension fallback = %+v, %v", meta, err)
	}
	// provider 恢复：重复摄入相同内容应补嵌入并升级索引维度。
	provider.mu.Lock()
	provider.fail = nil
	provider.mu.Unlock()
	recovered, err := kb.Ingest(ctx, req)
	if err != nil {
		t.Fatalf("recovered Ingest: %v", err)
	}
	if recovered.Unchanged || !recovered.Embedded {
		t.Fatalf("recovered result = %+v", recovered)
	}
	meta, err = kb.Index().Meta(ctx)
	if err != nil || meta.Dimension != 4 {
		t.Fatalf("meta after recovery = %+v, %v", meta, err)
	}
	if hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "gamma", Mode: RetrievalHybrid}); err != nil || len(hits) == 0 || hits[0].Fallback {
		t.Fatalf("hybrid query after recovery = %+v, %v", hits, err)
	}

	// 新进程（ModelInfo 维度再次为 0）且 provider 故障时，fallback 写入
	// 已有维度索引仍应成功并保留原维度。
	restartedProvider := &dynamicDimEmbeddingProvider{output: 4, fail: fmt.Errorf("%w: down", ErrEmbeddingUnavailable)}
	restarted, err := NewKnowledgeBaseWithConfig(kb.store, "kb", KnowledgeConfig{
		Chunk:     cfg.Chunk,
		Embedding: EmbeddingConfig{Provider: restartedProvider, OnError: EmbeddingOnErrorFallback},
	})
	if err != nil {
		t.Fatalf("restarted KB: %v", err)
	}
	if _, err := restarted.Ingest(ctx, IngestRequest{ID: "doc-2", Title: "Doc2", Format: FormatText, Content: []byte("delta epsilon")}); err != nil {
		t.Fatalf("fallback ingest into dimension 4 index: %v", err)
	}
	meta, err = restarted.Index().Meta(ctx)
	if err != nil || meta.Dimension != 4 {
		t.Fatalf("meta after restarted fallback = %+v, %v", meta, err)
	}
	stats, err := restarted.Stats(ctx)
	if err != nil || stats.IndexState != IndexStateDegraded {
		t.Fatalf("stats after restarted fallback = %+v, %v", stats, err)
	}
}

func TestIngestLargeDocumentCompatibility(t *testing.T) {
	ctx := context.Background()
	kb := NewKnowledgeBase(state.NewMemory(), "kb")
	fixed := time.Date(2026, 12, 19, 2, 0, 0, 0, time.UTC)
	kb.now = func() time.Time { return fixed }
	// 旧 Upsert 可接受接近 512 KiB 的文本；默认分块需容纳其块数（>512）与引用开销。
	text := strings.Repeat("a", 300<<10)
	doc, err := kb.Upsert(ctx, Document{ID: "large", Title: "Large", Text: text})
	if err != nil {
		t.Fatalf("Upsert large document: %v", err)
	}
	if len(doc.ChunkRefs) <= 512 || len(doc.ChunkRefs) > maxChunksLimit {
		t.Fatalf("large chunk count = %d, want >512 and <=%d", len(doc.ChunkRefs), maxChunksLimit)
	}
	got, err := kb.Get(ctx, "large")
	if err != nil || len(got.Text) != len(text) || len(got.ChunkRefs) != len(doc.ChunkRefs) {
		t.Fatalf("Get large = %d bytes/%d chunks, %v", len(got.Text), len(got.ChunkRefs), err)
	}
	chunks, err := kb.Chunks(ctx, "large")
	if err != nil || len(chunks) != len(doc.ChunkRefs) {
		t.Fatalf("Chunks large = %d, %v", len(chunks), err)
	}
	// Ingest 同样接受默认配置下的大文本（校验基础大小和存储上限分离）。
	large, err := kb.Ingest(ctx, IngestRequest{ID: "large-ingest", Title: "Large Ingest", Format: FormatText, Content: []byte(strings.Repeat("b", 400<<10))})
	if err != nil {
		t.Fatalf("Ingest large document: %v", err)
	}
	if large.ChunkCount <= 512 || large.ChunkCount > maxChunksLimit {
		t.Fatalf("large ingest chunks = %d", large.ChunkCount)
	}
	// 超过基础输入上限仍被清晰拒绝。
	if _, err := kb.Ingest(ctx, IngestRequest{Format: FormatText, Content: []byte(strings.Repeat("c", MaxIngestBytes+1))}); !errors.Is(err, ErrDocumentTooLarge) {
		t.Fatalf("oversize ingest error = %v, want ErrDocumentTooLarge", err)
	}
}

func TestIncrementalIndexMutationsDoNotRescan(t *testing.T) {
	ctx := context.Background()
	base := state.NewMemory()
	hook := &atomicHookPutStore{Store: base}
	provider := newSwitchEmbeddingProvider(16)
	cfg := DefaultKnowledgeConfig()
	cfg.Chunk = ChunkConfig{MaxRunes: 64, OverlapRunes: 8, MaxChunks: 64}
	cfg.Embedding.Provider = provider
	cfg.Embedding.OnError = EmbeddingOnErrorFail
	kb, err := NewKnowledgeBaseWithConfig(hook, "kb", cfg)
	if err != nil {
		t.Fatalf("NewKnowledgeBaseWithConfig: %v", err)
	}
	for _, id := range []string{"a", "b"} {
		if _, err := kb.Ingest(ctx, IngestRequest{ID: id, Title: id, Format: FormatText, Content: []byte("alpha beta " + id)}); err != nil {
			t.Fatalf("Ingest %s: %v", id, err)
		}
	}
	hook.listCalls.Store(0)
	if _, err := kb.Ingest(ctx, IngestRequest{ID: "a", Title: "a2", Format: FormatText, Content: []byte("gamma delta updated")}); err != nil {
		t.Fatalf("update Ingest: %v", err)
	}
	if calls := hook.listCalls.Load(); calls != 0 {
		t.Fatalf("incremental update called store.List %d times, want 0", calls)
	}
	if err := kb.Delete(ctx, "b"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if calls := hook.listCalls.Load(); calls != 0 {
		t.Fatalf("incremental delete called store.List %d times, want 0", calls)
	}
	if got, _, err := kb.Index().GetDocument(ctx, "a"); err != nil || got.ContentHash == "" {
		t.Fatalf("index doc a after update = %+v, %v", got, err)
	}
	if _, ok, err := kb.Index().GetDocument(ctx, "b"); err != nil || ok {
		t.Fatalf("index doc b after delete: ok=%v err=%v", ok, err)
	}
}

func TestReindexRetriesAfterConcurrentMutationWithoutLostUpdates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		store := state.NewMemory()
		provider := newSwitchEmbeddingProvider(16)
		kb := newHybridKB(t, store, provider, EmbeddingOnErrorFail)
		for _, id := range []string{"a", "b", "old"} {
			if _, err := kb.Ingest(ctx, IngestRequest{ID: id, Title: id, Format: FormatText, Content: []byte("alpha beta " + id)}); err != nil {
				t.Fatalf("Ingest %s: %v", id, err)
			}
		}
		block := make(chan struct{})
		entered := make(chan struct{}, 1)
		provider.setBlock(block, entered)
		done := make(chan struct {
			stats KnowledgeStats
			err   error
		}, 1)
		go func() {
			stats, err := kb.Reindex(ctx)
			done <- struct {
				stats KnowledgeStats
				err   error
			}{stats: stats, err: err}
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("reindex did not enter embedding")
		}
		// Reindex 已完成快照并阻塞在嵌入；期间删除文档并追加新文档，提交时必须检测冲突重试。
		if err := kb.Delete(ctx, "old"); err != nil {
			t.Fatalf("concurrent Delete: %v", err)
		}
		if _, err := kb.Upsert(ctx, Document{ID: "late", Title: "late", Text: "late alpha"}); err != nil {
			t.Fatalf("concurrent Upsert: %v", err)
		}
		provider.setBlock(nil, nil)
		close(block)
		var result struct {
			stats KnowledgeStats
			err   error
		}
		select {
		case result = <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("reindex did not finish")
		}
		if result.err != nil {
			t.Fatalf("Reindex after conflict: %v", result.err)
		}
		if result.stats.Documents != 3 || result.stats.IndexState != IndexStateReady || result.stats.StaleDocuments != 0 {
			t.Fatalf("Reindex stats = %+v", result.stats)
		}
		if _, err := kb.Get(ctx, "old"); !errors.Is(err, ErrDocumentNotFound) {
			t.Fatalf("deleted doc reappeared: %v", err)
		}
		for _, id := range []string{"a", "b", "late"} {
			if _, ok, err := kb.Index().GetDocument(ctx, id); err != nil || !ok {
				t.Fatalf("index missing %s after reindex retry: ok=%v err=%v", id, ok, err)
			}
		}
		if _, ok, err := kb.Index().GetDocument(ctx, "old"); err != nil || ok {
			t.Fatalf("deleted doc index survived: ok=%v err=%v", ok, err)
		}
		hits, err := kb.QueryWithOptions(ctx, QueryOptions{Text: "late alpha", Mode: RetrievalHybrid})
		if err != nil || len(hits) == 0 || hits[0].Document.ID != "late" || hits[0].Fallback {
			t.Fatalf("hybrid query after reindex retry = %+v, %v", hits, err)
		}
	})
}

type batchingEmbeddingProvider struct {
	mu      sync.Mutex
	dim     int
	calls   int
	failAt  int
	batches []int
}

func (p *batchingEmbeddingProvider) ModelInfo() EmbeddingModelInfo {
	return EmbeddingModelInfo{Provider: "batch", Model: "batch-model", Dimension: p.dim}
}

func (p *batchingEmbeddingProvider) Embed(ctx context.Context, texts []string) ([]EmbeddingVector, error) {
	p.mu.Lock()
	p.calls++
	call := p.calls
	p.batches = append(p.batches, len(texts))
	fail := call == p.failAt
	dim := p.dim
	p.mu.Unlock()
	if fail {
		return nil, fmt.Errorf("%w: injected batch failure %d", ErrEmbeddingUnavailable, call)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make([]EmbeddingVector, 0, len(texts))
	for _, text := range texts {
		out = append(out, EmbeddingVector{Vector: fakeEmbeddingVector(text, dim), Model: "batch-model"})
	}
	return out, nil
}

func TestIngestEmbeddingBatchesAndRetryWithoutDuplicates(t *testing.T) {
	ctx := context.Background()
	provider := &batchingEmbeddingProvider{dim: 8, failAt: 2}
	store := state.NewMemory()
	cfg := DefaultKnowledgeConfig()
	cfg.Chunk = ChunkConfig{MaxRunes: 16, OverlapRunes: 0, MaxChunks: 16}
	cfg.Embedding.Provider = provider
	cfg.Embedding.BatchSize = 2
	cfg.Embedding.OnError = EmbeddingOnErrorFail
	kb, err := NewKnowledgeBaseWithConfig(store, "kb", cfg)
	if err != nil {
		t.Fatalf("NewKnowledgeBaseWithConfig: %v", err)
	}
	content := []byte(strings.Repeat("abcdefghijklmnop", 5)) // 80 runes -> 5 chunks
	req := IngestRequest{ID: "batch-doc", Title: "Batch", Format: FormatText, Content: content}
	if _, err := kb.Ingest(ctx, req); !errors.Is(err, ErrEmbeddingUnavailable) {
		t.Fatalf("failed batch ingest error = %v, want ErrEmbeddingUnavailable", err)
	}
	if count, err := kb.Count(ctx); err != nil || count != 0 {
		t.Fatalf("Count after failed batch = %d, %v; want 0", count, err)
	}
	if _, err := kb.Index().Meta(ctx); !errors.Is(err, ErrIndexNotBuilt) {
		t.Fatalf("index meta after failed batch = %v, want ErrIndexNotBuilt", err)
	}
	provider.mu.Lock()
	firstBatches := append([]int(nil), provider.batches...)
	provider.failAt = 0
	provider.batches = nil
	provider.mu.Unlock()
	if len(firstBatches) != 2 || firstBatches[0] != 2 || firstBatches[1] != 2 {
		t.Fatalf("first attempt batches = %v, want [2 2]", firstBatches)
	}

	result, err := kb.Ingest(ctx, req)
	if err != nil {
		t.Fatalf("retry ingest: %v", err)
	}
	if result.ChunkCount != 5 || len(result.Chunks) != 5 || !result.Embedded {
		t.Fatalf("retry result = %+v", result)
	}
	provider.mu.Lock()
	retryBatches := append([]int(nil), provider.batches...)
	callsAfterRetry := provider.calls
	provider.mu.Unlock()
	if len(retryBatches) != 3 || retryBatches[0] != 2 || retryBatches[1] != 2 || retryBatches[2] != 1 {
		t.Fatalf("retry batches = %v, want [2 2 1]", retryBatches)
	}
	if count, err := kb.Count(ctx); err != nil || count != 1 {
		t.Fatalf("Count after retry = %d, %v; want 1", count, err)
	}
	indexed, ok, err := kb.Index().GetDocument(ctx, "batch-doc")
	if err != nil || !ok || len(indexed.Chunks) != 5 {
		t.Fatalf("index after retry = %+v, ok=%v, err=%v", indexed, ok, err)
	}
	for _, chunk := range indexed.Chunks {
		if len(chunk.Vector) != 8 {
			t.Fatalf("chunk %s vector dim = %d, want 8", chunk.ID, len(chunk.Vector))
		}
	}
	again, err := kb.Ingest(ctx, req)
	if err != nil || !again.Unchanged {
		t.Fatalf("repeat ingest after retry = %+v, %v", again, err)
	}
	provider.mu.Lock()
	callsAfterRepeat := provider.calls
	provider.mu.Unlock()
	if callsAfterRepeat != callsAfterRetry {
		t.Fatalf("repeat unchanged ingest called embedding provider (%d -> %d)", callsAfterRetry, callsAfterRepeat)
	}
}

func TestListAndChunksBounded(t *testing.T) {
	ctx := context.Background()
	kb := NewKnowledgeBase(state.NewMemory(), "kb")
	for i := range 30 {
		if _, err := kb.Ingest(ctx, IngestRequest{
			ID:      fmt.Sprintf("doc-%02d", i),
			Title:   fmt.Sprintf("Title %02d", i),
			Format:  FormatText,
			Content: []byte(strings.Repeat("content ", 10)),
			Metadata: map[string]string{
				"channel": fmt.Sprintf("c%d", i%3),
			},
		}); err != nil {
			t.Fatalf("Ingest %d: %v", i, err)
		}
	}
	result, err := kb.List(ctx, ListOptions{})
	if err != nil {
		t.Fatalf("List default: %v", err)
	}
	if result.Total != 30 || len(result.Documents) != defaultListLimit || result.Limit != defaultListLimit {
		t.Fatalf("default list = %+v", result)
	}
	if result.Documents[0].ID != "doc-00" || result.Documents[1].ID != "doc-01" {
		t.Fatalf("list not sorted by id: %+v", result.Documents[:2])
	}
	result, err = kb.List(ctx, ListOptions{Limit: 1000, Offset: 5})
	if err != nil {
		t.Fatalf("List max: %v", err)
	}
	if result.Limit != maxListLimit || len(result.Documents) != 25 || result.Documents[0].ID != "doc-05" {
		t.Fatalf("bounded list = %+v", result)
	}
	result, err = kb.List(ctx, ListOptions{Filters: map[string]string{"channel": "c1"}})
	if err != nil || result.Total != 10 {
		t.Fatalf("filtered list = %+v, %v", result, err)
	}
	if _, err := kb.List(ctx, ListOptions{Offset: -1}); err == nil {
		t.Fatal("expected negative offset error")
	}
	chunks, err := kb.Chunks(ctx, "doc-00")
	if err != nil || len(chunks) == 0 {
		t.Fatalf("Chunks = %+v, %v", chunks, err)
	}
	if chunks[0].Metadata["chunk_count"] == "" || chunks[0].Metadata["document_id"] != "doc-00" {
		t.Fatalf("chunk metadata = %+v", chunks[0].Metadata)
	}
	// 旧文档（无 chunk_refs）按需重算。
	legacyStore := state.NewMemory()
	legacy := NewKnowledgeBase(legacyStore, "kb")
	raw, _ := jsonx.Marshal(Document{ID: "legacy", Title: "Legacy", Text: "legacy text", SchemaVersion: 1})
	if err := legacyStore.Put(ctx, "kb", "doc:legacy", raw); err != nil {
		t.Fatalf("Put legacy: %v", err)
	}
	legacyChunks, err := legacy.Chunks(ctx, "legacy")
	if err != nil || len(legacyChunks) == 0 || legacyChunks[0].Text != "legacy text" {
		t.Fatalf("legacy chunks = %+v, %v", legacyChunks, err)
	}
}
