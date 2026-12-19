package ai

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

func testIndexMeta() IndexMeta {
	return IndexMeta{
		SchemaVersion:     IndexSchemaVersion,
		EmbeddingProvider: "test",
		EmbeddingModel:    "m1",
		Dimension:         2,
		ChunkerVersion:    ChunkerVersion,
	}
}

func testIndexDoc(id string, hash string, vectors ...[]float64) IndexDocument {
	chunks := make([]IndexedChunk, 0, len(vectors))
	for i, vec := range vectors {
		chunks = append(chunks, IndexedChunk{
			ID:       "chunk-" + id + "-" + string(rune('0'+i)),
			Index:    i,
			Hash:     hash,
			Start:    i,
			End:      i + 1,
			Vector:   vec,
			Metadata: map[string]string{"document_id": id, "chunk_index": string(rune('0' + i))},
		})
	}
	return IndexDocument{
		SchemaVersion: IndexSchemaVersion,
		DocumentID:    id,
		ContentHash:   hash,
		Chunks:        chunks,
	}
}

func TestStateVectorIndexContractAndPersistence(t *testing.T) {
	ctx := context.Background()
	type backend struct {
		name string
		open func(t *testing.T) (state.Store, func() state.Store)
	}
	backends := []backend{
		{
			name: "memory",
			open: func(t *testing.T) (state.Store, func() state.Store) {
				store := state.NewMemory()
				return store, func() state.Store { return store }
			},
		},
		{
			name: "filestore",
			open: func(t *testing.T) (state.Store, func() state.Store) {
				dir := t.TempDir()
				store, err := filestore.Open(filestore.Config{Dir: dir})
				if err != nil {
					t.Fatalf("filestore.Open: %v", err)
				}
				return store, func() state.Store {
					reopened, err := filestore.Open(filestore.Config{Dir: dir})
					if err != nil {
						t.Fatalf("filestore.Open reopen: %v", err)
					}
					return reopened
				}
			},
		},
		{
			name: "sqlite",
			open: func(t *testing.T) (state.Store, func() state.Store) {
				path := filepath.Join(t.TempDir(), "state.db")
				store, err := sqlitestore.Open(sqlitestore.Config{Path: path})
				if err != nil {
					t.Fatalf("sqlitestore.Open: %v", err)
				}
				t.Cleanup(func() { _ = store.Close() })
				return store, func() state.Store {
					reopened, err := sqlitestore.Open(sqlitestore.Config{Path: path})
					if err != nil {
						t.Fatalf("sqlitestore.Open reopen: %v", err)
					}
					t.Cleanup(func() { _ = reopened.Close() })
					return reopened
				}
			},
		},
	}
	for _, b := range backends {
		t.Run(b.name, func(t *testing.T) {
			store, reopen := b.open(t)
			index := NewStateVectorIndex(store, "kb")
			if _, err := index.Meta(ctx); !errors.Is(err, ErrIndexNotBuilt) {
				t.Fatalf("empty Meta = %v, want ErrIndexNotBuilt", err)
			}
			stats, err := index.Stats(ctx)
			if err != nil || stats.State != IndexStateEmpty || stats.Documents != 0 {
				t.Fatalf("empty Stats = %+v, %v", stats, err)
			}
			meta := testIndexMeta()
			docA := testIndexDoc("a", "hash-a", []float64{1, 0}, []float64{0.8, 0.2})
			docB := testIndexDoc("b", "hash-b", []float64{0.5, 0.5})
			if err := index.PutDocument(ctx, meta, docA); err != nil {
				t.Fatalf("PutDocument a: %v", err)
			}
			if err := index.PutDocument(ctx, meta, docB); err != nil {
				t.Fatalf("PutDocument b: %v", err)
			}
			gotMeta, err := index.Meta(ctx)
			if err != nil || gotMeta.Generation == "" || gotMeta.Dimension != 2 {
				t.Fatalf("Meta = %+v, %v", gotMeta, err)
			}
			gotDoc, ok, err := index.GetDocument(ctx, "a")
			if err != nil || !ok || !reflect.DeepEqual(gotDoc.Chunks[0].Vector, docA.Chunks[0].Vector) {
				t.Fatalf("GetDocument a = %+v, %v, %v", gotDoc, ok, err)
			}
			matches, err := index.Query(ctx, []float64{1, 0}, 0)
			if err != nil || len(matches) != 3 {
				t.Fatalf("Query all = %+v, %v", matches, err)
			}
			if matches[0].DocumentID != "a" || matches[0].ChunkIndex != 0 || matches[1].DocumentID != "a" || matches[1].ChunkIndex != 1 || matches[2].DocumentID != "b" {
				t.Fatalf("Query order = %+v", matches)
			}
			if matches[0].Score != 1 {
				t.Fatalf("top score = %v, want 1", matches[0].Score)
			}
			limited, err := index.Query(ctx, []float64{1, 0}, 2)
			if err != nil || len(limited) != 2 || !reflect.DeepEqual(limited, matches[:2]) {
				t.Fatalf("Query limit = %+v, %v", limited, err)
			}
			if _, err := index.Query(ctx, []float64{1, 0, 0}, 0); !errors.Is(err, ErrEmbeddingDimension) {
				t.Fatalf("Query dimension mismatch = %v", err)
			}
			if _, err := index.Query(ctx, []float64{0, 0}, 0); err != nil {
				t.Fatalf("Query zero vector: %v", err)
			}

			// 增量更新：单文档替换，generation 不变。
			docA2 := testIndexDoc("a", "hash-a2", []float64{0, 1})
			if err := index.PutDocument(ctx, meta, docA2); err != nil {
				t.Fatalf("PutDocument a2: %v", err)
			}
			metaAfterUpdate, err := index.Meta(ctx)
			if err != nil || metaAfterUpdate.Generation != gotMeta.Generation {
				t.Fatalf("incremental update generation = %+v, %v", metaAfterUpdate, err)
			}
			matches, err = index.Query(ctx, []float64{1, 0}, 0)
			if err != nil || len(matches) != 2 || matches[0].DocumentID != "b" || matches[1].DocumentID != "a" || matches[1].ChunkID != "chunk-a-0" {
				t.Fatalf("Query after update = %+v, %v", matches, err)
			}
			// 模型/维度不兼容的增量写入被拒绝。
			badMeta := meta
			badMeta.EmbeddingModel = "other"
			if err := index.PutDocument(ctx, badMeta, docB); !errors.Is(err, ErrIndexIncompatible) {
				t.Fatalf("incompatible PutDocument = %v, want ErrIndexIncompatible", err)
			}
			if err := index.DeleteDocument(ctx, "a"); err != nil {
				t.Fatalf("DeleteDocument: %v", err)
			}
			if _, ok, err := index.GetDocument(ctx, "a"); err != nil || ok {
				t.Fatalf("GetDocument after delete = ok=%v err=%v", ok, err)
			}
			if err := index.DeleteDocument(ctx, "missing"); err != nil {
				t.Fatalf("idempotent DeleteDocument: %v", err)
			}

			// Rebuild 与增量结果一致。
			fullDocs := []IndexDocument{testIndexDoc("a", "hash-a3", []float64{0.9, 0.1}), docB}
			if err := index.Rebuild(ctx, meta, fullDocs); err != nil {
				t.Fatalf("Rebuild: %v", err)
			}
			rebuiltMatches, err := index.Query(ctx, []float64{1, 0}, 0)
			if err != nil {
				t.Fatalf("Query rebuilt: %v", err)
			}
			fresh := NewStateVectorIndex(state.NewMemory(), "kb")
			for _, doc := range fullDocs {
				if err := fresh.PutDocument(ctx, meta, doc); err != nil {
					t.Fatalf("fresh PutDocument: %v", err)
				}
			}
			incrementalMatches, err := fresh.Query(ctx, []float64{1, 0}, 0)
			if err != nil {
				t.Fatalf("fresh Query: %v", err)
			}
			if !reflect.DeepEqual(rebuiltMatches, incrementalMatches) {
				t.Fatalf("rebuild/incremental parity mismatch:\n%+v\n%+v", rebuiltMatches, incrementalMatches)
			}

			// 重启持久化。
			store2 := reopen()
			reloaded := NewStateVectorIndex(store2, "kb")
			reloadedMatches, err := reloaded.Query(ctx, []float64{1, 0}, 0)
			if err != nil || !reflect.DeepEqual(reloadedMatches, rebuiltMatches) {
				t.Fatalf("reloaded Query = %+v, %v; want %+v", reloadedMatches, err, rebuiltMatches)
			}
			stats, err = reloaded.Stats(ctx)
			if err != nil || stats.State != IndexStateReady || stats.Documents != 2 || stats.Chunks != 2 || stats.VectorChunks != 2 || stats.Bytes == 0 {
				t.Fatalf("reloaded Stats = %+v, %v", stats, err)
			}
		})
	}
}

