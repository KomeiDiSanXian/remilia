package ai

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// IngestFormat 是知识库文档输入格式。
type IngestFormat string

const (
	// FormatAuto 根据元数据文件名或正文内容自动识别格式。
	FormatAuto IngestFormat = ""
	// FormatText 是纯文本输入，按段落与 rune 窗口切分。
	FormatText IngestFormat = "text"
	// FormatMarkdown 是 Markdown 输入，按 ATX 标题分节后切分。
	FormatMarkdown IngestFormat = "markdown"
	// FormatJSON 是 JSON 文档对象输入（title/text/content/metadata/updated_at）。
	FormatJSON IngestFormat = "json"
)

const (
	// ChunkerVersion 是分块算法版本；变更分块策略时必须递增，
	// 索引元数据用它判断是否需要重建。
	ChunkerVersion = 1

	// MaxIngestBytes 是单次摄入输入字节上限（512 KiB）。
	MaxIngestBytes = 512 << 10

	defaultChunkMaxRunes     = 512
	defaultChunkOverlapRunes = 64
	// defaultMaxChunks 取上限 4096：保证 512 KiB 纯文本在默认分块配置下
	// 不会因块数上限被拒绝（最坏按最小步进约 2700 块），保持旧 Upsert 兼容。
	defaultMaxChunks = 4096
	minChunkMaxRunes = 16
	maxChunkMaxRunes = 8192
	maxChunksLimit   = 4096
)

// ChunkConfig 是确定性分块配置。零值使用默认值（512 runes，重叠 64，
// 最多 4096 块）。
type ChunkConfig struct {
	// MaxRunes 是单块最大 rune 数（16..8192）。
	MaxRunes int `json:"max_runes,omitempty"`
	// OverlapRunes 是相邻块重叠 rune 数（0 <= overlap < max_runes）。
	OverlapRunes int `json:"overlap_runes,omitempty"`
	// MaxChunks 是单文档最大分块数（1..4096），超过返回 ErrDocumentTooLarge。
	MaxChunks int `json:"max_chunks,omitempty"`
}

// DefaultChunkConfig 返回默认分块配置。
func DefaultChunkConfig() ChunkConfig {
	return ChunkConfig{
		MaxRunes:     defaultChunkMaxRunes,
		OverlapRunes: defaultChunkOverlapRunes,
		MaxChunks:    defaultMaxChunks,
	}
}

func normalizeChunkConfig(cfg ChunkConfig) (ChunkConfig, error) {
	if cfg.MaxRunes == 0 {
		cfg.MaxRunes = defaultChunkMaxRunes
		if cfg.OverlapRunes == 0 {
			cfg.OverlapRunes = defaultChunkOverlapRunes
		}
	}
	if cfg.MaxRunes < minChunkMaxRunes || cfg.MaxRunes > maxChunkMaxRunes {
		return ChunkConfig{}, fmt.Errorf("%w: max_runes must be in [%d, %d], got %d",
			ErrInvalidChunkConfig, minChunkMaxRunes, maxChunkMaxRunes, cfg.MaxRunes)
	}
	if cfg.OverlapRunes < 0 || cfg.OverlapRunes >= cfg.MaxRunes {
		return ChunkConfig{}, fmt.Errorf("%w: overlap_runes must be in [0, max_runes), got %d (max_runes=%d)",
			ErrInvalidChunkConfig, cfg.OverlapRunes, cfg.MaxRunes)
	}
	if cfg.MaxChunks == 0 {
		cfg.MaxChunks = defaultMaxChunks
	}
	if cfg.MaxChunks < 1 || cfg.MaxChunks > maxChunksLimit {
		return ChunkConfig{}, fmt.Errorf("%w: max_chunks must be in [1, %d], got %d",
			ErrInvalidChunkConfig, maxChunksLimit, cfg.MaxChunks)
	}
	return cfg, nil
}

// ChunkRef 是持久化在文档记录中的紧凑分块引用。
//
// 正文不重复存储：Start/End 是规范化文档正文的字节偏移，Chunk 文本按需切片。
type ChunkRef struct {
	ID      string `json:"id"`
	Index   int    `json:"index"`
	Start   int    `json:"start"`
	End     int    `json:"end"`
	Hash    string `json:"hash"`
	Heading string `json:"heading,omitempty"`
}

// Chunk 是一个确定性分块。
type Chunk struct {
	ID         string            `json:"id"`
	DocumentID string            `json:"document_id"`
	Index      int               `json:"index"`
	Text       string            `json:"text"`
	Start      int               `json:"start"`
	End        int               `json:"end"`
	Hash       string            `json:"hash"`
	Metadata   map[string]string `json:"metadata,omitempty"`
}

