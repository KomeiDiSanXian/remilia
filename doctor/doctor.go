// Package doctor 提供 v2 的启动前自检（remilia doctor 与 GET /api/v1/doctor）。
//
// 设计原则：
//   - 每个检查相互独立，单项失败不会中断其余检查；
//   - 只读：不消费事件、不写生产状态、不创建缺失目录；目录探针只在已存在的
//     目录中创建并删除自己的临时文件，缺失路径按未初始化/不可用报告；
//   - 所有文本输出经过脱敏，token/密码不会进入报告、JSON 或日志；
//   - 报告结构稳定，可直接作为 CI 门禁与 #171 切换验收证据；
//   - admin GET /api/v1/doctor 会执行目录探针与本地 state 打开，控制面只允许
//     operator/owner 调用，viewer 不能借此触发写探针（#354）。
package doctor

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// DefaultTimeout 是单项检查的默认超时。
const DefaultTimeout = 10 * time.Second

// Redacted 是脱敏占位符。
const Redacted = "<redacted>"

// Status 是单项检查的结论。
type Status string

const (
	// StatusPass 表示检查通过。
	StatusPass Status = "pass"
	// StatusFail 表示检查失败；CLI 会以非零退出码结束。
	StatusFail Status = "fail"
	// StatusSkip 表示当前配置/模式下不适用。
	StatusSkip Status = "skip"
	// StatusUnknown 表示无法得出结论（例如依赖不可达、未提供注册表）。
	StatusUnknown Status = "unknown"
)

// Check 是一项检查的结论。
type Check struct {
	Name       string         `json:"name"`
	Status     Status         `json:"status"`
	Message    string         `json:"message"`
	Hint       string         `json:"hint,omitempty"`
	DurationMS int64          `json:"duration_ms"`
	Details    map[string]any `json:"details,omitempty"`
}

// Summary 是按状态汇总的计数。
type Summary struct {
	Pass    int `json:"pass"`
	Fail    int `json:"fail"`
	Skip    int `json:"skip"`
	Unknown int `json:"unknown"`
}

// Report 是 doctor 的稳定 JSON 报告。
type Report struct {
	GeneratedAt      time.Time `json:"generated_at"`
	Node             string    `json:"node"`
	Version          string    `json:"version,omitempty"`
	FrameworkVersion string    `json:"framework_version,omitempty"`
	Summary          Summary   `json:"summary"`
	Checks           []Check   `json:"checks"`
}

// Failed 报告是否存在失败项。
func (r Report) Failed() bool { return r.Summary.Fail > 0 }

// Input 是一次 doctor 运行所需的全部输入。
//
// Config 由 cmd/remilia 从 v2 配置投影而来；doctor 包不依赖 cmd 的类型，
// 因此也可以被 admin 端点与其他工具直接调用。
type Input struct {
	// Version 是 distribution 版本（ldflags 注入，可为空）。
	Version string
	// FrameworkVersion 是 framework 版本（v2.x.y，ldflags 注入；为空则省略）。
	FrameworkVersion string
	// Node 是节点标识；为空时回退到 Config.Node 或主机名。
	Node string
	// ConfigPath 是原始配置文件路径，用于扫描环境变量引用。
	ConfigPath string
	// Config 是投影后的配置；nil 表示加载/校验失败。
	Config *Config
	// ConfigErr 是配置加载或严格校验的错误。
	ConfigErr error
	// Registry 是已注册的内置插件表；nil 时 plugin 检查为 unknown。
	Registry *plugin.Registry
	// RegistryErr 是内置插件注册失败的错误。
	RegistryErr error
	// Extensions 可选；运行中插件扩展注册表（#426）。非 nil 时追加插件
	// 通过 Context.DoctorChecks 注册的检查，单项超时/panic/失败互不影响。
	Extensions *plugin.ExtensionRegistry
	// Online 为 true 时探测平台凭据；默认只做离线检查。
	Online bool
	// Account 是 tenant/platform/account 过滤；空表示全部账号。
	Account string
	// Timeout 是单项检查超时；<=0 时使用 DefaultTimeout。
	Timeout time.Duration
	// HTTPClient 覆盖平台凭据探测使用的 HTTP 客户端（测试注入）。
	HTTPClient *http.Client
	// Probe 覆盖 Redis/etcd 探测实现（测试注入）。
	Probe BackendProbe
	// DiscordAPIBase 覆盖 Discord API 根地址（测试注入，默认官方地址）。
	DiscordAPIBase string
	// Now 覆盖当前时间（测试注入）。
	Now func() time.Time
	// SecretCheck 由调用方投影密钥 provider/引用/加密诊断（#429）；nil 表示未接入。
	SecretCheck func(ctx context.Context, online bool) SecretCheckResult
	// SecretResolveErr 是 --online 模式下解析外部密钥引用失败的错误（#550）。
	// 非 nil 时平台/媒体凭据探测不得使用未解析引用发起请求，而应报告明确的
	// 密钥解析失败；离线模式不设置该字段。
	SecretResolveErr error
}

