package connector

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"maps"
	"math"
	"net/textproto"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// Mapping 描述如何把外部入站 payload 映射为标准 event.Event。
//
// 所有字段支持 Go text/template 表达式；模板数据包含：
//   - .payload：解码后的原始 JSON（webhook）或 feed item 视图（poll）
//   - .headers：规范化（Canonical MIME）后的 HTTP 请求/响应头 map[string]string
//   - .connector：连接器名；.type：webhook|poll；.account_key：tenant/platform/account
//   - webhook：JSON 对象的顶层字段同时扁平暴露在根上（如 {{ .action }}）
//   - poll：item 字段 title/link/summary/content/author/published/id/dedup_id/feed_title
//     与 feed_url 扁平暴露在根上
//
// 支持的内置模板函数：toJSON、trim、lower、upper；读取头使用
// {{ index .headers "X-Remilia-Delivery" }}（.headers 的 key 已规范化为 Canonical MIME）。
// 默认映射中的 native_id 模板引用该请求头；为空时由原始 payload 的 sha256 摘要回落。
type Mapping struct {
	// Kind 是 event.Kind，默认 notice；不能为空。
	Kind string `json:"kind,omitempty"`
	// ChatID/ChatName/ChatParentID 是会话身份；ChartID 为空时默认 connector:<name>。
	ChatID       string `json:"chat_id,omitempty"`
	ChatName     string `json:"chat_name,omitempty"`
	ChatParentID string `json:"chat_parent_id,omitempty"`
	IsGroup      bool   `json:"is_group,omitempty"`
	IsDM         bool   `json:"is_dm,omitempty"`
	// UserID/UserName 是发送者身份；UserID 为空时默认 connector:<name>。
	UserID   string `json:"user_id,omitempty"`
	UserName string `json:"user_name,omitempty"`
	// Text 是文本段模板。
	Text string `json:"text,omitempty"`
	// NativeID 是确定性事件 ID 模板；为空时回落到原始 payload 的 sha256 摘要。
	NativeID string `json:"native_id,omitempty"`
	// OccurredAt 是事件时间模板（RFC3339 或 Unix 秒）；为空时使用当前时间。
	OccurredAt string `json:"occurred_at,omitempty"`
}

// DefaultWebhookMapping 返回 webhook 连接的默认映射。
func DefaultWebhookMapping() Mapping {
	return Mapping{
		Kind:     "notice",
		Text:     `{{ toJSON .payload }}`,
		NativeID: `{{ index .headers "X-Remilia-Delivery" }}`,
	}
}

// DefaultPollMapping 返回轮询连接器的默认映射。
func DefaultPollMapping() Mapping {
	return Mapping{
		Kind:       "notice",
		UserID:     `{{ .author }}`,
		UserName:   `{{ .author }}`,
		Text:       `{{ .title }}{{ if .summary }}: {{ .summary }}{{ end }}`,
		NativeID:   `{{ .dedup_id }}`,
		OccurredAt: `{{ .published }}`,
	}
}

// MergeMapping 用 defaults 填充 cfg 中为空的字段；bool 字段无法区分零值与未配置，
// 保持 cfg 原值（默认均为 false）。
func MergeMapping(cfg, defaults Mapping) Mapping {
	out := cfg
	if strings.TrimSpace(out.Kind) == "" {
		out.Kind = defaults.Kind
	}
	if strings.TrimSpace(out.ChatID) == "" {
		out.ChatID = defaults.ChatID
	}
	if strings.TrimSpace(out.ChatName) == "" {
		out.ChatName = defaults.ChatName
	}
	if strings.TrimSpace(out.ChatParentID) == "" {
		out.ChatParentID = defaults.ChatParentID
	}
	if strings.TrimSpace(out.UserID) == "" {
		out.UserID = defaults.UserID
	}
	if strings.TrimSpace(out.UserName) == "" {
		out.UserName = defaults.UserName
	}
	if strings.TrimSpace(out.Text) == "" {
		out.Text = defaults.Text
	}
	if strings.TrimSpace(out.NativeID) == "" {
		out.NativeID = defaults.NativeID
	}
	if strings.TrimSpace(out.OccurredAt) == "" {
		out.OccurredAt = defaults.OccurredAt
	}
	if strings.TrimSpace(out.Kind) == "" {
		out.Kind = "notice"
	}
	if strings.TrimSpace(out.Text) == "" {
		out.Text = `{{ toJSON .payload }}`
	}
	return out
}

