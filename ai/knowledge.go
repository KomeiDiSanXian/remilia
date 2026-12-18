package ai

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// DefaultKnowledgeNamespace 是 KnowledgeBase 在注入的 state.Store 中使用的
// namespace。账号隔离由调用方通过 state.Scoped 或 filestore 目录完成。
const DefaultKnowledgeNamespace = "ai.kb"

const (
	maxDocumentBytes = 512 << 10
	maxDocumentID    = 128
	defaultQueryTop  = 5
	maxQueryTop      = 50
)

var (
	// ErrKnowledgeBaseUnavailable 表示没有注入 state.Store。
	ErrKnowledgeBaseUnavailable = errors.New("ai: knowledgebase store is not available")
	// ErrDocumentNotFound 表示文档不存在。
	ErrDocumentNotFound = errors.New("ai: knowledgebase document not found")
	// ErrEmptyQuery 表示检索词为空。
	ErrEmptyQuery = errors.New("ai: knowledgebase query is empty")
	// ErrDocumentTooLarge 表示文档超过单条大小上限。
	ErrDocumentTooLarge = errors.New("ai: knowledgebase document is too large")
)

// Document 是知识库中的一篇文档。
type Document struct {
	ID       string            `json:"id"`
	Title    string            `json:"title,omitempty"`
	Text     string            `json:"text"`
	Metadata map[string]string `json:"metadata,omitempty"`
	// UpdatedAt 是 UTC 时间；零值在 Upsert 时填充为当前时间。
	UpdatedAt time.Time `json:"updated_at"`
}

// Hit 是一条检索结果。
type Hit struct {
	Document Document `json:"document"`
	Score    float64  `json:"score"`
}

// KnowledgeBase 是基于 state.Store 的文档存储与关键词检索。
//
// 检索使用 BM25 近似打分（ASCII/Unicode 单词 + 中文二字组），不依赖外部
// 嵌入服务，结果在相同输入下确定：分数降序，同分时按文档 ID 升序。
type KnowledgeBase struct {
	store     state.Store
	namespace string
	now       func() time.Time
}

// NewKnowledgeBase 创建知识库视图。namespace 为空时使用默认值。
func NewKnowledgeBase(store state.Store, namespace string) *KnowledgeBase {
	namespace = strings.TrimSpace(namespace)
	if namespace == "" {
		namespace = DefaultKnowledgeNamespace
	}
	return &KnowledgeBase{store: store, namespace: namespace, now: time.Now}
}

// Namespace 返回使用的 state namespace。
func (kb *KnowledgeBase) Namespace() string {
	if kb == nil {
		return ""
	}
	return kb.namespace
}

// Upsert 写入或覆盖一篇文档。
//
// ID 为空时由标题与正文的 sha256 派生，保证同一内容重复写入幂等；
// 其余字段原样保存（Metadata 会复制）。
func (kb *KnowledgeBase) Upsert(ctx context.Context, doc Document) (Document, error) {
	if kb == nil || kb.store == nil {
		return Document{}, ErrKnowledgeBaseUnavailable
	}
	if err := ctx.Err(); err != nil {
		return Document{}, err
	}
	doc.Title = strings.TrimSpace(doc.Title)
	doc.Text = strings.TrimSpace(doc.Text)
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
	doc.Metadata = cloneStringMap(doc.Metadata)
	if doc.UpdatedAt.IsZero() {
		doc.UpdatedAt = kb.clock().UTC()
	} else {
		doc.UpdatedAt = doc.UpdatedAt.UTC()
	}
	raw, err := jsonx.Marshal(doc)
	if err != nil {
		return Document{}, fmt.Errorf("ai: encode knowledgebase document: %w", err)
	}
	if len(raw) > maxDocumentBytes {
		return Document{}, ErrDocumentTooLarge
	}
	if err := kb.store.Put(ctx, kb.namespace, "doc:"+doc.ID, raw); err != nil {
		return Document{}, fmt.Errorf("ai: persist knowledgebase document %q: %w", doc.ID, err)
	}
	return doc, nil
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
	raw, err := kb.store.Get(ctx, kb.namespace, "doc:"+id)
	if err != nil {
		if errors.Is(err, state.ErrNotFound) {
			return Document{}, fmt.Errorf("%w: %s", ErrDocumentNotFound, id)
		}
		return Document{}, fmt.Errorf("ai: read knowledgebase document %q: %w", id, err)
	}
	var doc Document
	if err := jsonx.Unmarshal(raw, &doc); err != nil {
		return Document{}, fmt.Errorf("ai: decode knowledgebase document %q: %w", id, err)
	}
	return doc, nil
}

