package nativedev

import (
	"sync"
	"time"
)

// SourceWatcher 是 dev 的源码/配置变化信号源；Changes 发出信号后由 Session
// 重新计算文件指纹并决定是否重建/重启。
type SourceWatcher interface {
	Changes() <-chan struct{}
	Close() error
}

// PollingWatcher 是默认的轮询文件 watcher。
type PollingWatcher struct {
	interval    time.Duration
	fingerprint func() (string, error)
	changes     chan struct{}
	stop        chan struct{}
	done        chan struct{}
	closeOnce   sync.Once
}

// NewPollingWatcher 创建轮询 watcher；interval <=0 使用 250ms。
func NewPollingWatcher(interval time.Duration, fingerprint func() (string, error)) *PollingWatcher {
	if interval <= 0 {
		interval = 250 * time.Millisecond
	}
	w := &PollingWatcher{
		interval:    interval,
		fingerprint: fingerprint,
		changes:     make(chan struct{}, 1),
		stop:        make(chan struct{}),
		done:        make(chan struct{}),
	}
	go w.run()
	return w
}

func (w *PollingWatcher) run() {
	defer close(w.done)
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	last, err := w.fingerprint()
	if err != nil {
		last = ""
	}
	for {
		select {
		case <-w.stop:
			return
		case <-ticker.C:
			current, err := w.fingerprint()
			if err != nil {
				current = ""
			}
			if current == last {
				continue
			}
			last = current
			select {
			case w.changes <- struct{}{}:
			default:
			}
		}
	}
}

// Changes 返回变化信号 channel。
func (w *PollingWatcher) Changes() <-chan struct{} { return w.changes }

// Close 停止轮询并等待 goroutine 退出；可重复调用。
func (w *PollingWatcher) Close() error {
	w.closeOnce.Do(func() { close(w.stop) })
	<-w.done
	return nil
}
