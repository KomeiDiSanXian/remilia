package auditlog

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// logsUsage 是 /logs 与 /audit 的用法说明；参数错误时原样返回给用户。
const logsUsage = `用法：
/logs recent [n]      最近 n 条审计记录（默认 20，最多 100）
/logs search [user=<id>] [chat=<id>] [action=<name>] [kw=<text>] [since=<RFC3339|YYYY-MM-DD>] [until=<...>] [limit=<n>]
/logs user <id> [n]      按操作者查询
/logs action <name> [n]      按动作查询（如 permission.grant）
/logs stats [since=<...>]      按用户/动作/会话统计
/logs export [limit=<n>]      导出 JSONL 到插件数据目录
/audit tail [n]      等同 /logs recent
时间参数使用 UTC；until 为日期时包含当日。裸 /logs [n] 查看进程日志。`

// dayFormat 是日期参数的格式；统一使用 UTC。
const dayFormat = "2006-01-02"

// logSubcommands 报告 /logs 的审计子命令。
//
// 裸 /logs [n] 仍归 logviewer（进程日志）；logviewer 只匹配无参数或纯数字
// 参数，因此两个插件的 matcher 不会重复响应同一条命令。
func logSubcommands(name string) bool {
	switch strings.ToLower(name) {
	case "recent", "tail", "search", "user", "action", "stats", "export", "help":
		return true
	default:
		return false
	}
}

func (p *Plugin) registerCommands(pctx *plugin.Context) error {
	def := command.Definition{
		Name:        "logs",
		Usage:       "/logs <recent|search|user|action|stats|export|help> [...]",
		Summary:     "查询结构化审计日志",
		Description: "裸 /logs [n] 查看进程日志；带子命令时查询审计记录。",
		Category:    "管理",
		Permissions: []string{"admin"},
		Subcommands: []command.Subcommand{
			{Name: "recent", Usage: "/logs recent [n]", Summary: "最近 n 条"},
			{Name: "search", Usage: "/logs search [user=][chat=][action=][kw=][since=][until=][limit=]", Summary: "组合检索"},
			{Name: "user", Usage: "/logs user <id> [n]", Summary: "按操作者查询"},
			{Name: "action", Usage: "/logs action <name> [n]", Summary: "按动作查询"},
			{Name: "stats", Usage: "/logs stats [since=]", Summary: "统计"},
			{Name: "export", Usage: "/logs export [limit=]", Summary: "导出 JSONL"},
		},
	}
	rule := func(c *engine.Context) bool {
		args := c.Args()
		if len(args) == 0 {
			return false
		}
		return logSubcommands(args[0])
	}
	auditDef := command.Definition{
		Name:        "audit",
		Usage:       "/audit tail [n] | /audit <recent|search|user|action|stats|export> [...]",
		Summary:     "查看审计日志",
		Category:    "管理",
		Permissions: []string{"admin"},
		Subcommands: def.Subcommands,
	}
	denied := func(c *engine.Context) error {
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
	}
	if err := plugin.RegisterCommandWith(pctx, def, p.handleLogs, plugin.CommandOptions{
		Rules:    []engine.Rule{rule},
		Block:    true,
		OnDenied: denied,
	}, event.KindGroupMessage, event.KindPrivateMessage); err != nil {
		return err
	}
	return plugin.RegisterCommandWith(pctx, auditDef, p.handleAudit, plugin.CommandOptions{
		Block:    true,
		OnDenied: denied,
	}, event.KindGroupMessage, event.KindPrivateMessage)
}

func (p *Plugin) handleLogs(c *engine.Context) error {
	args := c.Args()
	if len(args) == 0 {
		return replyChunks(c, logsUsage)
	}
	return p.dispatch(c, args)
}

// handleAudit 处理 /audit：无参数或 tail 等价于 recent。
func (p *Plugin) handleAudit(c *engine.Context) error {
	args := c.Args()
	if len(args) == 0 {
		return p.recentCommand(c, defaultQueryLimit)
	}
	return p.dispatch(c, args)
}

