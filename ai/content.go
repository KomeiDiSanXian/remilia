package ai

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// ContentPartType 是多模态消息内容分片类型。
type ContentPartType string

const (
	// PartText 是文本分片。
	PartText ContentPartType = "text"
	// PartImage 是图片引用/数据分片。
	PartImage ContentPartType = "image"
	// PartAudio 是音频引用/数据分片。
	PartAudio ContentPartType = "audio"
	// PartFile 是文件引用/数据分片。
	PartFile ContentPartType = "file"
)

var (
	// ErrInvalidContent 表示消息/内容分片格式非法。
	ErrInvalidContent = errors.New("ai: invalid content part")
	// ErrContentTooLarge 表示内容超过配置的大小/数量上限。
	ErrContentTooLarge = errors.New("ai: content exceeds limit")
	// ErrUnsupportedMediaType 表示媒体 MIME 类型不在允许列表内。
	ErrUnsupportedMediaType = errors.New("ai: unsupported media type")
	// ErrRawMediaNotAllowed 表示试图在持久化消息中写入/读取原始媒体字节。
	ErrRawMediaNotAllowed = errors.New("ai: raw media bytes must not be persisted; use a media reference or hash")
	// ErrMediaReferenceMissing 表示媒体分片缺少 Provider 可编码的字节或 URL。
	ErrMediaReferenceMissing = errors.New("ai: media reference has no encodable data or url")
)

const (
	defaultMaxPartsPerMessage = 16
	defaultMaxTextRunes       = 64000
	defaultMaxImageBytes      = 5 << 20
	defaultMaxAudioBytes      = 10 << 20
	defaultMaxFileBytes       = 10 << 20

	hardMaxPartsPerMessage = 64
	hardMaxTextRunes       = 1_000_000
	hardMaxImageBytes      = 20 << 20
	hardMaxAudioBytes      = 25 << 20
	hardMaxFileBytes       = 25 << 20
)

// ContentLimits 是多模态内容的大小/数量限制。
//
// 零字段在 NormalizeContentLimits 中回落到默认值；负值或超过硬上限会被拒绝。
type ContentLimits struct {
	MaxPartsPerMessage int   `json:"max_parts_per_message,omitempty"`
	MaxTextRunes       int   `json:"max_text_runes,omitempty"`
	MaxImageBytes      int64 `json:"max_image_bytes,omitempty"`
	MaxAudioBytes      int64 `json:"max_audio_bytes,omitempty"`
	MaxFileBytes       int64 `json:"max_file_bytes,omitempty"`
}

// DefaultContentLimits 返回默认内容限制。
func DefaultContentLimits() ContentLimits {
	return ContentLimits{
		MaxPartsPerMessage: defaultMaxPartsPerMessage,
		MaxTextRunes:       defaultMaxTextRunes,
		MaxImageBytes:      defaultMaxImageBytes,
		MaxAudioBytes:      defaultMaxAudioBytes,
		MaxFileBytes:       defaultMaxFileBytes,
	}
}

// NormalizeContentLimits 用默认值填充零字段并校验上下界。
func NormalizeContentLimits(limits ContentLimits) (ContentLimits, error) {
	out := limits
	if out.MaxPartsPerMessage == 0 {
		out.MaxPartsPerMessage = defaultMaxPartsPerMessage
	}
	if out.MaxTextRunes == 0 {
		out.MaxTextRunes = defaultMaxTextRunes
	}
	if out.MaxImageBytes == 0 {
		out.MaxImageBytes = defaultMaxImageBytes
	}
	if out.MaxAudioBytes == 0 {
		out.MaxAudioBytes = defaultMaxAudioBytes
	}
	if out.MaxFileBytes == 0 {
		out.MaxFileBytes = defaultMaxFileBytes
	}
	switch {
	case out.MaxPartsPerMessage < 1 || out.MaxPartsPerMessage > hardMaxPartsPerMessage:
		return ContentLimits{}, fmt.Errorf("ai: max_parts_per_message must be in [1, %d], got %d", hardMaxPartsPerMessage, out.MaxPartsPerMessage)
	case out.MaxTextRunes < 1 || out.MaxTextRunes > hardMaxTextRunes:
		return ContentLimits{}, fmt.Errorf("ai: max_text_runes must be in [1, %d], got %d", hardMaxTextRunes, out.MaxTextRunes)
	case out.MaxImageBytes < 0 || out.MaxImageBytes > hardMaxImageBytes:
		return ContentLimits{}, fmt.Errorf("ai: max_image_bytes must be in (0, %d], got %d", hardMaxImageBytes, out.MaxImageBytes)
	case out.MaxAudioBytes < 0 || out.MaxAudioBytes > hardMaxAudioBytes:
		return ContentLimits{}, fmt.Errorf("ai: max_audio_bytes must be in (0, %d], got %d", hardMaxAudioBytes, out.MaxAudioBytes)
	case out.MaxFileBytes < 0 || out.MaxFileBytes > hardMaxFileBytes:
		return ContentLimits{}, fmt.Errorf("ai: max_file_bytes must be in (0, %d], got %d", hardMaxFileBytes, out.MaxFileBytes)
	}
	return out, nil
}

