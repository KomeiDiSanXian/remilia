// Package auditlog 持久化结构化审计记录，并提供 /logs 查询与保留清理。
//
// 与 v1 的记录模型对齐：每条记录包含 {time, user_id, chat_id, action, content,
// account, meta}（见 [plugin.AuditRecord]）。记录来源：
//   - 本插件自动抓取以 "/" 开头的命令消息与 interaction 事件
//     （action=command / interaction；被 Block 的管理命令由各自插件显式写入）；
//   - 其它插件通过 plugin.Context.Audit 写入的管理动作
//     （permission.grant、acl.deny-chat、plugin.off 等，见下）。
//
// 存储后端由 plugins.auditlog.backend 选择：
//   - sqlite（默认）：写入 <dir>/audit.db，audit 表在 ts/user_id/chat_id/action
//     上建索引，支持按用户/动作/时间/关键词检索与统计；
//   - jsonl（兼容旧版）：继续写 <dir>/audit.jsonl，查询扫描该文件；旧记录缺少
//     action/content 时按 kind/text 补全。旧配置 path=...jsonl 会自动走该后端。
//
// 未显式配置 backend/path 时，若 <dir>/audit.jsonl 已存在，会自动采用旧版
// JSONL 后端（#353），避免升级后静默创建空 audit.db 导致历史不可见；显式
// backend/path 配置语义保持不变。
//
// 配置：
//   - backend: sqlite | jsonl
//   - dir: 数据目录，默认 data/<tenant>/<platform>/<account>
//   - path: 数据库/JSONL 文件路径（覆盖 dir 下的默认文件名）
//   - retention_days: 保留天数，默认 30
//   - retention_interval: 后台清理周期（如 1h），默认 1h
//
// 保留策略：Setup 时先清理一轮，之后按 retention_interval 周期清理；Close 时
// 取消并等待后台 goroutine，再关闭存储。SQLite 删除 ts < cutoff 的行，JSONL
// 重写文件保留 cutoff 之后的记录（见 [Plugin.Export] 导出为 JSONL）。
//
// 命令（admin 权限）：
//   - /logs recent [n] / /audit tail [n]   最近 n 条（默认 20，最多 100）
//   - /logs search [user=][chat=][action=][kw=][since=][until=][limit=]
//   - /logs user <id> [n] / /logs action <name> [n]
//   - /logs stats [since=]   按用户/动作/会话统计
//   - /logs export [limit=]  导出 JSONL 到 <dir>/exports/ 并回复路径与条数
//
// 裸 /logs [n] 仍由 logviewer 插件处理进程日志；本插件只接管上述子命令，
// 两个 matcher 不重叠（logviewer 只匹配无参数或纯数字参数）。
//
// 已接入的审计动作：command、interaction、permission.grant、permission.revoke、
// permission.role.define、permission.role.delete、permission.role.assign、
// permission.role.revoke、acl.<op>（deny-user/allow-user/remove-user/
// deny-chat/allow-chat/remove-chat/clear-allow）、acl.mode、acl.clear、
// acl.remark、plugin.on、plugin.off、plugin.reload。
//
// 与 v1 的差异：v1 的 /logs search|user|action|stats 只查 SQLite；v2 同时支持
// 两种后端，并新增 /logs export。v1 数据不在本 issue 的迁移范围（cmd/remilia-import
// 由其它工作流维护）；需要时可按 [plugin.AuditRecord] 的字段从 v1 导出 JSONL。
//
// 查询 API：[Plugin.Search]、[Plugin.ByUser]、[Plugin.ByAction]、[Plugin.Recent]、
// [Plugin.Stats]、[Plugin.Export]。依赖方在 Manifest.Deps 声明 "auditlog" 后可从
// plugin.Context.Services 取实例；只写审计的插件用 plugin.Context.Audit 即可，
// 记录类型是 [plugin.AuditRecord]（本包导出别名 [Record]）。
package auditlog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

const (
	backendSQLite = "sqlite"
	backendJSONL  = "jsonl"
	// maxRetentionDays 防止 retention_days 从 int64 转换到 int 时溢出（#285）。
	maxRetentionDays = 36500
)