// SecretCheckResult 是密钥 provider/引用/信封加密的诊断快照（不含密钥值）。
type SecretCheckResult struct {
	Refs       []SecretRefCheck
	Providers  []SecretProviderCheck
	Encryption SecretEncryptionCheck
}

// SecretRefCheck 是单条密钥引用状态。
type SecretRefCheck struct {
	Path     string
	Provider string
	Name     string
	Version  string
	Local    bool
	Resolved bool
	Pending  bool
	Error    string
}

// SecretProviderCheck 是 provider 配置/连通性状态。
type SecretProviderCheck struct {
	Name       string
	Local      bool
	Configured bool
	Checked    bool
	OK         bool
	Skipped    bool
	SkipReason string
	Error      string
}

// SecretEncryptionCheck 是信封加密就绪状态。
type SecretEncryptionCheck struct {
	Enabled              bool
	ActiveKeyID          string
	KeyIDs               []string
	EncryptState         bool
	EncryptAudit         bool
	EncryptBackups       bool
	AllowLegacyPlaintext bool
	Ready                bool
	Pending              bool
	Error                string
}

// Config 是 doctor 需要的配置快照。
type Config struct {
	Path    string
	Node    string
	State   StateBackend
	Lease   LeaseBackend
	Spool   SpoolBackend
	Outbox  OutboxBackend
	Admin   AdminConfig
	Plugins map[string]map[string]any
	// PluginPackages 是包管理器/外部插件安装健康投影（#427）。
	PluginPackages []PluginPackage
	// Secrets 是调用方投影的额外敏感值（如连接器 secret/凭据头值），报告输出前统一脱敏。
	Secrets []string
	// SecretConfigured 报告配置是否存在密钥引用/provider/加密设置（#429）。
	SecretConfigured bool
	Accounts         []Account
	// Media 是媒体缓存后端快照（#432）。
	Media MediaConfig
	// QoSQuotaMemory 表示启用了入口配额但 state.backend=memory：配额状态为
	// 进程内易失，drain/resume/重启会重置（#630，doctor 明确告警）。
	QoSQuotaMemory bool
	// Warnings 是配置加载阶段记录的弃用/兼容告警（不含配置值）（#653）。
	Warnings []string
	// HAMode 是 ha.mode（standalone/process/node）；用于 node+file outbox 检查（#646）。
	HAMode string
	// AllowUnsafeSharedDirs 对应 ha.allow_unsafe_shared_dirs：允许目录重叠时
	// doctor 记录告警但不再失败（#646）。
	AllowUnsafeSharedDirs bool
	// AllowUnsafeFileOutbox 对应 ha.outbox.allow_unsafe_file：允许 node+file
	// outbox 时 doctor 记录告警但不再失败（#646）。
	AllowUnsafeFileOutbox bool
	// Listeners 是配置中会实际绑定监听的地址投影（#646）。
	Listeners []Listener
	// PluginScope 是 node/cluster 插件作用域状态存储诊断投影（#677，可选）。
	PluginScope *PluginScopeConfig
}

// Listener 是一个监听地址及其配置来源路径（#646）。
type Listener struct {
	Owner   string
	Address string
}

// PluginPackage 是外部插件安装健康条目（#427）。
type PluginPackage struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	Source  string `json:"source,omitempty"`
	Path    string `json:"path,omitempty"`
	Managed bool   `json:"managed"`
	Status  string `json:"status"` // ok | fail | manual
	Message string `json:"message,omitempty"`
}

// StateBackend 是状态存储配置。
type StateBackend struct {
	Backend  string
	Dir      string
	Addr     string
	Username string
	Password string
}

// SpoolBackend 是入口 spool 配置。
type SpoolBackend struct {
	Backend  string
	Addr     string
	Username string
	Password string
}

// OutboxBackend 是效果 outbox 配置。
type OutboxBackend struct {
	Backend  string
	Addr     string
	Username string
	Password string
}

// LeaseBackend 是租约配置。
type LeaseBackend struct {
	Backend   string
	Dir       string
	Addr      string
	Username  string
	Password  string
	Endpoints []string
	Namespace string
}

// AdminConfig 是 admin API 配置。
type AdminConfig struct {
	Listen string
	Token  string
	// Tokens 是命名 token 规则数量（#187）；只用于判断是否配置了鉴权。
	Tokens int
}

