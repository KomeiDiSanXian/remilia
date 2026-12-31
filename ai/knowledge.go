package ai

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// DefaultKnowledgeNamespace 是 KnowledgeBase 在注入的 state.Store 中使用的
// namespace。账号隔离由调用方通过 state.Scoped 或 filestore 目录完成。
const DefaultKnowledgeNamespace = "ai.kb"

const (
	// maxDocumentBytes 是单文档基础内容（不含分块引用）的 JSON 上限。
	maxDocumentBytes = 512 << 10
	// maxStoredDocumentBytes 为分块引用等增量元数据留出空间，同时仍保持有界。
	maxStoredDocumentBytes = 2 << 20
	maxDocumentID          = 128
	defaultQueryTop        = 5
	maxQueryTop            = 50

	defaultMaxQueryRunes    = 1024
	minMaxQueryRunes        = 16
	maxMaxQueryRunes        = 8192
	defaultListLimit        = 20
	maxListLimit            = 100
	defaultEmbeddingTimeout = 10 * time.Second
	maxEmbeddingTimeout     = 5 * time.Minute
)

var (
	// ErrKnowledgeBaseUnavailable 表示没有注入 state.Store。
	ErrKnowledgeBaseUnavailable = errors.New("ai: knowledgebase store is not available")
	// ErrDocumentNotFound 表示文档不存在。
	ErrDocumentNotFound = errors.New("ai: knowledgebase document not found")
	// ErrEmptyQuery 表示检索词为空。
	ErrEmptyQuery = errors.New("ai: knowledgebase query is empty")
	// ErrDocumentTooLarge 表示文档超过大小/分块上限。
	ErrDocumentTooLarge = errors.New("ai: knowledgebase document is too large")
	// ErrInvalidDocument 表示文档输入格式或内容非法。
	ErrInvalidDocument = errors.New("ai: invalid knowledgebase document")
	// ErrUnsupportedDocumentType 表示不支持的文档类型/格式。
	ErrUnsupportedDocumentType = errors.New("ai: unsupported knowledgebase document type")
	// ErrInvalidChunkConfig 表示分块配置非法。
	ErrInvalidChunkConfig = errors.New("ai: invalid knowledgebase chunk config")
	// ErrInvalidRetrievalConfig 表示检索配置/权重非法。
	ErrInvalidRetrievalConfig = errors.New("ai: invalid knowledgebase retrieval config")
	// ErrQueryTooLarge 表示查询文本超过最大长度。
	ErrQueryTooLarge = errors.New("ai: knowledgebase query is too large")
	// ErrDocumentIncompatible 表示知识库文档记录 schema 版本不兼容（未来版本）。
	ErrDocumentIncompatible = errors.New("ai: knowledgebase document schema is incompatible")
	// ErrDocumentCorrupt 表示知识库文档记录 JSON 损坏。
	ErrDocumentCorrupt = errors.New("ai: knowledgebase document is corrupt")
)

// Document 是知识库中的一篇文档。
//
// v2.0 前缺少 schema_version（版本 0）的预发布记录不再兼容，读取返回
// ErrDocumentIncompatible 并保留原始字节；显式 schema_version=1 的旧文档
// 可通过 `remilia`/`/ai kb scope migrate` 显式迁移到当前 DocumentSchemaVersion。
// 高于当前版本的记录同样返回 ErrDocumentIncompatible 并保留原始字节。
type Document struct {
	// SchemaVersion 是文档记录 schema 版本；当前写入固定为 DocumentSchemaVersion。
	SchemaVersion int               `json:"schema_version,omitempty"`
	ID            string            `json:"id"`
	Title         string            `json:"title,omitempty"`
	Text          string            `json:"text"`
	Metadata      map[string]string `json:"metadata,omitempty"`
	// UpdatedAt 是 UTC 时间；零值在 Upsert 时填充为当前时间。
	UpdatedAt time.Time `json:"updated_at"`
	// Format 是摄入格式（text/markdown/json）；空值兼容旧文档，视为 text。
	Format string `json:"format,omitempty"`
	// ContentHash 是标题/格式/正文/元数据的确定性摘要，用于索引新鲜度校验。
	ContentHash string `json:"content_hash,omitempty"`
	// ChunkRefs 是确定性分块引用（偏移指向 Text）；旧文档可为空，由 reindex 补齐。
	ChunkRefs []ChunkRef `json:"chunk_refs,omitempty"`
	// Scope 是持久化的可见性/ACL 元数据；nil 表示旧记录或已删除显式 scope，
	// 按知识库 ScopePolicy 默认可见性处理。
	Scope *DocumentScope `json:"scope,omitempty"`
}

func decodeKnowledgeDocument(raw []byte) (Document, error) {
	var doc Document
	if err := jsonx.Unmarshal(raw, &doc); err != nil {
		return Document{}, fmt.Errorf("%w: decode error: %v", ErrDocumentCorrupt, err)
	}
	if doc.SchemaVersion <= 0 {
		return Document{}, fmt.Errorf("%w: missing schema_version (pre-2.0 knowledgebase records are unsupported; current %d)",
			ErrDocumentIncompatible, DocumentSchemaVersion)
	}
	if doc.SchemaVersion > DocumentSchemaVersion {
		return Document{}, fmt.Errorf("%w: schema_version %d (want <= %d)",
			ErrDocumentIncompatible, doc.SchemaVersion, DocumentSchemaVersion)
	}
	return doc, nil
}

// HitChunk 是混合检索命中的块摘要。
type HitChunk struct {
	ChunkID  string            `json:"chunk_id"`
	Index    int               `json:"index"`
	Text     string            `json:"text"`
	Score    float64           `json:"score"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

// Hit 是一条检索结果。
type Hit struct {
	Document Document `json:"document"`
	Score    float64  `json:"score"`
	// 以下字段为 #438 增量字段：关键词模式保持 Score 兼容。
	LexicalScore  float64    `json:"lexical_score,omitempty"`
	VectorScore   float64    `json:"vector_score,omitempty"`
	RetrievalMode string     `json:"retrieval_mode,omitempty"`
	Fallback      bool       `json:"fallback,omitempty"`
	Chunks        []HitChunk `json:"chunks,omitempty"`
	// Citation 是可追溯的引用元数据（文档/来源/命名空间/scope/分数）。
	Citation Citation `json:"citation,omitzero"`
}

// RetrievalMode 是知识库检索模式。
type RetrievalMode string

const (
	// RetrievalAuto 在启用嵌入时使用 hybrid，否则使用 keyword。
	RetrievalAuto RetrievalMode = "auto"
	// RetrievalKeyword 强制使用确定性 BM25 关键词检索（不调用嵌入提供方）。
	RetrievalKeyword RetrievalMode = "keyword"
	// RetrievalHybrid 使用 BM25 + 向量混合检索；向量不可用时回退 keyword。
	RetrievalHybrid RetrievalMode = "hybrid"
)

// RetrievalWeights 是混合检索权重；两个权重均 >= 0 且不能同时为 0。
type RetrievalWeights struct {
	Lexical float64 `json:"lexical"`
	Vector  float64 `json:"vector"`
}

// RetrievalConfig 是知识库检索配置。
type RetrievalConfig struct {
	Mode RetrievalMode `json:"mode,omitempty"`
	// Weights 零值使用默认 0.5/0.5。
	Weights RetrievalWeights `json:"weights"`
	// MaxQueryRunes 是查询最大 rune 数，默认 1024。
	MaxQueryRunes int `json:"max_query_runes,omitempty"`
}

// EmbeddingOnError 是嵌入失败时的摄入行为。
type EmbeddingOnError string

const (
	// EmbeddingOnErrorFail 让摄入失败并保持旧文档/索引不变（返回 typed error）。
	EmbeddingOnErrorFail EmbeddingOnError = "fail"
	// EmbeddingOnErrorFallback 仍写入文档与分块，但跳过向量并标记索引降级。
	EmbeddingOnErrorFallback EmbeddingOnError = "fallback"
)

// EmbeddingConfig 是知识库嵌入配置。
type EmbeddingConfig struct {
	Provider EmbeddingProvider
	// BatchSize 是单次嵌入批大小（1..128，默认 32）。
	BatchSize int
	// Timeout 是单批嵌入调用超时（默认 10s，最大 5m）。
	Timeout time.Duration
	// OnError 是嵌入失败时的行为（默认 fallback）。
	OnError EmbeddingOnError
}

// KnowledgeConfig 是 KnowledgeBase 的增量配置。
type KnowledgeConfig struct {
	Chunk     ChunkConfig
	Retrieval RetrievalConfig
	Embedding EmbeddingConfig
	// Index 是可选向量索引后端；nil 时使用基于 state.Store 的 StateVectorIndex。
	Index VectorIndex
	// Scope 是文档可见性默认策略（默认 public 保持旧文档/未显式 scope 兼容）。
	Scope ScopePolicy
}

// ScopePolicy 是知识库 scope 默认策略配置。
type ScopePolicy struct {
	// DefaultVisibility 是旧文档（无 scope）与摄入未显式指定 visibility 时
	// 使用的可见性：public（默认）| restricted。
	DefaultVisibility ScopeVisibility `json:"default_visibility,omitempty"`
}

// DefaultKnowledgeConfig 返回默认配置：确定性分块、keyword/auto 检索、
// 禁用嵌入，保持既有 BM25 行为不变。
func DefaultKnowledgeConfig() KnowledgeConfig {
	return KnowledgeConfig{
		Chunk: DefaultChunkConfig(),
		Retrieval: RetrievalConfig{
			Mode:          RetrievalAuto,
			Weights:       RetrievalWeights{Lexical: 0.5, Vector: 0.5},
			MaxQueryRunes: defaultMaxQueryRunes,
		},
		Embedding: EmbeddingConfig{
			BatchSize: defaultEmbeddingBatchSize,
			Timeout:   defaultEmbeddingTimeout,
			OnError:   EmbeddingOnErrorFallback,
		},
		Scope: ScopePolicy{DefaultVisibility: ScopeVisibilityPublic},
	}
}

func normalizeRetrievalMode(mode RetrievalMode) (RetrievalMode, error) {
	value := RetrievalMode(strings.ToLower(strings.TrimSpace(string(mode))))
	switch value {
	case "", RetrievalAuto:
		return RetrievalAuto, nil
	case RetrievalKeyword, RetrievalHybrid:
		return value, nil
	default:
		return "", fmt.Errorf("%w: unknown retrieval mode %q (want auto|keyword|hybrid)", ErrInvalidRetrievalConfig, mode)
	}
}

func normalizeRetrievalWeights(weights RetrievalWeights) (RetrievalWeights, error) {
	if weights.Lexical == 0 && weights.Vector == 0 {
		return RetrievalWeights{Lexical: 0.5, Vector: 0.5}, nil
	}
	if math.IsNaN(weights.Lexical) || math.IsInf(weights.Lexical, 0) || weights.Lexical < 0 || weights.Lexical > 1e6 {
		return RetrievalWeights{}, fmt.Errorf("%w: lexical weight must be finite and >= 0", ErrInvalidRetrievalConfig)
	}
	if math.IsNaN(weights.Vector) || math.IsInf(weights.Vector, 0) || weights.Vector < 0 || weights.Vector > 1e6 {
		return RetrievalWeights{}, fmt.Errorf("%w: vector weight must be finite and >= 0", ErrInvalidRetrievalConfig)
	}
	if weights.Lexical+weights.Vector <= 0 {
		return RetrievalWeights{}, fmt.Errorf("%w: lexical and vector weights cannot both be zero", ErrInvalidRetrievalConfig)
	}
	return weights, nil
}

func normalizeKnowledgeConfig(cfg KnowledgeConfig) (KnowledgeConfig, error) {
	chunk, err := normalizeChunkConfig(cfg.Chunk)
	if err != nil {
		return KnowledgeConfig{}, err
	}
	cfg.Chunk = chunk
	mode, err := normalizeRetrievalMode(cfg.Retrieval.Mode)
	if err != nil {
		return KnowledgeConfig{}, err
	}
	cfg.Retrieval.Mode = mode
	weights, err := normalizeRetrievalWeights(cfg.Retrieval.Weights)
	if err != nil {
		return KnowledgeConfig{}, err
	}
	cfg.Retrieval.Weights = weights
	if cfg.Retrieval.MaxQueryRunes == 0 {
		cfg.Retrieval.MaxQueryRunes = defaultMaxQueryRunes
	}
	if cfg.Retrieval.MaxQueryRunes < minMaxQueryRunes || cfg.Retrieval.MaxQueryRunes > maxMaxQueryRunes {
		return KnowledgeConfig{}, fmt.Errorf("%w: max_query_runes must be in [%d, %d], got %d",
			ErrInvalidRetrievalConfig, minMaxQueryRunes, maxMaxQueryRunes, cfg.Retrieval.MaxQueryRunes)
	}
	if cfg.Embedding.BatchSize == 0 {
		cfg.Embedding.BatchSize = defaultEmbeddingBatchSize
	}
	if cfg.Embedding.BatchSize < 1 || cfg.Embedding.BatchSize > maxEmbeddingBatch {
		return KnowledgeConfig{}, fmt.Errorf("%w: embedding batch_size must be in [1, %d], got %d",
			ErrInvalidRetrievalConfig, maxEmbeddingBatch, cfg.Embedding.BatchSize)
	}
	if cfg.Embedding.Timeout <= 0 {
		cfg.Embedding.Timeout = defaultEmbeddingTimeout
	}
	if cfg.Embedding.Timeout > maxEmbeddingTimeout {
		return KnowledgeConfig{}, fmt.Errorf("%w: embedding timeout must be <= %s, got %s",
			ErrInvalidRetrievalConfig, maxEmbeddingTimeout, cfg.Embedding.Timeout)
	}
	if cfg.Embedding.OnError == "" {
		cfg.Embedding.OnError = EmbeddingOnErrorFallback
	}
	switch cfg.Embedding.OnError {
	case EmbeddingOnErrorFail, EmbeddingOnErrorFallback:
	default:
		return KnowledgeConfig{}, fmt.Errorf("%w: embedding on_error must be fail|fallback, got %q",
			ErrInvalidRetrievalConfig, cfg.Embedding.OnError)
	}
	scopeVisibility, err := normalizeVisibility(cfg.Scope.DefaultVisibility)
	if err != nil {
		return KnowledgeConfig{}, err
	}
	cfg.Scope.DefaultVisibility = scopeVisibility
	return cfg, nil
}

// QueryOptions 是单次检索的覆盖选项。
type QueryOptions struct {
	Text    string
	Limit   int
	Mode    RetrievalMode
	Weights *RetrievalWeights
	// Filters 按文档 Metadata 精确匹配（例如 channel/source）。
	Filters map[string]string
	// Scope 是显式调用方身份上下文；nil 等价于空上下文（仅 public/默认
	// public 文档可见，显式 restricted 文档 fail closed）。
	Scope *ScopeContext
}

// ListOptions 是文档列表选项。
type ListOptions struct {
	Limit   int
	Offset  int
	Filters map[string]string
	// Scope 非 nil 时只列出该调用方可见的文档；nil 保持管理/兼容语义，
	// 返回全部文档摘要（含 scope 元数据，不含正文）。
	Scope *ScopeContext
}

// DocumentSummary 是列表中的有界文档摘要。
type DocumentSummary struct {
	ID             string            `json:"id"`
	Title          string            `json:"title,omitempty"`
	Format         string            `json:"format,omitempty"`
	Chunks         int               `json:"chunks"`
	UpdatedAt      time.Time         `json:"updated_at"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	SchemaVersion  int               `json:"schema_version,omitempty"`
	Scope          *DocumentScope    `json:"scope,omitempty"`
	EffectiveScope DocumentScope     `json:"effective_scope"`
}