func (p *Plugin) dispatch(c *engine.Context, args []string) error {
	switch strings.ToLower(args[0]) {
	case "recent", "tail":
		n, err := parseTailArgs(args[1:])
		if err != nil {
			return p.usageReply(c, err)
		}
		return p.recentCommand(c, n)
	case "search":
		f, err := parseSearchArgs(args[1:])
		if err != nil {
			return p.usageReply(c, err)
		}
		return p.searchCommand(c, f)
	case "user":
		id, n, err := parseIDLimitArgs("user", args[1:])
		if err != nil {
			return p.usageReply(c, err)
		}
		return p.byUserCommand(c, id, n)
	case "action":
		name, n, err := parseIDLimitArgs("action", args[1:])
		if err != nil {
			return p.usageReply(c, err)
		}
		return p.byActionCommand(c, name, n)
	case "stats":
		since, err := parseStatsArgs(args[1:])
		if err != nil {
			return p.usageReply(c, err)
		}
		return p.statsCommand(c, since)
	case "export":
		limit, err := parseExportArgs(args[1:])
		if err != nil {
			return p.usageReply(c, err)
		}
		return p.exportCommand(c, limit)
	case "help":
		return replyChunks(c, logsUsage)
	default:
		return p.usageReply(c, fmt.Errorf("未知子命令 %q", args[0]))
	}
}

func (p *Plugin) usageReply(c *engine.Context, cause error) error {
	return replyChunks(c, "参数错误："+cause.Error()+"\n"+logsUsage)
}

func (p *Plugin) recentCommand(c *engine.Context, n int) error {
	recs, err := p.Recent(c.Context(), n)
	if err != nil {
		return p.readError(c, err)
	}
	if len(recs) == 0 {
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "审计日志为空。"})
	}
	return p.replyRecords(c, recs)
}

func (p *Plugin) searchCommand(c *engine.Context, f Filter) error {
	recs, err := p.Search(c.Context(), f)
	if err != nil {
		return p.readError(c, err)
	}
	if len(recs) == 0 {
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "没有匹配的审计记录。"})
	}
	return p.replyRecords(c, recs)
}

func (p *Plugin) byUserCommand(c *engine.Context, userID string, n int) error {
	recs, err := p.ByUser(c.Context(), userID, n)
	if err != nil {
		return p.readError(c, err)
	}
	if len(recs) == 0 {
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "该用户暂无审计记录。"})
	}
	return p.replyRecords(c, recs)
}

func (p *Plugin) byActionCommand(c *engine.Context, action string, n int) error {
	recs, err := p.ByAction(c.Context(), action, n)
	if err != nil {
		return p.readError(c, err)
	}
	if len(recs) == 0 {
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "该动作暂无审计记录。"})
	}
	return p.replyRecords(c, recs)
}

func (p *Plugin) statsCommand(c *engine.Context, since time.Time) error {
	if since.IsZero() {
		since = retentionCutoff(p.now(), p.retention)
	}
	st, err := p.Stats(c.Context(), since)
	if err != nil {
		return p.readError(c, err)
	}
	return replyChunks(c, formatStats(st, since))
}

func (p *Plugin) exportCommand(c *engine.Context, limit int) error {
	path, count, err := p.Export(c.Context(), limit)
	if err != nil {
		return p.readError(c, err)
	}
	return c.Reply(event.Segment{
		Type: event.SegmentText,
		Text: fmt.Sprintf("已导出 %d 条审计记录：%s", count, path),
	})
}

func (p *Plugin) replyRecords(c *engine.Context, recs []Record) error {
	lines := make([]string, 0, len(recs))
	for _, rec := range recs {
		lines = append(lines, formatRecord(rec))
	}
	return replyChunks(c, strings.Join(lines, "\n"))
}

// readError 记录读取失败并返回可读提示，避免把存储错误直接抛给用户。
func (p *Plugin) readError(c *engine.Context, err error) error {
	if p.logger != nil {
		p.logger.Warn("auditlog: query failed", "backend", p.backend, "error", err)
	}
	return c.Reply(event.Segment{Type: event.SegmentText, Text: "读取审计日志失败：" + err.Error()})
}

// parseTailArgs 解析数量参数（已去掉子命令本身）。
func parseTailArgs(args []string) (int, error) {
	if len(args) > 1 {
		return 0, fmt.Errorf("只接受一个数量参数：%q", strings.Join(args, " "))
	}
	n := defaultQueryLimit
	if len(args) == 1 {
		parsed, err := strconv.Atoi(args[0])
		if err != nil || parsed <= 0 {
			return 0, fmt.Errorf("数量必须是正整数：%q", args[0])
		}
		n = parsed
	}
	if n > maxQueryLimit {
		n = maxQueryLimit
	}
	return n, nil
}

