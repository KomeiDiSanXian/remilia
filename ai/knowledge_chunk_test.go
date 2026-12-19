package ai

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func TestChunkDocumentDeterministicIDsAndMetadata(t *testing.T) {
	cfg := ChunkConfig{MaxRunes: 40, OverlapRunes: 8, MaxChunks: 64}
	text := "第一段：并发 goroutine 与 channel 协调工作。\n\n" +
		"Second paragraph with deployment rollout checks and troubleshooting steps.\n\n" +
		strings.Repeat("很长的中文句子用于验证按 rune 切分不会破坏多字节字符。", 4)
	first, err := chunkDocument("doc-1", FormatText, text, cfg)
	if err != nil {
		t.Fatalf("chunkDocument: %v", err)
	}
	second, err := chunkDocument("doc-1", FormatText, text, cfg)
	if err != nil {
		t.Fatalf("chunkDocument second: %v", err)
	}
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("chunking not deterministic:\n%+v\n%+v", first, second)
	}
	if len(first) == 0 {
		t.Fatal("expected chunks")
	}
	seen := make(map[string]bool, len(first))
	for i, ref := range first {
		if ref.ID == "" || seen[ref.ID] {
			t.Fatalf("chunk %d id = %q (duplicate or empty)", i, ref.ID)
		}
		seen[ref.ID] = true
		if ref.Index != i {
			t.Fatalf("chunk %d index = %d", i, ref.Index)
		}
		if ref.Start < 0 || ref.End > len(text) || ref.Start >= ref.End {
			t.Fatalf("chunk %d invalid offsets [%d,%d)", i, ref.Start, ref.End)
		}
		chunkText := text[ref.Start:ref.End]
		if !utf8.ValidString(chunkText) {
			t.Fatalf("chunk %d split UTF-8", i)
		}
		if utf8.RuneCountInString(chunkText) > cfg.MaxRunes {
			t.Fatalf("chunk %d runes = %d, max %d", i, utf8.RuneCountInString(chunkText), cfg.MaxRunes)
		}
		if ref.Hash == "" || !strings.HasPrefix(ref.ID, "chunk-") {
			t.Fatalf("chunk %d metadata = %+v", i, ref)
		}
	}
	doc := Document{
		ID: "doc-1", Title: "混合", Text: text, Format: string(FormatText),
		Metadata:  map[string]string{"source": "notes.md", "channel": "ops"},
		ChunkRefs: first,
	}
	doc.ContentHash = documentContentHash(doc)
	chunks := chunksFromRefs(doc)
	if len(chunks) != len(first) {
		t.Fatalf("chunks = %d, want %d", len(chunks), len(first))
	}
	meta := chunks[0].Metadata
	for key, want := range map[string]string{
		"document_id": "doc-1",
		"chunk_index": "0",
		"chunk_count": "1", // overwritten below; checked separately
		"format":      "text",
		"source":      "notes.md",
		"channel":     "ops",
	} {
		if key == "chunk_count" {
			continue
		}
		if meta[key] != want {
			t.Fatalf("metadata[%s] = %q, want %q (%+v)", key, meta[key], want, meta)
		}
	}
	if meta["chunk_count"] != strconv.Itoa(len(first)) {
		t.Fatalf("chunk_count = %q, want %d", meta["chunk_count"], len(first))
	}
	if chunks[0].Text != text[first[0].Start:first[0].End] {
		t.Fatalf("chunk text mismatch")
	}
}

func TestChunkDocumentMarkdownSectionsAndFence(t *testing.T) {
	text := "# 部署\n运行 `remilia --check`。\n\n```sh\n# 注释不是标题\nremilia --config config.yaml\n```\n\n## 回滚\n停用旧进程。"
	refs, err := chunkDocument("md-1", FormatMarkdown, text, ChunkConfig{MaxRunes: 80, OverlapRunes: 0, MaxChunks: 16})
	if err != nil {
		t.Fatalf("chunkDocument markdown: %v", err)
	}
	if len(refs) < 2 {
		t.Fatalf("expected sections, got %+v", refs)
	}
	if refs[0].Heading != "部署" {
		t.Fatalf("first heading = %q", refs[0].Heading)
	}
	last := refs[len(refs)-1]
	if last.Heading != "回滚" {
		t.Fatalf("last heading = %q", last.Heading)
	}
	joined := ""
	for _, ref := range refs {
		joined += text[ref.Start:ref.End]
	}
	if !strings.Contains(joined, "# 注释不是标题") {
		t.Fatalf("fenced code block split or dropped: %q", joined)
	}
	for _, ref := range refs {
		if strings.Contains(ref.Heading, "注释") {
			t.Fatalf("fence heading treated as section: %+v", refs)
		}
	}
}

