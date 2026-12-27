// Package moderation 提供禁言/踢人/警告/查警告/清屏等管理命令。
package moderation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	// warnNamespace 是警告记录的 state 命名空间。
	warnNamespace = "moderation"
	// maxWarnings 是每个用户保留的警告条数上限，超出后丢弃最早的记录。
	maxWarnings = 100
	// warningsShown 是 /warnings 单次展示的最近记录条数。
	warningsShown = 5
	// warnReasonWidth 是回复中单条警告原因的最大字符数，避免超长输出。
	warnReasonWidth = 80
	// defaultWarnReason 是 /warn 未提供原因时的占位文本。
	defaultWarnReason = "未提供原因"
	// trackCapacity 是每个会话保留的最近消息条数。
	trackCapacity = 500
	// trackChats 限制同时记录消息的会话数，避免长期运行后无界增长。
	trackChats = 1024
	// maxClean 是 /clean 单次允许撤回的最大条数。
	maxClean = 100
)

// warning 是一条持久化的警告记录。
type warning struct {
	ID       string    `json:"id"`
	Reason   string    `json:"reason"`
	Operator string    `json:"operator"`
	Time     time.Time `json:"time"`
}

// trackedMessage 是 /clean 可用的最近消息索引项。
type trackedMessage struct {
	NativeID string
	Sender   string
	At       time.Time
}

// chatRing 是单个会话的定长消息环。
type chatRing struct {
	items []trackedMessage
	next  int
	last  time.Time
}

func (r *chatRing) push(m trackedMessage, now time.Time) {
	r.last = now
	if len(r.items) < trackCapacity {
		r.items = append(r.items, m)
		return
	}
	r.items[r.next] = m
	r.next++
	if r.next == len(r.items) {
		r.next = 0
	}
}

// recent 按从新到旧返回当前索引中的消息。
func (r *chatRing) recent() []trackedMessage {
	out := make([]trackedMessage, 0, len(r.items))
	if len(r.items) < trackCapacity {
		for _, v := range slices.Backward(r.items) {
			out = append(out, v)
		}
		return out
	}
	for i := 0; i < len(r.items); i++ {
		idx := r.next - 1 - i
		if idx < 0 {
			idx += len(r.items)
		}
		out = append(out, r.items[idx])
	}
	return out
}

// forget 从索引中移除已请求撤回的消息，避免重复 /clean 再次撤回同一条消息。
func (r *chatRing) forget(ids map[string]bool) {
	if len(ids) == 0 || len(r.items) == 0 {
		return
	}
	ordered := r.recent()
	kept := make([]trackedMessage, 0, len(ordered))
	for _, m := range ordered {
		if !ids[m.NativeID] {
			kept = append(kept, m)
		}
	}
	// 按从旧到新写回，保持环绕索引的既有语义。
	r.items = r.items[:0]
	for _, k := range slices.Backward(kept) {
		r.items = append(r.items, k)
	}
	r.next = 0
}

// Plugin 是管理命令插件。
type Plugin struct {
	engine      *engine.Engine
	store       state.Store
	defaultMute time.Duration
	maxMute     time.Duration
	// resolver 是跨平台身份解析器（#234）；nil 表示 identity 未启用。
	resolver identity.Resolver
	// subjectStore 是租户级共享存储：usr_ 主体的警告写这里，跨账号可见。
	subjectStore state.Store

	// warnMu 串行化警告记录的读改写。
	warnMu sync.Mutex
	// trackMu 保护 rings；与 warnMu 分开，避免警告落盘阻塞消息索引。
	trackMu sync.Mutex
	rings   map[string]*chatRing
}