// MakeDedupKey 生成连接器事件的确定性去重键。
//
// 输入包含账号租户/账号、账号 platform + 连接器 source 名、chatID 与 nativeID；
// 因此同一账号下多个连接器、不同账号/平台、重放或重启后同一入站身份都得到相同
// DedupKey，同时不同连接器/平台不会互相碰撞。
func MakeDedupKey(account identity.AccountRef, sourceName, chatID, nativeID string) string {
	return event.MakeDedupKey(account.Tenant, account.Platform+"/connector/"+sourceName, account.Account, chatID, nativeID)
}

// EventID 返回连接器事件的确定性追踪 ID。
func EventID(sourceName, dedupKey string) string {
	return "connector:" + sourceName + ":" + dedupKey
}

// Deliveries 把标准 event.Event JSON 包装成 connector delivery。
//
// 原始请求头不会进入 Delivery；只保留 HeaderConnector 标记、Receipt=DedupKey 与
// 可选游标。Receipt 与 DedupKey 相同，因此 spool 去重与事件身份一致。
func NewDelivery(sourceName string, ev event.Event, cursor *transport.Cursor) (transport.Delivery, error) {
	raw, err := jsonx.Marshal(ev)
	if err != nil {
		return transport.Delivery{}, fmt.Errorf("%w: encode event: %v", ErrMapping, err)
	}
	if cursor != nil {
		c := *cursor
		return transport.Delivery{
			Receipt: transport.Receipt(ev.DedupKey),
			Raw: transport.RawEvent{
				Payload: raw,
				Headers: map[string]string{HeaderConnector: sourceName},
			},
			Cursor: &c,
		}, nil
	}
	return transport.Delivery{
		Receipt: transport.Receipt(ev.DedupKey),
		Raw: transport.RawEvent{
			Payload: raw,
			Headers: map[string]string{HeaderConnector: sourceName},
		},
	}, nil
}

type mappingTemplate struct {
	field string
	tmpl  *template.Template
}

// Mapper 是预编译的连接器 payload→event 映射器；创建后并发安全（只读模板）。
type Mapper struct {
	account    identity.AccountRef
	sourceName string
	sourceType Type
	cfg        Mapping
	now        func() time.Time

	kind       mappingTemplate
	chatID     mappingTemplate
	chatName   mappingTemplate
	chatParent mappingTemplate
	userID     mappingTemplate
	userName   mappingTemplate
	text       mappingTemplate
	nativeID   mappingTemplate
	occurredAt mappingTemplate
}

// NewMapper 校验并预编译模板；非法模板在配置加载/构造阶段就失败。
func NewMapper(account identity.AccountRef, sourceName string, sourceType Type, cfg Mapping, defaults Mapping, now func() time.Time) (*Mapper, error) {
	if err := account.Validate(); err != nil {
		return nil, fmt.Errorf("%w: account: %v", ErrInvalidConfig, err)
	}
	if err := ValidateName(sourceName); err != nil {
		return nil, err
	}
	if !sourceType.Valid() {
		return nil, fmt.Errorf("%w: unsupported connector type %q", ErrInvalidConfig, sourceType)
	}
	if now == nil {
		now = time.Now
	}
	merged := MergeMapping(cfg, defaults)
	m := &Mapper{
		account:    account,
		sourceName: sourceName,
		sourceType: sourceType,
		cfg:        merged,
		now:        now,
	}
	fields := []struct {
		name   string
		value  string
		target *mappingTemplate
	}{
		{"kind", merged.Kind, &m.kind},
		{"chat_id", merged.ChatID, &m.chatID},
		{"chat_name", merged.ChatName, &m.chatName},
		{"chat_parent_id", merged.ChatParentID, &m.chatParent},
		{"user_id", merged.UserID, &m.userID},
		{"user_name", merged.UserName, &m.userName},
		{"text", merged.Text, &m.text},
		{"native_id", merged.NativeID, &m.nativeID},
		{"occurred_at", merged.OccurredAt, &m.occurredAt},
	}
	for _, f := range fields {
		tmpl, err := template.New("mapping." + f.name).
			Option("missingkey=error").
			Funcs(mappingFuncs()).
			Parse(f.value)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid mapping.%s template: %v", ErrInvalidConfig, f.name, err)
		}
		*f.target = mappingTemplate{field: f.name, tmpl: tmpl}
	}
	return m, nil
}