// Plugin 持久化审计记录并响应 /logs 查询。
type Plugin struct {
	backend           string
	dir               string
	retention         int
	retentionInterval time.Duration
	now               func() time.Time
	logger            *slog.Logger
	store             auditStore
	engine            *engine.Engine
	account           string
	offline           bool

	// onRetention 是测试钩子：每轮保留清理后调用。
	onRetention func()
	newTicker   func(time.Duration) (<-chan time.Time, func())

	resources     *plugin.Resources
	resourcesOnce sync.Once
	workerOnce    sync.Once
}

type config struct {
	dir               string
	backend           string
	path              string
	retentionDays     int
	retentionInterval time.Duration
	// adoptedLegacyJSONL 记录未显式配置 backend/path 时自动采用的旧版 JSONL 路径。
	adoptedLegacyJSONL string
}

// Config 是 plugins.auditlog 的类型化配置，同时作为 ConfigSchema 的唯一来源。
// RetentionDays/RetentionInterval/Backend 保留 any 以兼容既有配置的宽松兼容语义。
type Config struct {
	Dir               string `yaml:"dir" plugin:"description=数据目录；默认 data/<tenant>/<platform>/<account>"`
	Path              string `yaml:"path" plugin:"description=SQLite/JSONL 文件路径；默认 <dir>/audit.db 或 audit.jsonl"`
	Backend           any    `yaml:"backend" plugin:"description=存储后端：sqlite | jsonl"`
	RetentionDays     any    `yaml:"retention_days" plugin:"description=保留天数，默认 30"`
	RetentionInterval any    `yaml:"retention_interval" plugin:"description=后台保留清理周期，默认 1h"`
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	var instance *Plugin
	d := &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:  "v2",
			Name:        "auditlog",
			Version:     "2.1.0",
			Description: "结构化审计日志（SQLite/JSONL + /logs 查询、统计、导出与保留清理）",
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
			return nil, fmt.Errorf("auditlog: setup returned %T, want *Plugin", inst)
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
		return nil, errors.New("auditlog: engine is required")
	}
	offline, _ := plugin.OptionalService[bool](pctx, plugin.ServiceOffline)
	cfg, err := loadConfigFor(pctx, offline)
	if err != nil {
		return nil, err
	}
	var store auditStore
	if offline {
		// #345：离线回放使用空存储，Setup 与事件处理都不得触碰生产审计目录。
		store = offlineStore{}
	} else {
		store, err = openStore(cfg)
		if err != nil {
			return nil, err
		}
	}
	logger := pctx.Logger
	if logger == nil {
		logger = slog.Default()
	}
	if !offline {
		if cfg.adoptedLegacyJSONL != "" {
			logger.Warn("auditlog: 检测到旧版 audit.jsonl，未显式配置 backend/path，已自动采用 JSONL 后端；如需改用 SQLite 请设置 backend: sqlite 并迁移历史记录",
				"path", cfg.adoptedLegacyJSONL)
		} else if cfg.backend == backendSQLite {
			legacy := filepath.Join(cfg.dir, "audit.jsonl")
			if info, err := os.Stat(legacy); err == nil && !info.IsDir() {
				logger.Warn("auditlog: 检测到旧版 audit.jsonl 但当前使用 SQLite 后端，旧历史不会自动可见；如需保留旧历史请设置 plugins.auditlog.backend: jsonl 或迁移到 SQLite",
					"path", legacy)
			}
		}
	}
	account := ""
	if pctx.Account != nil {
		account = pctx.Account.Key()
	}
	p := &Plugin{
		backend:           cfg.backend,
		dir:               cfg.dir,
		retention:         cfg.retentionDays,
		retentionInterval: cfg.retentionInterval,
		now:               pctx.Now,
		logger:            logger,
		store:             store,
		engine:            pctx.Engine,
		account:           account,
		offline:           offline,
	}
	p.initResources(pctx)
	if !offline {
		// Setup 里先跑一轮保留清理；后台周期任务由 Activate 启动、Close 停止。
		p.runRetention(pctx.Ctx)
		p.registerRetentionWorker()
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage, event.KindInteraction} {
		pctx.Engine.On(kind, p.captureRule).
			ID("auditlog/" + string(kind)).
			Priority(3000).
			Handle(p.capture)
	}
	if err := p.registerCommands(pctx); err != nil {
		return nil, err
	}
	return p, nil
}

func loadConfig(pctx *plugin.Context) (config, error) {
	offline, _ := plugin.OptionalService[bool](pctx, plugin.ServiceOffline)
	return loadConfigFor(pctx, offline)
}

