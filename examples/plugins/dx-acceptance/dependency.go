package dxacceptance

import (
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// StoragePluginName / StorageVersion 是验收插件声明的必选依赖。
const (
	StoragePluginName = "storage"
	StorageVersion    = "1.0.0"
)

// Storage 是依赖插件提供的同 scope 服务实例。
type Storage struct {
	Label string
}

// Prefix 返回用于回复中的可观察依赖标签。
func (s *Storage) Prefix() string {
	if s == nil {
		return "storage:nil"
	}
	return "storage:" + s.Label
}

// NewStorage 返回验收依赖插件的 Descriptor（Setup 返回 *Storage 实例）。
func NewStorage() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:  "v2",
			Name:        StoragePluginName,
			Version:     StorageVersion,
			Description: "Plugin DX acceptance required dependency",
			Scope:       plugin.ScopeAccount,
			Source:      plugin.SourceNative,
			Isolation:   plugin.IsolationInProc,
			Capabilities: []plugin.Capability{
				plugin.CapabilityState,
			},
		},
		Setup: func(*plugin.Context) (any, error) {
			return &Storage{Label: "v1"}, nil
		},
	}
}
