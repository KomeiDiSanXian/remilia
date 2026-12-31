# 交互回调与按钮路由（#235 / #559）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）

本文说明 v2 的按钮回调 token 生命周期、绑定规则、可恢复 handler 描述符、平台 ACK
截止时间，以及插件如何发送按钮并在点击后恢复业务值，不必解析原始文本。

框架实现位于：

| 位置 | 作用 |
| --- | --- |
| `interaction.Registry` | token 记录持久化（`state.Store`，namespace `interaction`） |
| `interaction.Router` | token → handler 路由、绑定校验、去重、单次消费 |
| `builtin/interactions` | 账号级插件：注册 `KindInteraction` matcher，注入 Router |
| `engine.Context.OnInteraction` | 插件侧注册回调并拿 token |
| `interaction.AwaitChoice` | 发送选择消息并把结果写回 FSM 会话 |

## 1. 为什么需要 token

`effect.Button.ID` 在各平台分别被编码为 Discord `custom_id`、Telegram
`callback_data`、QQ 键盘 `action.data`、Satori `<button id>`、企业微信
`event_key`。点击后平台只把这段文本送回来，插件必须自己猜：

- 这条按钮属于哪个消息、哪个用户、哪个会话；
- 是否已经点过、是否过期；
- 同一个点击被平台重投时如何不重复执行。

`interaction` 把这些语义提升到框架层：按钮 ID 是一个一次性随机 token，
记录持久化在状态后端，点击事件按 token 路由并校验。

## 2. token 生命周期

1. **注册**：插件调用 `Context.OnInteraction` / `OnInteractionChoice`（或
   `interaction.Router.RegisterInteraction`）。框架生成 16 字节随机
   base64url token（22 字符，满足 Telegram 64 字节限制），把
   `{tenant, platform, account, chat, user, handler, payload, expires,
   single_use}` 写入 `state.Store` 的 `interaction` namespace，并返回 token。
2. **绑定**：默认绑定注册时的 `chat` 与 `sender`。点击者不是注册者，或点击
   会话不是注册会话，一律拒绝（`ErrWrongUser` / `ErrWrongChat`）。
3. **过期**：记录带绝对过期时间与后端 TTL；`Get`/`Consume` 都会再次检查。
   默认 TTL 为 10 分钟，可由 `OnInteraction(..., ttl)` 覆盖。
4. **消费**：单次 token 通过 CAS 写入 `consumed_at`，并发点击只有一个赢家，
   其余返回 `ErrReplayed`。多击 token 不写消费标记，但每次仍然做完整校验。
5. **重启与滚动升级（#559）**：记录持久化在 state.Store（memory/file/sqlite/redis）。
   未知、过期、重放、错用户/错会话的点击在重启后仍被确定性拒绝。**handler 闭包本身仍是
   进程内的**；需要跨重启续接的流程必须在注册 token 时写入 schema 版本化的持久化
   handler 描述符（`Record.HandlerDescriptor`），由新进程按描述符 kind 重建 handler。
   未带描述符的旧记录仍可解码，但点击返回 `no_handler`（`ErrNoHandler`）且不消费记录。
   当前框架内建的可恢复流程：
   - `builtin/interactions` 的 `AwaitChoice`/`AwaitInteraction`（kind `choice`）：描述符
     只保存目标 FSM 机名 `machine`，代次/选项下标/显示文字/ token 在记录与 FSM 待选数据中；
     重启或 plugins reload 后由新 Router 结合同一持久化 FSM 会话重建回调，点击仍按
     generation/token/选项绑定校验并只推进一次。
   - `builtin/ai` 的敏感工具审批（kind `ai.approval`）：token 描述符只保存
     `request_key` 与 `decision=approve|deny`；待审批请求（工具名、参数、基础事件、状态、
     TTL）单独持久化在 `interaction` namespace 的 `approval:<request_key>` key（带 TTL，
     终态清空参数/基础事件）。Host 优雅 Stop、滚动升级或 AI/interactions 插件重载后，
     新实例按描述符加载请求、重新校验工具/命令权限并重新走超时/并发/panic/审计管道，
     单次 token 的 CAS 消费与去重语义保持不变。具体语义与限制见
     [AI 运维文档](./AI.md)。
   - 自定义插件可通过下述描述符 API 注册自己的可恢复 kind；任意 Go 闭包、未加载的
     插件/工具、无描述符的历史 token 不会被序列化或猜测执行。

