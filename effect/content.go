package effect

import (
	"regexp"
	"strings"
	"time"
)

// ButtonStyle 是平台无关的按钮样式。
type ButtonStyle string

const (
	ButtonPrimary   ButtonStyle = "primary"
	ButtonSecondary ButtonStyle = "secondary"
	ButtonDanger    ButtonStyle = "danger"
	ButtonLink      ButtonStyle = "link"
)

// Button 是跨平台交互按钮。
type Button struct {
	// Modal 是 QQ 点击后二次确认弹窗。
	Modal *ButtonModal `json:"modal,omitempty"`
	// Permission 是 QQ 按钮操作权限；nil 时默认所有人可操作。
	Permission *ButtonPermission `json:"permission,omitempty"`
	// ID 是回调标识（Discord custom_id / Telegram callback_data / QQ data）。
	ID string `json:"id,omitempty"`
	// Label 是按钮文字。
	Label string `json:"label,omitempty"`
	// URL 用于链接按钮（Style=ButtonLink）。
	URL string `json:"url,omitempty"`
	// Command 用于 QQ 指令按钮；其他平台忽略。
	Command string `json:"command,omitempty"`
	// Style 是平台尽力映射的样式。
	Style ButtonStyle `json:"style,omitempty"`
	// Emoji 是按钮前展示的 emoji（Discord/Telegram）。
	Emoji string `json:"emoji,omitempty"`
	// VisitedLabel 是点击后按钮文字（QQ render_data.visited_label）；空时回退 Label。
	VisitedLabel string `json:"visited_label,omitempty"`
	// GroupID 是 QQ 按钮分组 ID（仅回调按钮有效）。
	GroupID string `json:"group_id,omitempty"`
	// Row 为 0 时每个按钮独占一行；1..5 表示显式行号。
	Row int `json:"row,omitempty"`
	// Anchor 为 1 时 QQ 指令按钮点击后唤起选图器（仅单聊指令按钮）。
	Anchor int `json:"anchor,omitzero"`
	// Disabled 表示按钮不可点击（Discord/QQ）。
	Disabled bool `json:"disabled,omitempty"`
	// Enter 表示 QQ 指令按钮点击后直接发送（仅单聊指令按钮）。
	Enter bool `json:"enter,omitzero"`
	// Reply 表示 QQ 指令按钮带引用回复本消息（仅指令按钮）。
	Reply bool `json:"reply,omitzero"`
}

// ButtonModal 是按钮点击后的二次确认配置（QQ）。
type ButtonModal struct {
	// Content 是确认提示文本（≤40 字符，不能含 URL）。
	Content string `json:"content,omitempty"`
	// ConfirmText 是确认按钮文字（≤4 字符，空时平台默认“确认”）。
	ConfirmText string `json:"confirm_text,omitempty"`
	// CancelText 是取消按钮文字（≤4 字符，空时平台默认“取消”）。
	CancelText string `json:"cancel_text,omitempty"`
}

// ButtonPermission 是按钮操作权限（QQ）。
//
// Type：0=指定用户，1=管理员，2=所有人，3=指定身份组（仅频道）。
type ButtonPermission struct {
	Type    int      `json:"type"`
	UserIDs []string `json:"user_ids,omitempty"`
	RoleIDs []string `json:"role_ids,omitempty"`
}

// LinkCard 是平台无关的图文链接卡片（标题/描述/链接/图片）。
//
// 目前 QQ 官方映射为 msg_type=8 的 tuwen 卡片；其他平台不支持时忽略或
// 由调用方通过 Segments/Markdown 提供降级正文。
type LinkCard struct {
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	URL         string `json:"url,omitempty"`
	ImageURL    string `json:"image_url,omitempty"`
}

// MarkdownParam 是 Markdown 模板参数（QQ custom_template_id 对应的 key/values）。
type MarkdownParam struct {
	Key    string   `json:"key"`
	Values []string `json:"values"`
}

// MarkdownTemplate 是平台模板化 Markdown 消息内容。
//
// 目前 QQ 官方映射为 markdown.custom_template_id + params；其它平台不支持时
// 应忽略或由调用方通过 Segments/Markdown 提供降级正文。
type MarkdownTemplate struct {
	ID     string          `json:"id"`
	Params []MarkdownParam `json:"params,omitempty"`
}

// EmbedField 是 Embed 内的单个字段。
type EmbedField struct {
	Name   string `json:"name,omitempty"`
	Value  string `json:"value,omitempty"`
	Inline bool   `json:"inline,omitempty"`
}

// Embed 是跨平台富文本卡片；不支持的平台降级为文本。
type Embed struct {
	Title        string       `json:"title,omitempty"`
	Description  string       `json:"description,omitempty"`
	URL          string       `json:"url,omitempty"`
	Color        uint32       `json:"color,omitempty"`
	Fields       []EmbedField `json:"fields,omitempty"`
	ImageURL     string       `json:"image_url,omitempty"`
	ThumbnailURL string       `json:"thumbnail_url,omitempty"`
	FooterText   string       `json:"footer_text,omitempty"`
	Timestamp    time.Time    `json:"timestamp"`
}

