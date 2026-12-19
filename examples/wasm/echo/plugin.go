package main

import "github.com/KomeiDiSanXian/remilia/v2/plugin/wasm/sdk"

// guestModule 声明 guest 的行为：handle 时先读取经过 ConfigSchema 校验的配置，
// 再向账号/插件隔离的 state 写入 last_event=ping，最后返回一条 send 文本效果。
// 能力未授予时宿主会返回 capability_denied，fixture 可通过覆盖 capabilities 验证。
func guestModule() sdk.Module {
	return sdk.Module{
		Name: "echo",
		HostCalls: []sdk.HostCall{
			sdk.ConfigCall(),
			sdk.StatePut("echo", "last_event", "ping"),
		},
		Effects: []sdk.Effect{
			sdk.TextEffect("pong"),
		},
	}
}
