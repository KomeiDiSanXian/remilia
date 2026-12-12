# v2 Cookbook

> **状态：当前**（适用：framework v2.0.0 / distribution remilia-v2.0.0；最后验证：2026-12-13）

每条配方都是 v2 API 的最小片段；代码片段是示意，不保证单独编译。完整可运行插件见 `builtin/`。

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

## 6. 读取插件配置

```go
greeting := "hello"
if v, ok := pctx.Config["greeting"].(string); ok && v != "" {
    greeting = v
}
```

配置键是 `plugins.<manifest-name>`；没有 typed schema（#180）。类型断言失败时用默认值。

## 7. 发一条带按钮/卡片的回复

```go
return c.Emit(effect.ActionSend, effect.Message{
    Segments: []event.Segment{{Type: event.SegmentText, Text: "请选择"}},
    Buttons: []effect.Button{
        {ID: "yes", Label: "是", Style: effect.ButtonPrimary},
        {ID: "no", Label: "否"},
    },
})
```

不支持的平台会降级；按钮回调路由仍是 #235（计划中），当前需要自行处理 `KindInteraction`。

## 相关

- [v2 插件开发指南](../v2/plugin-development.md)
- [v2 插件 API 参考](../v2/plugin-api.md)
- [v2 命令系统](../v2/command-system.md)
- [v2 内置插件](../v2/builtin-plugins.md)