// ARKCard 是 QQ 官方 ARK 模板消息。
//
// ARK 是平台专属能力（目前只有 QQ 官方支持），因此它是 effect 模型中唯一
// 带平台语义的类型；其他平台必须忽略它并按 Markdown / Segments / Embeds 降级。
// 字段顺序对应 QQ 的 kv 数组顺序，模板可能依赖顺序，故使用切片而不是 map。
type ARKCard struct {
	// TemplateID 是 QQ ARK 模板 ID（如 23、24、37）。
	TemplateID int `json:"template_id"`
	// Fields 是模板 kv 字段，按模板顺序排列。
	Fields []ARKField `json:"fields,omitempty"`
}

// ARKField 是 ARK 模板中的一个 kv 字段。
//
// 普通字段使用 Value；数组字段（如 #LIST# 模板变量）使用 Objects。
// 二者都为空时仍会编码为 {"key": "..."}，由平台按模板默认值处理。
type ARKField struct {
	Key   string `json:"key"`
	Value string `json:"value,omitempty"`
	// Objects 对应 QQ ARK 的 obj 数组，每个对象包含一组 obj_kv。
	Objects []ARKObject `json:"objects,omitempty"`
}

// ARKObject 是 ARK 数组字段中的一个对象元素。
type ARKObject struct {
	Fields []ARKField `json:"fields,omitempty"`
}

// PlainText 把 ARK 字段降级为 "key: value" 行，供不支持 ARK 的平台兜底。
func (c *ARKCard) PlainText() string {
	if c == nil {
		return ""
	}
	lines := make([]string, 0, len(c.Fields))
	for _, field := range c.Fields {
		if field.Key == "" {
			continue
		}
		values := make([]string, 0, len(field.Objects)+1)
		if field.Value != "" {
			values = append(values, field.Value)
		}
		for _, object := range field.Objects {
			for _, nested := range object.Fields {
				if nested.Key == "" {
					continue
				}
				values = append(values, nested.Key+": "+nested.Value)
			}
		}
		if len(values) == 0 {
			continue
		}
		lines = append(lines, field.Key+": "+strings.Join(values, ", "))
	}
	return strings.Join(lines, "\n")
}

// markdownLinkRe 匹配 Markdown 链接 [text](url)。
var markdownLinkRe = regexp.MustCompile(`\[([^\]]*)\]\(([^)\s]+)(?:\s+"[^"]*")?\)`)

// markdownImageRe 匹配 Markdown 图片 ![alt](url)。
var markdownImageRe = regexp.MustCompile(`!\[([^\]]*)\]\(([^)\s]+)(?:\s+"[^"]*")?\)`)

// markdownEmphasisRe 匹配行内强调标记（**bold**、*em*、`code`、~~del~~）。
// 刻意不处理下划线强调：URL 与文件名中的 "_" 远比下划线斜体常见。
var markdownEmphasisRe = regexp.MustCompile(`\*\*([^*]+)\*\*|\*([^*]+)\*|` + "`([^`]+)`" + `|~~([^~]+)~~`)

// markdownHeadingRe 匹配 ATX 标题前缀。
var markdownHeadingRe = regexp.MustCompile(`(?m)^#{1,6}\s+`)

// markdownQuoteRe 匹配引用前缀。
var markdownQuoteRe = regexp.MustCompile(`(?m)^>\s?`)

// PlainTextFromMarkdown 把 Markdown 正文降级为可读纯文本。
//
// 图片转为 "alt (url)"（alt 为空时只保留 url），链接转为 "text (url)"，
// 去除强调标记、标题前缀与引用前缀。平台不支持 Markdown 时可用它做文本
// 兜底；不保证完整实现 CommonMark，只覆盖常见正文标记。
func PlainTextFromMarkdown(md string) string {
	out := markdownImageRe.ReplaceAllStringFunc(md, func(m string) string {
		sub := markdownImageRe.FindStringSubmatch(m)
		if len(sub) != 3 {
			return m
		}
		alt, link := strings.TrimSpace(sub[1]), strings.TrimSpace(sub[2])
		if alt == "" || alt == link {
			return link
		}
		return alt + " (" + link + ")"
	})
	out = markdownLinkRe.ReplaceAllStringFunc(out, func(m string) string {
		sub := markdownLinkRe.FindStringSubmatch(m)
		if len(sub) != 3 {
			return m
		}
		label, link := strings.TrimSpace(sub[1]), strings.TrimSpace(sub[2])
		if label == "" || label == link {
			return link
		}
		return label + " (" + link + ")"
	})
	out = markdownEmphasisRe.ReplaceAllStringFunc(out, func(m string) string {
		for _, sub := range markdownEmphasisRe.FindStringSubmatch(m)[1:] {
			if sub != "" {
				return sub
			}
		}
		return m
	})
	out = markdownHeadingRe.ReplaceAllString(out, "")
	out = markdownQuoteRe.ReplaceAllString(out, "")
	return strings.TrimSpace(out)
}
