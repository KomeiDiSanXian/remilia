# v2 可观测性：tracing、pprof 与 coredump

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18；实现 #233）
>
> Prometheus 指标路径不变，新增 OpenTelemetry OTLP/HTTP 追踪、受保护的 pprof 和可选 coredump hook。
> 配置变更需要重启；`logging.*` 热加载统一由 [配置热加载](CONFIG_RELOAD.md) 处理。

v2 保留 `control` 包的 Prometheus `/metrics`，并在其上补齐 v1 的排障能力：

| 能力 | 默认 | 端点/产物 | 说明 |
|---|---|---|---|
| Prometheus | 关闭 | `admin.listen` + `/metrics` | 行为不变，配置项不变 |
| OpenTelemetry tracing | 关闭 | OTLP/HTTP collector | 事件入口到发送的 span 链 |
| pprof | 关闭 | `/debug/pprof/` | 复用 admin token 或独立回环 listener |
| coredump | 关闭 | `observability.coredump.dir` | SIGQUIT/SIGABRT 时写 goroutine/heap dump |

## 1. 配置

```yaml
admin:
  listen: "127.0.0.1:8090"
  token: "change-me"          # 非回环监听时必须配置

observability:
  tracing:
    enabled: true
    endpoint: "http://127.0.0.1:4318"  # OTLP/HTTP
    service_name: remilia
    sample_ratio: 0.1         # 0..1 的有限数；0 表示不采样；NaN/±Inf 被拒绝
    insecure: true            # false 时使用 https
    headers:
      Authorization: "Bearer <collector-token>"
  pprof:
    enabled: true
    listen: ""                # 空值复用 admin.listen
    token: ""                 # 空值复用首条 admin.tokens owner 规则
  coredump:
    enabled: false
    dir: ""                   # 空值默认 data/coredump
```

| 字段 | 必填条件 | 说明 |
|---|---|---|
| `observability.tracing.enabled` | — | 关闭时所有 tracing helper 走 no-op，无后台 exporter |
| `observability.tracing.endpoint` | 启用时 | OTLP/HTTP 地址；缺省 scheme 时按 `insecure` 补 `http://`/`https://` |
| `observability.tracing.service_name` | — | 默认 `remilia`，写入 OTel resource |
| `observability.tracing.sample_ratio` | — | 默认 `1.0`；`0` = 不采样，子 span 跟随父 span；必须为 `[0,1]` 有限数，`.nan`/`.inf`/`-.inf` 在 `--check`/启动/热加载阶段拒绝（即使 tracing 关闭，`#681`） |
| `observability.tracing.insecure` | — | 明文 HTTP；连接 TLS collector 时设为 `false` |
| `observability.tracing.headers` | — | 透传给 OTLP 请求，适合租户/认证头 |
| `observability.pprof.enabled` | — | 默认 `false`，关闭时 `/debug/pprof/` 返回 404 |
| `observability.pprof.listen` | 启用且无 admin 时 | 空值复用 `admin.listen`；非空时启用独立 listener |
| `observability.pprof.token` | 非回环监听时 | 空值复用首条 `admin.tokens` owner 规则；都为空且监听非回环时启动失败 |
| `observability.coredump.enabled` | — | 默认 `false`；仅排障时临时开启 |
| `observability.coredump.dir` | — | 空值默认 `data/coredump` |

## 2. Span 模型

一次事件在进程内产生以下 span，父链固定：

```text
spool.append            runtime.runSource（接收 -> spool 持久化）
└─ event.ingest         runtime.dispatchOne（decode/claim/排队）
   └─ engine.process    engine.Process（matcher 分发/执行）
      └─ effect.emit    runtime.Emit（效果入 outbox）
         └─ outbox.send cmd send 回调（outbox worker 实际发送）
```

- `event.id`、`event.dedup_key`、`event.kind`、`event.chat_id` 以及
  `account.tenant/platform/account` 是事件 span 的标准属性。
- `effect.id`、`effect.dedup_key`、`effect.action`、`effect.shard_key` 是效果 span 的属性；
  `event.dedup_key` 取自 `Effect.ReplyTo`，所以文件/Redis outbox 重放后仍能按同一事件关联。
- `Event.TraceID` 在事件入口写入当前 trace id，并作为 `event.trace_id` 属性保留；
  跨进程或重启后 trace 会重新开始，但 `event.dedup_key` 保持稳定。
- Redis outbox 的发送发生在消费端，无法携带生产端的 `context`；`outbox.send` 会以新 trace
  开始，但保留 `event.dedup_key` 等关联属性。

采样使用 OpenTelemetry `ParentBased(TraceIDRatioBased)`：根 span 按 `sample_ratio` 决定，
子 span 继承父 span 的采样结果，避免出现断链。

### 示例：按 dedup_key 查一条事件

```bash
# Tempo/Jaeger 等后端按属性查询
{ resource.service.name = "remilia" && span.event.dedup_key = "sha256:..." }
```

## 3. pprof 安全约束

- **默认关闭**。关闭时 admin mux 不注册 `/debug/pprof/`，独立 listener 也不会启动。
- 挂载到 admin listener 时复用 admin 的认证规则，并要求 **owner** 角色：
  配置 `admin.tokens` 时要求 `Authorization: Bearer <token>`；未配置 token 时只允许
  回环监听。viewer/operator token 访问 `/debug/pprof/` 会得到 403。