// Account 是参与检查的账号视图。
type Account struct {
	Ref identity.AccountRef

	// StateDir 是 file 后端的状态目录。
	StateDir string
	// StatePath 是 sqlite 后端的数据库文件路径。
	StatePath string
	// SpoolDir 是 wal 后端的 spool 目录。
	SpoolDir string
	// OutboxDir 是 file 后端的 outbox 目录。
	OutboxDir string
	// DLQDir 是启用的 handler 死信目录；空表示未启用。
	DLQDir string

	Telegram TelegramCredential
	Discord  DiscordCredential
	QQ       QQCredential
	Satori   SatoriCredential
	Milky    MilkyCredential
}

// TelegramCredential 是 Telegram getMe 探测所需配置。
type TelegramCredential struct {
	Token   string
	BaseURL string
}

// DiscordCredential 是 Discord /users/@me 探测所需配置。
type DiscordCredential struct {
	Token string
}

// QQCredential 是 QQ app access token 探测所需配置。
type QQCredential struct {
	AppID     string
	AppSecret string
	TokenURL  string
}

// SatoriCredential 是 Satori 连通性探测所需配置。
type SatoriCredential struct {
	ServerURL string
	Version   string
	Token     string
}

// MilkyCredential 是 Milky get_login_info 探测所需配置。
type MilkyCredential struct {
	BaseURL     string
	AccessToken string
}

type checkSpec struct {
	name string
	fn   func(context.Context) Check
}

// Run 依次执行所有检查并返回报告。单项检查有独立超时，失败不会中断其余检查。
func Run(ctx context.Context, in Input) Report {
	if ctx == nil {
		ctx = context.Background()
	}
	if in.Timeout <= 0 {
		in.Timeout = DefaultTimeout
	}
	s := newSession(in)
	pluginChecks := s.pluginChecks()
	report := Report{
		GeneratedAt:      s.now().UTC(),
		Node:             s.node,
		Version:          in.Version,
		FrameworkVersion: in.FrameworkVersion,
		Checks:           make([]Check, 0, len(s.checks())+len(pluginChecks)),
	}
	for _, spec := range s.checks() {
		check := s.runCheck(ctx, spec.name, spec.fn)
		s.sanitizeCheck(&check)
		report.Checks = append(report.Checks, check)
	}
	for _, reg := range pluginChecks {
		check := s.runPluginCheck(ctx, reg)
		s.sanitizeCheck(&check)
		report.Checks = append(report.Checks, check)
	}
	report.Node = s.red.redact(report.Node)
	report.Version = s.red.redact(report.Version)
	report.FrameworkVersion = s.red.redact(report.FrameworkVersion)
	report.Summary = summarize(report.Checks)
	return report
}

// summarize 汇总检查状态；未知状态计入 unknown。
func summarize(checks []Check) Summary {
	var s Summary
	for _, c := range checks {
		switch c.Status {
		case StatusPass:
			s.Pass++
		case StatusFail:
			s.Fail++
		case StatusSkip:
			s.Skip++
		default:
			s.Unknown++
		}
	}
	return s
}

type session struct {
	in      Input
	cfg     *Config
	node    string
	now     func() time.Time
	probe   BackendProbe
	client  *http.Client
	discord string
	red     *redactor

	accounts    []Account
	accountsErr error
}

func newSession(in Input) *session {
	node := strings.TrimSpace(in.Node)
	if node == "" && in.Config != nil {
		node = strings.TrimSpace(in.Config.Node)
	}
	if node == "" {
		node, _ = os.Hostname()
	}
	probe := in.Probe
	if probe == nil {
		probe = defaultProbe{}
	}
	client := in.HTTPClient
	if client == nil {
		client = &http.Client{}
	}
	discord := strings.TrimRight(strings.TrimSpace(in.DiscordAPIBase), "/")
	if discord == "" {
		discord = "https://discord.com/api/v10"
	}
	now := in.Now
	if now == nil {
		now = time.Now
	}
	s := &session{
		in:      in,
		cfg:     in.Config,
		node:    node,
		now:     now,
		probe:   probe,
		client:  client,
		discord: discord,
	}
	s.accounts, s.accountsErr = selectAccounts(in.Config, in.Account)
	secrets := collectSecrets(in.Config)
	if in.Extensions != nil {
		secrets = append(secrets, in.Extensions.Secrets()...)
	}
	secrets = append(secrets, scanSecretValues(s.configPath())...)
	s.red = newRedactor(uniqueStrings(secrets))
	return s
}

