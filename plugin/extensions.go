package plugin

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

// 插件扩展注册的上限与默认值（#426）。
//
// 这些限制在注册/采集阶段强制执行，避免第三方插件把 metrics 基数、doctor 执行
// 时间或 admin 响应体放大到不可控规模。
const (
	// MaxPluginMetricFamilies 是单个插件实例最多可注册的指标族数量。
	MaxPluginMetricFamilies = 64
	// MaxPluginMetricSamples 是单次采集每个指标族每个实例最多输出的样本数。
	MaxPluginMetricSamples = 256
	// MaxPluginMetricLabels 是单个指标族最多可声明的标签数（不含框架隐式标签）。
	MaxPluginMetricLabels = 8
	// MaxPluginMetricLabelValueBytes 是单个标签值渲染前的最大字节数。
	MaxPluginMetricLabelValueBytes = 256
	// MaxPluginHealthReasonBytes 是健康原因的最大字节数（截断后仍需脱敏）。
	MaxPluginHealthReasonBytes = 512
	// MaxPluginDoctorChecks 是单个插件实例最多可注册的 doctor 检查数。
	MaxPluginDoctorChecks = 32
	// DefaultPluginDoctorCheckTimeout 是未指定超时的 doctor 检查默认上限。
	DefaultPluginDoctorCheckTimeout = 5 * time.Second
	// MaxPluginDoctorCheckTimeout 是单个插件 doctor 检查允许的最大超时。
	MaxPluginDoctorCheckTimeout = 10 * time.Second
	// MaxPluginAdminRoutes 是单个插件实例最多可注册的 admin 路由数。
	MaxPluginAdminRoutes = 32
	// DefaultPluginAdminRouteTimeout 是未指定超时的 admin 路由默认上限。
	DefaultPluginAdminRouteTimeout = 10 * time.Second
	// MaxPluginAdminRouteTimeout 是单个插件 admin 路由允许的最大超时。
	MaxPluginAdminRouteTimeout = 30 * time.Second
	// MaxPluginAdminRequestBodyBytes 是插件 admin 路由允许的最大请求体。
	MaxPluginAdminRequestBodyBytes = 1 << 20
	// MaxPluginAdminResponseBytes 是插件 admin 路由允许缓冲的最大响应体。
	MaxPluginAdminResponseBytes = 256 << 10
)

// 插件扩展注册表的哨兵错误。
var (
	// ErrExtensionClosed 表示注册会话已关闭（Setup/Activate/Reload 已结束、超时或已拆除）。
	ErrExtensionClosed = errors.New("plugin: extension registration is closed")
	// ErrExtensionDuplicate 表示同一生命周期尝试内重复注册了同一扩展名。
	ErrExtensionDuplicate = errors.New("plugin: duplicate extension registration")
	// ErrExtensionConflict 表示与其他插件实例的扩展命名/路由冲突。
	ErrExtensionConflict = errors.New("plugin: extension registration conflict")
	// ErrExtensionInvalid 表示扩展声明不合法（空路径、通配符、未知角色/状态等）。
	ErrExtensionInvalid = errors.New("plugin: invalid extension registration")
)

// HealthState 是插件上报的结构化健康状态（#426）。
type HealthState string

const (
	// HealthHealthy 表示插件工作正常。
	HealthHealthy HealthState = "healthy"
	// HealthDegraded 表示插件可工作但能力降级（不自动影响 /readyz）。
	HealthDegraded HealthState = "degraded"
	// HealthUnhealthy 表示插件不可用；仅当显式启用
	// control.Config.PluginHealthAffectsReady 时才影响 /readyz。
	HealthUnhealthy HealthState = "unhealthy"
)

// Valid 报告健康状态是否合法。
func (s HealthState) Valid() bool {
	switch s {
	case HealthHealthy, HealthDegraded, HealthUnhealthy:
		return true
	default:
		return false
	}
}

// HealthReport 是插件健康上报值。
type HealthReport struct {
	State     HealthState `json:"state"`
	Reason    string      `json:"reason,omitempty"`
	UpdatedAt time.Time   `json:"updated_at,omitzero"`
}

// MetricType 是插件指标类型；插件指标仅支持有界计数器与仪表盘。
type MetricType string

const (
	// MetricCounter 是单调递增计数器。
	MetricCounter MetricType = "counter"
	// MetricGauge 是可增可减的仪表值。
	MetricGauge MetricType = "gauge"
)

// Valid 报告指标类型是否受支持。
func (t MetricType) Valid() bool {
	return t == MetricCounter || t == MetricGauge
}

// MetricSample 是插件指标采集回调返回的一个样本。
type MetricSample struct {
	Labels map[string]string
	Value  float64
}

// MetricFamily 是插件注册的一个命名空间内 Prometheus 指标族（#426）。
//
// Name 是相对名（例如 "queue_depth"），最终暴露为
// remilia_v2_plugin_<sanitized-plugin-name>_<Name>，并自动附加
// node/plugin/scope/account 隐式标签。Collect 在每次 /metrics 抓取时调用，
// 必须并发安全、尊重 ctx，并在返回前控制样本数量；框架会再次按
// MaxPluginMetricSamples 截断并对标签值脱敏/限长。
type MetricFamily struct {
	Name    string
	Help    string
	Type    MetricType
	Labels  []string
	Collect func(ctx context.Context) ([]MetricSample, error)
}

// DoctorStatus 是插件 doctor 检查结果的状态。
type DoctorStatus string

const (
	// DoctorPass 表示检查通过。
	DoctorPass DoctorStatus = "pass"
	// DoctorFail 表示检查失败。
	DoctorFail DoctorStatus = "fail"
	// DoctorSkip 表示当前配置/模式下不适用。
	DoctorSkip DoctorStatus = "skip"
	// DoctorUnknown 表示无法得出确定结论。
	DoctorUnknown DoctorStatus = "unknown"
)

// DoctorResult 是插件 doctor 检查返回的结构化结论。
type DoctorResult struct {
	Status  DoctorStatus
	Message string
	Hint    string
	Details map[string]any
}

// DoctorCheck 是插件注册的一个 doctor 检查（#426）。
//
// Name 是相对名，报告中的稳定名称为 plugin.<plugin>.<name>（account scope
// 会包含 tenant/platform/account 段）。Timeout 为 0 使用默认 5s，超过 10s
// 会被钳制到 10s；doctor 运行器仍会再按全局 --timeout 限制。
type DoctorCheck struct {
	Name    string
	Timeout time.Duration
	Check   func(ctx context.Context) DoctorResult
}

// AdminRole 是插件 admin 路由要求的 RBAC 角色。
type AdminRole string