### 2.1 可恢复 handler 描述符 API（#559）

`interaction.Record` 新增可选字段 `handler_descriptor`（JSON 对象，向后兼容；旧的
token 记录不含该字段仍正常读取）：

```json
{
  "version": 1,
  "kind": "my.kind",
  "params": {"machine": "confirm"}
}
```

- 描述符 schema 版本当前为 `1`（`engine.InteractionHandlerDescriptorVersion` /
  `interaction.HandlerDescriptorVersion`）；`version` 不匹配返回
  `ErrUnsupportedHandlerDescriptor`，`kind`/`params` 为空、超长（kind ≤64 字节、
  params ≤32 项、单值 ≤4096 字节、总大小 ≤16 KiB）、非法字符/UTF-8 或 NUL 返回
  `ErrInvalidHandlerDescriptor`。注册与点击解析时都会校验。
- 插件在 `Setup` 中向共享 Engine 注册 kind 解析工厂（注册在 Engine 上，因此
  interactions Router 重载或重建后仍可解析；同 kind 后注册者覆盖，适合插件重载）：

```go
err := pctx.Engine.RegisterResumableInteractionHandler("my.kind",
    func(ctx context.Context, desc engine.InteractionHandlerDescriptor) (engine.InteractionHandler, error) {
        if desc.Version != engine.InteractionHandlerDescriptorVersion {
            return nil, engine.ErrInteractionDescriptorUnsupported
        }
        // 按 desc.Params 重建最小状态；缺失/损坏持久化状态返回包装
        // engine.ErrInteractionDescriptorInvalid 的错误（按 null handler 安全拒绝），
        // 其它错误视为存储/系统故障并由 Router 传播以重试。
        return func(ic *engine.Context, value string) error {
            return ic.Reply(event.Segment{Type: event.SegmentText, Text: "ok:" + value})
        }, nil
    })
```

- 注册 token 时使用新增的 additive API：

```go
desc := engine.InteractionHandlerDescriptor{
    Version: engine.InteractionHandlerDescriptorVersion,
    Kind:    "my.kind",
    Params:  map[string]string{"machine": "confirm"},
}
token, err := c.OnInteractionChoiceResumable("approve", desc, handler, 5*time.Minute)
// 或 c.OnInteractionResumable(desc, handler, ttl)
// 低层：Router.RegisterInteraction(..., spec.HandlerDescriptor = &desc)
```

  `InteractionSpec.HandlerDescriptor` 是可选的；nil 时保持旧的进程内闭包语义。
  也可通过 `Router.RegisterResumableHandler(kind, factory)` 在单个 Router 上注册
  本地覆盖（`Router.SetFSM(mgr)` 供内建 choice 重建使用；`interaction.Options`
  支持 `Engine`/`FSM` 字段，`builtin/interactions` 会自动接线）。

- **点击解析**：进程内 token→闭包映射缺失时，Router 重读并校验记录（TTL/绑定/
  单次消费），再校验并解析描述符：
  - 描述符缺失（旧数据）、未知/未注册 kind、损坏/不支持版本、无 FSM/工厂不可用：
    返回 `OutcomeNoHandler` + `ErrNoHandler`（并 `errors.Is` 可识别
    `ErrInvalidHandlerDescriptor` / `ErrUnsupportedHandlerDescriptor` /
    `ErrHandlerKindUnregistered`），记录**不消费**，warn 日志含 handler/kind/原因；
  - 工厂返回存储/系统错误：`Route` 返回非 nil error 并释放本次平台交互 ID 去重
    claim，交由 runtime 重试/DLQ 后可在同一投递重试；成功路径的消费 CAS、单次
    `replayed`、同交互 ID `duplicate`、错用户/错会话/TTL 拒绝与重启前完全一致；
  - 描述符记录不是闭包序列化：工厂只接收 schema 校验后的 kind/params，必须自行
    校验并拒绝损坏/不匹配的持久化业务状态，不能让错误 handler 执行。
- **清理与 TTL**：token 记录与 `approval:` 等关联状态均通过 `state.WithTTL` 写入，
  过期后由后端 TTL 清理；过期点击返回 `expired`（或后端已清理时 `unknown`），不执行
  handler；审批终态记录清空敏感参数并随原 TTL 清理，墓碑裁剪时删除关联 key。
  多实例共享同一 state 后端时，跨重启续接仍要求单事件由 lease/Host 归属的一个
  活跃实例处理，不提供无租约的多节点同时执行。

