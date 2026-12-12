package effect

import "time"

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
	// Disabled 表示按钮不可点击（Discord/QQ）。
	Disabled bool `json:"disabled,omitempty"`
	// Row 为 0 时每个按钮独占一行；1..5 表示显式行号。
	Row int `json:"row,omitempty"`
	// Emoji 是按钮前展示的 emoji（Discord/Telegram）。
	Emoji string `json:"emoji,omitempty"`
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
	Timestamp    time.Time    `json:"timestamp,omitempty"`
}
