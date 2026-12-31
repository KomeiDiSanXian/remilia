// Package app 提供 v2 分发版的配置解析与账号级运行时构造。
//
// cmd/remilia（生产入口）、cmd/remilia-replay（离线回放，见 #231）和测试共用
// 这里的构造逻辑，避免两套 wiring 漂移；配置 schema 只增不改。
package app

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/pkgmgr"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
	"github.com/KomeiDiSanXian/remilia/v2/qos"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/secret"
	"github.com/KomeiDiSanXian/remilia/v2/transport/onebot"
	"github.com/KomeiDiSanXian/remilia/v2/transport/qq"
)

// Config 是 v2 节点/账号配置。
type Config struct {
	Version  int             `yaml:"version"`
	Node     NodeConfig      `yaml:"node"`
	Logging  LoggingConfig   `yaml:"logging"`
	Reload   ReloadConfig    `yaml:"reload"`
	Accounts []AccountConfig `yaml:"accounts"`
	HA       HAConfig        `yaml:"ha"`
	State    StateConfig     `yaml:"state"`
	Media    MediaConfig     `yaml:"media"`
	// Identity 是跨平台身份图（#234）的 opt-in 配置；默认关闭，保持账号级隔离。
	Identity      IdentityConfig            `yaml:"identity"`
	DLQ           DLQConfig                 `yaml:"dlq"`
	I18N          I18NConfig                `yaml:"i18n"`
	Admin         AdminConfig               `yaml:"admin"`
	Observability ObservabilityConfig       `yaml:"observability"`
	Placement     PlacementConfig           `yaml:"placement"`
	TUI           TUIConfig                 `yaml:"tui"`
	Egress        EgressConfig              `yaml:"egress"`
	QoS           QoSConfig                 `yaml:"qos"`
	Replay        ReplayConfig              `yaml:"replay"`
	Scheduler     SchedulerConfig           `yaml:"scheduler"`
	Plugins       map[string]map[string]any `yaml:"plugins"`
	// ExternalPlugins 声明通过 plugin/wasm 加载的外部 WASM 插件（#186）。
	// 这里只描述定位信息；Manifest 的 source/isolation 由加载器固定为
	// wasm/sandbox，避免配置绕过运行时校验。
	ExternalPlugins []ExternalPluginConfig `yaml:"external_plugins"`
	// PluginTrust 对应 plugins.trust（#239）。该键是保留名，不是插件配置，
	// 在 ParseConfig 中从 Plugins 提取后单独校验。
	PluginTrust trust.Config `yaml:"-"`
	// PluginRegistry 对应 plugins.registry（#427）。同为保留键，配置插件包
	// 管理器源/目录/通道；未配置时保持手工 external_plugins 工作流不变。
	PluginRegistry pkgmgr.Config `yaml:"-"`
	// Secrets 是密钥 provider/引用解析与可选信封加密配置（#429）；默认零值不改变行为。
	Secrets    secret.Config `yaml:"secrets"`
	secretMeta *secretMeta   `yaml:"-"`
}

// ExternalPluginConfig 是一个外部 WASM 插件的配置项。
//
// 必须提供 name 与 path；version 默认 0.0.0（配置了 plugins.trust 时必须与
// 签名用的 manifest 版本一致），scope 默认 account（事件桥接需要 Host 提供
// engine），events 默认 group_message/private_message/guild_message/interaction。
//
// capabilities 显式授予 WASM 能力（state/config/scheduler/audit/http/media/i18n），
// 默认空表示不授予任何能力（#424）。limits 暴露沙箱资源限制，http 配置受控
// HTTP 的 allowlist/大小/超时/secret 引用；零值使用 plugin/wasm 安全默认值。
type ExternalPluginConfig struct {
	Name    string `yaml:"name"`
	Path    string `yaml:"path"`
	Version string `yaml:"version"`
	Scope   string `yaml:"scope"`
	// Events 是投递给 guest 的事件类型；空表示默认的
	// group_message/private_message/guild_message/interaction。
	Events []string `yaml:"events"`
	// Capabilities 是显式能力授予列表；默认不授予任何能力。
	Capabilities []string `yaml:"capabilities"`
	// StateSchemaVersion 是插件持久化状态的 schema 版本（#649，可选）。
	// 外部 WASM 插件当前没有状态迁移 ABI，必须保持 0/省略；>0 在配置校验、
	// 注册、WASM 加载与 pkgmgr 阶段显式拒绝（#676）。
	StateSchemaVersion int `yaml:"state_schema_version,omitempty"`
	// ConfigSchema 声明 plugins.<name> 的配置字段校验规则（可选）。
	ConfigSchema []plugin.ConfigField `yaml:"config_schema"`
	// Limits 是沙箱资源限制覆盖（可选，零值使用默认值）。
	Limits ExternalPluginLimitsConfig `yaml:"limits"`
	// HTTP 是 http 能力的策略（仅在 capabilities 包含 http 时生效）。
	HTTP ExternalPluginHTTPConfig `yaml:"http"`
}

// ExternalPluginLimitsConfig 是外部 WASM 插件的 YAML 沙箱限制（#424）。
type ExternalPluginLimitsConfig struct {
	// CallTimeout 是单次调用超时（如 5s）；空使用默认 5s。
	CallTimeout string `yaml:"call_timeout"`
	// MaxModuleBytes 是 .wasm 文件字节上限；0 使用默认 50 MiB。
	MaxModuleBytes int64 `yaml:"max_module_bytes"`
	// MaxConcurrency 是同一实例允许的最大并发调用数；0 使用默认 8。
	MaxConcurrency int `yaml:"max_concurrency"`
	// MemoryLimitPages 是线性内存页上限（64 KiB/页）；0 使用默认 256。
	MemoryLimitPages uint32 `yaml:"memory_limit_pages"`
	// ResponseSizeMax 是单次 handle 响应字节上限；0 使用默认 1 MiB。
	ResponseSizeMax uint32 `yaml:"response_size_max"`
}

// ExternalPluginHTTPConfig 是外部 WASM 插件受控 HTTP 的策略（#424）。
type ExternalPluginHTTPConfig struct {
	AllowedHosts     []string          `yaml:"allowed_hosts"`
	AllowedSchemes   []string          `yaml:"allowed_schemes"`
	AllowedMethods   []string          `yaml:"allowed_methods"`
	AllowedHeaders   []string          `yaml:"allowed_headers"`
	MaxRequestBytes  int64             `yaml:"max_request_bytes"`
	MaxResponseBytes int64             `yaml:"max_response_bytes"`
	Timeout          string            `yaml:"timeout"`
	Secrets          map[string]string `yaml:"secrets"`
	// AllowPrivateNetworks 显式允许受控 HTTP 连接回环/私有/链路本地/ULA/CGNAT 等
	// 非公网地址（#683）。默认 false：拒绝所有非公网及已知云元数据地址；即使
	// 为 true，已知云元数据地址与多播/未指定地址仍被拒绝。
	AllowPrivateNetworks bool `yaml:"allow_private_networks"`
}

// LoggingConfig 是进程日志配置。
//
// 所有字段都属于可热加载子集：修改后由配置监听器原地替换 handler，
// 已经通过 Logger() 取得的 *slog.Logger 同步生效，不需要重启进程。
type LoggingConfig struct {
	// Level 是 debug | info | warn | error；默认 info。
	Level string `yaml:"level"`
	// Format 是 text | json；默认 text。
	Format string `yaml:"format"`
	// File 非空时把日志追加写入该文件（目录自动创建，文件权限 0600）。
	// 配置 file 时仍然保留 console 输出：slog 与标准库 log 同时写文件和 stderr，
	// 这样前台运行和集中采集都能看到完整日志。
	File string `yaml:"file"`
	// AddSource 为 true 时每条日志附加 source=<file:line>。
	AddSource bool `yaml:"add_source"`
}

// ReloadConfig 是配置热加载（轮询）配置。
//
// enabled 与 interval 本身只在启动时读取：关闭状态下不会启动监听协程，
// 运行期修改这两项需要重启进程（见 docs/02-user-guides/CONFIG_RELOAD.md）。
type ReloadConfig struct {
	// Enabled 控制是否启动配置文件轮询监听；默认 false。
	Enabled bool `yaml:"enabled"`
	// Interval 是轮询间隔，默认 2s；最小 1s，避免高频 stat/read。
	Interval string `yaml:"interval"`
}

// ObservabilityConfig 是 tracing / pprof / coredump 配置。
//
// 修改这些字段需要重启进程；热加载由 #179 统一处理。
type ObservabilityConfig struct {
	Tracing  TracingConfig  `yaml:"tracing"`
	PProf    PProfConfig    `yaml:"pprof"`
	CoreDump CoreDumpConfig `yaml:"coredump"`
}

// TracingConfig 是 OpenTelemetry OTLP/HTTP tracing 配置。
type TracingConfig struct {
	// SampleRatio 是采样比例；nil 在启用时默认 1.0，必须为有限且位于 [0,1]
	// 的值，NaN/±Inf 无论 tracing 是否启用都会被校验拒绝（#681）。
	SampleRatio *float64          `yaml:"sample_ratio"`
	Headers     map[string]string `yaml:"headers"`
	Endpoint    string            `yaml:"endpoint"`
	ServiceName string            `yaml:"service_name"`
	Enabled     bool              `yaml:"enabled"`
	Insecure    bool              `yaml:"insecure"`
}

// PProfConfig 是 pprof 配置；默认关闭。
type PProfConfig struct {
	Enabled bool `yaml:"enabled"`
	// Listen 为空时复用 admin.listen；非空时启动独立 listener。
	Listen string `yaml:"listen"`
	// Token 为空时复用首条 admin.tokens owner 规则；非回环监听必须能取到 token。
	Token string `yaml:"token"`
}

// CoreDumpConfig 是 SIGQUIT/SIGABRT dump hook 配置；默认关闭。
type CoreDumpConfig struct {
	Enabled bool   `yaml:"enabled"`
	Dir     string `yaml:"dir"`
}

// DLQConfig 是 handler 死信日志配置。
type DLQConfig struct {
	Enabled bool   `yaml:"enabled"`
	Dir     string `yaml:"dir"` // 每个账号一个 handler.jsonl
	// Retention 是 handler.jsonl 的有界保留/轮转策略；零值使用默认值。
	Retention RetentionConfig `yaml:"retention"`
}

// RetentionConfig 是 JSONL DLQ 的有界保留/轮转配置（egress 与 handler DLQ 共用）。
//
// 零值字段使用有界默认值（256 MiB / 100000 条 / 720h / 3 个归档）；
// disabled: true 显式关闭全部限制，或对单个维度设置负数/0s 关闭该维度。
// archive_dir 非空时把被裁剪的完整记录写入归档并按 max_archives 只保留最新归档。
type RetentionConfig struct {
	Disabled    bool   `yaml:"disabled"`
	MaxBytes    int64  `yaml:"max_bytes"`
	MaxRecords  int    `yaml:"max_records"`
	MaxAge      string `yaml:"max_age"`
	ArchiveDir  string `yaml:"archive_dir"`
	MaxArchives int    `yaml:"max_archives"`
}

func (r *RetentionConfig) applyDefaults() {
	if r == nil || r.Disabled {
		return
	}
	def := egress.DefaultRetentionPolicy()
	if r.MaxBytes == 0 {
		r.MaxBytes = def.MaxBytes
	}
	if r.MaxRecords == 0 {
		r.MaxRecords = def.MaxRecords
	}
	if r.MaxAge == "" {
		r.MaxAge = "720h"
	}
	if r.MaxArchives == 0 {
		r.MaxArchives = def.MaxArchives
	}
}

// Policy 把配置转换为 egress.RetentionPolicy（同时校验 max_age 语法）。
func (r RetentionConfig) Policy() (egress.RetentionPolicy, error) {
	if r.Disabled {
		return egress.RetentionPolicy{Disabled: true}, nil
	}
	def := egress.DefaultRetentionPolicy()
	p := egress.RetentionPolicy{
		MaxBytes:    r.MaxBytes,
		MaxRecords:  r.MaxRecords,
		ArchiveDir:  strings.TrimSpace(r.ArchiveDir),
		MaxArchives: r.MaxArchives,
	}
	if p.MaxBytes == 0 {
		p.MaxBytes = def.MaxBytes
	}
	if p.MaxRecords == 0 {
		p.MaxRecords = def.MaxRecords
	}
	if p.MaxArchives <= 0 {
		p.MaxArchives = def.MaxArchives
	}
	rawAge := strings.TrimSpace(r.MaxAge)
	if rawAge == "" {
		p.MaxAge = def.MaxAge
	} else {
		d, err := time.ParseDuration(rawAge)
		if err != nil {
			return egress.RetentionPolicy{}, fmt.Errorf("invalid max_age %q: %w", rawAge, err)
		}
		if d <= 0 {
			// 负值/0s 关闭按时间保留维度；Policy 中负值表示无限制。
			p.MaxAge = -1
		} else {
			p.MaxAge = d
		}
	}
	return p, nil
}

// I18NConfig 是 locale bundle 配置。
type I18NConfig struct {
	Dir      string `yaml:"dir"`
	Fallback string `yaml:"fallback"`
}

// StateConfig 是通用插件/FSM 状态存储配置。
type StateConfig struct {
	Backend string `yaml:"backend"` // memory | file | sqlite | redis
	Dir     string `yaml:"dir"`     // file/sqlite 后端默认目录（按账号覆盖时用 account.state_dir）
	Addr    string `yaml:"addr"`    // redis 后端；空值回退 spool/lease 地址
	// MaxEntries 仅对 file 后端生效：单个 namespace 的条目上限，0 表示不限制。
	// filestore 每次写入都重写整个 namespace 文件，超过上限后 Put 返回错误，
	// 用于在误用 file 存大状态时快速失败（修复 #181）。
	MaxEntries int `yaml:"max_entries"`
}

// MediaConfig 是内容寻址媒体缓存配置（#238 / 对象存储 #432）。
//
// backend=local（默认）时只有 dir 非空才启用；backend=object 时使用
// object_store 配置的共享 S3 兼容对象存储（dir 可留空，本地文件不自动迁移）。
// 上限/保留时间的 0 值在 applyDefaults 中替换为默认值。
// encrypt_key 支持 hex:/base64:/raw: 前缀，无前缀按 hex→base64→原文解析；
// 密钥不会写入日志或 metrics。
type MediaConfig struct {
	// Backend 选择缓存后端：local（默认）或 object。
	Backend string `yaml:"backend"`
	// Dir 是本地缓存根目录；对象后端模式下忽略（不会自动迁移旧文件）。
	Dir string `yaml:"dir"`
	// MaxBytes 是对象总字节上限；0 使用默认 256MiB。
	MaxBytes int64 `yaml:"max_bytes"`
	// MaxEntries 是对象条数上限；0 使用默认 10000。
	MaxEntries int `yaml:"max_entries"`
	// TTL 是对象保留时间；0 使用默认 168h。
	TTL string `yaml:"ttl"`
	// UploadTTL 是 (platform, account, hash) -> media_id/URL 的缓存保留时间；
	// 0 使用默认 24h。
	UploadTTL string `yaml:"upload_ttl"`
	// EncryptKey 是可选 AES-GCM 密钥（hex:/base64:/raw: 前缀或无前缀
	// hex→base64→原文；16/24/32 字节），保持 RMEDIAC1 兼容读写；密钥不会写入日志。
	EncryptKey string `yaml:"encrypt_key"`
	// Encryption 是多 key 轮换配置（#583）：新写入使用 active_key_id，保留的
	// 旧 key 用于读取历史对象；与 encrypt_key 同时配置时 encrypt_key 仍作为
	// 历史 RMEDIAC1 兼容密钥使用。
	Encryption MediaEncryptionConfig `yaml:"encryption"`
	// GCInterval 是后台 GC 周期；0 使用默认 1h。
	GCInterval string `yaml:"gc_interval"`
	// ObjectStore 是 backend=object 时的共享对象存储配置。
	ObjectStore MediaObjectStoreConfig `yaml:"object_store"`
}

