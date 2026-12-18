// Package leaktest 提供测试用的 goroutine 泄漏断言。
//
// 测试必须在开头调用 Check，使它的 t.Cleanup 最先注册、最后执行（LIFO），
// 从而在 Stop/Close/cancel 等清理完成后检查 goroutine 是否已回到基线。
package leaktest

import (
	"runtime"
	"strings"
	"testing"
	"time"
)

// safetyDeadline 只是给已收到停止信号的 goroutine 留出调度退出的宽裕上限，
// 不能作为正确性同步手段；测试本身仍需通过 Close/Stop/cancel/Wait 确定性收尾。
const safetyDeadline = 3 * time.Second

// Check 记录当前 goroutine 数量并注册清理断言。
//
// 清理阶段允许在 safetyDeadline 内重试，仅吸收已退出 goroutine 的调度延迟；
// 超过基线仍未退出即判定泄漏并输出当前 goroutine 栈。
func Check(t testing.TB) {
	t.Helper()
	baseline := liveGoroutines()
	t.Cleanup(func() {
		deadline := time.Now().Add(safetyDeadline)
		for {
			current, stacks := snapshot()
			if current <= baseline {
				return
			}
			if !time.Now().Before(deadline) {
				t.Errorf("goroutine leak: baseline=%d current=%d\n%s", baseline, current, stacks)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
}

// snapshot 返回过滤运行库单例后的 goroutine 数和原始栈文本。
//
// os/signal 的 signal_recv/loop 是进程级单例，首次 signal.Notify 后不会退出，
// 不属于被测代码泄漏；其余 goroutine 均计入。
func snapshot() (int, string) {
	buf := make([]byte, 1<<16)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			raw := string(buf[:n])
			return liveGoroutinesFrom(raw), raw
		}
		buf = make([]byte, len(buf)*2)
	}
}

func liveGoroutines() int {
	count, _ := snapshot()
	return count
}

func liveGoroutinesFrom(stacks string) int {
	count := 0
	for block := range strings.SplitSeq(stacks, "\n\n") {
		if !strings.HasPrefix(block, "goroutine ") {
			continue
		}
		if strings.Contains(block, "os/signal.signal_recv") || strings.Contains(block, "os/signal.loop") {
			continue
		}
		count++
	}
	return count
}