// Config 返回合并默认值后的映射配置。
func (m *Mapper) Config() Mapping { return m.cfg }

func mappingFuncs() template.FuncMap {
	return template.FuncMap{
		"toJSON": func(v any) string {
			raw, err := jsonx.Marshal(v)
			if err != nil {
				return ""
			}
			return string(raw)
		},
		"trim":  strings.TrimSpace,
		"lower": strings.ToLower,
		"upper": strings.ToUpper,
	}
}

// Input 是一次映射输入。
type Input struct {
	// Payload 是解码后的 JSON 值（webhook）或 feed item 视图（poll）。
	Payload any
	// Flat 是额外扁平暴露到模板根的字段（如 webhook JSON 顶层键/feed item 字段）。
	Flat map[string]any
	// Headers 是原始 HTTP 头；渲染模板时按 Canonical MIME key 规范化。
	Headers map[string]string
	// Raw 是原始 payload 字节，用于 native_id 模板为空时的确定性摘要回落。
	Raw []byte
}

// Render 执行模板并构造标准 event.Event。
func (m *Mapper) Render(in Input) (event.Event, error) {
	if m == nil {
		return event.Event{}, fmt.Errorf("%w: mapper is nil", ErrInvalidConfig)
	}
	now := m.now().UTC()
	headers := make(map[string]string, len(in.Headers))
	for k, v := range in.Headers {
		headers[textproto.CanonicalMIMEHeaderKey(k)] = v
	}
	root := map[string]any{
		"payload":     in.Payload,
		"headers":     headers,
		"connector":   m.sourceName,
		"type":        string(m.sourceType),
		"account_key": m.account.Key(),
		"now":         now,
	}
	if obj, ok := in.Payload.(map[string]any); ok {
		for k, v := range obj {
			if _, reserved := root[k]; !reserved {
				root[k] = v
			}
		}
	}
	for k, v := range in.Flat {
		if _, reserved := root[k]; !reserved {
			root[k] = v
		}
	}
	render := func(t mappingTemplate, trim bool) (string, error) {
		var buf bytes.Buffer
		if err := t.tmpl.Execute(&buf, root); err != nil {
			return "", fmt.Errorf("%w: mapping.%s: %v", ErrMapping, t.field, err)
		}
		out := buf.String()
		if trim {
			out = strings.TrimSpace(out)
		}
		return out, nil
	}
	kindRaw, err := render(m.kind, true)
	if err != nil {
		return event.Event{}, err
	}
	if kindRaw == "" {
		return event.Event{}, fmt.Errorf("%w: mapping.kind rendered empty", ErrMapping)
	}
	chatID, err := render(m.chatID, true)
	if err != nil {
		return event.Event{}, err
	}
	if chatID == "" {
		chatID = "connector:" + m.sourceName
	}
	chatName, err := render(m.chatName, true)
	if err != nil {
		return event.Event{}, err
	}
	chatParent, err := render(m.chatParent, true)
	if err != nil {
		return event.Event{}, err
	}
	userID, err := render(m.userID, true)
	if err != nil {
		return event.Event{}, err
	}
	if userID == "" {
		userID = "connector:" + m.sourceName
	}
	userName, err := render(m.userName, true)
	if err != nil {
		return event.Event{}, err
	}
	text, err := render(m.text, false)
	if err != nil {
		return event.Event{}, err
	}
	nativeID, err := render(m.nativeID, true)
	if err != nil {
		return event.Event{}, err
	}
	if nativeID == "" {
		nativeID = fallbackNativeID(in.Raw, in.Payload)
	}
	occurred := now
	occurredRaw, err := render(m.occurredAt, true)
	if err != nil {
		return event.Event{}, err
	}
	if occurredRaw != "" {
		parsed, ok := ParseTimestamp(occurredRaw)
		if !ok {
			return event.Event{}, fmt.Errorf("%w: mapping.occurred_at is not a supported timestamp", ErrMapping)
		}
		occurred = parsed.UTC()
	}
	dedupKey := MakeDedupKey(m.account, m.sourceName, chatID, nativeID)
	ev := event.Event{
		Schema:     event.SchemaVersion,
		ID:         EventID(m.sourceName, dedupKey),
		DedupKey:   dedupKey,
		NativeID:   nativeID,
		Tenant:     m.account.Tenant,
		Platform:   m.account.Platform,
		Account:    m.account.Account,
		Kind:       event.Kind(kindRaw),
		OccurredAt: occurred,
		ReceivedAt: now,
		Chat: event.Chat{
			ID:       chatID,
			ParentID: chatParent,
			Name:     chatName,
			IsGroup:  m.cfg.IsGroup,
			IsDM:     m.cfg.IsDM,
		},
		Sender: event.User{
			ID:          userID,
			DisplayName: userName,
		},
		Caps: event.Caps{},
	}
	if text != "" {
		ev.Segments = []event.Segment{{Type: event.SegmentText, Text: text}}
	}
	if err := ev.Validate(); err != nil {
		return event.Event{}, fmt.Errorf("%w: %v", ErrMapping, err)
	}
	return ev, nil
}