// ListResult 是有界列表结果。
type ListResult struct {
	Total     int               `json:"total"`
	Offset    int               `json:"offset"`
	Limit     int               `json:"limit"`
	Documents []DocumentSummary `json:"documents"`
}

// IngestRequest 是一次文档摄入请求。
type IngestRequest struct {
	ID       string
	Title    string
	Format   IngestFormat
	Content  []byte
	Metadata map[string]string
	// Scope 是可选可见性/ACL；nil 时使用知识库默认可见性。
	Scope *DocumentScope
	// UpdatedAt 零值使用当前时间。
	UpdatedAt time.Time
}

// IngestResult 是摄入结果。
type IngestResult struct {
	Document          Document `json:"document"`
	Chunks            []Chunk  `json:"chunks,omitempty"`
	Created           bool     `json:"created"`
	Updated           bool     `json:"updated"`
	Unchanged         bool     `json:"unchanged,omitempty"`
	ChunkCount        int      `json:"chunk_count"`
	Embedded          bool     `json:"embedded,omitempty"`
	EmbeddingFallback bool     `json:"embedding_fallback,omitempty"`
}

// KnowledgeStats 是知识库指标/健康快照。
type KnowledgeStats struct {
	Documents          int       `json:"documents"`
	Chunks             int       `json:"chunks"`
	IndexState         string    `json:"index_state"`
	IndexVersion       int       `json:"index_version"`
	IndexGeneration    string    `json:"index_generation,omitempty"`
	IndexBytes         int       `json:"index_bytes,omitempty"`
	IndexCorrupt       int       `json:"index_corrupt,omitempty"`
	StaleDocuments     int       `json:"stale_documents,omitempty"`
	IndexUpdatedAt     time.Time `json:"index_updated_at,omitzero"`
	EmbeddingProvider  string    `json:"embedding_provider,omitempty"`
	EmbeddingModel     string    `json:"embedding_model,omitempty"`
	EmbeddingDimension int       `json:"embedding_dimension,omitempty"`
	RetrievalMode      string    `json:"retrieval_mode"`
	LastRetrievalMode  string    `json:"last_retrieval_mode,omitempty"`
	Queries            uint64    `json:"queries"`
	HybridQueries      uint64    `json:"hybrid_queries"`
	Fallbacks          uint64    `json:"fallbacks"`
	Ingestions         uint64    `json:"ingestions"`
	Deletes            uint64    `json:"deletes"`
	Reindexes          uint64    `json:"reindexes"`
	LastFallbackReason string    `json:"last_fallback_reason,omitempty"`
	LastQueryLatencyMS float64   `json:"last_query_latency_ms"`
	AvgQueryLatencyMS  float64   `json:"avg_query_latency_ms"`
	// ScopedQueries 是携带显式调用方 scope 的查询次数（有界计数，无标签）。
	ScopedQueries uint64 `json:"scoped_queries"`
	// ScopeDenied 是因 scope ACL 过滤而被拒绝的候选文档累计数（不暴露文档 ID）。
	ScopeDenied uint64 `json:"scope_denied_documents"`
}

// knowledgeMetrics 保存进程内查询/摄入计数；只用于观测，不参与检索语义。
type knowledgeMetrics struct {
	queries           atomic.Uint64
	hybridQueries     atomic.Uint64
	fallbacks         atomic.Uint64
	ingestions        atomic.Uint64
	deletes           atomic.Uint64
	reindexes         atomic.Uint64
	lastQueryNanos    atomic.Int64
	totalQueryNanos   atomic.Int64
	lastFallback      atomic.Value
	lastRetrievalMode atomic.Value
	scopedQueries     atomic.Uint64
	scopeDenied       atomic.Uint64
}

func loadAtomicString(value *atomic.Value) string {
	if value == nil {
		return ""
	}
	raw := value.Load()
	if raw == nil {
		return ""
	}
	text, _ := raw.(string)
	return text
}

// KnowledgeBase 是基于 state.Store 的文档存储、确定性分块与混合检索。
//
// 默认配置（无嵌入提供方）保持既有确定性 BM25 关键词检索：分数降序，
// 同分按文档 ID 升序。配置 EmbeddingProvider 后可启用 hybrid 检索：
// BM25 归一化分数与块向量余弦相似度按权重合并；向量/索引不可用时自动
// 回退到关键词检索并记录 fallback 统计。
type KnowledgeBase struct {
	store     state.Store
	namespace string
	now       func() time.Time
	cfg       KnowledgeConfig
	index     VectorIndex

	mu       sync.RWMutex
	revision uint64
	metrics  knowledgeMetrics
}

// NewKnowledgeBase 创建知识库视图（关键词/auto 默认配置）。namespace 为空时
// 使用默认值。等价于 NewKnowledgeBaseWithConfig 的默认配置。
func NewKnowledgeBase(store state.Store, namespace string) *KnowledgeBase {
	kb, err := NewKnowledgeBaseWithConfig(store, namespace, KnowledgeConfig{})
	if err != nil {
		// 默认配置始终合法；保守回退到硬编码默认值。
		return &KnowledgeBase{store: store, namespace: normalizeKnowledgeNamespace(namespace), now: time.Now, cfg: DefaultKnowledgeConfig()}
	}
	return kb
}

// NewKnowledgeBaseWithConfig 创建带分块/检索/嵌入/索引配置的知识库。
func NewKnowledgeBaseWithConfig(store state.Store, namespace string, cfg KnowledgeConfig) (*KnowledgeBase, error) {
	normalized, err := normalizeKnowledgeConfig(cfg)
	if err != nil {
		return nil, err
	}
	namespace = normalizeKnowledgeNamespace(namespace)
	kb := &KnowledgeBase{store: store, namespace: namespace, now: time.Now, cfg: normalized}
	if normalized.Index != nil {
		kb.index = normalized.Index
	} else if store != nil {
		kb.index = NewStateVectorIndex(store, namespace)
	}
	return kb, nil
}