// ContentPart 是消息中的一个内容分片。
//
// 文本分片只使用 Text；image/audio/file 使用 URL 与/或 MediaHash（sha256
// 十六进制摘要）引用，Data 是可选的瞬时字节（仅在内存中用于向 Provider 编码，
// JSON 持久化时被忽略），Unmarshal 会拒绝携带 data/base64/bytes 字段的持久化
// 记录以及 data: URL。
type ContentPart struct {
	Type      ContentPartType `json:"type"`
	Text      string          `json:"text,omitempty"`
	URL       string          `json:"url,omitempty"`
	MediaHash string          `json:"media_hash,omitempty"`
	MIME      string          `json:"mime,omitempty"`
	Name      string          `json:"name,omitempty"`
	Size      int64           `json:"size,omitempty"`
	// Data 是瞬时媒体字节，永不序列化到持久化消息/状态/spool。
	Data []byte `json:"-"`
}

// UnmarshalJSON 拒绝持久化记录中的原始媒体字节字段（data/base64/bytes）与
// data: URL，只接受引用/摘要。
func (p *ContentPart) UnmarshalJSON(raw []byte) error {
	if p == nil {
		return ErrInvalidContent
	}
	var wire struct {
		Type      ContentPartType `json:"type"`
		Text      string          `json:"text,omitempty"`
		URL       string          `json:"url,omitempty"`
		MediaHash string          `json:"media_hash,omitempty"`
		MIME      string          `json:"mime,omitempty"`
		Name      string          `json:"name,omitempty"`
		Size      int64           `json:"size,omitempty"`
		Data      RawMessage      `json:"data,omitempty"`
		Base64    RawMessage      `json:"base64,omitempty"`
		Bytes     RawMessage      `json:"bytes,omitempty"`
	}
	if err := jsonx.Unmarshal(raw, &wire); err != nil {
		return err
	}
	for _, field := range []struct {
		name  string
		value RawMessage
	}{
		{name: "data", value: wire.Data},
		{name: "base64", value: wire.Base64},
		{name: "bytes", value: wire.Bytes},
	} {
		if trimmed := bytes.TrimSpace(field.value); len(trimmed) > 0 && string(trimmed) != "null" {
			return fmt.Errorf("%w: rejected persisted field %q", ErrRawMediaNotAllowed, field.name)
		}
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(wire.URL)), "data:") {
		return fmt.Errorf("%w: data: URL is raw media and not allowed", ErrRawMediaNotAllowed)
	}
	*p = ContentPart{
		Type:      wire.Type,
		Text:      wire.Text,
		URL:       strings.TrimSpace(wire.URL),
		MediaHash: strings.TrimSpace(wire.MediaHash),
		MIME:      strings.TrimSpace(wire.MIME),
		Name:      strings.TrimSpace(wire.Name),
		Size:      wire.Size,
	}
	return nil
}

// NewTextPart 构造文本内容分片。
func NewTextPart(text string) ContentPart {
	return ContentPart{Type: PartText, Text: text}
}

// HashMediaBytes 返回小写十六进制 sha256 摘要。
func HashMediaBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// normalizeMediaHash 校验并归一化 sha256 摘要（接受可选 "sha256:" 前缀）。
func normalizeMediaHash(hash string) (string, error) {
	h := strings.ToLower(strings.TrimSpace(hash))
	h = strings.TrimPrefix(h, "sha256:")
	if len(h) != sha256.Size*2 {
		return "", fmt.Errorf("%w: media_hash must be 64 hex characters", ErrInvalidContent)
	}
	if _, err := hex.DecodeString(h); err != nil {
		return "", fmt.Errorf("%w: media_hash is not valid hex", ErrInvalidContent)
	}
	return h, nil
}