// Config 是 plugins.moderation 的类型化配置，同时作为 ConfigSchema 的唯一来源。
type Config struct {
	DefaultMute time.Duration `yaml:"default_mute" plugin:"default=10m;description=未指定时长时的默认禁言时长"`
	MaxMute     time.Duration `yaml:"max_mute" plugin:"default=1h;description=单次禁言允许的最大时长"`
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:      "v2",
			Name:            "moderation",
			Version:         "2.2.0",
			Description:     "禁言/踢人/警告/清屏（/mute、/kick、/warn、/warnings、/clean）",
			Scope:           plugin.ScopeAccount,
			Source:          plugin.SourceBuiltin,
			Isolation:       plugin.IsolationInProc,
			StateNamespaces: []string{"moderation"},
		},
		ConfigSchema: plugin.MustSchemaFor[Config](),
		Setup:        setup,
	}
}

func setup(pctx *plugin.Context) (any, error) {
	if pctx.Engine == nil {
		return nil, fmt.Errorf("moderation: engine is required")
	}
	cfg, err := plugin.DecodeConfig[Config](pctx.Config)
	if err != nil {
		return nil, fmt.Errorf("moderation: %w", err)
	}
	st := pctx.State
	if st == nil {
		st = state.NewMemory()
	}
	defaultMute := 10 * time.Minute
	if cfg.DefaultMute > 0 {
		defaultMute = cfg.DefaultMute
	}
	maxMute := time.Hour
	if cfg.MaxMute > 0 {
		maxMute = cfg.MaxMute
	}
	p := &Plugin{
		engine:      pctx.Engine,
		store:       st,
		defaultMute: defaultMute,
		maxMute:     maxMute,
		rings:       make(map[string]*chatRing),
	}
	if resolver, ok := plugin.OptionalService[identity.Resolver](pctx, "identity"); ok {
		p.resolver = resolver
	}
	if manager, ok := plugin.OptionalService[identity.Manager](pctx, "identity"); ok && manager.Enabled() && pctx.Account != nil {
		p.subjectStore, _ = manager.SharedStore(pctx.Account.Tenant)
	}
	p.register()
	return p, nil
}

func (p *Plugin) register() {
	// #217：禁言/踢人/警告属于当前会话内的管理操作，只需 chat-admin；
	// 账号级 admin 同样满足 chat-admin，但群角色不会再获得账号级权限。
	mute := command.Definition{
		Name:        "mute",
		Aliases:     []string{"ban"},
		Usage:       "/mute <user|@mention> [duration]",
		Summary:     "禁言成员",
		Category:    "管理",
		Permissions: []string{"chat-admin"},
	}
	kick := command.Definition{
		Name:        "kick",
		Usage:       "/kick <user|@mention> [reason] [--ban]",
		Summary:     "移出群聊（--ban 同时封禁）",
		Category:    "管理",
		Permissions: []string{"chat-admin"},
	}
	warn := command.Definition{
		Name:        "warn",
		Usage:       "/warn <user|@mention> [reason]",
		Summary:     "警告成员",
		Category:    "管理",
		Permissions: []string{"chat-admin"},
	}
	warnings := command.Definition{
		Name:        "warnings",
		Usage:       "/warnings [user|@mention]",
		Summary:     "查看警告记录",
		Description: "不带参数时查看自己的警告；查询他人需要群管理员（chat-admin）权限。",
		Category:    "管理",
		Permissions: []string{"user"},
	}
	// 查询他人警告属于管理操作：单独注册一个隐藏 matcher，避免把 chat-admin
	// 追加到公开定义后变成“满足任一权限即可”（权限是 OR 语义）。
	warningsTarget := warnings
	warningsTarget.Hidden = true
	warningsTarget.Permissions = []string{"chat-admin"}
	clean := command.Definition{
		Name:        "clean",
		Usage:       "/clean <数量> [用户]",
		Summary:     "撤回最近的群消息",
		Category:    "管理",
		Permissions: []string{"chat-admin"},
	}
	for _, kind := range []event.Kind{event.KindGroupMessage} {
		m := p.engine.OnDefinition(kind, mute).ID("moderation/mute/" + string(kind))
		m.OnDenied(deny).Handle(p.handleMute)
		k := p.engine.OnDefinition(kind, kick).ID("moderation/kick/" + string(kind))
		k.OnDenied(deny).Handle(p.handleKick)
		w := p.engine.OnDefinition(kind, warn).ID("moderation/warn/" + string(kind))
		w.OnDenied(deny).Handle(p.handleWarn)
		own := p.engine.OnDefinition(kind, warnings, noTargetRule).ID("moderation/warnings/self/" + string(kind))
		own.Handle(p.handleWarningsSelf)
		target := p.engine.OnDefinition(kind, warningsTarget, hasTargetRule).ID("moderation/warnings/target/" + string(kind))
		target.OnDenied(deny).Handle(p.handleWarningsTarget)
		cl := p.engine.OnDefinition(kind, clean).ID("moderation/clean/" + string(kind))
		cl.OnDenied(deny).Handle(p.handleClean)
	}
	// /clean 依赖最近消息索引；用低 priority 先于 ACL/命令处理记录消息，
	// 这样被 ACL 拦截的成员消息也能进入撤回索引（命令事件自身会被跳过）。
	p.engine.On(event.KindGroupMessage).
		ID("moderation/track/group_message").
		Priority(-3000).
		Handle(p.track)
}

