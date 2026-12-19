package plugin

import (
	"sort"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

// Stats 是插件暴露的只读健康/遥测快照（#438，增量接口）。
//
// Host 在汇总时填充 Plugin 与 Account；插件只填充 Healthy、State 与
// Metrics。Metrics 是稳定的数值指标名（如 kb_documents、kb_chunks），
// 不包含密钥或高基数标签；State 是有限枚举（如 ready/degraded/missing）。
type Stats struct {
	Plugin  string              `json:"plugin,omitempty"`
	Account identity.AccountRef `json:"account"`
	Healthy bool                `json:"healthy"`
	State   string              `json:"state,omitempty"`
	Metrics map[string]float64  `json:"metrics,omitempty"`
}

// StatsProvider 是插件实例可选实现的遥测接口。
//
// 实现必须轻量、只读、并发安全，且不发起阻塞网络请求；通常读取进程内
// 计数器或已缓存快照。未实现的插件不会出现在 Host.PluginStats 中。
type StatsProvider interface {
	PluginStats() Stats
}

// PluginStats 汇总当前 Host 已加载且实现 StatsProvider 的插件快照，
// 按插件名排序；不包含已停用或加载失败的插件。
func (h *Host) PluginStats() []Stats {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	names := make([]string, 0, len(h.instances))
	instances := make(map[string]any, len(h.instances))
	for name, inst := range h.instances {
		names = append(names, name)
		instances[name] = inst
	}
	account := h.cfg.Account
	h.mu.Unlock()
	sort.Strings(names)
	var out []Stats
	for _, name := range names {
		provider, ok := instances[name].(StatsProvider)
		if !ok {
			continue
		}
		st := provider.PluginStats()
		st.Plugin = name
		if st.Account == (identity.AccountRef{}) && account != nil {
			st.Account = *account
		}
		out = append(out, st)
	}
	return out
}