// NewMediaPart 从内存字节构造媒体分片：计算 sha256 摘要、校验默认类型/大小
// 限制并保留瞬时 Data（JSON 持久化只写引用/摘要）。
func NewMediaPart(kind ContentPartType, data []byte, rawMIME, name string) (ContentPart, error) {
	limits, err := NormalizeContentLimits(ContentLimits{})
	if err != nil {
		return ContentPart{}, err
	}
	part := ContentPart{
		Type:      kind,
		MediaHash: HashMediaBytes(data),
		MIME:      strings.TrimSpace(rawMIME),
		Name:      strings.TrimSpace(name),
		Size:      int64(len(data)),
		Data:      append([]byte(nil), data...),
	}
	if err := validateContentPart(part, limits); err != nil {
		return ContentPart{}, err
	}
	return part, nil
}

// NormalizeMIME 返回归一化的小写媒体类型（移除参数）。
func NormalizeMIME(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	mediaType, _, err := mime.ParseMediaType(raw)
	if err != nil {
		if idx := strings.IndexByte(raw, ';'); idx >= 0 {
			raw = raw[:idx]
		}
		return strings.ToLower(strings.TrimSpace(raw))
	}
	return strings.ToLower(strings.TrimSpace(mediaType))
}

var allowedPartMIMETypes = map[ContentPartType]map[string]struct{}{
	PartImage: {
		"image/png":  {},
		"image/jpeg": {},
		"image/gif":  {},
		"image/webp": {},
	},
	PartAudio: {
		"audio/mpeg":  {},
		"audio/mp3":   {},
		"audio/wav":   {},
		"audio/x-wav": {},
		"audio/ogg":   {},
		"audio/mp4":   {},
		"audio/webm":  {},
		"audio/flac":  {},
	},
	PartFile: {
		"application/pdf":  {},
		"text/plain":       {},
		"text/markdown":    {},
		"application/json": {},
		"text/csv":         {},
	},
}

// SupportedMIMEType 报告 MIME 是否属于该内容分片类型的允许列表。
func SupportedMIMEType(kind ContentPartType, rawMIME string) bool {
	allowed, ok := allowedPartMIMETypes[kind]
	if !ok {
		return false
	}
	_, ok = allowed[NormalizeMIME(rawMIME)]
	return ok
}

// MessageParts 返回消息的有效内容分片：Content 作为前导文本分片，Parts
// 作为附加分片。纯文本旧消息等价于单个文本分片。
func MessageParts(msg Message) []ContentPart {
	parts := make([]ContentPart, 0, len(msg.Parts)+1)
	if msg.Content != "" {
		parts = append(parts, ContentPart{Type: PartText, Text: msg.Content})
	}
	parts = append(parts, msg.Parts...)
	return parts
}

// MessageText 返回消息中所有文本分片的拼接（不包含媒体引用）。
func MessageText(msg Message) string {
	var b strings.Builder
	if msg.Content != "" {
		b.WriteString(msg.Content)
	}
	for _, part := range msg.Parts {
		if part.Type == PartText {
			b.WriteString(part.Text)
		}
	}
	return b.String()
}

// ValidateRequestContent 按限制校验请求中所有消息的内容分片；错误在发送任何
// 网络请求前返回。
func ValidateRequestContent(req Request, rawLimits ContentLimits) error {
	limits, err := NormalizeContentLimits(rawLimits)
	if err != nil {
		return err
	}
	return validateMessages(req.Messages, limits)
}

// ValidateMessagesContent 校验消息切片内容（供 Provider/调用方复用）。
func ValidateMessagesContent(messages []Message, limits ContentLimits) error {
	normalized, err := NormalizeContentLimits(limits)
	if err != nil {
		return err
	}
	return validateMessages(messages, normalized)
}

