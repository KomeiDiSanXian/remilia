// Package updater 提供 Remilia v2 的自更新插件：Release 检查、校验、
// 分阶段替换、重启与回滚。
//
// 命令（需要 admin 或 updater.manage 权限）：
//   - /update check     检查当前 channel 是否有新版本；
//   - /update status    查看版本、channel、待确认更新、备份与最近记录；
//   - /update apply     下载 → 校验 → 写入 <exe>.new → 拉起重启器；
//   - /update rollback  用最近一次成功版本的备份替换当前二进制并重启。
//
// 安全边界：
//   - Release 检查只接受 tag 形如 remilia-v<semver> 的分发版；
//   - 下载只走 HTTPS（显式配置 http://127.0.0.1 的本地镜像除外）；
//   - 默认必须通过 checksums.txt 的 sha256；配置 attestation_command 后
//     还必须通过 `gh attestation verify` 等来源校验；
//   - 当前二进制在替换前不会被修改：先写 <exe>.new 与 pending.json，
//     重启器等旧进程退出后才做改名；启动失败时恢复 <exe>.bak-<version>；
//   - 任何检查/校验失败都保持当前进程与文件原样。
//
// 持久化：
//   - pending.json 位于 plugins.updater.data_dir，记录 from/to/backup/new/pid/
//     started_at/attempts；由新进程在 Setup 中确认或回滚；
//   - last_good、history（有界）与 last_check 位于 state 命名空间 updater；
//   - <exe>.new、<exe>.bak-*、<exe>.updater.lock 与重启器脚本位于 exe 同目录/
//     data_dir，属于进程级文件，不写入账号 v1 data 目录。
package updater

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	defaultRepo      = "KomeiDiSanXian/remilia"
	defaultChannel   = "stable"
	defaultAPIBase   = "https://api.github.com"
	defaultBootGrace = 60 * time.Second

	// downloadTimeout 是单个资产下载的上限；API 请求使用更短的超时。
	downloadTimeout = 10 * time.Minute
	// shutdownDelay 给最终回复和 outbox 留出落盘时间。
	shutdownDelay = time.Second

	stateNamespace = "updater"
	historyLimit   = 20
)

// config 是 plugins.updater 的运行时配置。
type config struct {
	repo               string
	channel            string
	apiBase            string
	allowPrerelease    bool
	allowDowngrade     bool
	checksum           bool
	attestationCommand string
	apiToken           string
	dataDir            string
	restartArgs        []string
	bootGrace          time.Duration
}

// Plugin 是账号级 updater 实例。
//
// 账号级实例只负责命令与状态；二进制替换、pending 标记与备份是进程级资源，
// 因此写入 exe 同目录/账号 data_dir，并用 updater.lock 防止多账号并发更新。
type Plugin struct {
	cfg     config
	dataDir string

	engine *engine.Engine
	store  state.Store
	audit  func(plugin.AuditRecord)
	logger *slog.Logger

	version plugin.VersionInfo
	offline bool
	drain   func() bool

	client         *githubClient
	downloadClient *http.Client
	requireHTTPS   bool

	// 以下字段可注入，测试不触碰真实进程/网络文件。
	executable     func() (string, error)
	execCommand    func(context.Context, string, ...string) *exec.Cmd
	spawnRestarter func(restartPlan) error
	alive          func(int) bool
	shutdown       func()
	afterUpdate    func()
	shutdownDelay  time.Duration
	now            func() time.Time

	updating atomic.Bool
	stateMu  sync.Mutex
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:      "v2",
			Name:            "updater",
			Version:         "2.0.0",
			Description:     "自更新：Release 检查、校验、分阶段替换、重启与回滚（/update）",
			Scope:           plugin.ScopeAccount,
			Source:          plugin.SourceBuiltin,
			Isolation:       plugin.IsolationInProc,
			StateNamespaces: []string{"updater"},
		},
		ConfigSchema: []plugin.ConfigField{
			{Key: "repo", Type: plugin.ConfigTypeString, Default: defaultRepo,
				Description: "GitHub 仓库（owner/repo）"},
			{Key: "channel", Type: plugin.ConfigTypeString, Default: defaultChannel,
				Description: "发布通道：stable | rc | beta"},
			{Key: "api_base", Type: plugin.ConfigTypeString, Default: defaultAPIBase,
				Description: "GitHub API 根地址；仅测试/本地镜像可用 http://127.0.0.1"},
			{Key: "allow_prerelease", Type: plugin.ConfigTypeBool, Default: false,
				Description: "忽略 channel 限制，接受任意预发布版本"},
			{Key: "allow_downgrade", Type: plugin.ConfigTypeBool, Default: false,
				Description: "允许 apply 安装低于当前 distribution 版本的 Release"},
			{Key: "checksum", Type: plugin.ConfigTypeBool, Default: true,
				Description: "要求 checksums.txt 的 sha256 校验（关闭时必须配置 attestation_command）"},
			{Key: "attestation_command", Type: plugin.ConfigTypeString, Default: "",
				Description: "来源校验命令（如 gh）；执行 <cmd> attestation verify <file> --repo <repo>"},
			{Key: "api_token", Type: plugin.ConfigTypeString, Default: "",
				Description: "可选 GitHub API Bearer token（支持 secret 引用；不写入日志/错误/审计）"},
			{Key: "data_dir", Type: plugin.ConfigTypeString, Default: "",
				Description: "pending 标记/重启器日志目录；默认 data/<tenant>/<platform>/<account>/updater"},
			{Key: "restart_args", Type: plugin.ConfigTypeStringList, Default: []string{},
				Description: "重启新进程时使用的参数；空表示沿用当前 os.Args[1:]"},
			{Key: "boot_grace", Type: plugin.ConfigTypeDuration, Default: defaultBootGrace.String(),
				Description: "新进程启动确认宽限；超过后版本不匹配则回滚"},
		},
		Setup: func(pctx *plugin.Context) (any, error) {
			return setup(pctx)
		},
	}
}

