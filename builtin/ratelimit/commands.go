package ratelimit

import (
	"fmt"
	"maps"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

const rlUsage = `用法：
/rl status [user]              查看封禁状态、全局限额与当前窗口
/rl bans                       列出当前封禁
/rl unban <user>               解除封禁
/rl reset [user]               清空窗口计数与违规计数（不带 user 时重置本会话）
/rl limit [<command> <n|off>]  查看/设置命令限额（off 表示关闭独立限额）
/rl stats                      查看自启动以来的允许/拦截/封禁统计
日志检索：/logs recent|search|user|action|stats（auditlog）
消息统计：/msglog stats [since=...] [top=N] [words=1]（messagelog）`

func (p *Plugin) registerCommands() {
	def := command.Definition{
		Name:    "rl",
		Aliases: []string{"ratelimit"},
		Usage:   "/rl status [user] | bans | unban <user> | reset [user] | limit <command> <n|off> | stats",
		Summary: "速率限制与封禁管理",
		Description: "按用户/命令维护 1 分钟滑动窗口；超限消息被拦截，" +
			"累计违规达到阈值后自动封禁。封禁与命令限额持久化到 state。",
		Category:    "管理",
		Permissions: []string{"admin"},
		Subcommands: []command.Subcommand{
			{Name: "status", Usage: "/rl status [user]", Summary: "查看封禁状态与当前窗口"},
			{Name: "bans", Summary: "列出当前封禁"},
			{Name: "unban", Usage: "/rl unban <user>", Summary: "解除封禁"},
			{Name: "reset", Usage: "/rl reset [user]", Summary: "清空窗口与违规计数"},
			{Name: "limit", Usage: "/rl limit <command> <n|off>", Summary: "查看或设置命令限额"},
			{Name: "stats", Summary: "查看累计统计"},
		},
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		p.engine.OnDefinition(kind, def).
			ID("ratelimit/cmd/" + string(kind)).
			OnDenied(func(c *engine.Context) error {
				return replyText(c, "权限不足：需要 admin 权限。")
			}).
			Handle(p.handleCommand)
	}
}

func (p *Plugin) handleCommand(c *engine.Context) error {
	args := c.Args()
	if len(args) == 0 {
		return replyText(c, rlUsage)
	}
	switch strings.ToLower(args[0]) {
	case "status":
		return p.statusCommand(c, args[1:])
	case "bans":
		if len(args) > 1 {
			return p.usageError(c, "bans 不接受参数")
		}
		return p.bansCommand(c)
	case "unban":
		if len(args) != 2 {
			return p.usageError(c, "unban 需要一个用户 ID")
		}
		return p.unbanCommand(c, args[1])
	case "reset":
		if len(args) > 2 {
			return p.usageError(c, "reset 最多接受一个用户 ID")
		}
		return p.resetCommand(c, args[1:])
	case "limit":
		return p.limitCommand(c, args[1:])
	case "stats":
		if len(args) > 1 {
			return p.usageError(c, "stats 不接受参数")
		}
		return p.statsCommand(c)
	case "help":
		return replyText(c, rlUsage)
	default:
		return p.usageError(c, fmt.Sprintf("未知子命令 %q", args[0]))
	}
}

func (p *Plugin) usageError(c *engine.Context, cause string) error {
	return replyText(c, "参数错误："+cause+"\n"+rlUsage)
}

func (p *Plugin) statusCommand(c *engine.Context, args []string) error {
	target := c.Event().Sender.ID
	if len(args) > 1 {
		return p.usageError(c, "status 最多接受一个用户 ID")
	}
	if len(args) == 1 {
		target = strings.TrimSpace(args[0])
		if target == "" {
			return p.usageError(c, "用户 ID 不能为空")
		}
	}
	p.purgeExpired(c.Context())
	now := p.nowValue()

	type cmdWindow struct {
		name   string
		count  int
		limit  int
		source string
	}
	var commandWindows []cmdWindow
	p.mu.Lock()
	ban, banned := p.bans[target]
	banCopy := banRecord{}
	if banned {
		banCopy = *copyBan(ban)
	}
	chatID := c.Event().Chat.ID
	chatKey := chatID + "\x00" + target
	userWindow := windowCount(p.windows[chatKey], now)
	prefix := chatKey + "\x00"
	for key, times := range p.cmdWindows {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		name := strings.TrimPrefix(key, prefix)
		if name == "" {
			continue
		}
		limit, source := p.commandLimitLocked(name)
		commandWindows = append(commandWindows, cmdWindow{
			name:   name,
			count:  windowCount(times, now),
			limit:  limit,
			source: source,
		})
	}
	perMinute := p.cfg.perMinute
	configLimits := make(map[string]int, len(p.cfg.perCommand))
	maps.Copy(configLimits, p.cfg.perCommand)
	persisted := make(map[string]limitRecord, len(p.limits))
	maps.Copy(persisted, p.limits)
	p.mu.Unlock()

	sort.Slice(commandWindows, func(i, j int) bool { return commandWindows[i].name < commandWindows[j].name })

	var b strings.Builder
	fmt.Fprintf(&b, "用户：%s\n", target)
	if banned {
		fmt.Fprintf(&b, "封禁：%s", banCopy.describe(now))
		if banCopy.Reason != "" {
			fmt.Fprintf(&b, "（原因：%s", banCopy.Reason)
			if banCopy.By != "" {
				fmt.Fprintf(&b, "，操作者：%s", banCopy.By)
			}
			if banCopy.Violations > 0 {
				fmt.Fprintf(&b, "，违规：%d", banCopy.Violations)
			}
			b.WriteString("）")
		} else if banCopy.By != "" {
			fmt.Fprintf(&b, "（操作者：%s）", banCopy.By)
		}
		b.WriteString("\n")
	} else {
		b.WriteString("封禁：无\n")
	}
	fmt.Fprintf(&b, "全局限额：%d 条/分钟\n", perMinute)
	fmt.Fprintf(&b, "本会话窗口：%d/%d\n", userWindow, perMinute)
	if len(commandWindows) > 0 {
		b.WriteString("本会话命令窗口：\n")
		for _, row := range commandWindows {
			if row.limit <= 0 {
				fmt.Fprintf(&b, "  %s: %d/无独立限额（%s）\n", row.name, row.count, row.source)
				continue
			}
			fmt.Fprintf(&b, "  %s: %d/%d（%s）\n", row.name, row.count, row.limit, row.source)
		}
	}
	if len(configLimits) > 0 {
		fmt.Fprintf(&b, "配置命令限额：%s\n", formatLimits(configLimits))
	}
	if len(persisted) > 0 {
		fmt.Fprintf(&b, "持久化命令限额：%s\n", formatPersistedLimits(persisted))
	}
	return replyText(c, strings.TrimRight(b.String(), "\n"))
}

func (p *Plugin) bansCommand(c *engine.Context) error {
	p.purgeExpired(c.Context())
	now := p.nowValue()
	p.mu.Lock()
	users := make([]string, 0, len(p.bans))
	records := make(map[string]banRecord, len(p.bans))
	for user, rec := range p.bans {
		users = append(users, user)
		records[user] = *copyBan(rec)
	}
	p.mu.Unlock()
	sort.Strings(users)
	if len(users) == 0 {
		return replyText(c, "当前没有封禁记录。")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "当前封禁（%d）：", len(users))
	for _, user := range users {
		rec := records[user]
		fmt.Fprintf(&b, "\n  %s %s", user, rec.describe(now))
		if rec.Reason != "" {
			fmt.Fprintf(&b, "，原因：%s", rec.Reason)
		}
		if rec.By != "" {
			fmt.Fprintf(&b, "，操作者：%s", rec.By)
		}
		if rec.Violations > 0 {
			fmt.Fprintf(&b, "，违规：%d", rec.Violations)
		}
	}
	return replyText(c, b.String())
}

func (p *Plugin) unbanCommand(c *engine.Context, rawUser string) error {
	user := strings.TrimSpace(rawUser)
	if user == "" {
		return p.usageError(c, "用户 ID 不能为空")
	}
	// #547：先持久化删除成功，再更新内存封禁表；Delete 失败时内存与持久化
	// 记录都保持封禁状态。整个过程持有 p.mu，与自动封禁/过期清理的写入顺序一致。
	p.mu.Lock()
	_, existed := p.bans[user]
	if err := p.store.Delete(c.Context(), namespace, "ban:"+user); err != nil {
		p.mu.Unlock()
		return replyText(c, "解除封禁失败："+err.Error())
	}
	delete(p.bans, user)
	p.mu.Unlock()
	if !existed {
		return replyText(c, "用户 "+user+" 当前未被封禁。")
	}
	p.auditCommand(c, "ratelimit.unban", map[string]any{"target": user})
	return replyText(c, "已解除用户 "+user+" 的封禁。")
}

func (p *Plugin) resetCommand(c *engine.Context, args []string) error {
	target := ""
	if len(args) == 1 {
		target = strings.TrimSpace(args[0])
		if target == "" {
			return p.usageError(c, "用户 ID 不能为空")
		}
	}
	chatID := c.Event().Chat.ID
	removed := 0
	p.mu.Lock()
	if target != "" {
		for key := range p.windows {
			parts := strings.Split(key, "\x00")
			if len(parts) == 2 && parts[1] == target {
				delete(p.windows, key)
				removed++
			}
		}
		for key := range p.cmdWindows {
			parts := strings.Split(key, "\x00")
			if len(parts) >= 2 && parts[1] == target {
				delete(p.cmdWindows, key)
				removed++
			}
		}
		delete(p.violations, target)
		for key := range p.warned {
			if key == "ban:"+target || strings.HasSuffix(key, "\x00"+target) {
				delete(p.warned, key)
			}
		}
	} else {
		prefix := chatID + "\x00"
		users := make(map[string]struct{})
		for key := range p.windows {
			if !strings.HasPrefix(key, prefix) {
				continue
			}
			parts := strings.Split(key, "\x00")
			if len(parts) == 2 {
				users[parts[1]] = struct{}{}
			}
			delete(p.windows, key)
			removed++
		}
		for key := range p.cmdWindows {
			if !strings.HasPrefix(key, prefix) {
				continue
			}
			parts := strings.Split(key, "\x00")
			if len(parts) >= 2 {
				users[parts[1]] = struct{}{}
			}
			delete(p.cmdWindows, key)
			removed++
		}
		for user := range users {
			delete(p.violations, user)
		}
		for key := range p.warned {
			if strings.HasPrefix(key, "limit:"+prefix) {
				delete(p.warned, key)
			}
		}
	}
	p.mu.Unlock()

	meta := map[string]any{"windows": removed}
	if target != "" {
		meta["target"] = target
	} else {
		meta["chat"] = chatID
	}
	p.auditCommand(c, "ratelimit.reset", meta)
	if target != "" {
		return replyText(c, fmt.Sprintf("已重置用户 %s 的窗口计数与违规计数（%d 个窗口）。", target, removed))
	}
	return replyText(c, fmt.Sprintf("已重置本会话的窗口计数与违规计数（%d 个窗口）。", removed))
}

func (p *Plugin) limitCommand(c *engine.Context, args []string) error {
	if len(args) == 0 {
		return p.listLimits(c)
	}
	if len(args) != 2 {
		return p.usageError(c, "limit 需要 <command> <n|off>")
	}
	name := normalizeCommand(args[0])
	if name == "" {
		return p.usageError(c, "命令名不能为空")
	}
	raw := strings.ToLower(strings.TrimSpace(args[1]))
	limit := 0
	if raw != "off" && raw != "0" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			return p.usageError(c, "限额必须是正整数或 off")
		}
		limit = n
	}
	rec := limitRecord{Command: name, Limit: limit, By: c.Event().Sender.ID, At: p.nowValue().UTC()}
	rawJSON, err := jsonx.Marshal(rec)
	if err != nil {
		return replyText(c, "保存命令限额失败："+err.Error())
	}
	if err := p.store.Put(c.Context(), namespace, "limit:"+name, rawJSON); err != nil {
		return replyText(c, "保存命令限额失败："+err.Error())
	}
	p.mu.Lock()
	p.limits[name] = rec
	p.mu.Unlock()
	p.auditCommand(c, "ratelimit.limit", map[string]any{"command": name, "limit": limit})
	if limit == 0 {
		return replyText(c, "已关闭命令 "+name+" 的独立限额（仍受 per_minute 限制）。")
	}
	return replyText(c, fmt.Sprintf("已将命令 %s 的限额设为每分钟 %d 条。", name, limit))
}

