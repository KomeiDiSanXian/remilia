# v2 插件 Quick Start

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x）

本指南让第一次接触 Remilia 的 Go 开发者只根据 Quick Start 就能创建、配置、测试、校验并交付一个独立插件，不需要阅读 Host 内部代码，也不需要导入框架 `internal/` 包。

## 1. 选择插件类型

| 类型 | 命令 | 适用场景 | 交付方式 |
|---|---|---|---|
| Native（推荐） | `remilia plugin new my-plugin --type native` | 独立 Go module，同进程可信代码 | 编译期集成进 Distribution（或作为独立 module 被嵌入） |
| WASM | `remilia plugin new my-plugin`（默认） | 外部运行期插件，需要沙箱能力隔离 | 构建 `plugin.wasm` + manifest/签名/lockfile，通过 `external_plugins` 或包管理器安装 |

`remilia plugin init <name> ...` 是 `remilia plugin new` 的别名。

> **能力强制边界**：只有 WASM 沙箱默认拒绝未声明的 `Manifest.Capabilities`；Native/Builtin 是进程内可信代码，`Capabilities` 只是声明元数据，不提供权限隔离。需要能力隔离时选 WASM。

## 2. Native 插件：从创建到运行

```bash
# 1. 创建独立 Go module 项目；--sdk 指向本地 Remilia 仓库时自动写入 replace/go.sum，可离线测试
remilia plugin new my-plugin --type native --sdk /path/to/remilia
cd my-plugin

# 2. 修改配置与逻辑：
#    - config.go：唯一的类型化 Config（yaml + plugin 标签派生 ConfigSchema）
#    - handler.go：/hello [name] 命令处理与 State/Reply
#    - plugin.go：Manifest（Deps/Capabilities）、Setup/Activate/Deactivate/Teardown/Reload
#    - examples/config.yaml：plugins.my-plugin 配置示例

# 3. 运行单元 + 集成测试（不需要 Redis/etcd/真实平台）
GOWORK=off go test ./...

# 4. 本地开发反馈循环：自动编译临时 Runner、装载插件并注入模拟事件
#    --type 可省略（按 plugin.yaml 的 type: native 自动识别）
remilia plugin dev --dir . --event '{"kind":"group_message","text":"/hello Remilia"}'
remilia plugin dev --dir . --event '{"kind":"group_message","text":"/hello Remilia"}' --json

# 5. 交付前校验（Manifest/公共导入边界/go test）
remilia plugin validate --dir .
remilia plugin validate --dir . --json
```

`remilia plugin dev` 对 Native 项目生成临时独立 Go module Runner，编译并启动子进程（不使用 Go 标准库 `plugin` 动态加载），以本地 mock 账号 `default/onebot/10001` 装载插件，捕获回复效果、State、日志与错误。监视源码/`plugin.yaml`/`go.mod`/`go.sum`/配置变化并自动重建或重启；构建、配置校验或候选启动失败时保留旧的可用 Runner 与配置。配置默认读取 `examples/config.yaml` 的 `plugins.<name>` 片段（也支持直接配置 map、`--config` 覆盖与缺失配置）；State 默认在会话内跨重启保留，`--state-dir` 可跨会话保留测试数据。Native Runner 运行的是进程内可信代码，不是 WASM 沙箱，不提供网络/能力隔离。

生成项目包含：`go.mod`（可选 `go.sum`）、`plugin.yaml`（`type: native`）、`config.go`、`plugin.go`、`handler.go`、`plugin_test.go`、`examples/config.yaml`、`docs/README.md`、`.gitignore`。模板演示了：

- 单一 Go `Config` 结构体通过 `plugin.MustSchemaFor[Config]()` + `pctx.DecodeConfig[Config]()` 驱动校验与解码（包级 `plugin.DecodeConfig[Config](raw)` 保留用于原始 map）；
- `plugin.RegisterCommand` 一次注册群聊/私聊命令，`plugin.Resources` 管理 worker 生命周期，`plugin.Context.State` 持久化状态；
- `plugin/plugintest` 覆盖配置默认值/覆盖、命令回复、状态、成功 Reload 与非法配置 Reload 回滚；
- Manifest 声明 Native/inproc 与 Capability；依赖声明（`Deps`/`OptionalDeps`）与 `pctx.RequireService`/`pctx.WatchDependency` 方法示例留在模板注释中。

### 在示例 Distribution 中运行

Native 插件编译进你的 Distribution Go module：

```go
import (
    "github.com/KomeiDiSanXian/remilia/v2/plugin"
    myplugin "example.com/my-plugin"
)

reg := plugin.NewRegistry()
if err := reg.Register(myplugin.New); err != nil {
    return err
}
```

把 `examples/config.yaml` 的 `plugins.my-plugin` 片段合并到 Distribution 配置，启动后发送 `/hello Remilia`（群聊或私聊）即可收到回复。修改 `greeting` 等配置并触发受支持的 Reload（测试环境使用 `env.ReloadConfig("my-plugin", map[string]any{"greeting": "welcome"})`）会重新校验并更新实例；非法配置会保留旧配置/旧实例。

## 3. WASM 插件：从创建到交付

```bash
remilia plugin new echo-wasm
cd echo-wasm

go test ./...
remilia plugin test --dir .
remilia plugin dev --dir . --event '{"kind":"group_message","text":"ping"}'
remilia plugin inspect --dir .
remilia plugin validate --dir .
```

WASM 项目包含 `manifest.json`、`config.schema.json`、`config.yaml`、`fixtures/*.json`、`main.go`、`plugin.go` 与完整构建/签名说明；签名与 lockfile 工作流见 [WASM 插件开发指南](../06-plugins/wasm-plugin-development.md) 与 `remilia plugin validate --trust-config`。

## 4. 下一步

- 类型化配置：[plugin-config.md](plugin-config.md)
- 服务与依赖：[plugin-services.md](plugin-services.md)
- 生命周期资源管理：[plugin-resources.md](plugin-resources.md)
- 插件测试工具：[plugin-testing.md](plugin-testing.md)
- 命令注册辅助 API：[plugin-commands.md](plugin-commands.md)
- 完整开发指南：[plugin-development.md](plugin-development.md)
- API 参考：[plugin-api.md](plugin-api.md)
- 交付前校验：[plugin-validation.md](plugin-validation.md)（`remilia plugin validate`、信任/lockfile/签名检查与结构化诊断）
- Plugin DX 审计与端到端验收：[plugin-dx-audit.md](plugin-dx-audit.md)（`examples/plugins/dx-acceptance` 独立 Go module 示例）
