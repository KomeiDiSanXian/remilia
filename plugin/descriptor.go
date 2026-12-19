package plugin

// Descriptor 是插件实例的不可变描述符。
type Descriptor struct {
	Manifest Manifest
	// ConfigSchema 是 plugins.<name> 的配置字段定义。
	ConfigSchema []ConfigField
	// ValidateConfig 是可选的自定义配置校验钩子。
	ValidateConfig func(map[string]any) error
	// MigrateState 是可选钩子（#649）：当 Manifest.StateSchemaVersion > 0 且持久化
	// 记录 schema_version 低于目标版本时，在 Context.State 读取前执行迁移。
	// 必须返回带目标 schema_version 的 JSON 对象；失败时 Host 保留原记录并返回
	// ErrStateSchemaIncompatible。未提供钩子时旧版本记录会被显式拒绝。
	MigrateState StateMigrateFunc
	Setup        func(*Context) (any, error)
	Activate     func(*Context) error
	Deactivate   func(*Context) error
	Teardown     func(*Context) error
	// Reload 是可选的原位重载钩子；nil 时走 Teardown + Setup。
	Reload func(prev any, ctx *Context) (any, error)
}

// Factory 每次实例化返回一个全新的 Descriptor；工厂不得持有可变状态。
type Factory func() *Descriptor
