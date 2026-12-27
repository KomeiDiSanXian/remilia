// Package messagelog 归档入站消息，并提供 /msglog tail、query、stats 查询。
//
// 存储后端由 plugins.messagelog.backend 选择：
//   - jsonl（默认）：按 UTC 日期写入 <dir>/YYYY-MM-DD.jsonl，查询只扫描相关日文件；
//   - sqlite：写入 <dir>/messages.db，messages 与 attachments 两表，
//     带 (chat_id,ts)、(user_id,ts)、event_id 索引。
//
// 记录字段见 [record]；附件只保存元数据（type/url/mime/name/size/media_id），
// 不下载二进制。保留策略 retention_days 同时删除旧日文件/SQLite 行与附件元数据，
// retention_interval 控制后台清理周期（默认 1h）。
//
// 命令（admin 权限）：
//   - /msglog tail [n]      今日最新 n 条（默认 20，最多 100）；
//   - /msglog query [...]   按 chat/user/event/kw/since/until/limit 过滤；
//   - /msglog stats [since=] [top=<n>] [words=1]
//     按日/会话/用户统计 since 之后的记录数；top 控制每个维度（含词频）
//     的展示条数（默认 10、最多 50）；words=1 时从存储的 Text 重建词频。
//
// 词频统计完全基于存储中的历史文本，每次查询重新扫描（JSONL 扫描时间窗内的
// 日文件，SQLite 流式读取 text 列），因此重启后无需额外重建步骤。分词规则：
// 空白/标点分隔的 ASCII 字母数字词（转小写）、相邻汉字组成的二字组，忽略
// 单字符 token 和内置的少量中英文停用词；不做词形还原或真正的中文分词。
//
// 在线捕获的出站记录仍不在本插件范围内：#167 明确 v2 目前没有插件级出站钩子，
// 本插件看不到其他插件发送的消息，因此实时归档的 direction 固定为 "in"（等框架
// 提供出站观察者后再补 outbound 捕获与查询）。v1 导入的出站历史记录会保留
// direction="out"（见下）。
//
// v1 messagelog 数据由 cmd/remilia-import -types messagelog 导入（#453）：以只读/
// immutable 方式读取 v1 SQLite 的 message_records / message_attachments（旧库兼容
// attachment_records）与 message_mentions，映射 timestamp、chat/user/event ID、
// platform_message_id→native_id、kind、text、direction 与附件元数据
// type/url/mime/name/size/media_id，并写入 v2 JSONL 或 SQLite 后端
// （-msglog-backend/-msglog-dir，默认与插件 dir 相同）。v1 的 request/reply 链、
// 撤回/编辑墓碑、出站发送状态与 mentions 无法由 v2 [record] schema 表达，导入器
// 在报告中逐项显式列出（不会中止有效记录）。导入按 event_id 幂等、按批原子提交，
// -dry-run 不打开或创建目标存储，重跑/中断恢复不会产生重复记录；导入后的数据
// 直接由 /msglog tail/query/stats 与保留策略读取。框架/外部转换器也可通过
// [OpenImporter]/[Importer.ImportBatch] 使用同一套原子导入目标写入接口。
package messagelog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

const (
	backendJSONL  = "jsonl"
	backendSQLite = "sqlite"
	// defaultRetentionInterval 是后台保留清理的默认周期。
	defaultRetentionInterval = time.Hour
)

// Plugin 归档消息并响应 /msglog 查询。
type Plugin struct {
	backend           string
	retention         int
	retentionInterval time.Duration
	now               func() time.Time
	logger            *slog.Logger
	store             historyStore
	engine            *engine.Engine
	offline           bool

	// onRetention 是测试钩子：每轮后台清理后调用。
	onRetention func()
	newTicker   func(time.Duration) (<-chan time.Time, func())

	resources     *plugin.Resources
	resourcesOnce sync.Once
	workerOnce    sync.Once
}

type config struct {
	dir               string
	backend           string
	dbPath            string
	retentionDays     int
	retentionInterval time.Duration
}

