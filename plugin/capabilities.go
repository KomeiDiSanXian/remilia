package plugin

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Capability 是外部（WASM）插件可以被宿主显式授予的能力名。
//
// 能力默认全部拒绝（deny-by-default）：Manifest.Capabilities 为空时插件仍可
// 加载并处理事件/返回效果，但任何需要能力的宿主调用都会返回
// wasm.ErrCapabilityDenied 并写入审计/指标。能力只对 WASM 沙箱运行时强制生效；
// builtin/native 插件由构建过程信任，行为不受影响。
type Capability string

const (
	// CapabilityState 允许通过宿主函数读写/比较删除/枚举账号作用域状态。
	CapabilityState Capability = "state"
	// CapabilityConfig 允许读取经宿主 ConfigSchema 校验后的插件配置。
	CapabilityConfig Capability = "config"
	// CapabilityScheduler 允许注册/取消周期或一次性定时器。
	CapabilityScheduler Capability = "scheduler"
	// CapabilityAudit 允许写入结构化审计记录。
	CapabilityAudit Capability = "audit"
	// CapabilityHTTP 允许通过宿主的受控 HTTP 客户端发起受限请求。
	CapabilityHTTP Capability = "http"
	// CapabilityMedia 允许访问内容寻址媒体引用的元数据与校验。
	CapabilityMedia Capability = "media"
	// CapabilityI18N 允许读取账号级 i18n bundle。
	CapabilityI18N Capability = "i18n"
)

// ErrInvalidCapability 表示 Manifest 或配置声明了未知能力名。
var ErrInvalidCapability = errors.New("plugin: invalid capability")

// AllCapabilities 返回全部已定义能力的稳定顺序副本。
func AllCapabilities() []Capability {
	return []Capability{
		CapabilityState,
		CapabilityConfig,
		CapabilityScheduler,
		CapabilityAudit,
		CapabilityHTTP,
		CapabilityMedia,
		CapabilityI18N,
	}
}

// ParseCapability 解析一个能力名（忽略首尾空白，大小写敏感）。
func ParseCapability(raw string) (Capability, error) {
	name := Capability(strings.TrimSpace(raw))
	switch name {
	case CapabilityState, CapabilityConfig, CapabilityScheduler, CapabilityAudit,
		CapabilityHTTP, CapabilityMedia, CapabilityI18N:
		return name, nil
	default:
		return "", fmt.Errorf("%w: %q (allowed: state, config, scheduler, audit, http, media, i18n)", ErrInvalidCapability, raw)
	}
}

// ParseCapabilities 解析并校验配置/清单中的能力列表。
//
// 空列表返回 nil；未知能力或重复声明返回包装 ErrInvalidCapability 的错误。
// 结果保持输入顺序，便于错误信息和审计稳定复现。
func ParseCapabilities(values []string) ([]Capability, error) {
	if len(values) == 0 {
		return nil, nil
	}
	out := make([]Capability, 0, len(values))
	seen := make(map[Capability]struct{}, len(values))
	for i, raw := range values {
		capability, err := ParseCapability(raw)
		if err != nil {
			return nil, fmt.Errorf("capabilities[%d]: %w", i, err)
		}
		if _, dup := seen[capability]; dup {
			return nil, fmt.Errorf("%w: duplicate capability %q", ErrInvalidCapability, capability)
		}
		seen[capability] = struct{}{}
		out = append(out, capability)
	}
	return out, nil
}

// validateCapabilities 校验 Manifest.Capabilities 的合法性（不修改原切片）。
func validateCapabilities(values []Capability) error {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[Capability]struct{}, len(values))
	for i, capability := range values {
		if _, err := ParseCapability(string(capability)); err != nil {
			return fmt.Errorf("capabilities[%d]: %w", i, err)
		}
		if _, dup := seen[capability]; dup {
			return fmt.Errorf("%w: duplicate capability %q", ErrInvalidCapability, capability)
		}
		seen[capability] = struct{}{}
	}
	return nil
}

// HasCapability 报告 Manifest 是否显式声明了指定能力。
func (m Manifest) HasCapability(capability Capability) bool {
	return slices.Contains(m.Capabilities, capability)
}

// CapabilitySet 返回 Manifest 能力的集合视图（副本）。
func (m Manifest) CapabilitySet() map[Capability]bool {
	out := make(map[Capability]bool, len(m.Capabilities))
	for _, capability := range m.Capabilities {
		out[capability] = true
	}
	return out
}
