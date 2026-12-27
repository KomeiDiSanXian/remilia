// Package ratelimit 提供按用户/命令的滑动窗口限速、自动封禁与 /rl 管理命令。
//
// 执行模型：
//   - 一个低优先级 matcher（-5000）统计每条消息，并按 (会话, 用户) 与
//     (会话, 用户, 命令) 维护 1 分钟滑动窗口；
//   - 第二个 matcher（-4999）只在上一 matcher 标记超限/封禁时命中，并带
//     Block()，从而停止后续命令、自动回复等 handler；
//   - 被封禁用户的普通消息直接拦截；/rl 管理命令始终放行，避免管理员
//     被自己或他人的自动封禁锁死（命令本身仍要求 admin 权限）。
//
// 配置（plugins.ratelimit）：
//   - per_minute: 每个用户在单个会话内每分钟允许的消息数，默认 30；
//   - per_command: 命令名到每分钟上限的映射，未列出的命令只受 per_minute 约束；
//   - ban_after: 累计多少次超限后自动封禁，默认 5，0 表示不自动封禁；
//   - ban_duration: 自动封禁时长，默认 10m，0 表示永久封禁；
//   - warn: 是否在窗口内首次被拦截时回复一条提示，默认 true；同一窗口
//     （按会话+用户或按封禁用户）只提示一次，避免刷屏；
//   - purge_interval: 过期封禁的后台清理周期，默认 1m。
//
// 封禁策略：每条被拦截的消息计一次违规；累计违规达到 ban_after 时自动
// 封禁（记录当时的违规数），随后违规计数清零。ban_duration 为 0 表示永久
// 封禁，需要 /rl unban 解除。/rl 管理命令始终绕过限速与封禁，但仍要求
// admin 权限，保证管理员有恢复通道。
//
// 持久化（state 命名空间 ratelimit）：
//   - ban:<user>   JSON {until, reason, by, at, violations}；until 缺省表示永久；
//   - limit:<cmd>  JSON {command, limit, by, at}；limit=0 表示关闭该命令的独立限额。
//
// 封禁在 Setup 时从 state 载入，因此重启后的第一条消息就会生效；过期封禁
// 在检查消息时惰性删除，后台 ticker 也会周期清理，Close 时停止 ticker。
//
// 统计（/msglog stats words=1）和日志检索（/logs search|user|action|stats）
// 分别属于 messagelog 与 auditlog 插件；本插件不重复实现，只在 /rl stats
// 的输出里给出命令入口。
package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	namespace = "ratelimit"

	// windowSize 是滑动窗口长度；per_minute 语义固定为 1 分钟。
	windowSize = time.Minute
	// contextBlockedKey 在 engine.Context 扩展值中标记本事件需要拦截。
	contextBlockedKey = "ratelimit.blocked"
	// enforcementPriority / gatePriority 必须早于命令 matcher（默认 0）执行。
	enforcementPriority = -5000
	gatePriority        = -4999
)

// Config 是 plugins.ratelimit 的类型化配置，同时作为 ConfigSchema 的唯一来源。
type Config struct {
	PerMinute     int           `yaml:"per_minute" plugin:"default=30;description=每个用户在每个会话内每分钟允许的消息数"`
	PerCommand    any           `yaml:"per_command" plugin:"description=命令名到每分钟上限的映射；0 表示关闭该命令的独立限额"`
	BanAfter      int           `yaml:"ban_after" plugin:"default=5;description=累计超限次数达到该值后自动封禁，0 表示关闭自动封禁"`
	BanDuration   time.Duration `yaml:"ban_duration" plugin:"default=10m0s;description=自动封禁时长，0 表示永久"`
	Warn          bool          `yaml:"warn" plugin:"default=true;description=窗口内首次被拦截时是否回复提示"`
	PurgeInterval time.Duration `yaml:"purge_interval" plugin:"default=1m0s;description=过期封禁的后台清理周期"`
}

// config 是 plugins.ratelimit 归一化后的运行时配置。
type config struct {
	perMinute     int
	perCommand    map[string]int
	banAfter      int
	banDuration   time.Duration
	warn          bool
	purgeInterval time.Duration
}

// banRecord 是持久化的封禁记录；Until 为 nil 表示永久封禁。
type banRecord struct {
	Until      *time.Time `json:"until,omitempty"`
	Reason     string     `json:"reason,omitempty"`
	By         string     `json:"by,omitempty"`
	At         time.Time  `json:"at"`
	Violations int        `json:"violations,omitempty"`
}