// Config 是 plugins.messagelog 的类型化配置，同时作为 ConfigSchema 的唯一来源。
// Backend/RetentionDays/RetentionInterval 保留 any 以兼容既有配置的宽松兼容语义。
type Config struct {
	Dir               string `yaml:"dir" plugin:"description=归档数据目录；默认 data/<tenant>/<platform>/<account>/messages"`
	Backend           any    `yaml:"backend" plugin:"description=存储后端：jsonl | sqlite"`
	RetentionDays     any    `yaml:"retention_days" plugin:"description=保留天数，默认 30"`
	RetentionInterval any    `yaml:"retention_interval" plugin:"description=后台保留清理周期，默认 1h"`
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	var instance *Plugin
	d := &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:  "v2",
			Name:        "messagelog",
			Version:     "2.1.0",
			Description: "消息历史归档与查询（JSONL/SQLite + /msglog tail/query/stats）",
			Scope:       plugin.ScopeAccount,
			Source:      plugin.SourceBuiltin,
			Isolation:   plugin.IsolationInProc,
		},
		ConfigSchema: plugin.MustSchemaFor[Config](),
	}
	d.Setup = func(pctx *plugin.Context) (any, error) {
		inst, err := setup(pctx)
		if err != nil {
			return nil, err
		}
		p, ok := inst.(*Plugin)
		if !ok {
			return nil, fmt.Errorf("messagelog: setup returned %T, want *Plugin", inst)
		}
		instance = p
		return p, nil
	}
	d.Activate = func(pctx *plugin.Context) error {
		if instance == nil || instance.offline {
			return nil
		}
		return instance.startRetention(pctx.Ctx)
	}
	d.Deactivate = func(*plugin.Context) error {
		if instance != nil {
			return instance.stopRetention()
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

func setup(pctx *plugin.Context) (any, error) {
	if pctx.Engine == nil {
		return nil, errors.New("messagelog: engine is required")
	}
	cfg, err := loadConfig(pctx)
	if err != nil {
		return nil, err
	}
	offline, _ := plugin.OptionalService[bool](pctx, plugin.ServiceOffline)
	var store historyStore
	if offline {
		// #345：离线回放使用空存储，Setup 与事件处理都不得触碰生产归档目录。
		store = offlineStore{}
	} else {
		store, err = openStore(cfg, pctx.Now)
		if err != nil {
			return nil, err
		}
	}
	logger := pctx.Logger
	if logger == nil {
		logger = slog.Default()
	}
	p := &Plugin{
		backend:           cfg.backend,
		retention:         cfg.retentionDays,
		retentionInterval: cfg.retentionInterval,
		now:               pctx.Now,
		logger:            logger,
		store:             store,
		engine:            pctx.Engine,
		offline:           offline,
	}
	p.initResources(pctx)
	if !offline {
		// Setup 里先跑一轮保留清理；后台周期任务由 Activate 启动、Close 停止。
		p.runRetention(pctx.Ctx)
		p.registerRetentionWorker()
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage, event.KindGuildMessage, event.KindMessageUpdate} {
		pctx.Engine.On(kind).
			ID("messagelog/" + string(kind)).
			Priority(4000).
			Handle(p.append)
	}
	if err := p.registerCommand(pctx); err != nil {
		return nil, err
	}
	return p, nil
}

func loadConfig(pctx *plugin.Context) (config, error) {
	decoded, err := plugin.DecodeConfig[Config](pctx.Config)
	if err != nil {
		return config{}, fmt.Errorf("messagelog: %w", err)
	}
	cfg := config{
		dir:               strings.TrimSpace(decoded.Dir),
		backend:           backendJSONL,
		retentionDays:     defaultRetentionDays,
		retentionInterval: defaultRetentionInterval,
	}
	if cfg.dir == "" {
		base := filepath.Join("data")
		if pctx.Account != nil {
			base = filepath.Join("data", pctx.Account.Tenant, pctx.Account.Platform, pctx.Account.Account)
		}
		cfg.dir = filepath.Join(base, "messages")
	}
	if raw, ok := decoded.Backend.(string); ok {
		cfg.backend = strings.ToLower(strings.TrimSpace(raw))
	}
	switch cfg.backend {
	case backendJSONL, backendSQLite:
	default:
		return cfg, fmt.Errorf("messagelog: 未知 backend %q（可选 jsonl|sqlite）", cfg.backend)
	}
	if raw, ok := decoded.RetentionDays.(int); ok && raw > 0 {
		cfg.retentionDays = raw
	}
	if raw, ok := decoded.RetentionInterval.(string); ok && strings.TrimSpace(raw) != "" {
		interval, err := time.ParseDuration(strings.TrimSpace(raw))
		if err != nil || interval <= 0 {
			return cfg, fmt.Errorf("messagelog: retention_interval 无效：%q", raw)
		}
		cfg.retentionInterval = interval
	}
	cfg.dbPath = filepath.Join(cfg.dir, "messages.db")
	return cfg, nil
}

func openStore(cfg config, now func() time.Time) (historyStore, error) {
	switch cfg.backend {
	case backendSQLite:
		return newSQLiteStore(cfg.dbPath, cfg.retentionDays, now)
	default:
		return newJSONLStore(cfg.dir, cfg.retentionDays, now)
	}
}

func (p *Plugin) append(c *engine.Context) error {
	rec := recordFromEvent(c.Event(), p.now())
	if err := p.store.Append(c.Context(), rec); err != nil {
		// #346：归档是观测路径，存储故障只上报一次，不能让业务事件失败。
		logger := p.logger
		if logger == nil {
			logger = slog.Default()
		}
		logger.Warn("messagelog: append failed",
			"event_id", c.Event().ID,
			"chat_id", rec.ChatID,
			"user_id", rec.UserID,
			"backend", p.backend,
			"error", err)
	}
	return nil
}

// runRetention 执行一轮保留清理。
func (p *Plugin) runRetention(ctx context.Context) {
	cutoff := retentionCutoff(p.now(), p.retention)
	if _, err := p.store.Cleanup(ctx, cutoff); err != nil && p.logger != nil {
		p.logger.Warn("messagelog: retention cleanup failed", "backend", p.backend, "error", err)
	}
	if p.onRetention != nil {
		p.onRetention()
	}
}

// startRetention 启动周期清理；ctx 只用于继承日志等值，生命周期由 Close 控制。
//
// Host 会用带超时的 context 包裹 Setup/Activate，并在返回后立即 cancel；
// 因此后台 goroutine 不能直接使用 pctx.Ctx，否则会在 Setup 结束时被取消。
func (p *Plugin) initResources(pctx *plugin.Context) *plugin.Resources {
	p.resourcesOnce.Do(func() {
		if p.resources == nil {
			p.resources = plugin.NewResources(pctx)
		}
		if p.store != nil {
			p.resources.AddCloser(p.store)
		}
	})
	return p.resources
}

func (p *Plugin) registerRetentionWorker() {
	p.workerOnce.Do(func() {
		if p.retentionInterval <= 0 {
			return
		}
		p.initResources(nil).Go(p.retentionLoop)
	})
}

func (p *Plugin) startRetention(parent context.Context) error {
	if p.retentionInterval <= 0 {
		return nil
	}
	res := p.initResources(nil)
	p.registerRetentionWorker()
	return res.Start(resourcesStartContext(parent))
}

func (p *Plugin) stopRetention() error {
	return p.initResources(nil).Stop(context.Background())
}

func resourcesStartContext(parent context.Context) context.Context {
	if parent == nil {
		return context.Background()
	}
	return context.WithoutCancel(parent)
}

func (p *Plugin) retentionLoop(ctx context.Context) {
	var ticks <-chan time.Time
	var stop func()
	if p.newTicker != nil {
		ticks, stop = p.newTicker(p.retentionInterval)
	} else {
		ticker := time.NewTicker(p.retentionInterval)
		ticks, stop = ticker.C, ticker.Stop
	}
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			p.runRetention(ctx)
		}
	}
}