func normalizeKnowledgeNamespace(namespace string) string {
	namespace = strings.TrimSpace(namespace)
	if namespace == "" {
		return DefaultKnowledgeNamespace
	}
	return namespace
}

// Namespace 返回使用的 state namespace。
func (kb *KnowledgeBase) Namespace() string {
	if kb == nil {
		return ""
	}
	return kb.namespace
}

// Config 返回规范化后的知识库配置副本。
func (kb *KnowledgeBase) Config() KnowledgeConfig {
	if kb == nil {
		return DefaultKnowledgeConfig()
	}
	return kb.cfg
}

// Index 返回使用的向量索引后端；未配置/无 store 时为 nil。
func (kb *KnowledgeBase) Index() VectorIndex {
	if kb == nil {
		return nil
	}
	return kb.index
}

// Upsert 写入或覆盖一篇文档（兼容旧 API，单 key 原子写文档与分块引用）。
//
// ID 为空时由标题与正文的 sha256 派生，保证同一内容重复写入幂等；
// 其余字段原样保存（Metadata 会复制）。旧路径不写向量索引；启用嵌入后
// 需要混合检索时请使用 Ingest 或 Reindex。
func (kb *KnowledgeBase) Upsert(ctx context.Context, doc Document) (Document, error) {
	if kb == nil || kb.store == nil {
		return Document{}, ErrKnowledgeBaseUnavailable
	}
	if err := ctx.Err(); err != nil {
		return Document{}, err
	}
	doc.SchemaVersion = DocumentSchemaVersion
	doc.Title = strings.TrimSpace(strings.ToValidUTF8(doc.Title, "\uFFFD"))
	doc.Text = strings.TrimSpace(strings.ToValidUTF8(doc.Text, "\uFFFD"))
	if doc.Title == "" && doc.Text == "" {
		return Document{}, errors.New("ai: knowledgebase document needs a title or text")
	}
	doc.ID = strings.TrimSpace(doc.ID)
	if doc.ID == "" {
		doc.ID = deriveDocumentID(doc.Title, doc.Text)
	}
	if !validDocumentID(doc.ID) {
		return Document{}, fmt.Errorf("ai: invalid knowledgebase document id %q", doc.ID)
	}
	format := FormatText
	if strings.TrimSpace(doc.Format) != "" {
		normalized, err := normalizeFormat(IngestFormat(doc.Format))
		if err != nil {
			return Document{}, err
		}
		if normalized != FormatAuto {
			format = normalized
		}
	}
	doc.Metadata = cloneStringMap(doc.Metadata)
	doc.Format = string(format)
	scope := DocumentScope{Visibility: kb.scopeDefaultVisibility()}
	if doc.Scope != nil {
		normalizedScope, err := NormalizeDocumentScope(*doc.Scope, kb.scopeDefaultVisibility())
		if err != nil {
			return Document{}, err
		}
		scope = normalizedScope
	}
	doc.Scope = &scope
	doc.SchemaVersion = DocumentSchemaVersion
	doc.ContentHash = deriveDocumentContentHash(doc.Title, format, doc.Text, doc.Metadata)
	refs, err := chunkDocument(doc.ID, format, doc.Text, kb.cfg.Chunk)
	if err != nil {
		return Document{}, err
	}
	doc.ChunkRefs = refs
	if doc.UpdatedAt.IsZero() {
		doc.UpdatedAt = kb.clock().UTC()
	} else {
		doc.UpdatedAt = doc.UpdatedAt.UTC()
	}
	raw, err := encodeKnowledgeDocument(doc)
	if err != nil {
		return Document{}, err
	}
	kb.mu.Lock()
	defer kb.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Document{}, err
	}
	if oldRaw, getErr := kb.store.Get(ctx, kb.namespace, "doc:"+doc.ID); getErr == nil {
		if _, decErr := decodeKnowledgeDocument(oldRaw); decErr != nil {
			// 未来版本/损坏记录不得被 Upsert 静默覆盖。
			return Document{}, fmt.Errorf("ai: existing knowledgebase document %q: %w", doc.ID, decErr)
		}
	} else if !errors.Is(getErr, state.ErrNotFound) {
		return Document{}, fmt.Errorf("ai: read existing knowledgebase document %q: %w", doc.ID, getErr)
	}
	if err := kb.store.Put(ctx, kb.namespace, "doc:"+doc.ID, raw); err != nil {
		return Document{}, fmt.Errorf("ai: persist knowledgebase document %q: %w", doc.ID, err)
	}
	kb.revision++
	kb.metrics.ingestions.Add(1)
	return doc, nil
}

// Ingest 摄入 text/Markdown/JSON 文档：校验大小/类型、确定性分块、可选嵌入，
// 并原子更新文档与向量索引。重复相同内容幂等返回 Unchanged；更新失败或
// 取消时恢复旧文档并保持旧索引不变。
func (kb *KnowledgeBase) Ingest(ctx context.Context, req IngestRequest) (IngestResult, error) {
	if kb == nil || kb.store == nil {
		return IngestResult{}, ErrKnowledgeBaseUnavailable
	}
	if err := ctx.Err(); err != nil {
		return IngestResult{}, err
	}
	if len(req.Content) > MaxIngestBytes {
		return IngestResult{}, fmt.Errorf("%w: input %d bytes exceeds %d", ErrDocumentTooLarge, len(req.Content), MaxIngestBytes)
	}
	format, err := normalizeFormat(req.Format)
	if err != nil {
		return IngestResult{}, err
	}
	metadata := cloneStringMap(req.Metadata)
	if format == FormatAuto {
		format, err = detectIngestFormat(req.Content, metadata)
		if err != nil {
			return IngestResult{}, err
		}
	}
	doc, chunks, err := kb.prepareIngestDocument(req, format, metadata)
	if err != nil {
		return IngestResult{}, err
	}

	// 幂等重复检测：相同内容且索引已新鲜时直接返回既有文档，不重写。
	// 若此前因嵌入提供方故障走 fallback（块无向量）或索引缺失/过期，
	// 则继续执行嵌入并刷新该文档的索引，提供方恢复后的下一次摄入即可自愈。
	existingDoc, unchanged, err := kb.findUnchangedDocument(ctx, doc)
	if err != nil {
		return IngestResult{}, err
	}
	if unchanged {
		existingScope, scopeErr := kb.effectiveDocumentScope(existingDoc)
		if scopeErr != nil {
			unchanged = false
		} else if !sameDocumentScope(existingScope, *doc.Scope) || existingDoc.SchemaVersion < DocumentSchemaVersion {
			// 内容未变化但 scope/schema 变化：只更新文档记录，保留现有
			// 分块与向量索引（不重新嵌入，也不删除旧索引条目）。
			return kb.updateDocumentScopeOnly(ctx, existingDoc, doc)
		}
	}
	if unchanged {
		fresh, err := kb.indexFreshForDocument(ctx, existingDoc)
		if err != nil {
			return IngestResult{}, err
		}
		if fresh {
			existingChunks := chunksFromRefs(existingDoc)
			if len(existingChunks) == 0 && len(chunks) > 0 {
				existingChunks = chunks
			}
			return IngestResult{
				Document:   existingDoc,
				Chunks:     existingChunks,
				ChunkCount: len(existingDoc.ChunkRefs),
				Unchanged:  true,
			}, nil
		}
		if req.UpdatedAt.IsZero() {
			doc.UpdatedAt = existingDoc.UpdatedAt
		}
	}
	raw, err := encodeKnowledgeDocument(doc)
	if err != nil {
		return IngestResult{}, err
	}

	texts := chunkTexts(doc)
	var vectors [][]float64
	embedded := false
	embeddingFallback := false
	if embeddingProviderEnabled(kb.cfg.Embedding.Provider) {
		if len(texts) > 0 {
			vectors, err = kb.embedTexts(ctx, texts)
			if err != nil {
				if ctx.Err() != nil {
					return IngestResult{}, ctx.Err()
				}
				if kb.cfg.Embedding.OnError != EmbeddingOnErrorFallback {
					return IngestResult{}, fmt.Errorf("ai: ingest document %q embeddings: %w", doc.ID, err)
				}
				embeddingFallback = true
				vectors = nil
			} else {
				embedded = true
			}
		}
	}

	info := embeddingProviderInfo(kb.cfg.Embedding.Provider)
	dimension := info.Dimension
	if dimension == 0 && len(vectors) > 0 {
		dimension = len(vectors[0])
	}
	meta := IndexMeta{
		SchemaVersion:     IndexSchemaVersion,
		EmbeddingProvider: info.Provider,
		EmbeddingModel:    info.Model,
		Dimension:         dimension,
		ChunkerVersion:    ChunkerVersion,
		UpdatedAt:         kb.clock().UTC(),
	}
	indexed := make([]IndexedChunk, 0, len(doc.ChunkRefs))
	for i, ref := range doc.ChunkRefs {
		var vector []float64
		if i < len(vectors) {
			vector = append([]float64(nil), vectors[i]...)
		}
		indexed = append(indexed, IndexedChunk{
			ID:      ref.ID,
			Index:   ref.Index,
			Hash:    ref.Hash,
			Start:   ref.Start,
			End:     ref.End,
			Heading: ref.Heading,
			Vector:  vector,
		})
	}
	indexDoc := IndexDocument{
		SchemaVersion: IndexSchemaVersion,
		DocumentID:    doc.ID,
		ContentHash:   doc.ContentHash,
		Metadata:      cloneStringMap(doc.Metadata),
		Chunks:        indexed,
		UpdatedAt:     doc.UpdatedAt,
	}

	kb.mu.Lock()
	defer kb.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return IngestResult{}, err
	}
	oldRaw, oldErr := kb.store.Get(ctx, kb.namespace, "doc:"+doc.ID)
	oldExists := oldErr == nil
	if oldErr != nil && !errors.Is(oldErr, state.ErrNotFound) {
		return IngestResult{}, fmt.Errorf("ai: read existing knowledgebase document %q: %w", doc.ID, oldErr)
	}
	if err := ctx.Err(); err != nil {
		return IngestResult{}, err
	}
	if err := kb.store.Put(ctx, kb.namespace, "doc:"+doc.ID, raw); err != nil {
		return IngestResult{}, fmt.Errorf("ai: persist knowledgebase document %q: %w", doc.ID, err)
	}
	if kb.index != nil {
		if err := ctx.Err(); err != nil {
			if rollbackErr := kb.restoreDocument(ctx, doc.ID, oldRaw, oldExists); rollbackErr != nil {
				return IngestResult{}, errors.Join(err, fmt.Errorf("ai: rollback knowledgebase document %q: %w", doc.ID, rollbackErr))
			}
			return IngestResult{}, err
		}
		if err := kb.index.PutDocument(ctx, meta, indexDoc); err != nil {
			// 关闭嵌入（回滚到关键词模式）时，旧索引可能属于先前的嵌入
			// provider/model；文档存储仍是权威数据，允许跳过不兼容的索引
			// 更新，之后重新启用嵌入时用 Reindex 重建即可。
			if !embeddingProviderEnabled(kb.cfg.Embedding.Provider) &&
				(errors.Is(err, ErrIndexIncompatible) || errors.Is(err, ErrIndexCorrupt) || errors.Is(err, ErrIndexUnavailable)) {
				kb.revision++
				kb.metrics.ingestions.Add(1)
				return IngestResult{
					Document:   doc,
					Chunks:     chunks,
					Created:    !oldExists,
					Updated:    oldExists,
					ChunkCount: len(doc.ChunkRefs),
				}, nil
			}
			if rollbackErr := kb.restoreDocument(ctx, doc.ID, oldRaw, oldExists); rollbackErr != nil {
				return IngestResult{}, errors.Join(
					fmt.Errorf("ai: persist knowledgebase index document %q: %w", doc.ID, err),
					fmt.Errorf("ai: rollback knowledgebase document %q: %w", doc.ID, rollbackErr),
				)
			}
			return IngestResult{}, fmt.Errorf("ai: persist knowledgebase index document %q: %w", doc.ID, err)
		}
	}
	kb.revision++
	kb.metrics.ingestions.Add(1)
	return IngestResult{
		Document:          doc,
		Chunks:            chunks,
		Created:           !oldExists,
		Updated:           oldExists,
		ChunkCount:        len(doc.ChunkRefs),
		Embedded:          embedded && len(doc.ChunkRefs) > 0,
		EmbeddingFallback: embeddingFallback,
	}, nil
}

