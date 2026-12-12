package messagelog

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

// msglogUsage 是 /msglog 的用法说明；参数错误时原样返回给用户。
const msglogUsage = `用法：
/msglog tail [n]      今日最新 n 条（默认 20，最多 100）
/msglog query [chat=<id>] [user=<id>] [event=<id>] [kw=<text>] [since=<RFC3339|YYYY-MM-DD>] [until=<...>] [limit=<n>]
/msglog stats [since=<...>] [top=<n>] [words=1]      按日/会话/用户统计；words=1 时扫描存储文本统计词频
时间参数使用 UTC；until 为日期时包含当日；top 默认 10、最多 50。`

// parseQueryArgs 解析 query 的 key=value 参数。
//
// 不使用 --flag 形式，避免聊天平台客户端吞掉 "-"；规则保持简单：
// 未知 key、空值、非法数字或非法时间都返回错误，由调用方回用法。
func parseQueryArgs(args []string) (queryFilter, error) {
	f := queryFilter{Limit: defaultQueryLimit}
	for _, arg := range args {
		key, value, ok := strings.Cut(arg, "=")
		key = strings.ToLower(strings.TrimSpace(key))
		if !ok || key == "" {
			return f, fmt.Errorf("参数 %q 不是 key=value 形式", arg)
		}
		value = strings.TrimSpace(value)
		switch key {
		case "chat", "user", "event", "kw":
			if value == "" {
				return f, fmt.Errorf("参数 %s 不能为空", key)
			}
			switch key {
			case "chat":
				f.ChatID = value
			case "user":
				f.UserID = value
			case "event":
				f.EventID = value
			case "kw":
				f.Keyword = value
			}
		case "since", "until":
			t, err := parseTimeValue(value, key == "until")
			if err != nil {
				return f, err
			}
			if key == "since" {
				f.Since = t
			} else {
				f.Until = t
			}
		case "limit":
			n, err := strconv.Atoi(value)
			if err != nil || n <= 0 {
				return f, fmt.Errorf("limit 必须是正整数：%q", value)
			}
			if n > maxQueryLimit {
				n = maxQueryLimit
			}
			f.Limit = n
		default:
			return f, fmt.Errorf("未知参数 %q", key)
		}
	}
	if !f.Since.IsZero() && !f.Until.IsZero() && !f.Since.Before(f.Until) {
		return f, errors.New("since 必须早于 until")
	}
	return f, nil
}

// parseTailArgs 解析 tail 的数量参数（已去掉子命令本身）。
func parseTailArgs(args []string) (int, error) {
	if len(args) > 1 {
		return 0, fmt.Errorf("tail 只接受一个数量参数：%q", strings.Join(args, " "))
	}
	n := defaultQueryLimit
	if len(args) == 1 {
		parsed, err := strconv.Atoi(args[0])
		if err != nil || parsed <= 0 {
			return 0, fmt.Errorf("tail 数量必须是正整数：%q", args[0])
		}
		n = parsed
	}
	if n > maxQueryLimit {
		n = maxQueryLimit
	}
	return n, nil
}

// parseStatsArgs 解析 stats 的 since/top/words 参数。
func parseStatsArgs(args []string) (statsFilter, error) {
	var f statsFilter
	for _, arg := range args {
		key, value, ok := strings.Cut(arg, "=")
		key = strings.ToLower(strings.TrimSpace(key))
		if !ok {
			return f, fmt.Errorf("stats 参数必须是 key=value 形式：%q", arg)
		}
		value = strings.TrimSpace(value)
		switch key {
		case "since":
			t, err := parseTimeValue(value, false)
			if err != nil {
				return f, err
			}
			f.Since = t
		case "top":
			n, err := strconv.Atoi(value)
			if err != nil || n <= 0 {
				return f, fmt.Errorf("top 必须是正整数：%q", value)
			}
			if n > maxStatsTop {
				n = maxStatsTop
			}
			f.Top = n
		case "words":
			enabled, err := parseBoolValue(value)
			if err != nil {
				return f, err
			}
			f.Words = enabled
		default:
			return f, fmt.Errorf("stats 只接受 since=/top=/words=：%q", arg)
		}
	}
	return f, nil
}