const (
	// AdminRoleViewer 只允许读操作；与 control.RoleViewer 对齐。
	AdminRoleViewer AdminRole = "viewer"
	// AdminRoleOperator 允许运维写操作；与 control.RoleOperator 对齐。
	AdminRoleOperator AdminRole = "operator"
	// AdminRoleOwner 只允许 owner；与 control.RoleOwner 对齐。
	AdminRoleOwner AdminRole = "owner"
)

// Valid 报告角色名是否合法。
func (r AdminRole) Valid() bool {
	switch r {
	case AdminRoleViewer, AdminRoleOperator, AdminRoleOwner:
		return true
	default:
		return false
	}
}

func (r AdminRole) rank() int {
	switch r {
	case AdminRoleViewer:
		return 1
	case AdminRoleOperator:
		return 2
	case AdminRoleOwner:
		return 3
	default:
		return 0
	}
}

// Allows 报告当前角色是否满足 required 角色。
func (r AdminRole) Allows(required AdminRole) bool {
	return r.rank() > 0 && r.rank() >= required.rank()
}

// AdminRoute 是插件注册的一条受 RBAC 保护的 admin 路由（#426）。
//
// Method 必须是显式 HTTP 方法（GET/HEAD/POST/PUT/PATCH/DELETE）；Path 是相
// 对路径（如 "status" 或 "jobs/pending"），最终挂载在
// /api/v1/plugins/<plugin>/...（account scope 额外带 /accounts/<key> 前缀）。
// 通配符、空路径、保留前缀与 nil handler 会在注册时被拒绝。
type AdminRoute struct {
	Method       string
	Path         string
	RequiredRole AdminRole
	Timeout      time.Duration
	Handler      http.HandlerFunc
}

// PluginHealth 是管理读路径暴露的单个插件健康条目。
type PluginHealth struct {
	Plugin     string      `json:"plugin"`
	Scope      Scope       `json:"scope"`
	Account    string      `json:"account,omitempty"`
	State      HealthState `json:"state"`
	Reason     string      `json:"reason,omitempty"`
	UpdatedAt  time.Time   `json:"updated_at,omitzero"`
	Generation Generation  `json:"generation,omitempty"`
	// Secrets 只用于控制面脱敏，不序列化到响应。
	Secrets []string `json:"-"`
}

// PluginMetricFamily 是注册表中当前生效的一个插件指标族及其归属信息。
type PluginMetricFamily struct {
	Plugin  string
	Scope   Scope
	Account string
	// Name 是完整的 Prometheus 指标名（已包含插件命名空间）。
	Name    string
	Help    string
	Type    MetricType
	Labels  []string
	Collect func(ctx context.Context) ([]MetricSample, error)
	// Secrets 只用于采集时脱敏，不进入指标输出。
	Secrets []string
}

// PluginDoctorCheck 是注册表中当前生效的一个插件 doctor 检查。
type PluginDoctorCheck struct {
	Plugin  string
	Scope   Scope
	Account string
	// Name 是稳定的报告检查名（plugin.<plugin>[.<account>].<check>）。
	Name    string
	Timeout time.Duration
	Check   func(ctx context.Context) DoctorResult
	// Secrets 只用于报告脱敏。
	Secrets []string
}

// PluginAdminRoute 是注册表中当前生效的一条插件 admin 路由。
type PluginAdminRoute struct {
	Plugin       string
	Scope        Scope
	Account      string
	Method       string
	Path         string // 完整路径
	RequiredRole AdminRole
	Timeout      time.Duration
	Handler      http.HandlerFunc
	// Secrets 只用于响应/审计脱敏。
	Secrets []string
}

// ExtensionRegistry 保存所有插件 Host 发布的可观测性/健康/doctor/admin 路由注册。
//
// 每个插件生命周期尝试先在私有会话里暂存注册，成功后才原子发布到本表：
// Setup/Activate/Reload 失败、超时或取消都不会留下孤儿指标/检查/路由。
// 零值可用；生产通常用 NewExtensionRegistry 并在多个 Host/control/doctor 间共享。
type ExtensionRegistry struct {
	mu     sync.RWMutex
	owners map[string]*extensionOwner
	seq    atomic.Uint64
}

type extensionOwner struct {
	key           string
	sessionID     uint64
	healthToken   uint64
	plugin        string
	scope         Scope
	account       string
	accountRef    identity.AccountRef
	generation    Generation
	metrics       map[string]MetricFamily
	health        *HealthReport
	checks        map[string]DoctorCheck
	routes        map[string]adminRouteRegistration
	secrets       []string
	healthSecrets []string
}

type adminRouteRegistration struct {
	route    AdminRoute
	fullPath string
}

// NewExtensionRegistry 创建空的插件扩展注册表。
func NewExtensionRegistry() *ExtensionRegistry {
	return &ExtensionRegistry{owners: make(map[string]*extensionOwner)}
}

func (r *ExtensionRegistry) ensureLocked() {
	if r.owners == nil {
		r.owners = make(map[string]*extensionOwner)
	}
}

// nextSessionID 分配进程内唯一的注册会话号。
func (r *ExtensionRegistry) nextSessionID() uint64 {
	return r.seq.Add(1)
}

// publish 校验跨实例冲突并原子替换 owner 的生效注册；调用方必须持有 session.mu。
func (r *ExtensionRegistry) publish(owner *extensionOwner) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureLocked()

	keys := make([]string, 0, len(r.owners))
	for key := range r.owners {
		if key != owner.key {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)

	for _, key := range keys {
		other := r.owners[key]
		if other == nil {
			continue
		}
		if err := checkMetricConflict(owner, other); err != nil {
			return err
		}
		if err := checkCheckConflict(owner, other); err != nil {
			return err
		}
		if err := checkRouteConflict(owner, other); err != nil {
			return err
		}
	}
	r.owners[owner.key] = owner
	return nil
}

func checkMetricConflict(a, b *extensionOwner) error {
	for name, family := range a.metrics {
		full := metricFullName(a.plugin, name)
		for otherName, other := range b.metrics {
			if metricFullName(b.plugin, otherName) != full {
				continue
			}
			if !sameMetricSchema(family, other) || a.plugin != b.plugin {
				return fmt.Errorf("%w: metric %q already registered", ErrExtensionConflict, full)
			}
		}
	}
	return nil
}

func sameMetricSchema(a, b MetricFamily) bool {
	if a.Type != b.Type || a.Help != b.Help || len(a.Labels) != len(b.Labels) {
		return false
	}
	for i := range a.Labels {
		if a.Labels[i] != b.Labels[i] {
			return false
		}
	}
	return true
}

func checkCheckConflict(a, b *extensionOwner) error {
	for name := range a.checks {
		full := doctorCheckFullName(a.plugin, a.scope, a.accountRef, name)
		for otherName := range b.checks {
			if doctorCheckFullName(b.plugin, b.scope, b.accountRef, otherName) == full {
				return fmt.Errorf("%w: doctor check %q already registered", ErrExtensionConflict, full)
			}
		}
	}
	return nil
}