// encodeKnowledgeDocument 校验基础文档与含分块引用的存储记录大小上限。
func encodeKnowledgeDocument(doc Document) ([]byte, error) {
	doc.SchemaVersion = DocumentSchemaVersion
	base := doc
	base.ChunkRefs = nil
	baseRaw, err := jsonx.Marshal(base)
	if err != nil {
		return nil, fmt.Errorf("ai: encode knowledgebase document: %w", err)
	}
	if len(baseRaw) > maxDocumentBytes {
		return nil, ErrDocumentTooLarge
	}
	raw, err := jsonx.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("ai: encode knowledgebase document: %w", err)
	}
	if len(raw) > maxStoredDocumentBytes {
		return nil, ErrDocumentTooLarge
	}
	return raw, nil
}

func (kb *KnowledgeBase) prepareIngestDocument(req IngestRequest, format IngestFormat, metadata map[string]string) (Document, []Chunk, error) {
	doc := Document{SchemaVersion: DocumentSchemaVersion, Format: string(format)}
	title := strings.TrimSpace(req.Title)
	id := strings.TrimSpace(req.ID)
	updatedAt := req.UpdatedAt
	var text string
	switch format {
	case FormatJSON:
		input, err := decodeJSONDocument(req.Content)
		if err != nil {
			return Document{}, nil, err
		}
		rawText := input.Text
		if strings.TrimSpace(rawText) == "" {
			rawText = input.Content
		}
		text = normalizeDocumentText(rawText)
		if title == "" {
			title = strings.TrimSpace(input.Title)
		}
		if title == "" {
			title = strings.TrimSpace(input.Heading)
		}
		if title == "" {
			title = strings.TrimSpace(input.Source)
		}
		if id == "" {
			id = strings.TrimSpace(importString(input.ID))
		}
		if updatedAt.IsZero() {
			updatedAt = importTime(input.UpdatedAt)
		}
		if req.Scope == nil {
			if rawScope := bytes.TrimSpace(input.Scope); len(rawScope) > 0 && string(rawScope) != "null" {
				parsedScope, parseErr := ParseDocumentScopeJSON(rawScope)
				if parseErr != nil {
					return Document{}, nil, parseErr
				}
				req.Scope = &parsedScope
			}
		}
		merged := cloneStringMap(input.Metadata)
		if merged == nil {
			merged = make(map[string]string)
		}
		if source := strings.TrimSpace(input.Source); source != "" {
			merged["source"] = source
		}
		if heading := strings.TrimSpace(input.Heading); heading != "" {
			merged["heading"] = heading
		}
		for key, value := range metadata {
			if strings.TrimSpace(key) == "" {
				continue
			}
			merged[key] = value
		}
		metadata = merged
	default:
		text = normalizeDocumentText(string(req.Content))
	}
	if title == "" && text == "" {
		return Document{}, nil, fmt.Errorf("%w: knowledgebase document needs a title or text", ErrInvalidDocument)
	}
	if id == "" {
		id = deriveDocumentID(title, text)
	}
	if !validDocumentID(id) {
		return Document{}, nil, fmt.Errorf("%w: ai: invalid knowledgebase document id %q", ErrInvalidDocument, id)
	}
	doc.ID = id
	doc.Title = title
	doc.Text = text
	doc.Metadata = cloneStringMap(metadata)
	doc.Format = string(format)
	scope := DocumentScope{Visibility: kb.scopeDefaultVisibility()}
	if req.Scope != nil {
		normalizedScope, scopeErr := NormalizeDocumentScope(*req.Scope, kb.scopeDefaultVisibility())
		if scopeErr != nil {
			return Document{}, nil, scopeErr
		}
		scope = normalizedScope
	}
	doc.Scope = &scope
	doc.SchemaVersion = DocumentSchemaVersion
	doc.ContentHash = deriveDocumentContentHash(doc.Title, format, doc.Text, doc.Metadata)
	if updatedAt.IsZero() {
		doc.UpdatedAt = kb.clock().UTC()
	} else {
		doc.UpdatedAt = updatedAt.UTC()
	}
	refs, err := chunkDocument(doc.ID, format, doc.Text, kb.cfg.Chunk)
	if err != nil {
		return Document{}, nil, err
	}
	doc.ChunkRefs = refs
	return doc, chunksFromRefs(doc), nil
}

func (kb *KnowledgeBase) findUnchangedDocument(ctx context.Context, doc Document) (Document, bool, error) {
	kb.mu.RLock()
	defer kb.mu.RUnlock()
	raw, err := kb.store.Get(ctx, kb.namespace, "doc:"+doc.ID)
	if err != nil {
		if errors.Is(err, state.ErrNotFound) {
			return Document{}, false, nil
		}
		return Document{}, false, fmt.Errorf("ai: read knowledgebase document %q: %w", doc.ID, err)
	}
	existing, decErr := decodeKnowledgeDocument(raw)
	if decErr != nil {
		// 未来版本/损坏文档必须显式失败并保留原始字节，不能视为“无变化”
		// 后继续覆盖。
		return Document{}, false, fmt.Errorf("ai: existing knowledgebase document %q: %w", doc.ID, decErr)
	}
	if existing.ID == "" {
		existing.ID = doc.ID
	}
	if validateStoredDocument(existing) != nil {
		return Document{}, false, nil
	}
	if existing.ContentHash == "" {
		return Document{}, false, nil
	}
	if existing.ContentHash != doc.ContentHash || existing.Title != doc.Title || existing.Format != doc.Format {
		return Document{}, false, nil
	}
	return existing, true, nil
}

func sameDocumentScope(a, b DocumentScope) bool {
	return a.Visibility == b.Visibility &&
		slices.Equal(a.Namespaces, b.Namespaces) &&
		slices.Equal(a.Chats, b.Chats) &&
		slices.Equal(a.Users, b.Users) &&
		slices.Equal(a.Roles, b.Roles)
}

// updateDocumentScopeOnly 在内容不变时只持久化新 scope/schema 版本，保留既有
// 分块与向量索引（不重新嵌入、不隐式删除旧索引条目）。
func (kb *KnowledgeBase) updateDocumentScopeOnly(ctx context.Context, existing, desired Document) (IngestResult, error) {
	updated := existing
	updated.Scope = cloneDocumentScope(desired.Scope)
	updated.SchemaVersion = DocumentSchemaVersion
	raw, err := encodeKnowledgeDocument(updated)
	if err != nil {
		return IngestResult{}, err
	}
	kb.mu.Lock()
	defer kb.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return IngestResult{}, err
	}
	if err := kb.store.Put(ctx, kb.namespace, "doc:"+updated.ID, raw); err != nil {
		return IngestResult{}, fmt.Errorf("ai: persist knowledgebase document %q: %w", updated.ID, err)
	}
	kb.revision++
	kb.metrics.ingestions.Add(1)
	return IngestResult{
		Document:   updated,
		Chunks:     chunksFromRefs(updated),
		Created:    false,
		Updated:    true,
		ChunkCount: len(updated.ChunkRefs),
	}, nil
}