func TestStateVectorIndexCorruptionIncompatibilityAndRebuildAtomicity(t *testing.T) {
	ctx := context.Background()
	base := state.NewMemory()
	index := NewStateVectorIndex(base, "kb")
	meta := testIndexMeta()
	docA := testIndexDoc("a", "hash-a", []float64{1, 0})
	if err := index.PutDocument(ctx, meta, docA); err != nil {
		t.Fatalf("PutDocument: %v", err)
	}
	gotMeta, err := index.Meta(ctx)
	if err != nil {
		t.Fatalf("Meta: %v", err)
	}
	// 损坏记录。
	docKey := "idx:g:" + gotMeta.Generation + ":doc:a"
	if err := base.Put(ctx, "kb", docKey, []byte("{not-json")); err != nil {
		t.Fatalf("Put corrupt: %v", err)
	}
	if _, err := index.Query(ctx, []float64{1, 0}, 0); !errors.Is(err, ErrIndexCorrupt) {
		t.Fatalf("corrupt Query = %v, want ErrIndexCorrupt", err)
	}
	docs, err := index.ListDocuments(ctx)
	if !errors.Is(err, ErrIndexCorrupt) || len(docs) != 0 {
		t.Fatalf("corrupt ListDocuments = %+v, %v", docs, err)
	}
	stats, err := index.Stats(ctx)
	if err != nil || stats.State != IndexStateCorrupt || stats.Corrupt == 0 {
		t.Fatalf("corrupt Stats = %+v, %v", stats, err)
	}
	if err := index.Rebuild(ctx, meta, []IndexDocument{docA}); err != nil {
		t.Fatalf("Rebuild repair: %v", err)
	}
	stats, err = index.Stats(ctx)
	if err != nil || stats.State != IndexStateReady || stats.Corrupt != 0 {
		t.Fatalf("repaired Stats = %+v, %v", stats, err)
	}
	if _, err := index.Query(ctx, []float64{1, 0}, 0); err != nil {
		t.Fatalf("Query repaired: %v", err)
	}

	// 不兼容 schema 版本。
	badMeta := testIndexMeta()
	badMeta.SchemaVersion = IndexSchemaVersion + 1
	rawMeta, _ := jsonx.Marshal(badMeta)
	if err := base.Put(ctx, "kb", "idx:meta", rawMeta); err != nil {
		t.Fatalf("Put bad meta: %v", err)
	}
	if _, err := index.Meta(ctx); !errors.Is(err, ErrIndexIncompatible) {
		t.Fatalf("incompatible Meta = %v, want ErrIndexIncompatible", err)
	}
	if _, err := index.Query(ctx, []float64{1, 0}, 0); !errors.Is(err, ErrIndexIncompatible) {
		t.Fatalf("incompatible Query = %v, want ErrIndexIncompatible", err)
	}
	stats, err = index.Stats(ctx)
	if err != nil || stats.State != IndexStateIncompatible {
		t.Fatalf("incompatible Stats = %+v, %v", stats, err)
	}
	if err := index.Rebuild(ctx, meta, []IndexDocument{docA}); err != nil {
		t.Fatalf("Rebuild incompatible repair: %v", err)
	}

	// Rebuild 写入失败保留旧索引并清理 staging。
	beforeMeta, err := index.Meta(ctx)
	if err != nil {
		t.Fatalf("Meta before failure: %v", err)
	}
	beforeKeys, err := base.List(ctx, "kb", "idx:g:"+beforeMeta.Generation+":doc:", 0)
	if err != nil || len(beforeKeys) != 1 {
		t.Fatalf("before keys = %+v, %v", beforeKeys, err)
	}
	fault := &atomicHookPutStore{Store: base}
	index = NewStateVectorIndex(fault, "kb")
	backendErr := errors.New("staging write failed")
	fault.mu.Lock()
	fault.beforePut = func(call int, namespace, key string) error {
		if len(key) > 10 && key[:6] == "idx:g:" && key != "idx:meta" {
			return backendErr
		}
		return nil
	}
	fault.mu.Unlock()
	if err := index.Rebuild(ctx, meta, []IndexDocument{docA}); !errors.Is(err, backendErr) {
		t.Fatalf("failing Rebuild = %v, want backend error", err)
	}
	fault.mu.Lock()
	fault.beforePut = nil
	fault.mu.Unlock()
	afterMeta, err := index.Meta(ctx)
	if err != nil || afterMeta.Generation != beforeMeta.Generation {
		t.Fatalf("meta changed after failed rebuild: %+v -> %+v, %v", beforeMeta, afterMeta, err)
	}
	if _, err := index.Query(ctx, []float64{1, 0}, 0); err != nil {
		t.Fatalf("old index unusable after failed rebuild: %v", err)
	}

	// Rebuild 取消保留旧索引。
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := index.Rebuild(canceled, meta, []IndexDocument{docA}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Rebuild = %v", err)
	}
	afterCancelMeta, err := index.Meta(ctx)
	if err != nil || afterCancelMeta.Generation != beforeMeta.Generation {
		t.Fatalf("meta changed after canceled rebuild: %+v, %v", afterCancelMeta, err)
	}
}