// limitRecord 是持久化的命令限额覆盖；Limit=0 表示关闭该命令的独立限额。
type limitRecord struct {
	Command string    `json:"command"`
	Limit   int       `json:"limit"`
	By      string    `json:"by,omitempty"`
	At      time.Time `json:"at"`
}

// counters 是自插件启动以来的统计。
type counters struct {
	allowed int64
	blocked int64
	banned  int64
}

// Plugin 维护速率窗口、封禁与命令限额。
type Plugin struct {
	mu     sync.Mutex
	store  state.Store
	engine *engine.Engine
	cfg    config
	now    func() time.Time
	audit  func(plugin.AuditRecord)
	logger *slog.Logger

	windows    map[string][]time.Time
	cmdWindows map[string][]time.Time
	warned     map[string]time.Time
	violations map[string]int
	bans       map[string]banRecord
	limits     map[string]limitRecord
	stats      counters
	startedAt  time.Time

	// newTicker/onPurge 允许包内测试注入确定性 ticker 并观察清理完成。
	newTicker func(time.Duration) (<-chan time.Time, func())
	onPurge   func()

	resources     *plugin.Resources
	resourcesOnce sync.Once
	workerOnce    sync.Once
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	var instance *Plugin
	d := &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:      "v2",
			Name:            "ratelimit",
			Version:         "2.0.0",
			Description:     "按用户/命令限速、自动封禁与 /rl 管理（持久化封禁）",
			Scope:           plugin.ScopeAccount,
			Source:          plugin.SourceBuiltin,
			Isolation:       plugin.IsolationInProc,
			StateNamespaces: []string{"ratelimit"},
		},
		ConfigSchema: plugin.MustSchemaFor[Config](),
	}
	d.Setup = func(pctx *plugin.Context) (any, error) {
		p, err := setup(pctx)
		if err != nil {
			return nil, err
		}
		instance = p
		return p, nil
	}
	d.Activate = func(pctx *plugin.Context) error {
		if instance != nil {
			return instance.startPurge(pctx.Ctx)
		}
		return nil
	}
	d.Deactivate = func(*plugin.Context) error {
		if instance != nil {
			return instance.stopPurge()
		}
		return nil
	}
	d.Teardown = func(*plugin.Context) error {
		if instance != nil {
			return instance.Close()
		}
		return nil
	}
	return d
}

func setup(pctx *plugin.Context) (*Plugin, error) {
	if pctx.Engine == nil {
		return nil, errors.New("ratelimit: engine is required")
	}
	cfg, err := loadConfig(pctx)
	if err != nil {
		return nil, err
	}
	st := pctx.State
	if st == nil {
		st = state.NewMemory()
	}
	logger := pctx.Logger
	if logger == nil {
		logger = slog.Default()
	}
	p := &Plugin{
		store:      st,
		engine:     pctx.Engine,
		cfg:        cfg,
		now:        pctx.Now,
		audit:      pctx.Audit,
		logger:     logger,
		windows:    make(map[string][]time.Time),
		cmdWindows: make(map[string][]time.Time),
		warned:     make(map[string]time.Time),
		violations: make(map[string]int),
		bans:       make(map[string]banRecord),
		limits:     make(map[string]limitRecord),
		startedAt:  pctx.Now().UTC(),
	}
	if err := p.load(pctx.Ctx); err != nil {
		return nil, err
	}
	p.initResources(pctx)
	p.registerPurgeWorker()
	p.registerMatchers()
	if err := p.registerCommands(pctx); err != nil {
		return nil, err
	}
	return p, nil
}

