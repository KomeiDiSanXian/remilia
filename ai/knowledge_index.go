package ai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	// IndexSchemaVersion 是向量索引记录/元数据的 schema 版本。
	IndexSchemaVersion = 1

	// IndexState* 是索引与知识库统计中的稳定状态名。
	IndexStateEmpty        = "empty"
	IndexStateReady        = "ready"
	IndexStateKeywordOnly  = "keyword_only"
	IndexStateMissing      = "missing"
	IndexStateDegraded     = "degraded"
	IndexStateIncompatible = "incompatible"
	IndexStateCorrupt      = "corrupt"

	indexMetaKey = "idx:meta"

	// maxIndexDocumentBytes 是单篇文档索引记录编码后的字节上限；文档元数据
	// 只在文档记录中保存一次，向量/块引用/元数据合计不得超过该上限。
	maxIndexDocumentBytes = 2 << 20
)

var (
	// ErrIndexUnavailable 表示没有可用的向量索引后端。
	ErrIndexUnavailable = errors.New("ai: knowledgebase vector index is unavailable")
	// ErrIndexNotBuilt 表示索引元数据尚未创建。
	ErrIndexNotBuilt = errors.New("ai: knowledgebase vector index is not built")
	// ErrIndexIncompatible 表示索引版本/模型/维度与当前配置不兼容。
	ErrIndexIncompatible = errors.New("ai: knowledgebase vector index is incompatible")
	// ErrIndexCorrupt 表示索引数据损坏或无法解析。
	ErrIndexCorrupt = errors.New("ai: knowledgebase vector index is corrupt")
	// ErrIndexConflict 表示重建期间文档发生变化，重试仍冲突。
	ErrIndexConflict = errors.New("ai: knowledgebase index changed during reindex")
)