// noTargetRule 匹配没有指定成员的调用（/warnings 查看自己的记录）。
func noTargetRule(c *engine.Context) bool {
	target, _ := targetOf(c)
	return target == ""
}

// hasTargetRule 匹配指定了成员的调用（/warnings <user>）。
func hasTargetRule(c *engine.Context) bool {
	target, _ := targetOf(c)
	return target != ""
}

func deny(c *engine.Context) error {
	return reply(c, "权限不足：需要群管理员（chat-admin）权限。")
}

func reply(c *engine.Context, text string) error {
	return c.Reply(event.Segment{Type: event.SegmentText, Text: text})
}

func (p *Plugin) handleMute(c *engine.Context) error {
	target, rest := targetOf(c)
	if target == "" {
		return reply(c, "请指定成员（@ 或 ID）。")
	}
	if c.Event().Platform == "telegram" && !numericUserID(target) {
		// #373：Telegram 的 @username mention 没有数值 ID，不能作为 user_id
		// 发给平台；直接给出可操作的回复而不是产生非法请求。
		return reply(c, "Telegram 无法用 @用户名 执行禁言，请使用数字用户 ID 或 text_mention 艾特目标成员。")
	}
	d := p.defaultMute
	if len(rest) > 0 {
		if parsed, err := time.ParseDuration(rest[0]); err == nil && parsed > 0 {
			d = parsed
		}
	}
	if p.maxMute > 0 && d > p.maxMute {
		d = p.maxMute
	}
	if err := c.EmitToTarget(c.Event().Chat, target, effect.ActionMute, effect.Message{Duration: d}); err != nil {
		return err
	}
	return reply(c, fmt.Sprintf("已禁言 %s %s。", target, d))
}

func (p *Plugin) handleKick(c *engine.Context) error {
	target, _ := targetOf(c)
	if target == "" {
		return reply(c, "请指定成员（@ 或 ID）。")
	}
	if c.Event().Platform == "telegram" && !numericUserID(target) {
		return reply(c, "Telegram 无法用 @用户名 执行踢出，请使用数字用户 ID 或 text_mention 艾特目标成员。")
	}
	ban := c.BoolFlag("ban")
	if err := c.EmitToTarget(c.Event().Chat, target, effect.ActionKick, effect.Message{Ban: ban}); err != nil {
		return err
	}
	if ban {
		// 平台不支持封禁时适配器会退化为普通踢出，这里仍按请求语义回复。
		return reply(c, "已移出并封禁 "+target+"。")
	}
	return reply(c, "已移出 "+target+"。")
}