- 独立 listener（`observability.pprof.listen` 非空且不等于 `admin.listen`）使用
  `observability.pprof.token`，为空时回退首条 `admin.tokens` owner 规则；
  两者都为空时拒绝启动。
- 不要把 pprof 暴露到公网。生产环境推荐 `127.0.0.1` + SSH 端口转发或内网 sidecar。

```bash
kubectl -n remilia port-forward deploy/remilia 8090:8090
curl -H "Authorization: Bearer $ADMIN_TOKEN" http://127.0.0.1:8090/debug/pprof/
go tool pprof -http=:8081 http://127.0.0.1:8090/debug/pprof/heap
```

## 4. coredump hook

`observability.coredump.enabled: true` 时，进程收到 `SIGQUIT`/`SIGABRT` 会写出：

- `goroutine-<UTC 时间戳>.txt`：全部 goroutine 栈（`runtime.Stack`）；
- `heap-<UTC 时间戳>.pprof`：heap profile（`runtime/pprof`）。

约束：

- 不引入 cgo，不产生系统 core 文件；
- 捕获 `SIGQUIT` 会覆盖 Go runtime 默认的“打印栈并退出”行为，进程 dump 后继续运行；
- Windows 只支持 `os.Interrupt`，`SIGQUIT`/`SIGABRT` 不会被投递，hook 实际不触发；
- 默认关闭，排障完成后应关闭并清理 dump 文件。

## 5. 与 Prometheus、日志的关系

- Prometheus 仍由 `control` 独立 registry 暴露，不依赖 tracing 是否启用；
- 插件可通过 `plugin.Context.Metrics` 注册命名空间指标（`remilia_v2_plugin_<plugin>_<name>`，自动附 `node/plugin/scope/account` 标签，单族 256 样本上限，采集超时默认 2s 且 panic 隔离），随插件生命周期原子注册/移除，详见 [v2 插件 API 参考](../v2/plugin-api.md)；
- tracing 不替代日志。日志级别/格式/文件由 `logging.*` 配置，详见
  [配置热加载与日志配置](CONFIG_RELOAD.md)；
- tracing 与日志配置没有隐式联动：开启 tracing 不会改变 `slog` 输出。

## 6. 热加载状态

**tracing/pprof/coredump 仅支持重启生效。** tracing provider、pprof listener 和
coredump 信号 hook 都在 `cmd/remilia` 启动阶段初始化，运行期不会重新读取配置。

只有 `logging.*` 属于可热加载子集（#179）：修改日志级别/格式/文件不需要重启，
`/healthz` 的 `config_reload` 字段会显示最近一次重载状态。其余 `observability.*`
变更请通过滚动重启应用。

## 8. pprof / tracing 与 v1 的取舍决策（#718）

评估结论：**不加入内建自动周期 profiling、mutex/block 配置项、`/debug/pprof/stats` 与 `/debug/pprof/snapshot` 端点或自适应 tracing 采样**。

- v2 保留受 owner/token/回环保护的按需 `/debug/pprof/`、可选 coredump hook（`observability.coredump.*`，SIGQUIT/SIGABRT 写 goroutine/heap dump）和 OTLP/HTTP tracing；这些能力已覆盖临时排障与崩溃现场，且安全边界明确。
- 持续 profiling 应由部署层负责（sidecar/collector 通过 loopback 抓取受保护的 pprof，或临时开启后关闭），不在 bot 进程内维护定时采集器、输出目录轮转和额外文件权限面。
- tracing 采样固定为 OpenTelemetry `ParentBased(TraceIDRatioBased(sample_ratio))`：根 span 按 `sample_ratio` 决定，子 span 继承父决策，行为确定、无全局 CPU/内存耦合；`observability.*` 配置变更需重启，`/healthz` 的 `config_reload` 会报告重启需求。不移植 v1 自适应采样器（`AdaptiveSampler`）；如需动态降低采样，请在部署/collector 侧调整或滚动重启改 `sample_ratio`。
- mutex/block profiling 仅在排障时通过临时运行时配置/标准库开关处理，v2 不新增配置字段；默认关闭行为保持不变。
- 若后续确有持续 profiling/自适应采样需求，应单独开 feature issue 并明确资源/安全/确定性约束。

## 9. 验收与排障

```bash
go test -count=1 -race ./observability ./control ./runtime ./cmd/remilia
go vet ./...
```

常见问题：

| 现象 | 原因 | 处理 |
|---|---|---|
| 启动报 `tracing.endpoint is required` | `enabled: true` 但未填 endpoint | 补 endpoint 或关闭 tracing |
| 启动报 `pprof requires a token` | pprof 监听非回环且没有 token | 配 `observability.pprof.token` 或一条 `admin.tokens` owner 规则 |
| `/debug/pprof/` 404 | pprof 未启用 | 设置 `observability.pprof.enabled: true` 并重启 |
| `/debug/pprof/` 401 | token 校验失败 | 使用 admin/pprof token 的 Bearer 头 |
| collector 没数据 | 采样为 0、endpoint/header 错误或网络不可达 | 检查 `sample_ratio`、collector 日志与 exporter 超时 |
