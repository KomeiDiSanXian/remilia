# 出站流式消息模型（#184）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18；实现 #184）
> 已实现企业微信长连接流式回复；其他平台通过
> `transport.Capabilities.Stream` 逐个 opt-in。

## 目标

v1 企业微信有 `StreamReply`，v2 的 `effect.Message` 没有流式字段，长 AI
回复只能整段发送。本设计补一个平台无关的出站流式模型，并让 outbox/DLQ、
顺序与去重语义保持不变。

## 模型

```go
type StreamSpec struct {
    ID    string `json:"id"`          // 流标识，同一事件内唯一
    Seq   int    `json:"seq"`         // 从 0 开始，严格递增
    Final bool   `json:"final,omitzero"` // 最后一片
}

type Message struct {
    // ...
    Stream *StreamSpec `json:"stream,omitempty"`
}
```

- 正文仍在 `Message.Segments`（文本段）或 `Markdown` 中，不新增平台 wire
  类型；`effect` 包不依赖任何适配器。
- **正文是累计快照，不是增量**：`Seq=2` 的分片包含 `Seq=0`、`1` 的全部正文。
  企业微信 `stream.content` 本身就是全量内容；快照语义让丢中间帧、乱序、
  降级只发 Final 时仍能得到完整消息。handler 自己维护累计字符串：

```go
var b strings.Builder
for i, delta := range deltas {
    b.WriteString(delta)
    final := i == len(deltas)-1
    if err := ctx.Stream("answer", i, final, b.String()); err != nil {
        return err
    }
}
```

`engine.Context.Stream` / `StreamTo` 产出 `ActionSend` 效果，`DedupKey` 由
`effect.MakeStreamDedupKey(event, handler, streamID, seq)` 生成。它**不含
ordinal**：同一 handler 重复产出同一 `(stream, seq)` 是同一个效果，outbox
只接受一次；修正内容要使用新的 seq。

## 顺序

1. 同一会话的流式效果与普通效果共享 `MakeShardKey` 分片，outbox 对同一
   shard 严格 FIFO，因此正常路径按入队顺序发送（反复重试会占用队首，但不会
   越过后续效果）。
2. 企业微信适配器在 `Send` 阶段按 `(chat, stream.id)` 维护乱序缓冲：
   - 首个观察到的分片直接发送，其 seq 成为基线；
   - `seq == last+1` 直接发送并连续冲刷缓存；
   - `seq > last+1` 缓存，等待缺口；
   - 缓存超过 `maxStreamPending`、等待超过 `streamReorderTTL`、或 Final
     到达时，按 seq 升序尽量冲刷，避免一条流永远停在中途。

## 去重

- **outbox**：`(stream, seq)` 的 DedupKey 稳定，重复入队返回成功但不再次
  发送；24h 去重窗口与现有行为一致（`DoneRetention`）。
- **适配器**：`seq <= 已发送序号` 的分片直接忽略；Final 之后在
  `streamDoneTTL`（10 分钟）内忽略同一 stream 的所有分片，防止 outbox 重试
  对已结束的流再次 `finish=true`。
- 适配器状态是**进程内**的；进程重启后会丢失 seq 去重，重放可能再次刷新
  同一气泡。企业微信的同 id 全量刷新是幂等的，因此最坏情况是重复 finish，
  由平台拒绝；这是 at-least-once 的已知边界。

## 终结与失败

- `Final=true` 表示最后一片。handler **必须**始终产出 Final；否则：
  - 支持流式的平台会留下一个未 finish 的气泡（企业微信 10 分钟后过期）；
  - 不支持流式的平台按降级策略不会发送任何内容。
- 企业微信每帧都等待平台回执（`errcode=0`）。失败返回 error，由 outbox
  按现有策略重试；`MaxAttempts` 用尽后进 DLQ，但同一 shard 的后续分片
  （包括 Final）继续发送。回归测试
  `TestOutboxStreamFinalAfterMiddleFailure` 锁定该行为。