func loadConfigFor(pctx *plugin.Context, offline bool) (config, error) {
	decoded, err := plugin.DecodeConfig[Config](pctx.Config)
	if err != nil {
		return config{}, fmt.Errorf("auditlog: %w", err)
	}
	cfg := config{
		dir:               strings.TrimSpace(decoded.Dir),
		path:              strings.TrimSpace(decoded.Path),
		backend:           backendSQLite,
		retentionDays:     defaultRetentionDays,
		retentionInterval: defaultRetentionInterval,
	}
	if cfg.dir == "" {
		base := filepath.Join("data")
		if pctx.Account != nil {
			base = filepath.Join("data", pctx.Account.Tenant, pctx.Account.Platform, pctx.Account.Account)
		}
		cfg.dir = base
	}
	pathConfigured := cfg.path != ""
	backendConfigured := false
	if raw, ok := decoded.Backend.(string); ok && strings.TrimSpace(raw) != "" {
		cfg.backend = strings.ToLower(strings.TrimSpace(raw))
		backendConfigured = true
	} else if strings.HasSuffix(strings.ToLower(cfg.path), ".jsonl") {
		// 兼容旧配置：path 指向 audit.jsonl 时继续使用 JSONL 后端。
		cfg.backend = backendJSONL
	}
	if !offline && !backendConfigured && !pathConfigured {
		// #353：升级时未显式配置 backend/path 且目录里已有旧版 audit.jsonl，
		// 自动采用 JSONL 后端，避免静默创建空 audit.db 丢失历史可见性。
		legacy := filepath.Join(cfg.dir, "audit.jsonl")
		if info, err := os.Stat(legacy); err == nil && !info.IsDir() {
			cfg.backend = backendJSONL
			cfg.path = legacy
			cfg.adoptedLegacyJSONL = legacy
		}
	}
	switch cfg.backend {
	case backendSQLite, backendJSONL:
	default:
		return cfg, fmt.Errorf("auditlog: 未知 backend %q（可选 sqlite|jsonl）", cfg.backend)
	}
	if raw, ok := configInt(decoded.RetentionDays); ok && raw > 0 {
		if raw > maxRetentionDays {
			return cfg, fmt.Errorf("auditlog: retention_days %d exceeds limit %d", raw, maxRetentionDays)
		}
		cfg.retentionDays = int(raw)
	}
	if raw, ok := decoded.RetentionInterval.(string); ok && strings.TrimSpace(raw) != "" {
		interval, err := time.ParseDuration(strings.TrimSpace(raw))
		if err != nil || interval <= 0 {
			return cfg, fmt.Errorf("auditlog: retention_interval 无效：%q", raw)
		}
		cfg.retentionInterval = interval
	}
	if cfg.path == "" {
		name := "audit.db"
		if cfg.backend == backendJSONL {
			name = "audit.jsonl"
		}
		cfg.path = filepath.Join(cfg.dir, name)
	}
	return cfg, nil
}