func validateMessages(messages []Message, limits ContentLimits) error {
	for idx, msg := range messages {
		switch msg.Role {
		case RoleSystem, RoleUser, RoleAssistant, RoleTool:
		default:
			return fmt.Errorf("%w: message[%d] has invalid role %q", ErrInvalidContent, idx, msg.Role)
		}
		parts := MessageParts(msg)
		if len(parts) == 0 && len(msg.ToolCalls) == 0 {
			// 空 assistant（仅工具调用）合法；空 user/system 拒绝。
			if msg.Role != RoleAssistant {
				return fmt.Errorf("%w: message[%d] has no content", ErrInvalidContent, idx)
			}
		}
		if len(parts) > limits.MaxPartsPerMessage {
			return fmt.Errorf("%w: message[%d] has %d parts, max %d", ErrContentTooLarge, idx, len(parts), limits.MaxPartsPerMessage)
		}
		for partIdx, part := range parts {
			if err := validateContentPart(part, limits); err != nil {
				return fmt.Errorf("message[%d].parts[%d]: %w", idx, partIdx, err)
			}
			if part.Type != PartText && msg.Role != RoleTool && msg.Role != RoleUser {
				return fmt.Errorf("%w: message[%d] role %s only supports text parts and tool calls", ErrInvalidContent, idx, msg.Role)
			}
		}
	}
	return nil
}

func validateContentPart(part ContentPart, limits ContentLimits) error {
	switch part.Type {
	case PartText:
		if part.URL != "" || part.MediaHash != "" || part.Size != 0 || len(part.Data) != 0 {
			return fmt.Errorf("%w: text part only accepts text", ErrInvalidContent)
		}
		if part.Text == "" {
			return fmt.Errorf("%w: text part is empty", ErrInvalidContent)
		}
		if limits.MaxTextRunes > 0 && utf8.RuneCountInString(part.Text) > limits.MaxTextRunes {
			return fmt.Errorf("%w: text part has %d runes, max %d", ErrContentTooLarge, utf8.RuneCountInString(part.Text), limits.MaxTextRunes)
		}
		return nil
	case PartImage, PartAudio, PartFile:
		if part.Text != "" {
			return fmt.Errorf("%w: %s part must not carry text", ErrInvalidContent, part.Type)
		}
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(part.URL)), "data:") {
			return fmt.Errorf("%w: data: URL is raw media and not allowed", ErrRawMediaNotAllowed)
		}
		if strings.TrimSpace(part.URL) != "" {
			if err := validateMediaURL(part.URL); err != nil {
				return err
			}
		}
		partMIME := NormalizeMIME(part.MIME)
		if partMIME == "" {
			return fmt.Errorf("%w: %s part requires mime", ErrInvalidContent, part.Type)
		}
		if !SupportedMIMEType(part.Type, partMIME) {
			return fmt.Errorf("%w: %s for %s", ErrUnsupportedMediaType, part.MIME, part.Type)
		}
		if part.Size < 0 {
			return fmt.Errorf("%w: size must be >= 0", ErrInvalidContent)
		}
		effectiveSize := max(int64(len(part.Data)), part.Size)
		if effectiveSize > partLimitBytes(part.Type, limits) {
			return fmt.Errorf("%w: %s part is %d bytes, max %d", ErrContentTooLarge, part.Type, effectiveSize, partLimitBytes(part.Type, limits))
		}
		var expectedHash string
		if strings.TrimSpace(part.MediaHash) != "" {
			normalized, err := normalizeMediaHash(part.MediaHash)
			if err != nil {
				return err
			}
			expectedHash = normalized
		}
		if len(part.Data) > 0 {
			actual := HashMediaBytes(part.Data)
			if expectedHash != "" && expectedHash != actual {
				return fmt.Errorf("%w: media_hash does not match inline data", ErrInvalidContent)
			}
			if part.Size > 0 && part.Size != int64(len(part.Data)) {
				return fmt.Errorf("%w: size %d does not match inline data %d", ErrInvalidContent, part.Size, len(part.Data))
			}
		}
		if part.URL == "" && expectedHash == "" && len(part.Data) == 0 {
			return fmt.Errorf("%w: %s part requires url, media_hash, or inline bytes", ErrInvalidContent, part.Type)
		}
		return nil
	default:
		return fmt.Errorf("%w: unknown content part type %q", ErrInvalidContent, part.Type)
	}
}

func validateMediaURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("%w: media url is invalid", ErrInvalidContent)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		if u.Hostname() == "" {
			return fmt.Errorf("%w: media url has no host", ErrInvalidContent)
		}
		return nil
	case "http":
		if u.Hostname() == "" {
			return fmt.Errorf("%w: media url has no host", ErrInvalidContent)
		}
		// 本地回环兼容端点允许；其他明文 URL 拒绝，与 Provider 端点策略一致。
		if isLoopbackHost(u.Hostname()) {
			return nil
		}
		return fmt.Errorf("%w: media url must use https unless loopback", ErrInvalidContent)
	default:
		return fmt.Errorf("%w: media url must be http(s)", ErrInvalidContent)
	}
}

func partLimitBytes(kind ContentPartType, limits ContentLimits) int64 {
	switch kind {
	case PartImage:
		return limits.MaxImageBytes
	case PartAudio:
		return limits.MaxAudioBytes
	case PartFile:
		return limits.MaxFileBytes
	default:
		return 0
	}
}

// sortedSecrets 返回去重后按长度降序、字典序排序的秘密列表，确保脱敏替换
// 顺序稳定且长串优先。
func sortedSecrets(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	slices.SortFunc(out, func(a, b string) int {
		switch {
		case len(a) > len(b):
			return -1
		case len(a) < len(b):
			return 1
		default:
			return strings.Compare(a, b)
		}
	})
	return out
}

const redactedPromptPlaceholder = "[REDACTED_PROMPT]"

// redactPromptText 按策略从错误文本中移除请求提示词：仅替换长度 >= 8 rune
// 的消息正文，避免短词（如 "hi"）破坏正常错误消息；远端回显的长提示词不会
// 进入错误、日志或审计。
func redactPromptText(text string, req Request) string {
	if text == "" {
		return text
	}
	var prompts []string
	for _, msg := range req.Messages {
		for _, part := range MessageParts(msg) {
			if part.Type != PartText {
				continue
			}
			prompts = append(prompts, part.Text)
		}
	}
	return redactPromptValues(text, prompts)
}

// redactPromptValues 从文本中移除显式输入文本（嵌入输入、文档/查询片段）。
func redactPromptValues(text string, values []string) string {
	if text == "" {
		return text
	}
	prompts := make([]string, 0, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if utf8.RuneCountInString(trimmed) >= 8 {
			prompts = append(prompts, trimmed)
		}
	}
	return redactValueList(text, prompts, redactedPromptPlaceholder)
}

func redactValueList(text string, values []string, placeholder string) string {
	if text == "" || placeholder == "" {
		return text
	}
	for _, variant := range redactionVariants(values) {
		text = strings.ReplaceAll(text, variant, placeholder)
	}
	return text
}

// redactionVariants 生成原文及 JSON/HTML-JSON/URL 编码变体，去重后按长度降序、
// 字典序排列，确保长变体优先替换，避免短串先替换破坏长串匹配（#909）。
func redactionVariants(values []string) []string {
	var out []string
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		out = append(out, valueRedactionVariants(value)...)
	}
	return sortedSecrets(out)
}

func valueRedactionVariants(value string) []string {
	if value == "" {
		return nil
	}
	variants := []string{value}
	add := func(candidate string) {
		if candidate != "" {
			variants = append(variants, candidate)
		}
	}

	jsonBody := jsonEscapedBody(value)
	if jsonBody != "" && jsonBody != value {
		add(jsonBody)
	}
	htmlBody := jsonHTMLEscapedVariant(jsonBody)
	for _, candidate := range append([]string{jsonBody}, jsonHTMLCaseVariants(htmlBody)...) {
		if candidate == "" || candidate == value || (candidate == jsonBody && jsonBody == "") {
			continue
		}
		add(candidate)
		if upper := uppercaseJSONUnicodeEscapes(candidate); upper != candidate {
			add(upper)
		}
	}

	query := url.QueryEscape(value)
	baseURLCandidates := []string{query}
	if strings.Contains(query, "+") {
		baseURLCandidates = append(baseURLCandidates, strings.ReplaceAll(query, "+", "%20"))
	}
	if path := url.PathEscape(value); path != "" {
		baseURLCandidates = append(baseURLCandidates, path)
	}
	for _, candidate := range baseURLCandidates {
		if candidate == "" || candidate == value {
			continue
		}
		forms := []string{candidate, lowercasePercentHex(candidate)}
		for _, form := range forms {
			if form == "" || form == value {
				continue
			}
			add(form)
			if rawSlash := percentRawSlashVariant(form); rawSlash != "" {
				add(rawSlash)
				if lower := lowercasePercentHex(rawSlash); lower != rawSlash {
					add(lower)
				}
			}
		}
	}
	return variants
}