func (p *Plugin) registerCommand(pctx *plugin.Context) error {
	def := command.Definition{
		Name:        "msglog",
		Usage:       "/msglog tail [n] | /msglog query [chat=<id>] [user=<id>] [event=<id>] [kw=<text>] [since=<...>] [until=<...>] [limit=<n>] | /msglog stats [since=<...>] [top=<n>] [words=1]",
		Summary:     "查询消息归档（tail/query/stats）",
		Category:    "管理",
		Permissions: []string{"admin"},
	}
	return plugin.RegisterCommandWith(pctx, def, p.handleCommand, plugin.CommandOptions{
		OnDenied: func(c *engine.Context) error {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
		},
	}, event.KindGroupMessage, event.KindPrivateMessage)
}

func (p *Plugin) handleCommand(c *engine.Context) error {
	args := c.Args()
	if len(args) == 0 {
		return p.tailCommand(c, defaultQueryLimit)
	}
	switch strings.ToLower(args[0]) {
	case "tail":
		n, err := parseTailArgs(args[1:])
		if err != nil {
			return p.usageReply(c, err)
		}
		return p.tailCommand(c, n)
	case "query":
		f, err := parseQueryArgs(args[1:])
		if err != nil {
			return p.usageReply(c, err)
		}
		return p.queryCommand(c, f)
	case "stats":
		f, err := parseStatsArgs(args[1:])
		if err != nil {
			return p.usageReply(c, err)
		}
		return p.statsCommand(c, f)
	case "help":
		return replyChunks(c, msglogUsage)
	default:
		// 兼容旧用法 /msglog 5（等价于 /msglog tail 5）。
		if n, err := strconv.Atoi(args[0]); err == nil && n > 0 {
			if n > maxQueryLimit {
				n = maxQueryLimit
			}
			return p.tailCommand(c, n)
		}
		return p.usageReply(c, fmt.Errorf("未知子命令 %q", args[0]))
	}
}