func (s *session) checks() []checkSpec {
	checks := []checkSpec{
		{"config", s.checkConfig},
		{"data-dir", s.checkDataDir},
		{"state-backend", s.checkState},
		{"lease-backend", s.checkLease},
		{"spool", s.checkSpool},
		{"outbox", s.checkOutbox},
		{"media-backend", s.checkMediaBackend},
		{"admin", s.checkAdmin},
		{"platform-credentials", s.checkCredentials},
		{"plugins", s.checkPlugins},
		{"plugin-installations", s.checkPluginInstallations},
		{"clock-skew", s.checkClockSkew},
	}
	// 未配置任何密钥引用/provider/加密时保持既有检查数量与行为不变（#429）。
	if s.cfg != nil && s.cfg.SecretConfigured {
		checks = slices.Insert(checks, 7, checkSpec{"secrets", s.checkSecrets})
	}
	// #677：仅当调用方检测到插件作用域工件/Redis 后端时追加检查，避免没有
	// node/cluster 状态的既有部署改变检查数量。
	if s.cfg != nil && s.cfg.PluginScope != nil && s.cfg.PluginScope.Enabled {
		checks = append(checks, checkSpec{"plugin-scope-state", s.checkPluginScopeState})
	}
	return checks
}

// runCheck 执行单项检查并强制超时/panic 隔离。
func (s *session) runCheck(ctx context.Context, name string, fn func(context.Context) Check) (out Check) {
	start := time.Now()
	defer func() {
		if r := recover(); r != nil {
			out = Check{
				Name:    name,
				Status:  StatusUnknown,
				Message: fmt.Sprintf("check panicked: %v", r),
				Hint:    "this is a doctor bug; include the report when filing an issue",
			}
		}
		out.Name = name
		out.DurationMS = time.Since(start).Milliseconds()
	}()

	checkCtx, cancel := context.WithTimeout(ctx, s.in.Timeout)
	defer cancel()
	out = fn(checkCtx)
	if out.Status == "" {
		out.Status = StatusUnknown
	}
	if err := checkCtx.Err(); err != nil && out.Status != StatusFail && out.Status != StatusPass && out.Status != StatusSkip {
		out.Status = StatusFail
		out.Message = fmt.Sprintf("timed out after %s", s.in.Timeout)
		if out.Hint == "" {
			out.Hint = "increase --timeout or check network reachability"
		}
	}
	return out
}

func (s *session) sanitizeCheck(c *Check) {
	c.Message = s.red.redact(c.Message)
	c.Hint = s.red.redact(c.Hint)
	if c.Details != nil {
		if v, ok := sanitizeValue(c.Details, s.red).(map[string]any); ok {
			c.Details = v
		}
	}
}

// configPath 优先使用命令行/admin 传入的原始路径，回退到投影配置中的路径。
func (s *session) configPath() string {
	if s.in.ConfigPath != "" {
		return s.in.ConfigPath
	}
	if s.cfg != nil {
		return s.cfg.Path
	}
	return ""
}

func selectAccounts(cfg *Config, filter string) ([]Account, error) {
	if cfg == nil {
		return nil, nil
	}
	filter = strings.TrimSpace(filter)
	if filter == "" {
		return cfg.Accounts, nil
	}
	for _, a := range cfg.Accounts {
		if a.Ref.Key() == filter {
			return []Account{a}, nil
		}
	}
	return nil, fmt.Errorf("account %q not found in config", filter)
}

// accountScope 返回参与检查的账号；第二个返回值非 nil 时应直接返回该结论。
func (s *session) accountScope() ([]Account, *Check) {
	if s.cfg == nil {
		return nil, &Check{
			Status:  StatusUnknown,
			Message: "config is unavailable; cannot resolve account directories",
			Hint:    "fix the config check first",
		}
	}
	if s.accountsErr != nil {
		check := skipCheck("%s", s.accountsErr.Error())
		check.Hint = "use tenant/platform/account exactly as written in the config"
		return nil, &check
	}
	return s.accounts, nil
}

func passCheck(format string, args ...any) Check {
	return Check{Status: StatusPass, Message: fmt.Sprintf(format, args...)}
}

func failCheck(format string, args ...any) Check {
	return Check{Status: StatusFail, Message: fmt.Sprintf(format, args...)}
}

func skipCheck(format string, args ...any) Check {
	return Check{Status: StatusSkip, Message: fmt.Sprintf(format, args...)}
}

func unknownCheck(format string, args ...any) Check {
	return Check{Status: StatusUnknown, Message: fmt.Sprintf(format, args...)}
}