func setup(pctx *plugin.Context) (*Plugin, error) {
	if pctx.Engine == nil {
		return nil, errors.New("updater: engine is required")
	}
	cfg, err := loadConfig(pctx.Config)
	if err != nil {
		return nil, err
	}
	if cfg.dataDir == "" {
		cfg.dataDir = defaultDataDir(pctx.Account)
	}
	if abs, err := filepath.Abs(cfg.dataDir); err == nil {
		cfg.dataDir = abs
	}
	offline := offlineFromServices(pctx.Services)
	if !offline {
		if err := os.MkdirAll(cfg.dataDir, 0o755); err != nil {
			return nil, fmt.Errorf("updater: 创建数据目录 %s 失败: %w", cfg.dataDir, err)
		}
	}
	store := pctx.State
	if store == nil {
		store = state.NewMemory()
	}
	logger := pctx.Logger
	if logger == nil {
		logger = slog.Default()
	}
	p := &Plugin{
		cfg:            cfg,
		dataDir:        cfg.dataDir,
		engine:         pctx.Engine,
		store:          store,
		audit:          pctx.Audit,
		logger:         logger,
		version:        versionFromServices(pctx.Services),
		offline:        offline,
		drain:          drainFromServices(pctx.Services),
		requireHTTPS:   requiresHTTPS(cfg.apiBase),
		downloadClient: &http.Client{Timeout: downloadTimeout, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}},
		executable:     os.Executable,
		execCommand:    exec.CommandContext,
		alive:          processAlive,
		shutdown:       shutdownFromServices(pctx.Services),
		shutdownDelay:  shutdownDelay,
		now:            time.Now,
	}
	p.client = newGitHubClientWithToken(cfg.apiBase, cfg.repo, p.requireHTTPS, cfg.apiToken)
	p.spawnRestarter = p.startRestarter
	p.afterUpdate = p.defaultAfterUpdate
	if !offline {
		p.handlePending(pctx.Ctx)
	}
	p.registerCommands(pctx)
	return p, nil
}

func (p *Plugin) registerCommands(pctx *plugin.Context) {
	def := command.Definition{
		Name:        "update",
		Usage:       "/update <check|status|apply|rollback>",
		Summary:     "检查、应用并回滚 Remilia 更新",
		Description: "从 GitHub Releases 检查新版本；校验 checksum/attestation 后分阶段替换二进制并重启，失败时回滚。",
		Category:    "运维",
		Permissions: []string{"admin", "updater.manage"},
		Subcommands: []command.Subcommand{
			{Name: "check", Usage: "/update check", Summary: "检查当前 channel 是否有新版本"},
			{Name: "status", Usage: "/update status", Summary: "查看版本、channel、待确认更新与备份"},
			{Name: "apply", Usage: "/update apply", Summary: "下载、校验并安排重启更新"},
			{Name: "rollback", Usage: "/update rollback", Summary: "回滚到最近一次成功版本的备份"},
		},
		Examples: []string{"/update check", "/update status", "/update apply", "/update rollback"},
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		pctx.Engine.OnDefinition(kind, def).
			ID("updater/" + string(kind)).
			OnDenied(func(c *engine.Context) error {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin（或 updater.manage）权限。"})
			}).
			Handle(p.handleCommand)
	}
}