func (p *Plugin) handleWarn(c *engine.Context) error {
	target, rest := targetOf(c)
	if target == "" {
		return reply(c, "请指定成员（@ 或 ID）。")
	}
	reason := strings.TrimSpace(strings.Join(rest, " "))
	if reason == "" {
		reason = defaultWarnReason
	}
	subject := p.subjectFor(c, target)
	total, err := p.addWarning(c.Context(), c.Event().Chat.ID, subject, c.Event().Sender.ID, reason)
	if err != nil {
		return fmt.Errorf("moderation: save warning: %w", err)
	}
	return reply(c, fmt.Sprintf("已警告 %s（累计 %d 条警告）。原因：%s", target, total, reason))
}

func (p *Plugin) handleWarningsSelf(c *engine.Context) error {
	keys := p.warningKeys(c, c.Event().Sender.ID)
	return p.replyWarnings(c, keys, "你")
}

func (p *Plugin) handleWarningsTarget(c *engine.Context) error {
	target, _ := targetOf(c)
	if target == "" {
		return reply(c, "请指定成员（@ 或 ID）。")
	}
	return p.replyWarnings(c, p.warningKeys(c, target), target)
}

// subjectFor 把当前账号内的平台 UID 解析成跨平台主体（#234）。
//
// identity 未启用或 UID 未关联时返回原 UID；警告仍然按 chat 隔离。
func (p *Plugin) subjectFor(c *engine.Context, uid string) string {
	if p.resolver == nil || uid == "" {
		return uid
	}
	if subject, ok := p.resolver.ResolveUser(c.Context(), c.Event().AccountRef(), uid); ok && subject != "" {
		return subject
	}
	return uid
}

// warningKeys 返回要读取的警告键：主体键 + 原始 UID 键。
//
// 原始 UID 键用于兼容启用 identity 之前写入的警告；关联后新警告写主体键，
// 因此两个键合并展示、按 ID 去重。
func (p *Plugin) warningKeys(c *engine.Context, uid string) []string {
	raw := uid
	subject := p.subjectFor(c, raw)
	if subject == raw {
		return []string{raw}
	}
	return []string{subject, raw}
}

func (p *Plugin) replyWarnings(c *engine.Context, keys []string, who string) error {
	records, err := p.readMergedWarnings(c.Context(), c.Event().Chat.ID, keys)
	if err != nil {
		return fmt.Errorf("moderation: load warnings: %w", err)
	}
	return reply(c, formatWarnings(who, records))
}

func (p *Plugin) handleClean(c *engine.Context) error {
	args := c.Args()
	if len(args) == 0 {
		return reply(c, "用法：/clean <数量> [用户]（单次最多 100 条）。")
	}
	asked, err := strconv.Atoi(args[0])
	if err != nil || asked <= 0 {
		return reply(c, "数量必须是 1-100 之间的整数。")
	}
	requested := asked
	capped := false
	if requested > maxClean {
		requested = maxClean
		capped = true
	}
	target, err := cleanTarget(c, args[1:])
	if err != nil {
		return reply(c, err.Error())
	}
	tracked := p.recentMessages(c.Event().Chat.ID)
	if len(tracked) == 0 {
		return reply(c, "暂无可撤回消息：我只记录最近收到的群消息，无法撤回更早的历史消息。")
	}

	emitted := 0
	deleted := make([]string, 0, requested)
	for _, m := range tracked {
		if target != "" && m.Sender != target {
			continue
		}
		if emitted >= requested {
			break
		}
		if err := c.Emit(effect.ActionDelete, effect.Message{MessageID: m.NativeID}); err != nil {
			return err
		}
		deleted = append(deleted, m.NativeID)
		emitted++
	}
	p.forgetMessages(c.Event().Chat.ID, deleted)
	if emitted == 0 {
		return reply(c, "没有找到 "+target+" 最近可撤回的消息。")
	}
	text := fmt.Sprintf("已请求撤回 %d 条，实际发出 %d 条撤回。", requested, emitted)
	if target != "" {
		text += "（仅限 " + target + "）"
	}
	if emitted < requested {
		text += "（可用记录不足）"
	}
	if capped {
		text += fmt.Sprintf("（请求 %d 条，单次上限 %d 条）", asked, maxClean)
	}
	return reply(c, text)
}