// MediaEncryptionConfig 是媒体缓存多 key 静态加密配置（#583）。
type MediaEncryptionConfig struct {
	// ActiveKeyID 是新写入使用的 key id；只配置一把 key 时可省略。
	ActiveKeyID string `yaml:"active_key_id"`
	// Keys 是候选密钥；轮换期间保留旧 key 以解密历史对象。
	Keys []MediaEncryptionKeyConfig `yaml:"keys"`
}

// MediaEncryptionKeyConfig 是一把带 key id 的媒体加密密钥。
type MediaEncryptionKeyConfig struct {
	ID  string `yaml:"id"`
	Key string `yaml:"key"`
}

// Enabled 报告媒体缓存是否配置。
func (m MediaConfig) Enabled() bool {
	switch m.BackendKind() {
	case "object":
		return true
	case "local":
		return strings.TrimSpace(m.Dir) != ""
	default:
		return false
	}
}

// IdentityConfig 是跨平台身份图（#234）的节点级配置。
//
// identity 默认关闭：关闭时不注入 identity 服务，/link 命令不注册，权限、
// 警告等数据继续按账号 + 平台 UID 存储。启用后身份图是租户级的，同一租户
// 下所有账号共享，因此 /link 关联码可以跨账号兑换。
type IdentityConfig struct {
	// Enabled 控制是否启用跨平台身份图；默认 false。
	Enabled bool `yaml:"enabled"`
	// Backend 是身份图存储：memory | file | redis；默认 memory。
	Backend string `yaml:"backend"`
	// Dir 是 file 后端的目录；默认 data/v2/identity。不同租户按 namespace 隔离。
	Dir string `yaml:"dir"`
	// Addr 是 redis 后端的地址；空值依次回退 state.addr、ha.spool.addr、
	// ha.lease.addr。凭据使用共享 Redis 凭据（RedisCredentials，#536）。
	Addr string `yaml:"addr"`
	// MaxEntries 仅对 file 后端生效：单个租户 identity namespace 的条目上限。
	MaxEntries int `yaml:"max_entries"`
}

// AdminConfig 是 admin API/metrics 配置。
type AdminConfig struct {
	Listen string `yaml:"listen"`
	// Tokens 是命名 token 规则（#187）；每条规则必须显式提供 name/role。
	Tokens []AdminTokenConfig `yaml:"tokens"`
	// AuditPath 是写操作审计 JSONL 路径；admin.listen 非空时默认
	// data/v2/admin-audit.jsonl。
	AuditPath string `yaml:"audit_path"`
	// IdempotencyPath 是 Idempotency-Key 记录文件；admin.listen 非空时默认
	// data/v2/admin-idempotency.json。
	IdempotencyPath string `yaml:"idempotency_path"`
	// IdempotencyTTL 是幂等记录保留时间；默认 24h。
	IdempotencyTTL string `yaml:"idempotency_ttl"`
	// PluginHealthAffectsReady 为 true 时，插件上报 unhealthy 会让 /readyz 返回
	// 503（#426）；默认 false，插件健康只用于观测，不静默影响运行时/账号就绪。
	PluginHealthAffectsReady bool `yaml:"plugin_health_affects_ready"`
	// SSEMaxSubscribers/SSESubscriberBuffer/SSEHeartbeat 控制 SSE 事件流的有界订阅
	// （#430）；零值使用 control 的保守默认（16 订阅/32 缓冲/15s 心跳）。
	SSEMaxSubscribers   int    `yaml:"sse_max_subscribers"`
	SSESubscriberBuffer int    `yaml:"sse_subscriber_buffer"`
	SSEHeartbeat        string `yaml:"sse_heartbeat"`
}

// TUIConfig 是 remilia top 终端的可选默认配置（#430）。
type TUIConfig struct {
	// Interval 是实时刷新周期，默认 2s。
	Interval string `yaml:"interval"`
	// Width 是渲染宽度（列数），默认 100，范围 40..240。
	Width int `yaml:"width"`
}

// PlacementWatchConfig 是可选 placement watch/rebalance 配置（#430）。
type PlacementWatchConfig struct {
	Enabled              bool   `yaml:"enabled"`
	DryRun               bool   `yaml:"dry_run"`
	Interval             string `yaml:"interval"`
	Hysteresis           int    `yaml:"hysteresis"`
	MinViolationDuration string `yaml:"min_violation_duration"`
	Cooldown             string `yaml:"cooldown"`
	MaxMovesPerCycle     int    `yaml:"max_moves_per_cycle"`
}

// PlacementWatch 把配置转换为 runtime placement watch 配置。
func (c *Config) PlacementWatch() runtime.PlacementWatchConfig {
	w := c.Placement.Watch
	watch := runtime.PlacementWatchConfig{
		Enabled:          w.Enabled,
		DryRun:           w.DryRun,
		Hysteresis:       w.Hysteresis,
		MaxMovesPerCycle: w.MaxMovesPerCycle,
	}
	if d, err := time.ParseDuration(strings.TrimSpace(w.Interval)); err == nil {
		watch.Interval = d
	}
	if d, err := time.ParseDuration(strings.TrimSpace(w.MinViolationDuration)); err == nil {
		watch.MinViolationDuration = d
	}
	if strings.TrimSpace(w.Cooldown) == "" {
		watch.Cooldown = 5 * time.Minute
	} else if d, err := time.ParseDuration(strings.TrimSpace(w.Cooldown)); err == nil {
		watch.Cooldown = d
	}
	return watch.Normalize()
}

// AdminTokenConfig 是一条命名 admin token；Role 为空时按 viewer 处理。
type AdminTokenConfig struct {
	Name  string `yaml:"name"`
	Token string `yaml:"token"`
	Role  string `yaml:"role"` // viewer（默认）| operator | owner
}

// AdminTokenRules 把配置转换为 control.TokenRule 并校验。
func (c *Config) AdminTokenRules() ([]control.TokenRule, error) {
	rules := make([]control.TokenRule, 0, len(c.Admin.Tokens))
	for i, item := range c.Admin.Tokens {
		role, err := control.ParseRole(item.Role)
		if err != nil {
			return nil, fmt.Errorf("config: admin.tokens[%d]: %w", i, err)
		}
		rules = append(rules, control.TokenRule{Name: item.Name, Token: item.Token, Role: role})
	}
	normalized, err := control.NormalizeTokenRules(rules)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return normalized, nil
}

// AdminPrimaryToken 返回可复用于 pprof 等旁路监听的 token。
//
// 取第一条 owner 规则。没有 owner token 时返回空，旁路监听必须显式配置
// 自己的 token。
func (c *Config) AdminPrimaryToken() string {
	return c.firstToken(func(role control.Role) bool { return role == control.RoleOwner })
}

// AdminOperatorToken 返回本机 CLI（如 remilia drain）可用的第一条 token。
//
// 取第一条 operator/owner 规则。没有合适 token 时返回空，CLI 必须显式传
// --token。
func (c *Config) AdminOperatorToken() string {
	return c.firstToken(func(role control.Role) bool { return role.Allows(control.RoleOperator) })
}

// AdminViewerToken 返回本机只读 CLI（如 remilia top）可用的最小权限 token。
//
// 取第一条 viewer/operator/owner 规则（按配置顺序，viewer 通常排在最前）。
// 没有合适 token 时返回空，CLI 必须显式传 --token。
func (c *Config) AdminViewerToken() string {
	return c.firstToken(func(role control.Role) bool { return role.Allows(control.RoleViewer) })
}

func (c *Config) firstToken(match func(control.Role) bool) string {
	for _, rule := range c.Admin.Tokens {
		role, err := control.ParseRole(rule.Role)
		if err != nil || !match(role) {
			continue
		}
		if rule.Token != "" {
			return rule.Token
		}
	}
	return ""
}

// PlacementConfig 是节点放置策略配置（#236）。
// 语义与 runtime.PlacementPolicy 一致；被策略跳过的账号只跳过，不报错。
type PlacementConfig struct {
	// NodeLabels 是本节点标签（如 zone/edge-pool）。
	NodeLabels map[string]string `yaml:"node_labels"`
	// Capacity 是本节点最多放置的账号数；0 表示不限制。
	Capacity int `yaml:"capacity"`
	// Accounts 按账号 key（tenant/platform/account）提供标签。
	Accounts map[string]PlacementAccountConfig `yaml:"accounts"`
	// Affinity 必须全部匹配；AntiAffinity 任意一个匹配即拒绝。
	Affinity     []PlacementSelectorConfig `yaml:"affinity"`
	AntiAffinity []PlacementSelectorConfig `yaml:"anti_affinity"`
	// Watch 是可选的放置观察/再平衡（#430）；默认关闭，保持 Reconcile 行为。
	Watch PlacementWatchConfig `yaml:"watch"`
}

// PlacementAccountConfig 是单账号的放置标签。
type PlacementAccountConfig struct {
	Labels map[string]string `yaml:"labels"`
}

// PlacementSelectorConfig 是放置选择器配置。
type PlacementSelectorConfig struct {
	Tenants            []string          `yaml:"tenants"`
	Platforms          []string          `yaml:"platforms"`
	Accounts           []string          `yaml:"accounts"`
	MatchNodeLabels    map[string]string `yaml:"match_node_labels"`
	MatchAccountLabels map[string]string `yaml:"match_account_labels"`
}

// PlacementPolicy 转换为 runtime 放置策略。
func (c *Config) PlacementPolicy() runtime.PlacementPolicy {
	policy := runtime.PlacementPolicy{
		Capacity: c.Placement.Capacity,
	}
	if len(c.Placement.NodeLabels) > 0 {
		policy.NodeLabels = make(map[string]string, len(c.Placement.NodeLabels))
		maps.Copy(policy.NodeLabels, c.Placement.NodeLabels)
	}
	if len(c.Placement.Accounts) > 0 {
		policy.AccountLabels = make(map[string]map[string]string, len(c.Placement.Accounts))
		for key, account := range c.Placement.Accounts {
			if len(account.Labels) == 0 {
				continue
			}
			labels := make(map[string]string, len(account.Labels))
			maps.Copy(labels, account.Labels)
			policy.AccountLabels[key] = labels
		}
	}
	policy.Affinity = convertSelectors(c.Placement.Affinity)
	policy.AntiAffinity = convertSelectors(c.Placement.AntiAffinity)
	return policy
}

func convertSelectors(in []PlacementSelectorConfig) []runtime.PlacementSelector {
	if len(in) == 0 {
		return nil
	}
	out := make([]runtime.PlacementSelector, 0, len(in))
	for _, selector := range in {
		out = append(out, runtime.PlacementSelector{
			Tenants:            append([]string(nil), selector.Tenants...),
			Platforms:          append([]string(nil), selector.Platforms...),
			Accounts:           append([]string(nil), selector.Accounts...),
			MatchNodeLabels:    copyLabels(selector.MatchNodeLabels),
			MatchAccountLabels: copyLabels(selector.MatchAccountLabels),
		})
	}
	return out
}

func copyLabels(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	maps.Copy(out, in)
	return out
}

// EgressConfig 是出站事件订阅配置（#237）。
//
// 默认关闭；只有 enabled: true 时才启动 dispatcher。订阅的 secret 只用于
// HMAC 签名，不写入日志/metrics；secret_previous 用于轮换窗口。
type EgressConfig struct {
	Enabled bool `yaml:"enabled"`
	// QueueSize 是每个订阅的队列上限；0 使用默认 256。
	QueueSize int `yaml:"queue_size"`
	// Workers 是每个订阅的并发投递 worker 数；0 使用默认 1（保持顺序）。
	Workers int `yaml:"workers"`
	// DropPolicy 是队列满时的丢弃策略：drop_oldest（默认）| drop_newest。
	DropPolicy string `yaml:"drop_policy"`
	// DLQDir 是死信目录；空值默认 data/v2/egress/dlq。
	DLQDir string `yaml:"dlq_dir"`
	// DLQRetention 是 egress JSONL 死信的保留/轮转配置。
	DLQRetention RetentionConfig `yaml:"dlq_retention"`
	// DLQMaxListRecords 限制列表读取的最大记录数；0 使用默认 10000。
	DLQMaxListRecords int                        `yaml:"dlq_max_list_records"`
	Subscriptions     []EgressSubscriptionConfig `yaml:"subscriptions"`
}

// EgressSubscriptionConfig 是一个 webhook 订阅。
type EgressSubscriptionConfig struct {
	Name string `yaml:"name"`
	URL  string `yaml:"url"`
	// Secret 是当前 HMAC 密钥；必填。
	Secret string `yaml:"secret"`
	// SecretPrevious 是轮换期间的旧密钥；只用于接收方双密钥校验，
	// 发送端始终使用 Secret 签名。
	SecretPrevious string `yaml:"secret_previous"`
	// Timeout 是单次投递超时；默认 10s。
	Timeout string              `yaml:"timeout"`
	Retry   EgressRetryConfig   `yaml:"retry"`
	Filters EgressFiltersConfig `yaml:"filters"`
}

// EgressRetryConfig 是重试策略。
type EgressRetryConfig struct {
	// Max 是最大尝试次数（含首次），默认 5。
	Max int `yaml:"max"`
	// Backoff 是首次退避，默认 500ms；之后指数翻倍。
	Backoff string `yaml:"backoff"`
	// MaxBackoff 是单次退避上限，默认 30s。
	MaxBackoff string `yaml:"max_backoff"`
}

// EgressFiltersConfig 是订阅过滤条件；空列表表示不限制该维度。
type EgressFiltersConfig struct {
	Tenants   []string `yaml:"tenants"`
	Platforms []string `yaml:"platforms"`
	Accounts  []string `yaml:"accounts"`
	Kinds     []string `yaml:"kinds"`
	Types     []string `yaml:"types"`
}

