// Package permission 是 v2 的最小账号级权限服务。
package permission

import (
	"sync"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// Plugin 保存账号内 user -> permission 集合。
type Plugin struct {
	mu    sync.RWMutex
	roles map[string]map[string]bool
}

// New 返回 permission 插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion: "v2",
			Name:       "permission",
			Version:    "1.0.0",
			Scope:      plugin.ScopeAccount,
			Source:     plugin.SourceBuiltin,
			Isolation:  plugin.IsolationInProc,
		},
		Setup: func(*plugin.Context) (any, error) {
			return &Plugin{roles: make(map[string]map[string]bool)}, nil
		},
	}
}

// Grant 给用户授予权限。
func (p *Plugin) Grant(userID, permission string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.roles[userID] == nil {
		p.roles[userID] = make(map[string]bool)
	}
	p.roles[userID][permission] = true
}

// Revoke 撤销权限。
func (p *Plugin) Revoke(userID, permission string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.roles[userID] != nil {
		delete(p.roles[userID], permission)
	}
}

// Has 判断权限。
func (p *Plugin) Has(userID, permission string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.roles[userID][permission]
}
