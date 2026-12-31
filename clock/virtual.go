package clock

import (
	"errors"
	"sync"
	"time"
)

var (
	// ErrNegativeAdvance 表示 Advance 收到负时长。
	ErrNegativeAdvance = errors.New("clock: cannot advance virtual clock by negative duration")
	// ErrClockBackward 表示试图把虚拟时钟拨回过去。
	ErrClockBackward = errors.New("clock: cannot move virtual clock backward")
)

// Timer 是虚拟/真实定时器的统一视图。
type Timer interface {
	Chan() <-chan time.Time
	Stop() bool
	Reset(d time.Duration) bool
}

// Ticker 是虚拟/真实周期触发器的统一视图。
type Ticker interface {
	Chan() <-chan time.Time
	Stop()
}

// TimerSource 是时间与定时器来源；scheduler 等组件用它替换真实 time.Ticker。
type TimerSource interface {
	Clock
	NewTimer(d time.Duration) Timer
	NewTicker(d time.Duration) Ticker
}

// Virtual 是手动推进的虚拟时钟。
//
// 语义：
//   - Now 始终返回 UTC 时间；
//   - Advance/AdvanceTo 按 (deadline, 创建顺序) 确定性触发到期定时器；
//   - 同一 ticker 在一次 Advance 中最多收到一个 tick（通道已满或跨过多个周期时
//     合并错过 Tick），下一次 tick 仍落在原周期边界之后的第一个点，避免长跨度
//     推进或阻塞接收者造成忙循环；
//   - 虚拟时钟本身不启动 goroutine；barrier 通过定时器通道/显式回调同步；
//   - AfterFunc 回调在 Advance 内同步、按到期顺序执行，回调内不可再调用
//     Advance/AdvanceTo（避免重入死锁）。
type Virtual struct {
	advanceMu sync.Mutex

	mu      sync.Mutex
	now     time.Time
	seq     uint64
	waiters []*virtualWaiter
}

type virtualWaiter struct {
	seq      uint64
	deadline time.Time
	period   time.Duration
	ch       chan time.Time
	fn       func()
	stopped  bool
	owner    *virtualTimer
}

type virtualTimer struct {
	v  *Virtual
	ch chan time.Time
	w  *virtualWaiter
	// fn 是 AfterFunc 注册的回调；Reset 重建 waiter 时必须保留（#888）。
	fn func()
}

type virtualTicker struct {
	v  *Virtual
	ch chan time.Time
	w  *virtualWaiter
}

// NewVirtual 创建从 start 开始的虚拟时钟；零值 start 使用 Unix epoch UTC。
func NewVirtual(start time.Time) *Virtual {
	if start.IsZero() {
		start = time.Unix(0, 0)
	}
	return &Virtual{now: start.UTC()}
}

// Now 实现 Clock。
func (v *Virtual) Now() time.Time {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.now
}

// Pending 返回尚未触发/停止的定时器数量（用于泄漏与资源断言）。
func (v *Virtual) Pending() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.waiters)
}

// Advance 推进虚拟时间并同步触发到期定时器；负数返回 ErrNegativeAdvance。
func (v *Virtual) Advance(d time.Duration) error {
	if d < 0 {
		return ErrNegativeAdvance
	}
	v.advanceMu.Lock()
	defer v.advanceMu.Unlock()
	v.mu.Lock()
	target := v.now.Add(d)
	v.mu.Unlock()
	return v.advanceToLocked(target)
}

// AdvanceTo 推进到目标时间；目标早于当前时间返回 ErrClockBackward。
func (v *Virtual) AdvanceTo(target time.Time) error {
	target = target.UTC()
	v.advanceMu.Lock()
	defer v.advanceMu.Unlock()
	return v.advanceToLocked(target)
}

func (v *Virtual) advanceToLocked(target time.Time) error {
	v.mu.Lock()
	if target.Before(v.now) {
		v.mu.Unlock()
		return ErrClockBackward
	}
	for {
		w := v.earliestLocked(target)
		if w == nil {
			v.now = target
			v.mu.Unlock()
			return nil
		}
		if w.deadline.After(v.now) {
			v.now = w.deadline
		}
		now := v.now
		if w.period > 0 {
			if w.stopped {
				v.removeLocked(w)
				continue
			}
			// 通道容量为 1：慢消费者或一次大跨度推进只保留一个 tick。
			select {
			case w.ch <- now:
			default:
			}
			// 合并本次 Advance 内剩余周期，下一次 tick 对齐到原周期边界。
			next := w.deadline.Add(w.period)
			if !next.After(target) {
				steps := target.Sub(w.deadline)/w.period + 1
				next = w.deadline.Add(steps * w.period)
			}
			w.deadline = next
			continue
		}
		stopped := w.stopped
		v.removeLocked(w)
		fn := w.fn
		ch := w.ch
		owner := w.owner
		if owner != nil && owner.w == w {
			owner.w = nil
		}
		v.mu.Unlock()
		if fn != nil {
			fn()
		} else if !stopped {
			select {
			case ch <- now:
			default:
			}
		}
		v.mu.Lock()
	}
}