func normalizeFormat(format IngestFormat) (IngestFormat, error) {
	f := IngestFormat(strings.ToLower(strings.TrimSpace(string(format))))
	switch f {
	case FormatAuto, FormatText, FormatMarkdown, FormatJSON:
		return f, nil
	case "md", "mdown", "mkd":
		return FormatMarkdown, nil
	case "txt":
		return FormatText, nil
	default:
		return "", fmt.Errorf("%w: %q (want text|markdown|json)", ErrUnsupportedDocumentType, format)
	}
}

// detectIngestFormat 根据元数据中的文件名或正文内容自动识别格式。
//
// 显式支持的扩展名为 .md/.markdown/.mdown/.mkd、.json、.txt/.text；
// 元数据带其它扩展名（如 .pdf/.docx）时返回 ErrUnsupportedDocumentType，
// 而不是静默按纯文本接收。
func detectIngestFormat(content []byte, metadata map[string]string) (IngestFormat, error) {
	for _, key := range []string{"source", "filename", "file", "path"} {
		value := strings.ToLower(strings.TrimSpace(metadata[key]))
		if value == "" {
			continue
		}
		// URL 只取路径部分，避免 query/fragment 干扰扩展名判断。
		if i := strings.IndexAny(value, "?#"); i >= 0 {
			value = value[:i]
		}
		value = strings.ReplaceAll(value, "\\", "/")
		if i := strings.LastIndexByte(value, '/'); i >= 0 {
			value = value[i+1:]
		}
		ext := ""
		if i := strings.LastIndexByte(value, '.'); i >= 0 && i < len(value)-1 {
			ext = value[i:]
		}
		if ext == "" {
			continue
		}
		switch ext {
		case ".md", ".markdown", ".mdown", ".mkd":
			return FormatMarkdown, nil
		case ".json":
			return FormatJSON, nil
		case ".txt", ".text":
			return FormatText, nil
		default:
			return "", fmt.Errorf("%w: unsupported file extension %q", ErrUnsupportedDocumentType, ext)
		}
	}
	trimmed := strings.TrimSpace(string(content))
	if trimmed == "" {
		return FormatText, nil
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		return FormatJSON, nil
	}
	for line := range strings.SplitSeq(trimmed, "\n") {
		if isMarkdownHeadingLine(strings.TrimRight(line, "\r")) {
			return FormatMarkdown, nil
		}
	}
	return FormatText, nil
}

func isMarkdownHeadingLine(line string) bool {
	trimmed := strings.TrimLeft(line, " \t")
	if trimmed == "" || trimmed[0] != '#' {
		return false
	}
	level := 0
	for level < len(trimmed) && trimmed[level] == '#' {
		level++
	}
	if level == 0 || level > 6 {
		return false
	}
	if level == len(trimmed) {
		return true
	}
	return trimmed[level] == ' ' || trimmed[level] == '\t'
}

func markdownHeading(line string) string {
	trimmed := strings.TrimSpace(strings.TrimLeft(line, " \t"))
	trimmed = strings.TrimLeft(trimmed, "#")
	return strings.TrimSpace(trimmed)
}

func normalizeDocumentText(raw string) string {
	raw = strings.ToValidUTF8(raw, "\uFFFD")
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	raw = strings.ReplaceAll(raw, "\r", "\n")
	return strings.TrimSpace(raw)
}

// chunkDocument 对规范化后的正文做确定性分块。
func chunkDocument(docID string, format IngestFormat, text string, cfg ChunkConfig) ([]ChunkRef, error) {
	cfg, err := normalizeChunkConfig(cfg)
	if err != nil {
		return nil, err
	}
	if text == "" {
		return nil, nil
	}
	if !utf8.ValidString(text) {
		return nil, fmt.Errorf("%w: text is not valid UTF-8", ErrInvalidDocument)
	}
	runes := []rune(text)
	offsets := make([]int, len(runes)+1)
	bytePos := 0
	for i, r := range runes {
		offsets[i] = bytePos
		bytePos += utf8.RuneLen(r)
	}
	offsets[len(runes)] = bytePos
	if bytePos != len(text) {
		// 无效 UTF-8 时按 rune 重新计算，保证偏移与 []rune 一致。
		bytePos = 0
		for i, r := range runes {
			offsets[i] = bytePos
			bytePos += utf8.RuneLen(r)
		}
		offsets[len(runes)] = bytePos
	}

	var sections []markdownSection
	if format == FormatMarkdown {
		sections = markdownSections(text)
	} else {
		sections = []markdownSection{{start: 0, end: len(runes)}}
	}
	var refs []ChunkRef
	for _, sec := range sections {
		if err := appendSectionChunks(&refs, docID, runes, offsets, sec.start, sec.end, sec.heading, cfg); err != nil {
			return nil, err
		}
	}
	if len(refs) > cfg.MaxChunks {
		return nil, fmt.Errorf("%w: chunk count %d exceeds max_chunks %d",
			ErrDocumentTooLarge, len(refs), cfg.MaxChunks)
	}
	return refs, nil
}