func checkRouteConflict(a, b *extensionOwner) error {
	for key, reg := range a.routes {
		if _, exists := b.routes[key]; exists {
			return fmt.Errorf("%w: admin route %s %s already registered", ErrExtensionConflict, reg.route.Method, reg.fullPath)
		}
	}
	return nil
}

func cloneMetricFamily(f MetricFamily) MetricFamily {
	out := f
	out.Labels = append([]string(nil), f.Labels...)
	return out
}

func cloneOwner(o *extensionOwner) *extensionOwner {
	if o == nil {
		return &extensionOwner{
			metrics: make(map[string]MetricFamily),
			checks:  make(map[string]DoctorCheck),
			routes:  make(map[string]adminRouteRegistration),
		}
	}
	out := &extensionOwner{
		key:           o.key,
		sessionID:     o.sessionID,
		healthToken:   o.healthToken,
		plugin:        o.plugin,
		scope:         o.scope,
		account:       o.account,
		accountRef:    o.accountRef,
		generation:    o.generation,
		metrics:       make(map[string]MetricFamily, len(o.metrics)),
		checks:        make(map[string]DoctorCheck, len(o.checks)),
		routes:        make(map[string]adminRouteRegistration, len(o.routes)),
		secrets:       append([]string(nil), o.secrets...),
		healthSecrets: append([]string(nil), o.healthSecrets...),
	}
	for name, family := range o.metrics {
		out.metrics[name] = cloneMetricFamily(family)
	}
	maps.Copy(out.checks, o.checks)
	maps.Copy(out.routes, o.routes)
	if o.health != nil {
		health := *o.health
		out.health = &health
	}
	return out
}

func (r *ExtensionRegistry) ownerSnapshot(key string) *extensionOwner {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return cloneOwner(r.owners[key])
}

func (r *ExtensionRegistry) updateHealth(key string, token uint64, report HealthReport) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	owner := r.owners[key]
	if owner == nil || owner.healthToken != token {
		return ErrExtensionClosed
	}
	copyReport := sanitizeHealthReport(report, mergeSecrets(owner.secrets, owner.healthSecrets))
	owner.health = &copyReport
	// 新健康负载替换了继承的旧报告，旧的保留 secret 随旧负载一起轮换掉。
	owner.healthSecrets = nil
	return nil
}

func (r *ExtensionRegistry) removeOwner(key string, sessionID uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if owner := r.owners[key]; owner != nil && (sessionID == 0 || owner.sessionID == sessionID) {
		delete(r.owners, key)
	}
}

// Secrets 返回当前所有插件实例从配置中提取出的敏感值（排序、去重），
// 供控制面/doctor 对插件输出做统一脱敏。
func (r *ExtensionRegistry) Secrets() []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	set := make(map[string]struct{})
	for _, owner := range r.owners {
		for _, secret := range mergeSecrets(owner.secrets, owner.healthSecrets) {
			if secret != "" {
				set[secret] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(set))
	for secret := range set {
		out = append(out, secret)
	}
	sort.Strings(out)
	return out
}

// PluginMetrics 返回当前生效的全部插件指标族（按指标名与实例稳定排序）。
func (r *ExtensionRegistry) PluginMetrics() []PluginMetricFamily {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	type entry struct {
		key   string
		value PluginMetricFamily
	}
	var entries []entry
	for key, owner := range r.owners {
		for name, family := range owner.metrics {
			entries = append(entries, entry{key: key, value: PluginMetricFamily{
				Plugin:  owner.plugin,
				Scope:   owner.scope,
				Account: owner.account,
				Name:    metricFullName(owner.plugin, name),
				Help:    family.Help,
				Type:    family.Type,
				Labels:  append([]string(nil), family.Labels...),
				Collect: family.Collect,
				Secrets: append([]string(nil), owner.secrets...),
			}})
		}
	}
	r.mu.RUnlock()
	sort.Slice(entries, func(i, j int) bool {
		a, b := entries[i].value, entries[j].value
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		if a.Scope != b.Scope {
			return a.Scope < b.Scope
		}
		if a.Account != b.Account {
			return a.Account < b.Account
		}
		return entries[i].key < entries[j].key
	})
	out := make([]PluginMetricFamily, len(entries))
	for i, e := range entries {
		out[i] = e.value
	}
	return out
}

// Health 返回当前所有显式上报过健康的插件条目（稳定排序）。
// HealthWithSecrets 在同一把锁下快照当前健康状态与全部扩展密钥，避免并发重载时
// 健康原因使用旧配置密钥而脱敏集合已切换到新配置导致泄漏。
func (r *ExtensionRegistry) HealthWithSecrets() ([]PluginHealth, []string) {
	if r == nil {
		return nil, nil
	}
	r.mu.RLock()
	type entry struct {
		key   string
		value PluginHealth
	}
	var entries []entry
	secretSet := make(map[string]struct{})
	for key, owner := range r.owners {
		applicable := mergeSecrets(owner.secrets, owner.healthSecrets)
		for _, secret := range applicable {
			if secret != "" {
				secretSet[secret] = struct{}{}
			}
		}
		if owner.health == nil {
			continue
		}
		entries = append(entries, entry{key: key, value: PluginHealth{
			Plugin:     owner.plugin,
			Scope:      owner.scope,
			Account:    owner.account,
			State:      owner.health.State,
			Reason:     owner.health.Reason,
			UpdatedAt:  owner.health.UpdatedAt,
			Generation: owner.generation,
			Secrets:    applicable,
		}})
	}
	r.mu.RUnlock()
	sort.Slice(entries, func(i, j int) bool {
		a, b := entries[i].value, entries[j].value
		if a.Plugin != b.Plugin {
			return a.Plugin < b.Plugin
		}
		if a.Scope != b.Scope {
			return a.Scope < b.Scope
		}
		if a.Account != b.Account {
			return a.Account < b.Account
		}
		return entries[i].key < entries[j].key
	})
	out := make([]PluginHealth, len(entries))
	for i, e := range entries {
		out[i] = e.value
	}
	secrets := make([]string, 0, len(secretSet))
	for secret := range secretSet {
		secrets = append(secrets, secret)
	}
	sort.Strings(secrets)
	return out, secrets
}

func (r *ExtensionRegistry) Health() []PluginHealth {
	entries, _ := r.HealthWithSecrets()
	return entries
}

// DoctorChecks 返回当前生效的全部插件 doctor 检查（按稳定检查名排序）。
func (r *ExtensionRegistry) DoctorChecks() []PluginDoctorCheck {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	type entry struct {
		key   string
		value PluginDoctorCheck
	}
	var entries []entry
	for key, owner := range r.owners {
		for name, check := range owner.checks {
			entries = append(entries, entry{key: key, value: PluginDoctorCheck{
				Plugin:  owner.plugin,
				Scope:   owner.scope,
				Account: owner.account,
				Name:    doctorCheckFullName(owner.plugin, owner.scope, owner.accountRef, name),
				Timeout: check.Timeout,
				Check:   check.Check,
				Secrets: append([]string(nil), owner.secrets...),
			}})
		}
	}
	r.mu.RUnlock()
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].value.Name != entries[j].value.Name {
			return entries[i].value.Name < entries[j].value.Name
		}
		return entries[i].key < entries[j].key
	})
	out := make([]PluginDoctorCheck, len(entries))
	for i, e := range entries {
		out[i] = e.value
	}
	return out
}

