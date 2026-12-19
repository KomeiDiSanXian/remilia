package app

import (
	"reflect"
	"sort"
	"strings"
)

// ConfigChangeClassification 是相对一份已应用配置的完整变更分类（#554/#555）。
//
// Sections 以顶层配置段为单位，Plugins 以 plugins.<name> 为单位：
//   - AppliedSections/AppliedPlugins 表示本次变更中通过热加载路径实际应用；
//   - RestartRequired/RestartRequiredPlugins 表示需要重启才能生效；
//   - RestartDiagnostics 只包含段/插件名与原因，不含任何配置值或密钥。
type ConfigChangeClassification struct {
	ChangedSections        []string
	AppliedSections        []string
	RestartRequired        []string
	RestartDiagnostics     []string
	AppliedPlugins         []string
	RestartRequiredPlugins []string
}

// SchedulerJobsOnlyChange 报告 scheduler 相对变更是否只有 jobs 列表变化。
//
// 仅 jobs 列表变化可走声明式作业热替换；timezone/jitter/missed_policy/限额等
// 影响调度器构造期默认值的字段变化仍要求重启。
func SchedulerJobsOnlyChange(old, next *Config) bool {
	if old == nil || next == nil {
		return false
	}
	if reflect.DeepEqual(old.Scheduler, next.Scheduler) {
		return false
	}
	o, n := old.Scheduler, next.Scheduler
	o.Jobs, n.Jobs = nil, nil
	return reflect.DeepEqual(o, n)
}