type markdownSection struct {
	start, end int
	heading    string
}

func markdownSections(text string) []markdownSection {
	// 逐行扫描以识别 ATX 标题；围栏代码块（```/~~~）内的 # 不当作标题。
	var sections []markdownSection
	lineStart := 0
	inFence := false
	fenceMarker := ""
	currentStart := 0
	currentHeading := ""
	hasHeading := false
	byteToRune := 0
	// 构建 byte -> rune 索引映射较简单：逐 rune 推进匹配换行。
	runePos := 0
	flush := func(endRune int) {
		if currentStart < endRune {
			sections = append(sections, markdownSection{start: currentStart, end: endRune, heading: currentHeading})
		}
	}
	for lineStart <= len(text) {
		lineEnd := strings.IndexByte(text[lineStart:], '\n')
		var line string
		next := len(text)
		if lineEnd < 0 {
			line = text[lineStart:]
		} else {
			line = text[lineStart : lineStart+lineEnd]
			next = lineStart + lineEnd + 1
		}
		// 找到该行结束对应的 rune 位置。
		lineRunes := utf8.RuneCountInString(text[byteToRune:next])
		lineEndRune := runePos + lineRunes
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			marker := trimmed[:3]
			if !inFence {
				inFence = true
				fenceMarker = marker
			} else if marker == fenceMarker {
				inFence = false
				fenceMarker = ""
			}
		}
		if !inFence && isMarkdownHeadingLine(line) {
			if hasHeading || currentStart < lineEndRune {
				flush(runePos)
			}
			currentStart = runePos
			currentHeading = markdownHeading(line)
			hasHeading = true
		}
		runePos = lineEndRune
		byteToRune = next
		if lineEnd < 0 {
			break
		}
		lineStart = next
	}
	flush(utf8.RuneCountInString(text))
	if len(sections) == 0 {
		sections = append(sections, markdownSection{start: 0, end: utf8.RuneCountInString(text)})
	}
	return sections
}

func appendSectionChunks(refs *[]ChunkRef, docID string, runes []rune, offsets []int, start, end int, heading string, cfg ChunkConfig) error {
	// 去掉节首尾空白。
	for start < end && unicode.IsSpace(runes[start]) {
		start++
	}
	for end > start && unicode.IsSpace(runes[end-1]) {
		end--
	}
	if start >= end {
		return nil
	}
	pos := start
	for pos < end {
		if len(*refs) > cfg.MaxChunks {
			return fmt.Errorf("%w: chunk count exceeds max_chunks %d", ErrDocumentTooLarge, cfg.MaxChunks)
		}
		limit := min(pos+cfg.MaxRunes, end)
		cut := limit
		if limit < end {
			// 优先在窗口后半段的换行处切分；其次空格；否则按 rune 硬切。
			minCut := max(pos+cfg.MaxRunes/2, pos+1)
			for i := limit; i > minCut; i-- {
				if i < end && runes[i] == '\n' && i-1 >= pos && runes[i-1] == '\n' {
					cut = i
					break
				}
			}
			if cut == limit {
				for i := limit; i > minCut; i-- {
					if i < end && runes[i] == '\n' {
						cut = i
						break
					}
				}
			}
			if cut == limit {
				for i := limit; i > minCut; i-- {
					if i < end && unicode.IsSpace(runes[i]) {
						cut = i
						break
					}
				}
			}
		}
		if cut <= pos {
			cut = limit
		}
		chunkStart := pos
		chunkEnd := cut
		for chunkStart < chunkEnd && unicode.IsSpace(runes[chunkStart]) {
			chunkStart++
		}
		for chunkEnd > chunkStart && unicode.IsSpace(runes[chunkEnd-1]) {
			chunkEnd--
		}
		if chunkStart < chunkEnd {
			chunkText := string(runes[chunkStart:chunkEnd])
			hash := sha256.Sum256([]byte(chunkText))
			index := len(*refs)
			ref := ChunkRef{
				ID:      deriveChunkID(docID, index, chunkText),
				Index:   index,
				Start:   offsets[chunkStart],
				End:     offsets[chunkEnd],
				Hash:    hex.EncodeToString(hash[:8]),
				Heading: heading,
			}
			*refs = append(*refs, ref)
		}
		if cut >= end {
			break
		}
		next := cut - cfg.OverlapRunes
		if next <= pos {
			next = cut
		}
		pos = next
	}
	return nil
}