// EgressSettings 把配置转换为 egress.Config；时长字段非法时返回错误。
func (c *Config) EgressSettings() (egress.Config, error) {
	retention, err := c.Egress.DLQRetention.Policy()
	if err != nil {
		return egress.Config{}, fmt.Errorf("config: egress.dlq_retention: %w", err)
	}
	out := egress.Config{
		Enabled:           c.Egress.Enabled,
		QueueSize:         c.Egress.QueueSize,
		Workers:           c.Egress.Workers,
		DropPolicy:        egress.DropPolicy(c.Egress.DropPolicy),
		DLQDir:            c.Egress.DLQDir,
		DLQRetention:      retention,
		DLQMaxListRecords: c.Egress.DLQMaxListRecords,
	}
	out.Subscriptions = make([]egress.Subscription, 0, len(c.Egress.Subscriptions))
	for i, sub := range c.Egress.Subscriptions {
		timeout, err := parseConfigDuration(fmt.Sprintf("egress.subscriptions[%d].timeout", i), sub.Timeout)
		if err != nil {
			return egress.Config{}, err
		}
		backoff, err := parseConfigDuration(fmt.Sprintf("egress.subscriptions[%d].retry.backoff", i), sub.Retry.Backoff)
		if err != nil {
			return egress.Config{}, err
		}
		maxBackoff, err := parseConfigDuration(fmt.Sprintf("egress.subscriptions[%d].retry.max_backoff", i), sub.Retry.MaxBackoff)
		if err != nil {
			return egress.Config{}, err
		}
		types := make([]egress.Type, 0, len(sub.Filters.Types))
		for _, typ := range sub.Filters.Types {
			types = append(types, egress.Type(typ))
		}
		out.Subscriptions = append(out.Subscriptions, egress.Subscription{
			Name:           sub.Name,
			URL:            sub.URL,
			Secret:         sub.Secret,
			SecretPrevious: sub.SecretPrevious,
			Timeout:        timeout,
			Retry: egress.RetryPolicy{
				Max:        sub.Retry.Max,
				Backoff:    backoff,
				MaxBackoff: maxBackoff,
			},
			Filters: egress.Filters{
				Tenants:   append([]string(nil), sub.Filters.Tenants...),
				Platforms: append([]string(nil), sub.Filters.Platforms...),
				Accounts:  append([]string(nil), sub.Filters.Accounts...),
				Kinds:     append([]string(nil), sub.Filters.Kinds...),
				Types:     types,
			},
		})
	}
	return out, nil
}

// parseConfigDuration 解析可选时长；空串返回 0，非法值带配置键返回错误。
func parseConfigDuration(key, raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("config: %s: %w", key, err)
	}
	return d, nil
}

// validateOptionalPositiveDuration 校验可选时长字段：空串使用适配器/默认值，
// 显式配置时必须是合法且 > 0 的时长（#678/#682）。
func validateOptionalPositiveDuration(key, raw string) error {
	d, err := parseConfigDuration(key, raw)
	if err != nil {
		return err
	}
	if strings.TrimSpace(raw) != "" && d <= 0 {
		return fmt.Errorf("config: %s must be > 0", key)
	}
	return nil
}

func validatePlatformHTTPTimeouts(index int, platform, header, read, idle string) error {
	prefix := fmt.Sprintf("account[%d].%s", index, platform)
	for _, field := range []struct {
		key, value string
	}{
		{"read_header_timeout", header},
		{"read_timeout", read},
		{"idle_timeout", idle},
	} {
		if err := validateOptionalPositiveDuration(prefix+"."+field.key, field.value); err != nil {
			return err
		}
	}
	return nil
}

// validateEgress 复用 egress 包校验，保证 --check 与启动路径一致。
func (c *Config) validateEgress() error {
	settings, err := c.EgressSettings()
	if err != nil {
		return err
	}
	if err := settings.Validate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	return nil
}

// ReplayConfig 是 remilia-replay 的默认确定性/外部调用录制回放配置（#441）。
//
// 生产入口不读取该配置；remilia-replay 命令行参数可覆盖对应字段。所有字段
// 可选，缺省保持旧的非确定性回放行为。
type ReplayConfig struct {
	Deterministic bool           `yaml:"deterministic"`
	Seed          uint64         `yaml:"seed"`
	VirtualStart  string         `yaml:"virtual_start"`
	VirtualEnd    string         `yaml:"virtual_end"`
	Cassette      CassetteConfig `yaml:"cassette"`
}

// CassetteConfig 是外部 HTTP/MCP/AI Provider 调用 cassette 配置（#441）。
type CassetteConfig struct {
	// Dir 是 cassette 目录（每个服务一个 <service>.json 版本化文件）。
	Dir string `yaml:"dir"`
	// Mode 是 off | record | replay。
	Mode string `yaml:"mode"`
	// MissPolicy 是 replay 缓存缺失策略：fail | record | passthrough | fallback。
	MissPolicy string `yaml:"miss_policy"`
	// MaxResponseBytes/MaxRequestBytes 是响应/请求正文大小上限；0 使用默认 4 MiB。
	MaxResponseBytes int64 `yaml:"max_response_bytes"`
	MaxRequestBytes  int64 `yaml:"max_request_bytes"`
	// MaxEntries 是单个服务磁带条目上限；0 使用默认 10000。
	MaxEntries int `yaml:"max_entries"`
	// RedactHeaders/RedactQuery 是额外需要脱敏的头/查询参数名。
	RedactHeaders []string `yaml:"redact_headers"`
	RedactQuery   []string `yaml:"redact_query"`
	// RedactValues 是额外需要从磁带中抹除的显式秘密值。
	RedactValues []string `yaml:"redact_values"`
}

// SchedulerConfig 是持久化调度器与作业管理器配置（#431）。
//
// 所有字段可选，默认保持旧行为（UTC/本地时区、无 jitter、missed policy=skip、
// 每作业历史 20 条、最多 256 条持久记录）。配置声明的 jobs 是命名心跳调度定义，
// 在 --check 与启动阶段校验 schedule/timezone/jitter/missed_policy 并在 path
// 中指出错误字段。
type SchedulerConfig struct {
	Timezone         string               `yaml:"timezone"`
	Jitter           string               `yaml:"jitter"`
	MissedPolicy     string               `yaml:"missed_policy"`
	MaxBackfill      int                  `yaml:"max_backfill"`
	HistoryLimit     int                  `yaml:"history_limit"`
	HistoryRetention string               `yaml:"history_retention"`
	MaxJobs          int                  `yaml:"max_jobs"`
	ClaimRetention   string               `yaml:"claim_retention"`
	Jobs             []SchedulerJobConfig `yaml:"jobs"`
}

// SchedulerJobConfig 是配置声明的命名调度定义。
type SchedulerJobConfig struct {
	Name         string `yaml:"name"`
	Schedule     string `yaml:"schedule"`
	Timezone     string `yaml:"timezone"`
	Jitter       string `yaml:"jitter"`
	Singleton    bool   `yaml:"singleton"`
	MissedPolicy string `yaml:"missed_policy"`
	MaxBackfill  int    `yaml:"max_backfill"`
}

// Settings 解析并校验 scheduler 配置，返回运行期/插件共享的强类型配置。
func (c SchedulerConfig) Settings() (scheduler.ServiceConfig, error) {
	var out scheduler.ServiceConfig
	timezone := strings.TrimSpace(c.Timezone)
	if timezone != "" {
		if _, err := scheduler.LoadCronLocation(timezone); err != nil {
			return out, fmt.Errorf("config: scheduler.timezone: %w", err)
		}
	}
	jitter, err := parseConfigDuration("scheduler.jitter", c.Jitter)
	if err != nil {
		return out, err
	}
	// 复用解析器校验 jitter 范围/timezone 组合。
	if _, err := scheduler.ParseCronWithOptions("* * * * *", scheduler.CronOptions{Timezone: timezone, Jitter: jitter}); err != nil {
		return out, fmt.Errorf("config: scheduler.jitter: %w", err)
	}
	policyRaw := strings.TrimSpace(c.MissedPolicy)
	if policyRaw == "" {
		policyRaw = string(scheduler.MissedSkip)
	}
	policy, err := scheduler.ParseMissedPolicy(policyRaw)
	if err != nil {
		return out, fmt.Errorf("config: scheduler.missed_policy: %w", err)
	}
	maxBackfill := c.MaxBackfill
	if maxBackfill < 0 {
		return out, errors.New("config: scheduler.max_backfill must be >= 0")
	}
	if maxBackfill == 0 {
		maxBackfill = 1
	}
	historyLimit := c.HistoryLimit
	if historyLimit < 0 {
		return out, errors.New("config: scheduler.history_limit must be >= 0")
	}
	if historyLimit == 0 {
		historyLimit = 20
	}
	retention, err := parseConfigDuration("scheduler.history_retention", c.HistoryRetention)
	if err != nil {
		return out, err
	}
	if retention < 0 {
		return out, errors.New("config: scheduler.history_retention must not be negative")
	}
	maxJobs := c.MaxJobs
	if maxJobs < 0 {
		return out, errors.New("config: scheduler.max_jobs must be >= 0")
	}
	if maxJobs == 0 {
		maxJobs = 256
	}
	claimRetention, err := parseConfigDuration("scheduler.claim_retention", c.ClaimRetention)
	if err != nil {
		return out, err
	}
	if claimRetention < 0 {
		return out, errors.New("config: scheduler.claim_retention must not be negative")
	}
	if claimRetention == 0 {
		claimRetention = 24 * time.Hour
	}
	out.CronDefaults = scheduler.CronOptions{Timezone: timezone, Jitter: jitter}
	out.MissedPolicy = policy
	out.MaxBackfill = maxBackfill
	out.HistoryLimit = historyLimit
	out.HistoryRetention = retention
	out.MaxJobs = maxJobs
	out.ClaimRetention = claimRetention
	names := make(map[string]struct{}, len(c.Jobs))
	out.Jobs = make([]scheduler.DeclarativeJob, 0, len(c.Jobs))
	for i, jc := range c.Jobs {
		path := fmt.Sprintf("scheduler.jobs[%d]", i)
		name := strings.TrimSpace(jc.Name)
		if name == "" {
			return out, fmt.Errorf("config: %s.name: name is required", path)
		}
		if strings.IndexFunc(name, func(r rune) bool { return r == ' ' || r == '\t' || r == '\n' || r == '\r' }) >= 0 {
			return out, fmt.Errorf("config: %s.name: name must not contain whitespace", path)
		}
		if _, dup := names[name]; dup {
			return out, fmt.Errorf("config: %s.name: duplicate job name %q", path, name)
		}
		names[name] = struct{}{}
		schedule := strings.TrimSpace(jc.Schedule)
		if schedule == "" {
			return out, fmt.Errorf("config: %s.schedule: schedule is required", path)
		}
		tz := strings.TrimSpace(jc.Timezone)
		if tz != "" {
			if _, err := scheduler.LoadCronLocation(tz); err != nil {
				return out, fmt.Errorf("config: %s.timezone: %w", path, err)
			}
		} else {
			tz = timezone
		}
		jobJitter, err := parseConfigDuration(path+".jitter", jc.Jitter)
		if err != nil {
			return out, err
		}
		if jobJitter == 0 {
			jobJitter = jitter
		}
		if _, err := scheduler.ParseCronWithOptions("* * * * *", scheduler.CronOptions{Jitter: jobJitter}); err != nil {
			return out, fmt.Errorf("config: %s.jitter: %w", path, err)
		}
		parsed, err := scheduler.ParseCronWithOptions(schedule, scheduler.CronOptions{Timezone: tz, Jitter: jobJitter})
		if err != nil {
			return out, fmt.Errorf("config: %s.schedule: %w", path, err)
		}
		if parsed.Next(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)).IsZero() {
			return out, fmt.Errorf("config: %s.schedule: cron %q never fires within %d years", path, schedule, 5)
		}
		jobPolicy := policy
		if strings.TrimSpace(jc.MissedPolicy) != "" {
			jobPolicy, err = scheduler.ParseMissedPolicy(jc.MissedPolicy)
			if err != nil {
				return out, fmt.Errorf("config: %s.missed_policy: %w", path, err)
			}
		}
		jobBackfill := jc.MaxBackfill
		if jobBackfill < 0 {
			return out, fmt.Errorf("config: %s.max_backfill must be >= 0", path)
		}
		if jobBackfill == 0 {
			jobBackfill = maxBackfill
		}
		out.Jobs = append(out.Jobs, scheduler.DeclarativeJob{
			Name:         name,
			Schedule:     schedule,
			Timezone:     tz,
			Jitter:       jobJitter,
			Singleton:    jc.Singleton,
			MissedPolicy: jobPolicy,
			MaxBackfill:  jobBackfill,
		})
	}
	return out, nil
}

// QoSConfig 是公平调度、优先级与入口配额配置（#241）。
//
// 公平调度默认开启；配额只有配置了 per_second/burst/daily_quota 才生效。
// 字段语义、公平性上界与运维调参见 docs/04-operations/QOS.md。
type QoSConfig struct {
	// Enabled 是公平调度的总开关；nil/true 表示开启，false 退回旧的分页批次。
	// 设为 false 时入口配额也不生效，保证“关掉 QoS”的行为可预测。
	Enabled *bool `yaml:"enabled"`
	// Workers 是 Redis outbox 公平调度的并发 shard 数；0 使用默认 8。
	Workers int `yaml:"workers"`
	// DefaultWeight 是没有显式权重的 shard 权重；0 使用默认 1。
	DefaultWeight int `yaml:"default_weight"`
	// Weights 是 shard 权重表：键可以是完整 shard key 或 chat ID。
	Weights map[string]int `yaml:"weights"`
	// MaxBatch 是单个 shard 一轮最多处理的效果数；0 使用默认 64。
	MaxBatch int `yaml:"max_batch"`
	// ShardIdleTTL 是调度器淘汰未观测 shard 的安全窗口；0 使用默认 5m。
	ShardIdleTTL string `yaml:"shard_idle_ttl"`
	// DispatchBatch 是单个 chat 一轮最多处理的事件数；0 使用默认 32。
	DispatchBatch int `yaml:"dispatch_batch"`
	// InteractiveWeight/BulkWeight 是 interactive/bulk 的调度权重，默认 4:1。
	InteractiveWeight int `yaml:"interactive_weight"`
	BulkWeight        int `yaml:"bulk_weight"`
	// PerSecond 是每账号入口令牌桶速率；0 表示不做速率限制，必须为有限非负值
	// （NaN/±Inf 被校验拒绝，#681）。
	PerSecond float64 `yaml:"per_second"`
	// Burst 是每账号令牌桶容量；0 时取 max(1, ceil(per_second))。
	Burst int `yaml:"burst"`
	// DailyQuota 是每账号每天（UTC）允许的入口条数；0 表示不限制。
	DailyQuota int64 `yaml:"daily_quota"`
	// OverQuota 是配额用尽时的行为：wait（默认，阻塞等待、不丢事件）或
	// reject（立即返回 ErrQuotaExceeded，HTTP 入口映射 503）。
	OverQuota string `yaml:"over_quota"`
}

// FairEnabled 报告公平调度总开关是否打开。
func (q QoSConfig) FairEnabled() bool { return q.Enabled == nil || *q.Enabled }

// QuotaMode 返回规范化后的配额用尽行为。
func (q QoSConfig) QuotaMode() qos.OverQuota {
	switch qos.OverQuota(q.OverQuota) {
	case qos.OverQuotaReject:
		return qos.OverQuotaReject
	default:
		return qos.OverQuotaWait
	}
}

