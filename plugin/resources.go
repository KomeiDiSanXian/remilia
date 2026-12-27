package plugin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
)

// ErrResourcesClosed 表示资源作用域已经 Close，不能再 Start 或接收新注册。
var ErrResourcesClosed = errors.New("plugin: resources: scope is closed")

// ErrResourcesActive 表示上一次 Stop 未能在上下文结束前等待全部 worker 退出，
// 此时拒绝 Start 以避免同一注册被并发重复执行。
var ErrResourcesActive = errors.New("plugin: resources: previous workers are still running")

type resourceCleanup struct {
	name string
	fn   func() error
}

type resourceRun struct {
	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
	panicErr error
}

// Resources 是与插件生命周期绑定的资源作用域（#795）。
//
// 推荐的阶段映射：
//   - Setup：NewResources 构造作用域并注册 Go/AddCloser/AddCleanup/AddCancel；
//     此时 worker 只登记、不运行（standby 安全）。
//   - Activate：Start 启动已登记 worker；已启动后新增的 Go 立即启动。
//   - Deactivate：Stop 取消并等待 worker 退出；保留注册以便再次 Start。
//   - Teardown：Close 停止 worker 并按 LIFO 执行清理，之后作用域不可再使用。
//
// 每个 worker 每次运行都获得从生命周期基础 context 派生的可取消 context，
// 保留父 context 的值；基础 context 通过 context.WithoutCancel 脱离 Host 操作
// context 的取消链，worker 只在 Stop/Close 时被取消。清理、停止与关闭均可幂等重入；
// nil *Resources 与 nil 参数按安全空操作处理。
type Resources struct {
	mu        sync.Mutex
	base      context.Context
	workers   []func(context.Context)
	cleanups  []resourceCleanup
	runs      []*resourceRun
	live      int
	running   bool
	closed    bool
	closeDone chan struct{}
}

// NewResources 创建绑定到插件生命周期 context 的资源作用域。
//
// ctx 或其 Ctx 为 nil 时使用 context.Background()。Host 传给 Setup/Activate 的
// pctx.Ctx 是带超时的操作 context，并在钩子返回后立即取消；因此这里通过
// context.WithoutCancel 只继承其中的 Value，不继承其取消/截止时间。worker 的
// 生命周期由 Start/Stop/Close 显式控制，Stop 只取消每个运行实例派生的子 context。
func NewResources(ctx *Context) *Resources {
	base := context.Background()
	if ctx != nil && ctx.Ctx != nil {
		base = context.WithoutCancel(ctx.Ctx)
	}
	return &Resources{base: base}
}

// Go 注册一个生命周期绑定的 worker。fn 为 nil 时为空操作。
//
// 未 Start（Setup/standby）时只登记，Start 后启动；作用域运行期间调用 Go 会立即
// 启动本次注册；Stop 后登记会在下一次 Start 启动；Close 后调用被忽略（不 panic、
// 不启动）。每次 Start 会为所有既有注册重新创建派生 context 并启动一轮新的 worker。
func (r *Resources) Go(fn func(context.Context)) {
	if r == nil || fn == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.workers = append(r.workers, fn)
	if r.running {
		r.launchLocked(fn)
	}
}

// AddCloser 登记一个 Close 时执行的 io.Closer（LIFO）。nil 为安全空操作。
func (r *Resources) AddCloser(c io.Closer) {
	if r == nil || c == nil {
		return
	}
	r.AddCleanup("closer", c.Close)
}

// AddCleanup 登记一个 Close 时按 LIFO 顺序执行的清理函数。nil 为安全空操作；
// 已 Close 或清理阶段开始后的注册会被忽略。name 用于包装错误信息。
func (r *Resources) AddCleanup(name string, fn func() error) {
	if r == nil || fn == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.cleanups = append(r.cleanups, resourceCleanup{name: name, fn: fn})
}

// AddCancel 登记一个 context.CancelFunc，在 Close 时与其他清理一起按 LIFO 执行。
// nil 为安全空操作。
func (r *Resources) AddCancel(fn context.CancelFunc) {
	if r == nil || fn == nil {
		return
	}
	r.AddCleanup("cancel", func() error {
		fn()
		return nil
	})
}