// blockingPutStore 在 Put 时阻塞，用于验证 Rebuild staging 期间查询仍可读旧索引。
type blockingPutStore struct {
	state.Store
	mu      sync.Mutex
	block   bool
	entered chan struct{}
	release chan struct{}
}

func (s *blockingPutStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	s.mu.Lock()
	block := s.block
	entered := s.entered
	release := s.release
	s.mu.Unlock()
	if block && len(key) > 6 && key[:6] == "idx:g:" {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return s.Store.Put(ctx, namespace, key, value, opts...)
}

func TestStateVectorIndexRebuildAllowsConcurrentQueryOldSnapshot(t *testing.T) {
	ctx := context.Background()
	base := state.NewMemory()
	meta := testIndexMeta()
	oldDoc := testIndexDoc("a", "old", []float64{1, 0})
	newDoc := testIndexDoc("a", "new", []float64{0, 1})
	if err := NewStateVectorIndex(base, "kb").PutDocument(ctx, meta, oldDoc); err != nil {
		t.Fatalf("PutDocument: %v", err)
	}
	store := &blockingPutStore{Store: base, entered: make(chan struct{}, 1), release: make(chan struct{})}
	index := NewStateVectorIndex(store, "kb")
	done := make(chan error, 1)
	store.mu.Lock()
	store.block = true
	store.mu.Unlock()
	go func() {
		done <- index.Rebuild(ctx, meta, []IndexDocument{newDoc})
	}()
	select {
	case <-store.entered:
	case <-ctx.Done():
		t.Fatal("rebuild did not enter staging")
	}
	// staging 阻塞期间查询仍读取旧 generation 的完整结果。
	matches, err := index.Query(ctx, []float64{1, 0}, 0)
	if err != nil || len(matches) != 1 || matches[0].DocumentHash != "old" {
		t.Fatalf("query during rebuild = %+v, %v", matches, err)
	}
	store.mu.Lock()
	store.block = false
	store.mu.Unlock()
	close(store.release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Rebuild: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("rebuild did not finish")
	}
	matches, err = index.Query(ctx, []float64{0, 1}, 0)
	if err != nil || len(matches) != 1 || matches[0].DocumentHash != "new" {
		t.Fatalf("query after rebuild = %+v, %v", matches, err)
	}
}

func TestStateVectorIndexDimensionUpgradeAndRebuildInference(t *testing.T) {
	ctx := context.Background()
	makeDoc := func(id string, vectors ...[]float64) IndexDocument {
		doc := testIndexDoc(id, "hash-"+id)
		doc.Chunks = nil
		for i, vec := range vectors {
			doc.Chunks = append(doc.Chunks, IndexedChunk{
				ID:       "chunk-" + id + "-" + strconv.Itoa(i),
				Index:    i,
				Hash:     "hash-" + id,
				Start:    i,
				End:      i + 1,
				Vector:   vec,
				Metadata: map[string]string{"document_id": id},
			})
		}
		return doc
	}
	unknownDim := testIndexMeta()
	unknownDim.Dimension = 0
	dim4 := testIndexMeta()
	dim4.Dimension = 4
	docA := makeDoc("a", []float64{1, 0, 0, 0})
	docB := makeDoc("b", []float64{0, 1, 0, 0})

	// 首次 fallback 无向量写入得到 dimension=0 的索引；恢复后同文档增量写入
	// 可升级维度并写入向量（修复 OpenAI dimension=0 在恢复/回退间的兼容问题）。
	index := NewStateVectorIndex(state.NewMemory(), "kb")
	fallbackDoc := makeDoc("a")
	if err := index.PutDocument(ctx, unknownDim, fallbackDoc); err != nil {
		t.Fatalf("PutDocument fallback: %v", err)
	}
	meta, err := index.Meta(ctx)
	if err != nil || meta.Dimension != 0 {
		t.Fatalf("meta after fallback = %+v, %v", meta, err)
	}
	if err := index.PutDocument(ctx, dim4, docA); err != nil {
		t.Fatalf("PutDocument upgrade: %v", err)
	}
	meta, err = index.Meta(ctx)
	if err != nil || meta.Dimension != 4 {
		t.Fatalf("meta after upgrade = %+v, %v", meta, err)
	}
	matches, err := index.Query(ctx, []float64{1, 0, 0, 0}, 0)
	if err != nil || len(matches) != 1 || matches[0].DocumentID != "a" || matches[0].Score != 1 {
		t.Fatalf("Query after upgrade = %+v, %v", matches, err)
	}
	// 已升级维度后，收到未知维度(0)的 fallback 文档仍兼容并保留已有维度。
	if err := index.PutDocument(ctx, unknownDim, docB); err != nil {
		t.Fatalf("PutDocument fallback into dimension 4 index: %v", err)
	}
	meta, err = index.Meta(ctx)
	if err != nil || meta.Dimension != 4 {
		t.Fatalf("meta after fallback update = %+v, %v", meta, err)
	}
	// 已升级维度后拒绝错误维度。
	badDoc := makeDoc("c", []float64{1, 0})
	if err := index.PutDocument(ctx, unknownDim, badDoc); !errors.Is(err, ErrEmbeddingDimension) {
		t.Fatalf("wrong dimension write = %v, want ErrEmbeddingDimension", err)
	}

	// 升级 meta 已写入但文档写入失败时回滚到旧 meta。
	base := state.NewMemory()
	fault := &atomicHookPutStore{Store: base}
	upgradeFail := NewStateVectorIndex(fault, "kb")
	if err := upgradeFail.PutDocument(ctx, unknownDim, makeDoc("a")); err != nil {
		t.Fatalf("PutDocument fallback init: %v", err)
	}
	// 升级 meta 写入成功、文档写入失败时回滚到旧 meta。
	fault.mu.Lock()
	fault.calls = 0
	fault.beforePut = func(call int, namespace, key string) error {
		if strings.HasPrefix(key, "idx:g:") {
			return errors.New("doc write failed")
		}
		return nil
	}
	fault.mu.Unlock()
	if err := upgradeFail.PutDocument(ctx, dim4, docA); err == nil {
		t.Fatal("expected doc write failure during dimension upgrade")
	}
	meta, err = upgradeFail.Meta(ctx)
	if err != nil || meta.Dimension != 0 {
		t.Fatalf("meta after failed upgrade = %+v, %v", meta, err)
	}

	// Rebuild 在 meta 未给维度（0）时由文档推断维度；维度不一致拒绝且保留旧索引。
	freshBase := state.NewMemory()
	fresh := NewStateVectorIndex(freshBase, "kb")
	if err := fresh.Rebuild(ctx, unknownDim, []IndexDocument{docA, docB}); err != nil {
		t.Fatalf("Rebuild infer dimension: %v", err)
	}
	meta, err = fresh.Meta(ctx)
	if err != nil || meta.Dimension != 4 {
		t.Fatalf("meta after inferred rebuild = %+v, %v", meta, err)
	}
	matches, err = fresh.Query(ctx, []float64{1, 0, 0, 0}, 0)
	if err != nil || len(matches) != 2 || matches[0].DocumentID != "a" {
		t.Fatalf("Query after inferred rebuild = %+v, %v", matches, err)
	}
	badMixed := []IndexDocument{docA, makeDoc("c", []float64{1, 0})}
	if err := fresh.Rebuild(ctx, unknownDim, badMixed); !errors.Is(err, ErrEmbeddingDimension) {
		t.Fatalf("Rebuild mixed dimensions = %v, want ErrEmbeddingDimension", err)
	}
	metaAfter, err := fresh.Meta(ctx)
	if err != nil || metaAfter.Dimension != 4 || metaAfter.Generation != meta.Generation {
		t.Fatalf("meta changed after failed rebuild = %+v, %v", metaAfter, err)
	}
}

func TestStateVectorIndexNamespaceIsolation(t *testing.T) {
	ctx := context.Background()
	base := state.NewMemory()
	tenantA := NewStateVectorIndex(state.Scoped(base, "tenant/a"), "kb")
	tenantB := NewStateVectorIndex(state.Scoped(base, "tenant/b"), "kb")
	meta := testIndexMeta()
	if err := tenantA.PutDocument(ctx, meta, testIndexDoc("doc", "hash", []float64{1, 0})); err != nil {
		t.Fatalf("tenantA PutDocument: %v", err)
	}
	if _, err := tenantB.Meta(ctx); !errors.Is(err, ErrIndexNotBuilt) {
		t.Fatalf("tenantB Meta = %v, want ErrIndexNotBuilt", err)
	}
	if _, err := tenantB.Query(ctx, []float64{1, 0}, 0); !errors.Is(err, ErrIndexNotBuilt) {
		t.Fatalf("tenantB Query = %v, want ErrIndexNotBuilt", err)
	}
	if _, _, err := tenantB.GetDocument(ctx, "doc"); !errors.Is(err, ErrIndexNotBuilt) {
		t.Fatalf("tenantB GetDocument = %v, want ErrIndexNotBuilt", err)
	}
	if err := tenantB.DeleteDocument(ctx, "doc"); err != nil {
		t.Fatalf("tenantB DeleteDocument = %v", err)
	}
	// 删除其他 namespace 不影响 tenantA。
	matches, err := tenantA.Query(ctx, []float64{1, 0}, 0)
	if err != nil || len(matches) != 1 {
		t.Fatalf("tenantA Query = %+v, %v", matches, err)
	}
}