// Settings 把配置投影为 qos.Config；非法/空时长回落到默认值。
//
// 校验由 Config.validateQoS 负责；这里保持无错误返回，便于手工构造 Config 的
// 测试与离线工具直接使用默认值。
func (q QoSConfig) Settings() qos.Config {
	settings := qos.DefaultConfig()
	if q.Workers > 0 {
		settings.Workers = q.Workers
	}
	if q.DefaultWeight > 0 {
		settings.DefaultWeight = q.DefaultWeight
	}
	if len(q.Weights) > 0 {
		settings.Weights = make(map[string]int, len(q.Weights))
		maps.Copy(settings.Weights, q.Weights)
	}
	if q.MaxBatch > 0 {
		settings.MaxBatch = q.MaxBatch
	}
	if d, err := time.ParseDuration(strings.TrimSpace(q.ShardIdleTTL)); err == nil && d > 0 {
		settings.ShardIdleTTL = d
	}
	if q.DispatchBatch > 0 {
		settings.DispatchBatch = q.DispatchBatch
	}
	if q.InteractiveWeight > 0 {
		settings.InteractiveWeight = q.InteractiveWeight
	}
	if q.BulkWeight > 0 {
		settings.BulkWeight = q.BulkWeight
	}
	settings.PerSecond = q.PerSecond
	settings.Burst = q.Burst
	settings.DailyQuota = q.DailyQuota
	return settings.Normalize()
}

// FairPolicy 返回 Redis outbox 的公平调度策略；关闭时返回 nil。
func (q QoSConfig) FairPolicy() *qos.ShardPolicy {
	if !q.FairEnabled() {
		return nil
	}
	policy := q.Settings().ShardPolicy()
	return &policy
}

// NodeConfig 是节点标识。
type NodeConfig struct {
	ID string `yaml:"id"`
	// idDerived 表示 ID 由 applyDefaults 在省略 node.id 时生成的保留回退 ID。
	idDerived bool
}

// validateNodeID 校验当前配置的 node.id（#700）。
//
// 显式配置必须满足 ValidateNodeID；省略 node.id 时 applyDefaults 生成的保留
// 自动回退 ID 只在该标记为真时接受，用户无法显式配置保留命名空间来制造碰撞。
func (c *Config) validateNodeID() error {
	if c.Node.idDerived && validateAutoNodeID(c.Node.ID) == nil {
		return nil
	}
	if err := ValidateNodeID(c.Node.ID); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	return nil
}

// AccountConfig 是一个账号的配置。
type AccountConfig struct {
	Tenant   string         `yaml:"tenant"`
	Platform string         `yaml:"platform"`
	Account  string         `yaml:"account"`
	OneBot   OneBotConfig   `yaml:"onebot"`
	Telegram TelegramConfig `yaml:"telegram"`
	Milky    MilkyConfig    `yaml:"milky"`
	Satori   SatoriConfig   `yaml:"satori"`
	Discord  DiscordConfig  `yaml:"discord"`
	QQ       QQConfig       `yaml:"qq"`
	WeChat   WeChatConfig   `yaml:"wechat"`
	Terminal TerminalConfig `yaml:"terminal"`
	// Connectors 是附加到该账号 Runtime 的非平台入站连接器（#439）；默认空，
	// 未配置时行为与旧版本完全一致。
	Connectors  []ConnectorConfig `yaml:"connectors"`
	SpoolDir    string            `yaml:"spool_dir"`
	OutboxDir   string            `yaml:"outbox_dir"`
	StateDir    string            `yaml:"state_dir"`
	ReplyPolicy string            `yaml:"reply_policy"` // fail | fallback_active
}

// TelegramConfig 是 Telegram Bot 配置。
type TelegramConfig struct {
	Token         string `yaml:"token"`
	BaseURL       string `yaml:"base_url"`
	Mode          string `yaml:"mode"` // polling | webhook
	Listen        string `yaml:"listen"`
	Path          string `yaml:"path"`
	WebhookSecret string `yaml:"webhook_secret"`
	PollTimeout   string `yaml:"poll_timeout"`
	// ReadHeaderTimeout/ReadTimeout/IdleTimeout 控制 webhook HTTP 服务器超时（#902）。
	ReadHeaderTimeout string `yaml:"read_header_timeout"`
	ReadTimeout       string `yaml:"read_timeout"`
	IdleTimeout       string `yaml:"idle_timeout"`
}

// MilkyConfig 是 Milky WS+HTTP 配置。
type MilkyConfig struct {
	BaseURL     string `yaml:"base_url"`
	AccessToken string `yaml:"access_token"`
}

// SatoriConfig 是 Satori WS+HTTP 配置。
type SatoriConfig struct {
	ServerURL string `yaml:"server_url"`
	Token     string `yaml:"token"`
	Version   string `yaml:"version"`
	Mode      string `yaml:"mode"` // ws | webhook
	Listen    string `yaml:"listen"`
	Path      string `yaml:"path"`
	// Platform/UserID 是原生 internal 调用所需的 Satori-Platform /
	// Satori-User-ID 头。Platform 是 SDK 背后的平台名（如 discord），不是
	// 适配器名 satori；留空表示不发送该头。
	Platform string `yaml:"platform"`
	UserID   string `yaml:"user_id"`
	// ReadHeaderTimeout/ReadTimeout/IdleTimeout 控制 webhook HTTP 服务器超时（#902）。
	ReadHeaderTimeout string `yaml:"read_header_timeout"`
	ReadTimeout       string `yaml:"read_timeout"`
	IdleTimeout       string `yaml:"idle_timeout"`
}

// DiscordConfig 是 Discord 配置。
type DiscordConfig struct {
	Token     string `yaml:"token"`
	Mode      string `yaml:"mode"` // gateway | interactions
	Listen    string `yaml:"listen"`
	Path      string `yaml:"path"`
	PublicKey string `yaml:"public_key"`
	// ReplayWindow 是 interactions 签名时间戳允许的前后偏差，默认 5m（#682）。
	ReplayWindow string `yaml:"replay_window"`
	// ReadHeaderTimeout/ReadTimeout/IdleTimeout 控制 interactions HTTP 服务器超时（#902）。
	ReadHeaderTimeout string `yaml:"read_header_timeout"`
	ReadTimeout       string `yaml:"read_timeout"`
	IdleTimeout       string `yaml:"idle_timeout"`
}

// QQConfig 是 QQ 官方机器人（webhook/ws）配置。
type QQConfig struct {
	AppID     string `yaml:"app_id"`
	AppSecret string `yaml:"app_secret"`
	Mode      string `yaml:"mode"` // webhook | ws
	BaseURL   string `yaml:"base_url"`
	TokenURL  string `yaml:"token_url"`
	Listen    string `yaml:"listen"`
	Path      string `yaml:"path"`
	// Intents 是 WebSocket gateway 的事件订阅掩码；0 表示使用适配器
	// 安全默认值（不含需要平台特批的特权 intent）。
	Intents int `yaml:"intents"`
	// ShardID / ShardCount 是 WebSocket gateway 分片配置（#853）；仅 ws 模式允许。
	ShardID    int `yaml:"shard_id"`
	ShardCount int `yaml:"shard_count"`
	// ReplayWindow 是 webhook 签名时间戳允许的前后偏差，默认 5m（#682）。
	ReplayWindow string `yaml:"replay_window"`
	// TrustedMediaHosts 是入站媒体下载允许携带 QQBot token 的额外主机白名单（#902）。
	TrustedMediaHosts []string `yaml:"trusted_media_hosts"`
	// ReadHeaderTimeout/ReadTimeout/IdleTimeout 控制 webhook HTTP 服务器超时（#902）。
	ReadHeaderTimeout string `yaml:"read_header_timeout"`
	ReadTimeout       string `yaml:"read_timeout"`
	IdleTimeout       string `yaml:"idle_timeout"`
}

// WeChatConfig 是企业微信智能机器人（webhook）配置。
type WeChatConfig struct {
	BotID          string `yaml:"bot_id"`
	Mode           string `yaml:"mode"` // ws | webhook
	Secret         string `yaml:"secret"`
	Token          string `yaml:"token"`
	EncodingAESKey string `yaml:"encoding_aes_key"`
	Endpoint       string `yaml:"endpoint"`
	Listen         string `yaml:"listen"`
	Path           string `yaml:"path"`
	ReconnectDelay string `yaml:"reconnect_delay"`
	MaxReconnect   int    `yaml:"max_reconnect"`
	DialTimeout    string `yaml:"dial_timeout"`
	// ReplayWindow 是 webhook POST 签名时间戳允许的前后偏差，默认 5m（#682）。
	ReplayWindow string `yaml:"replay_window"`
	// ReadHeaderTimeout/ReadTimeout/IdleTimeout 控制 webhook HTTP 服务器超时（#902）。
	ReadHeaderTimeout string `yaml:"read_header_timeout"`
	ReadTimeout       string `yaml:"read_timeout"`
	IdleTimeout       string `yaml:"idle_timeout"`
}

// TerminalConfig 是本地终端适配器配置。
type TerminalConfig struct {
	ChatID string `yaml:"chat_id"`
	Prompt string `yaml:"prompt"`
}

// OneBotConfig 是 OneBot V11 连接配置。
type OneBotConfig struct {
	// Mode 是 reverse（默认，本地监听）| forward（主动连接）| http_post（HTTP 回调）。
	Mode   string `yaml:"mode"`
	Listen string `yaml:"listen"`
	WSURL  string `yaml:"ws_url"`
	APIURL string `yaml:"api_url"`
	Secret string `yaml:"secret"`
	Path   string `yaml:"path"`
	Token  string `yaml:"token"`
	// AllowedOrigins 是反向 WS 允许的跨源浏览器 Origin 白名单（#902）。
	AllowedOrigins []string `yaml:"allowed_origins"`
	// EnrichQuote 为 true 时用 get_msg 回查被引用消息，填充 reply 段的
	// Extra["quoted"]；默认关闭以避免每条引用消息多一次 API 调用。
	EnrichQuote bool `yaml:"enrich_quote"`
	// APITimeout 是 WS/HTTP POST API 调用超时（#678），默认 10s；http_post
	// 请求上下文与 nil HTTPClient 时默认 HTTP 客户端均受该超时约束。
	APITimeout string `yaml:"api_timeout"`
	// ReadHeaderTimeout/ReadTimeout/IdleTimeout 控制入站 HTTP/WS 服务器超时；
	// 空值使用适配器默认 10s/30s/120s（#902）。
	ReadHeaderTimeout string `yaml:"read_header_timeout"`
	ReadTimeout       string `yaml:"read_timeout"`
	IdleTimeout       string `yaml:"idle_timeout"`
}

// HAConfig 是租约/spool 配置。
type HAConfig struct {
	Mode    string       `yaml:"mode"`    // standalone | process | node
	Profile string       `yaml:"profile"` // standard | strict
	Lease   LeaseConfig  `yaml:"lease"`
	Spool   SpoolConfig  `yaml:"spool"`
	Outbox  OutboxConfig `yaml:"outbox"`
	// ClusterLeader 为 true 时用同一 lease 后端竞选 cluster leader，
	// 仅 leader 启动 Cluster 插件。
	ClusterLeader bool `yaml:"cluster_leader"`
	// AllowUnsafeSharedDirs 显式允许不同账号/字段共享或嵌套 spool/outbox/state
	// 目录（#646）。默认 false：重叠目录会被 --check/启动拒绝并给出双方账号与
	// 路径；为 true 时放行但启动与 doctor 会显式告警，并发运行可能损坏数据。
	AllowUnsafeSharedDirs bool `yaml:"allow_unsafe_shared_dirs"`
}

// OutboxConfig 是效果 outbox 配置。
type OutboxConfig struct {
	Backend string `yaml:"backend"` // file | redis
	Addr    string `yaml:"addr"`
	// AllowUnsafeFile 显式允许 ha.mode: node 使用 file outbox（#646）。
	// 默认 false：node 模式必须使用 Redis outbox，否则崩溃接管会丢失未发送
	// 效果；为 true 时放行但启动与 doctor 会显式告警数据丢失风险。
	AllowUnsafeFile bool `yaml:"allow_unsafe_file"`
}

// LeaseConfig 是租约配置。
type LeaseConfig struct {
	Backend   string   `yaml:"backend"` // memory | file | redis | etcd | k8s
	Addr      string   `yaml:"addr"`
	Username  string   `yaml:"username"`
	Password  string   `yaml:"password"`
	Endpoints []string `yaml:"endpoints"`
	Namespace string   `yaml:"namespace"`
	Prefix    string   `yaml:"prefix"`
	Dir       string   `yaml:"dir"`
	// TTL/Renew/Grace 是租约时序配置（#536）：ttl>0、renew>0 且 renew<ttl、
	// grace>=0 且 grace<ttl；空值使用默认 10s/3s/0s。
	TTL   string `yaml:"ttl"`
	Renew string `yaml:"renew"`
	Grace string `yaml:"grace"`
	// AllowUnsafeRedis 允许 node 模式使用非 strict 的 Redis lease。
	AllowUnsafeRedis bool `yaml:"allow_unsafe_redis"`
}

// SpoolConfig 是 spool 配置。
type SpoolConfig struct {
	Backend string `yaml:"backend"` // wal | redis
	Addr    string `yaml:"addr"`
	// Username/Password 是共享 Redis 后端的显式凭据（#305/#536）。
	//
	// node 模式下显式配置后统一用于 spool/state/outbox/dedup/sent/identity；
	// 只要配置了其中任意一项就按显式凭据整体生效，避免拼出不同用户的凭据
	// 组合。两者都为空且 ha.lease.backend 为 redis 时沿用 ha.lease 凭据；
	// etcd/k8s 租约的凭据只用于租约服务，绝不发送给 Redis。
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	// HistoryRetention 是 WAL 已提交记录归档的保留窗口（#231）。
	//
	// 空值使用默认 14 天；负值表示永久保留。Redis Streams 的历史由
	// Stream 自身保留策略决定，不使用该字段。
	HistoryRetention string `yaml:"history_retention"`
}

// RedisCredentials 返回共享 Redis 后端（spool/state/outbox/dedup/sent/identity）
// 使用的用户名和密码（#305/#536）。
//
// 显式配置 ha.spool.username/password 时优先，任一字段非空即按显式凭据
// 整体生效，避免把不同 Redis 用户的用户名和密码拼在一起；两者都为空且
// ha.lease.backend 为 redis 时沿用 ha.lease 凭据（同一套 Redis 凭据）。
// etcd/k8s（以及 memory/file）租约凭据只用于租约后端，绝不发送给 Redis。
func (c *Config) RedisCredentials() (username, password string) {
	if c.HA.Spool.Username != "" || c.HA.Spool.Password != "" {
		return c.HA.Spool.Username, c.HA.Spool.Password
	}
	if c.HA.Lease.Backend == "redis" {
		// 仅当租约 Redis 与共享数据 Redis 是同一地址时才复用租约凭据，
		// 避免把租约 Redis 凭据发送到另一台 Redis（#536）。
		leaseAddr := strings.TrimSpace(c.HA.Lease.Addr)
		sharedAddr := strings.TrimSpace(c.HA.Spool.Addr)
		if sharedAddr == "" {
			for _, addr := range []string{c.State.Addr, c.HA.Outbox.Addr, c.Identity.Addr} {
				if addr = strings.TrimSpace(addr); addr != "" {
					sharedAddr = addr
					break
				}
			}
		}
		if leaseAddr == "" || sharedAddr == "" || leaseAddr == sharedAddr {
			return c.HA.Lease.Username, c.HA.Lease.Password
		}
	}
	return "", ""
}

