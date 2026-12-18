package lease_test

import (
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/lease/leasetest"
)

type memoryTestBackend struct {
	mu  sync.Mutex
	now time.Time
	m   *lease.Memory
}

func newMemoryTestBackend(t *testing.T) *memoryTestBackend {
	t.Helper()
	b := &memoryTestBackend{now: time.Unix(1700000000, 0)}
	b.m = lease.NewMemoryWithClockForTest(b.Now)
	t.Cleanup(b.m.Close)
	return b
}

func (b *memoryTestBackend) Open(*testing.T, string) lease.Assigner { return b.m }

func (b *memoryTestBackend) Expire(*testing.T, string) {
	b.Advance(24 * time.Hour)
}

func (b *memoryTestBackend) Now() time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.now
}

func (b *memoryTestBackend) Advance(d time.Duration) {
	b.mu.Lock()
	b.now = b.now.Add(d)
	b.mu.Unlock()
}

// TestMemoryLeaseContract 运行跨后端契约套件，覆盖 memory 后端的
// acquire/renew/release/epoch、过期接管、校验、取消、并发单赢家与 Watch 契约（#397）。
func TestMemoryLeaseContract(t *testing.T) {
	leasetest.Run(t, leasetest.Suite{
		New:                    func(t *testing.T) leasetest.Backend { return newMemoryTestBackend(t) },
		SupportsExpiryTakeover: true,
		WatchEvents:            true,
		WatchClosesOnCancel:    false,
	})
}