// indexFreshForDocument 报告既有文档的索引记录是否与内容一致且包含向量。
// 关闭嵌入时不要求向量索引；启用嵌入时缺少向量（fallback/未建索引/过期）
// 返回 false，由调用方重新嵌入刷新单篇索引。
func (kb *KnowledgeBase) indexFreshForDocument(ctx context.Context, doc Document) (bool, error) {
	if kb.index == nil || !embeddingProviderEnabled(kb.cfg.Embedding.Provider) {
		return true, nil
	}
	indexed, ok, err := kb.index.GetDocument(ctx, doc.ID)
	if err != nil {
		if errors.Is(err, ErrIndexNotBuilt) || errors.Is(err, ErrIndexIncompatible) ||
			errors.Is(err, ErrIndexCorrupt) || errors.Is(err, ErrIndexUnavailable) {
			return false, nil
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, err
	}
	if !ok || indexed.ContentHash != documentContentHash(doc) || len(indexed.Chunks) != len(doc.ChunkRefs) {
		return false, nil
	}
	for _, chunk := range indexed.Chunks {
		if len(chunk.Vector) == 0 {
			return false, nil
		}
	}
	return true, nil
}

func chunkTexts(doc Document) []string {
	if len(doc.ChunkRefs) == 0 {
		return nil
	}
	out := make([]string, 0, len(doc.ChunkRefs))
	for _, ref := range doc.ChunkRefs {
		if ref.Start >= 0 && ref.End <= len(doc.Text) && ref.Start <= ref.End {
			out = append(out, doc.Text[ref.Start:ref.End])
		} else {
			out = append(out, "")
		}
	}
	return out
}

func (kb *KnowledgeBase) restoreDocument(ctx context.Context, id string, oldRaw []byte, oldExists bool) error {
	restoreCtx := context.WithoutCancel(ctx)
	if oldExists {
		return kb.store.Put(restoreCtx, kb.namespace, "doc:"+id, oldRaw)
	}
	return kb.store.Delete(restoreCtx, kb.namespace, "doc:"+id)
}

// Get 读取一篇文档。
func (kb *KnowledgeBase) Get(ctx context.Context, id string) (Document, error) {
	if kb == nil || kb.store == nil {
		return Document{}, ErrKnowledgeBaseUnavailable
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return Document{}, fmt.Errorf("%w: empty id", ErrDocumentNotFound)
	}
	kb.mu.RLock()
	defer kb.mu.RUnlock()
	return kb.getUnlocked(ctx, id)
}

func (kb *KnowledgeBase) getUnlocked(ctx context.Context, id string) (Document, error) {
	raw, err := kb.store.Get(ctx, kb.namespace, "doc:"+id)
	if err != nil {
		if errors.Is(err, state.ErrNotFound) {
			return Document{}, fmt.Errorf("%w: %s", ErrDocumentNotFound, id)
		}
		return Document{}, fmt.Errorf("ai: read knowledgebase document %q: %w", id, err)
	}
	doc, err := decodeKnowledgeDocument(raw)
	if err != nil {
		return Document{}, fmt.Errorf("ai: decode knowledgebase document %q: %w", id, err)
	}
	if err := validateStoredDocument(doc); err != nil {
		return Document{}, fmt.Errorf("ai: validate knowledgebase document %q: %w", id, err)
	}
	return doc, nil
}

// Delete 删除一篇文档及其索引记录；不存在时视为成功（幂等）。
func (kb *KnowledgeBase) Delete(ctx context.Context, id string) error {
	if kb == nil || kb.store == nil {
		return ErrKnowledgeBaseUnavailable
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: empty id", ErrDocumentNotFound)
	}
	kb.mu.Lock()
	defer kb.mu.Unlock()
	oldRaw, oldErr := kb.store.Get(ctx, kb.namespace, "doc:"+id)
	oldExists := oldErr == nil
	if oldErr != nil && !errors.Is(oldErr, state.ErrNotFound) {
		return fmt.Errorf("ai: read knowledgebase document %q: %w", id, oldErr)
	}
	if err := kb.store.Delete(ctx, kb.namespace, "doc:"+id); err != nil {
		return fmt.Errorf("ai: delete knowledgebase document %q: %w", id, err)
	}
	if kb.index != nil {
		if err := kb.index.DeleteDocument(ctx, id); err != nil {
			ignorable := errors.Is(err, ErrIndexNotBuilt) || errors.Is(err, ErrIndexIncompatible) || errors.Is(err, ErrIndexCorrupt)
			if !ignorable {
				if rollbackErr := kb.restoreDocument(ctx, id, oldRaw, oldExists); rollbackErr != nil {
					return errors.Join(
						fmt.Errorf("ai: delete knowledgebase index document %q: %w", id, err),
						fmt.Errorf("ai: rollback knowledgebase document %q: %w", id, rollbackErr),
					)
				}
				return fmt.Errorf("ai: delete knowledgebase index document %q: %w", id, err)
			}
		}
	}
	kb.revision++
	kb.metrics.deletes.Add(1)
	return nil
}

// Count 返回文档数量。
func (kb *KnowledgeBase) Count(ctx context.Context) (int, error) {
	if kb == nil || kb.store == nil {
		return 0, ErrKnowledgeBaseUnavailable
	}
	kb.mu.RLock()
	defer kb.mu.RUnlock()
	docs, err := kb.listUnlocked(ctx)
	if err != nil {
		return 0, err
	}
	return len(docs), nil
}

// Chunks 返回文档的确定性分块（含文本与元数据）；旧文档无分块引用时按当前
// 分块配置重算返回，不修改存储。
func (kb *KnowledgeBase) Chunks(ctx context.Context, id string) ([]Chunk, error) {
	if kb == nil || kb.store == nil {
		return nil, ErrKnowledgeBaseUnavailable
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("%w: empty id", ErrDocumentNotFound)
	}
	kb.mu.RLock()
	defer kb.mu.RUnlock()
	doc, err := kb.getUnlocked(ctx, id)
	if err != nil {
		return nil, err
	}
	if doc.ID == "" {
		doc.ID = id
	}
	if len(doc.ChunkRefs) == 0 && doc.Text != "" {
		refs, err := chunkDocumentForDoc(doc, kb.cfg.Chunk)
		if err != nil {
			return nil, err
		}
		doc.ChunkRefs = refs
	}
	return chunksFromRefs(doc), nil
}

// List 返回有界文档摘要列表；limit <= 0 使用默认 20，超过 100 截断到 100。
func (kb *KnowledgeBase) List(ctx context.Context, opts ListOptions) (ListResult, error) {
	if kb == nil || kb.store == nil {
		return ListResult{}, ErrKnowledgeBaseUnavailable
	}
	if err := ctx.Err(); err != nil {
		return ListResult{}, err
	}
	if opts.Offset < 0 {
		return ListResult{}, fmt.Errorf("%w: offset must be >= 0", ErrInvalidDocument)
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = defaultListLimit
	}
	if limit > maxListLimit {
		limit = maxListLimit
	}
	filters := normalizeFilters(opts.Filters)
	kb.mu.RLock()
	docs, err := kb.listUnlocked(ctx)
	kb.mu.RUnlock()
	if err != nil {
		return ListResult{}, err
	}
	filtered := make([]Document, 0, len(docs))
	for _, doc := range docs {
		if opts.Scope != nil {
			visible, err := kb.documentVisible(doc, opts.Scope)
			if err != nil || !visible {
				continue
			}
		}
		if matchesFilters(doc, filters) {
			filtered = append(filtered, doc)
		}
	}
	sort.Slice(filtered, func(i, j int) bool { return filtered[i].ID < filtered[j].ID })
	result := ListResult{Total: len(filtered), Offset: opts.Offset, Limit: limit}
	if opts.Offset >= len(filtered) {
		return result, nil
	}
	end := min(opts.Offset+limit, len(filtered))
	for _, doc := range filtered[opts.Offset:end] {
		chunkCount := len(doc.ChunkRefs)
		if chunkCount == 0 && doc.Text != "" {
			if refs, err := chunkDocumentForDoc(doc, kb.cfg.Chunk); err == nil {
				chunkCount = len(refs)
			}
		}
		effectiveScope := kb.EffectiveScope(doc)
		result.Documents = append(result.Documents, DocumentSummary{
			ID:             doc.ID,
			Title:          doc.Title,
			Format:         string(documentFormat(doc)),
			Chunks:         chunkCount,
			UpdatedAt:      doc.UpdatedAt,
			Metadata:       cloneStringMap(doc.Metadata),
			SchemaVersion:  doc.SchemaVersion,
			Scope:          cloneDocumentScope(doc.Scope),
			EffectiveScope: effectiveScope,
		})
	}
	return result, nil
}

// Query 检索文档。text 为空返回 [ErrEmptyQuery]；limit <=0 使用默认 5，
// 超过 50 时截断到 50。默认无嵌入配置时与旧版确定性 BM25 行为一致。
func (kb *KnowledgeBase) Query(ctx context.Context, text string, limit int) ([]Hit, error) {
	return kb.QueryWithOptions(ctx, QueryOptions{Text: text, Limit: limit})
}

// QueryWithOptions 按显式选项检索文档，支持模式/权重/元数据过滤。
func (kb *KnowledgeBase) QueryWithOptions(ctx context.Context, opts QueryOptions) ([]Hit, error) {
	if kb == nil || kb.store == nil {
		return nil, ErrKnowledgeBaseUnavailable
	}
	start := time.Now()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	text := strings.TrimSpace(opts.Text)
	if text == "" {
		return nil, ErrEmptyQuery
	}
	if utf8.RuneCountInString(text) > kb.cfg.Retrieval.MaxQueryRunes {
		return nil, fmt.Errorf("%w: %d runes exceeds %d", ErrQueryTooLarge, utf8.RuneCountInString(text), kb.cfg.Retrieval.MaxQueryRunes)
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = defaultQueryTop
	}
	if limit > maxQueryTop {
		limit = maxQueryTop
	}
	mode := opts.Mode
	if strings.TrimSpace(string(mode)) == "" {
		mode = kb.cfg.Retrieval.Mode
	}
	mode, err := normalizeRetrievalMode(mode)
	if err != nil {
		return nil, err
	}
	weights := kb.cfg.Retrieval.Weights
	if opts.Weights != nil {
		weights = *opts.Weights
		if weights.Lexical == 0 && weights.Vector == 0 {
			return nil, fmt.Errorf("%w: lexical and vector weights cannot both be zero", ErrInvalidRetrievalConfig)
		}
	}
	weights, err = normalizeRetrievalWeights(weights)
	if err != nil {
		return nil, err
	}
	if mode == RetrievalAuto {
		if embeddingProviderEnabled(kb.cfg.Embedding.Provider) {
			mode = RetrievalHybrid
		} else {
			mode = RetrievalKeyword
		}
	}
	filters := normalizeFilters(opts.Filters)
	if opts.Scope != nil {
		kb.metrics.scopedQueries.Add(1)
	}
	docs, denied, err := kb.snapshotDocs(ctx, filters, opts.Scope)
	if err != nil {
		return nil, err
	}
	if denied > 0 {
		kb.metrics.scopeDenied.Add(uint64(denied))
	}
	if len(docs) == 0 {
		kb.recordQuery(false, "", start)
		return nil, nil
	}
	if mode == RetrievalKeyword || weights.Vector == 0 {
		if len(uniqueTokens(tokenize(text))) == 0 {
			kb.recordQuery(false, "", start)
			return nil, nil
		}
		hits, err := keywordHitsContext(ctx, docs, text, limit, false)
		if err != nil {
			return nil, err
		}
		kb.metrics.lastRetrievalMode.Store("keyword")
		kb.recordQuery(false, "", start)
		return kb.decorateHits(hits), nil
	}
	hits, fallbackReason, err := kb.hybridHits(ctx, docs, text, limit, weights)
	if err != nil {
		return nil, err
	}
	if fallbackReason != "" {
		fallbackHits, err := keywordHitsContext(ctx, docs, text, limit, true)
		if err != nil {
			return nil, err
		}
		kb.metrics.lastRetrievalMode.Store("keyword-fallback")
		kb.recordQuery(true, fallbackReason, start)
		return kb.decorateHits(fallbackHits), nil
	}
	kb.metrics.lastRetrievalMode.Store("hybrid")
	kb.recordQuery(true, "", start)
	return kb.decorateHits(hits), nil
}

func (kb *KnowledgeBase) recordQuery(hybrid bool, fallbackReason string, start time.Time) {
	kb.metrics.queries.Add(1)
	if hybrid {
		kb.metrics.hybridQueries.Add(1)
	}
	if fallbackReason != "" {
		kb.metrics.fallbacks.Add(1)
		kb.metrics.lastFallback.Store(fallbackReason)
	}
	latency := max(time.Since(start), 0)
	nanos := latency.Nanoseconds()
	kb.metrics.lastQueryNanos.Store(nanos)
	kb.metrics.totalQueryNanos.Add(nanos)
}

func (kb *KnowledgeBase) snapshotDocs(ctx context.Context, filters map[string]string, scope *ScopeContext) ([]Document, int, error) {
	kb.mu.RLock()
	docs, err := kb.listUnlocked(ctx)
	kb.mu.RUnlock()
	if err != nil {
		return nil, 0, err
	}
	filtered := make([]Document, 0, len(docs))
	denied := 0
	for _, doc := range docs {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		visible, scopeErr := kb.documentVisible(doc, scope)
		if scopeErr != nil {
			// 损坏/不兼容的 scope 元数据隔离为不可见，不阻断其他文档查询。
			denied++
			continue
		}
		if !visible {
			denied++
			continue
		}
		if matchesFilters(doc, filters) {
			filtered = append(filtered, doc)
		}
	}
	return filtered, denied, nil
}

// decorateHits 为命中结果附加可追溯 citation（命名空间/来源/有效 scope/分数）。
func (kb *KnowledgeBase) decorateHits(hits []Hit) []Hit {
	for i := range hits {
		scope := kb.EffectiveScope(hits[i].Document)
		source := ""
		if hits[i].Document.Metadata != nil {
			source = hits[i].Document.Metadata["source"]
		}
		hits[i].Citation = Citation{
			DocumentID:    hits[i].Document.ID,
			Source:        source,
			Namespace:     kb.namespace,
			Scope:         scope,
			Score:         hits[i].Score,
			RetrievalMode: hits[i].RetrievalMode,
			Fallback:      hits[i].Fallback,
		}
	}
	return hits
}

func normalizeFilters(filters map[string]string) map[string]string {
	if len(filters) == 0 {
		return nil
	}
	out := make(map[string]string, len(filters))
	for key, value := range filters {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		out[key] = value
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func matchesFilters(doc Document, filters map[string]string) bool {
	if len(filters) == 0 {
		return true
	}
	for key, want := range filters {
		if doc.Metadata == nil {
			return false
		}
		got, ok := doc.Metadata[key]
		if !ok || got != want {
			return false
		}
	}
	return true
}

// lexicalScores 计算与旧版 Query 完全一致的 BM25 近似分数（含标题/正文
// 包含加分）；返回与 docs 对齐的分数，0 表示无匹配。
func lexicalScores(docs []Document, text string) []float64 {
	scores, _ := lexicalScoresContext(context.Background(), docs, text)
	return scores
}

type lexicalOccurrence struct {
	token int
	count int
}

// lexicalScoresContext 与 lexicalScores 结果一致，并在文档扫描与打分循环中
// 检查 ctx 取消；只为查询词计算文档长度与出现次数，不构建全文 token/tf 结构。
func lexicalScoresContext(ctx context.Context, docs []Document, text string) ([]float64, error) {
	scores := make([]float64, len(docs))
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(docs) == 0 {
		return scores, nil
	}
	queryTokens := uniqueTokens(tokenize(text))
	if len(queryTokens) == 0 {
		return scores, nil
	}
	queryIndex := make(map[string]int, len(queryTokens))
	for i, token := range queryTokens {
		queryIndex[token] = i
	}
	lengths := make([]int, len(docs))
	docFreq := make([]int, len(queryTokens))
	bonuses := make([]uint8, len(docs))
	counts := make([]int, len(queryTokens))
	occurrences := make([]lexicalOccurrence, 0, len(docs))
	offsets := make([]int, len(docs)+1)
	lowerQuery := strings.ToLower(text)
	length := 0
	weight := 1
	scanToken := func(token string) {
		length += weight
		if idx, ok := queryIndex[token]; ok {
			counts[idx] += weight
		}
	}
	totalLength := 0
	for i, doc := range docs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		lowerTitle := strings.ToLower(doc.Title)
		lowerText := strings.ToLower(doc.Text)
		var bonus uint8
		if lowerTitle != "" && strings.Contains(lowerTitle, lowerQuery) {
			bonus |= 1
		}
		if strings.Contains(lowerText, lowerQuery) {
			bonus |= 2
		}
		bonuses[i] = bonus
		length = 0
		weight = 2
		scanLowerTokens(lowerTitle, scanToken)
		weight = 1
		scanLowerTokens(lowerText, scanToken)
		lengths[i] = length
		totalLength += length
		offsets[i] = len(occurrences)
		for idx := range queryTokens {
			if count := counts[idx]; count > 0 {
				occurrences = append(occurrences, lexicalOccurrence{token: idx, count: count})
				docFreq[idx]++
				counts[idx] = 0
			}
		}
	}
	offsets[len(docs)] = len(occurrences)
	avgLength := float64(totalLength) / float64(len(docs))
	if avgLength <= 0 {
		avgLength = 1
	}
	const (
		k1 = 1.2
		b  = 0.75
	)
	n := float64(len(docs))
	for i := range docs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		length := float64(lengths[i])
		var score float64
		for _, occ := range occurrences[offsets[i]:offsets[i+1]] {
			freq := occ.count
			docFrequency := float64(docFreq[occ.token])
			idf := math.Log(1 + (n-docFrequency+0.5)/(docFrequency+0.5))
			score += idf * (float64(freq) * (k1 + 1)) / (float64(freq) + k1*(1-b+b*length/avgLength))
		}
		if bonuses[i]&1 != 0 {
			score += 1.5
		}
		if bonuses[i]&2 != 0 {
			score += 0.25
		}
		scores[i] = score
	}
	return scores, nil
}

func keywordHits(docs []Document, text string, limit int, fallback bool) []Hit {
	hits, _ := keywordHitsContext(context.Background(), docs, text, limit, fallback)
	return hits
}

func keywordHitsContext(ctx context.Context, docs []Document, text string, limit int, fallback bool) ([]Hit, error) {
	scores, err := lexicalScoresContext(ctx, docs, text)
	if err != nil {
		return nil, err
	}
	hits := make([]Hit, 0, len(docs))
	for i, doc := range docs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		score := scores[i]
		if score <= 0 {
			continue
		}
		hits = append(hits, Hit{
			Document:      doc,
			Score:         score,
			LexicalScore:  score,
			RetrievalMode: "keyword",
			Fallback:      fallback,
		})
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].Document.ID < hits[j].Document.ID
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

func classifyEmbeddingFallback(err error) string {
	switch {
	case errors.Is(err, ErrEmbeddingDisabled):
		return "embedding_disabled"
	case errors.Is(err, ErrEmbeddingDimension):
		return "embedding_dimension"
	case errors.Is(err, ErrEmbeddingModel):
		return "embedding_model"
	case errors.Is(err, ErrEmbeddingInvalid):
		return "embedding_invalid"
	case errors.Is(err, ErrEmbeddingTooLarge):
		return "embedding_too_large"
	case errors.Is(err, ErrEmbeddingUnavailable):
		return "embedding_unavailable"
	default:
		return "embedding_error"
	}
}

func classifyIndexFallback(err error) string {
	switch {
	case errors.Is(err, ErrIndexNotBuilt):
		return "index_missing"
	case errors.Is(err, ErrIndexIncompatible):
		return "index_incompatible"
	case errors.Is(err, ErrIndexCorrupt):
		return "index_corrupt"
	case errors.Is(err, ErrIndexUnavailable):
		return "index_unavailable"
	default:
		return "index_error"
	}
}

// indexMetadataMismatch 比较索引元数据与当前知识库配置的全部兼容字段
// （schema/provider/model/dimension/chunker version），返回确定性回退原因；
// 兼容时返回空字符串。
func indexMetadataMismatch(schemaVersion, chunkerVersion int, provider, model string, dimension int, info EmbeddingModelInfo) string {
	if schemaVersion != IndexSchemaVersion {
		return "index_incompatible"
	}
	if provider != info.Provider {
		return "embedding_provider"
	}
	if model != info.Model {
		return "embedding_model"
	}
	if dimension > 0 && info.Dimension > 0 && dimension != info.Dimension {
		return "embedding_dimension"
	}
	if chunkerVersion != ChunkerVersion {
		return "index_incompatible"
	}
	return ""
}

func (kb *KnowledgeBase) hybridHits(ctx context.Context, docs []Document, text string, limit int, weights RetrievalWeights) ([]Hit, string, error) {
	provider := kb.cfg.Embedding.Provider
	if !embeddingProviderEnabled(provider) {
		return nil, "embedding_disabled", nil
	}
	if kb.index == nil {
		return nil, "index_unavailable", nil
	}
	meta, err := kb.index.Meta(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, classifyIndexFallback(err), nil
	}
	info := embeddingProviderInfo(provider)
	if reason := indexMetadataMismatch(meta.SchemaVersion, meta.ChunkerVersion, meta.EmbeddingProvider, meta.EmbeddingModel, meta.Dimension, info); reason != "" {
		return nil, reason, nil
	}
	if meta.Dimension == 0 {
		return nil, "index_no_vectors", nil
	}
	vectors, err := kb.embedTexts(ctx, []string{text})
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, classifyEmbeddingFallback(err), nil
	}
	if len(vectors) != 1 {
		return nil, "embedding_error", nil
	}
	queryVector := vectors[0]
	if len(queryVector) != meta.Dimension {
		return nil, "embedding_dimension", nil
	}
	matches, err := kb.index.Query(ctx, queryVector, 0)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, classifyIndexFallback(err), nil
	}
	if len(matches) == 0 {
		return nil, "index_empty", nil
	}

	docIndex := make(map[string]int, len(docs))
	docHashes := make(map[string]string, len(docs))
	for i, doc := range docs {
		docIndex[doc.ID] = i
		docHashes[doc.ID] = documentContentHash(doc)
	}
	type docVectors struct {
		best   VectorMatch
		has    bool
		chunks []VectorMatch
	}
	agg := make(map[string]*docVectors, len(docs))
	accepted := 0
	for _, match := range matches {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		if !finiteScore(match.Score) {
			return nil, "index_corrupt", nil
		}
		if _, ok := docIndex[match.DocumentID]; !ok {
			continue
		}
		if match.DocumentHash != "" && match.DocumentHash != docHashes[match.DocumentID] {
			continue
		}
		entry := agg[match.DocumentID]
		if entry == nil {
			entry = &docVectors{}
			agg[match.DocumentID] = entry
		}
		if !entry.has || match.Score > entry.best.Score ||
			(match.Score == entry.best.Score && (match.ChunkIndex < entry.best.ChunkIndex ||
				(match.ChunkIndex == entry.best.ChunkIndex && match.ChunkID < entry.best.ChunkID))) {
			entry.best = match
			entry.has = true
		}
		if len(entry.chunks) < 3 {
			entry.chunks = append(entry.chunks, match)
		}
		accepted++
	}
	if accepted == 0 {
		return nil, "index_stale", nil
	}
	lexical, err := lexicalScoresContext(ctx, docs, text)
	if err != nil {
		return nil, "", err
	}
	var maxLexical float64
	for _, score := range lexical {
		if score > maxLexical {
			maxLexical = score
		}
	}
	hits := make([]Hit, 0, len(docs))
	for i, doc := range docs {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		entry := agg[doc.ID]
		hasVec := entry != nil && entry.has
		var vecRaw float64
		if hasVec {
			vecRaw = entry.best.Score
		}
		lexRaw := lexical[i]
		var lexNorm, vecNorm float64
		if maxLexical > 0 {
			lexNorm = lexRaw / maxLexical
		}
		if hasVec {
			vecNorm = (vecRaw + 1) / 2
			if vecNorm < 0 {
				vecNorm = 0
			} else if vecNorm > 1 {
				vecNorm = 1
			}
		}
		var combined float64
		if weights.Lexical == 0 {
			if !hasVec {
				continue
			}
			combined = vecNorm
		} else {
			if lexRaw <= 0 && !hasVec {
				continue
			}
			combined = (weights.Lexical*lexNorm + weights.Vector*vecNorm) / (weights.Lexical + weights.Vector)
		}
		if !finiteScore(combined) || combined <= 0 {
			continue
		}
		var chunks []HitChunk
		if entry != nil {
			for _, match := range entry.chunks {
				chunkText := ""
				if match.Start >= 0 && match.End <= len(doc.Text) && match.Start <= match.End {
					chunkText = doc.Text[match.Start:match.End]
				}
				chunks = append(chunks, HitChunk{
					ChunkID:  match.ChunkID,
					Index:    match.ChunkIndex,
					Text:     chunkText,
					Score:    match.Score,
					Metadata: hitChunkMetadata(doc, match),
				})
			}
		}
		hits = append(hits, Hit{
			Document:      doc,
			Score:         combined,
			LexicalScore:  lexRaw,
			VectorScore:   vecRaw,
			RetrievalMode: "hybrid",
			Chunks:        chunks,
		})
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].Document.ID < hits[j].Document.ID
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, "", nil
}