- `ErrReplyWindowExpired` 语义不变：流式同样需要被动回复 ticket，过期后
  按 `reply_policy` 处理；主动推送（`aibot_send_msg`）不支持流式。

## 降级策略（其他平台 opt-in）

`transport.Capabilities.Stream` 默认为 false。发送管线（`runtime.Emit` 的
直发路径与各账号 outbox 的 `Send`）在 `Encode` 前调用：

```go
e, ok := transport.StreamFallback(transport.CapabilitiesOf(sink), e)
if !ok {
    return nil // 非 Final 分片按成功丢弃：不重试、不进 DLQ
}
```

- `Stream=true`：效果原样交给适配器；
- `Stream=false`：丢弃非 Final 分片；Final 分片清除 `Message.Stream` 后
  作为普通消息发送，正文就是完整快照。

因此其他平台不需要改任何代码即可“最后收到一条完整消息”；想真正流式时，
实现 `Message.Stream` 的 Encode 并在 `Capabilities()` 里声明 `Stream=true`
即可（Discord 编辑消息、Telegram `editMessageText` 等都可后续接入）。

## 企业微信实现

### 长连接（`transport/wechat`）

- `aibot_respond_msg` + `msgtype=stream`：

```json
{"msgtype":"stream","stream":{"id":"stream-…","finish":false,"content":"累计正文"}}
```

- `stream.id` 由 `sha256(account + chat + req_id + 逻辑 ID)` 派生，同一事件
  重试复用同一个 id，不同事件/会话/逻辑流不会串气泡。
- `Final` 映射 `finish=true`；中间帧 `finish=false` 原位刷新。
- 企业微信要求首次推送后 10 分钟内 finish，适配器的空闲状态回收也使用
  10 分钟。
- 快照超过 20480 字节（`Capabilities.MaxTextBytes`）时保留最新尾部，并按
  UTF-8 边界截断；流式与媒体、按钮互斥。
- 每帧等待回执；同一 `stream.id` 的全量刷新幂等，重试不会重复气泡。

### webhook 模式

webhook 只能被动回复一次，没有主动刷新通道，因此 `Capabilities.Stream =
false`。非 Final 分片由统一降级丢弃；Final 作为普通 `markdown` 消息发送
完整快照。适配器自身也兜底处理（`stream_drop` 头），即使绕过统一降级直接
调用 `Encode`/`Send` 也不会刷屏。

## 测试

| 关注点 | 测试 |
|---|---|
| 效果模型 JSON / 校验 / 去重键 | `TestMessageStreamJSON`、`TestValidateStreamSpec`、`TestMakeStreamDedupKey` |
| 跨平台降级 | `TestStreamFallback`、`TestCapabilitiesOf` |
| handler API 与键稳定性 | `TestContextStreamEmitsSnapshots`、`TestContextStreamValidation`、`TestContextStreamToUsesTargetChat` |
| 能力声明 | `TestWechatStreamCapability` |
| 长连接编码（首片/刷新/终结、id 复用） | `TestEncodeStreamFrames` |
| webhook Final-only | `TestWebhookStreamFinalOnly` |
| 乱序 + 重复 | `TestWechatStreamOutOfOrderAndDedup` |
| Final 不等待缺口 | `TestWechatStreamFinalFlushesGap` |
| 超长快照 | `TestClampStreamContent` |
| outbox 顺序/去重/中间失败 | `TestOutboxStreamOrderingAndDedup`、`TestOutboxStreamFinalAfterMiddleFailure` |

## 已知限制

- 适配器去重/乱序状态只在进程内；跨重启不保证不重复 finish。
- 企业微信流式不支持媒体与按钮；需要图文混合时请用 Final 后的普通消息。
- 20480 字节以上的快照只展示最新一段；超长回复建议在 Final 后补发普通消息
  或自行分多条流。
- 统一降级在 `runtime`/`internal/app` 的发送管线中执行；绕过 outbox 直接
  调用适配器 `Encode` 的调用方需自行调用 `transport.StreamFallback`。