// collectSecrets 收集所有需要从报告文本中抹除的配置值。
func collectSecrets(cfg *Config) []string {
	if cfg == nil {
		return nil
	}
	secrets := []string{
		cfg.State.Password,
		cfg.Lease.Password,
		cfg.Spool.Password,
		cfg.Outbox.Password,
		cfg.Admin.Token,
	}
	secrets = append(secrets, cfg.Secrets...)

	for _, pluginCfg := range cfg.Plugins {
		secrets = append(secrets, plugin.ConfigSecrets(pluginCfg)...)
	}

	secrets = append(secrets,
		cfg.Media.ObjectStore.AccessKey,
		cfg.Media.ObjectStore.SecretKey,
		cfg.Media.ObjectStore.SessionToken,
		cfg.Media.ObjectStore.Endpoint,
	)

	for _, a := range cfg.Accounts {
		secrets = append(secrets,
			a.Telegram.Token,
			a.Discord.Token,
			a.QQ.AppSecret,
			a.Satori.Token,
			a.Milky.AccessToken,
		)
	}
	return uniqueStrings(secrets)
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

var (
	reBearer      = regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/:=\-]+`)
	reURLUserInfo = regexp.MustCompile(`://[^/\s:@]+:[^/\s@]+@`)
	reTelegramBot = regexp.MustCompile(`bot[0-9]+:[A-Za-z0-9_-]{10,}`)
	// reSecretLine 匹配配置中的敏感键，用于配置解析失败时的兜底脱敏。
	reSecretLine = regexp.MustCompile(`(?i)^\s*-?\s*[a-z0-9_]*(token|secret|password|passwd|aes_key|private_key|access_key|api_key|credential)\s*:\s*(.+)$`)
)

// scanSecretValues 从原始配置文件中提取敏感键的值（含环境变量展开后的值）。
// 它不解析 YAML，只作为 ConfigErr 场景下的兜底脱敏；失败时返回 nil。
func scanSecretValues(path string) []string {
	if path == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []string
	for line := range strings.SplitSeq(string(raw), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		match := reSecretLine.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		value := strings.TrimSpace(match[2])
		if idx := strings.Index(value, " #"); idx >= 0 {
			value = strings.TrimSpace(value[:idx])
		}
		value = strings.Trim(value, `"'`)
		if value == "" {
			continue
		}
		out = append(out, value)
		if expanded := os.ExpandEnv(value); expanded != value {
			out = append(out, expanded)
		}
	}
	return out
}

type redactor struct {
	secrets []string
}

func newRedactor(secrets []string) *redactor {
	return &redactor{secrets: secrets}
}

func (r *redactor) redact(s string) string {
	if s == "" {
		return s
	}
	for _, secret := range r.secrets {
		// 过短的值替换会误伤普通文本；真实凭据都远长于该阈值。
		if len(secret) < 4 {
			continue
		}
		s = strings.ReplaceAll(s, secret, Redacted)
	}
	s = reBearer.ReplaceAllString(s, "Bearer "+Redacted)
	s = reURLUserInfo.ReplaceAllString(s, "://"+Redacted+"@")
	s = reTelegramBot.ReplaceAllString(s, "bot"+Redacted)
	return s
}

// sanitizeValue 递归替换字符串中的敏感值；仅处理 JSON 友好的动态类型。
func sanitizeValue(v any, r *redactor) any {
	if v == nil {
		return nil
	}
	return sanitizeReflect(reflect.ValueOf(v), r).Interface()
}

func sanitizeReflect(v reflect.Value, r *redactor) reflect.Value {
	switch v.Kind() {
	case reflect.String:
		return reflect.ValueOf(r.redact(v.String()))
	case reflect.Interface:
		if v.IsNil() {
			return v
		}
		inner := sanitizeReflect(v.Elem(), r)
		out := reflect.New(v.Type()).Elem()
		out.Set(inner)
		return out
	case reflect.Map:
		if v.IsNil() {
			return v
		}
		out := reflect.MakeMapWithSize(v.Type(), v.Len())
		iter := v.MapRange()
		for iter.Next() {
			out.SetMapIndex(sanitizeReflect(iter.Key(), r), sanitizeReflect(iter.Value(), r))
		}
		return out
	case reflect.Slice:
		if v.IsNil() {
			return v
		}
		out := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		for i := 0; i < v.Len(); i++ {
			out.Index(i).Set(sanitizeReflect(v.Index(i), r))
		}
		return out
	case reflect.Struct:
		out := reflect.New(v.Type()).Elem()
		out.Set(v)
		for _, field := range out.Fields() {
			if field.CanSet() {
				field.Set(sanitizeReflect(field, r))
			}
		}
		return out
	default:
		return v
	}
}