func hitChunkMetadata(doc Document, match VectorMatch) map[string]string {
	meta := cloneStringMap(doc.Metadata)
	if meta == nil {
		meta = make(map[string]string)
	}
	meta["document_id"] = doc.ID
	meta["chunk_id"] = match.ChunkID
	meta["chunk_index"] = strconv.Itoa(match.ChunkIndex)
	meta["format"] = string(documentFormat(doc))
	meta["content_hash"] = documentContentHash(doc)
	if match.Hash != "" {
		meta["chunk_hash"] = match.Hash
	}
	if match.Heading != "" {
		meta["heading"] = match.Heading
	}
	return meta
}

func (kb *KnowledgeBase) embedTexts(ctx context.Context, texts []string) ([][]float64, error) {
	provider := kb.cfg.Embedding.Provider
	if !embeddingProviderEnabled(provider) {
		return nil, ErrEmbeddingDisabled
	}
	if len(texts) == 0 {
		return nil, nil
	}
	info := embeddingProviderInfo(provider)
	batchSize := kb.cfg.Embedding.BatchSize
	if batchSize <= 0 {
		batchSize = defaultEmbeddingBatchSize
	}
	if batchSize > maxEmbeddingBatch {
		batchSize = maxEmbeddingBatch
	}
	vectors := make([][]float64, 0, len(texts))
	for start := 0; start < len(texts); start += batchSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := min(start+batchSize, len(texts))
		callCtx := ctx
		var cancel context.CancelFunc
		if kb.cfg.Embedding.Timeout > 0 {
			callCtx, cancel = context.WithTimeout(ctx, kb.cfg.Embedding.Timeout)
		}
		results, err := provider.Embed(callCtx, texts[start:end])
		timedOut := callCtx.Err() == context.DeadlineExceeded
		if cancel != nil {
			cancel()
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if timedOut {
				return nil, fmt.Errorf("%w: timeout: %w", ErrEmbeddingUnavailable, context.DeadlineExceeded)
			}
			return nil, err
		}
		batchVectors, err := validateEmbeddingResults(info, texts[start:end], results, info.Dimension, info.Model)
		if err != nil {
			return nil, err
		}
		vectors = append(vectors, batchVectors...)
	}
	return vectors, nil
}