## 3. 插件 API

### 3.1 直接注册回调

```go
token, err := c.OnInteractionChoice("approve", func(ic *engine.Context, value string) error {
    // ic.Event() 是点击事件；ic.Reply 回复到点击发生的会话。
    return ic.Reply(event.Segment{Type: event.SegmentText, Text: "已通过：" + value})
}, 5*time.Minute)
if err != nil {
    return err
}
return c.Emit(effect.ActionSend, effect.Message{
    Segments: []event.Segment{{Type: event.SegmentText, Text: "是否通过？"}},
    Buttons: []effect.Button{
        {ID: token, Label: "通过", Style: effect.ButtonPrimary},
    },
})
```

- `OnInteraction(handler, ttl)`：点击后 handler 收到 token 本身；
- `OnInteractionChoice(value, handler, ttl)`：点击后 handler 收到业务值；
- 两种方法都返回单次 token，默认 10 分钟有效。它们注册的是**进程内闭包**：
  重启/重载后返回 `no_handler`，不会恢复业务 handler；需要跨重启请使用
  `OnInteractionResumable`/`OnInteractionChoiceResumable` + 注册 kind 工厂（#559）。

如果当前账号没有启用 `builtin/interactions`，`OnInteraction` 返回
`engine.ErrInteractionServiceMissing`。嵌入式运行时可以自行
`engine.SetInteractionService(router)`。

### 3.2 FSM 选择（推荐）

`Router.AwaitChoice` 发送一条带按钮的选择消息，并为每个选项注册一次性
token；点击后把 FSM 会话状态推进到选项的 `Value`：

```go
tokens, err := router.AwaitChoice(c, pctx.FSM, "confirm", interaction.AwaitChoiceOptions{
    Prompt:  "请选择操作",
    Options: []interaction.Choice{
        {Value: "approve", Label: "通过", Style: effect.ButtonPrimary},
        {Value: "reject", Label: "拒绝", Style: effect.ButtonDanger},
    },
    TTL:     5 * time.Minute,
    Buttons: interaction.SupportsButtons(pctx.Services),
})
```

`AwaitChoice` 发送的选择消息带唯一提示代次（generation），每个选项 token 绑定该代次与选项下标；点击时必须在会话锁内校验当前待选记录的代次、token 与选项都匹配，否则返回 `stale` 且不修改状态。新 `AwaitChoice` 替换旧提示后撤销旧 token 记录；`ApplyTextChoice` 命中并清除待选标记后，旧按钮 token 同样因待选记录消失/代次不匹配而失效。#538

**跨重启/重载（#559）**：`AwaitChoice` 为每个选项 token 持久化 kind=`choice`、
`machine=<机名>` 的描述符，同时 FSM 会话持久化待选选项/token/generation。新进程的
`builtin/interactions` 使用同一 state 后端重新创建 Router 与 FSM Manager（或插件 reload
重建 Router）后，旧 token 点击由新 Router 按描述符重建 choice 回调并推进会话一次；
错误用户/错误会话/过期/重放/已解决提示仍按原语义拒绝且不改状态。限制：需要相同
state 后端（memory 仅单进程/测试）、已注册同名 FSM 机且 `Context.FSM` 注入 Router；
跨节点需共享 state 且由 lease 保证同一事件只在一个活跃实例执行；不编辑/删除平台
旧消息，旧 token 到达 TTL 后自然失效。历史无描述符 token 不会恢复（`no_handler`）。

`AwaitInteraction` 是单选项特例（确认按钮）。

### 3.3 文本兜底（1/2/3）

不支持按钮的平台（`Capabilities.Buttons=false`）把 `Buttons` 设为 `false`：
提示消息只发送 `1. 通过 / 2. 拒绝` 编号文本，并把同一份选项写进 FSM 会话。

在 `fsm.Definition.Handler` 中解析用户输入：

```go
value, ok, err := interaction.ApplyTextChoice(c.Context(), pctx.FSM, session, event.Content(c.Event()))
if err != nil {
    return err
}
if ok {
    return c.Reply(event.Segment{Type: event.SegmentText, Text: "已选择：" + value})
}
```

`ApplyTextChoice` 接受 `1..N`、选项 `Value` 或 `Label`（忽略大小写）；命中后
同样把会话状态推进到 `Value` 并清除待选标记。按钮与文本兜底共用同一份待选
数据，可以混用；`interaction.PendingChoices(session)` 可读取当前待选项。