func (p *Plugin) handleCommand(c *engine.Context) error {
	if p.offline {
		return p.reply(c, "离线回放模式禁用更新器命令（不会访问 GitHub 或修改二进制）。")
	}
	args := c.Args()
	if len(args) == 0 {
		return p.reply(c, p.usage())
	}
	switch strings.ToLower(args[0]) {
	case "check":
		return p.handleCheck(c)
	case "status":
		return p.handleStatus(c)
	case "apply":
		return p.handleApply(c)
	case "rollback":
		return p.handleRollback(c)
	default:
		return p.reply(c, p.usage())
	}
}

func (p *Plugin) usage() string {
	return "用法：/update check|status|apply|rollback"
}

func (p *Plugin) reply(c *engine.Context, text string) error {
	return c.Reply(event.Segment{Type: event.SegmentText, Text: text})
}

// handleCheck 检查 channel 下最高版本并给出可操作结论。
func (p *Plugin) handleCheck(c *engine.Context) error {
	ctx, cancel := context.WithTimeout(c.Context(), 45*time.Second)
	defer cancel()
	current := p.currentVersion()
	cand, err := p.fetchLatest(ctx)
	if err != nil {
		p.auditAction(c, "updater.check", map[string]any{
			"channel": p.cfg.channel,
			"current": current,
			"result":  "error",
			"error":   err.Error(),
		})
		return p.reply(c, "检查更新失败："+err.Error()+"\n离线环境请参考 docs/04-operations/UPDATER.md 手动安装。")
	}
	p.saveLastCheck(ctx, lastCheck{At: p.now(), Version: cand.version.String(), Channel: p.cfg.channel})
	text := p.checkMessage(current, cand)
	p.auditAction(c, "updater.check", map[string]any{
		"channel": p.cfg.channel,
		"current": current,
		"target":  cand.version.String(),
		"result":  "ok",
	})
	return p.reply(c, text)
}

func (p *Plugin) checkMessage(current string, cand *candidate) string {
	target := cand.version.String()
	cmp, known := compareVersions(current, cand.version)
	if !known {
		return fmt.Sprintf("发现可安装版本 %s（当前版本 %s 无法解析）；channel=%s。发送 /update apply 安装。",
			target, current, p.cfg.channel)
	}
	switch {
	case cmp > 0:
		return fmt.Sprintf("发现新版本：%s → %s（channel=%s）。发送 /update apply 安装。",
			current, target, p.cfg.channel)
	case cmp == 0:
		return fmt.Sprintf("已是最新版本 %s（channel=%s）。", current, p.cfg.channel)
	default:
		if p.cfg.allowDowngrade {
			return fmt.Sprintf("远端最高版本 %s 低于当前 %s；allow_downgrade=true，/update apply 可降级。",
				target, current)
		}
		return fmt.Sprintf("远端最高版本 %s 低于当前 %s；默认拒绝降级（plugins.updater.allow_downgrade）。",
			target, current)
	}
}