// parseBoolValue 解析 words= 的布尔写法（1/0 优先，兼容 true/false/on/off/yes/no）。
func parseBoolValue(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("布尔参数必须是 1 或 0：%q", raw)
	}
}

// parseTimeValue 解析 RFC3339 或 YYYY-MM-DD；日期形式的 until 扩展为次日零点（含当日）。
func parseTimeValue(raw string, endOfDay bool) (time.Time, error) {
	if raw == "" {
		return time.Time{}, errors.New("时间参数不能为空")
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC(), nil
	}
	day, err := time.Parse(dayFormat, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("无法解析时间 %q（RFC3339 或 YYYY-MM-DD）", raw)
	}
	if endOfDay {
		day = day.AddDate(0, 0, 1)
	}
	return day, nil
}

// formatRecord 把一条记录渲染成单行文本。
func formatRecord(rec record) string {
	var b strings.Builder
	b.WriteString(rec.Time.UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, " chat=%s user=%s kind=%s event=%s", rec.ChatID, rec.UserID, rec.Kind, rec.EventID)
	if rec.NativeID != "" {
		fmt.Fprintf(&b, " native=%s", rec.NativeID)
	}
	fmt.Fprintf(&b, " text=%q", truncateRunes(rec.Text, 200))
	if len(rec.Attachments) > 0 {
		parts := make([]string, 0, len(rec.Attachments))
		for _, att := range rec.Attachments {
			part := att.Type
			if att.Name != "" {
				part += ":" + truncateRunes(att.Name, 40)
			}
			if att.MIME != "" {
				part += "(" + att.MIME + ")"
			}
			if att.Size > 0 {
				part += fmt.Sprintf(" %dB", att.Size)
			}
			parts = append(parts, part)
		}
		b.WriteString(" attachments=[")
		b.WriteString(strings.Join(parts, ", "))
		b.WriteString("]")
	}
	return b.String()
}

// formatStats 渲染统计结果。
func formatStats(st historyStats, f statsFilter) string {
	var b strings.Builder
	fmt.Fprintf(&b, "消息统计（since=%s，top=%d）\n", f.Since.UTC().Format(time.RFC3339), f.Top)
	fmt.Fprintf(&b, "总计：%d 条", st.Total)
	if st.Total == 0 {
		return b.String()
	}
	if len(st.Days) > 0 {
		b.WriteString("\n按日（UTC）：")
		for _, row := range st.Days {
			fmt.Fprintf(&b, "\n  %s: %d", row.ID, row.Count)
		}
	}
	if len(st.Chats) > 0 {
		b.WriteString("\n会话 TOP：")
		for _, row := range st.Chats {
			fmt.Fprintf(&b, "\n  %s: %d", row.ID, row.Count)
		}
	}
	if len(st.Users) > 0 {
		b.WriteString("\n用户 TOP：")
		for _, row := range st.Users {
			fmt.Fprintf(&b, "\n  %s: %d", row.ID, row.Count)
		}
	}
	if f.Words {
		if len(st.Words) == 0 {
			b.WriteString("\n词频 TOP：没有可统计的词（全文为单字、停用词或非文本）。")
		} else {
			b.WriteString("\n词频 TOP（ASCII 单词 + 中文二字组）：")
			for _, row := range st.Words {
				fmt.Fprintf(&b, "\n  %s: %d", row.ID, row.Count)
			}
		}
	}
	return b.String()
}

func truncateRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	runes := []rune(s)
	return string(runes[:max]) + "…"
}

// replyChunks 按 3000 字节分片回复，尽量在换行处切分且不截断 UTF-8。
func replyChunks(c *engine.Context, text string) error {
	const max = 3000
	for len(text) > 0 {
		cut := len(text)
		if cut > max {
			cut = max
			for cut > 0 && !utf8.RuneStart(text[cut]) {
				cut--
			}
			if cut == 0 {
				// 非法 UTF-8 兜底：至少推进 max 字节，避免死循环。
				cut = max
			}
			if idx := strings.LastIndexByte(text[:cut], '\n'); idx > 0 {
				cut = idx
			}
		}
		chunk := strings.TrimRight(text[:cut], "\n")
		text = strings.TrimLeft(text[cut:], "\n")
		if chunk == "" {
			continue
		}
		if err := c.Reply(event.Segment{Type: event.SegmentText, Text: chunk}); err != nil {
			return err
		}
	}
	return nil
}
