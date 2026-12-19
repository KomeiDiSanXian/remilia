# 交互回调与按钮路由（#235）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）

本文说明 v2 的按钮回调 token 生命周期、绑定规则、平台 ACK 截止时间，以及插件
如何发送按钮并在点击后恢复业务值，不必解析原始文本。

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
5. **重启**：记录在持久化后端（file/sqlite/redis）里，重启后未知、过期、
   重放、错用户的点击仍然被确定性拒绝。**handler 闭包是进程内的**，重启后
   已存在 token 的点击返回 `ErrNoHandler`，并且不会被误消费；需要跨重启续接
   的流程请把状态放进 `fsm` 会话（`AwaitChoice` 已这样做）。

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
- 两种方法都返回单次 token，默认 10 分钟有效。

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
| `no_handler` | 记录有效但当前进程无闭包（重启） | 否（不消费记录） |
| `stale` | `AwaitChoice` 提示已解决/被替换或待选数据失效（`ErrChoiceStale`） | 否（状态不变） |
| `no_token` | 事件中没有回调 ID（如斜杠命令） | 否 |

`builtin/interactions` 对未知/过期/错用户/重放只记录 `debug` 日志并返回
`nil`，不会 Enter Block 或中断其它 handler；`no_handler` 记录 `warn`，便于
发现重启后仍在使用的旧按钮。

### 存储错误与重试（#385 / #234 / #235）

- 只有上述业务域拒绝（`unknown/expired/wrong_user/wrong_chat/replayed/no_handler/no_token`）
  以及重复投递属于非 error 结果；`registry.Get`/`registry.Consume` 的存储后端错误
  必须原样包装为 `Route` 的非 nil error，由 runtime 重试或进入 DLQ，不能被当作
  `unknown` 静默提交事件。
- 暂态存储失败（包括 `Get` 与 `Consume` 的 CAS 失败）会释放本次平台交互 ID 的
  去重 claim，后端恢复后同一投递重试可以正常命中 handler；一旦消费成功或明确
  拒绝，claim 保留，同交互 ID 的重复投递返回 `duplicate`，single-use token 换新
  交互 ID 重放返回 `replayed`。
- handler 在记录已被消费后返回错误时，`Route` 返回 `OutcomeFailed` 与非 nil error，
  不会回滚已消费 token；同一交互 ID 重投仍按 `duplicate` 去重，不会重复执行
  handler。`builtin/interactions` 会把 handler/存储 error 向上传播给 runtime。

## 7. 运维提示

- token 记录会随按钮数量增长；单次 token 在成功后不再命中，记录由后端 TTL
  自动清理。多击 token 请显式设置较短的 TTL。
- 排查“按钮点了没反应”：先看 `interactions` 插件的日志 `outcome`；
  `no_handler` 通常表示进程重启过，`unknown` 表示按钮来自更早的版本或其它
  账号。
- 进程重启/滚动升级期间，旧进程创建的 token 在新进程里是 `no_handler`；
  消息中的按钮仍可点击，但需要插件重新注册才能恢复业务处理。