// track 记录最近的群消息，供 /clean 使用。
//
// 只保存平台消息 ID/发送者/时间，不保存正文；跳过机器人自身消息和管理命令，
// 避免 /clean 尝试撤回自己的命令回复。
func (p *Plugin) track(c *engine.Context) error {
	ev := c.Event()
	if ev.Sender.IsSelf || ev.NativeID == "" {
		return nil
	}
	if isModerationCommand(event.Content(ev)) {
		return nil
	}
	now := time.Now()
	p.trackMu.Lock()
	defer p.trackMu.Unlock()
	ring := p.rings[ev.Chat.ID]
	if ring == nil {
		if len(p.rings) >= trackChats {
			p.evictOldestLocked()
		}
		ring = &chatRing{}
		p.rings[ev.Chat.ID] = ring
	}
	ring.push(trackedMessage{NativeID: ev.NativeID, Sender: ev.Sender.ID, At: now}, now)
	return nil
}

// recentMessages 返回某个会话的最近消息（从新到旧）。
func (p *Plugin) recentMessages(chatID string) []trackedMessage {
	p.trackMu.Lock()
	defer p.trackMu.Unlock()
	ring := p.rings[chatID]
	if ring == nil {
		return nil
	}
	return ring.recent()
}

// forgetMessages 从索引中移除已发出撤回的消息。
func (p *Plugin) forgetMessages(chatID string, ids []string) {
	if len(ids) == 0 {
		return
	}
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	p.trackMu.Lock()
	defer p.trackMu.Unlock()
	ring := p.rings[chatID]
	if ring == nil {
		return
	}
	ring.forget(set)
	if len(ring.items) == 0 {
		delete(p.rings, chatID)
	}
}

// evictOldestLocked 丢弃最久未活跃的会话索引；调用方必须持有 trackMu。
func (p *Plugin) evictOldestLocked() {
	oldestID := ""
	var oldest time.Time
	for id, ring := range p.rings {
		if oldestID == "" || ring.last.Before(oldest) {
			oldestID, oldest = id, ring.last
		}
	}
	delete(p.rings, oldestID)
}

// isModerationCommand 判断正文是否为本插件的管理命令。
func isModerationCommand(content string) bool {
	inv, ok := command.Parse(content, "/")
	if !ok {
		return false
	}
	switch inv.Name {
	case "mute", "ban", "kick", "warn", "warnings", "clean":
		return true
	default:
		return false
	}
}

// cleanTarget 返回 /clean 的可选用户过滤条件。
//
// #600：必须与 targetOf 一样使用 mentionCandidates（Caps.Mentions 优先，
// 缺失时回退到 mention 段），否则仅含 mention 段的事件会丢失目标并退化成
// “所有用户”，误删其他成员的消息。显式 mention 存在但没有任何可用 ID 时
// 返回错误而不是静默按全体处理。
func cleanTarget(c *engine.Context, rest []string) (string, error) {
	ev := c.Event()
	mentions := mentionCandidates(ev)
	for _, m := range mentions {
		if m.ID == "" || m.IsSelf {
			continue
		}
		return m.ID, nil
	}
	if len(rest) > 0 {
		target := normalizeTarget(rest[0])
		if target != "" && !isSelfMention(mentions, target) {
			return target, nil
		}
		return "", errors.New("无法解析目标成员：请使用有效的用户 ID 或 @成员。")
	}
	if hasExplicitMention(ev) {
		return "", errors.New("无法解析目标成员：请使用有效的用户 ID 或 @成员。")
	}
	return "", nil
}

