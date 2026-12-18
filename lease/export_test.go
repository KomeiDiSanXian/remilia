package lease

import "time"

// NewMemoryWithClockForTest 暴露内部时钟注入给外部契约测试包使用（#397）。
// 仅存在于测试构建，不改变生产 API。
func NewMemoryWithClockForTest(now func() time.Time) *Memory {
	return newMemoryWithClock(now)
}