// percentRawSlashVariant 把百分号编码的 "/"（%2F/%2f）还原为字面量 "/"，
// 覆盖路径/查询字符串在日志或错误文本中不被转义斜杠的回显形式（#909）。
func percentRawSlashVariant(candidate string) string {
	raw := strings.ReplaceAll(candidate, "%2F", "/")
	raw = strings.ReplaceAll(raw, "%2f", "/")
	if raw == candidate {
		return ""
	}
	return raw
}

func jsonEscapedBody(value string) string {
	if value == "" {
		return ""
	}
	encoded, err := jsonx.Marshal(value)
	if err != nil || len(encoded) < 2 || encoded[0] != '"' || encoded[len(encoded)-1] != '"' {
		return ""
	}
	return string(encoded[1 : len(encoded)-1])
}

func jsonHTMLEscapedVariant(escaped string) string {
	if escaped == "" || !strings.ContainsAny(escaped, "<>&") {
		return ""
	}
	return strings.NewReplacer(
		"<", `\u003c`,
		">", `\u003e`,
		"&", `\u0026`,
	).Replace(escaped)
}

func jsonHTMLCaseVariants(base string) []string {
	if base == "" {
		return nil
	}
	out := []string{base}
	hasLT := strings.Contains(base, `\u003c`)
	hasGT := strings.Contains(base, `\u003e`)
	if !hasLT && !hasGT {
		return out
	}
	for _, upperLT := range []bool{false, true} {
		for _, upperGT := range []bool{false, true} {
			if !upperLT && !upperGT {
				continue
			}
			if upperLT && !hasLT || upperGT && !hasGT {
				continue
			}
			variant := base
			if upperLT {
				variant = strings.ReplaceAll(variant, `\u003c`, `\u003C`)
			}
			if upperGT {
				variant = strings.ReplaceAll(variant, `\u003e`, `\u003E`)
			}
			out = append(out, variant)
		}
	}
	return out
}

func uppercaseJSONUnicodeEscapes(text string) string {
	if !strings.Contains(text, `\u`) {
		return text
	}
	raw := []byte(text)
	changed := false
	for i := 0; i+5 < len(raw); i++ {
		if raw[i] != '\\' || raw[i+1] != 'u' {
			continue
		}
		backslashes := 1
		for j := i - 1; j >= 0 && raw[j] == '\\'; j-- {
			backslashes++
		}
		if backslashes%2 == 0 {
			continue
		}
		valid := true
		for k := i + 2; k < i+6; k++ {
			switch {
			case raw[k] >= '0' && raw[k] <= '9':
			case raw[k] >= 'a' && raw[k] <= 'f':
				raw[k] = raw[k] - 'a' + 'A'
				changed = true
			case raw[k] >= 'A' && raw[k] <= 'F':
			default:
				valid = false
			}
			if !valid {
				break
			}
		}
		if valid {
			i += 5
		}
	}
	if !changed {
		return text
	}
	return string(raw)
}

func lowercasePercentHex(text string) string {
	if !strings.Contains(text, "%") {
		return text
	}
	raw := []byte(text)
	changed := false
	for i := 0; i+2 < len(raw); i++ {
		if raw[i] != '%' {
			continue
		}
		for k := i + 1; k <= i+2; k++ {
			if raw[k] >= 'A' && raw[k] <= 'F' {
				raw[k] = raw[k] - 'A' + 'a'
				changed = true
			}
		}
		i += 2
	}
	if !changed {
		return text
	}
	return string(raw)
}

// embeddingRedactionRequest 把嵌入输入包装为请求消息，以复用 Chat 相同的
// 提示词/文档文本脱敏策略。
func embeddingRedactionRequest(texts []string) Request {
	messages := make([]Message, 0, len(texts))
	for _, text := range texts {
		messages = append(messages, Message{Role: RoleUser, Content: text})
	}
	return Request{Messages: messages}
}

// redactedError 保留原始 Unwrap 语义（供错误分类/重试判断），但 Error() 返回
// 脱敏文本。
type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string {
	if e == nil {
		return ""
	}
	return e.msg
}