// IndexMeta 是索引的版本与模型元数据，持久化在 idx:meta。
type IndexMeta struct {
	SchemaVersion     int       `json:"schema_version"`
	Generation        string    `json:"generation"`
	EmbeddingProvider string    `json:"embedding_provider,omitempty"`
	EmbeddingModel    string    `json:"embedding_model,omitempty"`
	Dimension         int       `json:"dimension,omitempty"`
	ChunkerVersion    int       `json:"chunker_version"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// IndexedChunk 是索引中的块记录；正文不重复存储，由文档偏移还原。
type IndexedChunk struct {
	ID       string            `json:"id"`
	Index    int               `json:"index"`
	Hash     string            `json:"hash"`
	Start    int               `json:"start"`
	End      int               `json:"end"`
	Heading  string            `json:"heading,omitempty"`
	Metadata map[string]string `json:"metadata,omitempty"`
	Vector   []float64         `json:"vector,omitempty"`
}

// IndexDocument 是单篇文档在索引中的全部块与向量。
type IndexDocument struct {
	SchemaVersion int    `json:"schema_version"`
	DocumentID    string `json:"document_id"`
	ContentHash   string `json:"content_hash"`
	// Metadata 是文档级元数据，只保存一次；块元数据由文档与块引用在命中时
	// 重建，不再逐块复制完整文档元数据。
	Metadata  map[string]string `json:"metadata,omitempty"`
	Chunks    []IndexedChunk    `json:"chunks"`
	UpdatedAt time.Time         `json:"updated_at"`
}

// VectorMatch 是一次向量相似度查询的命中。
type VectorMatch struct {
	DocumentID   string  `json:"document_id"`
	ChunkID      string  `json:"chunk_id"`
	ChunkIndex   int     `json:"chunk_index"`
	Score        float64 `json:"score"`
	DocumentHash string  `json:"document_hash,omitempty"`
	Hash         string  `json:"hash,omitempty"`
	Start        int     `json:"start,omitempty"`
	End          int     `json:"end,omitempty"`
	Heading      string  `json:"heading,omitempty"`
}

// VectorIndexStats 是索引后端的统计快照。
type VectorIndexStats struct {
	SchemaVersion     int       `json:"schema_version"`
	State             string    `json:"state"`
	Generation        string    `json:"generation,omitempty"`
	Documents         int       `json:"documents"`
	Chunks            int       `json:"chunks"`
	VectorChunks      int       `json:"vector_chunks"`
	Dimension         int       `json:"dimension,omitempty"`
	EmbeddingProvider string    `json:"embedding_provider,omitempty"`
	EmbeddingModel    string    `json:"embedding_model,omitempty"`
	ChunkerVersion    int       `json:"chunker_version,omitempty"`
	Corrupt           int       `json:"corrupt,omitempty"`
	Bytes             int       `json:"bytes,omitempty"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// VectorIndex 是向量索引后端抽象。
//
// 所有方法必须响应 ctx 取消；PutDocument/DeleteDocument 是增量操作（不得
// 全量扫描/重写其他文档）；Rebuild 必须原子切换，失败或取消时保留旧索引。
// 索引记录按版本化元数据校验，损坏/不兼容数据返回 typed error 或统计标记。
type VectorIndex interface {
	Meta(ctx context.Context) (IndexMeta, error)
	PutDocument(ctx context.Context, meta IndexMeta, doc IndexDocument) error
	GetDocument(ctx context.Context, docID string) (IndexDocument, bool, error)
	DeleteDocument(ctx context.Context, docID string) error
	Query(ctx context.Context, queryVector []float64, limit int) ([]VectorMatch, error)
	ListDocuments(ctx context.Context) ([]IndexDocument, error)
	Rebuild(ctx context.Context, meta IndexMeta, docs []IndexDocument) error
	Stats(ctx context.Context) (VectorIndexStats, error)
}

// StateVectorIndex 是基于 state.Store 的向量索引实现。
//
// 存储布局（与文档记录同 namespace，天然继承 state.Scoped/namespace 隔离）：
//   - idx:meta -> IndexMeta（schema/generation/embedding 元数据）
//   - idx:g:<generation>:doc:<docID> -> IndexDocument（增量单 key 更新）
//
// Rebuild 写入新的 staging generation 后原子替换 idx:meta，再清理旧
// generation；查询只读取 meta 指向的 generation，因此切换期间不会看到半成品。
type StateVectorIndex struct {
	store     state.Store
	namespace string

	mu        sync.RWMutex
	rebuildMu sync.Mutex
	now       func() time.Time
}

// NewStateVectorIndex 创建 state 后端向量索引。
func NewStateVectorIndex(store state.Store, namespace string) *StateVectorIndex {
	namespace = strings.TrimSpace(namespace)
	if namespace == "" {
		namespace = DefaultKnowledgeNamespace
	}
	return &StateVectorIndex{store: store, namespace: namespace, now: time.Now}
}

// Namespace 返回索引使用的 state namespace。
func (idx *StateVectorIndex) Namespace() string {
	if idx == nil {
		return ""
	}
	return idx.namespace
}

func (idx *StateVectorIndex) ready() error {
	if idx == nil || idx.store == nil {
		return ErrIndexUnavailable
	}
	return nil
}

func (idx *StateVectorIndex) docKey(generation, docID string) string {
	return "idx:g:" + generation + ":doc:" + docID
}

func indexGenerationPrefix(generation string) string {
	return "idx:g:" + generation + ":doc:"
}

func (idx *StateVectorIndex) clock() time.Time {
	if idx == nil || idx.now == nil {
		return time.Now()
	}
	return idx.now()
}

func normalizeIndexMeta(meta IndexMeta) IndexMeta {
	if meta.ChunkerVersion == 0 {
		meta.ChunkerVersion = ChunkerVersion
	}
	return meta
}

func validateStoredMeta(meta IndexMeta) error {
	if meta.SchemaVersion != IndexSchemaVersion {
		return fmt.Errorf("%w: schema version %d (want %d)", ErrIndexIncompatible, meta.SchemaVersion, IndexSchemaVersion)
	}
	if strings.TrimSpace(meta.Generation) == "" {
		return fmt.Errorf("%w: missing generation", ErrIndexCorrupt)
	}
	if meta.Dimension < 0 || meta.Dimension > maxEmbeddingDimension {
		return fmt.Errorf("%w: invalid dimension %d", ErrIndexCorrupt, meta.Dimension)
	}
	if meta.ChunkerVersion != ChunkerVersion {
		return fmt.Errorf("%w: chunker version %d (want %d)", ErrIndexIncompatible, meta.ChunkerVersion, ChunkerVersion)
	}
	return nil
}

func validateIndexDocument(doc IndexDocument, meta IndexMeta) error {
	if doc.SchemaVersion != IndexSchemaVersion {
		return fmt.Errorf("%w: document schema version %d (want %d)", ErrIndexIncompatible, doc.SchemaVersion, IndexSchemaVersion)
	}
	if strings.TrimSpace(doc.DocumentID) == "" {
		return fmt.Errorf("%w: missing document id", ErrIndexCorrupt)
	}
	seen := make(map[string]bool, len(doc.Chunks))
	for i, chunk := range doc.Chunks {
		if strings.TrimSpace(chunk.ID) == "" {
			return fmt.Errorf("%w: document %q chunk %d has empty id", ErrIndexCorrupt, doc.DocumentID, i)
		}
		if seen[chunk.ID] {
			return fmt.Errorf("%w: document %q duplicate chunk id %q", ErrIndexCorrupt, doc.DocumentID, chunk.ID)
		}
		seen[chunk.ID] = true
		if len(chunk.Vector) == 0 {
			continue
		}
		if !finiteVector(chunk.Vector) {
			return fmt.Errorf("%w: document %q chunk %q has invalid vector", ErrEmbeddingInvalid, doc.DocumentID, chunk.ID)
		}
		if meta.Dimension > 0 && len(chunk.Vector) != meta.Dimension {
			return fmt.Errorf("%w: document %q chunk %q dimension %d, want %d",
				ErrEmbeddingDimension, doc.DocumentID, chunk.ID, len(chunk.Vector), meta.Dimension)
		}
	}
	return nil
}

func cloneIndexDocument(doc IndexDocument) IndexDocument {
	out := doc
	out.Metadata = cloneStringMap(doc.Metadata)
	out.Chunks = make([]IndexedChunk, len(doc.Chunks))
	for i, chunk := range doc.Chunks {
		out.Chunks[i] = chunk
		out.Chunks[i].Vector = append([]float64(nil), chunk.Vector...)
		out.Chunks[i].Metadata = cloneStringMap(chunk.Metadata)
	}
	return out
}

// encodeIndexDocument 序列化并校验编码后的索引记录大小上限。
func encodeIndexDocument(doc IndexDocument) ([]byte, error) {
	raw, err := jsonx.Marshal(doc)
	if err != nil {
		return nil, err
	}
	if len(raw) > maxIndexDocumentBytes {
		return nil, fmt.Errorf("%w: encoded index document %q size %d exceeds %d",
			ErrDocumentTooLarge, doc.DocumentID, len(raw), maxIndexDocumentBytes)
	}
	return raw, nil
}

// decodeIndexDocument 在解码前拒绝超过上限的索引记录，避免大记录进入查询/
// 统计路径；超限或非法记录返回 ErrIndexCorrupt 包装错误。
func decodeIndexDocument(raw []byte) (IndexDocument, error) {
	if len(raw) > maxIndexDocumentBytes {
		return IndexDocument{}, fmt.Errorf("%w: encoded index record size %d exceeds %d",
			ErrIndexCorrupt, len(raw), maxIndexDocumentBytes)
	}
	var doc IndexDocument
	if err := jsonx.Unmarshal(raw, &doc); err != nil {
		return IndexDocument{}, fmt.Errorf("%w: %v", ErrIndexCorrupt, err)
	}
	return doc, nil
}

// validateDocumentVectors 校验单文档内向量有限且维度一致，返回其向量维度
// （无向量时返回 0）。
func validateDocumentVectors(doc IndexDocument) (int, error) {
	dim := 0
	for _, chunk := range doc.Chunks {
		if len(chunk.Vector) == 0 {
			continue
		}
		if !finiteVector(chunk.Vector) {
			return 0, fmt.Errorf("%w: document %q chunk %q has invalid vector", ErrEmbeddingInvalid, doc.DocumentID, chunk.ID)
		}
		if dim == 0 {
			dim = len(chunk.Vector)
			continue
		}
		if len(chunk.Vector) != dim {
			return 0, fmt.Errorf("%w: document %q has mixed vector dimensions", ErrEmbeddingDimension, doc.DocumentID)
		}
	}
	return dim, nil
}

func metaCompatible(existing, desired IndexMeta) bool {
	if existing.SchemaVersion != desired.SchemaVersion {
		return false
	}
	if existing.EmbeddingProvider != desired.EmbeddingProvider {
		return false
	}
	if existing.EmbeddingModel != desired.EmbeddingModel {
		return false
	}
	// 维度 0 表示“由响应推断/尚无向量”：已有维度优先；只有已有索引
	// 完全没有维度时才允许升级到首次已知维度。
	if existing.Dimension > 0 && desired.Dimension > 0 && existing.Dimension != desired.Dimension {
		return false
	}
	if existing.ChunkerVersion != desired.ChunkerVersion {
		return false
	}
	return true
}

// Meta 实现 VectorIndex。
func (idx *StateVectorIndex) Meta(ctx context.Context) (IndexMeta, error) {
	if err := idx.ready(); err != nil {
		return IndexMeta{}, err
	}
	if err := ctx.Err(); err != nil {
		return IndexMeta{}, err
	}
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return idx.readMetaLocked(ctx)
}

func (idx *StateVectorIndex) readMetaLocked(ctx context.Context) (IndexMeta, error) {
	raw, err := idx.store.Get(ctx, idx.namespace, indexMetaKey)
	if err != nil {
		if errors.Is(err, state.ErrNotFound) {
			return IndexMeta{}, ErrIndexNotBuilt
		}
		return IndexMeta{}, fmt.Errorf("ai: read knowledgebase index meta: %w", err)
	}
	var meta IndexMeta
	if err := jsonx.Unmarshal(raw, &meta); err != nil {
		return IndexMeta{}, fmt.Errorf("%w: decode index meta: %v", ErrIndexCorrupt, err)
	}
	if err := validateStoredMeta(meta); err != nil {
		return IndexMeta{}, err
	}
	return meta, nil
}

// PutDocument 实现 VectorIndex：在活动 generation 中增量写入单篇文档。
func (idx *StateVectorIndex) PutDocument(ctx context.Context, meta IndexMeta, doc IndexDocument) error {
	if err := idx.ready(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	meta = normalizeIndexMeta(meta)
	if meta.SchemaVersion != IndexSchemaVersion {
		return fmt.Errorf("%w: schema version %d (want %d)", ErrIndexIncompatible, meta.SchemaVersion, IndexSchemaVersion)
	}
	if meta.ChunkerVersion != ChunkerVersion {
		return fmt.Errorf("%w: chunker version %d (want %d)", ErrIndexIncompatible, meta.ChunkerVersion, ChunkerVersion)
	}
	if meta.Dimension < 0 || meta.Dimension > maxEmbeddingDimension {
		return fmt.Errorf("%w: invalid dimension %d", ErrIndexIncompatible, meta.Dimension)
	}
	if strings.TrimSpace(doc.DocumentID) == "" || !validDocumentID(doc.DocumentID) {
		return fmt.Errorf("%w: invalid document id %q", ErrIndexCorrupt, doc.DocumentID)
	}
	doc.SchemaVersion = IndexSchemaVersion
	// 由文档向量推断维度（配置维度为 0 时）。
	docDim, err := validateDocumentVectors(doc)
	if err != nil {
		return err
	}
	if meta.Dimension == 0 && docDim > 0 {
		meta.Dimension = docDim
	}
	if docDim > 0 && meta.Dimension > 0 && docDim != meta.Dimension {
		return fmt.Errorf("%w: document %q dimension %d, want %d", ErrEmbeddingDimension, doc.DocumentID, docDim, meta.Dimension)
	}
	if err := validateIndexDocument(doc, meta); err != nil {
		return err
	}

	idx.mu.Lock()
	defer idx.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	var rollbackMeta func() error
	existing, err := idx.readMetaLocked(ctx)
	switch {
	case errors.Is(err, ErrIndexNotBuilt):
		if meta.Generation == "" {
			meta.Generation = "g1"
		}
		meta.UpdatedAt = idx.clock().UTC()
		rawMeta, marshalErr := jsonx.Marshal(meta)
		if marshalErr != nil {
			return fmt.Errorf("ai: encode knowledgebase index meta: %w", marshalErr)
		}
		if putErr := idx.store.Put(ctx, idx.namespace, indexMetaKey, rawMeta); putErr != nil {
			return fmt.Errorf("ai: persist knowledgebase index meta: %w", putErr)
		}
		existing = meta
		rollbackMeta = func() error {
			return idx.store.Delete(context.WithoutCancel(ctx), idx.namespace, indexMetaKey)
		}
	case err != nil:
		return err
	default:
		desired := meta
		if desired.Generation == "" {
			desired.Generation = existing.Generation
		}
		// 允许在已有索引上以相同模型/维度增量更新；忽略调用方的 generation。
		desired.Generation = existing.Generation
		if existing.Dimension > 0 && desired.Dimension > 0 && existing.Dimension != desired.Dimension {
			return fmt.Errorf("%w: existing index dimension %d, document dimension %d",
				ErrEmbeddingDimension, existing.Dimension, desired.Dimension)
		}
		if !metaCompatible(existing, desired) {
			return fmt.Errorf("%w: existing provider=%q model=%q dimension=%d chunker=%d",
				ErrIndexIncompatible, existing.EmbeddingProvider, existing.EmbeddingModel, existing.Dimension, existing.ChunkerVersion)
		}
		meta = existing
		if existing.Dimension == 0 && desired.Dimension > 0 {
			// 从无向量/未知维度升级到已知维度：显式持久化 meta，失败时回滚。
			oldMetaRaw, marshalErr := jsonx.Marshal(existing)
			if marshalErr != nil {
				return fmt.Errorf("ai: encode knowledgebase index meta: %w", marshalErr)
			}
			meta.Dimension = desired.Dimension
			meta.UpdatedAt = idx.clock().UTC()
			newMetaRaw, marshalErr := jsonx.Marshal(meta)
			if marshalErr != nil {
				return fmt.Errorf("ai: encode knowledgebase index meta: %w", marshalErr)
			}
			if putErr := idx.store.Put(ctx, idx.namespace, indexMetaKey, newMetaRaw); putErr != nil {
				return fmt.Errorf("ai: upgrade knowledgebase index meta: %w", putErr)
			}
			rollbackMeta = func() error {
				return idx.store.Put(context.WithoutCancel(ctx), idx.namespace, indexMetaKey, oldMetaRaw)
			}
		}
	}

	rollback := func() error {
		if rollbackMeta == nil {
			return nil
		}
		return rollbackMeta()
	}
	rawDoc, err := encodeIndexDocument(doc)
	if err != nil {
		primary := fmt.Errorf("ai: encode knowledgebase index document: %w", err)
		if rbErr := rollback(); rbErr != nil {
			return errors.Join(primary, fmt.Errorf("ai: rollback knowledgebase index meta: %w", rbErr))
		}
		return primary
	}
	key := idx.docKey(existing.Generation, doc.DocumentID)
	if err := ctx.Err(); err != nil {
		if rbErr := rollback(); rbErr != nil {
			return errors.Join(err, fmt.Errorf("ai: rollback knowledgebase index meta: %w", rbErr))
		}
		return err
	}
	if err := idx.store.Put(ctx, idx.namespace, key, rawDoc); err != nil {
		primary := fmt.Errorf("ai: persist knowledgebase index document %q: %w", doc.DocumentID, err)
		if rbErr := rollback(); rbErr != nil {
			return errors.Join(primary, fmt.Errorf("ai: rollback knowledgebase index meta: %w", rbErr))
		}
		return primary
	}
	return nil
}

// GetDocument 实现 VectorIndex。
func (idx *StateVectorIndex) GetDocument(ctx context.Context, docID string) (IndexDocument, bool, error) {
	if err := idx.ready(); err != nil {
		return IndexDocument{}, false, err
	}
	if err := ctx.Err(); err != nil {
		return IndexDocument{}, false, err
	}
	docID = strings.TrimSpace(docID)
	if docID == "" {
		return IndexDocument{}, false, fmt.Errorf("%w: empty document id", ErrIndexCorrupt)
	}
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	meta, err := idx.readMetaLocked(ctx)
	if err != nil {
		return IndexDocument{}, false, err
	}
	raw, err := idx.store.Get(ctx, idx.namespace, idx.docKey(meta.Generation, docID))
	if err != nil {
		if errors.Is(err, state.ErrNotFound) {
			return IndexDocument{}, false, nil
		}
		return IndexDocument{}, false, fmt.Errorf("ai: read knowledgebase index document %q: %w", docID, err)
	}
	doc, err := decodeIndexDocument(raw)
	if err != nil {
		return IndexDocument{}, false, fmt.Errorf("decode index document %q: %w", docID, err)
	}
	if err := validateIndexDocument(doc, meta); err != nil {
		return IndexDocument{}, false, err
	}
	if doc.DocumentID != docID {
		return IndexDocument{}, false, fmt.Errorf("%w: index record key %q contains document %q", ErrIndexCorrupt, docID, doc.DocumentID)
	}
	return cloneIndexDocument(doc), true, nil
}

// DeleteDocument 实现 VectorIndex。
func (idx *StateVectorIndex) DeleteDocument(ctx context.Context, docID string) error {
	if err := idx.ready(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	docID = strings.TrimSpace(docID)
	if docID == "" {
		return nil
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	meta, err := idx.readMetaLocked(ctx)
	if err != nil {
		if errors.Is(err, ErrIndexNotBuilt) {
			return nil
		}
		return err
	}
	if err := idx.store.Delete(ctx, idx.namespace, idx.docKey(meta.Generation, docID)); err != nil {
		return fmt.Errorf("ai: delete knowledgebase index document %q: %w", docID, err)
	}
	return nil
}

// Query 实现 VectorIndex：按余弦相似度返回确定性排序的块命中。
//
// limit <= 0 返回全部命中；排序为 score 降序、document_id 升序、
// chunk_index 升序、chunk_id 升序。
func (idx *StateVectorIndex) Query(ctx context.Context, queryVector []float64, limit int) ([]VectorMatch, error) {
	if err := idx.ready(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !finiteVector(queryVector) {
		return nil, fmt.Errorf("%w: query vector is empty or invalid", ErrEmbeddingInvalid)
	}
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	meta, err := idx.readMetaLocked(ctx)
	if err != nil {
		return nil, err
	}
	if meta.Dimension > 0 && len(queryVector) != meta.Dimension {
		return nil, fmt.Errorf("%w: query dimension %d, want %d", ErrEmbeddingDimension, len(queryVector), meta.Dimension)
	}
	if meta.Dimension == 0 {
		return nil, nil
	}
	items, err := idx.store.List(ctx, idx.namespace, indexGenerationPrefix(meta.Generation), 0)
	if err != nil {
		return nil, fmt.Errorf("ai: list knowledgebase index: %w", err)
	}
	queryNorm := vectorNorm(queryVector)
	var matches []VectorMatch
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		doc, err := decodeIndexDocument(item.Value)
		if err != nil {
			return nil, fmt.Errorf("decode index record %q: %w", item.Key, err)
		}
		if err := validateIndexDocument(doc, meta); err != nil {
			return nil, err
		}
		expectedID := strings.TrimPrefix(item.Key, indexGenerationPrefix(meta.Generation))
		if doc.DocumentID != expectedID {
			return nil, fmt.Errorf("%w: index record key %q contains document %q", ErrIndexCorrupt, expectedID, doc.DocumentID)
		}
		for _, chunk := range doc.Chunks {
			if len(chunk.Vector) == 0 {
				continue
			}
			score := cosineSimilarity(queryVector, queryNorm, chunk.Vector)
			if !finiteScore(score) {
				return nil, fmt.Errorf("%w: index document %q chunk %q produced a non-finite score", ErrIndexCorrupt, doc.DocumentID, chunk.ID)
			}
			matches = append(matches, VectorMatch{
				DocumentID:   doc.DocumentID,
				ChunkID:      chunk.ID,
				ChunkIndex:   chunk.Index,
				Score:        score,
				DocumentHash: doc.ContentHash,
				Hash:         chunk.Hash,
				Start:        chunk.Start,
				End:          chunk.End,
				Heading:      chunk.Heading,
			})
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].Score != matches[j].Score {
			return matches[i].Score > matches[j].Score
		}
		if matches[i].DocumentID != matches[j].DocumentID {
			return matches[i].DocumentID < matches[j].DocumentID
		}
		if matches[i].ChunkIndex != matches[j].ChunkIndex {
			return matches[i].ChunkIndex < matches[j].ChunkIndex
		}
		return matches[i].ChunkID < matches[j].ChunkID
	})
	if limit > 0 && len(matches) > limit {
		matches = matches[:limit]
	}
	return matches, nil
}

func finiteScore(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}

// vectorMaxAbs 返回向量的最大绝对值分量；空向量或含 NaN/Inf 返回 false。
func vectorMaxAbs(vector []float64) (float64, bool) {
	if len(vector) == 0 {
		return 0, false
	}
	maxAbs := 0.0
	for _, value := range vector {
		if !finiteScore(value) {
			return 0, false
		}
		if abs := math.Abs(value); abs > maxAbs {
			maxAbs = abs
		}
	}
	return maxAbs, true
}

// vectorNorm 以缩放方式计算 L2 范数，避免有限极大分量的平方溢出为 +Inf/NaN；
// 数学范数超过 float64 上限时饱和到 math.MaxFloat64。非法或空向量返回 0。
func vectorNorm(vector []float64) float64 {
	maxAbs, ok := vectorMaxAbs(vector)
	if !ok || maxAbs == 0 {
		return 0
	}
	var sum float64
	for _, value := range vector {
		scaled := value / maxAbs
		sum += scaled * scaled
	}
	root := math.Sqrt(sum)
	if !finiteScore(root) {
		return 0
	}
	norm := maxAbs * root
	if math.IsInf(norm, 0) || math.IsNaN(norm) {
		return math.MaxFloat64
	}
	return norm
}

// cosineSimilarity 使用按最大绝对值缩放的余弦相似度，保证有限分量不会因
// 中间平方/乘积溢出产生 +Inf/NaN；非法输入或非有限结果返回 0。
//
// aNorm 保留为调用方预计算范数的兼容参数；实际计算独立缩放两侧向量。
func cosineSimilarity(a []float64, aNorm float64, b []float64) float64 {
	_ = aNorm
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	aScale, aOK := vectorMaxAbs(a)
	bScale, bOK := vectorMaxAbs(b)
	if !aOK || !bOK || aScale == 0 || bScale == 0 {
		return 0
	}
	var dot, normA2, normB2 float64
	for i := range a {
		av := a[i] / aScale
		bv := b[i] / bScale
		dot += av * bv
		normA2 += av * av
		normB2 += bv * bv
	}
	denom := math.Sqrt(normA2 * normB2)
	if denom == 0 || !finiteScore(denom) {
		return 0
	}
	score := dot / denom
	if !finiteScore(score) {
		return 0
	}
	if score > 1 {
		score = 1
	} else if score < -1 {
		score = -1
	}
	return score
}

// ListDocuments 实现 VectorIndex；存在损坏记录时返回有效记录与 ErrIndexCorrupt。
func (idx *StateVectorIndex) ListDocuments(ctx context.Context) ([]IndexDocument, error) {
	if err := idx.ready(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	meta, err := idx.readMetaLocked(ctx)
	if err != nil {
		return nil, err
	}
	docs, corrupt, _, _, err := idx.listDocumentsLocked(ctx, meta)
	if err != nil {
		return nil, err
	}
	if corrupt > 0 {
		return docs, fmt.Errorf("%w: %d corrupt index records", ErrIndexCorrupt, corrupt)
	}
	return docs, nil
}

func (idx *StateVectorIndex) listDocumentsLocked(ctx context.Context, meta IndexMeta) ([]IndexDocument, int, int, int, error) {
	prefix := indexGenerationPrefix(meta.Generation)
	items, err := idx.store.List(ctx, idx.namespace, prefix, 0)
	if err != nil {
		return nil, 0, 0, 0, fmt.Errorf("ai: list knowledgebase index: %w", err)
	}
	docs := make([]IndexDocument, 0, len(items))
	corrupt := 0
	chunks := 0
	bytesTotal := 0
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return nil, 0, 0, 0, err
		}
		bytesTotal += len(item.Value)
		doc, err := decodeIndexDocument(item.Value)
		if err != nil {
			corrupt++
			continue
		}
		if err := validateIndexDocument(doc, meta); err != nil {
			corrupt++
			continue
		}
		expectedID := strings.TrimPrefix(item.Key, prefix)
		if doc.DocumentID != expectedID {
			corrupt++
			continue
		}
		// jsonx.Unmarshal 已为本次读取分配独立对象，无需再次深拷贝向量/元数据。
		docs = append(docs, doc)
		chunks += len(doc.Chunks)
	}
	sort.Slice(docs, func(i, j int) bool { return docs[i].DocumentID < docs[j].DocumentID })
	return docs, corrupt, chunks, bytesTotal, nil
}

// Rebuild 实现 VectorIndex：在 staging generation 写入全部文档后原子切换 meta。
func (idx *StateVectorIndex) Rebuild(ctx context.Context, meta IndexMeta, docs []IndexDocument) error {
	if err := idx.ready(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	meta = normalizeIndexMeta(meta)
	if meta.SchemaVersion != IndexSchemaVersion {
		return fmt.Errorf("%w: schema version %d (want %d)", ErrIndexIncompatible, meta.SchemaVersion, IndexSchemaVersion)
	}
	if meta.ChunkerVersion != ChunkerVersion {
		return fmt.Errorf("%w: chunker version %d (want %d)", ErrIndexIncompatible, meta.ChunkerVersion, ChunkerVersion)
	}
	if meta.Dimension < 0 || meta.Dimension > maxEmbeddingDimension {
		return fmt.Errorf("%w: invalid dimension %d", ErrIndexIncompatible, meta.Dimension)
	}
	seen := make(map[string]bool, len(docs))
	dimension := meta.Dimension
	for i := range docs {
		doc := &docs[i]
		if doc.SchemaVersion != IndexSchemaVersion {
			return fmt.Errorf("%w: document schema version %d (want %d)", ErrIndexIncompatible, doc.SchemaVersion, IndexSchemaVersion)
		}
		if strings.TrimSpace(doc.DocumentID) == "" {
			return fmt.Errorf("%w: missing document id", ErrIndexCorrupt)
		}
		if seen[doc.DocumentID] {
			return fmt.Errorf("%w: duplicate document %q in rebuild", ErrIndexCorrupt, doc.DocumentID)
		}
		seen[doc.DocumentID] = true
		docDim, err := validateDocumentVectors(*doc)
		if err != nil {
			return err
		}
		if docDim > 0 {
			if dimension == 0 {
				dimension = docDim
			} else if docDim != dimension {
				return fmt.Errorf("%w: document %q dimension %d, want %d",
					ErrEmbeddingDimension, doc.DocumentID, docDim, dimension)
			}
		}
	}
	// meta 未显式给出维度时由重建文档推断，避免写入无法查询的维度 0 索引。
	meta.Dimension = dimension
	for i := range docs {
		if err := validateIndexDocument(docs[i], meta); err != nil {
			return err
		}
	}

	idx.rebuildMu.Lock()
	defer idx.rebuildMu.Unlock()

	idx.mu.RLock()
	existing, err := idx.readMetaLocked(ctx)
	idx.mu.RUnlock()
	if err != nil && !errors.Is(err, ErrIndexNotBuilt) && !errors.Is(err, ErrIndexCorrupt) && !errors.Is(err, ErrIndexIncompatible) {
		return err
	}
	generation := idx.nextGeneration(meta, docs, existing.Generation)
	meta.Generation = generation
	if meta.UpdatedAt.IsZero() {
		meta.UpdatedAt = idx.clock().UTC()
	} else {
		meta.UpdatedAt = meta.UpdatedAt.UTC()
	}

	written := make([]string, 0, len(docs))
	cleanup := func() {
		cleanupCtx := context.WithoutCancel(ctx)
		for _, key := range written {
			_ = idx.store.Delete(cleanupCtx, idx.namespace, key)
		}
	}
	for i := range docs {
		if err := ctx.Err(); err != nil {
			cleanup()
			return err
		}
		raw, err := encodeIndexDocument(docs[i])
		if err != nil {
			cleanup()
			return fmt.Errorf("ai: encode knowledgebase index document %q: %w", docs[i].DocumentID, err)
		}
		key := idx.docKey(generation, docs[i].DocumentID)
		if err := idx.store.Put(ctx, idx.namespace, key, raw); err != nil {
			cleanup()
			return fmt.Errorf("ai: stage knowledgebase index document %q: %w", docs[i].DocumentID, err)
		}
		written = append(written, key)
	}
	rawMeta, err := jsonx.Marshal(meta)
	if err != nil {
		cleanup()
		return fmt.Errorf("ai: encode knowledgebase index meta: %w", err)
	}

	idx.mu.Lock()
	defer idx.mu.Unlock()
	if err := ctx.Err(); err != nil {
		cleanup()
		return err
	}
	if err := idx.store.Put(ctx, idx.namespace, indexMetaKey, rawMeta); err != nil {
		cleanup()
		return fmt.Errorf("ai: persist knowledgebase index meta: %w", err)
	}
	if existing.Generation != "" && existing.Generation != generation {
		cleanupCtx := context.WithoutCancel(ctx)
		if oldItems, listErr := idx.store.List(cleanupCtx, idx.namespace, indexGenerationPrefix(existing.Generation), 0); listErr == nil {
			for _, item := range oldItems {
				_ = idx.store.Delete(cleanupCtx, idx.namespace, item.Key)
			}
		}
	}
	return nil
}

func (idx *StateVectorIndex) nextGeneration(meta IndexMeta, docs []IndexDocument, existingGeneration string) string {
	hasher := sha256.New()
	_, _ = hasher.Write([]byte(fmt.Sprintf("%d|%d|%s|%s|%d|", meta.SchemaVersion, meta.ChunkerVersion, meta.EmbeddingProvider, meta.EmbeddingModel, meta.Dimension)))
	for i := range docs {
		_, _ = hasher.Write([]byte(docs[i].DocumentID))
		_, _ = hasher.Write([]byte{0})
		_, _ = hasher.Write([]byte(docs[i].ContentHash))
		_, _ = hasher.Write([]byte{0})
		for _, chunk := range docs[i].Chunks {
			_, _ = hasher.Write([]byte(chunk.ID))
			_, _ = hasher.Write([]byte{0})
		}
	}
	hash := hex.EncodeToString(hasher.Sum(nil)[:6])
	base := "g-" + hash
	candidate := base
	for i := 2; candidate == existingGeneration; i++ {
		candidate = fmt.Sprintf("%s-%d", base, i)
	}
	return candidate
}

type indexDocumentScan struct {
	documents    int
	corrupt      int
	chunks       int
	vectorChunks int
	bytesTotal   int
	hashes       map[string]string
}

// scanDocumentsLocked 单遍扫描索引记录并完成校验/计数，不保留或克隆文档；
// collectHashes 为 true 时同时记录有效文档的 content_hash 供 stale 校验使用。
func (idx *StateVectorIndex) scanDocumentsLocked(ctx context.Context, meta IndexMeta, collectHashes bool) (indexDocumentScan, error) {
	prefix := indexGenerationPrefix(meta.Generation)
	items, err := idx.store.List(ctx, idx.namespace, prefix, 0)
	if err != nil {
		return indexDocumentScan{}, fmt.Errorf("ai: list knowledgebase index: %w", err)
	}
	scan := indexDocumentScan{}
	if collectHashes {
		scan.hashes = make(map[string]string, len(items))
	}
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return indexDocumentScan{}, err
		}
		scan.bytesTotal += len(item.Value)
		doc, err := decodeIndexDocument(item.Value)
		if err != nil {
			scan.corrupt++
			continue
		}
		if err := validateIndexDocument(doc, meta); err != nil {
			scan.corrupt++
			continue
		}
		if doc.DocumentID != strings.TrimPrefix(item.Key, prefix) {
			scan.corrupt++
			continue
		}
		scan.documents++
		scan.chunks += len(doc.Chunks)
		for _, chunk := range doc.Chunks {
			if len(chunk.Vector) > 0 {
				scan.vectorChunks++
			}
		}
		if collectHashes {
			scan.hashes[doc.DocumentID] = doc.ContentHash
		}
	}
	return scan, nil
}

// Stats 实现 VectorIndex；索引损坏/不兼容时通过 State 与 Corrupt 报告，
// 只有底层 state 读写错误才返回 error。
func (idx *StateVectorIndex) Stats(ctx context.Context) (VectorIndexStats, error) {
	stats, _, err := idx.statsWithHashes(ctx, false)
	return stats, err
}

// statsWithHashes 单遍扫描索引生成统计；collectHashes 为 true 时同时返回
// 有效索引文档的 document_id -> content_hash，供混合 Stats 在一次扫描中完成
// 计数与 stale 校验。
func (idx *StateVectorIndex) statsWithHashes(ctx context.Context, collectHashes bool) (VectorIndexStats, map[string]string, error) {
	if err := idx.ready(); err != nil {
		return VectorIndexStats{}, nil, err
	}
	if err := ctx.Err(); err != nil {
		return VectorIndexStats{}, nil, err
	}
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return idx.statsLocked(ctx, collectHashes)
}

func (idx *StateVectorIndex) statsLocked(ctx context.Context, collectHashes bool) (VectorIndexStats, map[string]string, error) {
	stats := VectorIndexStats{SchemaVersion: IndexSchemaVersion, State: IndexStateEmpty}
	rawMeta, err := idx.store.Get(ctx, idx.namespace, indexMetaKey)
	if err != nil {
		if errors.Is(err, state.ErrNotFound) {
			return stats, nil, nil
		}
		return VectorIndexStats{}, nil, fmt.Errorf("ai: read knowledgebase index meta: %w", err)
	}
	stats.Bytes += len(rawMeta)
	var meta IndexMeta
	if err := jsonx.Unmarshal(rawMeta, &meta); err != nil {
		stats.State = IndexStateCorrupt
		stats.Corrupt = 1
		return stats, nil, nil
	}
	stats.SchemaVersion = meta.SchemaVersion
	stats.Generation = meta.Generation
	stats.Dimension = meta.Dimension
	stats.EmbeddingProvider = meta.EmbeddingProvider
	stats.EmbeddingModel = meta.EmbeddingModel
	stats.ChunkerVersion = meta.ChunkerVersion
	stats.UpdatedAt = meta.UpdatedAt
	if err := validateStoredMeta(meta); err != nil {
		if errors.Is(err, ErrIndexIncompatible) {
			stats.State = IndexStateIncompatible
		} else {
			stats.State = IndexStateCorrupt
			stats.Corrupt = 1
		}
		return stats, nil, nil
	}
	scan, err := idx.scanDocumentsLocked(ctx, meta, collectHashes)
	if err != nil {
		return VectorIndexStats{}, nil, err
	}
	stats.Documents = scan.documents
	stats.Chunks = scan.chunks
	stats.VectorChunks = scan.vectorChunks
	stats.Bytes += scan.bytesTotal
	stats.Corrupt = scan.corrupt
	if stats.Corrupt > 0 {
		stats.State = IndexStateCorrupt
	} else {
		stats.State = IndexStateReady
	}
	return stats, scan.hashes, nil
}