// AdminRoutes 返回当前生效的全部插件 admin 路由（按路径、方法稳定排序）。
func (r *ExtensionRegistry) AdminRoutes() []PluginAdminRoute {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	type entry struct {
		key   string
		value PluginAdminRoute
	}
	var entries []entry
	for key, owner := range r.owners {
		for _, reg := range owner.routes {
			entries = append(entries, entry{key: key, value: PluginAdminRoute{
				Plugin:       owner.plugin,
				Scope:        owner.scope,
				Account:      owner.account,
				Method:       reg.route.Method,
				Path:         reg.fullPath,
				RequiredRole: reg.route.RequiredRole,
				Timeout:      reg.route.Timeout,
				Handler:      reg.route.Handler,
				Secrets:      append([]string(nil), owner.secrets...),
			}})
		}
	}
	r.mu.RUnlock()
	sort.Slice(entries, func(i, j int) bool {
		a, b := entries[i].value, entries[j].value
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		if a.Method != b.Method {
			return a.Method < b.Method
		}
		return entries[i].key < entries[j].key
	})
	out := make([]PluginAdminRoute, len(entries))
	for i, e := range entries {
		out[i] = e.value
	}
	return out
}

// LookupAdminRoute 按请求方法与完整路径查找生效的插件 admin 路由。
func (r *ExtensionRegistry) LookupAdminRoute(method, path string) (PluginAdminRoute, bool) {
	if r == nil {
		return PluginAdminRoute{}, false
	}
	method = strings.ToUpper(strings.TrimSpace(method))
	key := routeMapKey(method, path)
	r.mu.RLock()
	defer r.mu.RUnlock()
	keys := make([]string, 0, len(r.owners))
	for ownerKey := range r.owners {
		keys = append(keys, ownerKey)
	}
	sort.Strings(keys)
	for _, ownerKey := range keys {
		owner := r.owners[ownerKey]
		if owner == nil {
			continue
		}
		reg, ok := owner.routes[key]
		if !ok {
			continue
		}
		return PluginAdminRoute{
			Plugin:       owner.plugin,
			Scope:        owner.scope,
			Account:      owner.account,
			Method:       reg.route.Method,
			Path:         reg.fullPath,
			RequiredRole: reg.route.RequiredRole,
			Timeout:      reg.route.Timeout,
			Handler:      reg.route.Handler,
			Secrets:      append([]string(nil), owner.secrets...),
		}, true
	}
	return PluginAdminRoute{}, false
}

// ---- 插件 Context 上的注册器 ----

// MetricsRegistrar 是绑定到当前插件生命周期尝试的指标注册器。nil 安全。
type MetricsRegistrar struct {
	session *extensionSession
}

// Add 注册一个命名空间内的指标族。同一生命周期尝试内重复名称返回
// ErrExtensionDuplicate；继承自上一生命周期的同名指标可被替换。
func (r *MetricsRegistrar) Add(family MetricFamily) error {
	if r == nil || r.session == nil {
		return nil
	}
	return r.session.addMetric(family)
}

// HealthRegistrar 是当前插件实例的健康上报器。nil 安全。
type HealthRegistrar struct {
	session *extensionSession
}

// Set 上报插件健康状态与原因。degraded/unhealthy 必须携带非空原因；
// 过长的原因会被截断到 MaxPluginHealthReasonBytes。
func (r *HealthRegistrar) Set(state HealthState, reason string) error {
	if r == nil || r.session == nil {
		return nil
	}
	return r.session.setHealth(state, reason)
}

// DoctorRegistrar 是当前插件实例的 doctor 检查注册器。nil 安全。
type DoctorRegistrar struct {
	session *extensionSession
}

// Add 注册一个 doctor 检查；超时会被归一化并钳制到 MaxPluginDoctorCheckTimeout。
func (r *DoctorRegistrar) Add(check DoctorCheck) error {
	if r == nil || r.session == nil {
		return nil
	}
	return r.session.addDoctorCheck(check)
}

// AdminRouteRegistrar 是当前插件实例的 admin 路由注册器。nil 安全。
type AdminRouteRegistrar struct {
	session *extensionSession
}

// Add 注册一条受 RBAC 保护的 admin 路由；非法路径/方法/角色/handler 返回错误。
func (r *AdminRouteRegistrar) Add(route AdminRoute) error {
	if r == nil || r.session == nil {
		return nil
	}
	return r.session.addAdminRoute(route)
}

// ---- 生命周期会话 ----

type extensionSession struct {
	registry *ExtensionRegistry
	host     *Host

	id          uint64
	healthToken uint64
	ownerKey    string
	plugin      string
	scope       Scope
	account     string
	accountRef  identity.AccountRef
	generation  Generation
	secrets     []string
	// inherit 标记本会话是否继承上一个生命周期的扩展注册（Activate / 原位 Reload）。
	inherit bool
	// healthSecrets 保留被继承健康报告仍可能需要脱敏的旧配置 secret；新健康
	// 报告替换该负载时清空，避免旧 secret 永久滞留。
	healthSecrets []string

	mu           sync.Mutex
	closed       bool
	committed    bool
	successor    *extensionSession
	metrics      map[string]MetricFamily
	addedMetrics map[string]bool
	health       *HealthReport
	healthStaged bool
	checks       map[string]DoctorCheck
	addedChecks  map[string]bool
	routes       map[string]adminRouteRegistration
	addedRoutes  map[string]bool
	// aiTools/aiAddedTools 暂存当前生命周期会话的 AI 工具（#435）。
	aiTools      map[string]coreai.ToolRegistration
	aiAddedTools map[string]bool
	// aiStaged 记录本会话在提交前对继承工具集合的显式变更；提交时叠加到
	// Hub 当前快照上，避免并发旧会话变更被暂存快照覆盖（#913）。
	aiStaged map[string]aiToolStage
}

type aiToolStage struct {
	remove bool
	reg    coreai.ToolRegistration
}

func extensionOwnerKey(hostID uint64, name string) string {
	return fmt.Sprintf("%d/%s", hostID, name)
}