// SpoolRedisCredentials 是 RedisCredentials 的兼容别名（#305）。
//
// 全部 Redis 消费方都必须通过 RedisCredentials 解析同一份共享凭据，
// 不能直接读取 ha.lease.username/password（#536）。
func (c *Config) SpoolRedisCredentials() (username, password string) {
	return c.RedisCredentials()
}

// AccountRef 返回账号标识。
func (a AccountConfig) AccountRef() identity.AccountRef {
	return identity.AccountRef{Tenant: a.Tenant, Platform: a.Platform, Account: a.Account}
}

// extractPluginTrust 从 plugins 映射中取出保留键 trust。
//
// 配置监听器与 --check 共用 ParseConfig；这里拒绝把 trust 当成普通插件名，
// 避免 plugins.trust 被静默当作插件配置传给 Host。
func extractPluginTrust(cfg *Config) error {
	raw, ok := cfg.Plugins["trust"]
	if !ok {
		return nil
	}
	delete(cfg.Plugins, "trust")
	if len(raw) == 0 {
		return nil
	}
	data, err := yaml.Marshal(raw)
	if err != nil {
		return fmt.Errorf("config: plugins.trust: %w", err)
	}
	var tc trust.Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&tc); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("config: plugins.trust: %w", err)
	}
	if err := tc.Validate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	cfg.PluginTrust = tc
	return nil
}

// extractPluginRegistry 从 plugins 映射中取出保留键 registry（#427）。
//
// 与 plugins.trust 相同：严格解码（未知字段拒绝），不把 registry 当普通
// 插件配置传入 Host；未配置时表示不启用包管理器源。
func extractPluginRegistry(cfg *Config) error {
	raw, ok := cfg.Plugins["registry"]
	if !ok {
		return nil
	}
	delete(cfg.Plugins, "registry")
	if len(raw) == 0 {
		return nil
	}
	data, err := yaml.Marshal(raw)
	if err != nil {
		return fmt.Errorf("config: plugins.registry: %w", err)
	}
	var rc pkgmgr.Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&rc); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("config: plugins.registry: %w", err)
	}
	if err := rc.Validate(); err != nil {
		return fmt.Errorf("config: plugins.registry: %w", err)
	}
	cfg.PluginRegistry = rc
	return nil
}

// PluginTrustPolicy 加载 lockfile 并构造运行期信任策略（#239）。
// 未配置 plugins.trust 时返回 (nil, nil)。
func (c *Config) PluginTrustPolicy() (*trust.Policy, error) {
	policy, err := c.PluginTrust.Policy()
	if err != nil {
		return nil, fmt.Errorf("config: plugins.trust: %w", err)
	}
	return policy, nil
}

func (c *Config) applyDefaults() {
	if c.Version == 0 {
		c.Version = 1
	}
	c.Logging.Level = normalizeLogLevel(c.Logging.Level)
	c.Logging.Format = normalizeLogFormat(c.Logging.Format)
	if c.Reload.Interval == "" {
		c.Reload.Interval = "2s"
	}
	if c.HA.Mode == "" {
		c.HA.Mode = "process"
	}
	if c.HA.Profile == "" {
		if c.HA.Mode == "node" {
			c.HA.Profile = "strict"
		} else {
			c.HA.Profile = "standard"
		}
	}
	// #700：省略 node.id 时使用保留前缀的确定性自动回退 ID，绝不再回退到
	// "node-1" 或把主机名做有损清洗，因此不会与任何显式合法 node.id 碰撞。
	if c.Node.ID == "" {
		host, _ := os.Hostname()
		c.Node.ID = derivedNodeID(host)
		c.Node.idDerived = true
	}
	if c.HA.Lease.Backend == "" {
		c.HA.Lease.Backend = "memory"
	}
	if c.HA.Spool.Backend == "" {
		c.HA.Spool.Backend = "wal"
	}
	if c.HA.Outbox.Backend == "" {
		c.HA.Outbox.Backend = "file"
	}
	if c.State.Backend == "" {
		c.State.Backend = "memory"
	}
	if c.Media.Backend == "" {
		c.Media.Backend = "local"
	}
	if c.Media.BackendKind() == "object" {
		applyMediaObjectStoreDefaults(&c.Media.ObjectStore)
	}
	if c.Media.Enabled() {
		if c.Media.MaxBytes == 0 {
			c.Media.MaxBytes = 256 << 20
		}
		if c.Media.MaxEntries == 0 {
			c.Media.MaxEntries = 10000
		}
		if c.Media.TTL == "" {
			c.Media.TTL = "168h"
		}
		if c.Media.UploadTTL == "" {
			c.Media.UploadTTL = "24h"
		}
		if c.Media.GCInterval == "" {
			c.Media.GCInterval = "1h"
		}
	}
	if c.I18N.Fallback == "" {
		c.I18N.Fallback = "zh-CN"
	}
	c.DLQ.Retention.applyDefaults()
	if c.Egress.Enabled || len(c.Egress.Subscriptions) > 0 {
		if c.Egress.QueueSize == 0 {
			c.Egress.QueueSize = egress.DefaultQueueSize
		}
		if c.Egress.Workers == 0 {
			c.Egress.Workers = egress.DefaultWorkers
		}
		if c.Egress.DropPolicy == "" {
			c.Egress.DropPolicy = string(egress.DropOldest)
		}
		if c.Egress.DLQDir == "" {
			c.Egress.DLQDir = DefaultDataPath("egress", "dlq")
		}
		c.Egress.DLQRetention.applyDefaults()
		if c.Egress.DLQMaxListRecords <= 0 {
			c.Egress.DLQMaxListRecords = 10000
		}
		for i := range c.Egress.Subscriptions {
			sub := &c.Egress.Subscriptions[i]
			if sub.Timeout == "" {
				sub.Timeout = "10s"
			}
			if sub.Retry.Max == 0 {
				sub.Retry.Max = egress.DefaultRetryMax
			}
			if sub.Retry.Backoff == "" {
				sub.Retry.Backoff = "500ms"
			}
			if sub.Retry.MaxBackoff == "" {
				sub.Retry.MaxBackoff = "30s"
			}
		}
	}

	// #241：公平调度默认开启；配额保持关闭，直到显式配置 per_second/daily_quota。
	if c.QoS.Enabled == nil {
		enabled := true
		c.QoS.Enabled = &enabled
	}
	if c.QoS.Workers == 0 {
		c.QoS.Workers = qos.DefaultWorkers
	}
	if c.QoS.DefaultWeight == 0 {
		c.QoS.DefaultWeight = qos.DefaultWeight
	}
	if c.QoS.MaxBatch == 0 {
		c.QoS.MaxBatch = qos.DefaultMaxBatch
	}
	if c.QoS.ShardIdleTTL == "" {
		c.QoS.ShardIdleTTL = qos.DefaultShardIdleTTL.String()
	}
	if c.QoS.DispatchBatch == 0 {
		c.QoS.DispatchBatch = qos.DefaultDispatchBatch
	}
	if c.QoS.InteractiveWeight == 0 {
		c.QoS.InteractiveWeight = qos.DefaultInteractiveWeight
	}
	if c.QoS.BulkWeight == 0 {
		c.QoS.BulkWeight = qos.DefaultBulkWeight
	}
	if c.QoS.OverQuota == "" {
		c.QoS.OverQuota = string(qos.OverQuotaWait)
	}
	if c.QoS.PerSecond > 0 && !math.IsNaN(c.QoS.PerSecond) && !math.IsInf(c.QoS.PerSecond, 0) && c.QoS.Burst == 0 {
		// 与 qos.Config.Normalize 的 max(1, ceil(per_second)) 与 MaxInt 溢出处理保持一致（#895）。
		c.QoS.Burst = qos.Config{PerSecond: c.QoS.PerSecond}.Normalize().Burst
	}
	if c.HA.Lease.Prefix == "" {
		c.HA.Lease.Prefix = "lease:"
	}
	if c.HA.Lease.Dir == "" {
		c.HA.Lease.Dir = DefaultDataPath("lease")
	}
	if c.HA.Lease.TTL == "" {
		c.HA.Lease.TTL = "10s"
	}
	if c.HA.Lease.Renew == "" {
		c.HA.Lease.Renew = "3s"
	}
	if c.HA.Lease.Grace == "" {
		c.HA.Lease.Grace = "0s"
	}
	for i := range c.Accounts {
		a := &c.Accounts[i]
		if a.Tenant == "" {
			a.Tenant = "default"
		}
		if a.Platform == "" {
			a.Platform = "onebot"
		}
		switch a.Platform {
		case "onebot":
			if a.OneBot.Mode == "" {
				a.OneBot.Mode = "reverse"
			}
			if a.OneBot.Path == "" {
				a.OneBot.Path = "/"
			}
			if a.OneBot.APITimeout == "" {
				a.OneBot.APITimeout = "10s"
			}
		case "telegram":
			if a.Telegram.Mode == "" {
				a.Telegram.Mode = "polling"
			}
			if a.Telegram.Path == "" {
				a.Telegram.Path = "/telegram/webhook"
			}
			if a.Telegram.PollTimeout == "" {
				a.Telegram.PollTimeout = "30s"
			}
		case "milky":
			if a.Milky.BaseURL == "" {
				a.Milky.BaseURL = "http://127.0.0.1:3000"
			}
		case "satori":
			if a.Satori.Mode == "" {
				a.Satori.Mode = "ws"
			}
			if a.Satori.Path == "" {
				a.Satori.Path = "/satori/webhook"
			}
			if a.Satori.Version == "" {
				a.Satori.Version = "v1"
			}
		case "discord":
			if a.Discord.Mode == "" {
				a.Discord.Mode = "gateway"
			}
			if a.Discord.Path == "" {
				a.Discord.Path = "/discord/interactions"
			}
			if a.Discord.ReplayWindow == "" {
				a.Discord.ReplayWindow = "5m"
			}
		case "qq":
			if a.QQ.Mode == "" {
				a.QQ.Mode = "webhook"
			}
			if a.QQ.Path == "" {
				a.QQ.Path = "/qq/webhook"
			}
			if a.QQ.ReplayWindow == "" {
				a.QQ.ReplayWindow = "5m"
			}
		case "wechat":
			if a.WeChat.Path == "" {
				a.WeChat.Path = "/wechat/webhook"
			}
			if a.WeChat.ReplayWindow == "" {
				a.WeChat.ReplayWindow = "5m"
			}
		}
		if a.SpoolDir == "" {
			a.SpoolDir = DefaultDataPath(a.Tenant, a.Platform, a.Account, "spool")
		}
		if a.OutboxDir == "" {
			a.OutboxDir = DefaultDataPath(a.Tenant, a.Platform, a.Account, "outbox")
		}
		if a.StateDir == "" {
			a.StateDir = DefaultDataPath(a.Tenant, a.Platform, a.Account, "state")
		}
		if a.ReplyPolicy == "" {
			a.ReplyPolicy = "fail"
		}
	}
	// #270：共享后端地址只按节点解析一次，不能放在账号循环里；
	// node 模式没有 lease.addr 可继承时必须由 spool.addr 显式提供共享 Redis。
	if c.HA.Spool.Backend == "redis" && c.HA.Spool.Addr == "" && c.HA.Mode != "node" {
		c.HA.Spool.Addr = c.HA.Lease.Addr
	}
	if c.HA.Lease.Backend == "redis" && c.HA.Lease.Addr == "" && c.HA.Mode != "node" {
		c.HA.Lease.Addr = "127.0.0.1:6379"
	}
	if c.HA.Lease.Backend == "etcd" && len(c.HA.Lease.Endpoints) == 0 {
		c.HA.Lease.Endpoints = []string{"127.0.0.1:2379"}
	}
	if c.HA.Lease.Backend == "k8s" && c.HA.Lease.Namespace == "" {
		c.HA.Lease.Namespace = "default"
	}
	if c.HA.Mode == "node" {
		// node 模式的 state/dedup/outbox 都复用同一个共享 Redis 地址；
		// 省略 state.addr/outbox.addr 时不再回落 localhost（#270）。
		if c.State.Addr == "" {
			c.State.Addr = c.HA.Spool.Addr
		}
		if c.HA.Outbox.Backend == "redis" && c.HA.Outbox.Addr == "" {
			c.HA.Outbox.Addr = c.HA.Spool.Addr
		}
	} else {
		if c.HA.Outbox.Addr == "" {
			c.HA.Outbox.Addr = c.HA.Spool.Addr
		}
		if c.HA.Outbox.Addr == "" {
			c.HA.Outbox.Addr = c.HA.Lease.Addr
		}
		if c.HA.Outbox.Backend == "redis" && c.HA.Outbox.Addr == "" {
			c.HA.Outbox.Addr = "127.0.0.1:6379"
		}
	}
	// #234：identity 默认关闭；启用时把节点级存储默认值补齐。identity 是
	// 租户级共享数据，node 模式必须使用共享 Redis（见 validate）。
	if c.Identity.Backend == "" {
		c.Identity.Backend = "memory"
	}
	if c.Identity.Enabled && c.Identity.Dir == "" {
		c.Identity.Dir = DefaultDataPath("identity")
	}
	if c.Identity.Enabled && c.Identity.Addr == "" {
		switch {
		case c.State.Addr != "":
			c.Identity.Addr = c.State.Addr
		case c.HA.Spool.Addr != "":
			c.Identity.Addr = c.HA.Spool.Addr
		default:
			c.Identity.Addr = c.HA.Lease.Addr
		}
	}
	if c.Observability.Tracing.ServiceName == "" {
		c.Observability.Tracing.ServiceName = "remilia"
	}
	if c.Observability.Tracing.Enabled && c.Observability.Tracing.SampleRatio == nil {
		ratio := 1.0
		c.Observability.Tracing.SampleRatio = &ratio
	}
	if c.Observability.PProf.Enabled && c.Observability.PProf.Listen == "" {
		c.Observability.PProf.Listen = c.Admin.Listen
	}
	if c.Observability.CoreDump.Enabled && c.Observability.CoreDump.Dir == "" {
		c.Observability.CoreDump.Dir = DefaultDataPath("coredump")
	}
	if c.Admin.Listen != "" {
		if c.Admin.AuditPath == "" {
			c.Admin.AuditPath = DefaultDataPath("admin-audit.jsonl")
		}
		if c.Admin.IdempotencyPath == "" {
			c.Admin.IdempotencyPath = DefaultDataPath("admin-idempotency.json")
		}
		if c.Admin.IdempotencyTTL == "" {
			c.Admin.IdempotencyTTL = "24h"
		}
	}
	if strings.TrimSpace(c.TUI.Interval) == "" {
		c.TUI.Interval = "2s"
	}
	if c.TUI.Width == 0 {
		c.TUI.Width = 100
	}
}

// ValidatePluginNames 校验 plugins.* 都有对应的已注册 manifest（#285）。
// 未知插件名必须让 --check 失败，而不是在启动时静默忽略。
func (c *Config) ValidatePluginNames(known []string) error {
	set := make(map[string]struct{}, len(known))
	for _, name := range known {
		set[name] = struct{}{}
	}
	for name := range c.Plugins {
		if name == "lang" {
			return errors.New("config: plugins.lang was removed before v2.0; use plugins.i18n")
		}
		if _, ok := set[name]; !ok {
			return fmt.Errorf("config: plugins.%s has no registered plugin manifest", name)
		}
	}
	return nil
}