func fallbackNativeID(raw []byte, payload any) string {
	data := raw
	if len(data) == 0 {
		encoded, err := jsonx.Marshal(payload)
		if err == nil {
			data = encoded
		}
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ParseTimestamp 解析 RFC3339/RFC3339Nano 或 Unix 秒时间戳。
func ParseTimestamp(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return parsed.UTC(), true
		}
	}
	if seconds, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if seconds > 1_000_000_000_000 || seconds < -1_000_000_000_000 {
			// 毫秒时间戳（13 位左右）。
			return time.UnixMilli(seconds).UTC(), true
		}
		return time.Unix(seconds, 0).UTC(), true
	}
	return time.Time{}, false
}

// normalizeFloat64 把整数值的 float64 转成 int64，避免模板输出科学计数法
// （例如大数字 ID）；非整数/超范围值保持原样。
func normalizeFloat64(value float64) any {
	// 2^63 本身不能表示为 int64；用半开区间避免 float64(math.MaxInt64)
	// 被四舍五入成 2^63 后错误转换溢出。
	const (
		minInt64Float          = -1 << 63
		maxInt64ExclusiveFloat = 1 << 63
	)
	if math.Trunc(value) == value && value >= minInt64Float && value < maxInt64ExclusiveFloat {
		return int64(value)
	}
	return value
}

// NormalizeJSONValue 递归规范化 JSON 解码值：DecodeJSONPayload 已把整数保持为
// 精确的 int64/uint64（#908），这里继续把旧路径传入的整数值 float64 转成 int64，
// 避免模板输出科学计数法（例如大数字 ID）。非整数/超范围值保持原样。
func NormalizeJSONValue(v any) any {
	switch value := v.(type) {
	case float64:
		return normalizeFloat64(value)
	case map[string]any:
		out := make(map[string]any, len(value))
		for k, item := range value {
			out[k] = NormalizeJSONValue(item)
		}
		return out
	case []any:
		out := make([]any, len(value))
		for i, item := range value {
			out[i] = NormalizeJSONValue(item)
		}
		return out
	default:
		return v
	}
}

// DecodeJSONPayload 解码 webhook JSON body 并返回规范化值、顶层扁平字段与原始对象。
//
// 数字使用原始十进制文本解析（#908）：整数在 int64/uint64 范围内保持精确，
// 避免经 float64 丢失 >2^53 的 snowflake/64 位 ID；带小数点或指数的值仍按
// float64 语义解码并归一化整数浮点值。
func DecodeJSONPayload(body []byte) (payload any, flat map[string]any, err error) {
	decoded, err := decodeExactJSON(body)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: invalid json", ErrInvalidPayload)
	}
	if obj, ok := decoded.(map[string]any); ok {
		flat = make(map[string]any, len(obj))
		maps.Copy(flat, obj)
	}
	return decoded, flat, nil
}