func (e *redactedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

// redactErrorText 在不改变错误链分类的前提下脱敏错误文本；无变化时返回原错误。
func redactErrorText(err error, redact func(string) string) error {
	if err == nil || redact == nil {
		return err
	}
	msg := redact(err.Error())
	if msg == err.Error() {
		return err
	}
	return &redactedError{msg: msg, err: err}
}

// redactSecrets 替换给定秘密（API key）并兼容 "Bearer <key>" 形式。
func redactSecrets(text string, secrets ...string) string {
	if text == "" {
		return text
	}
	for _, variant := range redactionVariants(secrets) {
		text = strings.ReplaceAll(text, variant, "[REDACTED]")
	}
	return text
}

// redactProviderMessage 对 Provider 消息/错误应用与 HTTP 错误路径一致的
// API key、请求提示词及敏感赋值脱敏（覆盖无请求上下文的 ListModels 等路径）。
func redactProviderMessage(text, apiKey string, req Request) string {
	if text == "" {
		return text
	}
	text = redactPromptText(redactSecrets(text, apiKey), req)
	return redactSensitiveErrorAssignments(text)
}

// redactProviderError 在不破坏 errors.Is/As 错误链的前提下脱敏 Provider 错误文本。
func redactProviderError(err error, apiKey string, req Request) error {
	return redactErrorText(err, func(text string) string {
		return redactProviderMessage(text, apiKey, req)
	})
}

// redactSensitiveErrorAssignments 遮蔽错误文本中形如 key=.../prompt=...、
// URL 查询参数与 JSON "prompt": "..." 的敏感赋值；支持引号内空格/转义引号、
// ? & ; , { [ 等分隔符与无请求上下文（如 ListModels）的回显。
func redactSensitiveErrorAssignments(text string) string {
	if text == "" || (!strings.Contains(text, "=") && !strings.Contains(text, ":")) {
		return text
	}
	var out strings.Builder
	out.Grow(len(text))
	for i := 0; i < len(text); {
		if replacement, end, ok := redactSensitiveErrorAssignmentAt(text, i); ok {
			out.WriteString(replacement)
			i = end
			continue
		}
		out.WriteByte(text[i])
		i++
	}
	return out.String()
}

func redactSensitiveErrorAssignmentAt(text string, start int) (string, int, bool) {
	if start > len(text) || start < 0 {
		return "", start, false
	}
	if start > 0 && !isErrorAssignmentStartBoundary(text[start-1]) {
		return "", start, false
	}
	j := start
	quote := byte(0)
	if text[j] == '"' || text[j] == '\'' {
		quote = text[j]
		j++
	}
	nameStart := j
	for j < len(text) && isErrorAssignmentNameByte(text[j]) {
		j++
	}
	if j == nameStart {
		return "", start, false
	}
	name := text[nameStart:j]
	if !looksSensitiveErrorAssignment(name) {
		return "", start, false
	}
	if quote != 0 {
		if j >= len(text) || text[j] != quote {
			return "", start, false
		}
		j++
	}
	k := j
	for k < len(text) && isErrorAssignmentSpace(text[k]) {
		k++
	}
	if k >= len(text) || (text[k] != '=' && text[k] != ':') {
		return "", start, false
	}
	valueStart := k + 1
	for valueStart < len(text) && isErrorAssignmentSpace(text[valueStart]) {
		valueStart++
	}
	if valueStart >= len(text) {
		return "", start, false
	}
	placeholder := errorAssignmentPlaceholder(name)
	if text[valueStart] == '"' || text[valueStart] == '\'' {
		q := text[valueStart]
		end := valueStart + 1
		closed := false
		for end < len(text) {
			if text[end] == '\\' {
				if end+1 < len(text) {
					end += 2
				} else {
					end++
				}
				continue
			}
			if text[end] == q {
				end++
				closed = true
				break
			}
			end++
		}
		if !closed {
			return text[start:valueStart] + string(q) + placeholder + string(q), len(text), true
		}
		return text[start:valueStart] + string(q) + placeholder + string(q), end, true
	}
	urlStyle := isErrorAssignmentURLContext(text, start) || errorAssignmentValueLooksURLEncoded(text, valueStart)
	end := errorAssignmentValueEnd(text, valueStart, urlStyle)
	if end == valueStart {
		return "", start, false
	}
	return text[start:valueStart] + placeholder, end, true
}

func errorAssignmentValueEnd(text string, valueStart int, urlStyle bool) int {
	end := valueStart
	for end < len(text) {
		c := text[end]
		if isErrorAssignmentStructuralDelimiter(c) {
			break
		}
		if c == '&' {
			if isErrorQueryParamSuffix(text, end) {
				break
			}
			end++
			continue
		}
		if urlStyle {
			// PathEscape/raw-slash 形式会把 ; , ' ( ) ? 等子分隔符保留在值内，
			// 不能把它们当作赋值结束；直到结构性边界或可识别的下一查询参数。
			end++
			continue
		}
		if c == ';' || c == ',' {
			if isErrorAssignmentBoundaryAhead(text, end+1) {
				break
			}
			end++
			continue
		}
		end++
	}
	return end
}

func isErrorAssignmentURLContext(text string, start int) bool {
	if start > 0 && (text[start-1] == '?' || text[start-1] == '&') {
		return true
	}
	tokenStart := start
	for tokenStart > 0 && !isErrorAssignmentStructuralDelimiter(text[tokenStart-1]) {
		tokenStart--
	}
	return strings.ContainsAny(text[tokenStart:start], "?&")
}

func errorAssignmentValueLooksURLEncoded(text string, valueStart int) bool {
	for i := valueStart; i < len(text); i++ {
		c := text[i]
		if isErrorAssignmentStructuralDelimiter(c) {
			return false
		}
		if c == '%' {
			return true
		}
	}
	return false
}

// isErrorQueryParamSuffix 判断当前位置以 & 开始的剩余查询串是否为结构清晰的
// 下一组 key=value 参数（如 &limit=1）；仅在整段剩余参数都简单可识别时返回
// true，避免把 PathEscape 值内部的 & 误判为边界而泄漏后续提示词（#909）。
func isErrorQueryParamSuffix(text string, amp int) bool {
	i := amp
	for i < len(text) {
		if text[i] != '&' {
			return false
		}
		i++
		nameStart := i
		for i < len(text) && isErrorAssignmentNameByte(text[i]) {
			i++
		}
		if i == nameStart || i >= len(text) || text[i] != '=' {
			return false
		}
		i++
		valueStart := i
		for i < len(text) && isSimpleErrorQueryValueByte(text[i]) {
			i++
		}
		if i == valueStart {
			return false
		}
		if i == len(text) || isErrorAssignmentStructuralDelimiter(text[i]) {
			return true
		}
		if text[i] != '&' {
			return false
		}
	}
	return true
}

func isSimpleErrorQueryValueByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' ||
		b == '-' || b == '_' || b == '.' || b == '~' || b == ':'
}

