package plugin

import (
	"maps"
	"sort"
)

// HostPlugin 是 Host 内某个插件清单条目的只读视图（#430）。
type HostPlugin struct {
	Name       string     `json:"name"`
	Scope      Scope      `json:"scope"`
	Account    string     `json:"account,omitempty"`
	Version    string     `json:"version,omitempty"`
	Enabled    bool       `json:"enabled"`
	Loaded     bool       `json:"loaded"`
	Generation Generation `json:"generation,omitempty"`
}

// Inventory 返回当前 Host scope 下注册的插件清单与运行态（按名称排序，#430）。
//
// 未加载或未上报健康钩子的插件也会出现，供控制面以 unknown 状态列出；
// 不包含任何配置值、密钥或插件实例。
func (h *Host) Inventory() []HostPlugin {
	if h == nil || h.cfg.Registry == nil {
		return nil
	}
	manifests := h.pluginManifests()
	account := ""
	if h.cfg.Account != nil {
		account = h.cfg.Account.Key()
	}
	h.mu.Lock()
	prepared := h.prepared
	generation := h.generation
	loadedNames := make(map[string]bool, len(h.instances))
	for name := range h.instances {
		loadedNames[name] = true
	}
	disabled := make(map[string]bool, len(h.disabled))
	maps.Copy(disabled, h.disabled)
	h.mu.Unlock()

	out := make([]HostPlugin, 0, len(manifests))
	for _, manifest := range manifests {
		out = append(out, HostPlugin{
			Name:       manifest.Name,
			Scope:      manifest.Scope,
			Account:    account,
			Version:    manifest.Version,
			Enabled:    prepared && !disabled[manifest.Name],
			Loaded:     prepared && loadedNames[manifest.Name],
			Generation: generation,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