### 3.4 直接使用 Router

声明依赖后可从插件上下文取得同一个 Router：

```go
router, _ := pctx.Services[plugin.ServiceInteractions].(*interaction.Router)
```

## 4. 平台回调来源

| 平台 | 出站按钮字段 | 入站提取位置 |
| --- | --- | --- |
| Discord | `components[].components[].custom_id` | 组件交互文本的第一个字段（`custom_id`） |
| Telegram | `reply_markup.inline_keyboard[].callback_data` | `callback_query.data` |
| QQ 官方 | 键盘 `action.data`（同时写入 `id`） | `data.resolved.button_data`，退回 `button_id` |
| Satori | `<button type="action" id="...">` | 事件顶层 `button.id`（写入段 Extra `button_id`） |
| 企业微信 | 模板卡片 `event_key` | `event.event_key` |

`interaction.TokenFromEvent` 先读 `Segment.Extra` 中的平台回调键
（`callback_data`/`custom_id`/`button_id`/`button_data`/`event_key`），再退回
正文第一个空白分隔字段。没有 token 的旧式按钮 ID 仍然有效：没有注册记录时
返回 `unknown`，不会阻断其它 `KindInteraction` handler。

## 5. 平台 ACK 截止时间

Discord 要求 3 秒内 ACK，企业微信要求 5 秒内响应。runtime 在 **engine 分发
之前**调用 `transport.InteractionAcker.AckInteraction`（默认 2 秒超时，
`runtime.Config.AckTimeout` 可覆盖），业务 handler 继续在 chat worker 中
异步执行。因此：

- 慢 handler 不会拖过平台截止时间；
- ACK 失败只上报 `runtime: ack interaction: ...`，不会阻断已持久化事件；
- 入站阶段已经 ACK 的适配器（Discord deferred 响应、企业微信 webhook
  HTTP 200 / 长连接回帧）实现为空操作，重复调用是幂等的。

| 平台 | ACK 时机 | `Capabilities.AckDeadline` |
| --- | --- | --- |
| Discord | webhook 写 `type=5` / gateway `InteractionRespond`（入站） | 3s |
| 企业微信 | webhook HTTP 200 / 长连接回帧（入站） | 5s |
| Telegram | `answerCallbackQuery`（可选，发送回复时） | — |
| QQ/Satori | 无强制 ACK，直接交付 | — |

## 6. 去重与结果

`interaction.Router` 以 `NativeID + DedupKey` 作为平台交互 ID 去重
（`NativeID` 是消息/交互 ID，`DedupKey` 是入口幂等键、重投不变）。同一投递的
重复事件返回 `duplicate` 并静默忽略；同一条消息上的不同点击 `DedupKey` 不同，
不会被误判成重复。

`Router.Route` 的 `Outcome`：

| Outcome | 含义 | 是否执行 handler |
| --- | --- | --- |
| `handled` | 成功 | 是 |
| `failed` | handler 返回错误（错误同时上报引擎） | 是 |
| `unknown` | token 从未注册 | 否 |
| `expired` | 已过期 | 否 |
| `wrong_user` | 点击者不匹配 | 否 |
| `wrong_chat` | 点击会话不匹配 | 否 |
| `replayed` | 单次 token 已消费 | 否 |
| `duplicate` | 平台交互 ID 重复投递 | 否 |
| `no_handler` | 记录有效但当前进程无可用 handler（旧记录无描述符、未知/未注册 kind、描述符损坏、插件未加载/已停用） | 否（不消费记录） |
| `stale` | `AwaitChoice` 提示已解决/被替换或待选数据失效（`ErrChoiceStale`） | 否（状态不变） |
| `no_token` | 事件中没有回调 ID（如斜杠命令） | 否 |

`builtin/interactions` 对未知/过期/错用户/错会话/重放只记录 `debug` 日志并返回
`nil`，不会 Enter Block 或中断其它 handler；`no_handler` 记录 `warn`（含 token、
注册 handler ID、描述符 kind 与拒绝原因），便于发现未加载插件/未知 kind/损坏描述符。
`Router` 自身也会对无可用持久化 handler 记录 warn 日志；这两类拒绝不返回 error，
不会触发 runtime 重试/DLQ；工厂的存储/系统错误才返回 error 并释放交互 ID claim。

### 存储错误与重试（#385 / #234 / #235）