func (h *Host) newExtensionSession(name string, inherit bool) *extensionSession {
	if h == nil || h.extensions == nil {
		return nil
	}
	h.mu.Lock()
	generation := h.generation
	config := h.configs[name]
	if config == nil {
		config = h.cfg.Config[name]
	}
	desc := h.descs[name]
	accountRef := identity.AccountRef{}
	account := ""
	if h.cfg.Scope == ScopeAccount && h.cfg.Account != nil {
		accountRef = *h.cfg.Account
		account = accountRef.Key()
	}
	h.mu.Unlock()
	var schema []ConfigField
	if h.cfg.Registry != nil {
		schema, _ = h.cfg.Registry.ConfigSchema(name)
	}
	if len(schema) == 0 && desc != nil {
		schema = desc.ConfigSchema
	}

	key := extensionOwnerKey(h.hostID, name)
	healthToken := h.extensions.nextSessionID()
	if inherit {
		if prev := h.extSessions[name]; prev != nil {
			healthToken = prev.healthToken
		}
	}
	s := &extensionSession{
		registry:     h.extensions,
		host:         h,
		id:           h.extensions.nextSessionID(),
		healthToken:  healthToken,
		ownerKey:     key,
		plugin:       name,
		scope:        h.cfg.Scope,
		account:      account,
		accountRef:   accountRef,
		generation:   generation,
		secrets:      configSecrets(config, schema),
		inherit:      inherit,
		metrics:      make(map[string]MetricFamily),
		addedMetrics: make(map[string]bool),
		checks:       make(map[string]DoctorCheck),
		addedChecks:  make(map[string]bool),
		routes:       make(map[string]adminRouteRegistration),
		addedRoutes:  make(map[string]bool),
		aiTools:      make(map[string]coreai.ToolRegistration),
		aiAddedTools: make(map[string]bool),
		aiStaged:     make(map[string]aiToolStage),
	}
	if inherit {
		if prev := h.extensions.ownerSnapshot(key); prev != nil {
			if prev.healthToken != 0 {
				s.healthToken = prev.healthToken
			}
			for n, f := range prev.metrics {
				s.metrics[n] = cloneMetricFamily(f)
			}
			maps.Copy(s.checks, prev.checks)
			maps.Copy(s.routes, prev.routes)
			if prev.health != nil {
				copyHealth := sanitizeHealthReport(*prev.health, mergeSecrets(prev.secrets, prev.healthSecrets, s.secrets))
				s.health = &copyHealth
				s.healthSecrets = subtractSecrets(mergeSecrets(prev.secrets, prev.healthSecrets), s.secrets)
			}
		}
		if h.aiTools != nil {
			for _, reg := range h.aiTools.OwnerTools(key) {
				s.aiTools[reg.Tool.Name] = reg
			}
		}
	}
	return s
}

// freshHealthToken 让一次重载的新实例获得新的健康上报代次；旧句柄随旧会话关闭失效。
func (s *extensionSession) freshHealthToken() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if !s.closed {
		s.healthToken = s.registry.nextSessionID()
	}
	s.mu.Unlock()
}

func (s *extensionSession) addMetric(family MetricFamily) error {
	normalized, err := validateMetricFamily(family)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrExtensionClosed
	}
	name := normalized.Name
	if _, exists := s.metrics[name]; exists {
		if s.addedMetrics[name] {
			return fmt.Errorf("%w: metric %q", ErrExtensionDuplicate, metricFullName(s.plugin, name))
		}
	} else if len(s.metrics) >= MaxPluginMetricFamilies {
		return fmt.Errorf("%w: plugin %q exceeds %d metric families", ErrExtensionInvalid, s.plugin, MaxPluginMetricFamilies)
	}
	s.metrics[name] = normalized
	s.addedMetrics[name] = true
	return nil
}

func (s *extensionSession) addDoctorCheck(check DoctorCheck) error {
	normalized, err := validateDoctorCheck(check)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrExtensionClosed
	}
	name := normalized.Name
	if _, exists := s.checks[name]; exists {
		if s.addedChecks[name] {
			return fmt.Errorf("%w: doctor check %q", ErrExtensionDuplicate, name)
		}
	} else if len(s.checks) >= MaxPluginDoctorChecks {
		return fmt.Errorf("%w: plugin %q exceeds %d doctor checks", ErrExtensionInvalid, s.plugin, MaxPluginDoctorChecks)
	}
	s.checks[name] = normalized
	s.addedChecks[name] = true
	return nil
}

func (s *extensionSession) addAdminRoute(route AdminRoute) error {
	normalized, fullPath, key, err := validateAdminRoute(route, s.plugin, s.scope, s.accountRef)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrExtensionClosed
	}
	if _, exists := s.routes[key]; exists {
		if s.addedRoutes[key] {
			return fmt.Errorf("%w: admin route %s %s", ErrExtensionDuplicate, normalized.Method, fullPath)
		}
	} else if len(s.routes) >= MaxPluginAdminRoutes {
		return fmt.Errorf("%w: plugin %q exceeds %d admin routes", ErrExtensionInvalid, s.plugin, MaxPluginAdminRoutes)
	}
	s.routes[key] = adminRouteRegistration{route: normalized, fullPath: fullPath}
	s.addedRoutes[key] = true
	return nil
}

func (s *extensionSession) setHealth(state HealthState, reason string) error {
	return s.withSessionTarget(func(target *extensionSession) error {
		if !state.Valid() {
			return fmt.Errorf("%w: unknown health state %q", ErrExtensionInvalid, state)
		}
		if strings.TrimSpace(reason) == "" && state != HealthHealthy {
			return fmt.Errorf("%w: health state %q requires a reason", ErrExtensionInvalid, state)
		}
		now := time.Now().UTC()
		if target.host != nil {
			now = target.host.primitives.Now().UTC()
		}
		// 入库即脱敏：当前配置 secret 与继承旧报告保留的旧 secret 都适用。
		report := HealthReport{
			State:     state,
			Reason:    truncateText(redactHealthReason(reason, mergeSecrets(target.secrets, target.healthSecrets)), MaxPluginHealthReasonBytes),
			UpdatedAt: now,
		}
		target.health = &report
		target.healthStaged = true
		target.healthSecrets = nil
		if !target.committed {
			return nil
		}
		if err := target.registry.updateHealth(target.ownerKey, target.healthToken, report); err != nil {
			return fmt.Errorf("%w: health reporter superseded", ErrExtensionClosed)
		}
		return nil
	})
}