func (c *Config) validate() error {
	if c.Version != 1 {
		return fmt.Errorf("config: unsupported version %d", c.Version)
	}
	if _, ok := c.Plugins["lang"]; ok {
		return errors.New("config: plugins.lang was removed before v2.0; use plugins.i18n")
	}
	if err := c.validateNodeID(); err != nil {
		return err
	}
	if _, err := c.Scheduler.Settings(); err != nil {
		return err
	}
	if err := c.validateExternalPlugins(); err != nil {
		return err
	}
	switch c.HA.Mode {
	case "standalone", "process", "node":
	default:
		return fmt.Errorf("config: unsupported ha.mode %q", c.HA.Mode)
	}
	switch c.HA.Profile {
	case "standard", "strict":
	default:
		return fmt.Errorf("config: unsupported ha.profile %q", c.HA.Profile)
	}
	if c.HA.Lease.AllowUnsafeRedis && c.HA.Profile != "standard" {
		return errors.New("config: lease.allow_unsafe_redis requires ha.profile: standard")
	}
	switch c.HA.Mode {
	case "standalone":
		if c.HA.Lease.Backend != "memory" || c.HA.Spool.Backend != "wal" || c.HA.Outbox.Backend != "file" {
			return errors.New("config: ha.mode standalone requires lease memory, spool wal, outbox file")
		}
	case "process":
		if c.HA.Lease.Backend != "memory" && c.HA.Lease.Backend != "file" {
			return fmt.Errorf("config: ha.mode process requires lease memory or file, got %q", c.HA.Lease.Backend)
		}
		if c.HA.Spool.Backend != "wal" || c.HA.Outbox.Backend != "file" {
			return errors.New("config: ha.mode process requires spool wal and outbox file")
		}
	case "node":
		switch c.HA.Lease.Backend {
		case "etcd", "k8s":
		case "redis":
			if !c.HA.Lease.AllowUnsafeRedis {
				return errors.New("config: ha.mode node with redis lease requires lease.allow_unsafe_redis: true and ha.profile: standard")
			}
		default:
			return fmt.Errorf("config: ha.mode node requires lease etcd, k8s or redis, got %q", c.HA.Lease.Backend)
		}
		if c.HA.Spool.Backend != "redis" {
			return errors.New("config: ha.mode node requires spool redis")
		}
		if err := c.validateNodeSharedRedis(); err != nil {
			return err
		}
		if err := c.validateNodeEtcdEndpoints(); err != nil {
			return err
		}
		if c.HA.Outbox.Backend == "file" && !c.HA.Outbox.AllowUnsafeFile {
			return errors.New("config: ha.mode node requires ha.outbox.backend: redis; the file outbox loses pending effects on crash takeover (set ha.outbox.backend: redis, or explicitly accept data loss with ha.outbox.allow_unsafe_file: true)")
		}
	}
	if len(c.Accounts) == 0 {
		return errors.New("config: at least one account is required")
	}
	seen := make(map[string]struct{}, len(c.Accounts))
	for i, a := range c.Accounts {
		ref := a.AccountRef()
		if err := ref.Validate(); err != nil {
			return fmt.Errorf("config: account[%d]: %w", i, err)
		}
		if a.Platform != "onebot" && a.Platform != "telegram" && a.Platform != "milky" && a.Platform != "satori" && a.Platform != "discord" && a.Platform != "qq" && a.Platform != "wechat" && a.Platform != "terminal" {
			return fmt.Errorf("config: account[%d]: unsupported platform %q (onebot|telegram|milky|satori|discord|qq|wechat|terminal)", i, a.Platform)
		}
		switch a.Platform {
		case "onebot":
			if err := validateOptionalPositiveDuration(fmt.Sprintf("account[%d].onebot.api_timeout", i), a.OneBot.APITimeout); err != nil {
				return err
			}
			if err := validatePlatformHTTPTimeouts(i, "onebot", a.OneBot.ReadHeaderTimeout, a.OneBot.ReadTimeout, a.OneBot.IdleTimeout); err != nil {
				return err
			}
			if err := onebot.ValidateAllowedOrigins(a.OneBot.AllowedOrigins); err != nil {
				return fmt.Errorf("config: account[%d].onebot.allowed_origins: %w", i, err)
			}
			switch a.OneBot.Mode {
			case "reverse":
				if a.OneBot.Listen == "" {
					return fmt.Errorf("config: account[%d]: onebot.listen is required in reverse mode", i)
				}
			case "forward":
				if a.OneBot.WSURL == "" {
					return fmt.Errorf("config: account[%d]: onebot.ws_url is required in forward mode", i)
				}
			case "http_post":
				if a.OneBot.Listen == "" || a.OneBot.APIURL == "" {
					return fmt.Errorf("config: account[%d]: onebot.listen and onebot.api_url are required in http_post mode", i)
				}
			default:
				return fmt.Errorf("config: account[%d]: unsupported onebot.mode %q", i, a.OneBot.Mode)
			}
		case "telegram":
			if a.Telegram.Token == "" {
				return fmt.Errorf("config: account[%d]: telegram.token is required", i)
			}
			if _, err := time.ParseDuration(a.Telegram.PollTimeout); err != nil {
				return fmt.Errorf("config: account[%d]: invalid telegram.poll_timeout: %w", i, err)
			}
			if err := validatePlatformHTTPTimeouts(i, "telegram", a.Telegram.ReadHeaderTimeout, a.Telegram.ReadTimeout, a.Telegram.IdleTimeout); err != nil {
				return err
			}
			switch a.Telegram.Mode {
			case "polling":
			case "webhook":
				if a.Telegram.Listen == "" {
					return fmt.Errorf("config: account[%d]: telegram.listen is required in webhook mode", i)
				}
			default:
				return fmt.Errorf("config: account[%d]: unsupported telegram.mode %q", i, a.Telegram.Mode)
			}
		case "satori":
			if a.Satori.ServerURL == "" {
				return fmt.Errorf("config: account[%d]: satori.server_url is required", i)
			}
			if err := validatePlatformHTTPTimeouts(i, "satori", a.Satori.ReadHeaderTimeout, a.Satori.ReadTimeout, a.Satori.IdleTimeout); err != nil {
				return err
			}
			switch a.Satori.Mode {
			case "ws":
			case "webhook":
				if a.Satori.Listen == "" {
					return fmt.Errorf("config: account[%d]: satori.listen is required in webhook mode", i)
				}
			default:
				return fmt.Errorf("config: account[%d]: unsupported satori.mode %q", i, a.Satori.Mode)
			}
		case "discord":
			if a.Discord.Token == "" {
				return fmt.Errorf("config: account[%d]: discord.token is required", i)
			}
			if err := validateOptionalPositiveDuration(fmt.Sprintf("account[%d].discord.replay_window", i), a.Discord.ReplayWindow); err != nil {
				return err
			}
			if err := validatePlatformHTTPTimeouts(i, "discord", a.Discord.ReadHeaderTimeout, a.Discord.ReadTimeout, a.Discord.IdleTimeout); err != nil {
				return err
			}
			switch a.Discord.Mode {
			case "gateway":
			case "interactions":
				if a.Discord.Listen == "" || a.Discord.PublicKey == "" {
					return fmt.Errorf("config: account[%d]: discord.listen and discord.public_key are required in interactions mode", i)
				}
			default:
				return fmt.Errorf("config: account[%d]: unsupported discord.mode %q", i, a.Discord.Mode)
			}
		case "qq":
			if a.QQ.AppID == "" || a.QQ.AppSecret == "" {
				return fmt.Errorf("config: account[%d]: qq.app_id and qq.app_secret are required", i)
			}
			if err := validateOptionalPositiveDuration(fmt.Sprintf("account[%d].qq.replay_window", i), a.QQ.ReplayWindow); err != nil {
				return err
			}
			if err := validatePlatformHTTPTimeouts(i, "qq", a.QQ.ReadHeaderTimeout, a.QQ.ReadTimeout, a.QQ.IdleTimeout); err != nil {
				return err
			}
			if err := qq.ValidateTrustedMediaHosts(a.QQ.TrustedMediaHosts); err != nil {
				return fmt.Errorf("config: account[%d].qq.trusted_media_hosts: %w", i, err)
			}
			if a.QQ.ShardCount < 0 {
				return fmt.Errorf("config: account[%d]: qq.shard_count must be >= 0", i)
			}
			shardCount := a.QQ.ShardCount
			if shardCount == 0 {
				shardCount = 1
			}
			if a.QQ.ShardID < 0 || a.QQ.ShardID >= shardCount {
				return fmt.Errorf("config: account[%d]: qq.shard_id %d out of range [0,%d)", i, a.QQ.ShardID, shardCount)
			}
			mode := a.QQ.Mode
			if mode == "" {
				mode = "webhook"
			}
			switch mode {
			case "webhook":
				if a.QQ.Listen == "" {
					return fmt.Errorf("config: account[%d]: qq.listen is required in webhook mode", i)
				}
			case "ws":
			default:
				return fmt.Errorf("config: account[%d]: unsupported qq.mode %q", i, a.QQ.Mode)
			}
			if mode != "ws" && (a.QQ.ShardID != 0 || a.QQ.ShardCount > 1) {
				return fmt.Errorf("config: account[%d]: qq sharding is only supported in ws mode", i)
			}
		case "wechat":
			if err := validateOptionalPositiveDuration(fmt.Sprintf("account[%d].wechat.replay_window", i), a.WeChat.ReplayWindow); err != nil {
				return err
			}
			if err := validatePlatformHTTPTimeouts(i, "wechat", a.WeChat.ReadHeaderTimeout, a.WeChat.ReadTimeout, a.WeChat.IdleTimeout); err != nil {
				return err
			}
			mode := a.WeChat.Mode
			if mode == "" {
				if a.WeChat.Secret != "" {
					mode = "ws"
				} else {
					mode = "webhook"
				}
			}
			switch mode {
			case "ws":
				if a.WeChat.BotID == "" || a.WeChat.Secret == "" {
					return fmt.Errorf("config: account[%d]: wechat.bot_id and wechat.secret are required in ws mode", i)
				}
			case "webhook":
				if a.WeChat.BotID == "" || a.WeChat.Token == "" || a.WeChat.EncodingAESKey == "" || a.WeChat.Listen == "" {
					return fmt.Errorf("config: account[%d]: wechat.bot_id, wechat.token, wechat.encoding_aes_key and wechat.listen are required in webhook mode", i)
				}
			default:
				return fmt.Errorf("config: account[%d]: unsupported wechat.mode %q", i, mode)
			}
		}
		if err := validateAccountConnectors(i, a); err != nil {
			return err
		}
		if _, dup := seen[ref.Key()]; dup {
			return fmt.Errorf("config: duplicate account %s", ref.Key())
		}
		seen[ref.Key()] = struct{}{}
		switch a.ReplyPolicy {
		case "fail", "fallback_active":
		default:
			return fmt.Errorf("config: account[%d]: unsupported reply_policy %q", i, a.ReplyPolicy)
		}
	}
	if err := c.validateTopology(); err != nil {
		return err
	}
	switch c.HA.Lease.Backend {
	case "memory", "file", "redis", "etcd", "k8s":
	default:
		return fmt.Errorf("config: unsupported lease backend %q", c.HA.Lease.Backend)
	}
	switch c.HA.Spool.Backend {
	case "wal", "redis":
	default:
		return fmt.Errorf("config: unsupported spool backend %q", c.HA.Spool.Backend)
	}
	if c.HA.Spool.HistoryRetention != "" {
		if _, err := time.ParseDuration(c.HA.Spool.HistoryRetention); err != nil {
			return fmt.Errorf("config: invalid ha.spool.history_retention: %w", err)
		}
	}
	switch c.HA.Outbox.Backend {
	case "file", "redis":
	default:
		return fmt.Errorf("config: unsupported outbox backend %q", c.HA.Outbox.Backend)
	}
	switch c.State.Backend {
	case "memory", "file", "sqlite", "redis":
	default:
		return fmt.Errorf("config: unsupported state backend %q", c.State.Backend)
	}
	if c.State.MaxEntries < 0 {
		return errors.New("config: state.max_entries must be >= 0")
	}
	if err := c.validateMedia(); err != nil {
		return err
	}
	switch c.Identity.Backend {
	case "memory", "file", "redis":
	default:
		return fmt.Errorf("config: unsupported identity backend %q", c.Identity.Backend)
	}
	if c.Identity.MaxEntries < 0 {
		return errors.New("config: identity.max_entries must be >= 0")
	}
	if c.Identity.Enabled {
		if c.Identity.Backend == "file" && strings.TrimSpace(c.Identity.Dir) == "" {
			return errors.New("config: identity.dir is required for identity backend file")
		}
		// node 模式下 memory/file 只对单节点可见，跨节点解析会分裂身份图。
		if c.HA.Mode == "node" && c.Identity.Backend != "redis" {
			return fmt.Errorf("config: ha.mode node requires identity.backend redis, got %q", c.Identity.Backend)
		}
	}
	if c.HA.Mode == "node" && c.State.Backend != "redis" {
		return errors.New("config: ha.mode node requires state.backend redis")
	}
	if (c.State.Backend == "file" || c.State.Backend == "sqlite") && c.State.Dir == "" {
		for i, a := range c.Accounts {
			if a.StateDir == "" {
				return fmt.Errorf("config: account[%d]: state_dir is required for state.backend %s", i, c.State.Backend)
			}
		}
	}
	for name, pc := range c.Plugins {
		if raw, ok := pc["enabled"]; ok {
			if _, ok := raw.(bool); !ok {
				return fmt.Errorf("config: plugins.%s.enabled must be a boolean", name)
			}
		}
	}
	if err := c.PluginTrust.Validate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if err := c.PluginRegistry.Validate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if err := c.validateAdmin(); err != nil {
		return err
	}
	if err := c.validateLogging(); err != nil {
		return err
	}
	if err := c.validatePlacement(); err != nil {
		return err
	}
	if err := c.validateQoS(); err != nil {
		return err
	}
	if err := c.validateReload(); err != nil {
		return err
	}
	if err := c.validateObservability(); err != nil {
		return err
	}
	if err := c.validateLeaseTimings(); err != nil {
		return err
	}
	if err := c.validateEgress(); err != nil {
		return err
	}
	if _, err := c.DLQ.Retention.Policy(); err != nil {
		return fmt.Errorf("config: dlq.retention: %w", err)
	}
	if c.DLQ.Retention.Disabled && c.DLQ.Enabled {
		// 显式关闭保留限制是允许的，但记录到文档；不在校验阶段静默改动值。
		_ = c.DLQ.Retention.Disabled
	}
	if err := c.validateReplay(); err != nil {
		return err
	}
	if err := c.validateSecrets(c.secretMeta != nil && c.secretMeta.offline); err != nil {
		return err
	}
	return nil
}

