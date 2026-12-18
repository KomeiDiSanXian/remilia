package runtime

import (
	"sort"

	"github.com/KomeiDiSanXian/remilia/v2/connector"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// connectorStatusReporter 由 connector.Source 实现；Runtime 不改变 transport.Source 契约，
// 仅通过可选方法汇总连接器状态供 admin/metrics 使用。
type connectorStatusReporter interface {
	Status() connector.Stats
}

// ConnectorStatuses 返回当前 Runtime Sources 中连接器的状态快照；未配置连接器时为 nil。
func (r *Runtime) ConnectorStatuses() []connector.Stats {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	sources := append([]transport.Source(nil), r.cfg.Sources...)
	r.mu.Unlock()
	var out []connector.Stats
	for _, src := range sources {
		if reporter, ok := src.(connectorStatusReporter); ok {
			out = append(out, reporter.Status())
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Account.Key() != out[j].Account.Key() {
			return out[i].Account.Key() < out[j].Account.Key()
		}
		return out[i].Name < out[j].Name
	})
	return out
}