// Delete 删除一篇文档；不存在时视为成功（幂等）。
func (kb *KnowledgeBase) Delete(ctx context.Context, id string) error {
	if kb == nil || kb.store == nil {
		return ErrKnowledgeBaseUnavailable
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: empty id", ErrDocumentNotFound)
	}
	if err := kb.store.Delete(ctx, kb.namespace, "doc:"+id); err != nil {
		return fmt.Errorf("ai: delete knowledgebase document %q: %w", id, err)
	}
	return nil
}

// Count 返回文档数量。
func (kb *KnowledgeBase) Count(ctx context.Context) (int, error) {
	if kb == nil || kb.store == nil {
		return 0, ErrKnowledgeBaseUnavailable
	}
	docs, err := kb.list(ctx)
	if err != nil {
		return 0, err
	}
	return len(docs), nil
}

// Query 检索文档。text 为空返回 [ErrEmptyQuery]；limit <=0 使用默认 5，
// 超过 50 时截断到 50。
func (kb *KnowledgeBase) Query(ctx context.Context, text string, limit int) ([]Hit, error) {
	if kb == nil || kb.store == nil {
		return nil, ErrKnowledgeBaseUnavailable
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, ErrEmptyQuery
	}
	if limit <= 0 {
		limit = defaultQueryTop
	}
	if limit > maxQueryTop {
		limit = maxQueryTop
	}
	docs, err := kb.list(ctx)
	if err != nil {
		return nil, err
	}
	if len(docs) == 0 {
		return nil, nil
	}
	queryTokens := uniqueTokens(tokenize(text))
	if len(queryTokens) == 0 {
		return nil, nil
	}

	docTokens := make([][]string, len(docs))
	df := make(map[string]int, len(queryTokens))
	totalLength := 0
	for i, doc := range docs {
		tokens := tokenize(doc.Title + " " + doc.Title + " " + doc.Text)
		docTokens[i] = tokens
		totalLength += len(tokens)
		seen := make(map[string]bool, len(tokens))
		for _, token := range tokens {
			if seen[token] {
				continue
			}
			seen[token] = true
			df[token]++
		}
	}
	avgLength := float64(totalLength) / float64(len(docs))
	if avgLength <= 0 {
		avgLength = 1
	}
	const (
		k1 = 1.2
		b  = 0.75
	)
	lowerQuery := strings.ToLower(text)
	var hits []Hit
	for i, doc := range docs {
		tf := make(map[string]int, len(queryTokens))
		for _, token := range docTokens[i] {
			tf[token]++
		}
		length := float64(len(docTokens[i]))
		var score float64
		for _, token := range queryTokens {
			freq := tf[token]
			if freq == 0 {
				continue
			}
			n := float64(len(docs))
			docFreq := float64(df[token])
			idf := math.Log(1 + (n-docFreq+0.5)/(docFreq+0.5))
			score += idf * (float64(freq) * (k1 + 1)) / (float64(freq) + k1*(1-b+b*length/avgLength))
		}
		if title := strings.ToLower(doc.Title); title != "" && strings.Contains(title, lowerQuery) {
			score += 1.5
		}
		if strings.Contains(strings.ToLower(doc.Text), lowerQuery) {
			score += 0.25
		}
		if score <= 0 {
			continue
		}
		hits = append(hits, Hit{Document: doc, Score: score})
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
	UpdatedAt any               `json:"updated_at,omitempty"`
}

// Import 导入 v1 形状的 JSON。
//
// 接受三种输入：v1 chunk 数组、{"documents":[...]}、{"chunks":[...]}；
// 单文档对象也可以直接导入。空正文条目计入 Skipped，不写入存储。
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

func (kb *KnowledgeBase) list(ctx context.Context) ([]Document, error) {
	if kb == nil || kb.store == nil {
		return nil, ErrKnowledgeBaseUnavailable
	}
	items, err := kb.store.List(ctx, kb.namespace, "doc:", 0)
	if err != nil {
		return nil, fmt.Errorf("ai: list knowledgebase documents: %w", err)
	}
	docs := make([]Document, 0, len(items))
	for _, item := range items {
		var doc Document
		if err := jsonx.Unmarshal(item.Value, &doc); err != nil {
			continue
		}
		if doc.ID == "" {
			doc.ID = strings.TrimPrefix(item.Key, "doc:")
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