// validateReplay 校验 #441 回放/确定性/cassette 配置。
func (c *Config) validateReplay() error {
	r := c.Replay
	if r.VirtualStart != "" {
		if _, err := parseReplayTime(r.VirtualStart, false); err != nil {
			return fmt.Errorf("config: replay.virtual_start: %w", err)
		}
	}
	if r.VirtualEnd != "" {
		if _, err := parseReplayTime(r.VirtualEnd, true); err != nil {
			return fmt.Errorf("config: replay.virtual_end: %w", err)
		}
	}
	if r.VirtualStart != "" && r.VirtualEnd != "" {
		start, _ := parseReplayTime(r.VirtualStart, false)
		end, _ := parseReplayTime(r.VirtualEnd, true)
		if end.Before(start) {
			return errors.New("config: replay.virtual_end must not be before replay.virtual_start")
		}
	}
	switch r.Cassette.Mode {
	case "", "off", "record", "replay":
	default:
		return fmt.Errorf("config: replay.cassette.mode must be off|record|replay, got %q", r.Cassette.Mode)
	}
	switch r.Cassette.MissPolicy {
	case "", "fail", "record", "passthrough", "fallback":
	default:
		return fmt.Errorf("config: replay.cassette.miss_policy must be fail|record|passthrough|fallback, got %q", r.Cassette.MissPolicy)
	}
	if r.Cassette.MaxResponseBytes < 0 {
		return errors.New("config: replay.cassette.max_response_bytes must be >= 0")
	}
	if r.Cassette.MaxRequestBytes < 0 {
		return errors.New("config: replay.cassette.max_request_bytes must be >= 0")
	}
	if r.Cassette.MaxEntries < 0 {
		return errors.New("config: replay.cassette.max_entries must be >= 0")
	}
	return nil
}

func parseReplayTime(raw string, endOfDay bool) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.ParseInLocation("2006-01-02", raw, time.UTC); err == nil {
		if endOfDay {
			return t.Add(24*time.Hour - time.Nanosecond), nil
		}
		return t, nil
	}
	return time.Time{}, fmt.Errorf("invalid time %q (want RFC3339 or YYYY-MM-DD)", raw)
}

// validateAdmin 校验 admin.tokens、审计与幂等配置（#187）。
//
// 与 control.New 使用同一套 token 规则校验；public 监听必须至少配置一个 token，
// 回环监听允许省略 token（本地免鉴权模式）。
func (c *Config) validateAdmin() error {
	rules, err := c.AdminTokenRules()
	if err != nil {
		return err
	}
	if len(c.Admin.Tokens) > 0 && c.Admin.Listen == "" {
		return errors.New("config: admin.tokens require admin.listen")
	}
	if c.Admin.Listen == "" {
		if c.Admin.AuditPath != "" || c.Admin.IdempotencyPath != "" || c.Admin.IdempotencyTTL != "" {
			return errors.New("config: admin.audit_path/admin.idempotency_path require admin.listen")
		}
		return nil
	}
	if len(rules) == 0 && !control.IsLoopbackListen(c.Admin.Listen) {
		return fmt.Errorf("config: admin.tokens is required when admin.listen %q is not loopback", c.Admin.Listen)
	}
	if c.Admin.IdempotencyTTL != "" {
		ttl, err := time.ParseDuration(c.Admin.IdempotencyTTL)
		if err != nil {
			return fmt.Errorf("config: admin.idempotency_ttl: %w", err)
		}
		if ttl <= 0 {
			return errors.New("config: admin.idempotency_ttl must be > 0")
		}
	}
	if c.Admin.SSEMaxSubscribers < 0 || c.Admin.SSEMaxSubscribers > 256 {
		return errors.New("config: admin.sse_max_subscribers must be between 0 and 256")
	}
	if c.Admin.SSESubscriberBuffer < 0 || c.Admin.SSESubscriberBuffer > 256 {
		return errors.New("config: admin.sse_subscriber_buffer must be between 0 and 256")
	}
	if strings.TrimSpace(c.Admin.SSEHeartbeat) != "" {
		d, err := time.ParseDuration(strings.TrimSpace(c.Admin.SSEHeartbeat))
		if err != nil {
			return fmt.Errorf("config: admin.sse_heartbeat: %w", err)
		}
		if d < 10*time.Millisecond {
			return errors.New("config: admin.sse_heartbeat must be >= 10ms")
		}
	}
	return nil
}

// validateLeaseTimings 校验 ha.lease.ttl/renew/grace（#536）。
//
// 拒绝零/负值、renew>=ttl、grace>=ttl 与非法 duration；配置默认值
// （10s/3s/0s）仍由 applyDefaults 在解析后补齐。
func (c *Config) validateLeaseTimings() error {
	parse := func(path, raw string) (time.Duration, error) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return 0, fmt.Errorf("config: %s: duration is empty", path)
		}
		d, err := time.ParseDuration(raw)
		if err != nil {
			return 0, fmt.Errorf("config: %s: invalid duration %q: %w", path, raw, err)
		}
		return d, nil
	}
	ttl, err := parse("ha.lease.ttl", c.HA.Lease.TTL)
	if err != nil {
		return err
	}
	renew, err := parse("ha.lease.renew", c.HA.Lease.Renew)
	if err != nil {
		return err
	}
	grace, err := parse("ha.lease.grace", c.HA.Lease.Grace)
	if err != nil {
		return err
	}
	if ttl <= 0 {
		return fmt.Errorf("config: ha.lease.ttl must be > 0, got %q", strings.TrimSpace(c.HA.Lease.TTL))
	}
	if renew <= 0 {
		return fmt.Errorf("config: ha.lease.renew must be > 0, got %q", strings.TrimSpace(c.HA.Lease.Renew))
	}
	if grace < 0 {
		return fmt.Errorf("config: ha.lease.grace must be >= 0, got %q", strings.TrimSpace(c.HA.Lease.Grace))
	}
	if renew >= ttl {
		return fmt.Errorf("config: ha.lease.renew (%s) must be less than ha.lease.ttl (%s) so leases renew before expiry", renew, ttl)
	}
	if grace >= ttl {
		return fmt.Errorf("config: ha.lease.grace (%s) must be less than ha.lease.ttl (%s)", grace, ttl)
	}
	return nil
}

// validateNodeEtcdEndpoints 确保 node 模式的 etcd 租约使用显式、非回环的
// endpoints（#768）。applyDefaults 在非 node 场景仍保留 127.0.0.1:2379 默认，
// 但 node 模式若隐式落到该默认值会让每个节点连接各自的本地 etcd，无法共享
// 租约 key 并导致 split-brain；因此这里与共享 Redis 校验同等 fail closed。
func (c *Config) validateNodeEtcdEndpoints() error {
	if c.HA.Mode != "node" || c.HA.Lease.Backend != "etcd" {
		return nil
	}
	if len(c.HA.Lease.Endpoints) == 0 {
		return errors.New("config: ha.mode node requires ha.lease.endpoints with shared non-loopback etcd endpoints (no implicit localhost default)")
	}
	for i, ep := range c.HA.Lease.Endpoints {
		raw := strings.TrimSpace(ep)
		if raw == "" {
			return fmt.Errorf("config: ha.lease.endpoints[%d] must not be empty in ha.mode node", i)
		}
		host, err := sharedEtcdEndpointHost(raw)
		if err != nil {
			return fmt.Errorf("config: ha.lease.endpoints[%d]: invalid etcd endpoint %q: %w", i, ep, err)
		}
		if host == "" || strings.EqualFold(host, "localhost") {
			return fmt.Errorf("config: ha.lease.endpoints[%d]: ha.mode node requires shared non-loopback etcd endpoints, got loopback %q (no implicit localhost default)", i, ep)
		}
		if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsUnspecified()) {
			return fmt.Errorf("config: ha.lease.endpoints[%d]: ha.mode node requires shared non-loopback etcd endpoints, got loopback/unspecified %q (no implicit localhost default)", i, ep)
		}
	}
	return nil
}

// sharedEtcdEndpointHost 从 etcd endpoint（host:port 或带 scheme 的 URL）提取 host。
func sharedEtcdEndpointHost(raw string) (string, error) {
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return "", err
		}
		if u.Host == "" {
			return "", errors.New("missing host")
		}
		return u.Hostname(), nil
	}
	host, _, err := net.SplitHostPort(raw)
	if err != nil {
		return "", err
	}
	return host, nil
}

// validateNodeSharedRedis 确保 node 模式的共享 Redis 后端使用显式、非回环且一致的地址。
// etcd/k8s 租约没有 lease.addr 可继承，空地址或 localhost 会让每个节点写自己的 Redis（#270）；
// node 模式下 spool/state/outbox/identity 共享同一 Redis 与同一份凭据（#536）。
func (c *Config) validateNodeSharedRedis() error {
	checks := []struct {
		key     string
		addr    string
		enabled bool
	}{
		{"ha.spool.addr", c.HA.Spool.Addr, c.HA.Spool.Backend == "redis"},
		{"state.addr", c.State.Addr, c.State.Backend == "redis"},
		{"ha.outbox.addr", c.HA.Outbox.Addr, c.HA.Outbox.Backend == "redis"},
		{"identity.addr", c.Identity.Addr, c.Identity.Enabled && c.Identity.Backend == "redis"},
		{"ha.lease.addr", c.HA.Lease.Addr, c.HA.Lease.Backend == "redis"},
	}
	for _, check := range checks {
		if !check.enabled {
			continue
		}
		if strings.TrimSpace(check.addr) == "" {
			return fmt.Errorf("config: ha.mode node requires %s with a shared Redis address (no implicit localhost default)", check.key)
		}
		if err := validateSharedRedisAddr(check.key, check.addr); err != nil {
			return err
		}
	}
	shared := strings.TrimSpace(c.HA.Spool.Addr)
	sharedChecks := []struct {
		key     string
		addr    string
		enabled bool
	}{
		{"state.addr", c.State.Addr, c.State.Backend == "redis"},
		{"ha.outbox.addr", c.HA.Outbox.Addr, c.HA.Outbox.Backend == "redis"},
		{"identity.addr", c.Identity.Addr, c.Identity.Enabled && c.Identity.Backend == "redis"},
	}
	for _, check := range sharedChecks {
		if !check.enabled {
			continue
		}
		if addr := strings.TrimSpace(check.addr); addr != shared {
			return fmt.Errorf("config: %s (%q) must match ha.spool.addr (%q) in ha.mode node; all shared Redis consumers must use one Redis", check.key, addr, shared)
		}
	}
	if c.HA.Lease.Backend == "redis" {
		leaseAddr := strings.TrimSpace(c.HA.Lease.Addr)
		explicitCreds := c.HA.Spool.Username != "" || c.HA.Spool.Password != ""
		if leaseAddr != shared && !explicitCreds {
			return fmt.Errorf("config: ha.lease.addr (%q) differs from ha.spool.addr (%q) in ha.mode node; set explicit ha.spool.username/password so lease credentials are not sent to the shared Redis", leaseAddr, shared)
		}
	}
	return nil
}

// validatePlacement 校验放置策略（#236）。
//
// 空 selector 会匹配所有账号，作为 affinity 无意义、作为 anti_affinity 会拒绝
// 全部账号；这里直接拒绝，避免配置手误让节点永远不参与竞争。
func (c *Config) validatePlacement() error {
	if c.Placement.Capacity < 0 {
		return errors.New("config: placement.capacity must be >= 0")
	}
	configured := make(map[string]bool, len(c.Accounts))
	for _, account := range c.Accounts {
		configured[account.AccountRef().Key()] = true
	}
	for key := range c.Placement.Accounts {
		ref, err := identity.ParseKey(key)
		if err != nil {
			return fmt.Errorf("config: placement.accounts[%q]: %w", key, err)
		}
		if !configured[ref.Key()] {
			return fmt.Errorf("config: placement.accounts[%q] is not a configured account", key)
		}
	}
	groups := []struct {
		name      string
		selectors []PlacementSelectorConfig
	}{
		{"affinity", c.Placement.Affinity},
		{"anti_affinity", c.Placement.AntiAffinity},
	}
	for _, group := range groups {
		for i, selector := range group.selectors {
			if len(selector.Tenants) == 0 && len(selector.Platforms) == 0 && len(selector.Accounts) == 0 &&
				len(selector.MatchNodeLabels) == 0 && len(selector.MatchAccountLabels) == 0 {
				return fmt.Errorf("config: placement.%s[%d] is empty; an empty selector matches every account", group.name, i)
			}
			for _, key := range selector.Accounts {
				if _, err := identity.ParseKey(key); err != nil {
					return fmt.Errorf("config: placement.%s[%d].accounts: %w", group.name, i, err)
				}
			}
		}
	}
	if err := c.validatePlacementWatch(); err != nil {
		return err
	}
	return nil
}

func (c *Config) validatePlacementWatch() error {
	w := c.Placement.Watch
	if strings.TrimSpace(w.Interval) != "" {
		d, err := time.ParseDuration(strings.TrimSpace(w.Interval))
		if err != nil {
			return fmt.Errorf("config: placement.watch.interval: %w", err)
		}
		if d <= 0 {
			return errors.New("config: placement.watch.interval must be > 0")
		}
	}
	if strings.TrimSpace(w.MinViolationDuration) != "" {
		d, err := time.ParseDuration(strings.TrimSpace(w.MinViolationDuration))
		if err != nil {
			return fmt.Errorf("config: placement.watch.min_violation_duration: %w", err)
		}
		if d < 0 {
			return errors.New("config: placement.watch.min_violation_duration must be >= 0")
		}
	}
	if strings.TrimSpace(w.Cooldown) != "" {
		d, err := time.ParseDuration(strings.TrimSpace(w.Cooldown))
		if err != nil {
			return fmt.Errorf("config: placement.watch.cooldown: %w", err)
		}
		if d < 0 {
			return errors.New("config: placement.watch.cooldown must be >= 0")
		}
	}
	if w.Hysteresis < 0 || w.Hysteresis > 1000 {
		return errors.New("config: placement.watch.hysteresis must be between 0 and 1000")
	}
	if w.MaxMovesPerCycle < 0 || w.MaxMovesPerCycle > 100 {
		return errors.New("config: placement.watch.max_moves_per_cycle must be between 0 and 100")
	}
	if err := c.PlacementWatch().Validate(); err != nil {
		return fmt.Errorf("config: placement.watch: %w", err)
	}
	if strings.TrimSpace(c.TUI.Interval) != "" {
		d, err := time.ParseDuration(strings.TrimSpace(c.TUI.Interval))
		if err != nil {
			return fmt.Errorf("config: tui.interval: %w", err)
		}
		if d < 100*time.Millisecond {
			return errors.New("config: tui.interval must be >= 100ms")
		}
	}
	if c.TUI.Width < 40 || c.TUI.Width > 240 {
		return fmt.Errorf("config: tui.width must be between 40 and 240, got %d", c.TUI.Width)
	}
	return nil
}