// Reindex 从当前文档全量重建向量索引（迁移/修复入口）。重建在 staging
// generation 完成并原子切换；失败/取消保留旧索引；并发写入冲突会重试，
// 仍冲突返回 ErrIndexConflict。
func (kb *KnowledgeBase) Reindex(ctx context.Context) (KnowledgeStats, error) {
	if kb == nil || kb.store == nil {
		return KnowledgeStats{}, ErrKnowledgeBaseUnavailable
	}
	if kb.index == nil {
		return KnowledgeStats{}, ErrIndexUnavailable
	}
	if err := ctx.Err(); err != nil {
		return KnowledgeStats{}, err
	}
	const maxAttempts = 8
	for range maxAttempts {
		if err := ctx.Err(); err != nil {
			return KnowledgeStats{}, err
		}
		kb.mu.RLock()
		docs, err := kb.listUnlocked(ctx)
		revision := kb.revision
		kb.mu.RUnlock()
		if err != nil {
			return KnowledgeStats{}, err
		}
		sort.Slice(docs, func(i, j int) bool { return docs[i].ID < docs[j].ID })

		type preparedDoc struct {
			doc  Document
			refs []ChunkRef
		}
		prepared := make([]preparedDoc, 0, len(docs))
		var allTexts []string
		for _, doc := range docs {
			if doc.ID == "" {
				continue
			}
			refs, err := chunkDocumentForDoc(doc, kb.cfg.Chunk)
			if err != nil {
				return KnowledgeStats{}, err
			}
			doc.Format = string(documentFormat(doc))
			doc.ContentHash = documentContentHash(doc)
			doc.ChunkRefs = refs
			prepared = append(prepared, preparedDoc{doc: doc, refs: refs})
			for _, ref := range refs {
				if ref.Start >= 0 && ref.End <= len(doc.Text) && ref.Start <= ref.End {
					allTexts = append(allTexts, doc.Text[ref.Start:ref.End])
				} else {
					allTexts = append(allTexts, "")
				}
			}
		}
		var vectors [][]float64
		if embeddingProviderEnabled(kb.cfg.Embedding.Provider) && len(allTexts) > 0 {
			vectors, err = kb.embedTexts(ctx, allTexts)
			if err != nil {
				if ctx.Err() != nil {
					return KnowledgeStats{}, ctx.Err()
				}
				if kb.cfg.Embedding.OnError != EmbeddingOnErrorFallback {
					return KnowledgeStats{}, fmt.Errorf("ai: reindex embeddings: %w", err)
				}
				vectors = nil
			}
		}
		info := embeddingProviderInfo(kb.cfg.Embedding.Provider)
		dimension := info.Dimension
		if dimension == 0 && len(vectors) > 0 {
			dimension = len(vectors[0])
		}
		meta := IndexMeta{
			SchemaVersion:     IndexSchemaVersion,
			EmbeddingProvider: info.Provider,
			EmbeddingModel:    info.Model,
			Dimension:         dimension,
			ChunkerVersion:    ChunkerVersion,
			UpdatedAt:         kb.clock().UTC(),
		}
		indexDocs := make([]IndexDocument, 0, len(prepared))
		vectorIndex := 0
		for _, item := range prepared {
			indexed := make([]IndexedChunk, 0, len(item.refs))
			for _, ref := range item.refs {
				var vector []float64
				if vectors != nil {
					if vectorIndex < len(vectors) {
						vector = append([]float64(nil), vectors[vectorIndex]...)
					}
					vectorIndex++
				}
				indexed = append(indexed, IndexedChunk{
					ID:      ref.ID,
					Index:   ref.Index,
					Hash:    ref.Hash,
					Start:   ref.Start,
					End:     ref.End,
					Heading: ref.Heading,
					Vector:  vector,
				})
			}
			indexDocs = append(indexDocs, IndexDocument{
				SchemaVersion: IndexSchemaVersion,
				DocumentID:    item.doc.ID,
				ContentHash:   item.doc.ContentHash,
				Metadata:      cloneStringMap(item.doc.Metadata),
				Chunks:        indexed,
				UpdatedAt:     item.doc.UpdatedAt,
			})
		}

		kb.mu.Lock()
		if kb.revision != revision {
			kb.mu.Unlock()
			continue
		}
		if err := kb.index.Rebuild(ctx, meta, indexDocs); err != nil {
			kb.mu.Unlock()
			return KnowledgeStats{}, err
		}
		kb.revision++
		kb.mu.Unlock()
		kb.metrics.reindexes.Add(1)
		return kb.Stats(ctx)
	}
	return KnowledgeStats{}, ErrIndexConflict
}

