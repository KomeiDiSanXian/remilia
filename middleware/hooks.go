package middleware

// hooks.go 提供弹性中间件的回调保护与公共事件字段。
//
// 所有 hooks 都不包含用户/会话/消息内容等高基数或敏感标签，调用方可以把它们
// 映射到有界基数的 Prometheus 计数器/直方图或审计日志。回调 panic 被隔离，
// 不影响 handler 的控制流与返回错误。

func invokeHook(fn func()) {
	if fn == nil {
		return
	}
	defer func() { _ = recover() }()
	fn()
}
