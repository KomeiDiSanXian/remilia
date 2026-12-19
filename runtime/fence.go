package runtime

import "sync"

// LeaseFence 是账号租约所有权/epoch 的并发安全视图，同时满足 scheduler.Ownership
// 的窄接口（Owner/Epoch/Owned），供 scheduler/job 做 cluster-singleton fencing（#431）。
//
// 零值可用：owner 空、epoch 0、owned=false。
type LeaseFence struct {
	mu    sync.RWMutex
	owner string
	epoch uint64
	owned bool
}

// NewLeaseFence 创建初始未持有的 fencing 视图。
func NewLeaseFence() *LeaseFence { return &LeaseFence{} }

// SetLease 在租约获取/接管成功后设置 owner、epoch 并标记 owned。
func (f *LeaseFence) SetLease(owner string, epoch uint64) {
	if f == nil {
		return
	}
	f.mu.Lock()
	f.owner = owner
	f.epoch = epoch
	f.owned = true
	f.mu.Unlock()
}

// SetEpoch 仅更新 epoch（兼容旧 SetEpoch 调用；不改变 owned）。
func (f *LeaseFence) SetEpoch(epoch uint64) {
	if f == nil {
		return
	}
	f.mu.Lock()
	f.epoch = epoch
	f.mu.Unlock()
}

// SetOwned 设置是否仍持有租约；lease 丢失/self-fence/drain 后置 false。
func (f *LeaseFence) SetOwned(owned bool) {
	if f == nil {
		return
	}
	f.mu.Lock()
	f.owned = owned
	f.mu.Unlock()
}

// Owner 返回当前 owner 标识。
func (f *LeaseFence) Owner() string {
	if f == nil {
		return ""
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.owner
}

// Epoch 返回当前 fencing epoch。
func (f *LeaseFence) Epoch() uint64 {
	if f == nil {
		return 0
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.epoch
}

// Owned 报告当前是否持有租约。
func (f *LeaseFence) Owned() bool {
	if f == nil {
		return true
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.owned
}
