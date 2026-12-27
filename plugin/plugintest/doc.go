// Package plugintest 为原生 Go 插件提供公开的测试工具（Plugin Testing Kit）。
//
// Environment 使用真实的 plugin.Registry、plugin.Host、engine.Engine、
// state.Store 与 plugin.Bus 搭建隔离的测试环境，并提供假平台账号、确定性
// 时钟/随机/ID 原语、事件注入、出站效果捕获与断言、状态 fixture 和依赖
// fixture。它不依赖 internal/ 包、真实平台适配器、Redis 或 etcd。
//
// 测试分层：
//   - 单元测试可以直接测试纯 handler、配置解码或业务函数，不需要 Host；
//   - 插件集成测试使用 New(t) 创建的 Environment，走真实 Host 生命周期、
//     ConfigSchema 校验、依赖解析、Disable/Enable 与 Reload 契约。
//
// 能力声明说明：Native Go 插件属于进程内受信代码。Manifest.Capabilities
// 对 Native/Builtin 插件只是元数据，plugintest 不会也无力在进程内沙箱中
// 强制拒绝未声明能力；WASM 沙箱由 plugin/wasm/harness 强制执行
// deny-by-default 与 capability_denials。Environment.Manifest /
// HasCapability 仅用于反射声明内容（例如在测试里断言插件声明了 state/config）。
package plugintest