func (p *Plugin) usageReply(c *engine.Context, cause error) error {
	return replyChunks(c, "参数错误："+cause.Error()+"\n"+msglogUsage)
}

func (p *Plugin) tailCommand(c *engine.Context, n int) error {
	recs, err := p.store.Tail(c.Context(), n)
	if err != nil {
		return p.readError(c, err)
	}
	if len(recs) == 0 {
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "今日暂无消息归档。"})
	}
	return p.replyRecords(c, recs)
}

func (p *Plugin) queryCommand(c *engine.Context, f queryFilter) error {
	recs, err := p.store.Query(c.Context(), f)
	if err != nil {
		return p.readError(c, err)
	}
	if len(recs) == 0 {
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "没有匹配的消息归档。"})
	}
	return p.replyRecords(c, recs)
}

func (p *Plugin) statsCommand(c *engine.Context, f statsFilter) error {
	f = f.normalize(p.now(), p.retention)
	st, err := p.store.Stats(c.Context(), f)
	if err != nil {
		return p.readError(c, err)
	}
	return replyChunks(c, formatStats(st, f))
}

func (p *Plugin) replyRecords(c *engine.Context, recs []record) error {
	lines := make([]string, 0, len(recs))
	for _, rec := range recs {
		lines = append(lines, formatRecord(rec))
	}
	return replyChunks(c, strings.Join(lines, "\n"))
}

// readError 记录读取失败并返回可读提示，避免把存储错误直接抛给用户。
func (p *Plugin) readError(c *engine.Context, err error) error {
	if p.logger != nil {
		p.logger.Warn("messagelog: query failed", "backend", p.backend, "error", err)
	}
	return c.Reply(event.Segment{Type: event.SegmentText, Text: "读取消息归档失败：" + err.Error()})
}

// Close 实现 io.Closer；Host 在 Teardown 时自动调用。
// Resources.Close 先停止后台清理并等待退出，再通过 LIFO cleanup 关闭存储。
func (p *Plugin) Close() error {
	return p.initResources(nil).Close(context.Background())
}