// handleApply 执行完整更新流程。任何失败都保持当前进程与二进制原样。
func (p *Plugin) handleApply(c *engine.Context) error {
	if err := p.preflightUpdate(); err != nil {
		p.auditAction(c, "updater.apply", map[string]any{"result": "error", "error": err.Error()})
		return p.reply(c, "更新被拒绝："+err.Error())
	}
	if !p.updating.CompareAndSwap(false, true) {
		return p.reply(c, "已有更新/回滚流程正在进行，请稍候。")
	}
	defer p.updating.Store(false)

	exePath, err := p.executable()
	if err != nil {
		p.auditAction(c, "updater.apply", map[string]any{"result": "error", "error": err.Error()})
		return p.reply(c, "更新失败：无法定位可执行文件："+err.Error())
	}
	if err := p.reply(c, fmt.Sprintf("正在检查并下载 %s 通道更新，请稍候...", p.cfg.channel)); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Context()), 20*time.Minute)
	defer cancel()
	outcome, err := p.applyUpdate(ctx, exePath)
	if err != nil {
		p.auditAction(c, "updater.apply", map[string]any{
			"current": p.currentVersion(),
			"result":  "error",
			"error":   err.Error(),
		})
		return p.reply(c, "更新失败："+err.Error())
	}
	p.auditAction(c, "updater.apply", map[string]any{
		"from":   outcome.From,
		"to":     outcome.To,
		"asset":  outcome.Asset,
		"backup": outcome.Backup,
		"pid":    outcome.PID,
		"result": "staged",
	})
	text := fmt.Sprintf("更新已就绪：%s → %s。进程即将重启；若新版本启动失败，重启器会恢复 %s。",
		outcome.From, outcome.To, filepath.Base(outcome.Backup))
	if err := p.reply(c, text); err != nil {
		return err
	}
	p.afterUpdate()
	return nil
}

// handleRollback 用最近一次成功版本的备份替换当前二进制并重启。
func (p *Plugin) handleRollback(c *engine.Context) error {
	if err := p.preflightUpdate(); err != nil {
		p.auditAction(c, "updater.rollback", map[string]any{"result": "error", "error": err.Error()})
		return p.reply(c, "回滚被拒绝："+err.Error())
	}
	if !p.updating.CompareAndSwap(false, true) {
		return p.reply(c, "已有更新/回滚流程正在进行，请稍候。")
	}
	defer p.updating.Store(false)

	exePath, err := p.executable()
	if err != nil {
		p.auditAction(c, "updater.rollback", map[string]any{"result": "error", "error": err.Error()})
		return p.reply(c, "回滚失败：无法定位可执行文件："+err.Error())
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Context()), 20*time.Minute)
	defer cancel()
	outcome, err := p.rollbackUpdate(ctx, exePath)
	if err != nil {
		p.auditAction(c, "updater.rollback", map[string]any{
			"current": p.currentVersion(),
			"result":  "error",
			"error":   err.Error(),
		})
		return p.reply(c, "回滚失败："+err.Error())
	}
	p.auditAction(c, "updater.rollback", map[string]any{
		"from":   outcome.From,
		"to":     outcome.To,
		"backup": outcome.Backup,
		"pid":    outcome.PID,
		"result": "staged",
	})
	text := fmt.Sprintf("回滚已就绪：%s → %s。进程即将重启。", outcome.From, outcome.To)
	if err := p.reply(c, text); err != nil {
		return err
	}
	p.afterUpdate()
	return nil
}

func (p *Plugin) handleStatus(c *engine.Context) error {
	current := p.currentVersion()
	lines := []string{
		"更新器状态",
		fmt.Sprintf("当前版本：%s（framework %s）", current, p.frameworkVersion()),
		fmt.Sprintf("更新源：%s（channel=%s，prerelease=%t，downgrade=%t）",
			p.cfg.repo, p.cfg.channel, p.cfg.allowPrerelease, p.cfg.allowDowngrade),
		"校验策略：" + p.verificationSummary(),
		"数据目录：" + p.dataDir,
	}
	if p.offline {
		lines = append(lines, "运行模式：离线回放（禁止自更新）")
	}
	if p.isDraining() {
		lines = append(lines, "drain：是（apply/rollback 会被拒绝）")
	}
	if last, ok := p.loadLastCheck(c.Context()); ok {
		lines = append(lines, fmt.Sprintf("上次检查：%s → %s（%s）",
			last.At.Format("2006-01-02 15:04:05"), last.Version, last.Channel))
	} else {
		lines = append(lines, "上次检查：尚未检查")
	}
	if good, ok := p.lastGood(c.Context()); ok && good != "" {
		lines = append(lines, "最近成功版本："+good)
	}
	pending, err := readPending(pendingPath(p.dataDir))
	switch {
	case err != nil:
		lines = append(lines, "待确认更新：标记读取失败："+err.Error())
	case pending != nil:
		lines = append(lines, fmt.Sprintf("待确认更新：%s → %s（发起于 %s，attempts=%d）",
			pending.From, pending.To, pending.StartedAt.Format("2006-01-02 15:04:05"), pending.Attempts))
	default:
		lines = append(lines, "待确认更新：无")
	}
	if exePath, err := p.executable(); err == nil {
		if backups := listBackups(exePath); len(backups) > 0 {
			names := make([]string, 0, len(backups))
			for _, b := range backups {
				names = append(names, b.Version)
			}
			lines = append(lines, "可用备份："+strings.Join(names, ", "))
		} else {
			lines = append(lines, "可用备份：无")
		}
	}
	if history := p.history(c.Context()); len(history) > 0 {
		lines = append(lines, "最近记录：")
		for i := len(history) - 1; i >= 0 && i >= len(history)-5; i-- {
			h := history[i]
			line := fmt.Sprintf("- %s %s %s→%s %s",
				h.At.Format("2006-01-02 15:04"), h.Action, h.From, h.To, h.Result)
			if h.Detail != "" {
				line += "（" + h.Detail + "）"
			}
			lines = append(lines, line)
		}
	}
	return p.reply(c, strings.Join(lines, "\n"))
}