func (s *extensionSession) commit() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrExtensionClosed
	}
	// 继承会话在提交前重新读取当前注册/健康快照，避免会话创建时的暂存快照
	// 覆盖并发旧会话更新（#913）。
	if s.inherit && !s.healthStaged {
		if latest := s.registry.ownerSnapshot(s.ownerKey); latest != nil {
			if latest.health != nil {
				health := sanitizeHealthReport(*latest.health, mergeSecrets(latest.secrets, latest.healthSecrets, s.secrets))
				s.health = &health
				s.healthSecrets = subtractSecrets(mergeSecrets(latest.secrets, latest.healthSecrets, s.healthSecrets), s.secrets)
			} else {
				s.health = nil
				s.healthSecrets = nil
			}
		}
	}
	if s.health == nil {
		s.healthSecrets = nil
	}
	owner := &extensionOwner{
		key:           s.ownerKey,
		sessionID:     s.id,
		healthToken:   s.healthToken,
		plugin:        s.plugin,
		scope:         s.scope,
		account:       s.account,
		accountRef:    s.accountRef,
		generation:    s.generation,
		metrics:       make(map[string]MetricFamily, len(s.metrics)),
		checks:        make(map[string]DoctorCheck, len(s.checks)),
		routes:        make(map[string]adminRouteRegistration, len(s.routes)),
		secrets:       append([]string(nil), s.secrets...),
		healthSecrets: append([]string(nil), s.healthSecrets...),
	}
	for name, family := range s.metrics {
		owner.metrics[name] = cloneMetricFamily(family)
	}
	maps.Copy(owner.checks, s.checks)
	maps.Copy(owner.routes, s.routes)
	if s.health != nil {
		health := *s.health
		health.Reason = truncateText(redactHealthReason(health.Reason, mergeSecrets(s.secrets, s.healthSecrets)), MaxPluginHealthReasonBytes)
		owner.health = &health
	}
	var prevTools []coreai.ToolRegistration
	hasHub := s.host != nil && s.host.aiTools != nil
	var oldAITools map[string]coreai.ToolRegistration
	if hasHub {
		prevTools = s.host.aiTools.OwnerTools(s.ownerKey)
		if s.inherit {
			merged := make(map[string]coreai.ToolRegistration, len(prevTools)+len(s.aiStaged))
			for _, reg := range prevTools {
				merged[reg.Tool.Name] = reg
			}
			for name, stage := range s.aiStaged {
				if stage.remove {
					delete(merged, name)
				} else {
					merged[name] = stage.reg
				}
			}
			if len(merged) > coreai.MaxToolsPerOwner {
				return fmt.Errorf("%w: plugin %q exceeds %d AI tools", ErrExtensionInvalid, s.plugin, coreai.MaxToolsPerOwner)
			}
			oldAITools = s.aiTools
			s.aiTools = merged
			if err := s.publishAIToolsSnapshotLocked(aiToolSnapshotFromMap(merged)); err != nil {
				s.aiTools = oldAITools
				return err
			}
		} else if err := s.publishAIToolsLocked(); err != nil {
			return err
		}
	}
	if err := s.registry.publish(owner); err != nil {
		if hasHub {
			// 扩展发布失败回滚刚发布的插件工具，保留旧会话工具集合。
			if len(prevTools) == 0 {
				s.host.aiTools.RemoveOwner(s.ownerKey)
			} else {
				_ = s.host.aiTools.ReplaceOwner(s.ownerKey, prevTools)
			}
			if oldAITools != nil {
				s.aiTools = oldAITools
			}
		}
		return err
	}
	s.committed = true
	return nil
}

func (s *extensionSession) close(remove bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	wasCommitted := s.committed
	id := s.id
	key := s.ownerKey
	s.closed = true
	s.committed = false
	s.mu.Unlock()
	if remove && wasCommitted {
		s.registry.removeOwner(key, id)
		if s.host != nil && s.host.aiTools != nil {
			s.host.aiTools.RemoveOwner(key)
		}
	}
}

// ---- 校验与命名 ----

func validateMetricFamily(family MetricFamily) (MetricFamily, error) {
	if !validMetricName(family.Name) {
		return MetricFamily{}, fmt.Errorf("%w: invalid metric name %q", ErrExtensionInvalid, family.Name)
	}
	if len(family.Name) > 64 {
		return MetricFamily{}, fmt.Errorf("%w: metric name %q exceeds 64 bytes", ErrExtensionInvalid, family.Name)
	}
	if strings.TrimSpace(family.Help) == "" || len(family.Help) > 512 || hasControlChars(family.Help) {
		return MetricFamily{}, fmt.Errorf("%w: metric %q requires bounded non-empty help (max 512 bytes, no control chars)", ErrExtensionInvalid, family.Name)
	}
	if !family.Type.Valid() {
		return MetricFamily{}, fmt.Errorf("%w: metric %q has unsupported type %q (want counter|gauge)", ErrExtensionInvalid, family.Name, family.Type)
	}
	if family.Collect == nil {
		return MetricFamily{}, fmt.Errorf("%w: metric %q requires a Collect function", ErrExtensionInvalid, family.Name)
	}
	if len(family.Labels) > MaxPluginMetricLabels {
		return MetricFamily{}, fmt.Errorf("%w: metric %q has %d labels (max %d)", ErrExtensionInvalid, family.Name, len(family.Labels), MaxPluginMetricLabels)
	}
	labels := append([]string(nil), family.Labels...)
	seen := make(map[string]bool, len(labels))
	for _, label := range labels {
		if !validMetricLabel(label) {
			return MetricFamily{}, fmt.Errorf("%w: metric %q has invalid or reserved label %q", ErrExtensionInvalid, family.Name, label)
		}
		if seen[label] {
			return MetricFamily{}, fmt.Errorf("%w: metric %q has duplicate label %q", ErrExtensionInvalid, family.Name, label)
		}
		seen[label] = true
	}
	sort.Strings(labels)
	out := family
	out.Labels = labels
	out.Help = strings.TrimSpace(family.Help)
	return out, nil
}

func validateDoctorCheck(check DoctorCheck) (DoctorCheck, error) {
	if !validCheckName(check.Name) {
		return DoctorCheck{}, fmt.Errorf("%w: invalid doctor check name %q", ErrExtensionInvalid, check.Name)
	}
	if check.Check == nil {
		return DoctorCheck{}, fmt.Errorf("%w: doctor check %q requires a Check function", ErrExtensionInvalid, check.Name)
	}
	if check.Timeout < 0 {
		return DoctorCheck{}, fmt.Errorf("%w: doctor check %q has negative timeout", ErrExtensionInvalid, check.Name)
	}
	timeout := check.Timeout
	if timeout == 0 {
		timeout = DefaultPluginDoctorCheckTimeout
	}
	if timeout > MaxPluginDoctorCheckTimeout {
		timeout = MaxPluginDoctorCheckTimeout
	}
	out := check
	out.Timeout = timeout
	return out, nil
}