func loadConfig(pctx *plugin.Context) (config, error) {
	decoded, err := plugin.DecodeConfig[Config](pctx.Config)
	if err != nil {
		return config{}, fmt.Errorf("ratelimit: %w", err)
	}
	cfg := config{
		perMinute:     decoded.PerMinute,
		perCommand:    make(map[string]int),
		banAfter:      decoded.BanAfter,
		banDuration:   decoded.BanDuration,
		warn:          decoded.Warn,
		purgeInterval: decoded.PurgeInterval,
	}
	if cfg.perMinute < 1 {
		return cfg, fmt.Errorf("ratelimit: per_minute 必须为正整数，得到 %d", cfg.perMinute)
	}
	if decoded.PerCommand != nil {
		m, ok := decoded.PerCommand.(map[string]any)
		if !ok {
			return cfg, fmt.Errorf("ratelimit: per_command 必须是 map，得到 %T", decoded.PerCommand)
		}
		for name, value := range m {
			cmd := normalizeCommand(name)
			if cmd == "" {
				return cfg, errors.New("ratelimit: per_command 包含空命令名")
			}
			n, ok := intValue(value)
			if !ok || n < 0 {
				return cfg, fmt.Errorf("ratelimit: per_command.%s 必须是非负整数，得到 %v", name, value)
			}
			cfg.perCommand[cmd] = n
		}
	}
	if cfg.banAfter < 0 {
		return cfg, fmt.Errorf("ratelimit: ban_after 不能为负数，得到 %d", cfg.banAfter)
	}
	if cfg.banDuration < 0 {
		return cfg, fmt.Errorf("ratelimit: ban_duration 不能为负数，得到 %v", cfg.banDuration)
	}
	if cfg.purgeInterval <= 0 {
		return cfg, fmt.Errorf("ratelimit: purge_interval 必须为正数，得到 %v", cfg.purgeInterval)
	}
	return cfg, nil
}

func intValue(value any) (int, bool) {
	switch v := value.(type) {
	case int:
		return v, true
	case int8:
		return int(v), true
	case int16:
		return int(v), true
	case int32:
		return int(v), true
	case int64:
		return int(v), true
	case uint:
		return int(v), true
	case uint8:
		return int(v), true
	case uint16:
		return int(v), true
	case uint32:
		return int(v), true
	case uint64:
		if v > math.MaxInt {
			return 0, false
		}
		return int(v), true
	case float64:
		if v == math.Trunc(v) && v >= math.MinInt && v <= math.MaxInt {
			return int(v), true
		}
		return 0, false
	default:
		return 0, false
	}
}

// load 从 state 还原封禁与命令限额，并清理已经过期的封禁。
func (p *Plugin) load(ctx context.Context) error {
	now := time.Now()
	bans, err := p.store.List(ctx, namespace, "ban:", 0)
	if err != nil {
		return fmt.Errorf("ratelimit: load bans: %w", err)
	}
	for _, kv := range bans {
		var rec banRecord
		if err := jsonx.Unmarshal(kv.Value, &rec); err != nil {
			p.logger.Warn("ratelimit: skip corrupt ban record", "key", kv.Key, "error", err)
			continue
		}
		user := strings.TrimPrefix(kv.Key, "ban:")
		if user == "" {
			continue
		}
		if rec.expired(now) {
			if err := p.store.Delete(ctx, namespace, kv.Key); err != nil {
				p.logger.Warn("ratelimit: purge expired ban failed", "user", user, "error", err)
			}
			continue
		}
		p.bans[user] = rec
	}
	limits, err := p.store.List(ctx, namespace, "limit:", 0)
	if err != nil {
		return fmt.Errorf("ratelimit: load limits: %w", err)
	}
	for _, kv := range limits {
		var rec limitRecord
		if err := jsonx.Unmarshal(kv.Value, &rec); err != nil {
			p.logger.Warn("ratelimit: skip corrupt limit record", "key", kv.Key, "error", err)
			continue
		}
		cmd := normalizeCommand(rec.Command)
		if cmd == "" {
			cmd = normalizeCommand(strings.TrimPrefix(kv.Key, "limit:"))
		}
		if cmd == "" {
			continue
		}
		rec.Command = cmd
		p.limits[cmd] = rec
	}
	return nil
}

func (b banRecord) expired(now time.Time) bool {
	return b.Until != nil && !now.Before(*b.Until)
}

func (p *Plugin) registerMatchers() {
	kinds := []event.Kind{event.KindGroupMessage, event.KindPrivateMessage, event.KindGuildMessage}
	for _, kind := range kinds {
		p.engine.On(kind).
			ID("ratelimit/count/" + string(kind)).
			Priority(enforcementPriority).
			Handle(p.enforce)
		p.engine.On(kind, blockedRule).
			ID("ratelimit/gate/" + string(kind)).
			Priority(gatePriority).
			Block().
			Handle(func(*engine.Context) error { return nil })
	}
}

// blockedRule 只匹配 enforce 标记过的事件，让 Block 仅对超限/封禁消息生效。
func blockedRule(c *engine.Context) bool {
	v, ok := c.Get(contextBlockedKey)
	if !ok {
		return false
	}
	blocked, _ := v.(bool)
	return blocked
}