// validateQoS 校验公平调度与入口配额配置（#241）。
//
// 关闭 qos 时其余字段没有运行时效果，但仍校验取值范围，避免“看起来配置了”
// 的字段在重新开启后突然生效导致行为漂移。
func (c *Config) validateQoS() error {
	q := c.QoS
	if q.Workers < 1 || q.Workers > 4096 {
		return fmt.Errorf("config: qos.workers must be between 1 and 4096, got %d", q.Workers)
	}
	if q.DefaultWeight < 1 || q.DefaultWeight > 1000 {
		return fmt.Errorf("config: qos.default_weight must be between 1 and 1000, got %d", q.DefaultWeight)
	}
	for key, weight := range q.Weights {
		if strings.TrimSpace(key) == "" {
			return errors.New("config: qos.weights key must not be empty")
		}
		if weight < 1 || weight > 1000 {
			return fmt.Errorf("config: qos.weights[%q] must be between 1 and 1000, got %d", key, weight)
		}
	}
	if q.MaxBatch < 1 || q.MaxBatch > 1<<16 {
		return fmt.Errorf("config: qos.max_batch must be between 1 and 65536, got %d", q.MaxBatch)
	}
	d, err := time.ParseDuration(strings.TrimSpace(q.ShardIdleTTL))
	if err != nil {
		return fmt.Errorf("config: qos.shard_idle_ttl: %w", err)
	}
	if d <= 0 {
		return fmt.Errorf("config: qos.shard_idle_ttl must be > 0, got %s", q.ShardIdleTTL)
	}
	if q.DispatchBatch < 1 || q.DispatchBatch > 1<<16 {
		return fmt.Errorf("config: qos.dispatch_batch must be between 1 and 65536, got %d", q.DispatchBatch)
	}
	if q.InteractiveWeight < 1 || q.InteractiveWeight > 1000 || q.BulkWeight < 1 || q.BulkWeight > 1000 {
		return fmt.Errorf("config: qos.interactive_weight/qos.bulk_weight must be between 1 and 1000, got %d:%d",
			q.InteractiveWeight, q.BulkWeight)
	}
	if math.IsNaN(q.PerSecond) || math.IsInf(q.PerSecond, 0) {
		return fmt.Errorf("config: qos.per_second must be finite, got %v", q.PerSecond)
	}
	if q.PerSecond < 0 || (q.PerSecond == 0 && math.Signbit(q.PerSecond)) {
		return fmt.Errorf("config: qos.per_second must be >= 0, got %v", q.PerSecond)
	}
	if q.Burst < 0 {
		return fmt.Errorf("config: qos.burst must be >= 0, got %d", q.Burst)
	}
	if q.Burst > 0 && q.PerSecond == 0 {
		return errors.New("config: qos.burst requires qos.per_second > 0")
	}
	if q.DailyQuota < 0 {
		return fmt.Errorf("config: qos.daily_quota must be >= 0, got %d", q.DailyQuota)
	}
	switch q.OverQuota {
	case "", string(qos.OverQuotaWait), string(qos.OverQuotaReject):
	default:
		return fmt.Errorf("config: qos.over_quota: unsupported mode %q (wait|reject)", q.OverQuota)
	}
	settings := q.Settings()
	if err := settings.Validate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	return nil
}

// validateLogging 校验 logging.level / logging.format。
//
// 具体的 handler 构造与文件打开留给运行期日志管理器；这里只做无副作用的
// 枚举校验，保证 --check 与热加载使用同一套规则。
func (c *Config) validateLogging() error {
	if _, err := ParseLogLevel(c.Logging.Level); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	switch normalizeLogFormat(c.Logging.Format) {
	case "text", "json":
	default:
		return fmt.Errorf("config: logging.format: unsupported format %q (text|json)", c.Logging.Format)
	}
	return nil
}

// validateReload 校验轮询间隔；最小 1s，避免把配置监听变成忙轮询。
func (c *Config) validateReload() error {
	interval, err := time.ParseDuration(strings.TrimSpace(c.Reload.Interval))
	if err != nil {
		return fmt.Errorf("config: reload.interval: %w", err)
	}
	if interval < time.Second {
		return fmt.Errorf("config: reload.interval must be at least 1s, got %s", interval)
	}
	return nil
}

// NormalizeLogLevel 归一化日志级别；空值回落到 info。
func NormalizeLogLevel(level string) string {
	return normalizeLogLevel(level)
}

// NormalizeLogFormat 归一化日志格式；空值回落到 text。
func NormalizeLogFormat(format string) string {
	return normalizeLogFormat(format)
}

func normalizeLogLevel(level string) string {
	level = strings.ToLower(strings.TrimSpace(level))
	if level == "" {
		return "info"
	}
	return level
}

func normalizeLogFormat(format string) string {
	format = strings.ToLower(strings.TrimSpace(format))
	if format == "" {
		return "text"
	}
	return format
}

// ParseLogLevel 把配置值映射为 slog.Level；运行期 handler 与校验共用。
func ParseLogLevel(level string) (slog.Level, error) {
	switch normalizeLogLevel(level) {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("logging.level: unsupported level %q (debug|info|warn|error)", level)
	}
}

// validateObservability 校验 tracing/pprof/coredump 的安全约束。
func (c *Config) validateObservability() error {
	tr := c.Observability.Tracing
	if tr.SampleRatio != nil {
		ratio := *tr.SampleRatio
		if math.IsNaN(ratio) || math.IsInf(ratio, 0) {
			return fmt.Errorf("config: observability.tracing.sample_ratio must be finite, got %v", ratio)
		}
	}
	if tr.Enabled {
		if strings.TrimSpace(tr.Endpoint) == "" {
			return errors.New("config: observability.tracing.endpoint is required when tracing is enabled")
		}
		if tr.SampleRatio != nil && (*tr.SampleRatio < 0 || *tr.SampleRatio > 1) {
			return fmt.Errorf("config: observability.tracing.sample_ratio must be between 0 and 1, got %v", *tr.SampleRatio)
		}
	}
	pp := c.Observability.PProf
	if pp.Enabled {
		addr := pp.Listen
		if addr == "" {
			addr = c.Admin.Listen
		}
		if addr == "" {
			return errors.New("config: observability.pprof.enabled requires observability.pprof.listen or admin.listen")
		}
		token := pp.Token
		if token == "" {
			token = c.AdminPrimaryToken()
		}
		// 与 admin 一致：pprof 默认只允许回环监听；对外监听必须显式配置 token。
		if token == "" && !isLoopbackListenAddr(addr) {
			return fmt.Errorf("config: observability.pprof requires a token when listening on non-loopback address %q", addr)
		}
	}
	cd := c.Observability.CoreDump
	if cd.Enabled && strings.TrimSpace(cd.Dir) == "" {
		return errors.New("config: observability.coredump.dir is required when coredump is enabled")
	}
	return nil
}

// validateSharedRedisAddr 拒绝空 host、localhost 和回环 IP；无法解析为 host:port 也失败。
func validateSharedRedisAddr(key, addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("config: %s: invalid Redis address %q: %w", key, addr, err)
	}
	if host == "" || strings.EqualFold(host, "localhost") {
		return fmt.Errorf("config: %s: ha.mode node requires a shared Redis address, got loopback %q", key, addr)
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return fmt.Errorf("config: %s: ha.mode node requires a shared Redis address, got loopback %q", key, addr)
	}
	return nil
}

// isLoopbackListenAddr 报告监听地址是否只绑定回环接口（支持 :0 端口）。
func isLoopbackListenAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Duration 解析时长字符串；非法值返回 0（调用方应先用 validate 拦截）。
func Duration(s string) time.Duration {
	d, _ := time.ParseDuration(strings.TrimSpace(s))
	return d
}

// MediaKey 解析 media.encrypt_key；未配置时返回 nil。
func (c *Config) MediaKey() ([]byte, error) {
	key, err := media.DecodeKey(c.Media.EncryptKey)
	if err != nil {
		return nil, fmt.Errorf("config: media.encrypt_key: %w", err)
	}
	return key, nil
}

func (c *Config) mediaEncryptionConfigured() bool {
	return c != nil && (strings.TrimSpace(c.Media.Encryption.ActiveKeyID) != "" || len(c.Media.Encryption.Keys) > 0)
}

// MediaEncryptionConfigured 报告是否配置了媒体 at-rest 加密（含历史 encrypt_key）。
func (c *Config) MediaEncryptionConfigured() bool {
	return c != nil && (strings.TrimSpace(c.Media.EncryptKey) != "" || c.mediaEncryptionConfigured())
}

func (c *Config) mediaActiveKeyID() string {
	if c == nil {
		return ""
	}
	if id := strings.TrimSpace(c.Media.Encryption.ActiveKeyID); id != "" {
		return id
	}
	if len(c.Media.Encryption.Keys) == 1 {
		return strings.TrimSpace(c.Media.Encryption.Keys[0].ID)
	}
	return ""
}

// MediaKeyring 根据 media.encryption 构造媒体加密 keyring；未配置返回 (nil, nil)。
func (c *Config) MediaKeyring() (*media.Keyring, error) {
	if c == nil || len(c.Media.Encryption.Keys) == 0 {
		return nil, nil
	}
	keys := make([]media.EncryptionKey, 0, len(c.Media.Encryption.Keys))
	for i, key := range c.Media.Encryption.Keys {
		material := strings.TrimSpace(key.Key)
		if secret.IsRefCandidate(material) {
			return nil, fmt.Errorf("config: media.encryption.keys[%d].key: unresolved secret reference", i)
		}
		decoded, err := media.DecodeKey(material)
		if err != nil {
			return nil, fmt.Errorf("config: media.encryption.keys[%d]: %w", i, err)
		}
		keys = append(keys, media.EncryptionKey{ID: strings.TrimSpace(key.ID), Material: decoded})
	}
	ring, err := media.NewKeyring(c.mediaActiveKeyID(), keys...)
	if err != nil {
		return nil, fmt.Errorf("config: media.encryption: %w", err)
	}
	return ring, nil
}

func (c *Config) mediaEncryptionConfigError() error {
	if c == nil || !c.mediaEncryptionConfigured() {
		return nil
	}
	legacyKeySet := c.Media.EncryptKey != ""
	if len(c.Media.Encryption.Keys) == 0 {
		return errors.New("config: media.encryption.active_key_id requires at least one key in media.encryption.keys")
	}
	seen := make(map[string]struct{}, len(c.Media.Encryption.Keys))
	for i, key := range c.Media.Encryption.Keys {
		id := strings.TrimSpace(key.ID)
		if err := media.ValidateKeyID(id); err != nil {
			return fmt.Errorf("config: media.encryption.keys[%d]: %w", i, err)
		}
		if _, dup := seen[id]; dup {
			return fmt.Errorf("config: media.encryption.keys[%d]: duplicate key id %q", i, id)
		}
		if legacyKeySet && id == media.LegacyKeyID {
			return fmt.Errorf("config: media.encryption.keys[%d]: duplicate key id %q (already mapped from media.encrypt_key)", i, id)
		}
		seen[id] = struct{}{}
		path := fmt.Sprintf("media.encryption.keys[%d].key", i)
		material := strings.TrimSpace(key.Key)
		if material == "" {
			return fmt.Errorf("config: %s: key is required", path)
		}
		if secret.IsRefCandidate(material) {
			if c.pendingSecretPath(path) {
				if _, err := secret.ParseRef(material); err == nil {
					continue
				}
			}
			return fmt.Errorf("config: %s: secret reference was not resolved", path)
		}
		if _, err := media.DecodeKey(material); err != nil {
			return fmt.Errorf("config: %s: %w", path, err)
		}
	}
	active := c.mediaActiveKeyID()
	if active == "" {
		return errors.New("config: media.encryption.active_key_id is required when multiple keys are configured")
	}
	if _, ok := seen[active]; !ok {
		return fmt.Errorf("config: media.encryption.active_key_id %q is not present in media.encryption.keys", active)
	}
	return nil
}

// validateMedia 校验媒体缓存配置。
func (c *Config) validateMedia() error {
	if c.Media.MaxBytes < 0 {
		return errors.New("config: media.max_bytes must be >= 0")
	}
	if c.Media.MaxEntries < 0 {
		return errors.New("config: media.max_entries must be >= 0")
	}
	backend := c.Media.BackendKind()
	switch backend {
	case "local", "object":
	default:
		return fmt.Errorf("config: unsupported media.backend %q (local|object)", c.Media.Backend)
	}
	if backend != "object" && c.Media.ObjectStore.configured() {
		return errors.New("config: media.object_store requires media.backend: object")
	}
	if !c.Media.Enabled() {
		if c.Media.EncryptKey != "" || c.mediaEncryptionConfigured() || c.Media.TTL != "" || c.Media.UploadTTL != "" || c.Media.GCInterval != "" ||
			c.Media.MaxBytes != 0 || c.Media.MaxEntries != 0 {
			return errors.New("config: media.dir is required when other media.* fields are set")
		}
		return nil
	}
	if backend == "object" {
		if err := c.validateMediaObjectStore(); err != nil {
			return err
		}
	}
	for key, value := range map[string]string{
		"media.ttl":         c.Media.TTL,
		"media.upload_ttl":  c.Media.UploadTTL,
		"media.gc_interval": c.Media.GCInterval,
	} {
		if value == "" {
			continue
		}
		d, err := time.ParseDuration(value)
		if err != nil {
			return fmt.Errorf("config: invalid %s: %w", key, err)
		}
		if d <= 0 {
			return fmt.Errorf("config: %s must be > 0", key)
		}
	}
	if c.Media.EncryptKey != "" {
		if _, err := c.MediaKey(); err != nil {
			return err
		}
	}
	if err := c.mediaEncryptionConfigError(); err != nil {
		return err
	}
	if !c.mediaEncryptionPending() {
		if _, err := c.MediaKeyring(); err != nil {
			return err
		}
	}
	return nil
}

func (c *Config) mediaEncryptionPending() bool {
	if c == nil {
		return false
	}
	for i, key := range c.Media.Encryption.Keys {
		material := strings.TrimSpace(key.Key)
		if secret.IsRefCandidate(material) && c.pendingSecretPath(fmt.Sprintf("media.encryption.keys[%d].key", i)) {
			return true
		}
	}
	return false
}

// AccountDLQDir 返回账号的 handler 死信目录；未启用时为空。
func (c *Config) AccountDLQDir(ac AccountConfig) string {
	if !c.DLQ.Enabled {
		return ""
	}
	return c.AccountDLQDirPath(ac)
}

// AccountDLQFilePath 返回账号 handler JSONL 文件的确定路径（即使 dlq.enabled=false
// 也可用于运维只读检查/清理历史记录；BuildDLQ 仍以 AccountDLQDir 判断是否启用）。
func (c *Config) AccountDLQFilePath(ac AccountConfig) string {
	return filepath.Join(c.AccountDLQDirPath(ac), "handler.jsonl")
}

func (c *Config) AccountDLQDirPath(ac AccountConfig) string {
	if c.DLQ.Dir != "" {
		return filepath.Join(c.DLQ.Dir, ac.Tenant, ac.Platform, ac.Account)
	}
	return DefaultDataPath(ac.Tenant, ac.Platform, ac.Account, "dlq")
}

// DefaultDataPath 返回 v2 默认数据根目录 data/v2 下的路径（#761）。
// 与 v1 曾使用的 data/ 目录隔离，避免省略可选路径时混用旧数据。
func DefaultDataPath(parts ...string) string {
	all := append([]string{"data", "v2"}, parts...)
	return filepath.Join(all...)
}

// DisabledPlugins 返回显式 enabled: false 的插件集合。
func (c *Config) DisabledPlugins() map[string]bool {
	out := make(map[string]bool)
	for name, pc := range c.Plugins {
		if enabled, ok := pc["enabled"].(bool); ok && !enabled {
			out[name] = true
		}
	}
	return out
}