func TestChunkDocumentStableIDsForUnchangedPrefix(t *testing.T) {
	cfg := ChunkConfig{MaxRunes: 64, OverlapRunes: 0, MaxChunks: 32}
	first, err := chunkDocument("doc", FormatText, "# A\n"+strings.Repeat("alpha ", 20)+"\n# B\nbeta", cfg)
	if err != nil {
		t.Fatalf("chunkDocument: %v", err)
	}
	// Markdown 格式下分节；同一节内容不变时块 ID 稳定。
	firstMD, err := chunkDocument("doc", FormatMarkdown, "# A\n"+strings.Repeat("alpha ", 20)+"\n# B\nbeta", cfg)
	if err != nil {
		t.Fatalf("chunkDocument md: %v", err)
	}
	secondMD, err := chunkDocument("doc", FormatMarkdown, "# A\n"+strings.Repeat("alpha ", 20)+"\n# B\ngamma", cfg)
	if err != nil {
		t.Fatalf("chunkDocument md second: %v", err)
	}
	firstHeadingIDs := map[string]bool{}
	for _, ref := range firstMD {
		if ref.Heading == "A" {
			firstHeadingIDs[ref.ID] = true
		}
	}
	if len(firstHeadingIDs) == 0 {
		t.Fatalf("no heading A chunks: %+v", firstMD)
	}
	secondHeadingIDs := map[string]bool{}
	for _, ref := range secondMD {
		if ref.Heading == "A" {
			secondHeadingIDs[ref.ID] = true
		}
	}
	for id := range firstHeadingIDs {
		if !secondHeadingIDs[id] {
			t.Fatalf("unchanged section chunk ID changed: %s", id)
		}
	}
	_ = first
}

func TestChunkConfigAndIngestValidation(t *testing.T) {
	for _, cfg := range []ChunkConfig{
		{MaxRunes: 1, MaxChunks: 1},
		{MaxRunes: 100, OverlapRunes: 100, MaxChunks: 1},
		{MaxRunes: 100, OverlapRunes: -1, MaxChunks: 1},
		{MaxRunes: 100, MaxChunks: maxChunksLimit + 1},
	} {
		if _, err := normalizeChunkConfig(cfg); !errors.Is(err, ErrInvalidChunkConfig) {
			t.Fatalf("normalizeChunkConfig(%+v) = %v, want ErrInvalidChunkConfig", cfg, err)
		}
	}
	if cfg, err := normalizeChunkConfig(ChunkConfig{}); err != nil || cfg.MaxRunes != defaultChunkMaxRunes || cfg.OverlapRunes != defaultChunkOverlapRunes || cfg.MaxChunks != defaultMaxChunks {
		t.Fatalf("default chunk config = %+v, %v", cfg, err)
	}
	if cfg, err := normalizeChunkConfig(ChunkConfig{MaxRunes: 32}); err != nil || cfg.OverlapRunes != 0 {
		t.Fatalf("explicit max without overlap = %+v, %v", cfg, err)
	}

	kb := NewKnowledgeBase(state.NewMemory(), "kb")
	ctx := context.Background()
	if _, err := kb.Ingest(ctx, IngestRequest{Format: "pdf", Title: "t", Content: []byte("x")}); !errors.Is(err, ErrUnsupportedDocumentType) {
		t.Fatalf("unsupported format = %v", err)
	}
	if _, err := kb.Ingest(ctx, IngestRequest{Format: FormatText, Content: []byte(strings.Repeat("x", MaxIngestBytes+1))}); !errors.Is(err, ErrDocumentTooLarge) {
		t.Fatalf("oversize input = %v", err)
	}
	if _, err := kb.Ingest(ctx, IngestRequest{Title: "pdf", Content: []byte("%PDF-1.7"), Metadata: map[string]string{"filename": "manual.pdf"}}); !errors.Is(err, ErrUnsupportedDocumentType) {
		t.Fatalf("auto-detected unsupported file type = %v", err)
	}
	if _, err := kb.Ingest(ctx, IngestRequest{Title: "doc", Content: []byte("plain"), Metadata: map[string]string{"source": "https://example.com/a/b.txt?raw=1"}}); err != nil {
		t.Fatalf("auto-detected URL text source = %v", err)
	}
	// 无效 UTF-8 被确定性替换为 U+FFFD，分块偏移仍指向有效文本。
	ingested, err := kb.Ingest(ctx, IngestRequest{ID: "utf8", Format: FormatText, Content: []byte("abc\xffdef")})
	if err != nil {
		t.Fatalf("Ingest invalid utf8: %v", err)
	}
	if !utf8.ValidString(ingested.Document.Text) || ingested.ChunkCount == 0 {
		t.Fatalf("invalid utf8 document = %+v", ingested.Document)
	}
	if chunks, err := kb.Chunks(ctx, "utf8"); err != nil || len(chunks) == 0 || chunks[0].Text != ingested.Document.Text {
		t.Fatalf("invalid utf8 chunks = %+v, %v", chunks, err)
	}
	if _, err := kb.Ingest(ctx, IngestRequest{Format: FormatJSON, Content: []byte("{not-json")}); !errors.Is(err, ErrInvalidDocument) {
		t.Fatalf("invalid json = %v", err)
	}
	if _, err := kb.Ingest(ctx, IngestRequest{Format: FormatJSON, Content: []byte("[1,2]")}); !errors.Is(err, ErrInvalidDocument) {
		t.Fatalf("array json = %v", err)
	}
	if _, err := kb.Ingest(ctx, IngestRequest{Format: FormatText, Content: []byte("   ")}); !errors.Is(err, ErrInvalidDocument) {
		t.Fatalf("empty document = %v", err)
	}
	chunkKB, err := NewKnowledgeBaseWithConfig(state.NewMemory(), "kb", KnowledgeConfig{
		Chunk: ChunkConfig{MaxRunes: 16, MaxChunks: 1},
	})
	if err != nil {
		t.Fatalf("NewKnowledgeBaseWithConfig: %v", err)
	}
	if _, err := chunkKB.Ingest(ctx, IngestRequest{Format: FormatText, Title: "long", Content: []byte(strings.Repeat("a", 100))}); !errors.Is(err, ErrDocumentTooLarge) {
		t.Fatalf("max chunks limit = %v", err)
	}
	if _, err := NewKnowledgeBaseWithConfig(state.NewMemory(), "kb", KnowledgeConfig{Chunk: ChunkConfig{MaxRunes: 1}}); !errors.Is(err, ErrInvalidChunkConfig) {
		t.Fatalf("invalid chunk config = %v", err)
	}
}