func (v *Virtual) earliestLocked(target time.Time) *virtualWaiter {
	var best *virtualWaiter
	for _, w := range v.waiters {
		if w.deadline.After(target) {
			continue
		}
		if best == nil || w.deadline.Before(best.deadline) ||
			(w.deadline.Equal(best.deadline) && w.seq < best.seq) {
			best = w
		}
	}
	return best
}

func (v *Virtual) removeLocked(target *virtualWaiter) {
	target.stopped = true
	for i, w := range v.waiters {
		if w == target {
			copy(v.waiters[i:], v.waiters[i+1:])
			v.waiters[len(v.waiters)-1] = nil
			v.waiters = v.waiters[:len(v.waiters)-1]
			return
		}
	}
}

func (v *Virtual) addLocked(w *virtualWaiter) {
	v.seq++
	w.seq = v.seq
	v.waiters = append(v.waiters, w)
}

// NewTimer 创建一次性定时器；d <= 0 在下次 Advance(0) 或更晚推进时到期。
func (v *Virtual) NewTimer(d time.Duration) Timer {
	if d < 0 {
		d = 0
	}
	ch := make(chan time.Time, 1)
	t := &virtualTimer{v: v, ch: ch}
	v.mu.Lock()
	v.addLocked(&virtualWaiter{
		deadline: v.now.Add(d),
		ch:       ch,
		owner:    t,
	})
	t.w = v.waiters[len(v.waiters)-1]
	v.mu.Unlock()
	return t
}

// After 返回在虚拟时间前进 d 后可读的时间通道。
func (v *Virtual) After(d time.Duration) <-chan time.Time {
	return v.NewTimer(d).Chan()
}

// AfterFunc 在虚拟时间到达后同步执行 fn；返回的 Timer 可 Stop/Reset。
func (v *Virtual) AfterFunc(d time.Duration, fn func()) Timer {
	if d < 0 {
		d = 0
	}
	ch := make(chan time.Time, 1)
	t := &virtualTimer{v: v, ch: ch, fn: fn}
	v.mu.Lock()
	v.addLocked(&virtualWaiter{
		deadline: v.now.Add(d),
		ch:       ch,
		fn:       fn,
		owner:    t,
	})
	t.w = v.waiters[len(v.waiters)-1]
	v.mu.Unlock()
	return t
}

// NewTicker 创建周期触发器；d <= 0 时 panic（与 time.NewTicker 一致）。
func (v *Virtual) NewTicker(d time.Duration) Ticker {
	if d <= 0 {
		panic("clock: non-positive interval for NewTicker")
	}
	ch := make(chan time.Time, 1)
	t := &virtualTicker{v: v, ch: ch}
	v.mu.Lock()
	v.addLocked(&virtualWaiter{
		deadline: v.now.Add(d),
		period:   d,
		ch:       ch,
	})
	t.w = v.waiters[len(v.waiters)-1]
	v.mu.Unlock()
	return t
}

func (t *virtualTimer) Chan() <-chan time.Time { return t.ch }

func (t *virtualTimer) Stop() bool {
	v := t.v
	v.mu.Lock()
	defer v.mu.Unlock()
	if t.w == nil {
		return false
	}
	w := t.w
	t.w = nil
	if w.stopped {
		return false
	}
	v.removeLocked(w)
	return true
}

func (t *virtualTimer) Reset(d time.Duration) bool {
	if d < 0 {
		d = 0
	}
	v := t.v
	v.mu.Lock()
	defer v.mu.Unlock()
	wasActive := false
	if t.w != nil {
		wasActive = !t.w.stopped
		v.removeLocked(t.w)
		t.w = nil
	}
	// 清空可能残留的已触发值，避免 Reset 后立即读到旧 tick。
	select {
	case <-t.ch:
	default:
	}
	w := &virtualWaiter{
		deadline: v.now.Add(d),
		ch:       t.ch,
		fn:       t.fn,
		owner:    t,
	}
	v.addLocked(w)
	t.w = w
	return wasActive
}

func (t *virtualTicker) Chan() <-chan time.Time { return t.ch }

func (t *virtualTicker) Stop() {
	v := t.v
	v.mu.Lock()
	defer v.mu.Unlock()
	if t.w == nil {
		return
	}
	w := t.w
	t.w = nil
	if !w.stopped {
		v.removeLocked(w)
	}
}
