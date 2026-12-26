package plugin

import "github.com/KomeiDiSanXian/remilia/v2/internal/logbuf"

// LogBuffer 是暴露给插件的公开日志环形缓冲视图。
//
// 实现必须并发安全；账号 scope Host 传入的官方实现只包含当前账号的日志。
// 外部嵌入方可使用 NewLogBuffer 创建，或自行实现该接口以注入自定义日志缓冲。
type LogBuffer interface {
	Write(p []byte) (int, error)
	Tail(n int) []string
	Len() int
	Cap() int
	Subscribe(buffer int) (<-chan string, func())
}

// NewLogBuffer 创建容量为 capacity 的公开日志环形缓冲实现。
func NewLogBuffer(capacity int) LogBuffer {
	return logbuf.New(capacity)
}