// hasExplicitMention 报告事件是否携带了任何 mention（即使缺少可用 ID）。
func hasExplicitMention(ev event.Event) bool {
	if len(ev.Caps.Mentions) > 0 {
		return true
	}
	for _, seg := range ev.Segments {
		if seg.Type == event.SegmentMention {
			return true
		}
	}
	return false
}

func (p *Plugin) addWarning(ctx context.Context, chatID, user, operator, reason string) (int, error) {
	p.warnMu.Lock()
	defer p.warnMu.Unlock()
	records, err := p.loadWarningsLocked(ctx, chatID, user)
	if err != nil {
		return 0, err
	}
	now := time.Now().UTC()
	records = append(records, warning{
		ID:       strconv.FormatInt(now.UnixNano(), 36),
		Reason:   reason,
		Operator: operator,
		Time:     now,
	})
	if len(records) > maxWarnings {
		records = append([]warning(nil), records[len(records)-maxWarnings:]...)
	}
	raw, err := jsonx.Marshal(records)
	if err != nil {
		return 0, err
	}
	if err := p.warningStore(user).Put(ctx, warnNamespace, warnKey(chatID, user), raw); err != nil {
		return 0, err
	}
	return len(records), nil
}

// warningStore 返回警告数据应写入的存储：usr_ 主体写租户共享存储，
// 平台 UID（含启用 identity 前的历史数据）写账号本地存储（#234）。
func (p *Plugin) warningStore(user string) state.Store {
	if p.subjectStore != nil && identity.IsUserID(user) {
		return p.subjectStore
	}
	return p.store
}

// readWarnings 串行读取某个用户的警告记录。
func (p *Plugin) readWarnings(ctx context.Context, chatID, user string) ([]warning, error) {
	p.warnMu.Lock()
	defer p.warnMu.Unlock()
	return p.loadWarningsLocked(ctx, chatID, user)
}

// readMergedWarnings 合并主体键与原始 UID 键的警告，按时间升序返回。
//
// 同一 ID 只保留一条，避免关联前后重复写入的兼容键产生重复展示。
func (p *Plugin) readMergedWarnings(ctx context.Context, chatID string, keys []string) ([]warning, error) {
	p.warnMu.Lock()
	defer p.warnMu.Unlock()
	seen := make(map[string]bool)
	out := make([]warning, 0, len(keys)*warningsShown)
	for _, key := range keys {
		records, err := p.loadWarningsLocked(ctx, chatID, key)
		if err != nil {
			return nil, err
		}
		for _, rec := range records {
			id := rec.ID
			if id == "" {
				id = rec.Time.String() + "\x00" + rec.Operator + "\x00" + rec.Reason
			}
			if seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, rec)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Time.Equal(out[j].Time) {
			return out[i].ID < out[j].ID
		}
		return out[i].Time.Before(out[j].Time)
	})
	if len(out) > maxWarnings {
		out = out[len(out)-maxWarnings:]
	}
	return out, nil
}

// loadWarningsLocked 读取警告记录；调用方必须持有 warnMu。
func (p *Plugin) loadWarningsLocked(ctx context.Context, chatID, user string) ([]warning, error) {
	raw, err := p.warningStore(user).Get(ctx, warnNamespace, warnKey(chatID, user))
	if errors.Is(err, state.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var records []warning
	if err := jsonx.Unmarshal(raw, &records); err != nil {
		return nil, err
	}
	if len(records) > maxWarnings {
		records = records[len(records)-maxWarnings:]
	}
	return records, nil
}

func warnKey(chatID, userID string) string {
	return "warn:" + chatID + ":" + userID
}

func formatWarnings(who string, records []warning) string {
	if len(records) == 0 {
		return who + " 暂无警告记录。"
	}
	start := max(len(records)-warningsShown, 0)
	var b strings.Builder
	fmt.Fprintf(&b, "%s 共有 %d 条警告：", who, len(records))
	for i := start; i < len(records); i++ {
		w := records[i]
		fmt.Fprintf(&b, "\n%s 操作人 %s：%s", w.Time.Local().Format("2006-01-02 15:04"), w.Operator, truncateRunes(w.Reason, warnReasonWidth))
	}
	if start > 0 {
		fmt.Fprintf(&b, "\n（仅显示最近 %d 条）", warningsShown)
	}
	return b.String()
}

// truncateRunes 按字符截断，避免把多字节字符切成非法 UTF-8。
func truncateRunes(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n]) + "…"
}