// decision 是一次限速判定的结果。
type decision struct {
	blocked bool
	banned  bool
	ban     *banRecord
	warn    bool
}

func (p *Plugin) enforce(c *engine.Context) error {
	ev := c.Event()
	if ev.Sender.IsSelf || ev.Chat.ID == "" || ev.Sender.ID == "" {
		return nil
	}
	content := event.Content(ev)
	// /rl 管理命令仅对已授权 admin 放行，避免管理员被自动封禁锁死；非管理员
	// 以 /rl 开头的消息仍作为普通聊天流量计数/拦截/封禁（#599）。
	if p.canBypassEnforcement(c, content) {
		return nil
	}
	cmd := commandName(content)
	d := p.check(ev.Chat.ID, ev.Sender.ID, cmd)
	if !d.blocked {
		return nil
	}
	c.Set(contextBlockedKey, true)
	if !d.warn {
		return nil
	}
	text := "发送过于频繁，请稍后再试。"
	if d.banned && d.ban != nil {
		text = "你已被限制发言：" + d.ban.describe(p.nowValue()) + "。如有疑问请联系管理员。"
	}
	return c.Reply(event.Segment{Type: event.SegmentText, Text: text})
}

// check 更新窗口并返回是否拦截。
func (p *Plugin) check(chatID, userID, cmd string) decision {
	now := p.nowValue()
	chatKey := chatID + "\x00" + userID
	var (
		d       decision
		saveBan *banRecord
	)
	// #547：所有封禁内存变更与持久化操作都在 p.mu 内按同一顺序完成，避免
	// 自动封禁 Put 与 /rl unban Delete 交叉执行导致内存与持久化状态相反。
	p.mu.Lock()
	if rec, ok := p.bans[userID]; ok {
		if rec.expired(now) {
			delete(p.bans, userID)
			// 过期封禁在本次消息上惰性清除，本消息按正常流程计数。
			// #368：仅在持久化值仍等于旧记录时才删除，避免清理旧封禁时误删
			// 同一判定或并发判定刚写入的新封禁记录。
			p.deleteBanStateIfUnchangedLocked(context.Background(), userID, rec)
		} else {
			p.stats.blocked++
			d = decision{blocked: true, banned: true, ban: copyBan(rec)}
			d.warn = p.shouldWarnLocked("ban:"+userID, now)
			p.mu.Unlock()
			return d
		}
	}
	p.windows[chatKey] = appendWindow(p.windows[chatKey], now, p.cfg.perMinute)
	over := len(p.windows[chatKey]) > p.cfg.perMinute
	if !over && cmd != "" {
		limit, _ := p.commandLimitLocked(cmd)
		if limit > 0 {
			cmdKey := chatKey + "\x00" + cmd
			p.cmdWindows[cmdKey] = appendWindow(p.cmdWindows[cmdKey], now, limit)
			if len(p.cmdWindows[cmdKey]) > limit {
				over = true
			}
		}
	}
	if !over {
		p.stats.allowed++
		p.mu.Unlock()
		return decision{}
	}

	p.stats.blocked++
	p.violations[userID]++
	rec := banRecord{
		Reason:     "自动封禁：超出速率限制",
		By:         "auto",
		At:         now.UTC(),
		Violations: p.violations[userID],
	}
	if p.cfg.banAfter > 0 && p.violations[userID] >= p.cfg.banAfter {
		rec.Violations = p.violations[userID]
		if p.cfg.banDuration > 0 {
			until := now.Add(p.cfg.banDuration).UTC()
			rec.Until = &until
		}
		p.bans[userID] = rec
		p.violations[userID] = 0
		p.stats.banned++
		saveBan = copyBan(rec)
		p.warned["ban:"+userID] = now
		d = decision{blocked: true, banned: true, ban: saveBan, warn: p.cfg.warn}
	} else {
		d = decision{blocked: true, warn: p.shouldWarnLocked("limit:"+chatKey, now)}
	}
	if saveBan != nil {
		p.saveBanStateLocked(userID, *saveBan)
	}
	p.mu.Unlock()
	if saveBan != nil {
		p.auditBan(chatID, userID, *saveBan)
	}
	return d
}