// configInt 把 YAML 数值（int/int64/float64）或字符串安全转换为 int64；
// retention_days 在转 int 前必须先做上限校验（#285）。
func configInt(raw any) (int64, bool) {
	switch value := raw.(type) {
	case int:
		return int64(value), true
	case int64:
		return value, true
	case float64:
		return int64(value), true
	case string:
		parsed, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}

func openStore(cfg config) (auditStore, error) {
	if cfg.backend == backendJSONL {
		return newJSONLStore(cfg.path)
	}
	return newSQLiteStore(cfg.path)
}

// captureRule 只抓取命令与交互事件，普通聊天不进审计日志。
func (p *Plugin) captureRule(c *engine.Context) bool {
	return c.Event().Kind == event.KindInteraction ||
		strings.HasPrefix(strings.TrimSpace(event.Content(c.Event())), "/")
}

func (p *Plugin) capture(c *engine.Context) error {
	rec := recordFromEvent(c.Event(), p.now())
	if err := p.Audit(rec); err != nil {
		// #346：审计是观测路径，存储故障只上报一次，不能让业务事件失败。
		logger := p.logger
		if logger == nil {
			logger = slog.Default()
		}
		logger.Warn("auditlog: capture failed",
			"event_id", c.Event().ID,
			"chat_id", rec.ChatID,
			"user_id", rec.UserID,
			"action", rec.Action,
			"error", err)
	}
	return nil
}

// Audit 实现 plugin.AuditSink：写入一条结构化审计记录。
//
// 记录的 Time 为零时取当前时间，Account 为空时按本插件所属账号补齐；
// Action 为空视为调用方错误并返回错误（Host 只记日志，不影响业务）。
func (p *Plugin) Audit(rec plugin.AuditRecord) error {
	if rec.Action == "" {
		return errors.New("auditlog: action is required")
	}
	if rec.Time.IsZero() {
		rec.Time = p.now()
	}
	rec.Time = rec.Time.UTC()
	if rec.Account == "" {
		rec.Account = p.account
	}
	// 落盘前统一脱敏一次性码与凭据，避免敏感内容进入 JSONL/SQLite。
	rec = redactRecord(rec)
	return p.store.Append(context.Background(), rec)
}

// Search 按 [Filter] 查询审计记录（时间升序，最多 maxQueryLimit 条）。
//
// Since 为零时默认只查保留窗口（retention_days）内的记录。
func (p *Plugin) Search(ctx context.Context, f Filter) ([]Record, error) {
	return p.store.Search(ctx, f.normalize(p.now(), p.retention, maxQueryLimit))
}

// ByUser 查询某个操作者的记录。
func (p *Plugin) ByUser(ctx context.Context, userID string, limit int) ([]Record, error) {
	return p.Search(ctx, Filter{UserID: userID, Limit: limit})
}

// ByAction 查询某类动作的记录（如 permission.grant）。
func (p *Plugin) ByAction(ctx context.Context, action string, limit int) ([]Record, error) {
	return p.Search(ctx, Filter{Action: action, Limit: limit})
}

// Recent 返回最新 n 条记录（时间升序）。
func (p *Plugin) Recent(ctx context.Context, n int) ([]Record, error) {
	if n <= 0 {
		n = defaultQueryLimit
	}
	if n > maxQueryLimit {
		n = maxQueryLimit
	}
	return p.store.Recent(ctx, n)
}

// Stats 统计 since 之后的记录数；since 为零时按保留窗口。
func (p *Plugin) Stats(ctx context.Context, since time.Time) (Stats, error) {
	if since.IsZero() {
		since = retentionCutoff(p.now(), p.retention)
	}
	return p.store.Stats(ctx, since)
}

// Export 把保留窗口内的记录导出为 JSONL，返回文件路径与条数。
//
// limit<=0 时导出至多 maxExportLimit 条；文件落在 <dir>/exports/ 下，
// 使用 CreateTemp 保证并发/重复导出不会覆盖已有文件。
func (p *Plugin) Export(ctx context.Context, limit int) (string, int, error) {
	if p.offline {
		// #345：离线回放禁止向生产数据目录写导出文件。
		return "", 0, errors.New("auditlog: 离线回放模式禁止导出")
	}
	if limit <= 0 || limit > maxExportLimit {
		limit = maxExportLimit
	}
	f := Filter{Limit: limit}.normalize(p.now(), p.retention, maxExportLimit)
	recs, err := p.store.Search(ctx, f)
	if err != nil {
		return "", 0, err
	}
	dir := filepath.Join(p.dir, "exports")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", 0, fmt.Errorf("auditlog: export dir: %w", err)
	}
	stamp := p.now().UTC().Format("20060102-150405")
	out, err := os.CreateTemp(dir, "audit-"+stamp+"-*.jsonl")
	if err != nil {
		return "", 0, fmt.Errorf("auditlog: export: %w", err)
	}
	path := out.Name()
	if err := writeJSONL(out, recs); err != nil {
		_ = out.Close()
		_ = os.Remove(path)
		return "", 0, err
	}
	if err := out.Close(); err != nil {
		return "", 0, err
	}
	return path, len(recs), nil
}

// runRetention 执行一轮保留清理。
func (p *Plugin) runRetention(ctx context.Context) {
	cutoff := retentionCutoff(p.now(), p.retention)
	if _, err := p.store.Cleanup(ctx, cutoff); err != nil && p.logger != nil {
		p.logger.Warn("auditlog: retention cleanup failed", "backend", p.backend, "error", err)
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

// Close 实现 io.Closer；Host 在 Teardown 时自动调用。
// Resources.Close 先停止后台清理并等待退出，再通过 LIFO cleanup 关闭存储。
func (p *Plugin) Close() error {
	return p.initResources(nil).Close(context.Background())
}