// parseIDLimitArgs 解析 <id> [n] 形式。
func parseIDLimitArgs(name string, args []string) (string, int, error) {
	if len(args) == 0 {
		return "", 0, fmt.Errorf("%s 需要 id 参数", name)
	}
	id := strings.TrimSpace(args[0])
	if id == "" {
		return "", 0, fmt.Errorf("%s 的 id 不能为空", name)
	}
	n := defaultQueryLimit
	if len(args) > 1 {
		parsed, err := strconv.Atoi(args[1])
		if err != nil || parsed <= 0 {
			return "", 0, fmt.Errorf("数量必须是正整数：%q", args[1])
		}
		n = parsed
	}
	if len(args) > 2 {
		return "", 0, fmt.Errorf("%s 只接受 id 和可选数量：%q", name, strings.Join(args, " "))
	}
	if n > maxQueryLimit {
		n = maxQueryLimit
	}
	return id, n, nil
}

// parseSearchArgs 解析 search 的 key=value 参数。
//
// 不使用 --flag 形式，避免聊天平台客户端吞掉 "-"；未知 key、空值、
// 非法数字或非法时间都返回错误，由调用方回用法。
func parseSearchArgs(args []string) (Filter, error) {
	f := Filter{Limit: defaultQueryLimit}
	for _, arg := range args {
		key, value, ok := strings.Cut(arg, "=")
		key = strings.ToLower(strings.TrimSpace(key))
		if !ok || key == "" {
			return f, fmt.Errorf("参数 %q 不是 key=value 形式", arg)
		}
		value = strings.TrimSpace(value)
		switch key {
		case "user", "chat", "action", "kw":
			if value == "" {
				return f, fmt.Errorf("参数 %s 不能为空", key)
			}
			switch key {
			case "user":
				f.UserID = value
			case "chat":
				f.ChatID = value
			case "action":
				f.Action = value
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

// parseStatsArgs 解析 stats 的 since 参数。
func parseStatsArgs(args []string) (time.Time, error) {
	var since time.Time
	for _, arg := range args {
		key, value, ok := strings.Cut(arg, "=")
		key = strings.ToLower(strings.TrimSpace(key))
		if !ok || key != "since" {
			return time.Time{}, fmt.Errorf("stats 只接受 since=<RFC3339|YYYY-MM-DD>：%q", arg)
		}
		t, err := parseTimeValue(strings.TrimSpace(value), false)
		if err != nil {
			return time.Time{}, err
		}
		since = t
	}
	return since, nil
}

// parseExportArgs 解析导出上限：limit=<n> 或裸数字；0 表示默认上限。
func parseExportArgs(args []string) (int, error) {
	if len(args) > 1 {
		return 0, fmt.Errorf("export 只接受一个 limit 参数：%q", strings.Join(args, " "))
	}
	if len(args) == 0 {
		return 0, nil
	}
	raw := strings.TrimSpace(args[0])
	raw = strings.TrimPrefix(strings.ToLower(raw), "limit=")
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("limit 必须是正整数：%q", args[0])
	}
	if n > maxExportLimit {
		n = maxExportLimit
	}
	return n, nil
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
func formatRecord(rec Record) string {
	var b strings.Builder
	b.WriteString(rec.Time.UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, " user=%s chat=%s action=%s", rec.UserID, rec.ChatID, rec.Action)
	if rec.Content != "" {
		fmt.Fprintf(&b, " content=%q", truncateRunes(rec.Content, 200))
	}
	if len(rec.Meta) > 0 {
		if raw, err := jsonx.Marshal(rec.Meta); err == nil {
			b.WriteString(" meta=")
			b.Write(raw)
		}
	}
	return b.String()
}

// formatStats 渲染统计结果。
func formatStats(st Stats, since time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "审计统计（since=%s）\n", since.UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "总计：%d 条", st.Total)
	if st.Total == 0 {
		return b.String()
	}
	writeCounts := func(title string, rows []Count) {
		if len(rows) == 0 {
			return
		}
		b.WriteString("\n" + title + "：")
		for _, row := range rows {
			fmt.Fprintf(&b, "\n  %s: %d", row.ID, row.Count)
		}
	}
	writeCounts("用户 TOP", st.Users)
	writeCounts("动作 TOP", st.Actions)
	writeCounts("会话 TOP", st.Chats)
	return b.String()
}

func truncateRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	runes := []rune(s)
	return string(runes[:max]) + "…"
}

// writeJSONL 把记录逐行写入 w。
func writeJSONL(w io.Writer, recs []Record) error {
	for _, rec := range recs {
		raw, err := jsonx.Marshal(rec)
		if err != nil {
			return fmt.Errorf("auditlog: marshal record: %w", err)
		}
		raw = append(raw, '\n')
		if _, err := w.Write(raw); err != nil {
			return err
		}
	}
	return nil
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