// Start 启动已注册的 worker。幂等：已运行时再次调用直接返回 nil，不会重复启动。
//
// 作用域已 Close 时返回 ErrResourcesClosed；传入 ctx（nil 视为 Background）在调用
// 时已结束时返回 ctx.Err() 且不启动 worker；若上一次 Stop 因上下文结束仍有未退出
// 的 worker，返回 ErrResourcesActive，避免同一注册并发重复运行。
func (r *Resources) Start(ctx context.Context) error {
	if r == nil {
		return ErrResourcesClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrResourcesClosed
	}
	if r.running {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.live > 0 {
		return ErrResourcesActive
	}
	r.running = true
	for _, fn := range r.workers {
		r.launchLocked(fn)
	}
	return nil
}

func (r *Resources) launchLocked(fn func(context.Context)) {
	ctx, cancel := context.WithCancel(r.base)
	run := &resourceRun{
		ctx:    ctx,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	r.runs = append(r.runs, run)
	r.live++
	go r.execute(run, fn)
}

func (r *Resources) execute(run *resourceRun, fn func(context.Context)) {
	defer func() {
		rec := recover()
		run.cancel()
		r.mu.Lock()
		r.live--
		if rec != nil {
			run.panicErr = resourcesPanicError("worker", rec)
		}
		r.mu.Unlock()
		close(run.done)
	}()
	fn(run.ctx)
}

// Stop 取消当前全部 worker 的派生 context 并等待它们退出。
//
// 若 ctx（nil 视为 Background）先结束，立即返回 errors.Join 后的上下文错误与未退出
// 数量错误，不额外启动等待 goroutine；未退出的 worker 会保留在记录中，后续 Stop/
// Close 仍会等待它们。Stop 幂等，且保留 worker 注册，以便随后再次 Start。
// Close 之后调用会等待进行中的 Close（受 ctx 约束）。
func (r *Resources) Stop(ctx context.Context) error {
	if r == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.Lock()
	if r.closed {
		done := r.closeDone
		r.mu.Unlock()
		if done == nil {
			return nil
		}
		select {
		case <-done:
			return nil
		default:
		}
		select {
		case <-done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	r.mu.Unlock()
	return r.stopActive(ctx)
}

func (r *Resources) stopActive(ctx context.Context) error {
	r.mu.Lock()
	r.running = false
	runs := append([]*resourceRun(nil), r.runs...)
	for _, run := range runs {
		run.cancel()
	}
	r.mu.Unlock()
	if len(runs) == 0 {
		return nil
	}
	reaped, err := r.waitRuns(ctx, runs)
	r.reapRuns(reaped)
	return err
}

func (r *Resources) waitRuns(ctx context.Context, runs []*resourceRun) ([]*resourceRun, error) {
	var (
		reaped []*resourceRun
		errs   []error
	)
	for i, run := range runs {
		select {
		case <-run.done:
		default:
			select {
			case <-run.done:
			case <-ctx.Done():
				select {
				case <-run.done:
				default:
					remaining := 0
					for _, pending := range runs[i:] {
						select {
						case <-pending.done:
						default:
							remaining++
						}
					}
					if err := ctx.Err(); err != nil {
						errs = append(errs, err)
					}
					errs = append(errs, fmt.Errorf("plugin: resources: %d worker(s) still running", remaining))
					return reaped, errors.Join(errs...)
				}
			}
		}
		if run.panicErr != nil {
			errs = append(errs, run.panicErr)
		}
		reaped = append(reaped, run)
	}
	return reaped, errors.Join(errs...)
}

func (r *Resources) reapRuns(reaped []*resourceRun) {
	if len(reaped) == 0 {
		return
	}
	drop := make(map[*resourceRun]struct{}, len(reaped))
	for _, run := range reaped {
		drop[run] = struct{}{}
	}
	r.mu.Lock()
	kept := r.runs[:0]
	for _, run := range r.runs {
		if _, ok := drop[run]; !ok {
			kept = append(kept, run)
		}
	}
	clear(r.runs[len(kept):])
	r.runs = kept
	r.mu.Unlock()
}

// Close 关闭资源作用域：先停止并等待 worker，再按 LIFO 执行已登记的清理函数、
// closers 与 cancel 函数，最后用 errors.Join 合并所有错误。
//
// 进入 Close 即拒绝新的 Go/Add* 注册；Close 幂等，首次调用返回合并错误，后续
// 调用返回 nil（即使首次返回了错误）。并发的后续 Close 会等待进行中的 Close，
// 受调用方 ctx 约束。清理函数 panic 会被恢复为错误并继续执行其余清理；worker
// panic 会在 Stop/Close 回收该 worker 时一并返回。Close 之后调用 Start 返回
// ErrResourcesClosed，调用 Stop 返回 nil（等待进行中的 Close）。
func (r *Resources) Close(ctx context.Context) error {
	if r == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.Lock()
	if r.closed {
		done := r.closeDone
		r.mu.Unlock()
		if done == nil {
			return nil
		}
		select {
		case <-done:
			return nil
		default:
		}
		select {
		case <-done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	r.closed = true
	closeDone := make(chan struct{})
	r.closeDone = closeDone
	cleanups := append([]resourceCleanup(nil), r.cleanups...)
	r.cleanups = nil
	r.mu.Unlock()

	var errs []error
	if err := r.stopActive(ctx); err != nil {
		errs = append(errs, err)
	}
	for _, cleanup := range slices.Backward(cleanups) {
		if err := runResourceCleanup(cleanup); err != nil {
			errs = append(errs, err)
		}
	}
	close(closeDone)
	return errors.Join(errs...)
}

func runResourceCleanup(entry resourceCleanup) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = resourcesPanicError("cleanup "+entry.name, rec)
		}
	}()
	if err := entry.fn(); err != nil {
		if entry.name != "" {
			return fmt.Errorf("plugin: resources: cleanup %q: %w", entry.name, err)
		}
		return err
	}
	return nil
}

func resourcesPanicError(kind string, rec any) error {
	if err, ok := rec.(error); ok {
		return fmt.Errorf("plugin: resources: %s panic: %w", kind, err)
	}
	return fmt.Errorf("plugin: resources: %s panic: %v", kind, rec)
}

// Running 返回当前正在运行的 worker goroutine 数量（只读诊断/测试观察）。
func (r *Resources) Running() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.live
}