func validateAdminRoute(route AdminRoute, pluginName string, scope Scope, account identity.AccountRef) (AdminRoute, string, string, error) {
	if !validPathSegment(pluginName) {
		return AdminRoute{}, "", "", fmt.Errorf("%w: plugin name %q is not safe for admin route namespace", ErrExtensionInvalid, pluginName)
	}
	method := strings.ToUpper(strings.TrimSpace(route.Method))
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return AdminRoute{}, "", "", fmt.Errorf("%w: unsupported admin route method %q", ErrExtensionInvalid, route.Method)
	}
	if route.Handler == nil {
		return AdminRoute{}, "", "", fmt.Errorf("%w: admin route %s %q requires a handler", ErrExtensionInvalid, method, route.Path)
	}
	if !route.RequiredRole.Valid() {
		return AdminRoute{}, "", "", fmt.Errorf("%w: admin route %s %q requires an explicit valid role (viewer|operator|owner)", ErrExtensionInvalid, method, route.Path)
	}
	if route.Timeout < 0 {
		return AdminRoute{}, "", "", fmt.Errorf("%w: admin route %s %q has negative timeout", ErrExtensionInvalid, method, route.Path)
	}
	if !validRoutePath(route.Path) {
		return AdminRoute{}, "", "", fmt.Errorf("%w: invalid admin route path %q (relative, no empty segments, wildcards, traversal or reserved prefix)", ErrExtensionInvalid, route.Path)
	}
	prefix := "/api/v1/plugins/" + pluginName
	if scope == ScopeAccount {
		for _, part := range []string{account.Tenant, account.Platform, account.Account} {
			if !validPathSegment(part) {
				return AdminRoute{}, "", "", fmt.Errorf("%w: account scope route requires a path-safe account key", ErrExtensionInvalid)
			}
		}
		prefix += "/accounts/" + account.Tenant + "/" + account.Platform + "/" + account.Account
	}
	fullPath := prefix + "/" + route.Path
	if len(fullPath) > 512 {
		return AdminRoute{}, "", "", fmt.Errorf("%w: admin route path is too long", ErrExtensionInvalid)
	}
	timeout := route.Timeout
	if timeout == 0 {
		timeout = DefaultPluginAdminRouteTimeout
	}
	if timeout > MaxPluginAdminRouteTimeout {
		timeout = MaxPluginAdminRouteTimeout
	}
	normalized := route
	normalized.Method = method
	normalized.Timeout = timeout
	normalized.RequiredRole = AdminRole(strings.ToLower(string(route.RequiredRole)))
	return normalized, fullPath, routeMapKey(method, fullPath), nil
}

func routeMapKey(method, fullPath string) string {
	return strings.ToUpper(method) + "\x00" + fullPath
}

func metricFullName(pluginName, metricName string) string {
	if metricName == "" {
		return ""
	}
	return "remilia_v2_plugin_" + sanitizeMetricSegment(pluginName) + "_" + metricName
}

func sanitizeMetricSegment(raw string) string {
	var b strings.Builder
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch {
		case c >= 'A' && c <= 'Z':
			b.WriteByte(c + ('a' - 'A'))
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			b.WriteByte(c)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "unnamed"
	}
	if out[0] >= '0' && out[0] <= '9' {
		return "p_" + out
	}
	return out
}

func doctorCheckFullName(pluginName string, scope Scope, account identity.AccountRef, checkName string) string {
	if scope == ScopeAccount && account.Key() != "" {
		return "plugin." + pluginName + "." + account.Tenant + "/" + account.Platform + "/" + account.Account + "." + checkName
	}
	return "plugin." + pluginName + "." + checkName
}

func validMetricName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c >= 'a' && c <= 'z' {
			continue
		}
		if i > 0 && ((c >= '0' && c <= '9') || c == '_') {
			continue
		}
		return false
	}
	return true
}

func validMetricLabel(label string) bool {
	if label == "" || len(label) > 64 || !validMetricName(label) {
		return false
	}
	switch label {
	case "node", "plugin", "scope", "account":
		return false
	}
	return !isSensitiveKey(label)
}

func validCheckName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	if name[0] < 'a' || name[0] > 'z' {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

func validPathSegment(seg string) bool {
	if seg == "" || len(seg) > 64 {
		return false
	}
	if seg == "." || seg == ".." {
		return false
	}
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.' {
			continue
		}
		return false
	}
	return true
}

func validRoutePath(path string) bool {
	if path == "" || len(path) > 256 || strings.HasPrefix(path, "/") || strings.HasSuffix(path, "/") {
		return false
	}
	if strings.Contains(path, "//") || strings.ContainsAny(path, "*?{}%#\\ \t\r\n\x00") {
		return false
	}
	parts := strings.Split(path, "/")
	if len(parts) == 0 || len(parts) > 16 {
		return false
	}
	switch parts[0] {
	case "reload", "enable", "disable", "accounts":
		return false
	}
	for _, part := range parts {
		if !validPathSegment(part) {
			return false
		}
	}
	return true
}

func hasControlChars(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// isSensitiveKey 判断配置/标签键名是否可能承载凭据。
func isSensitiveKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	if lower == "" {
		return false
	}
	for _, marker := range []string{
		"secret", "token", "password", "passwd", "credential", "cookie",
		"authorization", "api_key", "apikey", "api-key", "private_key",
		"aes_key", "encrypt_key", "access_key",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return lower == "key" || strings.HasSuffix(lower, "_key") || strings.HasSuffix(lower, "-key")
}

// ConfigSecrets 从插件配置 map 中提取可能为凭据的字符串值（用于输出脱敏）。
// 返回排序去重后的结果；短于 4 字节的值不会被当作 secret，避免误伤普通文本。
//
// 该函数只做键名启发式判断（secret/token/password/...）。已知 ConfigSchema 的
// 调用方应使用 ConfigSecretsWithSchema / ConfigSchemaSecrets，以覆盖任意键名下
// 声明为 ConfigTypeSecret 或 Secret:true 的字段值（#606）。
func ConfigSecrets(root map[string]any) []string {
	if len(root) == 0 {
		return nil
	}
	found := make(map[string]struct{})
	collectHeuristicConfigSecrets(root, found)
	return sortedSecretStrings(found)
}

// ConfigSchemaSecrets 收集 ConfigSchema 中声明为 secret（ConfigTypeSecret 或
// Secret:true）的字段值；任意键名、空值/非字符串值都安全处理。返回排序去重结果。
func ConfigSchemaSecrets(root map[string]any, schema []ConfigField) []string {
	if len(root) == 0 || len(schema) == 0 {
		return nil
	}
	found := make(map[string]struct{})
	collectSchemaSecretValues(root, schema, found)
	return sortedSecretStrings(found)
}

// ConfigSecretsWithSchema 合并 ConfigSchema 声明的 secret 字段值与键名启发式结果。
// Schema 声明的 secret 值不经过“短于 4 字节忽略”的启发式过滤（仅跳过空值），
// 确保任意非空声明秘密都会被控制面/扩展输出脱敏。
func ConfigSecretsWithSchema(root map[string]any, schema []ConfigField) []string {
	if len(root) == 0 {
		return nil
	}
	found := make(map[string]struct{})
	collectSchemaSecretValues(root, schema, found)
	collectHeuristicConfigSecrets(root, found)
	return sortedSecretStrings(found)
}

func sortedSecretStrings(found map[string]struct{}) []string {
	if len(found) == 0 {
		return nil
	}
	out := make([]string, 0, len(found))
	for secret := range found {
		out = append(out, secret)
	}
	sort.Strings(out)
	return out
}

// mergeSecrets 合并多组 secret 值并去重排序，保证健康脱敏与快照稳定。
func mergeSecrets(groups ...[]string) []string {
	set := make(map[string]struct{})
	for _, group := range groups {
		for _, secret := range group {
			if secret != "" {
				set[secret] = struct{}{}
			}
		}
	}
	return sortedSecretStrings(set)
}

// subtractSecrets 返回 values 中不在 remove 里的 secret（保持排序去重）。
func subtractSecrets(values, remove []string) []string {
	if len(values) == 0 {
		return nil
	}
	skip := make(map[string]struct{}, len(remove))
	for _, secret := range remove {
		skip[secret] = struct{}{}
	}
	set := make(map[string]struct{}, len(values))
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, ok := skip[value]; ok {
			continue
		}
		set[value] = struct{}{}
	}
	return sortedSecretStrings(set)
}