func (p *Plugin) verificationSummary() string {
	parts := make([]string, 0, 2)
	if p.cfg.checksum {
		parts = append(parts, "sha256(checksums.txt)")
	}
	if fields := strings.Fields(p.cfg.attestationCommand); len(fields) > 0 {
		parts = append(parts, "attestation("+fields[0]+")")
	}
	if len(parts) == 0 {
		return "无（配置校验会拒绝）"
	}
	return strings.Join(parts, " + ")
}

var errNodeDraining = errors.New("节点正在 drain（#236），拒绝更新；请等待迁移/租约释放完成")

func (p *Plugin) preflightUpdate() error {
	if p.offline {
		return errors.New("离线回放模式禁止自更新")
	}
	if err := p.checkDrain(); err != nil {
		return err
	}
	return nil
}

// checkDrain 在更新/回滚关键写入点前重新确认节点未进入 drain。
func (p *Plugin) checkDrain() error {
	if p.isDraining() {
		return errNodeDraining
	}
	return nil
}

func (p *Plugin) isDraining() bool {
	return p.drain != nil && p.drain()
}

func (p *Plugin) currentVersion() string {
	v := strings.TrimSpace(p.version.Distribution)
	if v == "" {
		return "dev"
	}
	return v
}

func (p *Plugin) frameworkVersion() string {
	v := strings.TrimSpace(p.version.Framework)
	if v == "" {
		return "dev"
	}
	return v
}

func (p *Plugin) auditAction(c *engine.Context, action string, meta map[string]any) {
	if p.audit == nil {
		return
	}
	ev := c.Event()
	p.audit(plugin.AuditRecord{
		Time:    p.now().UTC(),
		UserID:  ev.Sender.ID,
		ChatID:  ev.Chat.ID,
		Action:  action,
		Content: strings.TrimSpace(event.Content(ev)),
		Account: ev.AccountRef().Key(),
		Meta:    meta,
	})
}

func (p *Plugin) defaultAfterUpdate() {
	delay := p.shutdownDelay
	go func() {
		if delay > 0 {
			time.Sleep(delay)
		}
		if p.shutdown != nil {
			p.shutdown()
		}
	}()
}

func defaultDataDir(account *identity.AccountRef) string {
	if account == nil {
		return filepath.Join("data", "updater")
	}
	return filepath.Join("data", account.Tenant, account.Platform, account.Account, "updater")
}