// Stats 返回文档/分块计数、索引状态、嵌入元数据与查询/回退/延迟统计。
func (kb *KnowledgeBase) Stats(ctx context.Context) (KnowledgeStats, error) {
	if kb == nil || kb.store == nil {
		return KnowledgeStats{}, ErrKnowledgeBaseUnavailable
	}
	if err := ctx.Err(); err != nil {
		return KnowledgeStats{}, err
	}
	kb.mu.RLock()
	docs, err := kb.listUnlocked(ctx)
	kb.mu.RUnlock()
	if err != nil {
		return KnowledgeStats{}, err
	}
	stats := KnowledgeStats{
		Documents:     len(docs),
		IndexVersion:  IndexSchemaVersion,
		RetrievalMode: string(kb.cfg.Retrieval.Mode),
	}
	docChunks := 0
	docHashes := make(map[string]string, len(docs))
	for _, doc := range docs {
		if err := ctx.Err(); err != nil {
			return KnowledgeStats{}, err
		}
		docHashes[doc.ID] = documentContentHash(doc)
		if len(doc.ChunkRefs) > 0 {
			docChunks += len(doc.ChunkRefs)
		} else if doc.Text != "" {
			if refs, err := chunkDocumentForDoc(doc, kb.cfg.Chunk); err == nil {
				docChunks += len(refs)
			}
		}
	}
	stats.Chunks = docChunks
	providerActive := embeddingProviderEnabled(kb.cfg.Embedding.Provider)
	info := embeddingProviderInfo(kb.cfg.Embedding.Provider)
	stats.EmbeddingProvider = info.Provider
	stats.EmbeddingModel = info.Model
	stats.EmbeddingDimension = info.Dimension
	indexState := IndexStateKeywordOnly
	if kb.index != nil {
		var (
			indexStats    VectorIndexStats
			indexedHashes map[string]string
			indexErr      error
		)
		if stateIndex, ok := kb.index.(*StateVectorIndex); ok {
			// 单次索引扫描同时完成计数与 stale 校验，避免第二次全量解码。
			indexStats, indexedHashes, indexErr = stateIndex.statsWithHashes(ctx, providerActive && len(docs) > 0)
		} else {
			indexStats, indexErr = kb.index.Stats(ctx)
		}
		if indexErr != nil {
			return KnowledgeStats{}, indexErr
		}
		if indexStats.SchemaVersion != 0 {
			stats.IndexVersion = indexStats.SchemaVersion
		}
		stats.IndexGeneration = indexStats.Generation
		stats.IndexBytes = indexStats.Bytes
		stats.IndexCorrupt = indexStats.Corrupt
		stats.IndexUpdatedAt = indexStats.UpdatedAt
		if providerActive && indexStats.Dimension > 0 {
			stats.EmbeddingDimension = indexStats.Dimension
		}
		if providerActive && indexStats.EmbeddingProvider != "" && indexStats.EmbeddingProvider != "none" {
			stats.EmbeddingProvider = indexStats.EmbeddingProvider
			stats.EmbeddingModel = indexStats.EmbeddingModel
		}
		switch indexStats.State {
		case IndexStateCorrupt:
			indexState = IndexStateCorrupt
		case IndexStateIncompatible:
			indexState = IndexStateIncompatible
		case IndexStateEmpty:
			if !providerActive {
				indexState = IndexStateKeywordOnly
			} else if len(docs) == 0 {
				indexState = IndexStateEmpty
			} else {
				indexState = IndexStateMissing
			}
		case IndexStateReady:
			switch {
			case !providerActive:
				indexState = IndexStateKeywordOnly
			case len(docs) == 0:
				indexState = IndexStateEmpty
			case indexMetadataMismatch(indexStats.SchemaVersion, indexStats.ChunkerVersion, indexStats.EmbeddingProvider, indexStats.EmbeddingModel, indexStats.Dimension, info) != "":
				indexState = IndexStateIncompatible
			default:
				if indexedHashes == nil {
					indexDocs, listErr := kb.index.ListDocuments(ctx)
					if listErr != nil && !errors.Is(listErr, ErrIndexCorrupt) {
						return KnowledgeStats{}, listErr
					}
					indexedHashes = make(map[string]string, len(indexDocs))
					for _, doc := range indexDocs {
						if err := ctx.Err(); err != nil {
							return KnowledgeStats{}, err
						}
						indexedHashes[doc.DocumentID] = doc.ContentHash
					}
				}
				stale := 0
				for _, doc := range docs {
					if err := ctx.Err(); err != nil {
						return KnowledgeStats{}, err
					}
					hash, ok := indexedHashes[doc.ID]
					if !ok || hash != docHashes[doc.ID] {
						stale++
					}
				}
				stats.StaleDocuments = stale
				if stale > 0 || indexStats.Corrupt > 0 || (indexStats.Chunks > 0 && indexStats.VectorChunks < indexStats.Chunks) {
					indexState = IndexStateDegraded
				} else {
					indexState = IndexStateReady
				}
			}
		}
	}
	stats.IndexState = indexState
	stats.Queries = kb.metrics.queries.Load()
	stats.HybridQueries = kb.metrics.hybridQueries.Load()
	stats.Fallbacks = kb.metrics.fallbacks.Load()
	stats.Ingestions = kb.metrics.ingestions.Load()
	stats.Deletes = kb.metrics.deletes.Load()
	stats.Reindexes = kb.metrics.reindexes.Load()
	stats.LastFallbackReason = loadAtomicString(&kb.metrics.lastFallback)
	stats.LastRetrievalMode = loadAtomicString(&kb.metrics.lastRetrievalMode)
	stats.LastQueryLatencyMS = float64(kb.metrics.lastQueryNanos.Load()) / float64(time.Millisecond)
	if queries := stats.Queries; queries > 0 {
		stats.AvgQueryLatencyMS = float64(kb.metrics.totalQueryNanos.Load()) / float64(time.Millisecond) / float64(queries)
	}
	stats.ScopedQueries = kb.metrics.scopedQueries.Load()
	stats.ScopeDenied = kb.metrics.scopeDenied.Load()
	return stats, nil
}

// ImportResult 是 v1 知识库导入的结果。
type ImportResult struct {
	Imported int      `json:"imported"`
	Skipped  int      `json:"skipped"`
	IDs      []string `json:"ids,omitempty"`
}

// ImportDocument 兼容 v1 knowledgebase.Chunk 的导出形状。
//
// v1 字段映射：source/heading -> Title 与 Metadata，content -> Text，
// hash -> Metadata["v1_hash"]，updated_at（unix 秒或 RFC3339）-> UpdatedAt。
// 数字 id 会转成字符串；v1 的向量字段被忽略（v2 只做关键词检索）。
type ImportDocument struct {
	ID        any               `json:"id,omitempty"`
	Source    string            `json:"source,omitempty"`
	Heading   string            `json:"heading,omitempty"`
	Title     string            `json:"title,omitempty"`
	Content   string            `json:"content,omitempty"`
	Text      string            `json:"text,omitempty"`
	Hash      string            `json:"hash,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
	Scope     *DocumentScope    `json:"scope,omitempty"`
	UpdatedAt any               `json:"updated_at,omitempty"`
}

// Import 导入 v1 形状的 JSON。
//
// 接受三种输入：v1 chunk 数组、{"documents":[...]}、{"chunks":[...]}；
// 单文档对象也可以直接导入。空正文条目计入 Skipped，不写入存储。
// 导入写入文档与分块引用（兼容旧语义，逐条 Upsert）；启用嵌入后请执行
// Reindex 构建向量索引。
func (kb *KnowledgeBase) Import(ctx context.Context, data []byte) (ImportResult, error) {
	if kb == nil || kb.store == nil {
		return ImportResult{}, ErrKnowledgeBaseUnavailable
	}
	docs, err := decodeImportDocuments(data)
	if err != nil {
		return ImportResult{}, err
	}
	var result ImportResult
	for _, src := range docs {
		text := src.Content
		if strings.TrimSpace(text) == "" {
			text = src.Text
		}
		title := src.Title
		if title == "" {
			title = src.Heading
		}
		if title == "" {
			title = src.Source
		}
		if strings.TrimSpace(text) == "" {
			result.Skipped++
			continue
		}
		metadata := cloneStringMap(src.Metadata)
		if metadata == nil {
			metadata = make(map[string]string)
		}
		if src.Source != "" {
			metadata["source"] = src.Source
		}
		if src.Heading != "" {
			metadata["heading"] = src.Heading
		}
		if src.Hash != "" {
			metadata["v1_hash"] = src.Hash
		}
		doc, err := kb.Upsert(ctx, Document{
			ID:        importString(src.ID),
			Title:     title,
			Text:      text,
			Metadata:  metadata,
			Scope:     src.Scope,
			UpdatedAt: importTime(src.UpdatedAt),
		})
		if err != nil {
			return result, err
		}
		result.Imported++
		result.IDs = append(result.IDs, doc.ID)
	}
	return result, nil
}

func (kb *KnowledgeBase) listUnlocked(ctx context.Context) ([]Document, error) {
	if kb == nil || kb.store == nil {
		return nil, ErrKnowledgeBaseUnavailable
	}
	items, err := kb.store.List(ctx, kb.namespace, "doc:", 0)
	if err != nil {
		return nil, fmt.Errorf("ai: list knowledgebase documents: %w", err)
	}
	docs := make([]Document, 0, len(items))
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var doc Document
		if err := jsonx.Unmarshal(item.Value, &doc); err != nil {
			continue
		}
		if doc.ID == "" {
			doc.ID = strings.TrimPrefix(item.Key, "doc:")
		}
		if err := validateStoredDocument(doc); err != nil {
			continue
		}
		docs = append(docs, doc)
	}
	return docs, nil
}

func (kb *KnowledgeBase) clock() time.Time {
	if kb.now == nil {
		return time.Now()
	}
	return kb.now()
}

func decodeImportDocuments(data []byte) ([]ImportDocument, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, errors.New("ai: import payload is empty")
	}
	if trimmed[0] == '[' {
		var docs []ImportDocument
		if err := jsonx.Unmarshal(trimmed, &docs); err != nil {
			return nil, fmt.Errorf("ai: decode import array: %w", err)
		}
		return docs, nil
	}
	var wrapper struct {
		Documents []ImportDocument `json:"documents"`
		Chunks    []ImportDocument `json:"chunks"`
	}
	if err := jsonx.Unmarshal(trimmed, &wrapper); err != nil {
		return nil, fmt.Errorf("ai: decode import payload: %w", err)
	}
	docs := append(wrapper.Documents, wrapper.Chunks...)
	if len(docs) > 0 {
		return docs, nil
	}
	var single ImportDocument
	if err := jsonx.Unmarshal(trimmed, &single); err != nil {
		return nil, fmt.Errorf("ai: decode import document: %w", err)
	}
	if single.Content == "" && single.Text == "" {
		return nil, errors.New("ai: import payload has no documents or chunks")
	}
	return []ImportDocument{single}, nil
}

func deriveDocumentID(title, text string) string {
	sum := sha256.Sum256([]byte(title + "\x00" + text))
	return hex.EncodeToString(sum[:12])
}

func validDocumentID(id string) bool {
	if id == "" || len(id) > maxDocumentID {
		return false
	}
	return !strings.ContainsAny(id, " \t\r\n")
}

func cloneStringMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]string, len(src))
	for key, value := range src {
		if strings.TrimSpace(key) == "" {
			continue
		}
		out[key] = value
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func importString(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(v)
	case float64:
		if v == math.Trunc(v) {
			return strconv.FormatInt(int64(v), 10)
		}
		return strconv.FormatFloat(v, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(v), 'f', -1, 32)
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case int32:
		return strconv.FormatInt(int64(v), 10)
	default:
		return fmt.Sprint(v)
	}
}

func importTime(value any) time.Time {
	switch v := value.(type) {
	case nil:
		return time.Time{}
	case string:
		raw := strings.TrimSpace(v)
		if raw == "" {
			return time.Time{}
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05", "2006-01-02"} {
			if parsed, err := time.Parse(layout, raw); err == nil {
				return parsed.UTC()
			}
		}
		return time.Time{}
	case float64:
		return unixImportTime(int64(v))
	case float32:
		return unixImportTime(int64(v))
	case int:
		return unixImportTime(int64(v))
	case int64:
		return unixImportTime(v)
	case int32:
		return unixImportTime(int64(v))
	default:
		return time.Time{}
	}
}

func unixImportTime(value int64) time.Time {
	if value <= 0 {
		return time.Time{}
	}
	// 毫秒时间戳（v1 个别导出）与秒时间戳兼容。
	if value > 1_000_000_000_000 {
		return time.UnixMilli(value).UTC()
	}
	return time.Unix(value, 0).UTC()
}