// appendWindow 追加一次尝试并裁剪窗口；最多保留 limit+1 条，避免长窗口无限增长。
func appendWindow(times []time.Time, now time.Time, limit int) []time.Time {
	cutoff := now.Add(-windowSize)
	kept := make([]time.Time, 0, len(times)+1)
	for _, t := range times {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	kept = append(kept, now)
	maxLen := max(limit+1, 2)
	if len(kept) > maxLen {
		kept = kept[len(kept)-maxLen:]
	}
	return kept
}

// windowCount 返回窗口内未过期的时间戳数量。
func windowCount(times []time.Time, now time.Time) int {
	cutoff := now.Add(-windowSize)
	n := 0
	for _, t := range times {
		if t.After(cutoff) {
			n++
		}
	}
	return n
}

func (p *Plugin) shouldWarnLocked(key string, now time.Time) bool {
	if !p.cfg.warn {
		return false
	}
	if last, ok := p.warned[key]; ok && now.Sub(last) < windowSize {
		return false
	}
	p.warned[key] = now
	return true
}

func (p *Plugin) commandLimitLocked(cmd string) (int, string) {
	if rec, ok := p.limits[cmd]; ok {
		return rec.Limit, "持久化"
	}
	if n, ok := p.cfg.perCommand[cmd]; ok {
		return n, "配置"
	}
	return 0, "默认"
}

func (p *Plugin) nowValue() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.now()
}

// setClock 仅供测试注入可推进的时钟；通过 mu 保护，避免与 ticker 竞争。
func (p *Plugin) setClock(now func() time.Time) {
	p.mu.Lock()
	p.now = now
	p.mu.Unlock()
}

