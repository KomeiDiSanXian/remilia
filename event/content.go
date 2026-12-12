package event

import "strings"

// Content 返回事件正文（文本段拼接 + 首尾裁剪）。
func Content(e Event) string {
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
	fields := strings.Fields(Content(e))
	if len(fields) == 0 {
		return ""
	}
	return strings.TrimPrefix(fields[0], "/")
}