// targetOf 从 mention 段或首个参数提取目标用户；返回目标与剩余参数。
//
// #204：Caps.Mentions 可能包含机器人自身（如“@bot /mute @u2”），
// 取第一个非自身 mention；使用 mention 作为目标时还要剥离参数开头的
// mention token，否则 `/mute <@u2> 30m` 会把 30m 当成普通参数而退回默认时长。
//
// #268：部分适配器只产出 mention 段而没有填充 Caps.Mentions，此时回退到
// 消息段里的 @ 目标；否则 `/mute @user 15m` 会把 15m 当成目标。
func targetOf(c *engine.Context) (string, []string) {
	args := c.Args()
	mentions := mentionCandidates(c.Event())
	for _, m := range mentions {
		if m.ID == "" || m.IsSelf {
			continue
		}
		return m.ID, stripLeadingMentions(args, mentions)
	}
	if len(args) == 0 {
		return "", nil
	}
	target := normalizeTarget(args[0])
	if target == "" || isSelfMention(mentions, target) {
		return "", args
	}
	return target, args[1:]
}

// mentionCandidates 返回可用于目标解析的 mention 列表（#268）。
//
// Caps.Mentions 是权威来源；为空时回退到 mention 段，避免适配器未填充 caps
// 时丢失 @ 目标（Satori/QQ 等以段形式暴露 mention 的平台）。
func mentionCandidates(ev event.Event) []event.User {
	if len(ev.Caps.Mentions) > 0 {
		return ev.Caps.Mentions
	}
	var out []event.User
	for _, seg := range ev.Segments {
		if seg.Type != event.SegmentMention || seg.UserID == "" {
			continue
		}
		out = append(out, event.User{ID: seg.UserID})
	}
	return out
}

// numericUserID 报告目标是否为 Telegram 可接受的数值用户 ID（#373）。
func numericUserID(target string) bool {
	id, err := strconv.ParseInt(strings.TrimSpace(target), 10, 64)
	return err == nil && id > 0
}

// normalizeTarget 去掉常见的 mention 包装，返回纯用户 ID/名称。
func normalizeTarget(token string) string {
	target := strings.TrimSpace(token)
	target = strings.TrimPrefix(target, "<@!")
	target = strings.TrimPrefix(target, "<@")
	target = strings.TrimPrefix(target, "@")
	target = strings.TrimSuffix(target, ">")
	return strings.TrimSpace(target)
}

// stripLeadingMentions 剥离参数开头连续的 mention token，保留时长/原因等参数。
func stripLeadingMentions(args []string, mentions []event.User) []string {
	ids := make(map[string]bool, len(mentions))
	for _, m := range mentions {
		if m.ID != "" {
			ids[m.ID] = true
		}
	}
	i := 0
	for i < len(args) && isMentionToken(args[i], ids) {
		i++
	}
	return args[i:]
}

// isMentionToken 判断 token 是否是 @ 语法或某个已解析 mention 的 ID。
func isMentionToken(token string, ids map[string]bool) bool {
	raw := strings.TrimSpace(token)
	if raw == "" {
		return false
	}
	if strings.HasPrefix(raw, "<@") || strings.HasPrefix(raw, "@") {
		return true
	}
	return ids[raw]
}

// isSelfMention 判断参数是否正好指向机器人自身，避免把 bot 当成处罚目标。
func isSelfMention(mentions []event.User, target string) bool {
	for _, m := range mentions {
		if m.IsSelf && m.ID != "" && m.ID == target {
			return true
		}
	}
	return false
}