func normalizeCommand(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// commandName 解析命令名；非命令消息返回空。
func commandName(content string) string {
	inv, ok := command.Parse(content, "/")
	if !ok {
		return ""
	}
	return normalizeCommand(inv.Name)
}

// isManagementCommand 判断正文是否为 /rl 或 /ratelimit 形状；是否真正享有
// 管理豁免还必须通过 canBypassEnforcement 的 admin 授权校验（#599）。
func isManagementCommand(content string) bool {
	switch commandName(content) {
	case "rl", "ratelimit":
		return true
	default:
		return false
	}
}

// canBypassEnforcement 仅对已授权 admin 的 /rl 管理命令返回 true。
//
// 权限解析器缺失或判权失败时 fail closed：消息仍按普通流量执行限速/封禁，
// 避免任何人借 /rl 前缀绕过限制（#599）。
func (p *Plugin) canBypassEnforcement(c *engine.Context, content string) bool {
	if !isManagementCommand(content) {
		return false
	}
	return p.engine != nil && p.engine.Authorize(c.Context(), c.Event(), "admin")
}

func copyBan(rec banRecord) *banRecord {
	out := rec
	if rec.Until != nil {
		until := *rec.Until
		out.Until = &until
	}
	return &out
}

func (b banRecord) describe(now time.Time) string {
	if b.Until == nil {
		return "永久"
	}
	until := b.Until.UTC()
	if !now.Before(*b.Until) {
		return "封禁已过期（" + until.Format(time.RFC3339) + "）"
	}
	return "至 " + until.Format(time.RFC3339)
}

// saveBanStateLocked 持久化封禁记录；调用方必须持有 p.mu（#547）。
func (p *Plugin) saveBanStateLocked(userID string, rec banRecord) {
	raw, err := jsonx.Marshal(rec)
	if err != nil {
		p.logger.Warn("ratelimit: marshal ban failed", "user", userID, "error", err)
		return
	}
	if err := p.store.Put(context.Background(), namespace, "ban:"+userID, raw); err != nil {
		p.logger.Warn("ratelimit: persist ban failed", "user", userID, "error", err)
	}
}

// deleteBanStateIfUnchangedLocked 仅当存储中仍是 old 对应的旧封禁时才删除。
// 条件删除保证过期清理不会覆盖或删除并发写入的新封禁（#368）；调用方必须
// 持有 p.mu，使封禁清理与自动封禁/解封的持久化顺序一致（#547）。
func (p *Plugin) deleteBanStateIfUnchangedLocked(ctx context.Context, userID string, old banRecord) {
	if userID == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	raw, err := jsonx.Marshal(old)
	if err != nil {
		p.logger.Warn("ratelimit: marshal expired ban failed", "user", userID, "error", err)
		return
	}
	if _, err := state.DeleteIf(ctx, p.store, namespace, "ban:"+userID, raw); err != nil {
		p.logger.Warn("ratelimit: delete ban failed", "user", userID, "error", err)
	}
}

func (p *Plugin) auditBan(chatID, userID string, rec banRecord) {
	if p.audit == nil {
		return
	}
	meta := map[string]any{"target": userID, "reason": rec.Reason, "violations": rec.Violations, "by": rec.By}
	if rec.Until != nil {
		meta["until"] = rec.Until.UTC().Format(time.RFC3339)
	}
	p.audit(plugin.AuditRecord{
		ChatID:  chatID,
		UserID:  "system",
		Action:  "ratelimit.ban",
		Content: "auto",
		Meta:    meta,
	})
}

// purgeExpired 清理过期封禁并调用存储删除；供消息检查、/rl bans 与 ticker 使用。
func (p *Plugin) purgeExpired(ctx context.Context) int {
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	now := p.now()
	type expiredBan struct {
		user string
		rec  banRecord
	}
	var expired []expiredBan
	for user, rec := range p.bans {
		if rec.expired(now) {
			delete(p.bans, user)
			expired = append(expired, expiredBan{user: user, rec: *copyBan(rec)})
		}
	}
	for _, item := range expired {
		p.deleteBanStateIfUnchangedLocked(ctx, item.user, item.rec)
	}
	p.pruneWindowsLocked(now)
	p.mu.Unlock()
	return len(expired)
}

// pruneWindowsLocked 删除空窗口与过期提示时间，控制空闲会话的内存占用。
func (p *Plugin) pruneWindowsLocked(now time.Time) {
	cutoff := now.Add(-windowSize)
	prune := func(m map[string][]time.Time) {
		for key, times := range m {
			kept := times[:0]
			for _, t := range times {
				if t.After(cutoff) {
					kept = append(kept, t)
				}
			}
			if len(kept) == 0 {
				delete(m, key)
				continue
			}
			m[key] = kept
		}
	}
	prune(p.windows)
	prune(p.cmdWindows)
	for key, at := range p.warned {
		if !at.After(cutoff) {
			delete(p.warned, key)
		}
	}
}

func (p *Plugin) initResources(pctx *plugin.Context) *plugin.Resources {
	p.resourcesOnce.Do(func() {
		if p.resources == nil {
			p.resources = plugin.NewResources(pctx)
		}
	})
	return p.resources
}

func (p *Plugin) registerPurgeWorker() {
	p.workerOnce.Do(func() {
		if p.cfg.purgeInterval <= 0 {
			return
		}
		p.initResources(nil).Go(p.purgeLoop)
	})
}

func (p *Plugin) startPurge(parent context.Context) error {
	if p.cfg.purgeInterval <= 0 {
		return nil
	}
	res := p.initResources(nil)
	p.registerPurgeWorker()
	return res.Start(resourcesStartContext(parent))
}

func (p *Plugin) stopPurge() error {
	return p.initResources(nil).Stop(context.Background())
}

func (p *Plugin) purgeLoop(ctx context.Context) {
	var ticks <-chan time.Time
	var stop func()
	if p.newTicker != nil {
		ticks, stop = p.newTicker(p.cfg.purgeInterval)
	} else {
		ticker := time.NewTicker(p.cfg.purgeInterval)
		ticks, stop = ticker.C, ticker.Stop
	}
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			p.purgeExpired(ctx)
			if p.onPurge != nil {
				p.onPurge()
			}
		}
	}
}

func resourcesStartContext(parent context.Context) context.Context {
	if parent == nil {
		return context.Background()
	}
	return context.WithoutCancel(parent)
}

// Close 停止后台清理循环；Host 在 Teardown 时调用。
func (p *Plugin) Close() error {
	return p.initResources(nil).Close(context.Background())
}

// Bans 返回当前封禁快照（测试/诊断）。
func (p *Plugin) Bans() map[string]banRecord {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[string]banRecord, len(p.bans))
	for user, rec := range p.bans {
		out[user] = *copyBan(rec)
	}
	return out
}

// Stats 返回累计统计（测试/诊断）。
func (p *Plugin) Stats() (allowed, blocked, banned int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stats.allowed, p.stats.blocked, p.stats.banned
}

// Limit 返回某命令当前生效的限额与来源（测试/诊断）。
func (p *Plugin) Limit(cmd string) (int, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.commandLimitLocked(normalizeCommand(cmd))
}