- 只有上述业务域拒绝（`unknown/expired/wrong_user/wrong_chat/replayed/no_handler/no_token/stale`）
  以及重复投递属于非 error 结果；`registry.Get`/`registry.Consume` 的存储后端错误
  以及可恢复 handler 工厂返回的存储/系统错误（非 `ErrInvalidHandlerDescriptor`/
  `ErrUnsupportedHandlerDescriptor`/`ErrHandlerKindUnregistered`/`ErrNoHandler` 领域错误）
  必须包装为 `Route` 的非 nil error，由 runtime 重试或进入 DLQ，不能被当作
  `unknown` 静默提交事件。
- 暂态存储失败（包括 `Get` 与 `Consume` 的 CAS 失败）会释放本次平台交互 ID 的
  去重 claim，后端恢复后同一投递重试可以正常命中 handler；一旦消费成功或明确
  拒绝，claim 保留，同交互 ID 的重复投递返回 `duplicate`，single-use token 换新
  交互 ID 重放返回 `replayed`。
- **交互可恢复性（#559）**：正常 drain/滚动升级中，`builtin/interactions` 的持久化
  `AwaitChoice` 与 `builtin/ai` 审批请求由新 owner 按 state 中 schema 版本化描述符恢复；
  要求共享持久 state 后端且对应插件/FSM 机已加载；普通 `OnInteraction` 闭包、无描述符旧
  token 与未注册 kind 仍按 `no_handler` 安全拒绝。详见
  [交互回调与按钮路由](./INTERACTIONS.md) 与 [AI 运维](./AI.md)。
- handler 在记录已被消费后返回错误时，`Route` 返回 `OutcomeFailed` 与非 nil error，
  不会回滚已消费 token；同一交互 ID 重投仍按 `duplicate` 去重，不会重复执行
  handler。`builtin/interactions` 会把 handler/存储 error 向上传播给 runtime。

## 7. 运维提示

- token 记录随按钮数量增长；单次 token 在成功后不再命中的记录由后端 TTL 自动清理
  （`state.WithTTL`）。多击 token 请显式设置较短的 TTL。可恢复审批的
  `approval:<request_key>` 状态与 token 使用同一 TTL；终态清空参数/基础事件，过期由
  后端 TTL 清理。启用 `secrets.encryption` 时 state 中的 token 描述符与待审批状态
  与其他账号状态一样加密落盘；待审批工具参数在审批处理前会存在于 state 中，仅在
  终态/取消/过期时清空。
- 排查“按钮点了没反应”：先看 `interactions` 插件的日志 `outcome` 与 `kind`；
  `no_handler` 表示旧数据没有描述符、kind 未注册（对应插件未加载/被停用）或描述符
  损坏/版本不支持；`unknown` 表示按钮来自更早的版本或其它账号/记录已过期清理。
- QQ WS 模式默认 intents 包含 `INTERACTION`（`1<<26`，默认掩码 `1191182339`），
  回调按钮（type=11）依赖该 intent；此前默认遗漏会导致客户端提示“请求第三方失败”
  且收不到 `INTERACTION_CREATE`。若账号缺少 `INTERACTION` 权限，gateway 会以
  4014 关闭连接并返回含 `qq.intents`/`1<<26` 的可操作错误；在 `qq.intents` 显式
  去掉该位（例如 `1124073475`）即可连接，但该账号的回调按钮不可用。WS + `1<<26`
  可避免旧 webhook 回调投递延迟造成的“请求第三方失败”现象。
- QQ 消息按钮只支持 Markdown 消息：纯文本+按钮会自动升级为 `msg_type=2` 的
  `markdown.content` + `keyboard`；卡片/富媒体/ARK/流式+按钮在发送前返回
  `transport.ErrNotSupported`，不会再出现 HTTP 200 但按钮静默消失。
- 进程重启/滚动升级时：`AwaitChoice` 与 `builtin/ai` 审批（以及通过描述符 API 注册的
  插件流程）会在新实例中恢复处理，前提是 state 后端持久化一致且对应插件/FSM 机已加载；
  普通 `OnInteraction`/`OnInteractionChoice` 闭包与未注册 kind 仍按 `no_handler` 安全
  拒绝，按钮可点击但不会执行旧闭包。跨节点不强求同一进程，仍由 lease/drain 保证单
  活跃 owner；不提供任意闭包序列化、消息编辑/删除或跨后端无状态恢复。
