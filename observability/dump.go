package observability

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"sync"
	"syscall"
	"time"
)

// DumpConfig 是 coredump hook 配置。
type DumpConfig struct {
	// Dir 是 dump 输出目录；必须显式配置，避免默认写满磁盘。
	Dir string
}

// Dump 把 goroutine 栈和 heap profile 写入 dir，返回生成的文件路径。
//
// 不产生 core 文件，也不依赖 cgo：goroutine dump 是文本，heap 是
// runtime/pprof 的 protobuf profile，可直接用 go tool pprof 分析。
func Dump(dir string) ([]string, error) {
	if dir == "" {
		return nil, errors.New("observability: coredump dir is required")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("observability: create coredump dir: %w", err)
	}
	stamp := time.Now().UTC().Format("20060102T150405.000000000Z")

	stackPath := filepath.Join(dir, "goroutine-"+stamp+".txt")
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	for n == len(buf) {
		buf = make([]byte, 2*len(buf))
		n = runtime.Stack(buf, true)
	}
	if err := os.WriteFile(stackPath, buf[:n], 0o600); err != nil {
		return nil, fmt.Errorf("observability: write goroutine dump: %w", err)
	}

	heapPath := filepath.Join(dir, "heap-"+stamp+".pprof")
	f, err := os.OpenFile(heapPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("observability: create heap dump: %w", err)
	}
	if err := pprof.Lookup("heap").WriteTo(f, 0); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("observability: write heap dump: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("observability: close heap dump: %w", err)
	}
	return []string{stackPath, heapPath}, nil
}

// DumpOnSignal 在收到 SIGQUIT/SIGABRT 时写出一份 dump，返回停止函数。
//
// 说明：
//   - 仅建议在排障时开启；捕获 SIGQUIT 会覆盖 Go runtime 默认的
//     "打印栈并退出" 行为，进程在 dump 后继续运行。
//   - Windows 只支持 os.Interrupt，SIGQUIT/SIGABRT 不会被投递，hook 实际
//     不会触发；这是平台限制，不额外引入 build tag。
func DumpOnSignal(ctx context.Context, cfg DumpConfig, onDump func([]string), onError func(error)) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg.Dir == "" {
		return nil, errors.New("observability: coredump dir is required")
	}
	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		return nil, fmt.Errorf("observability: create coredump dir: %w", err)
	}
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGQUIT, syscall.SIGABRT)
	stop := make(chan struct{})
	var once sync.Once
	go runDumpLoop(ctx, cfg.Dir, ch, stop, onDump, onError)
	return func() {
		once.Do(func() {
			signal.Stop(ch)
			close(stop)
		})
	}, nil
}

// runDumpLoop 是 DumpOnSignal 的信号处理循环；独立成参数化函数便于测试注入
// 可控的信号 channel 并确定性验证 dump 写文件、错误回调与退出路径。
func runDumpLoop(
	ctx context.Context,
	dir string,
	signals <-chan os.Signal,
	stop <-chan struct{},
	onDump func([]string),
	onError func(error),
) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-signals:
			paths, err := Dump(dir)
			if err != nil {
				if onError != nil {
					onError(err)
				}
				continue
			}
			if onDump != nil {
				onDump(paths)
			}
		}
	}
}