func TestIngestFormatsAndAutoDetect(t *testing.T) {
	kb := NewKnowledgeBase(state.NewMemory(), "kb")
	ctx := context.Background()
	fixed := time.Date(2026, 12, 19, 1, 2, 3, 0, time.UTC)
	kb.now = func() time.Time { return fixed }

	mdDoc, err := kb.Ingest(ctx, IngestRequest{
		Title:    "运维",
		Format:   FormatMarkdown,
		Content:  []byte("# 部署\n检查配置。\n## 回滚\n停用进程。"),
		Metadata: map[string]string{"channel": "ops"},
	})
	if err != nil {
		t.Fatalf("Ingest markdown: %v", err)
	}
	if !mdDoc.Created || mdDoc.Document.Format != string(FormatMarkdown) || mdDoc.ChunkCount < 2 || len(mdDoc.Chunks) != mdDoc.ChunkCount {
		t.Fatalf("markdown result = %+v", mdDoc)
	}
	if mdDoc.Document.UpdatedAt != fixed {
		t.Fatalf("UpdatedAt = %s", mdDoc.Document.UpdatedAt)
	}

	jsonDoc, err := kb.Ingest(ctx, IngestRequest{
		Format:   FormatJSON,
		Content:  []byte(`{"id":"json-1","title":"JSON 文档","content":"alpha beta","metadata":{"source":"docs/a.json"},"updated_at":1700000000}`),
		Metadata: map[string]string{"channel": "docs"},
	})
	if err != nil {
		t.Fatalf("Ingest json: %v", err)
	}
	if jsonDoc.Document.ID != "json-1" || jsonDoc.Document.Title != "JSON 文档" || jsonDoc.Document.Text != "alpha beta" {
		t.Fatalf("json doc = %+v", jsonDoc.Document)
	}
	if jsonDoc.Document.Format != string(FormatJSON) || jsonDoc.Document.Metadata["source"] != "docs/a.json" || jsonDoc.Document.Metadata["channel"] != "docs" {
		t.Fatalf("json metadata = %+v", jsonDoc.Document.Metadata)
	}
	if !jsonDoc.Document.UpdatedAt.Equal(time.Unix(1700000000, 0).UTC()) {
		t.Fatalf("json updated_at = %s", jsonDoc.Document.UpdatedAt)
	}

	autoMD, err := kb.Ingest(ctx, IngestRequest{
		Title:    "auto md",
		Content:  []byte("# Heading\nbody"),
		Metadata: map[string]string{"source": "guide.md"},
	})
	if err != nil || autoMD.Document.Format != string(FormatMarkdown) {
		t.Fatalf("auto markdown = %+v, %v", autoMD.Document, err)
	}
	autoJSON, err := kb.Ingest(ctx, IngestRequest{
		Content: []byte(`{"title":"auto json","text":"body text"}`),
	})
	if err != nil || autoJSON.Document.Format != string(FormatJSON) {
		t.Fatalf("auto json = %+v, %v", autoJSON.Document, err)
	}
	autoText, err := kb.Ingest(ctx, IngestRequest{Title: "plain", Content: []byte("plain text")})
	if err != nil || autoText.Document.Format != string(FormatText) {
		t.Fatalf("auto text = %+v, %v", autoText.Document, err)
	}

	chunks, err := kb.Chunks(ctx, mdDoc.Document.ID)
	if err != nil || len(chunks) != mdDoc.ChunkCount {
		t.Fatalf("Chunks = %d, %v", len(chunks), err)
	}
	for _, chunk := range chunks {
		if chunk.Metadata["heading"] == "" {
			t.Fatalf("markdown chunk missing heading metadata: %+v", chunk)
		}
		if chunk.Metadata["document_id"] != mdDoc.Document.ID {
			t.Fatalf("chunk metadata = %+v", chunk.Metadata)
		}
	}
}