// decodeExactJSON 使用 jsontext token 流解码 JSON，保留整数原始文本（#908）。
// 语义与 encoding/json/v2 默认一致：拒绝重复成员、尾随数据与超范围数字。
func decodeExactJSON(body []byte) (any, error) {
	dec := jsontext.NewDecoder(bytes.NewReader(body))
	value, err := decodeExactJSONValue(dec)
	if err != nil {
		return nil, err
	}
	tok, err := dec.ReadToken()
	if err == nil {
		return nil, fmt.Errorf("unexpected trailing token %q", tok.Kind())
	}
	if err != io.EOF {
		return nil, err
	}
	return value, nil
}

func decodeExactJSONValue(dec *jsontext.Decoder) (any, error) {
	switch kind := dec.PeekKind(); kind {
	case '{':
		if _, err := dec.ReadToken(); err != nil {
			return nil, err
		}
		out := make(map[string]any)
		for dec.PeekKind() != '}' {
			keyTok, err := dec.ReadToken()
			if err != nil {
				return nil, err
			}
			if keyTok.Kind() != '"' {
				return nil, fmt.Errorf("object key must be a string, got %q", keyTok.Kind())
			}
			key := keyTok.Clone().String()
			if _, exists := out[key]; exists {
				return nil, fmt.Errorf("duplicate object member %q", key)
			}
			item, err := decodeExactJSONValue(dec)
			if err != nil {
				return nil, err
			}
			out[key] = item
		}
		if _, err := dec.ReadToken(); err != nil {
			return nil, err
		}
		return out, nil
	case '[':
		if _, err := dec.ReadToken(); err != nil {
			return nil, err
		}
		out := make([]any, 0)
		for dec.PeekKind() != ']' {
			item, err := decodeExactJSONValue(dec)
			if err != nil {
				return nil, err
			}
			out = append(out, item)
		}
		if _, err := dec.ReadToken(); err != nil {
			return nil, err
		}
		return out, nil
	case '"':
		tok, err := dec.ReadToken()
		if err != nil {
			return nil, err
		}
		return tok.Clone().String(), nil
	case 't', 'f':
		tok, err := dec.ReadToken()
		if err != nil {
			return nil, err
		}
		return tok.Kind() == 't', nil
	case 'n':
		if _, err := dec.ReadToken(); err != nil {
			return nil, err
		}
		return nil, nil
	case '0':
		tok, err := dec.ReadToken()
		if err != nil {
			return nil, err
		}
		return parseExactJSONNumber(tok.Clone().String())
	default:
		return nil, fmt.Errorf("unexpected JSON token %q", kind)
	}
}

func parseExactJSONNumber(raw string) (any, error) {
	if !strings.ContainsAny(raw, ".eE") {
		// 先用有符号解析覆盖 MinInt64..MaxInt64（含正数 0..MaxInt64），
		// 避免任何 uint64 -> int64 转换；超出 int64 的非负整数再用
		// ParseUint 精确保存为 uint64。
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
			return n, nil
		}
		if !strings.HasPrefix(raw, "-") {
			if u, err := strconv.ParseUint(raw, 10, 64); err == nil {
				return u, nil
			}
		}
		// 超出 int64/uint64 的整数字面量回落到 float64；仍超出 float64
		// 可表示范围时返回错误（与 encoding/json/v2 一致）。
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsInf(value, 0) || math.IsNaN(value) {
		return nil, fmt.Errorf("JSON number %q out of range", raw)
	}
	return normalizeFloat64(value), nil
}

// Parse Content-Type 辅助：取 media type 并去掉参数。
func NormalizeMediaType(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if idx := strings.IndexByte(raw, ';'); idx >= 0 {
		raw = raw[:idx]
	}
	return strings.ToLower(strings.TrimSpace(raw))
}

// ContextError 把取消/截止错误保留为 context 语义供调用方判断；非 context 错误
// 原样返回。用于避免把正常关闭/取消计为上游故障。
func ContextError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return err
}