func (p *Plugin) listLimits(c *engine.Context) error {
	p.mu.Lock()
	configLimits := make(map[string]int, len(p.cfg.perCommand))
	maps.Copy(configLimits, p.cfg.perCommand)
	persisted := make(map[string]limitRecord, len(p.limits))
	maps.Copy(persisted, p.limits)
	perMinute := p.cfg.perMinute
	p.mu.Unlock()

	var b strings.Builder
	fmt.Fprintf(&b, "默认限额：%d 条/分钟。", perMinute)
	if len(configLimits) == 0 && len(persisted) == 0 {
		b.WriteString("\n没有命令限额覆盖。")
	}
	if len(configLimits) > 0 {
		fmt.Fprintf(&b, "\n配置命令限额：%s", formatLimits(configLimits))
	}
	if len(persisted) > 0 {
		fmt.Fprintf(&b, "\n持久化命令限额：%s", formatPersistedLimits(persisted))
	}
	fmt.Fprintf(&b, "\n用法：/rl limit <command> <n|off>")
	return replyText(c, b.String())
}

func (p *Plugin) statsCommand(c *engine.Context) error {
	allowed, blocked, banned := p.Stats()
	p.purgeExpired(c.Context())
	p.mu.Lock()
	activeBans := len(p.bans)
	perMinute := p.cfg.perMinute
	banAfter := p.cfg.banAfter
	banDuration := p.cfg.banDuration
	warn := p.cfg.warn
	startedAt := p.startedAt
	p.mu.Unlock()

	var b strings.Builder
	fmt.Fprintf(&b, "速率限制统计（自 %s 起）\n", startedAt.Format(time.RFC3339))
	fmt.Fprintf(&b, "允许：%d\n拦截：%d\n自动封禁：%d 次\n当前封禁：%d",
		allowed, blocked, banned, activeBans)
	fmt.Fprintf(&b, "\n限额：%d 条/分钟", perMinute)
	if banAfter > 0 {
		if banDuration > 0 {
			fmt.Fprintf(&b, "；自动封禁：%d 次违规 / %s", banAfter, banDuration)
		} else {
			fmt.Fprintf(&b, "；自动封禁：%d 次违规 / 永久", banAfter)
		}
	} else {
		b.WriteString("；自动封禁：关闭")
	}
	fmt.Fprintf(&b, "；提示：%s", map[bool]string{true: "开", false: "关"}[warn])
	b.WriteString("\n日志检索：/logs recent|search|user|action|stats（auditlog）")
	b.WriteString("\n消息统计：/msglog stats [since=...] [top=N] [words=1]（messagelog）")
	return replyText(c, b.String())
}

func formatLimits(limits map[string]int) string {
	names := make([]string, 0, len(limits))
	for name := range limits {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, name+"="+formatLimit(limits[name]))
	}
	return strings.Join(parts, "，")
}

func formatPersistedLimits(limits map[string]limitRecord) string {
	names := make([]string, 0, len(limits))
	for name := range limits {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, name+"="+formatLimit(limits[name].Limit))
	}
	return strings.Join(parts, "，")
}

func formatLimit(limit int) string {
	if limit <= 0 {
		return "off"
	}
	return strconv.Itoa(limit)
}

func replyText(c *engine.Context, text string) error {
	return c.Reply(event.Segment{Type: event.SegmentText, Text: text})
}

func (p *Plugin) auditCommand(c *engine.Context, action string, meta map[string]any) {
	if p.audit == nil {
		return
	}
	p.audit(plugin.AuditRecord{
		UserID:  c.Event().Sender.ID,
		ChatID:  c.Event().Chat.ID,
		Action:  action,
		Content: event.Content(c.Event()),
		Meta:    meta,
	})
}