// ChangedPluginNames 返回 plugins.* 中新增、移除或配置值发生变化的插件名（排序）。
func ChangedPluginNames(old, next *Config) []string {
	if old == nil || next == nil {
		return nil
	}
	seen := make(map[string]struct{}, len(old.Plugins)+len(next.Plugins))
	for name := range old.Plugins {
		seen[name] = struct{}{}
	}
	for name := range next.Plugins {
		seen[name] = struct{}{}
	}
	out := make([]string, 0)
	for name := range seen {
		oldRaw, oldOK := old.Plugins[name]
		newRaw, newOK := next.Plugins[name]
		if oldOK == newOK && reflect.DeepEqual(oldRaw, newRaw) {
			continue
		}
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// pluginEnabledFlagChanged 报告 plugins.<name>.enabled 是否被增删或改值。
//
// enabled 是配置层的启停开关，运行期切换由插件管理 API 负责；配置写入中
// 修改该标志按重启专属处理，避免热重载后运行实例与 enabled 状态不一致。
func pluginEnabledFlagChanged(oldRaw, newRaw map[string]any) bool {
	oldValue, oldOK := oldRaw["enabled"]
	newValue, newOK := newRaw["enabled"]
	if oldOK != newOK {
		return true
	}
	if !oldOK {
		return false
	}
	return !reflect.DeepEqual(oldValue, newValue)
}

// ClassifyConfigChanges 按热加载能力分类 old -> next 的变更。
//
// canReloadPlugin 为 nil 时所有 plugins.* 变化都按重启专属报告（兼容旧行为）。
// 非插件段分类与 RestartRequiredConfigSections 一致，并额外支持：
//   - scheduler 仅 jobs 变化时热应用；
//   - plugins 变化的插件逐个分类，报告 per-plugin applied/restart-required。
func ClassifyConfigChanges(old, next *Config, canReloadPlugin func(string) bool) ConfigChangeClassification {
	if old == nil || next == nil {
		return ConfigChangeClassification{}
	}
	out := ConfigChangeClassification{ChangedSections: ChangedConfigSections(old, next)}
	for _, section := range out.ChangedSections {
		switch section {
		case "logging":
			out.AppliedSections = append(out.AppliedSections, section)
		case "egress":
			if SecretOnlyEgressChange(old, next) {
				out.AppliedSections = append(out.AppliedSections, section)
				continue
			}
			out.RestartRequired = append(out.RestartRequired, section)
			out.RestartDiagnostics = append(out.RestartDiagnostics, restartRequiredDiagnostic(section))
		case "scheduler":
			if SchedulerJobsOnlyChange(old, next) {
				out.AppliedSections = append(out.AppliedSections, section)
				continue
			}
			out.RestartRequired = append(out.RestartRequired, section)
			out.RestartDiagnostics = append(out.RestartDiagnostics, restartRequiredDiagnostic(section))
		case "plugins":
			classifyPluginChanges(&out, old, next, canReloadPlugin)
		default:
			out.RestartRequired = append(out.RestartRequired, section)
			out.RestartDiagnostics = append(out.RestartDiagnostics, restartRequiredDiagnostic(section))
		}
	}
	return out
}

func classifyPluginChanges(out *ConfigChangeClassification, old, next *Config, canReloadPlugin func(string) bool) {
	trustChanged := !reflect.DeepEqual(old.PluginTrust, next.PluginTrust) ||
		!reflect.DeepEqual(old.PluginRegistry, next.PluginRegistry)
	names := ChangedPluginNames(old, next)
	for _, name := range names {
		reloadable := canReloadPlugin != nil && canReloadPlugin(name) &&
			!pluginEnabledFlagChanged(old.Plugins[name], next.Plugins[name])
		if reloadable {
			out.AppliedPlugins = append(out.AppliedPlugins, name)
			continue
		}
		out.RestartRequiredPlugins = append(out.RestartRequiredPlugins, name)
	}
	if len(out.AppliedPlugins) > 0 {
		out.AppliedSections = append(out.AppliedSections, "plugins")
	}
	if trustChanged || len(out.RestartRequiredPlugins) > 0 {
		out.RestartRequired = append(out.RestartRequired, "plugins")
		out.RestartDiagnostics = append(out.RestartDiagnostics, restartRequiredDiagnostic("plugins"))
		for _, name := range out.RestartRequiredPlugins {
			out.RestartDiagnostics = append(out.RestartDiagnostics,
				"plugins."+name+": configuration changed; plugin does not support in-place reload; restart required")
		}
		return
	}
	// 段发生变化但没有插件级差异（例如 plugins 从 nil 归一化为空 map）：
	// 无可热应用内容时仍按重启专属段报告，避免静默吞掉差异。
	if len(out.AppliedPlugins) == 0 && len(names) == 0 && !trustChanged {
		out.RestartRequired = append(out.RestartRequired, "plugins")
		out.RestartDiagnostics = append(out.RestartDiagnostics, restartRequiredDiagnostic("plugins"))
	}
}

// ConfigClassifier 把已应用配置 old 到候选配置 next 分类为热应用/重启专属。
type ConfigClassifier func(old, next *Config) ConfigChangeClassification

// LegacyConfigChangeClassification 保持 #440 之前的静态顶层段分类语义：
// 仅 logging 与 secret-only egress 热应用，scheduler/plugins 一律 restart_required。
func LegacyConfigChangeClassification(old, next *Config) ConfigChangeClassification {
	if old == nil || next == nil {
		return ConfigChangeClassification{}
	}
	return ConfigChangeClassification{
		ChangedSections:    ChangedConfigSections(old, next),
		AppliedSections:    HotAppliedConfigSections(old, next),
		RestartRequired:    RestartRequiredConfigSections(old, next),
		RestartDiagnostics: RestartRequiredDiagnostics(old, next),
	}
}

// DefaultConfigChangeClassification 是未提供插件热重载能力时的保守分类。
func DefaultConfigChangeClassification(old, next *Config) ConfigChangeClassification {
	return ClassifyConfigChanges(old, next, nil)
}

// PluginChangeDiagnosticsForRestart 返回 restart-required 插件列表对应的可读诊断。
func PluginChangeDiagnosticsForRestart(plugins []string) []string {
	if len(plugins) == 0 {
		return nil
	}
	out := make([]string, 0, len(plugins))
	for _, name := range plugins {
		out = append(out, "plugins."+strings.TrimSpace(name)+": configuration changed; plugin does not support in-place reload; restart required")
	}
	return out
}
