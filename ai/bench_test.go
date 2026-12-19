package ai

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// benchKnowledgeBase 返回一个内存 state.Store 上预置 docs 篇文档的
// KnowledgeBase，文档内容固定，便于重复测量查询路径。
func benchKnowledgeBase(b *testing.B, docs int) *KnowledgeBase {
	b.Helper()
	kb := NewKnowledgeBase(state.NewMemory(), "ai.kb.bench")
	ctx := context.Background()
	topics := []string{"deployment", "permissions", "rate limits", "message history", "media cache", "plugins"}
	for i := range docs {
		doc := Document{
			ID:    fmt.Sprintf("doc-%03d", i),
			Title: fmt.Sprintf("%s guide %d", topics[i%len(topics)], i),
			Text: fmt.Sprintf("This document covers %s with operational details, rollout checks and troubleshooting steps for component %d.",
				topics[i%len(topics)], i),
			UpdatedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		}
		if _, err := kb.Upsert(ctx, doc); err != nil {
			b.Fatal(err)
		}
	}
	return kb
}

// BenchmarkKnowledgeUpsert 测量文档写入：单个 goroutine，写入一篇约 200B
// 的文档到内存 state.Store，测量 ID 派生、JSON 编码与 Put 延迟/分配。
func BenchmarkKnowledgeUpsert(b *testing.B) {
	kb := benchKnowledgeBase(b, 0)
	ctx := context.Background()
	doc := Document{
		ID:    "doc-bench",
		Title: "deployment guide",
		Text:  "This document covers deployment with operational details and rollout checks.",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := kb.Upsert(ctx, doc); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkKnowledgeQuery 测量 BM25 关键词查询：单个 goroutine，在 50 篇
// 预置文档上执行一条 3 词查询并返回 top-5，测量 List、反序列化、分词与打分排序成本。
func BenchmarkKnowledgeQuery(b *testing.B) {
	kb := benchKnowledgeBase(b, 50)
	ctx := context.Background()
	query := strings.Join([]string{"deployment", "rollout", "troubleshooting"}, " ")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := kb.Query(ctx, query, 5); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkKnowledgeIngest 测量单文档摄入（校验、分块、fake 嵌入、文档+索引
// 原子写入）：单个 goroutine，内存 state.Store，fake 64 维嵌入，覆盖单块文档。
func BenchmarkKnowledgeIngest(b *testing.B) {
	ctx := context.Background()
	cfg := DefaultKnowledgeConfig()
	cfg.Embedding.Provider = NewFakeEmbeddingProvider("bench-fake", 64)
	kb, err := NewKnowledgeBaseWithConfig(state.NewMemory(), "ai.kb.bench", cfg)
	if err != nil {
		b.Fatal(err)
	}
	content := []byte("This document covers deployment with operational details, rollout checks and troubleshooting steps for component 0.")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		id := fmt.Sprintf("doc-%d", i)
		if _, err := kb.Ingest(ctx, IngestRequest{ID: id, Title: "deployment guide", Format: FormatText, Content: content}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkKnowledgeHybridQuery 测量混合检索查询：单个 goroutine，50 篇
// 预置文档（fake 64 维嵌入，约 1-2 块/文档），3 词查询 top-5，测量文档快照、
// 查询嵌入、向量索引扫描与 BM25+余弦合并成本。
func BenchmarkKnowledgeHybridQuery(b *testing.B) {
	ctx := context.Background()
	cfg := DefaultKnowledgeConfig()
	cfg.Embedding.Provider = NewFakeEmbeddingProvider("bench-fake", 64)
	kb, err := NewKnowledgeBaseWithConfig(state.NewMemory(), "ai.kb.bench", cfg)
	if err != nil {
		b.Fatal(err)
	}
	topics := []string{"deployment", "permissions", "rate limits", "message history", "media cache", "plugins"}
	for i := range 50 {
		text := fmt.Sprintf("This document covers %s with operational details, rollout checks and troubleshooting steps for component %d.", topics[i%len(topics)], i)
		if _, err := kb.Ingest(ctx, IngestRequest{
			ID:      fmt.Sprintf("doc-%03d", i),
			Title:   fmt.Sprintf("%s guide %d", topics[i%len(topics)], i),
			Format:  FormatText,
			Content: []byte(text),
		}); err != nil {
			b.Fatal(err)
		}
	}
	query := strings.Join([]string{"deployment", "rollout", "troubleshooting"}, " ")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := kb.QueryWithOptions(ctx, QueryOptions{Text: query, Mode: RetrievalHybrid, Limit: 5}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkKnowledgeReindex 测量全量索引重建：单个 goroutine，50 篇文档
// （fake 64 维嵌入），测量分块、批量嵌入、staging 写入与 meta 原子切换成本。
func BenchmarkKnowledgeReindex(b *testing.B) {
	ctx := context.Background()
	cfg := DefaultKnowledgeConfig()
	cfg.Embedding.Provider = NewFakeEmbeddingProvider("bench-fake", 64)
	kb, err := NewKnowledgeBaseWithConfig(state.NewMemory(), "ai.kb.bench", cfg)
	if err != nil {
		b.Fatal(err)
	}
	for i := range 50 {
		text := fmt.Sprintf("This document covers deployment with operational details, rollout checks and troubleshooting steps for component %d.", i)
		if _, err := kb.Ingest(ctx, IngestRequest{
			ID:      fmt.Sprintf("doc-%03d", i),
			Title:   fmt.Sprintf("deployment guide %d", i),
			Format:  FormatText,
			Content: []byte(text),
		}); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := kb.Reindex(ctx); err != nil {
			b.Fatal(err)
		}
	}
}