func loadConfig(raw map[string]any) (config, error) {
	cfg := config{
		repo:      defaultRepo,
		channel:   defaultChannel,
		apiBase:   defaultAPIBase,
		checksum:  true,
		bootGrace: defaultBootGrace,
	}
	if raw != nil {
		cfg.repo = configString(raw, "repo", cfg.repo)
		cfg.channel = strings.ToLower(strings.TrimSpace(configString(raw, "channel", cfg.channel)))
		cfg.apiBase = strings.TrimRight(configString(raw, "api_base", cfg.apiBase), "/")
		cfg.allowPrerelease = configBool(raw, "allow_prerelease", cfg.allowPrerelease)
		cfg.allowDowngrade = configBool(raw, "allow_downgrade", cfg.allowDowngrade)
		cfg.checksum = configBool(raw, "checksum", cfg.checksum)
		cfg.attestationCommand = strings.TrimSpace(configString(raw, "attestation_command", ""))
		cfg.apiToken = strings.TrimSpace(configString(raw, "api_token", ""))
		cfg.dataDir = strings.TrimSpace(configString(raw, "data_dir", ""))
		cfg.restartArgs = configStrings(raw, "restart_args")
		if value, ok := raw["boot_grace"]; ok {
			switch v := value.(type) {
			case time.Duration:
				cfg.bootGrace = v
			case string:
				parsed, err := time.ParseDuration(strings.TrimSpace(v))
				if err != nil {
					return config{}, fmt.Errorf("updater: boot_grace 不是合法时长 %q: %w", v, err)
				}
				cfg.bootGrace = parsed
			default:
				return config{}, fmt.Errorf("updater: boot_grace 类型错误 %T", value)
			}
		}
	}
	switch cfg.channel {
	case "stable", "rc", "beta":
	default:
		return config{}, fmt.Errorf("updater: channel 必须是 stable|rc|beta，got %q", cfg.channel)
	}
	owner, repo, err := splitRepo(cfg.repo)
	if err != nil {
		return config{}, fmt.Errorf("updater: repo: %w", err)
	}
	if owner == "" || repo == "" {
		return config{}, errors.New("updater: repo 必须是 owner/repo")
	}
	if cfg.bootGrace < 0 {
		return config{}, errors.New("updater: boot_grace 不能为负")
	}
	if !cfg.checksum && cfg.attestationCommand == "" {
		return config{}, errors.New("updater: checksum=false 时必须配置 attestation_command（至少保留一种来源校验）")
	}
	if strings.ContainsAny(cfg.apiToken, "\r\n") {
		return config{}, errors.New("updater: api_token 不能包含换行")
	}
	if err := validateAPIBase(cfg.apiBase); err != nil {
		return config{}, err
	}
	if err := validateRestartArgs(cfg.restartArgs); err != nil {
		return config{}, err
	}
	return cfg, nil
}

func validateAPIBase(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("updater: api_base 不是合法 URL: %q", raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		host := u.Hostname()
		if host == "127.0.0.1" || host == "::1" || strings.EqualFold(host, "localhost") {
			return nil
		}
		return fmt.Errorf("updater: api_base 必须使用 https（仅回环地址允许 http）: %q", raw)
	default:
		return fmt.Errorf("updater: api_base scheme 必须是 http(s)，got %q", u.Scheme)
	}
}

func validateRestartArgs(args []string) error {
	for i, arg := range args {
		if strings.ContainsAny(arg, "\x00\r\n") {
			return fmt.Errorf("updater: restart_args[%d] 不能包含换行或 NUL", i)
		}
		if runtime.GOOS == "windows" && strings.Contains(arg, `"`) {
			return fmt.Errorf("updater: restart_args[%d] 在 Windows 上不能包含双引号", i)
		}
	}
	return nil
}

func requiresHTTPS(apiBase string) bool {
	u, err := url.Parse(apiBase)
	if err != nil {
		return true
	}
	return !strings.EqualFold(u.Scheme, "http")
}

func versionFromServices(services map[string]any) plugin.VersionInfo {
	switch v := services[plugin.ServiceVersion].(type) {
	case plugin.VersionInfo:
		return v
	case *plugin.VersionInfo:
		if v != nil {
			return *v
		}
	}
	return plugin.VersionInfo{}
}

func offlineFromServices(services map[string]any) bool {
	v, _ := services[plugin.ServiceOffline].(bool)
	return v
}

func shutdownFromServices(services map[string]any) func() {
	switch v := services[plugin.ServiceShutdown].(type) {
	case func():
		return v
	case context.CancelFunc:
		return func() { v() }
	}
	return defaultShutdown
}

// drainFromServices 接受 func() bool 或 bool；兼容 "draining" 与 "drain_check"。
func drainFromServices(services map[string]any) func() bool {
	for _, key := range []string{plugin.ServiceDraining, "drain_check"} {
		switch v := services[key].(type) {
		case func() bool:
			return v
		case bool:
			value := v
			return func() bool { return value }
		}
	}
	return nil
}

func configString(raw map[string]any, key, def string) string {
	if v, ok := raw[key].(string); ok {
		return v
	}
	return def
}

func configBool(raw map[string]any, key string, def bool) bool {
	if v, ok := raw[key].(bool); ok {
		return v
	}
	return def
}

func configStrings(raw map[string]any, key string) []string {
	switch v := raw[key].(type) {
	case []string:
		return append([]string(nil), v...)
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}
