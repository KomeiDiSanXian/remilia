package event

import (
	"strings"
	"unicode"
)

// Content 返回事件正文（文本段拼接 + 首尾裁剪）。
//
// 单个文本段是绝对多数场景，直接裁剪原字符串即可零分配返回。
func Content(e Event) string {
	if len(e.Segments) == 1 {
		if s := e.Segments[0]; s.Type == SegmentText {
			return strings.TrimSpace(s.Text)
		}
		return ""
	}
	var b strings.Builder
	for _, s := range e.Segments {
		if s.Type == SegmentText {
			b.WriteString(s.Text)
		}
	}
	return strings.TrimSpace(b.String())
}

// Command 返回正文的第一个空白分隔 token，并去掉常见的命令前缀 "/"。
func Command(e Event) string {
	return CommandFromContent(Content(e))
}

// CommandFromContent 从已计算的正文中提取命令，避免重复拼接/裁剪文本。
func CommandFromContent(content string) string {
	if idx := strings.IndexFunc(content, unicode.IsSpace); idx >= 0 {
		content = content[:idx]
	}
	return strings.TrimPrefix(content, "/")
}
