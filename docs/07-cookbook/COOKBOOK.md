# v2 Cookbook

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）

每条配方都是 v2 API 的最小片段；代码片段是示意/伪代码，不保证单独编译。完整可运行插件见 `builtin/`。

## 1. 注册带参数与 flag 的命令

```go
eng.OnDefinition(event.KindGroupMessage, command.Definition{
    Name:    "echo",
    Usage:   "/echo [--upper] <text>",
    Summary: "回显文本",
}).Handle(func(c *engine.Context) error {
    args := c.Args()
    if len(args) == 0 {
        return c.Reply(event.Segment{Type: event.SegmentText, Text: "usage: /echo <text>"})
    }
    text := strings.Join(args, " ")
    if c.BoolFlag("upper") {
        text = strings.ToUpper(text)
    }
    return c.Reply(event.Segment{Type: event.SegmentText, Text: text})
})
```

`Args` 已去掉 flag；`--upper` 会进入 `BoolFlag`。需要子命令时用 `c.Invocation().Sub`。

## 2. 定时任务

```go
pctx.Scheduler.Every("heartbeat", time.Minute, func(ctx context.Context) error {
    return sendText(ctx, pctx.Emitter, *pctx.Account, chat, "heartbeat")
})

func sendText(ctx context.Context, em effect.Emitter, account identity.AccountRef, chat event.Chat, text string) error {
    now := time.Now()
    return em.Emit(ctx, effect.Effect{
        ID:       "sched-" + strconv.FormatInt(now.UnixNano(), 10),
        DedupKey: "sched:" + chat.ID + ":" + strconv.FormatInt(now.Unix(), 10),
        ShardKey: effect.MakeShardKey(account, chat.ID),
        Action:   effect.ActionSend,
        Chat:     chat,
        Message: effect.Message{Segments: []event.Segment{
            {Type: event.SegmentText, Text: text},
        }},
    })
}
```

直接构造 `Effect` 时必须填 `ID`、`DedupKey`、`ShardKey`、`Action`、`Chat.ID`；handler 内优先用 `engine.Context.Reply/Emit`。

## 3. 读写账号状态

```go
key := "note:" + c.Event().Sender.ID
if err := pctx.State.Put(c.Context(), "notes", key, []byte(text)); err != nil {
    return err
}

raw, err := pctx.State.Get(c.Context(), "notes", key)
if err == nil {
    // raw 是 []byte
}
```

`pctx.State` 已按账号隔离；`namespace` 自己约定。持久化后端用 `state.backend: sqlite`（单机）或 `redis`（HA）。

## 4. 命令去重中间件

```go
eng.Use(middleware.Dedup(pctx.State, 10*time.Minute))
```

`Dedup(store, ttl, opts...)` 基于 `state.Store`；需要自定义 namespace 时用 `middleware.WithDedupNamespace("my-plugin")`。

## 5. 多步会话（FSM）

```go
pctx.FSM.Register(fsm.Definition{
    Name:    "signup",
    Initial: "name",
    TTL:     10 * time.Minute,
    Handler: func(c *engine.Context, s *fsm.Session) error {
        var text string
        for _, seg := range c.Event().Segments {
            if seg.Type == event.SegmentText {
                text += seg.Text
            }
        }
        switch s.State {
        case "name":
            s.Set("name", strings.TrimSpace(text))
            s.State = "confirm"
        case "confirm":
            s.State = "done"
        }
        return pctx.FSM.Save(c.Context(), s)
    },
})

eng.OnCommand(event.KindGroupMessage, "signup").Handle(func(c *engine.Context) error {
    if _, err := pctx.FSM.Begin(c.Context(), c, "signup"); err != nil {
        return err
    }
    return c.Reply(event.Segment{Type: event.SegmentText, Text: "请输入名字"})
})
```

Host 负责 FSM 与 Engine 的 `Attach`；插件只注册 `Definition`。`Save` 会刷新 TTL。

会话过期统一按 Manager 时钟（`Manager.SetClock` 可注入虚拟时钟）判定：当
`UpdatedAt + Definition.TTL <= now` 时，`Get`/`Load`/`Reload`/`activeSession` 返回
`state.ErrNotFound`，`AllSessions` 不列出，`Cancel` 返回 false；即使底层 store 因时钟差异、
TTL 延迟驱逐或后端保留策略仍保留原始记录，也不会返回或缓存过期会话。`UpdatedAt` 为零的
兼容旧记录按未过期处理；`Begin` 可在过期残留记录上创建新代数会话，`End` 墓碑与代数 fencing
语义保持不变。

## 6. 读取插件配置（ConfigSchema）

在 `Descriptor.ConfigSchema` 声明字段后，Host 在 `Setup` 之前校验未知键/类型/必填并填入默认值（`plugin.ValidateConfig`，`--check` 复用）：

```go
Descriptor{
    Manifest: plugin.Manifest{/* ... */},
    ConfigSchema: []plugin.ConfigField{
        {Key: "greeting", Type: plugin.ConfigTypeString, Default: "hello"},
        {Key: "limit", Type: plugin.ConfigTypeInt, Default: 10},
    },
    Setup: func(pctx *plugin.Context) (any, error) {
        greeting, _ := pctx.Config["greeting"].(string)
        limit, _ := pctx.Config["limit"].(int)
        _, _ = greeting, limit
        return &Plugin{}, nil
    },
}
```

配置键是 `plugins.<manifest-name>`；`plugins.<name>.enabled` 是保留键。未声明 `ConfigSchema` 的旧插件保持原始透传，类型断言失败时仍需回退默认值。详见 [v2 插件开发指南](../v2/plugin-development.md)。

## 7. 发一条带按钮/卡片的回复并接收点击

```go
token, err := c.OnInteractionChoice("yes", func(ic *engine.Context, value string) error {
    return ic.Reply(event.Segment{Type: event.SegmentText, Text: "已选择：" + value})
}, 5*time.Minute)
if err != nil {
    return err
}
return c.Emit(effect.ActionSend, effect.Message{
    Segments: []event.Segment{{Type: event.SegmentText, Text: "请选择"}},
    Buttons: []effect.Button{
        {ID: token, Label: "是", Style: effect.ButtonPrimary},
    },
})
```

`OnInteractionChoice` 返回一次性 token（默认 10 分钟），点击后框架按 token
校验会话/用户/TTL 并把业务值交给 handler。多步选择用
`interaction.AwaitChoice` 直接写回 FSM 会话，不支持按钮的平台用
`Buttons: false` 发送 `1/2/3` 文本兜底并由 `interaction.ApplyTextChoice` 解析。
完整生命周期、ACK 截止时间与错误语义见
[交互回调与按钮路由](../04-operations/INTERACTIONS.md)。

不支持的平台会降级；`builtin/interactions` 必须启用，否则
`OnInteraction` 返回 `engine.ErrInteractionServiceMissing`。

## 相关

- [v2 插件开发指南](../v2/plugin-development.md)
- [v2 插件 API 参考](../v2/plugin-api.md)
- [v2 命令系统](../v2/command-system.md)
- [v2 内置插件](../v2/builtin-plugins.md)