// redactHealthReason 在健康原因入库与继承时替换所有适用 secret（长值优先，
// 避免短 secret 是长 secret 子串时留下残余片段）。
func redactHealthReason(reason string, secrets []string) string {
	if reason == "" || len(secrets) == 0 {
		return reason
	}
	ordered := mergeSecrets(secrets)
	sort.Slice(ordered, func(i, j int) bool {
		if len(ordered[i]) != len(ordered[j]) {
			return len(ordered[i]) > len(ordered[j])
		}
		return ordered[i] < ordered[j]
	})
	for _, secret := range ordered {
		reason = strings.ReplaceAll(reason, secret, "<redacted>")
	}
	return reason
}

// sanitizeHealthReport 返回脱敏并限长后的健康报告副本。
func sanitizeHealthReport(report HealthReport, secrets []string) HealthReport {
	report.Reason = truncateText(redactHealthReason(report.Reason, secrets), MaxPluginHealthReasonBytes)
	return report
}

func addConfigSecretString(value string, found map[string]struct{}, minLen int) {
	trimmed := strings.TrimSpace(value)
	if len(trimmed) < minLen {
		return
	}
	found[trimmed] = struct{}{}
	for _, prefix := range []string{"bearer ", "basic ", "token "} {
		if len(trimmed) > len(prefix) && strings.EqualFold(trimmed[:len(prefix)], prefix) {
			rest := strings.TrimSpace(trimmed[len(prefix):])
			if len(rest) >= minLen {
				found[rest] = struct{}{}
			}
		}
	}
}

func addConfigSecretScalar(value any, found map[string]struct{}) {
	switch v := value.(type) {
	case nil:
		return
	case string:
		addConfigSecretString(v, found, 1)
	case time.Duration:
		addConfigSecretString(v.String(), found, 1)
	case bool:
		addConfigSecretString(strconv.FormatBool(v), found, 1)
	case float64:
		addConfigSecretString(strconv.FormatFloat(v, 'g', -1, 64), found, 1)
	case float32:
		addConfigSecretString(strconv.FormatFloat(float64(v), 'g', -1, 32), found, 1)
	case int:
		addConfigSecretString(strconv.Itoa(v), found, 1)
	case int8:
		addConfigSecretString(strconv.FormatInt(int64(v), 10), found, 1)
	case int16:
		addConfigSecretString(strconv.FormatInt(int64(v), 10), found, 1)
	case int32:
		addConfigSecretString(strconv.FormatInt(int64(v), 10), found, 1)
	case int64:
		addConfigSecretString(strconv.FormatInt(v, 10), found, 1)
	case uint:
		addConfigSecretString(strconv.FormatUint(uint64(v), 10), found, 1)
	case uint8:
		addConfigSecretString(strconv.FormatUint(uint64(v), 10), found, 1)
	case uint16:
		addConfigSecretString(strconv.FormatUint(uint64(v), 10), found, 1)
	case uint32:
		addConfigSecretString(strconv.FormatUint(uint64(v), 10), found, 1)
	case uint64:
		addConfigSecretString(strconv.FormatUint(v, 10), found, 1)
	}
}

// collectSchemaSecretValues 按 schema 的声明字段提取 secret 值；对 nil、空字符串、
// 空白值安全跳过，并支持标量及列表/嵌套结构中的标量叶子（有界深度）。
func collectSchemaSecretValues(root map[string]any, schema []ConfigField, found map[string]struct{}) {
	if len(root) == 0 || len(schema) == 0 || len(found) > 4096 {
		return
	}
	for _, field := range schema {
		if !field.IsSecret() {
			continue
		}
		value, ok := root[field.Key]
		if !ok || value == nil {
			continue
		}
		var walk func(any, int)
		walk = func(v any, depth int) {
			if v == nil || depth > 8 || len(found) > 4096 {
				return
			}
			switch typed := v.(type) {
			case []string:
				for _, item := range typed {
					addConfigSecretScalar(item, found)
				}
			case []any:
				for _, item := range typed {
					walk(item, depth+1)
				}
			case map[string]any:
				for _, item := range typed {
					walk(item, depth+1)
				}
			default:
				addConfigSecretScalar(typed, found)
			}
		}
		walk(value, 0)
	}
}

func collectHeuristicConfigSecrets(root map[string]any, found map[string]struct{}) {
	add := func(v string) {
		addConfigSecretString(v, found, 4)
	}
	var walk func(value any, sensitive bool, depth int)
	walk = func(value any, sensitive bool, depth int) {
		if depth > 8 || value == nil {
			return
		}
		switch v := value.(type) {
		case string:
			if sensitive {
				add(v)
			}
		case map[string]any:
			for k, item := range v {
				walk(item, sensitive || isSensitiveKey(k), depth+1)
			}
		case map[string]string:
			for k, item := range v {
				walk(item, sensitive || isSensitiveKey(k), depth+1)
			}
		case []any:
			for _, item := range v {
				walk(item, sensitive, depth+1)
			}
		case []string:
			for _, item := range v {
				walk(item, sensitive, depth+1)
			}
		}
	}
	for k, v := range root {
		walk(v, isSensitiveKey(k), 0)
	}
}

func configSecrets(config map[string]any, schema ...[]ConfigField) []string {
	var fields []ConfigField
	if len(schema) > 0 {
		fields = schema[0]
	}
	if len(fields) == 0 {
		return ConfigSecrets(config)
	}
	return ConfigSecretsWithSchema(config, fields)
}

func truncateText(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.ValidString(s[:cut]) {
		cut--
	}
	return s[:cut]
}