func isErrorAssignmentBoundaryAhead(text string, pos int) bool {
	i := pos
	for i < len(text) && isErrorAssignmentSpace(text[i]) {
		i++
	}
	nameStart := i
	for i < len(text) && isErrorAssignmentNameByte(text[i]) {
		i++
	}
	if i == nameStart || i >= len(text) {
		return false
	}
	return text[i] == '=' || text[i] == ':'
}

func errorAssignmentPlaceholder(name string) string {
	lower := strings.ToLower(strings.TrimSpace(name))
	switch lower {
	case "input", "messages", "message":
		return redactedPromptPlaceholder
	}
	if strings.Contains(lower, "prompt") {
		return redactedPromptPlaceholder
	}
	return "[REDACTED]"
}

func isErrorAssignmentStartBoundary(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '?', '&', ';', ',', '{', '[', '(', ')', '"', '\'', ':', '=', '<', '>', '|', '}':
		return true
	default:
		return false
	}
}

func isErrorAssignmentNameByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' ||
		b == '_' || b == '-' || b == '.' || b == '%'
}

func isErrorAssignmentSpace(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r':
		return true
	default:
		return false
	}
}

func isErrorAssignmentStructuralDelimiter(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '"', '{', '}', '[', ']', '<', '>', '|':
		return true
	default:
		return false
	}
}

func looksSensitiveErrorAssignment(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return false
	}
	if strings.Contains(name, "prompt") {
		return true
	}
	switch name {
	case "key", "input", "messages", "message":
		return true
	}
	return looksSensitiveMCPName(name)
}