func deriveChunkID(docID string, index int, text string) string {
	sum := sha256.Sum256([]byte(docID + "\x00" + strconv.Itoa(index) + "\x00" + text))
	return "chunk-" + hex.EncodeToString(sum[:8])
}

func deriveDocumentContentHash(title string, format IngestFormat, text string, metadata map[string]string) string {
	payload := struct {
		Title    string            `json:"title"`
		Format   string            `json:"format"`
		Text     string            `json:"text"`
		Metadata map[string]string `json:"metadata,omitempty"`
	}{
		Title:    title,
		Format:   string(format),
		Text:     text,
		Metadata: metadata,
	}
	raw, err := jsonx.Marshal(payload)
	if err != nil {
		raw = []byte(title + "\x00" + string(format) + "\x00" + text)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

func documentFormat(doc Document) IngestFormat {
	if doc.Format == "" {
		return FormatText
	}
	f, err := normalizeFormat(IngestFormat(doc.Format))
	if err != nil || f == FormatAuto {
		return FormatText
	}
	return f
}

func documentContentHash(doc Document) string {
	if doc.ContentHash != "" {
		return doc.ContentHash
	}
	return deriveDocumentContentHash(doc.Title, documentFormat(doc), doc.Text, cloneStringMap(doc.Metadata))
}

func chunksFromRefs(doc Document) []Chunk {
	if len(doc.ChunkRefs) == 0 {
		return nil
	}
	chunks := make([]Chunk, 0, len(doc.ChunkRefs))
	for _, ref := range doc.ChunkRefs {
		text := ""
		if ref.Start >= 0 && ref.End <= len(doc.Text) && ref.Start <= ref.End {
			text = doc.Text[ref.Start:ref.End]
		}
		chunks = append(chunks, Chunk{
			ID:         ref.ID,
			DocumentID: doc.ID,
			Index:      ref.Index,
			Text:       text,
			Start:      ref.Start,
			End:        ref.End,
			Hash:       ref.Hash,
			Metadata:   chunkMetadata(doc, ref, len(doc.ChunkRefs)),
		})
	}
	return chunks
}

func chunkMetadata(doc Document, ref ChunkRef, total int) map[string]string {
	meta := cloneStringMap(doc.Metadata)
	if meta == nil {
		meta = make(map[string]string)
	}
	meta["document_id"] = doc.ID
	meta["chunk_index"] = strconv.Itoa(ref.Index)
	meta["chunk_count"] = strconv.Itoa(total)
	meta["format"] = string(documentFormat(doc))
	meta["content_hash"] = documentContentHash(doc)
	if ref.Hash != "" {
		meta["chunk_hash"] = ref.Hash
	}
	if ref.Heading != "" {
		meta["heading"] = ref.Heading
	}
	return meta
}

// chunkDocumentForDoc 为已有文档补齐/重算分块引用（用于迁移和统计）。
func chunkDocumentForDoc(doc Document, cfg ChunkConfig) ([]ChunkRef, error) {
	format := documentFormat(doc)
	return chunkDocument(doc.ID, format, doc.Text, cfg)
}

// jsonDocumentInput 是 JSON 文档输入的解析形状。
type jsonDocumentInput struct {
	ID        any               `json:"id,omitempty"`
	Title     string            `json:"title,omitempty"`
	Heading   string            `json:"heading,omitempty"`
	Source    string            `json:"source,omitempty"`
	Text      string            `json:"text,omitempty"`
	Content   string            `json:"content,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
	Scope     RawMessage        `json:"scope,omitempty"`
	UpdatedAt any               `json:"updated_at,omitempty"`
}

func decodeJSONDocument(content []byte) (jsonDocumentInput, error) {
	var input jsonDocumentInput
	if len(content) == 0 {
		return input, fmt.Errorf("%w: json document is empty", ErrInvalidDocument)
	}
	trimmed := strings.TrimSpace(string(content))
	if trimmed == "" {
		return input, fmt.Errorf("%w: json document is empty", ErrInvalidDocument)
	}
	if trimmed[0] != '{' {
		return input, fmt.Errorf("%w: json document must be a JSON object", ErrInvalidDocument)
	}
	if err := jsonx.Unmarshal([]byte(trimmed), &input); err != nil {
		return input, fmt.Errorf("%w: decode json document: %w", ErrInvalidDocument, err)
	}
	return input, nil
}
