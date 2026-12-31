package plugin

// #914 回归测试：生命周期回调重入与上下文传播、DispatchEvent/Bus 拆除排空
// （超时/取消中止拆除并保留实例）、以及 Leader 在慢 Start/OnActive 期间立即续约
// 与失租 fencing。

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
)

func issue914InvokeLifecycleCallback(op string, pctx *Context, target string) error {
	switch op {
	case "disable":
		return pctx.DisablePlugin(target)
	case "reload":
		return pctx.ReloadPlugin(target)
	case "enable":
		return pctx.EnablePlugin(target)
	default:
		return errors.New("unknown callback op")
	}
}

// TestContextLifecycleCallbacksFromBusHandlerRejected914 复现 #914 探针：
// pctx.DisablePlugin/ReloadPlugin/EnablePlugin 在 Bus handler 内调用不得死锁，
// 必须快速返回 typed 重入错误且不破坏插件状态；离开 handler 后回调仍可用。
func TestContextLifecycleCallbacksFromBusHandlerRejected914(t *testing.T) {
	for _, op := range []string{"disable", "reload", "enable"} {
		t.Run(op, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				bus := NewBus()
				reg := NewRegistry()
				var pctxRef *Context
				if err := reg.Register(func() *Descriptor {
					return &Descriptor{
						Manifest: testManifest("selfcb", ScopeAccount),
						Setup: func(pctx *Context) (any, error) {
							pctxRef = pctx
							pctx.Bus.Subscribe("cb.event", func(context.Context, any) error {
								return issue914InvokeLifecycleCallback(op, pctx, "selfcb")
							})
							return "selfcb", nil
						},
					}
				}); err != nil {
					t.Fatalf("Register: %v", err)
				}
				account := identityForTest()
				h, err := NewHost(HostConfig{
					Scope: ScopeAccount, Account: &account, Registry: reg, Bus: bus,
				})
				if err != nil {
					t.Fatalf("NewHost: %v", err)
				}
				t.Cleanup(func() { _ = h.Stop(context.Background()) })
				if err := h.Start(context.Background()); err != nil {
					t.Fatalf("Start: %v", err)
				}

				done := make(chan error, 1)
				go func() { done <- bus.Publish(context.Background(), "cb.event", nil) }()
				select {
				case err := <-done:
					if !errors.Is(err, ErrLifecycleReentrant) {
						t.Fatalf("pctx.%s from bus handler error = %v, want ErrLifecycleReentrant", op, err)
					}
				case <-time.After(time.Second):
					t.Fatalf("pctx.%s from bus handler deadlocked", op)
				}
				if _, ok := h.Get("selfcb"); !ok {
					t.Fatalf("plugin missing after rejected %s", op)
				}
				if h.Disabled("selfcb") {
					t.Fatalf("plugin disabled after rejected %s", op)
				}

				// 离开 handler 后同一 Context 回调必须可用，且后续重复停用幂等。
				if err := pctxRef.DisablePlugin("selfcb"); err != nil {
					t.Fatalf("pctx.DisablePlugin outside handler: %v", err)
				}
				if h.Loaded("selfcb") || !h.Disabled("selfcb") {
					t.Fatalf("plugin state after disable: loaded=%v disabled=%v", h.Loaded("selfcb"), h.Disabled("selfcb"))
				}
				if err := pctxRef.DisablePlugin("selfcb"); err != nil {
					t.Fatalf("repeated pctx.DisablePlugin: %v", err)
				}
			})
		})
	}
}

// TestContextLifecycleCallbacksFromLifecycleHooksRejected914 验证从 Setup/
// Activate/Reload/Deactivate/Teardown 内调用生命周期回调均快速返回 typed
// 重入错误，不会等待 opMu 自死锁（正常/异常/边界行为矩阵）。
func TestContextLifecycleCallbacksFromLifecycleHooksRejected914(t *testing.T) {
	hookNames := []string{"setup", "activate", "reload", "deactivate", "teardown"}
	ops := []string{"disable", "reload", "enable"}
	for _, hook := range hookNames {
		for _, op := range ops {
			t.Run(hook+"/"+op, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					reg := NewRegistry()
					var callbackErr error
					record := func(pctx *Context) {
						callbackErr = issue914InvokeLifecycleCallback(op, pctx, "hookcb")
					}
					if err := reg.Register(func() *Descriptor {
						return &Descriptor{
							Manifest: testManifest("hookcb", ScopeAccount),
							Setup: func(pctx *Context) (any, error) {
								if hook == "setup" {
									record(pctx)
								}
								return "hookcb", nil
							},
							Activate: func(pctx *Context) error {
								if hook == "activate" {
									record(pctx)
								}
								return nil
							},
							Reload: func(prev any, pctx *Context) (any, error) {
								if hook == "reload" {
									record(pctx)
								}
								return prev, nil
							},
							Deactivate: func(pctx *Context) error {
								if hook == "deactivate" {
									record(pctx)
								}
								return nil
							},
							Teardown: func(pctx *Context) error {
								if hook == "teardown" {
									record(pctx)
								}
								return nil
							},
						}
					}); err != nil {
						t.Fatalf("Register: %v", err)
					}
					account := identityForTest()
					h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg})
					if err != nil {
						t.Fatalf("NewHost: %v", err)
					}
					runGuarded := func(name string, fn func() error) error {
						done := make(chan error, 1)
						go func() { done <- fn() }()
						select {
						case err := <-done:
							return err
						case <-time.After(time.Second):
							t.Fatalf("%s: lifecycle hook callback deadlocked", name)
							return nil
						}
					}

					ctx := context.Background()
					if err := runGuarded("Start", func() error { return h.Start(ctx) }); err != nil {
						t.Fatalf("Start: %v", err)
					}
					switch hook {
					case "setup", "activate":
						if callbackErr == nil {
							t.Fatalf("%s did not invoke callback", hook)
						}
					case "reload":
						if err := runGuarded("ReloadPlugin", func() error { return h.ReloadPlugin(ctx, "hookcb") }); err != nil {
							t.Fatalf("ReloadPlugin: %v", err)
						}
					case "deactivate", "teardown":
						if err := runGuarded("Stop", func() error { return h.Stop(ctx) }); err != nil {
							t.Fatalf("Stop: %v", err)
						}
					}
					if hook == "setup" || hook == "activate" || hook == "reload" {
						if _, ok := h.Get("hookcb"); !ok {
							t.Fatalf("plugin removed by rejected callback in %s", hook)
						}
						if err := runGuarded("cleanup Stop", func() error { return h.Stop(ctx) }); err != nil {
							t.Fatalf("cleanup Stop: %v", err)
						}
					}
					if !errors.Is(callbackErr, ErrLifecycleReentrant) {
						t.Fatalf("%s pctx.%s error = %v, want ErrLifecycleReentrant", hook, op, callbackErr)
					}
				})
			})
		}
	}
}

// TestDirectHostLifecycleCallFromHookContextRejected914 验证通过生命周期上下文
// （pctx.Ctx，含已超时 context 派生的值）直接调用 Host 生命周期 API 也会在
// 钩子执行期间返回 typed 重入错误。
func TestDirectHostLifecycleCallFromHookContextRejected914(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := NewRegistry()
		var h *Host
		var gotErr error
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("directcb", ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					gotErr = h.DisablePlugin(pctx.Ctx, "directcb")
					return "directcb", nil
				},
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		account := identityForTest()
		var err error
		h, err = NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		t.Cleanup(func() { _ = h.Stop(context.Background()) })
		done := make(chan error, 1)
		go func() { done <- h.Start(context.Background()) }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("direct lifecycle call from hook context deadlocked")
		}
		if !errors.Is(gotErr, ErrLifecycleReentrant) {
			t.Fatalf("direct DisablePlugin(pctx.Ctx) error = %v, want ErrLifecycleReentrant", gotErr)
		}
	})
}

type issue914Receiver struct {
	block         atomic.Bool
	entered       chan struct{}
	release       chan struct{}
	enteredOnce   sync.Once
	calls         atomic.Int32
	teardownCalls atomic.Int32
	closeCalls    atomic.Int32
	closed        atomic.Bool
	sawClosed     atomic.Bool
}

func newIssue914Receiver() *issue914Receiver {
	return &issue914Receiver{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (r *issue914Receiver) HandlePluginEvent(context.Context, event.Event, effect.Emitter) error {
	r.calls.Add(1)
	if r.block.Load() {
		r.enteredOnce.Do(func() { close(r.entered) })
		<-r.release
		if r.closed.Load() {
			r.sawClosed.Store(true)
		}
	}
	return nil
}

func (r *issue914Receiver) Close() error {
	r.closeCalls.Add(1)
	r.closed.Store(true)
	return nil
}

type issue914Emitter struct{}

func (issue914Emitter) Emit(context.Context, effect.Effect) error { return nil }

// TestDispatchAndBusDrainCancellationAbortsTeardown914 复现 #914 探针：
// Bus handler 或 EventReceiver handler 阻塞期间，DisablePlugin 遇到取消/超时
// 必须中止拆除并保留实例与订阅；释放 handler 后分发恢复；随后重试停用成功
// （取消/异常/恢复/幂等行为矩阵）。
func TestDispatchAndBusDrainCancellationAbortsTeardown914(t *testing.T) {
	for _, kind := range []string{"bus", "dispatch"} {
		for _, mode := range []string{"cancel", "deadline"} {
			t.Run(kind+"/"+mode, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					bus := NewBus()
					reg := NewRegistry()
					receiver := newIssue914Receiver()
					receiver.block.Store(true)
					var releaseOnce sync.Once
					release := func() { releaseOnce.Do(func() { close(receiver.release) }) }
					if err := reg.Register(func() *Descriptor {
						return &Descriptor{
							Manifest: testManifest("drainp", ScopeAccount),
							Setup: func(pctx *Context) (any, error) {
								pctx.Bus.Subscribe("drain.event", func(context.Context, any) error {
									return receiver.HandlePluginEvent(context.Background(), event.Event{ID: "bus"}, issue914Emitter{})
								})
								return receiver, nil
							},
							Teardown: func(*Context) error {
								receiver.teardownCalls.Add(1)
								return nil
							},
						}
					}); err != nil {
						t.Fatalf("Register: %v", err)
					}
					account := identityForTest()
					h, err := NewHost(HostConfig{
						Scope: ScopeAccount, Account: &account, Registry: reg, Bus: bus,
					})
					if err != nil {
						t.Fatalf("NewHost: %v", err)
					}
					t.Cleanup(func() {
						release()
						_ = h.Stop(context.Background())
					})
					if err := h.Start(context.Background()); err != nil {
						t.Fatalf("Start: %v", err)
					}

					handlerDone := make(chan error, 1)
					if kind == "bus" {
						go func() { handlerDone <- bus.Publish(context.Background(), "drain.event", nil) }()
					} else {
						go func() {
							handlerDone <- h.DispatchEvent(context.Background(), event.Event{ID: "e"}, issue914Emitter{})
						}()
					}
					select {
					case <-receiver.entered:
					case <-time.After(time.Second):
						t.Fatalf("%s handler did not start", kind)
					}

					var disableCtx context.Context
					var cancel context.CancelFunc
					if mode == "deadline" {
						disableCtx, cancel = context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
					} else {
						disableCtx, cancel = context.WithCancel(context.Background())
					}
					defer cancel()
					disableDone := make(chan error, 1)
					go func() { disableDone <- h.DisablePlugin(disableCtx, "drainp") }()
					var disableErr error
					if mode == "cancel" {
						synctest.Wait()
						select {
						case err := <-disableDone:
							t.Fatalf("DisablePlugin returned while handler blocked: %v", err)
						default:
						}
						if receiver.teardownCalls.Load() != 0 || receiver.closeCalls.Load() != 0 || receiver.closed.Load() {
							t.Fatalf("teardown/close ran while handler blocked: teardown=%d close=%d closed=%v",
								receiver.teardownCalls.Load(), receiver.closeCalls.Load(), receiver.closed.Load())
						}
						if _, ok := h.Get("drainp"); !ok || h.Disabled("drainp") {
							t.Fatalf("instance not preserved during drain: present=%v disabled=%v", ok, h.Disabled("drainp"))
						}

						// 排空期间新分发必须被拒绝（跳过），不能命中旧实例。
						if err := h.DispatchEvent(context.Background(), event.Event{ID: "while-draining"}, issue914Emitter{}); err != nil {
							t.Fatalf("DispatchEvent while draining: %v", err)
						}
						if kind == "bus" {
							if err := bus.Publish(context.Background(), "drain.event", nil); err != nil {
								t.Fatalf("Publish while draining: %v", err)
							}
						}
						if receiver.calls.Load() != 1 {
							t.Fatalf("in-flight handler count changed while draining: calls=%d, want 1", receiver.calls.Load())
						}

						cancel()
						select {
						case disableErr = <-disableDone:
						case <-time.After(time.Second):
							t.Fatalf("DisablePlugin did not return after %s", mode)
						}
					} else {
						select {
						case disableErr = <-disableDone:
						case <-time.After(time.Second):
							t.Fatalf("DisablePlugin deadline did not abort drain")
						}
						if receiver.teardownCalls.Load() != 0 || receiver.closeCalls.Load() != 0 || receiver.closed.Load() {
							t.Fatalf("teardown/close ran with expired drain deadline: teardown=%d close=%d closed=%v",
								receiver.teardownCalls.Load(), receiver.closeCalls.Load(), receiver.closed.Load())
						}
						if _, ok := h.Get("drainp"); !ok || h.Disabled("drainp") {
							t.Fatalf("instance not preserved after deadline abort: present=%v disabled=%v", ok, h.Disabled("drainp"))
						}
					}
					if mode == "cancel" && !errors.Is(disableErr, context.Canceled) {
						t.Fatalf("DisablePlugin cancel error = %v, want context.Canceled", disableErr)
					}
					if mode == "deadline" && !errors.Is(disableErr, context.DeadlineExceeded) {
						t.Fatalf("DisablePlugin deadline error = %v, want context.DeadlineExceeded", disableErr)
					}
					if !isPluginDrainError(disableErr) {
						t.Fatalf("DisablePlugin error = %v, want drain error", disableErr)
					}
					if receiver.teardownCalls.Load() != 0 || receiver.closeCalls.Load() != 0 || receiver.closed.Load() {
						t.Fatalf("teardown/close ran after aborted drain: teardown=%d close=%d closed=%v",
							receiver.teardownCalls.Load(), receiver.closeCalls.Load(), receiver.closed.Load())
					}
					if _, ok := h.Get("drainp"); !ok {
						t.Fatal("instance removed after aborted drain")
					}

					release()
					select {
					case err := <-handlerDone:
						if err != nil {
							t.Fatalf("blocked handler error after release: %v", err)
						}
					case <-time.After(time.Second):
						t.Fatalf("%s handler did not finish after release", kind)
					}

					// 中止排空必须恢复 Bus 订阅与 DispatchEvent 投递。
					receiver.block.Store(false)
					if kind == "bus" {
						if err := bus.Publish(context.Background(), "drain.event", nil); err != nil {
							t.Fatalf("Publish after aborted drain: %v", err)
						}
					} else {
						if err := h.DispatchEvent(context.Background(), event.Event{ID: "after-abort"}, issue914Emitter{}); err != nil {
							t.Fatalf("DispatchEvent after aborted drain: %v", err)
						}
					}
					if receiver.calls.Load() != 2 {
						t.Fatalf("handler calls after restored delivery = %d, want 2", receiver.calls.Load())
					}

					// 重试停用成功并幂等。
					if err := h.DisablePlugin(context.Background(), "drainp"); err != nil {
						t.Fatalf("retry DisablePlugin: %v", err)
					}
					if receiver.teardownCalls.Load() != 1 || receiver.closeCalls.Load() != 1 || !receiver.closed.Load() {
						t.Fatalf("teardown after retry = %d close=%d closed=%v, want 1/1/true",
							receiver.teardownCalls.Load(), receiver.closeCalls.Load(), receiver.closed.Load())
					}
					if _, ok := h.Get("drainp"); ok || !h.Disabled("drainp") {
						t.Fatalf("plugin after retry disable: present=%v disabled=%v", ok, h.Disabled("drainp"))
					}
					if err := h.DisablePlugin(context.Background(), "drainp"); err != nil {
						t.Fatalf("idempotent DisablePlugin: %v", err)
					}
				})
			})
		}
	}
}

// TestDispatchAndBusDrainWaitsBeforeTeardown914 覆盖组件契约：Disable/Reload/
// Stop 在调用 Teardown/Close 前必须等待在途 Bus/Dispatch handler 退出；handler
// 恢复时实例尚未关闭。
func TestDispatchAndBusDrainWaitsBeforeTeardown914(t *testing.T) {
	for _, kind := range []string{"bus", "dispatch"} {
		for _, op := range []string{"disable", "reload", "stop"} {
			t.Run(kind+"/"+op, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					bus := NewBus()
					reg := NewRegistry()
					receiver := newIssue914Receiver()
					receiver.block.Store(true)
					var releaseOnce sync.Once
					release := func() { releaseOnce.Do(func() { close(receiver.release) }) }
					var setups atomic.Int32
					if err := reg.Register(func() *Descriptor {
						return &Descriptor{
							Manifest: testManifest("waitp", ScopeAccount),
							Setup: func(pctx *Context) (any, error) {
								setups.Add(1)
								inst := newIssue914Receiver()
								if setups.Load() == 1 {
									inst = receiver
									pctx.Bus.Subscribe("wait.event", func(context.Context, any) error {
										return inst.HandlePluginEvent(context.Background(), event.Event{ID: "bus"}, issue914Emitter{})
									})
								}
								return inst, nil
							},
							Teardown: func(*Context) error {
								receiver.teardownCalls.Add(1)
								return nil
							},
						}
					}); err != nil {
						t.Fatalf("Register: %v", err)
					}
					account := identityForTest()
					h, err := NewHost(HostConfig{
						Scope: ScopeAccount, Account: &account, Registry: reg, Bus: bus,
					})
					if err != nil {
						t.Fatalf("NewHost: %v", err)
					}
					t.Cleanup(func() {
						release()
						_ = h.Stop(context.Background())
					})
					if err := h.Start(context.Background()); err != nil {
						t.Fatalf("Start: %v", err)
					}

					handlerDone := make(chan error, 1)
					if kind == "bus" {
						go func() { handlerDone <- bus.Publish(context.Background(), "wait.event", nil) }()
					} else {
						go func() {
							handlerDone <- h.DispatchEvent(context.Background(), event.Event{ID: "e"}, issue914Emitter{})
						}()
					}
					select {
					case <-receiver.entered:
					case <-time.After(time.Second):
						t.Fatalf("%s handler did not start", kind)
					}

					opDone := make(chan error, 1)
					go func() {
						switch op {
						case "disable":
							opDone <- h.DisablePlugin(context.Background(), "waitp")
						case "reload":
							opDone <- h.ReloadPlugin(context.Background(), "waitp")
						default:
							opDone <- h.Stop(context.Background())
						}
					}()
					synctest.Wait()
					select {
					case err := <-opDone:
						t.Fatalf("%s returned before blocked handler exited: %v", op, err)
					default:
					}
					if receiver.teardownCalls.Load() != 0 || receiver.closeCalls.Load() != 0 || receiver.closed.Load() {
						t.Fatalf("%s tore down while handler blocked: teardown=%d close=%d closed=%v",
							op, receiver.teardownCalls.Load(), receiver.closeCalls.Load(), receiver.closed.Load())
					}

					release()
					select {
					case err := <-handlerDone:
						if err != nil {
							t.Fatalf("handler error: %v", err)
						}
					case <-time.After(time.Second):
						t.Fatalf("%s handler did not finish", kind)
					}
					select {
					case err := <-opDone:
						if err != nil {
							t.Fatalf("%s: %v", op, err)
						}
					case <-time.After(time.Second):
						t.Fatalf("%s did not return after handler exit", op)
					}
					if receiver.sawClosed.Load() {
						t.Fatalf("%s: handler resumed on closed instance", op)
					}
					if receiver.teardownCalls.Load() != 1 || receiver.closeCalls.Load() != 1 {
						t.Fatalf("%s teardown=%d close=%d, want 1/1", op, receiver.teardownCalls.Load(), receiver.closeCalls.Load())
					}
					if op == "reload" && setups.Load() != 2 {
						t.Fatalf("reload setup count = %d, want 2", setups.Load())
					}
					if op != "stop" {
						if err := h.Stop(context.Background()); err != nil {
							t.Fatalf("cleanup Stop: %v", err)
						}
					}
				})
			})
		}
	}
}

// TestDispatchEventAfterStopIsNotDeliveredToTornDownInstance914 验证 Stop 后
// DispatchEvent 不再投递到已拆除/关闭实例。
func TestDispatchEventAfterStopIsNotDeliveredToTornDownInstance914(t *testing.T) {
	reg := NewRegistry()
	receiver := newIssue914Receiver()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("stopp", ScopeAccount),
			Setup:    func(*Context) (any, error) { return receiver, nil },
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.DispatchEvent(context.Background(), event.Event{ID: "prepared-false"}, issue914Emitter{}); err != nil {
		t.Fatalf("DispatchEvent before Start: %v", err)
	}
	if receiver.calls.Load() != 0 {
		t.Fatalf("DispatchEvent before Start invoked receiver: %d", receiver.calls.Load())
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := h.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if !receiver.closed.Load() {
		t.Fatal("receiver not closed by Stop")
	}
	if err := h.DispatchEvent(context.Background(), event.Event{ID: "post-stop"}, issue914Emitter{}); err != nil {
		t.Fatalf("DispatchEvent after Stop: %v", err)
	}
	if receiver.calls.Load() != 0 {
		t.Fatalf("DispatchEvent after Stop invoked torn-down receiver: %d", receiver.calls.Load())
	}
}

// TestReloadAndStopDrainCancellationAbortTeardown914 验证 Reload（Teardown+Setup
// 路径）与 Stop 的排空取消同样中止拆除、保留旧实例，并在重试后恢复一致状态。
func TestReloadAndStopDrainCancellationAbortTeardown914(t *testing.T) {
	for _, kind := range []string{"bus", "dispatch"} {
		for _, op := range []string{"reload", "stop"} {
			t.Run(kind+"/"+op, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					bus := NewBus()
					reg := NewRegistry()
					var mu sync.Mutex
					var receivers []*issue914Receiver
					var setups, teardowns atomic.Int32
					if err := reg.Register(func() *Descriptor {
						return &Descriptor{
							Manifest: testManifest("abortp", ScopeAccount),
							Setup: func(pctx *Context) (any, error) {
								inst := newIssue914Receiver()
								mu.Lock()
								if len(receivers) == 0 {
									inst.block.Store(true)
								}
								receivers = append(receivers, inst)
								mu.Unlock()
								setups.Add(1)
								pctx.Bus.Subscribe("abort.event", func(context.Context, any) error {
									return inst.HandlePluginEvent(context.Background(), event.Event{ID: "bus"}, issue914Emitter{})
								})
								return inst, nil
							},
							Teardown: func(*Context) error {
								teardowns.Add(1)
								return nil
							},
						}
					}); err != nil {
						t.Fatalf("Register: %v", err)
					}
					getReceiver := func(i int) *issue914Receiver {
						mu.Lock()
						defer mu.Unlock()
						if i >= len(receivers) {
							t.Fatalf("receiver %d missing (have %d)", i, len(receivers))
						}
						return receivers[i]
					}
					account := identityForTest()
					h, err := NewHost(HostConfig{
						Scope: ScopeAccount, Account: &account, Registry: reg, Bus: bus,
					})
					if err != nil {
						t.Fatalf("NewHost: %v", err)
					}
					var releaseOnce sync.Once
					release := func() { releaseOnce.Do(func() { close(getReceiver(0).release) }) }
					t.Cleanup(func() {
						release()
						_ = h.Stop(context.Background())
					})
					if err := h.Start(context.Background()); err != nil {
						t.Fatalf("Start: %v", err)
					}
					first := getReceiver(0)

					handlerDone := make(chan error, 1)
					if kind == "bus" {
						go func() { handlerDone <- bus.Publish(context.Background(), "abort.event", nil) }()
					} else {
						go func() {
							handlerDone <- h.DispatchEvent(context.Background(), event.Event{ID: "e"}, issue914Emitter{})
						}()
					}
					select {
					case <-first.entered:
					case <-time.After(time.Second):
						t.Fatalf("%s handler did not start", kind)
					}

					opCtx, cancel := context.WithCancel(context.Background())
					defer cancel()
					opDone := make(chan error, 1)
					go func() {
						if op == "reload" {
							opDone <- h.ReloadPlugin(opCtx, "abortp")
						} else {
							opDone <- h.Stop(opCtx)
						}
					}()
					synctest.Wait()
					select {
					case err := <-opDone:
						t.Fatalf("%s returned while handler blocked: %v", op, err)
					default:
					}
					if teardowns.Load() != 0 || first.closeCalls.Load() != 0 || first.closed.Load() {
						t.Fatalf("%s tore down during blocked drain: teardowns=%d close=%d closed=%v",
							op, teardowns.Load(), first.closeCalls.Load(), first.closed.Load())
					}
					if got, ok := h.Get("abortp"); !ok || got != first {
						t.Fatalf("%s replaced/removed instance during blocked drain: got=%v ok=%v", op, got, ok)
					}
					cancel()
					select {
					case err := <-opDone:
						if !errors.Is(err, context.Canceled) || !isPluginDrainError(err) {
							t.Fatalf("%s cancel error = %v, want drain context.Canceled", op, err)
						}
					case <-time.After(time.Second):
						t.Fatalf("%s did not abort after cancel", op)
					}
					if teardowns.Load() != 0 || first.closeCalls.Load() != 0 || first.closed.Load() {
						t.Fatalf("%s tore down after aborted drain: teardowns=%d close=%d closed=%v",
							op, teardowns.Load(), first.closeCalls.Load(), first.closed.Load())
					}
					if got, ok := h.Get("abortp"); !ok || got != first {
						t.Fatalf("%s instance lost after aborted drain: got=%v ok=%v", op, got, ok)
					}
					release()
					select {
					case err := <-handlerDone:
						if err != nil {
							t.Fatalf("handler error: %v", err)
						}
					case <-time.After(time.Second):
						t.Fatalf("%s handler did not finish", kind)
					}
					first.block.Store(false)

					if op == "reload" {
						if err := h.ReloadPlugin(context.Background(), "abortp"); err != nil {
							t.Fatalf("retry ReloadPlugin: %v", err)
						}
						if setups.Load() != 2 || teardowns.Load() != 1 || first.closeCalls.Load() != 1 {
							t.Fatalf("reload retry counts: setups=%d teardowns=%d close=%d, want 2/1/1",
								setups.Load(), teardowns.Load(), first.closeCalls.Load())
						}
						second := getReceiver(1)
						if got, ok := h.Get("abortp"); !ok || got != second {
							t.Fatalf("instance after reload retry = %v/%v, want second", got, ok)
						}
						if err := h.Stop(context.Background()); err != nil {
							t.Fatalf("cleanup Stop: %v", err)
						}
					} else {
						if err := h.Stop(context.Background()); err != nil {
							t.Fatalf("retry Stop: %v", err)
						}
						if teardowns.Load() != 1 || first.closeCalls.Load() != 1 || h.Generation() != 0 {
							t.Fatalf("stop retry: teardowns=%d close=%d gen=%d",
								teardowns.Load(), first.closeCalls.Load(), h.Generation())
						}
						if _, ok := h.Get("abortp"); ok {
							t.Fatal("instance survived retry Stop")
						}
						if err := h.Stop(context.Background()); err != nil {
							t.Fatalf("idempotent Stop: %v", err)
						}
						if err := h.Start(context.Background()); err != nil {
							t.Fatalf("restart after aborted Stop: %v", err)
						}
						if setups.Load() != 2 {
							t.Fatalf("setups after restart = %d, want 2", setups.Load())
						}
						if err := h.Stop(context.Background()); err != nil {
							t.Fatalf("final Stop: %v", err)
						}
					}
				})
			})
		}
	}
}

// TestConcurrentDispatchBusAndLifecycleNoLateDelivery914 在 -race 下并发
// 执行 Bus/DispatchEvent 与 Disable/Enable/Reload/Stop/Start 循环，断言拆除
// 关闭后的实例永远不再收到事件（并发/幂等行为）。
func TestConcurrentDispatchBusAndLifecycleNoLateDelivery914(t *testing.T) {
	bus := NewBus()
	reg := NewRegistry()
	var lateCalls, calls atomic.Int32
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("racep", ScopeAccount),
			Setup: func(pctx *Context) (any, error) {
				inst := &issue914RaceInstance{late: &lateCalls, calls: &calls}
				pctx.Bus.Subscribe("race.event", func(context.Context, any) error {
					return inst.HandlePluginEvent(context.Background(), event.Event{ID: "bus"}, issue914Emitter{})
				})
				return inst, nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg, Bus: bus})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	// 先同步触发一次 handler，确保并发循环即使先被某个生命周期操作停用，
	// 也已有确定性的调用基线，不以调度顺序推断调用次数。
	if err := h.DispatchEvent(context.Background(), event.Event{ID: "warmup"}, issue914Emitter{}); err != nil {
		t.Fatalf("warmup DispatchEvent: %v", err)
	}
	if calls.Load() == 0 {
		t.Fatal("warmup DispatchEvent did not invoke handler")
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for range 4 {
		wg.Go(func() {
			<-start
			for range 40 {
				if err := bus.Publish(context.Background(), "race.event", nil); err != nil {
					errCh <- err
					return
				}
				if err := h.DispatchEvent(context.Background(), event.Event{ID: "e"}, issue914Emitter{}); err != nil {
					errCh <- err
					return
				}
			}
		})
	}
	for range 2 {
		wg.Go(func() {
			<-start
			for range 10 {
				_ = h.ReloadPlugin(context.Background(), "racep")
				_ = h.DisablePlugin(context.Background(), "racep")
				_ = h.EnablePlugin(context.Background(), "racep")
				_ = h.Stop(context.Background())
				_ = h.Start(context.Background())
			}
		})
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent publish/dispatch error: %v", err)
	}
	if err := h.Stop(context.Background()); err != nil {
		t.Fatalf("final Stop: %v", err)
	}
	if lateCalls.Load() != 0 {
		t.Fatalf("handler invoked after instance Close: late=%d calls=%d", lateCalls.Load(), calls.Load())
	}
	if calls.Load() < 1 {
		t.Fatalf("handler invocation baseline missing: calls=%d", calls.Load())
	}
}

type issue914RaceInstance struct {
	closed atomic.Bool
	late   *atomic.Int32
	calls  *atomic.Int32
}

func (r *issue914RaceInstance) HandlePluginEvent(context.Context, event.Event, effect.Emitter) error {
	if r.late != nil {
		if r.closed.Load() {
			r.late.Add(1)
		}
		r.calls.Add(1)
	}
	return nil
}

func (r *issue914RaceInstance) Close() error {
	r.closed.Store(true)
	return nil
}

// TestInPlaceReloadDrainsInFlightHandlersBeforeReplacingInstance914 覆盖审查
// 发现 2：原位 Reload 必须等待旧实例的 DispatchEvent/Bus handler 退出后再
// 替换并关闭旧实例；等待期间旧实例保持存活且不提前关闭。
func TestInPlaceReloadDrainsInFlightHandlersBeforeReplacingInstance914(t *testing.T) {
	for _, kind := range []string{"bus", "dispatch"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				bus := NewBus()
				reg := NewRegistry()
				oldInst := newIssue914Receiver()
				oldInst.block.Store(true)
				newInst := newIssue914Receiver()
				var releaseOnce sync.Once
				release := func() { releaseOnce.Do(func() { close(oldInst.release) }) }
				var reloads atomic.Int32
				if err := reg.Register(func() *Descriptor {
					return &Descriptor{
						Manifest: testManifest("inplacedrain914", ScopeAccount),
						Setup: func(pctx *Context) (any, error) {
							pctx.Bus.Subscribe("inplace.old", func(context.Context, any) error {
								return oldInst.HandlePluginEvent(context.Background(), event.Event{ID: "old"}, issue914Emitter{})
							})
							return oldInst, nil
						},
						Reload: func(prev any, _ *Context) (any, error) {
							if prev != oldInst {
								t.Errorf("Reload prev = %#v, want oldInst", prev)
							}
							reloads.Add(1)
							return newInst, nil
						},
					}
				}); err != nil {
					t.Fatalf("Register: %v", err)
				}
				account := identityForTest()
				h, err := NewHost(HostConfig{
					Scope: ScopeAccount, Account: &account, Registry: reg, Bus: bus,
				})
				if err != nil {
					t.Fatalf("NewHost: %v", err)
				}
				t.Cleanup(func() {
					release()
					_ = h.Stop(context.Background())
				})
				if err := h.Start(context.Background()); err != nil {
					t.Fatalf("Start: %v", err)
				}

				handlerDone := make(chan error, 1)
				if kind == "bus" {
					go func() { handlerDone <- bus.Publish(context.Background(), "inplace.old", nil) }()
				} else {
					go func() {
						handlerDone <- h.DispatchEvent(context.Background(), event.Event{ID: "old"}, issue914Emitter{})
					}()
				}
				select {
				case <-oldInst.entered:
				case <-time.After(time.Second):
					t.Fatalf("%s handler did not start", kind)
				}

				reloadDone := make(chan error, 1)
				go func() { reloadDone <- h.ReloadPlugin(context.Background(), "inplacedrain914") }()
				synctest.Wait()
				select {
				case err := <-reloadDone:
					t.Fatalf("in-place ReloadPlugin returned before old handler exited: %v", err)
				default:
				}
				if oldInst.closeCalls.Load() != 0 || oldInst.closed.Load() || newInst.closeCalls.Load() != 0 {
					t.Fatalf("instances closed during in-place drain: old close=%d closed=%v new close=%d",
						oldInst.closeCalls.Load(), oldInst.closed.Load(), newInst.closeCalls.Load())
				}
				if got, ok := h.Get("inplacedrain914"); !ok || got != oldInst {
					t.Fatalf("instance changed during in-place drain: got=%v ok=%v", got, ok)
				}

				release()
				select {
				case err := <-handlerDone:
					if err != nil {
						t.Fatalf("old handler error: %v", err)
					}
				case <-time.After(time.Second):
					t.Fatalf("%s handler did not finish", kind)
				}
				select {
				case err := <-reloadDone:
					if err != nil {
						t.Fatalf("in-place ReloadPlugin: %v", err)
					}
				case <-time.After(time.Second):
					t.Fatal("in-place ReloadPlugin did not finish after handler exit")
				}
				if reloads.Load() != 1 {
					t.Fatalf("reload hook calls = %d, want 1", reloads.Load())
				}
				if oldInst.sawClosed.Load() {
					t.Fatal("old handler resumed on closed instance")
				}
				if oldInst.closeCalls.Load() != 1 || !oldInst.closed.Load() {
					t.Fatalf("old instance close=%d closed=%v, want 1/true",
						oldInst.closeCalls.Load(), oldInst.closed.Load())
				}
				if newInst.closeCalls.Load() != 0 {
					t.Fatalf("new instance closed during successful reload: %d", newInst.closeCalls.Load())
				}
				if got, ok := h.Get("inplacedrain914"); !ok || got != newInst {
					t.Fatalf("instance after reload = %v/%v, want newInst", got, ok)
				}
			})
		})
	}
}

// TestInPlaceReloadAbortPreservesOldStateAndRetrySucceeds914 覆盖审查发现 2：
// 原位 Reload 排空取消/超时必须保留旧实例、配置、matcher 注册与 Bus 订阅，
// 释放旧 handler 后可重试成功。
func TestInPlaceReloadAbortPreservesOldStateAndRetrySucceeds914(t *testing.T) {
	for _, kind := range []string{"bus", "dispatch"} {
		for _, mode := range []string{"cancel", "deadline"} {
			t.Run(kind+"/"+mode, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					bus := NewBus()
					eng := engine.New()
					reg := NewRegistry()
					oldInst := newIssue914Receiver()
					oldInst.block.Store(true)
					var reloadMu sync.Mutex
					var seenModes []string
					var hookReturned = make(chan struct{}, 2)
					var machine atomic.Int32
					var hits atomic.Int32
					if err := reg.Register(func() *Descriptor {
						return &Descriptor{
							Manifest: testManifest("inplaceabort914", ScopeAccount),
							Setup: func(pctx *Context) (any, error) {
								pctx.Bus.Subscribe("abort.event", func(context.Context, any) error {
									return oldInst.HandlePluginEvent(context.Background(), event.Event{ID: "bus"}, issue914Emitter{})
								})
								pctx.Engine.OnCommand(event.KindGroupMessage, "reload-hit").ID("inplaceabort914/hit").Handle(func(*engine.Context) error {
									hits.Add(1)
									return nil
								})
								return oldInst, nil
							},
							Reload: func(prev any, pctx *Context) (any, error) {
								if prev != oldInst {
									t.Errorf("Reload prev = %#v, want oldInst", prev)
								}
								reloadMu.Lock()
								seenModes = append(seenModes, pctx.Config["mode"].(string))
								reloadMu.Unlock()
								next := newIssue914Receiver()
								hookReturned <- struct{}{}
								machine.Add(1)
								return next, nil
							},
						}
					}); err != nil {
						t.Fatalf("Register: %v", err)
					}
					var releaseOnce sync.Once
					releaseOld := func() { releaseOnce.Do(func() { close(oldInst.release) }) }
					account := identityForTest()
					h, err := NewHost(HostConfig{
						Scope: ScopeAccount, Account: &account, Registry: reg,
						Engine: eng, Bus: bus,
						Config: map[string]map[string]any{
							"inplaceabort914": {"mode": "initial"},
						},
					})
					if err != nil {
						t.Fatalf("NewHost: %v", err)
					}
					t.Cleanup(func() {
						releaseOld()
						_ = h.Stop(context.Background())
					})
					if err := h.Start(context.Background()); err != nil {
						t.Fatalf("Start: %v", err)
					}

					handlerDone := make(chan error, 1)
					if kind == "bus" {
						go func() { handlerDone <- bus.Publish(context.Background(), "abort.event", nil) }()
					} else {
						go func() {
							handlerDone <- h.DispatchEvent(context.Background(), event.Event{ID: "old"}, issue914Emitter{})
						}()
					}
					select {
					case <-oldInst.entered:
					case <-time.After(time.Second):
						t.Fatalf("%s handler did not start", kind)
					}

					var reloadCtx context.Context
					var cancel context.CancelFunc
					if mode == "deadline" {
						reloadCtx, cancel = context.WithTimeout(context.Background(), time.Second)
					} else {
						reloadCtx, cancel = context.WithCancel(context.Background())
					}
					defer cancel()
					opDone := make(chan error, 1)
					go func() {
						opDone <- h.ReloadPluginConfig(reloadCtx, "inplaceabort914", map[string]any{"mode": "attempt"})
					}()
					select {
					case <-hookReturned:
					case <-time.After(time.Second):
						t.Fatal("in-place reload hook did not run")
					}
					synctest.Wait()
					select {
					case err := <-opDone:
						t.Fatalf("ReloadPluginConfig returned while old handler blocked: %v", err)
					default:
					}
					if mode == "cancel" {
						cancel()
					} else {
						// synctest 虚拟时钟推进触发 Reload ctx deadline。
						time.Sleep(2 * time.Second)
					}
					var opErr error
					select {
					case opErr = <-opDone:
					case <-time.After(time.Second):
						t.Fatalf("%s abort did not return after context expired", mode)
					}
					if mode == "cancel" && !errors.Is(opErr, context.Canceled) {
						t.Fatalf("cancel reload error = %v, want context.Canceled", opErr)
					}
					if mode == "deadline" && !errors.Is(opErr, context.DeadlineExceeded) {
						t.Fatalf("deadline reload error = %v, want context.DeadlineExceeded", opErr)
					}
					if !isPluginDrainError(opErr) {
						t.Fatalf("aborted reload error = %v, want drain error", opErr)
					}
					if got, ok := h.Get("inplaceabort914"); !ok || got != oldInst {
						t.Fatalf("instance after aborted in-place reload = %v/%v, want oldInst", got, ok)
					}
					if oldInst.closeCalls.Load() != 0 || oldInst.closed.Load() {
						t.Fatalf("old instance closed during aborted reload: close=%d closed=%v",
							oldInst.closeCalls.Load(), oldInst.closed.Load())
					}
					if got := h.contextFor(context.Background(), "inplaceabort914").Config["mode"]; got != "initial" {
						t.Fatalf("config after aborted reload = %v, want initial", got)
					}
					reloadMu.Lock()
					if len(seenModes) != 1 || seenModes[0] != "attempt" {
						t.Fatalf("reload hook config modes = %v, want [attempt]", seenModes)
					}
					reloadMu.Unlock()

					// 中止不得丢失旧 Bus 订阅、Dispatch 分发或 Engine matcher 注册。
					releaseOld()
					select {
					case err := <-handlerDone:
						if err != nil {
							t.Fatalf("old handler error: %v", err)
						}
					case <-time.After(time.Second):
						t.Fatalf("%s old handler did not finish", kind)
					}
					if oldInst.sawClosed.Load() {
						t.Fatal("old handler resumed on closed instance")
					}
					if kind == "bus" {
						if err := bus.Publish(context.Background(), "abort.event", nil); err != nil {
							t.Fatalf("Publish after aborted reload: %v", err)
						}
					} else {
						if err := h.DispatchEvent(context.Background(), event.Event{ID: "again"}, issue914Emitter{}); err != nil {
							t.Fatalf("DispatchEvent after aborted reload: %v", err)
						}
					}
					if oldInst.calls.Load() < 2 {
						t.Fatalf("old instance did not receive restored delivery: calls=%d", oldInst.calls.Load())
					}
					if err := eng.Process(context.Background(), lifecycleEvent("/reload-hit")); err != nil {
						t.Fatalf("process preserved matcher: %v", err)
					}
					if hits.Load() != 1 {
						t.Fatalf("preserved matcher hits = %d, want 1", hits.Load())
					}

					// 释放旧 handler 后重试原位重载成功，并应用新配置。
					if err := h.ReloadPluginConfig(context.Background(), "inplaceabort914", map[string]any{"mode": "final"}); err != nil {
						t.Fatalf("retry ReloadPluginConfig: %v", err)
					}
					reloadMu.Lock()
					seenCopy := append([]string(nil), seenModes...)
					reloadMu.Unlock()
					if len(seenCopy) != 2 || seenCopy[0] != "attempt" || seenCopy[1] != "final" {
						t.Fatalf("reload hook config modes after retry = %v, want [attempt final]", seenCopy)
					}
					if oldInst.closeCalls.Load() != 1 || !oldInst.closed.Load() {
						t.Fatalf("old instance after retry: close=%d closed=%v, want 1/true",
							oldInst.closeCalls.Load(), oldInst.closed.Load())
					}
					if got, ok := h.Get("inplaceabort914"); !ok || got == oldInst {
						t.Fatalf("instance after retry still old/missing: ok=%v same=%v", ok, got == oldInst)
					}
					if got := h.contextFor(context.Background(), "inplaceabort914").Config["mode"]; got != "final" {
						t.Fatalf("config after retry = %v, want final", got)
					}
					if machine.Load() != 2 {
						t.Fatalf("reload machine count = %d, want 2", machine.Load())
					}
				})
			})
		}
	}
}

// TestInPlaceReloadReplacementRollbackDrainsNewEpochHandlers914 覆盖审查发现 1：
// Reload 钩子在新 epoch 注册的 Bus handler 仍在运行时，失败回滚/超时迟到清理
// 不得关闭替换实例；必须先排空该 epoch 的 handler，且不等待旧 epoch 的阻塞
// handler。
func TestInPlaceReloadReplacementRollbackDrainsNewEpochHandlers914(t *testing.T) {
	t.Run("drain-failure-cancel", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			bus := NewBus()
			reg := NewRegistry()
			oldInst := newIssue914Receiver()
			nextInst := newIssue914Receiver()
			nextInst.block.Store(true)
			var releaseOnce sync.Once
			releaseNext := func() { releaseOnce.Do(func() { close(nextInst.release) }) }
			hookReturned := make(chan struct{})
			pubDone := make(chan error, 1)
			if err := reg.Register(func() *Descriptor {
				return &Descriptor{
					Manifest: testManifest("newepochdrain914", ScopeAccount),
					Setup:    func(*Context) (any, error) { return oldInst, nil },
					Reload: func(prev any, pctx *Context) (any, error) {
						pctx.Bus.Subscribe("newepoch.event", func(context.Context, any) error {
							return nextInst.HandlePluginEvent(context.Background(), event.Event{ID: "new"}, issue914Emitter{})
						})
						go func() { pubDone <- bus.Publish(context.Background(), "newepoch.event", nil) }()
						select {
						case <-nextInst.entered:
						case <-time.After(time.Second):
							return nil, errors.New("new-epoch handler did not start")
						}
						close(hookReturned)
						return nextInst, nil
					},
				}
			}); err != nil {
				t.Fatalf("Register: %v", err)
			}
			account := identityForTest()
			h, err := NewHost(HostConfig{
				Scope: ScopeAccount, Account: &account, Registry: reg, Bus: bus,
			})
			if err != nil {
				t.Fatalf("NewHost: %v", err)
			}
			t.Cleanup(func() {
				releaseNext()
				_ = h.Stop(context.Background())
			})
			if err := h.Start(context.Background()); err != nil {
				t.Fatalf("Start: %v", err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			reloadDone := make(chan error, 1)
			go func() { reloadDone <- h.ReloadPlugin(ctx, "newepochdrain914") }()
			select {
			case <-hookReturned:
			case <-time.After(time.Second):
				t.Fatal("reload hook did not return")
			}
			synctest.Wait()
			select {
			case err := <-reloadDone:
				t.Fatalf("ReloadPlugin returned before cancel while new-epoch handler blocked: %v", err)
			default:
			}
			cancel()
			select {
			case err := <-reloadDone:
				if !errors.Is(err, context.Canceled) || !isPluginDrainError(err) {
					t.Fatalf("ReloadPlugin cancel error = %v, want drain context.Canceled", err)
				}
			case <-time.After(time.Second):
				t.Fatal("ReloadPlugin cancel did not abort drain promptly")
			}
			if nextInst.closeCalls.Load() != 0 || nextInst.closed.Load() {
				t.Fatalf("replacement closed while new-epoch handler blocked: close=%d closed=%v",
					nextInst.closeCalls.Load(), nextInst.closed.Load())
			}
			if oldInst.closeCalls.Load() != 0 || oldInst.closed.Load() {
				t.Fatalf("old instance closed on aborted reload: close=%d closed=%v",
					oldInst.closeCalls.Load(), oldInst.closed.Load())
			}
			if got, ok := h.Get("newepochdrain914"); !ok || got != oldInst {
				t.Fatalf("instance after aborted reload = %v/%v, want oldInst", got, ok)
			}

			releaseNext()
			select {
			case err := <-pubDone:
				if err != nil {
					t.Fatalf("new-epoch publish error: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("new-epoch handler did not finish")
			}
			synctest.Wait()
			if nextInst.sawClosed.Load() {
				t.Fatal("new-epoch handler resumed on closed replacement instance")
			}
			if nextInst.closeCalls.Load() != 1 || !nextInst.closed.Load() {
				t.Fatalf("replacement after drain = close=%d closed=%v, want 1/true",
					nextInst.closeCalls.Load(), nextInst.closed.Load())
			}
			if oldInst.closeCalls.Load() != 0 || oldInst.closed.Load() {
				t.Fatalf("old instance mutated after new-epoch rollback: close=%d closed=%v",
					oldInst.closeCalls.Load(), oldInst.closed.Load())
			}
		})
	})

	t.Run("reload-hook-error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			bus := NewBus()
			reg := NewRegistry()
			oldInst := newIssue914Receiver()
			nextInst := newIssue914Receiver()
			nextInst.block.Store(true)
			var releaseOnce sync.Once
			releaseNext := func() { releaseOnce.Do(func() { close(nextInst.release) }) }
			errHookBoom := errors.New("new-epoch hook boom 914")
			hookReturned := make(chan struct{})
			pubDone := make(chan error, 1)
			if err := reg.Register(func() *Descriptor {
				return &Descriptor{
					Manifest: testManifest("newepocherr914", ScopeAccount),
					Setup:    func(*Context) (any, error) { return oldInst, nil },
					Reload: func(prev any, pctx *Context) (any, error) {
						pctx.Bus.Subscribe("newepocherr.event", func(context.Context, any) error {
							return nextInst.HandlePluginEvent(context.Background(), event.Event{ID: "new"}, issue914Emitter{})
						})
						go func() { pubDone <- bus.Publish(context.Background(), "newepocherr.event", nil) }()
						select {
						case <-nextInst.entered:
						case <-time.After(time.Second):
							return nil, errors.New("new-epoch handler did not start")
						}
						close(hookReturned)
						return nextInst, errHookBoom
					},
				}
			}); err != nil {
				t.Fatalf("Register: %v", err)
			}
			account := identityForTest()
			h, err := NewHost(HostConfig{
				Scope: ScopeAccount, Account: &account, Registry: reg, Bus: bus,
			})
			if err != nil {
				t.Fatalf("NewHost: %v", err)
			}
			t.Cleanup(func() {
				releaseNext()
				_ = h.Stop(context.Background())
			})
			if err := h.Start(context.Background()); err != nil {
				t.Fatalf("Start: %v", err)
			}
			reloadDone := make(chan error, 1)
			go func() { reloadDone <- h.ReloadPlugin(context.Background(), "newepocherr914") }()
			select {
			case <-hookReturned:
			case <-time.After(time.Second):
				t.Fatal("reload hook did not return")
			}
			synctest.Wait()
			if nextInst.closeCalls.Load() != 0 || nextInst.closed.Load() {
				t.Fatalf("replacement closed while new-epoch handler blocked: close=%d closed=%v",
					nextInst.closeCalls.Load(), nextInst.closed.Load())
			}

			releaseNext()
			select {
			case err := <-pubDone:
				if err != nil {
					t.Fatalf("new-epoch publish error: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("new-epoch handler did not finish")
			}
			select {
			case err := <-reloadDone:
				if !errors.Is(err, errHookBoom) {
					t.Fatalf("ReloadPlugin error = %v, want hook boom", err)
				}
			case <-time.After(time.Second):
				t.Fatal("ReloadPlugin did not finish after hook error")
			}
			synctest.Wait()
			if nextInst.sawClosed.Load() {
				t.Fatal("new-epoch handler resumed on closed replacement instance")
			}
			if nextInst.closeCalls.Load() != 1 || !nextInst.closed.Load() {
				t.Fatalf("replacement after drain = close=%d closed=%v, want 1/true",
					nextInst.closeCalls.Load(), nextInst.closed.Load())
			}
			if got, ok := h.Get("newepocherr914"); !ok || got != oldInst {
				t.Fatalf("instance after hook error = %v/%v, want oldInst", got, ok)
			}
		})
	})

	t.Run("timeout-late-close", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			hooks, cancels := manualTimeoutHook()
			bus := NewBus()
			reg := NewRegistry()
			oldInst := newIssue914Receiver()
			nextInst := newIssue914Receiver()
			nextInst.block.Store(true)
			var releaseNextOnce, releaseHookOnce sync.Once
			releaseHookCh := make(chan struct{})
			releaseNext := func() { releaseNextOnce.Do(func() { close(nextInst.release) }) }
			releaseHook := func() { releaseHookOnce.Do(func() { close(releaseHookCh) }) }
			hookPaused := make(chan struct{})
			pubDone := make(chan error, 1)
			if err := reg.Register(func() *Descriptor {
				return &Descriptor{
					Manifest: testManifest("newepochtimeout914", ScopeAccount),
					Setup:    func(*Context) (any, error) { return oldInst, nil },
					Reload: func(prev any, pctx *Context) (any, error) {
						pctx.Bus.Subscribe("newepochtimeout.event", func(context.Context, any) error {
							return nextInst.HandlePluginEvent(context.Background(), event.Event{ID: "new"}, issue914Emitter{})
						})
						go func() { pubDone <- bus.Publish(context.Background(), "newepochtimeout.event", nil) }()
						select {
						case <-nextInst.entered:
						case <-time.After(time.Second):
							return nil, errors.New("new-epoch handler did not start")
						}
						close(hookPaused)
						<-releaseHookCh
						return nextInst, nil
					},
				}
			}); err != nil {
				t.Fatalf("Register: %v", err)
			}
			account := identityForTest()
			h, err := newHostWithHooks(HostConfig{
				Scope: ScopeAccount, Account: &account, Registry: reg, Bus: bus,
			}, hooks)
			if err != nil {
				t.Fatalf("NewHost: %v", err)
			}
			t.Cleanup(func() {
				releaseHook()
				releaseNext()
				_ = h.Stop(context.Background())
			})
			if err := h.Start(context.Background()); err != nil {
				t.Fatalf("Start: %v", err)
			}
			// 消费 Start 的 Setup timeout cancel。
			for {
				select {
				case cancel := <-cancels:
					cancel()
				default:
					goto reload
				}
			}
		reload:
			reloadDone := make(chan error, 1)
			go func() { reloadDone <- h.ReloadPlugin(context.Background(), "newepochtimeout914") }()
			select {
			case <-hookPaused:
			case <-time.After(time.Second):
				t.Fatal("reload hook did not pause")
			}
			select {
			case cancel := <-cancels:
				cancel()
			case <-time.After(time.Second):
				t.Fatal("reload timeout cancel missing")
			}
			select {
			case err := <-reloadDone:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("timed-out ReloadPlugin error = %v, want context.Canceled", err)
				}
			case <-time.After(time.Second):
				t.Fatal("timed-out ReloadPlugin did not return")
			}
			if nextInst.closeCalls.Load() != 0 || nextInst.closed.Load() {
				t.Fatalf("replacement closed before late Reload hook returned: close=%d closed=%v",
					nextInst.closeCalls.Load(), nextInst.closed.Load())
			}

			releaseHook()
			synctest.Wait()
			if nextInst.closeCalls.Load() != 0 || nextInst.closed.Load() {
				t.Fatalf("late replacement closed while new-epoch handler blocked: close=%d closed=%v",
					nextInst.closeCalls.Load(), nextInst.closed.Load())
			}
			releaseNext()
			select {
			case err := <-pubDone:
				if err != nil {
					t.Fatalf("new-epoch publish error: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("new-epoch handler did not finish")
			}
			synctest.Wait()
			if nextInst.sawClosed.Load() {
				t.Fatal("late new-epoch handler resumed on closed replacement instance")
			}
			if nextInst.closeCalls.Load() != 1 || !nextInst.closed.Load() {
				t.Fatalf("late replacement after drain = close=%d closed=%v, want 1/true",
					nextInst.closeCalls.Load(), nextInst.closed.Load())
			}
			h.mu.Lock()
			late := h.lateSetups["newepochtimeout914"]
			h.mu.Unlock()
			if late {
				t.Fatal("late setup fence not cleared after replacement drain/close")
			}
			if oldInst.closeCalls.Load() != 0 {
				t.Fatalf("old instance closed during timed-out reload: %d", oldInst.closeCalls.Load())
			}
			if got, ok := h.Get("newepochtimeout914"); !ok || got != oldInst {
				t.Fatalf("instance after timeout = %v/%v, want oldInst", got, ok)
			}
		})
	})
}

// TestContextCallbackPropagatesContextValuesAndSurvivesCancellation914 覆盖
// 审查发现 3：Start/Reload 上下文值必须传递到 pctx.ReloadPlugin/DisablePlugin/
// EnablePlugin 触发的钩子，且取消原始操作上下文不得污染已存回调。
func TestContextCallbackPropagatesContextValuesAndSurvivesCancellation914(t *testing.T) {
	type ctxKey struct{}
	type observation struct {
		hook   string
		value  any
		ctxErr error
	}
	synctest.Test(t, func(t *testing.T) {
		reg := NewRegistry()
		var mu sync.Mutex
		var observations []observation
		var pctxStart, pctxReload *Context
		observe := func(hook string, pctx *Context) {
			mu.Lock()
			observations = append(observations, observation{
				hook:   hook,
				value:  pctx.Ctx.Value(ctxKey{}),
				ctxErr: pctx.Ctx.Err(),
			})
			mu.Unlock()
		}
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("ctxprop914", ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					observe("setup", pctx)
					if pctxStart == nil {
						pctxStart = pctx
					}
					return "ctxprop914", nil
				},
				Activate: func(pctx *Context) error {
					observe("activate", pctx)
					return nil
				},
				Reload: func(prev any, pctx *Context) (any, error) {
					observe("reload", pctx)
					pctxReload = pctx
					return prev, nil
				},
				Deactivate: func(pctx *Context) error {
					observe("deactivate", pctx)
					return nil
				},
				Teardown: func(pctx *Context) error {
					observe("teardown", pctx)
					return nil
				},
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		account := identityForTest()
		h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		t.Cleanup(func() { _ = h.Stop(context.Background()) })

		startCtx, cancelStart := context.WithCancel(context.WithValue(context.Background(), ctxKey{}, "start"))
		if err := h.Start(startCtx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		cancelStart() // 原始 Start 上下文取消后，已存回调不得被污染。

		if err := pctxStart.ReloadPlugin("ctxprop914"); err != nil {
			t.Fatalf("pctx.ReloadPlugin: %v", err)
		}
		if err := pctxStart.DisablePlugin("ctxprop914"); err != nil {
			t.Fatalf("pctx.DisablePlugin: %v", err)
		}
		if err := pctxStart.EnablePlugin("ctxprop914"); err != nil {
			t.Fatalf("pctx.EnablePlugin: %v", err)
		}

		reloadCtx, cancelReload := context.WithCancel(context.WithValue(context.Background(), ctxKey{}, "reload"))
		if err := h.ReloadPlugin(reloadCtx, "ctxprop914"); err != nil {
			t.Fatalf("direct ReloadPlugin: %v", err)
		}
		if pctxReload == nil {
			t.Fatal("Reload hook did not expose Context")
		}
		cancelReload() // Reload 上下文取消后，该次 Reload 暴露的回调仍需可用。
		if err := pctxReload.DisablePlugin("ctxprop914"); err != nil {
			t.Fatalf("reload-pctx.DisablePlugin after cancel: %v", err)
		}
		if err := pctxReload.EnablePlugin("ctxprop914"); err != nil {
			t.Fatalf("reload-pctx.EnablePlugin after cancel: %v", err)
		}

		mu.Lock()
		got := append([]observation(nil), observations...)
		mu.Unlock()
		want := []struct {
			hook  string
			value string
		}{
			{"setup", "start"},
			{"activate", "start"},
			{"reload", "start"},
			{"deactivate", "start"},
			{"teardown", "start"},
			{"setup", "start"},
			{"activate", "start"},
			{"reload", "reload"},
			{"deactivate", "reload"},
			{"teardown", "reload"},
			{"setup", "reload"},
			{"activate", "reload"},
		}
		if len(got) != len(want) {
			t.Fatalf("hook observations = %d, want %d: %+v", len(got), len(want), got)
		}
		for i, w := range want {
			if got[i].hook != w.hook || got[i].value != w.value || got[i].ctxErr != nil {
				t.Fatalf("observation[%d] = %+v, want hook=%s value=%s ctxErr=nil", i, got[i], w.hook, w.value)
			}
		}
	})
}

// TestDirectHostLifecycleCallsFromHooksRejectedWithAnyContext914 覆盖审查发现 4：
// 生命周期钩子内直接调用 Host 生命周期 API，无论传入 pctx.Ctx 还是全新
// context.Background()，都必须快速返回 ErrLifecycleReentrant，而不是等待
// 自己持有的 opMu 直到超时。
func TestDirectHostLifecycleCallsFromHooksRejectedWithAnyContext914(t *testing.T) {
	hookNames := []string{"setup", "activate", "reload", "deactivate", "teardown"}
	ctxModes := []string{"pctx", "background"}
	ops := []string{"disable", "reload", "enable"}
	for _, hook := range hookNames {
		for _, ctxMode := range ctxModes {
			for _, op := range ops {
				t.Run(hook+"/"+ctxMode+"/"+op, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						reg := NewRegistry()
						var h *Host
						var directErr error
						invoke := func(pctx *Context) {
							callCtx := context.Background()
							if ctxMode == "pctx" {
								callCtx = pctx.Ctx
							}
							switch op {
							case "disable":
								directErr = h.DisablePlugin(callCtx, "directfresh914")
							case "reload":
								directErr = h.ReloadPlugin(callCtx, "directfresh914")
							case "enable":
								directErr = h.EnablePlugin(callCtx, "directfresh914")
							}
						}
						if err := reg.Register(func() *Descriptor {
							return &Descriptor{
								Manifest: testManifest("directfresh914", ScopeAccount),
								Setup: func(pctx *Context) (any, error) {
									if hook == "setup" {
										invoke(pctx)
									}
									return "directfresh914", nil
								},
								Activate: func(pctx *Context) error {
									if hook == "activate" {
										invoke(pctx)
									}
									return nil
								},
								Reload: func(prev any, pctx *Context) (any, error) {
									if hook == "reload" {
										invoke(pctx)
									}
									return prev, nil
								},
								Deactivate: func(pctx *Context) error {
									if hook == "deactivate" {
										invoke(pctx)
									}
									return nil
								},
								Teardown: func(pctx *Context) error {
									if hook == "teardown" {
										invoke(pctx)
									}
									return nil
								},
							}
						}); err != nil {
							t.Fatalf("Register: %v", err)
						}
						account := identityForTest()
						var err error
						h, err = NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg})
						if err != nil {
							t.Fatalf("NewHost: %v", err)
						}
						runGuarded := func(name string, fn func() error) error {
							done := make(chan error, 1)
							go func() { done <- fn() }()
							select {
							case err := <-done:
								return err
							case <-time.After(time.Second):
								t.Fatalf("%s: direct lifecycle call from %s/%s deadlocked", name, hook, ctxMode)
								return nil
							}
						}
						ctx := context.Background()
						if err := runGuarded("Start", func() error { return h.Start(ctx) }); err != nil {
							t.Fatalf("Start: %v", err)
						}
						switch hook {
						case "setup", "activate":
							if directErr == nil {
								t.Fatalf("hook %s/%s did not invoke direct call", hook, op)
							}
						case "reload":
							if err := runGuarded("ReloadPlugin", func() error { return h.ReloadPlugin(ctx, "directfresh914") }); err != nil {
								t.Fatalf("ReloadPlugin: %v", err)
							}
						case "deactivate", "teardown":
							if err := runGuarded("Stop", func() error { return h.Stop(ctx) }); err != nil {
								t.Fatalf("Stop: %v", err)
							}
						}
						if !errors.Is(directErr, ErrLifecycleReentrant) {
							t.Fatalf("direct %s from %s/%s error = %v, want ErrLifecycleReentrant", op, hook, ctxMode, directErr)
						}
						if hook == "setup" || hook == "activate" || hook == "reload" {
							if err := runGuarded("cleanup Stop", func() error { return h.Stop(ctx) }); err != nil {
								t.Fatalf("cleanup Stop: %v", err)
							}
						}
					})
				})
			}
		}
	}
}

// TestDirectHostLifecycleCallFromBusHandlerFreshContextRejected914 覆盖审查
// 发现 4 的附注：Bus handler 使用全新 context.Background() 直接调用 Host
// 生命周期 API 必须快速返回 ErrLifecycleReentrant（使用 handler ctx 的 #608
// 语义保持不变，由 TestHostDisableFromBusHandlerDoesNotDeadlock608 覆盖）。
func TestDirectHostLifecycleCallFromBusHandlerFreshContextRejected914(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bus := NewBus()
		reg := NewRegistry()
		var h *Host
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("busfresh914", ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					pctx.Bus.Subscribe("fresh.event", func(context.Context, any) error {
						return h.DisablePlugin(context.Background(), "busfresh914")
					})
					return "busfresh914", nil
				},
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		account := identityForTest()
		var err error
		h, err = NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg, Bus: bus})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		t.Cleanup(func() { _ = h.Stop(context.Background()) })
		if err := h.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		done := make(chan error, 1)
		go func() { done <- bus.Publish(context.Background(), "fresh.event", nil) }()
		select {
		case err := <-done:
			if !errors.Is(err, ErrLifecycleReentrant) {
				t.Fatalf("bus fresh-context DisablePlugin error = %v, want ErrLifecycleReentrant", err)
			}
		case <-time.After(time.Second):
			t.Fatal("bus handler fresh-context lifecycle call deadlocked")
		}
		if got, ok := h.Get("busfresh914"); !ok || got != "busfresh914" {
			t.Fatalf("plugin mutated after rejected bus fresh-context call: %v/%v", got, ok)
		}
	})
}

// TestExternalContextCallbackDrainsInFlightHandler914 覆盖复审发现 1：外部
// goroutine 调用 pctx.DisablePlugin 时目标插件有无关的在途 Bus/Dispatch
// handler，回调不得被全局 hasActiveHandler 误判为重入，必须按自身 context
// 等待排空后成功停用。
func TestExternalContextCallbackDrainsInFlightHandler914(t *testing.T) {
	for _, kind := range []string{"bus", "dispatch"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				bus := NewBus()
				reg := NewRegistry()
				receiver := newIssue914Receiver()
				receiver.block.Store(true)
				var releaseOnce sync.Once
				release := func() { releaseOnce.Do(func() { close(receiver.release) }) }
				var pctxRef *Context
				if err := reg.Register(func() *Descriptor {
					return &Descriptor{
						Manifest: testManifest("extcallback914", ScopeAccount),
						Setup: func(pctx *Context) (any, error) {
							pctxRef = pctx
							pctx.Bus.Subscribe("extcallback.event", func(context.Context, any) error {
								return receiver.HandlePluginEvent(context.Background(), event.Event{ID: "bus"}, issue914Emitter{})
							})
							return receiver, nil
						},
					}
				}); err != nil {
					t.Fatalf("Register: %v", err)
				}
				account := identityForTest()
				h, err := NewHost(HostConfig{
					Scope: ScopeAccount, Account: &account, Registry: reg, Bus: bus,
				})
				if err != nil {
					t.Fatalf("NewHost: %v", err)
				}
				t.Cleanup(func() {
					release()
					_ = h.Stop(context.Background())
				})
				if err := h.Start(context.Background()); err != nil {
					t.Fatalf("Start: %v", err)
				}

				handlerDone := make(chan error, 1)
				if kind == "bus" {
					go func() { handlerDone <- bus.Publish(context.Background(), "extcallback.event", nil) }()
				} else {
					go func() {
						handlerDone <- h.DispatchEvent(context.Background(), event.Event{ID: "e"}, issue914Emitter{})
					}()
				}
				select {
				case <-receiver.entered:
				case <-time.After(time.Second):
					t.Fatalf("%s handler did not start", kind)
				}

				cbDone := make(chan error, 1)
				go func() { cbDone <- pctxRef.DisablePlugin("extcallback914") }()
				synctest.Wait()
				select {
				case err := <-cbDone:
					t.Fatalf("external pctx.DisablePlugin returned early instead of draining: %v", err)
				default:
				}
				if _, ok := h.Get("extcallback914"); !ok {
					t.Fatal("plugin removed while in-flight handler still blocked")
				}

				release()
				select {
				case err := <-handlerDone:
					if err != nil {
						t.Fatalf("handler error: %v", err)
					}
				case <-time.After(time.Second):
					t.Fatalf("%s handler did not finish", kind)
				}
				select {
				case err := <-cbDone:
					if err != nil {
						t.Fatalf("external pctx.DisablePlugin error = %v, want nil", err)
					}
				case <-time.After(time.Second):
					t.Fatal("external pctx.DisablePlugin did not finish after handler exit")
				}
				if receiver.sawClosed.Load() {
					t.Fatal("handler resumed on closed instance")
				}
				if !h.Disabled("extcallback914") || h.Loaded("extcallback914") {
					t.Fatalf("state after external disable: disabled=%v loaded=%v",
						h.Disabled("extcallback914"), h.Loaded("extcallback914"))
				}
			})
		})
	}
}

// TestExternalContextCallbackNotPoisonedByLateTimedOutHook914 覆盖复审发现 1：
// 另一个插件的超时迟到钩子 goroutine 长期未退出导致 hookDepth>0 时，外部
// goroutine 的 pctx.DisablePlugin 不得被全局 hookDepth 检查拒绝，必须正常成功。
func TestExternalContextCallbackNotPoisonedByLateTimedOutHook914(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hooks, cancels := manualTimeoutHook()
		bus := NewBus()
		reg := NewRegistry()
		var pctxA *Context
		lateEntered := make(chan struct{})
		releaseLate := make(chan struct{})
		var releaseLateOnce sync.Once
		release := func() { releaseLateOnce.Do(func() { close(releaseLate) }) }
		cleared := make(chan string, 1)
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("aload914", ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					pctxA = pctx
					return "a", nil
				},
			}
		}); err != nil {
			t.Fatalf("Register a: %v", err)
		}
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("bload914", ScopeAccount),
				Setup: func(*Context) (any, error) {
					close(lateEntered)
					<-releaseLate
					return "b", nil
				},
			}
		}); err != nil {
			t.Fatalf("Register b: %v", err)
		}
		account := identityForTest()
		h, err := newHostWithHooks(HostConfig{
			Scope: ScopeAccount, Account: &account, Registry: reg, Bus: bus,
			Disabled:     map[string]bool{"bload914": true},
			SetupTimeout: 20 * time.Millisecond,
		}, hooks)
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		t.Cleanup(func() {
			release()
			_ = h.Stop(context.Background())
		})
		h.onLateSetupClear = func(name string) { cleared <- name }
		if err := h.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		// 消费 Start 的 Setup timeout cancel。
		for {
			select {
			case cancel := <-cancels:
				cancel()
			default:
				goto enableLate
			}
		}
	enableLate:
		enableDone := make(chan error, 1)
		go func() { enableDone <- h.EnablePlugin(context.Background(), "bload914") }()
		select {
		case <-lateEntered:
		case <-time.After(time.Second):
			t.Fatal("late plugin Setup did not start")
		}
		select {
		case cancel := <-cancels:
			cancel()
		case <-time.After(time.Second):
			t.Fatal("EnablePlugin timeout cancel missing")
		}
		select {
		case err := <-enableDone:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("timed-out EnablePlugin error = %v, want context.Canceled", err)
			}
		case <-time.After(time.Second):
			t.Fatal("timed-out EnablePlugin did not return")
		}
		h.mu.Lock()
		late := h.lateSetups["bload914"]
		h.mu.Unlock()
		if !late {
			t.Fatal("timed-out Setup did not fence late setup")
		}

		// 迟到钩子仍在运行（hookDepth > 0），外部回调必须直接成功而不是 ErrReentrant。
		if pctxA == nil {
			t.Fatal("plugin a did not capture Context")
		}
		if err := pctxA.DisablePlugin("aload914"); err != nil {
			t.Fatalf("external pctx.DisablePlugin while late hook active = %v, want nil", err)
		}
		if !h.Disabled("aload914") || h.Loaded("aload914") {
			t.Fatalf("plugin a not disabled: disabled=%v loaded=%v",
				h.Disabled("aload914"), h.Loaded("aload914"))
		}
		release()
		select {
		case got := <-cleared:
			if got != "bload914" {
				t.Fatalf("late setup cleared plugin = %q, want bload914", got)
			}
		case <-time.After(time.Second):
			t.Fatal("late setup fence not cleared after hook exit")
		}
	})
}

// TestSetupTimeoutLateInstanceDrainsEpochBeforeClose914 覆盖复审发现 2：
// Setup 超时后迟到返回的实例必须等待尝试 epoch 注册的 Bus handler 退出后再
// 关闭，并且 late-setup fence 只能在排空/关闭完成后解除。
func TestSetupTimeoutLateInstanceDrainsEpochBeforeClose914(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hooks, cancels := manualTimeoutHook()
		bus := NewBus()
		reg := NewRegistry()
		lateInst := newIssue914Receiver()
		lateInst.block.Store(true)
		var releaseHookOnce, releaseHandlerOnce sync.Once
		releaseSetup := make(chan struct{})
		releaseHook := func() { releaseHookOnce.Do(func() { close(releaseSetup) }) }
		releaseHandler := func() { releaseHandlerOnce.Do(func() { close(lateInst.release) }) }
		hookPaused := make(chan struct{})
		pubDone := make(chan error, 1)
		cleared := make(chan string, 1)
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("setuptimeout914", ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					pctx.Bus.Subscribe("setuptimeout.event", func(context.Context, any) error {
						return lateInst.HandlePluginEvent(context.Background(), event.Event{ID: "late"}, issue914Emitter{})
					})
					go func() { pubDone <- bus.Publish(context.Background(), "setuptimeout.event", nil) }()
					select {
					case <-lateInst.entered:
					case <-time.After(time.Second):
						return nil, errors.New("late setup handler did not start")
					}
					close(hookPaused)
					<-releaseSetup
					return lateInst, nil
				},
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		account := identityForTest()
		h, err := newHostWithHooks(HostConfig{
			Scope: ScopeAccount, Account: &account, Registry: reg, Bus: bus,
			SetupTimeout: 20 * time.Millisecond,
		}, hooks)
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		t.Cleanup(func() {
			releaseHook()
			releaseHandler()
			_ = h.Stop(context.Background())
		})
		h.onLateSetupClear = func(name string) { cleared <- name }
		startDone := make(chan error, 1)
		go func() { startDone <- h.Start(context.Background()) }()
		select {
		case <-hookPaused:
		case <-time.After(time.Second):
			t.Fatal("Setup did not pause")
		}
		select {
		case cancel := <-cancels:
			cancel()
		case <-time.After(time.Second):
			t.Fatal("Setup timeout cancel missing")
		}
		select {
		case err := <-startDone:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("timed-out Start error = %v, want context.Canceled", err)
			}
		case <-time.After(time.Second):
			t.Fatal("timed-out Start did not return")
		}
		h.mu.Lock()
		late := h.lateSetups["setuptimeout914"]
		h.mu.Unlock()
		if !late {
			t.Fatal("timed-out Setup did not fence late setup")
		}

		releaseHook()
		synctest.Wait()
		if lateInst.closeCalls.Load() != 0 || lateInst.closed.Load() {
			t.Fatalf("late Setup instance closed while epoch handler blocked: close=%d closed=%v",
				lateInst.closeCalls.Load(), lateInst.closed.Load())
		}
		h.mu.Lock()
		late = h.lateSetups["setuptimeout914"]
		h.mu.Unlock()
		if !late {
			t.Fatal("late setup fence cleared before epoch handler drain/close completed")
		}

		releaseHandler()
		select {
		case err := <-pubDone:
			if err != nil {
				t.Fatalf("late Setup handler publish error: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("late Setup handler did not finish")
		}
		select {
		case got := <-cleared:
			if got != "setuptimeout914" {
				t.Fatalf("late setup cleared plugin = %q, want setuptimeout914", got)
			}
		case <-time.After(time.Second):
			t.Fatal("late setup fence not cleared after drain/close")
		}
		synctest.Wait()
		if lateInst.sawClosed.Load() {
			t.Fatal("late Setup handler resumed on closed instance")
		}
		if lateInst.closeCalls.Load() != 1 || !lateInst.closed.Load() {
			t.Fatalf("late Setup instance after drain = close=%d closed=%v, want 1/true",
				lateInst.closeCalls.Load(), lateInst.closed.Load())
		}
	})
}

// TestSetupCommitExtensionFailureWaitsEpochHandlerBeforeClose914 覆盖复审
// 发现 2 的提交扩展失败路径：Setup 成功但扩展提交冲突时，必须先等待本次
// epoch 的 Bus handler 退出再关闭半成品实例（含无超时与超时启用两条路径）。
func TestSetupCommitExtensionFailureWaitsEpochHandlerBeforeClose914(t *testing.T) {
	for _, timeout := range []time.Duration{0, -1} {
		t.Run(map[time.Duration]string{0: "timeout-enabled", -1: "timeout-disabled"}[timeout], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ext := NewExtensionRegistry()
				// Host1 提交同名清洗指标，令 Host2 的扩展提交返回冲突。
				reg1 := NewRegistry()
				if err := reg1.Register(func() *Descriptor {
					return &Descriptor{
						Manifest: testManifest("setupcommit-a", ScopeNode),
						Setup: func(pctx *Context) (any, error) {
							if err := pctx.Metrics.Add(testMetricFamily("depth", 1)); err != nil {
								return nil, err
							}
							return "owner", nil
						},
					}
				}); err != nil {
					t.Fatalf("Register owner: %v", err)
				}
				h1, err := NewHost(HostConfig{Scope: ScopeNode, Registry: reg1, Extensions: ext})
				if err != nil {
					t.Fatalf("NewHost owner: %v", err)
				}
				if err := h1.Start(context.Background()); err != nil {
					t.Fatalf("Start owner: %v", err)
				}

				bus := NewBus()
				reg2 := NewRegistry()
				instCh := make(chan *issue914Receiver, 1)
				pubDone := make(chan error, 1)
				if err := reg2.Register(func() *Descriptor {
					return &Descriptor{
						Manifest: testManifest("setupcommit_a", ScopeNode),
						Setup: func(pctx *Context) (any, error) {
							if err := pctx.Metrics.Add(testMetricFamily("depth", 1)); err != nil {
								return nil, err
							}
							inst := newIssue914Receiver()
							inst.block.Store(true)
							pctx.Bus.Subscribe("setupcommit.event", func(context.Context, any) error {
								return inst.HandlePluginEvent(context.Background(), event.Event{ID: "commit"}, issue914Emitter{})
							})
							go func() { pubDone <- bus.Publish(context.Background(), "setupcommit.event", nil) }()
							select {
							case <-inst.entered:
							case <-time.After(time.Second):
								return nil, errors.New("commit setup handler did not start")
							}
							instCh <- inst
							return inst, nil
						},
					}
				}); err != nil {
					t.Fatalf("Register conflicting: %v", err)
				}
				h2, err := newHostWithHooks(HostConfig{
					Scope: ScopeNode, Registry: reg2, Extensions: ext, Bus: bus,
					SetupTimeout: timeout,
				}, hostHooks{})
				if err != nil {
					t.Fatalf("NewHost conflicting: %v", err)
				}
				var inst *issue914Receiver
				cleanupRelease := func() {
					if inst != nil {
						select {
						case <-inst.release:
						default:
							close(inst.release)
						}
					}
					_ = h2.Stop(context.Background())
					_ = h1.Stop(context.Background())
				}
				t.Cleanup(cleanupRelease)
				err = h2.Start(context.Background())
				select {
				case inst = <-instCh:
				case <-time.After(time.Second):
					t.Fatal("conflicting Setup did not publish instance")
				}
				if err == nil || !errors.Is(err, ErrExtensionConflict) {
					t.Fatalf("conflicting Start error = %v, want ErrExtensionConflict", err)
				}
				if inst.closeCalls.Load() != 0 || inst.closed.Load() {
					t.Fatalf("partial instance closed while epoch handler blocked: close=%d closed=%v",
						inst.closeCalls.Load(), inst.closed.Load())
				}
				close(inst.release)
				select {
				case err := <-pubDone:
					if err != nil {
						t.Fatalf("commit setup handler error: %v", err)
					}
				case <-time.After(time.Second):
					t.Fatal("commit setup handler did not finish")
				}
				synctest.Wait()
				if inst.sawClosed.Load() {
					t.Fatal("handler resumed on closed partial Setup instance")
				}
				if inst.closeCalls.Load() != 1 || !inst.closed.Load() {
					t.Fatalf("partial instance after drain = close=%d closed=%v, want 1/true",
						inst.closeCalls.Load(), inst.closed.Load())
				}
			})
		})
	}
}

// TestDirectHostLifecycleCallFromDispatchHandlerFreshContextRejected914 覆盖
// 复审附注：DispatchEvent handler 使用 fresh context.Background() 直接调用
// Host 生命周期 API 必须快速返回 ErrLifecycleReentrant。
func TestDirectHostLifecycleCallFromDispatchHandlerFreshContextRejected914(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := NewRegistry()
		var h *Host
		caller := &issue914HostLifecycleCaller{name: "dispatchfresh914"}
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("dispatchfresh914", ScopeAccount),
				Setup:    func(*Context) (any, error) { return caller, nil },
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		account := identityForTest()
		var err error
		h, err = NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		caller.host = h
		t.Cleanup(func() { _ = h.Stop(context.Background()) })
		if err := h.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		done := make(chan error, 1)
		go func() {
			done <- h.DispatchEvent(context.Background(), event.Event{ID: "e"}, issue914Emitter{})
		}()
		select {
		case err := <-done:
			if !errors.Is(err, ErrLifecycleReentrant) {
				t.Fatalf("dispatch fresh-context DisablePlugin error = %v, want ErrLifecycleReentrant", err)
			}
		case <-time.After(time.Second):
			t.Fatal("dispatch handler fresh-context lifecycle call deadlocked")
		}
		if got, ok := h.Get("dispatchfresh914"); !ok || got != caller {
			t.Fatalf("plugin mutated after rejected dispatch fresh-context call: %v/%v", got, ok)
		}
	})
}

type issue914HostLifecycleCaller struct {
	host *Host
	name string
}

func (c *issue914HostLifecycleCaller) HandlePluginEvent(context.Context, event.Event, effect.Emitter) error {
	return c.host.DisablePlugin(context.Background(), c.name)
}

type issue914CallbackCaller struct {
	call func(context.Context) error
}

func (c *issue914CallbackCaller) HandlePluginEvent(ctx context.Context, _ event.Event, _ effect.Emitter) error {
	return c.call(ctx)
}

type issue914CallbackTarget struct {
	pctx *Context
	name string
}

func (t *issue914CallbackTarget) HandlePluginEvent(_ context.Context, ev event.Event, _ effect.Emitter) error {
	if ev.ID != "target" {
		return nil
	}
	return t.pctx.DisablePlugin(t.name)
}

// TestContextCallbacksDoNotRetainCallerInvocationMarkers914 覆盖复审发现 1：
// 从 Bus/Dispatch handler 发起 Reload/Enable 时，传递给新 Hook/Context 回调的
// callbackCtx 必须剥离旧调用方的内部 invocation 标记；否则插件自身 handler
// 后续调用 pctx.DisablePlugin 会绕过重入守卫并等待自己的 handler 死锁。
func TestContextCallbacksDoNotRetainCallerInvocationMarkers914(t *testing.T) {
	for _, kind := range []string{"bus", "dispatch"} {
		for _, op := range []string{"reload", "enable"} {
			t.Run(kind+"/"+op, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					bus := NewBus()
					reg := NewRegistry()
					var h *Host
					var leakedMarker atomic.Bool
					targetSetup := func(pctx *Context) (any, error) {
						if _, ok := contextBusInvocation(pctx.Ctx); ok {
							leakedMarker.Store(true)
						}
						if _, ok := pctx.Ctx.Value(dispatchInvocationKey{}).(*dispatchInvocation); ok {
							leakedMarker.Store(true)
						}
						if kind == "bus" {
							pctx.Bus.Subscribe("target.event", func(context.Context, any) error {
								return pctx.DisablePlugin("targetp914")
							})
							return &issue914CallbackTarget{pctx: pctx, name: "targetp914"}, nil
						}
						return &issue914CallbackTarget{pctx: pctx, name: "targetp914"}, nil
					}
					if err := reg.Register(func() *Descriptor {
						return &Descriptor{
							Manifest: testManifest("targetp914", ScopeAccount),
							Setup:    targetSetup,
						}
					}); err != nil {
						t.Fatalf("Register target: %v", err)
					}
					callerSetup := func(pctx *Context) (any, error) {
						call := func(ctx context.Context) error {
							if op == "reload" {
								return h.ReloadPlugin(ctx, "targetp914")
							}
							return h.EnablePlugin(ctx, "targetp914")
						}
						if kind == "bus" {
							pctx.Bus.Subscribe("caller.event", func(ctx context.Context, _ any) error {
								return call(ctx)
							})
							return &issue914CallbackCaller{call: call}, nil
						}
						return &issue914CallbackCaller{call: call}, nil
					}
					if err := reg.Register(func() *Descriptor {
						return &Descriptor{
							Manifest: testManifest("callerp914", ScopeAccount),
							Setup:    callerSetup,
						}
					}); err != nil {
						t.Fatalf("Register caller: %v", err)
					}
					account := identityForTest()
					cfg := HostConfig{
						Scope: ScopeAccount, Account: &account, Registry: reg, Bus: bus,
					}
					if op == "enable" {
						cfg.Disabled = map[string]bool{"targetp914": true}
					}
					var err error
					h, err = NewHost(cfg)
					if err != nil {
						t.Fatalf("NewHost: %v", err)
					}
					t.Cleanup(func() { _ = h.Stop(context.Background()) })
					if err := h.Start(context.Background()); err != nil {
						t.Fatalf("Start: %v", err)
					}
					if op == "reload" {
						if _, ok := h.Get("targetp914"); !ok {
							t.Fatal("target plugin not started for reload case")
						}
					} else if h.Loaded("targetp914") {
						t.Fatal("target plugin loaded before enable case")
					}

					if kind == "bus" {
						if err := bus.Publish(context.Background(), "caller.event", nil); err != nil {
							t.Fatalf("caller trigger error: %v", err)
						}
					} else {
						if err := h.DispatchEvent(context.Background(), event.Event{ID: "caller"}, issue914Emitter{}); err != nil {
							t.Fatalf("caller dispatch error: %v", err)
						}
					}
					if leakedMarker.Load() {
						t.Fatal("internal Bus/Dispatch invocation marker leaked into new Hook/Callback context")
					}
					if _, ok := h.Get("targetp914"); !ok {
						t.Fatalf("target plugin missing after %s", op)
					}

					done := make(chan error, 1)
					if kind == "bus" {
						go func() { done <- bus.Publish(context.Background(), "target.event", nil) }()
					} else {
						go func() {
							done <- h.DispatchEvent(context.Background(), event.Event{ID: "target"}, issue914Emitter{})
						}()
					}
					select {
					case err := <-done:
						if !errors.Is(err, ErrLifecycleReentrant) {
							t.Fatalf("same-goroutine callback from %s handler error = %v, want ErrLifecycleReentrant", kind, err)
						}
					case <-time.After(time.Second):
						t.Fatalf("same-goroutine callback from %s handler deadlocked", kind)
					}
				})
			})
		}
	}
}

// TestInPlaceReloadReplacementRetiresOldBusEpochSubscriptions914 覆盖复审
// 发现 2：原位 Reload 返回不同实例并关闭旧实例时，必须关闭旧 epoch 的 Bus
// 订阅，旧事件不得再投递到已关闭实例；新 epoch（Reload hook）订阅仍可用。
// 同实例幂等重载继续保留旧订阅。
func TestInPlaceReloadReplacementRetiresOldBusEpochSubscriptions914(t *testing.T) {
	t.Run("replacement retires old epoch keeps new", func(t *testing.T) {
		bus := NewBus()
		reg := NewRegistry()
		oldInst := newIssue914Receiver()
		newInst := newIssue914Receiver()
		var oldPctx *Context
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("retirep914", ScopeNode),
				Setup: func(pctx *Context) (any, error) {
					oldPctx = pctx
					pctx.Bus.Subscribe("oldsub.event", func(context.Context, any) error {
						return oldInst.HandlePluginEvent(context.Background(), event.Event{ID: "old"}, issue914Emitter{})
					})
					return oldInst, nil
				},
				Reload: func(prev any, pctx *Context) (any, error) {
					pctx.Bus.Subscribe("newsub.event", func(context.Context, any) error {
						return newInst.HandlePluginEvent(context.Background(), event.Event{ID: "new"}, issue914Emitter{})
					})
					return newInst, nil
				},
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		h, err := NewHost(HostConfig{Scope: ScopeNode, Registry: reg, Bus: bus})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		t.Cleanup(func() { _ = h.Stop(context.Background()) })
		if err := h.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if err := bus.Publish(context.Background(), "oldsub.event", nil); err != nil {
			t.Fatalf("initial old publish: %v", err)
		}
		if oldInst.calls.Load() != 1 {
			t.Fatalf("old calls before reload = %d, want 1", oldInst.calls.Load())
		}
		if err := h.ReloadPlugin(context.Background(), "retirep914"); err != nil {
			t.Fatalf("ReloadPlugin: %v", err)
		}
		if got, ok := h.Get("retirep914"); !ok || got != newInst {
			t.Fatalf("instance after reload = %v/%v, want newInst", got, ok)
		}
		if !oldInst.closed.Load() || oldInst.closeCalls.Load() != 1 {
			t.Fatalf("old instance close = %v/%d, want closed/1", oldInst.closed.Load(), oldInst.closeCalls.Load())
		}
		if newInst.closeCalls.Load() != 0 {
			t.Fatalf("new instance closed: %d", newInst.closeCalls.Load())
		}
		if err := bus.Publish(context.Background(), "oldsub.event", nil); err != nil {
			t.Fatalf("post-reload old publish: %v", err)
		}
		if oldInst.calls.Load() != 1 {
			t.Fatalf("old subscription delivered after replacement close: calls=%d, want 1", oldInst.calls.Load())
		}
		if oldInst.sawClosed.Load() {
			t.Fatal("old handler invoked on closed old instance")
		}
		if err := bus.Publish(context.Background(), "newsub.event", nil); err != nil {
			t.Fatalf("post-reload new publish: %v", err)
		}
		if newInst.calls.Load() != 1 {
			t.Fatalf("new-epoch subscription calls = %d, want 1", newInst.calls.Load())
		}
		// 旧 epoch 封闭后迟到订阅不得复活，也不应投递。
		if oldPctx != nil {
			oldPctx.Bus.Subscribe("lateold.event", func(context.Context, any) error {
				oldInst.calls.Add(1)
				return nil
			})
			if err := bus.Publish(context.Background(), "lateold.event", nil); err != nil {
				t.Fatalf("late old publish: %v", err)
			}
			if oldInst.calls.Load() != 1 {
				t.Fatalf("late old-epoch subscription was delivered: calls=%d", oldInst.calls.Load())
			}
		}
	})

	t.Run("same instance retains old epoch subscriptions", func(t *testing.T) {
		bus := NewBus()
		reg := NewRegistry()
		inst := newIssue914Receiver()
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("keepsubp914", ScopeNode),
				Setup: func(pctx *Context) (any, error) {
					pctx.Bus.Subscribe("keep.event", func(context.Context, any) error {
						return inst.HandlePluginEvent(context.Background(), event.Event{ID: "keep"}, issue914Emitter{})
					})
					return inst, nil
				},
				Reload: func(prev any, pctx *Context) (any, error) {
					pctx.Bus.Subscribe("newkeep.event", func(context.Context, any) error {
						return inst.HandlePluginEvent(context.Background(), event.Event{ID: "newkeep"}, issue914Emitter{})
					})
					return prev, nil
				},
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		h, err := NewHost(HostConfig{Scope: ScopeNode, Registry: reg, Bus: bus})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		t.Cleanup(func() { _ = h.Stop(context.Background()) })
		if err := h.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if err := h.ReloadPlugin(context.Background(), "keepsubp914"); err != nil {
			t.Fatalf("same-instance ReloadPlugin: %v", err)
		}
		if inst.closeCalls.Load() != 0 {
			t.Fatalf("same-instance reload closed instance: %d", inst.closeCalls.Load())
		}
		if err := bus.Publish(context.Background(), "keep.event", nil); err != nil {
			t.Fatalf("keep publish: %v", err)
		}
		if err := bus.Publish(context.Background(), "newkeep.event", nil); err != nil {
			t.Fatalf("newkeep publish: %v", err)
		}
		if inst.calls.Load() != 2 {
			t.Fatalf("same-instance reload subscription calls = %d, want 2", inst.calls.Load())
		}
	})
}

// TestBusDrainWaitsOtherGoroutineSameSubscription914 覆盖复审发现 1：
// 同一 Bus 订阅被两个 goroutine 并发调用时，第二个 handler 通过自身 handler
// ctx 调用 DisablePlugin 只能跳过当前 goroutine 的 invocation，必须继续等待
// 第一个 goroutine 仍在阻塞的 handler，不能关闭其仍存活的实例。
func TestBusDrainWaitsOtherGoroutineSameSubscription914(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bus := NewBus()
		reg := NewRegistry()
		receiver := newIssue914Receiver()
		firstEntered := make(chan struct{})
		releaseFirst := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
		firstSawClosed := atomic.Bool{}
		secondResult := make(chan error, 1)
		var calls atomic.Int32
		var h *Host
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("samesub914", ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					pctx.Bus.Subscribe("same.event", func(ctx context.Context, _ any) error {
						switch calls.Add(1) {
						case 1:
							close(firstEntered)
							<-releaseFirst
							if receiver.closed.Load() {
								firstSawClosed.Store(true)
							}
							return nil
						case 2:
							<-firstEntered
							err := h.DisablePlugin(ctx, "samesub914")
							secondResult <- err
							return nil
						default:
							return nil
						}
					})
					return receiver, nil
				},
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		account := identityForTest()
		var err error
		h, err = NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg, Bus: bus})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		t.Cleanup(func() {
			release()
			_ = h.Stop(context.Background())
		})
		if err := h.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}

		firstDone := make(chan error, 1)
		go func() { firstDone <- bus.Publish(context.Background(), "same.event", nil) }()
		select {
		case <-firstEntered:
		case <-time.After(time.Second):
			t.Fatal("first handler did not start")
		}
		secondDone := make(chan error, 1)
		go func() { secondDone <- bus.Publish(context.Background(), "same.event", nil) }()
		synctest.Wait()
		select {
		case err := <-secondResult:
			t.Fatalf("second handler DisablePlugin returned while first handler blocked: %v", err)
		default:
		}
		if receiver.closeCalls.Load() != 0 || receiver.closed.Load() {
			t.Fatalf("instance closed while first same-sub handler blocked: close=%d closed=%v",
				receiver.closeCalls.Load(), receiver.closed.Load())
		}
		if got, ok := h.Get("samesub914"); !ok || got != receiver {
			t.Fatalf("plugin removed while first same-sub handler blocked: %v/%v", got, ok)
		}

		release()
		select {
		case err := <-firstDone:
			if err != nil {
				t.Fatalf("first publish error: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("first publish did not finish")
		}
		select {
		case err := <-secondResult:
			if err != nil {
				t.Fatalf("second handler DisablePlugin error = %v, want nil", err)
			}
		case <-time.After(time.Second):
			t.Fatal("second handler DisablePlugin did not finish after first handler exit")
		}
		select {
		case err := <-secondDone:
			if err != nil {
				t.Fatalf("second publish error: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("second publish did not finish")
		}
		if firstSawClosed.Load() {
			t.Fatal("first handler resumed on closed instance")
		}
		if receiver.closeCalls.Load() != 1 || !receiver.closed.Load() {
			t.Fatalf("receiver after drain = close=%d closed=%v, want 1/true",
				receiver.closeCalls.Load(), receiver.closed.Load())
		}
		if h.Loaded("samesub914") || !h.Disabled("samesub914") {
			t.Fatalf("plugin state after disable: loaded=%v disabled=%v",
				h.Loaded("samesub914"), h.Disabled("samesub914"))
		}
	})
}

type issue914NestedDispatchReceiver struct {
	host     *Host
	name     string
	receiver *issue914Receiver
}

func (r *issue914NestedDispatchReceiver) HandlePluginEvent(ctx context.Context, ev event.Event, emitter effect.Emitter) error {
	switch ev.ID {
	case "outer":
		// 全新 context 丢失外层 dispatch invocation parent 链。
		return r.host.DispatchEvent(context.Background(), event.Event{ID: "inner"}, emitter)
	case "inner":
		return r.host.DisablePlugin(ctx, r.name)
	default:
		return nil
	}
}

func (r *issue914NestedDispatchReceiver) Close() error {
	return r.receiver.Close()
}

// TestNestedFreshContextPublishAndDispatchSelfDrainNoDeadlock914 覆盖复审
// 发现 2：外层 Bus/Dispatch handler 同步使用全新 context 嵌套内层调用时，
// 内层 handler 的 DisablePlugin 必须按当前 goroutine 的在途 invocation 记录
// 跳过自身与同 goroutine 外层调用，不能依赖 ctx parent 链而自死锁。
func TestNestedFreshContextPublishAndDispatchSelfDrainNoDeadlock914(t *testing.T) {
	t.Run("bus", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			bus := NewBus()
			reg := NewRegistry()
			receiver := newIssue914Receiver()
			var h *Host
			if err := reg.Register(func() *Descriptor {
				return &Descriptor{
					Manifest: testManifest("nestedbus914", ScopeAccount),
					Setup: func(pctx *Context) (any, error) {
						pctx.Bus.Subscribe("outer.event", func(context.Context, any) error {
							return bus.Publish(context.Background(), "inner.event", nil)
						})
						pctx.Bus.Subscribe("inner.event", func(ctx context.Context, _ any) error {
							return h.DisablePlugin(ctx, "nestedbus914")
						})
						return receiver, nil
					},
				}
			}); err != nil {
				t.Fatalf("Register: %v", err)
			}
			account := identityForTest()
			var err error
			h, err = NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg, Bus: bus})
			if err != nil {
				t.Fatalf("NewHost: %v", err)
			}
			t.Cleanup(func() { _ = h.Stop(context.Background()) })
			if err := h.Start(context.Background()); err != nil {
				t.Fatalf("Start: %v", err)
			}
			done := make(chan error, 1)
			go func() { done <- bus.Publish(context.Background(), "outer.event", nil) }()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("nested Bus publish error: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("nested fresh-context Bus handler DisablePlugin deadlocked")
			}
			if receiver.closeCalls.Load() != 1 || !receiver.closed.Load() {
				t.Fatalf("receiver after nested bus disable = close=%d closed=%v, want 1/true",
					receiver.closeCalls.Load(), receiver.closed.Load())
			}
			if !h.Disabled("nestedbus914") {
				t.Fatal("plugin not disabled after nested Bus self-drain")
			}
		})
	})

	t.Run("dispatch", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			reg := NewRegistry()
			receiver := newIssue914Receiver()
			inst := &issue914NestedDispatchReceiver{name: "nesteddisp914", receiver: receiver}
			var h *Host
			if err := reg.Register(func() *Descriptor {
				return &Descriptor{
					Manifest: testManifest("nesteddisp914", ScopeAccount),
					Setup: func(*Context) (any, error) {
						inst.host = h
						return inst, nil
					},
				}
			}); err != nil {
				t.Fatalf("Register: %v", err)
			}
			account := identityForTest()
			var err error
			h, err = NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg})
			if err != nil {
				t.Fatalf("NewHost: %v", err)
			}
			t.Cleanup(func() { _ = h.Stop(context.Background()) })
			if err := h.Start(context.Background()); err != nil {
				t.Fatalf("Start: %v", err)
			}
			done := make(chan error, 1)
			go func() {
				done <- h.DispatchEvent(context.Background(), event.Event{ID: "outer"}, issue914Emitter{})
			}()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("nested DispatchEvent error: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("nested fresh-context Dispatch handler DisablePlugin deadlocked")
			}
			if receiver.closeCalls.Load() != 1 || !receiver.closed.Load() {
				t.Fatalf("receiver after nested dispatch disable = close=%d closed=%v, want 1/true",
					receiver.closeCalls.Load(), receiver.closed.Load())
			}
			if !h.Disabled("nesteddisp914") {
				t.Fatal("plugin not disabled after nested Dispatch self-drain")
			}
		})
	})
}

// issue914Leases 是可控时钟的内存租约实现，用于确定性验证 Leader 续约时序。
type issue914Leases struct {
	mu        sync.Mutex
	now       time.Time
	held      bool
	epoch     uint64
	current   lease.Lease
	renewCnt  int
	failRenew error
	sticky    bool // Renew 失败后模拟租约被他人接管，Release 不清除
	onRenew   func()
}

func newIssue914Leases(now time.Time) *issue914Leases {
	return &issue914Leases{now: now}
}

func (l *issue914Leases) setNow(now time.Time) {
	l.mu.Lock()
	l.now = now
	l.mu.Unlock()
}

func (l *issue914Leases) nowTime() time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.now
}

func (l *issue914Leases) renewCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.renewCnt
}

func (l *issue914Leases) Acquire(ctx context.Context, key string, ttl time.Duration) (lease.Lease, error) {
	if err := ctx.Err(); err != nil {
		return lease.Lease{}, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held && l.now.Before(l.current.Expires) {
		return lease.Lease{}, lease.ErrHeld
	}
	l.held = true
	l.epoch++
	l.current = lease.Lease{
		Key:     key,
		Owner:   "node-a",
		Epoch:   l.epoch,
		Expires: l.now.Add(ttl),
	}
	return l.current, nil
}

func (l *issue914Leases) Renew(ctx context.Context, in lease.Lease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l.mu.Lock()
	if l.failRenew != nil {
		err := l.failRenew
		l.mu.Unlock()
		return err
	}
	if !l.held || in.Epoch != l.current.Epoch || in.Owner != l.current.Owner || !l.now.Before(l.current.Expires) {
		l.mu.Unlock()
		return lease.ErrStale
	}
	l.current.Expires = in.Expires
	l.renewCnt++
	hook := l.onRenew
	l.mu.Unlock()
	if hook != nil {
		hook()
	}
	return nil
}

func (l *issue914Leases) Release(ctx context.Context, in lease.Lease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.sticky {
		return lease.ErrStale
	}
	if !l.held || in.Epoch != l.current.Epoch || in.Owner != l.current.Owner {
		return lease.ErrStale
	}
	l.held = false
	return nil
}

func (l *issue914Leases) Watch(ctx context.Context) (<-chan lease.Assignment, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ch := make(chan lease.Assignment)
	close(ch)
	return ch, nil
}

func issue914LeaderRegistry(t *testing.T, name string, setup func(*Context) (any, error), onActive func(*Host)) *Registry {
	t.Helper()
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest(name, ScopeCluster),
			Setup:    setup,
			Teardown: func(*Context) error { return nil },
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	return reg
}

// TestLeaderRenewsLeaseDuringSlowStart914 复现 #914 探针：TTL 短于慢 Host.Start
// 时续约必须在 Start 返回前发生，使租约不失效、竞争节点无法接管。
func TestLeaderRenewsLeaseDuringSlowStart914(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		leases := newIssue914Leases(t0)
		startEntered := make(chan struct{})
		releaseStart := make(chan struct{})
		reg := issue914LeaderRegistry(t, "slowstart", func(*Context) (any, error) {
			close(startEntered)
			<-releaseStart
			return "slowstart", nil
		}, nil)
		ticks := make(chan time.Time, 4)
		renewed := make(chan struct{}, 4)
		leases.onRenew = func() {
			select {
			case renewed <- struct{}{}:
			default:
			}
		}
		var fence *LeaderFence
		active := make(chan struct{}, 1)
		leader, err := newLeaderWithHooks(LeaderConfig{
			Leases:        leases,
			Owner:         "node-a",
			TTL:           60 * time.Millisecond,
			RenewInterval: 20 * time.Millisecond,
			RetryInterval: time.Hour,
			NewHostWithFence: func(f *LeaderFence) (*Host, error) {
				fence = f
				return NewHost(HostConfig{Scope: ScopeCluster, Registry: reg})
			},
			OnActive: func(*Host) { active <- struct{}{} },
		}, leaderHooks{
			now:       leases.nowTime,
			newTicker: func(time.Duration) (<-chan time.Time, func()) { return ticks, func() {} },
		})
		if err != nil {
			t.Fatalf("NewLeader: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- leader.Run(ctx) }()
		select {
		case <-startEntered:
		case <-time.After(time.Second):
			t.Fatal("leader slow Start did not begin")
		}
		if leases.renewCount() != 0 {
			t.Fatalf("renew count before first tick = %d, want 0", leases.renewCount())
		}

		leases.setNow(t0.Add(30 * time.Millisecond))
		ticks <- t0.Add(30 * time.Millisecond)
		select {
		case <-renewed:
		case <-time.After(time.Second):
			t.Fatal("leader did not renew lease while Host.Start was blocked")
		}
		if got := leases.renewCount(); got != 1 {
			t.Fatalf("renew count during slow Start = %d, want 1", got)
		}
		// 初始租约在 t0+60ms 到期，但续约后应到 t0+90ms；t0+70ms 时竞争节点
		// 必须仍被拒绝（延迟续约的旧实现会在此处被接管）。
		leases.setNow(t0.Add(70 * time.Millisecond))
		if _, err := leases.Acquire(context.Background(), "cluster/leader", time.Minute); !errors.Is(err, lease.ErrHeld) {
			t.Fatalf("competing Acquire at t0+70ms = %v, want lease.ErrHeld", err)
		}
		select {
		case <-active:
			t.Fatal("leader became active before slow Start was released")
		default:
		}

		close(releaseStart)
		select {
		case <-active:
		case <-time.After(time.Second):
			t.Fatal("leader did not become active after Start released")
		}
		if !leader.Active() || fence == nil || !fence.Owned() || fence.Epoch() != 1 {
			t.Fatalf("leader/fence after slow Start = active:%v fence:%+v", leader.Active(), fence)
		}
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("leader Run did not stop")
		}
	})
}

// TestLeaderRenewsLeaseDuringSlowOnActive914 验证 OnActive 阻塞期间续约仍在进行。
func TestLeaderRenewsLeaseDuringSlowOnActive914(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		leases := newIssue914Leases(t0)
		onActiveEntered := make(chan struct{})
		releaseOnActive := make(chan struct{})
		active := make(chan struct{}, 1)
		reg := issue914LeaderRegistry(t, "slowactive", func(*Context) (any, error) {
			return "slowactive", nil
		}, nil)
		ticks := make(chan time.Time, 4)
		renewed := make(chan struct{}, 4)
		leases.onRenew = func() {
			select {
			case renewed <- struct{}{}:
			default:
			}
		}
		leader, err := newLeaderWithHooks(LeaderConfig{
			Leases:        leases,
			Owner:         "node-a",
			TTL:           60 * time.Millisecond,
			RenewInterval: 20 * time.Millisecond,
			RetryInterval: time.Hour,
			NewHost: func() (*Host, error) {
				return NewHost(HostConfig{Scope: ScopeCluster, Registry: reg})
			},
			OnActive: func(*Host) {
				close(onActiveEntered)
				<-releaseOnActive
				active <- struct{}{}
			},
		}, leaderHooks{
			now:       leases.nowTime,
			newTicker: func(time.Duration) (<-chan time.Time, func()) { return ticks, func() {} },
		})
		if err != nil {
			t.Fatalf("NewLeader: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- leader.Run(ctx) }()
		select {
		case <-onActiveEntered:
		case <-time.After(time.Second):
			t.Fatal("leader OnActive did not start")
		}
		leases.setNow(t0.Add(30 * time.Millisecond))
		ticks <- t0.Add(30 * time.Millisecond)
		select {
		case <-renewed:
		case <-time.After(time.Second):
			t.Fatal("leader did not renew lease while OnActive was blocked")
		}
		if got := leases.renewCount(); got != 1 {
			t.Fatalf("renew count during slow OnActive = %d, want 1", got)
		}
		close(releaseOnActive)
		select {
		case <-active:
		case <-time.After(time.Second):
			t.Fatal("OnActive did not return")
		}
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("leader Run did not stop")
		}
	})
}

// TestLeaderRenewalFailureDuringSlowStartFencesAndCancelsHost914 验证慢 Start
// 期间续约失败会立即 fencing、取消 Host term context、报告错误且不调用 OnActive。
func TestLeaderRenewalFailureDuringSlowStartFencesAndCancelsHost914(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		renewErr := errors.New("renew boom 914")
		leases := newIssue914Leases(t0)
		leases.failRenew = renewErr
		leases.sticky = true
		startEntered := make(chan struct{})
		ctxCanceled := make(chan struct{})
		reg := issue914LeaderRegistry(t, "failstart", func(pctx *Context) (any, error) {
			close(startEntered)
			<-pctx.Ctx.Done()
			close(ctxCanceled)
			return nil, pctx.Ctx.Err()
		}, nil)
		ticks := make(chan time.Time, 4)
		var fence *LeaderFence
		var activeCalls atomic.Int32
		reported := make(chan error, 4)
		leader, err := newLeaderWithHooks(LeaderConfig{
			Leases:        leases,
			Owner:         "node-a",
			TTL:           60 * time.Millisecond,
			RenewInterval: 20 * time.Millisecond,
			RetryInterval: time.Hour,
			NewHostWithFence: func(f *LeaderFence) (*Host, error) {
				fence = f
				return NewHost(HostConfig{Scope: ScopeCluster, Registry: reg})
			},
			OnActive: func(*Host) { activeCalls.Add(1) },
			OnError:  func(err error) { reported <- err },
		}, leaderHooks{
			now:       func() time.Time { return t0 },
			newTicker: func(time.Duration) (<-chan time.Time, func()) { return ticks, func() {} },
		})
		if err != nil {
			t.Fatalf("NewLeader: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- leader.Run(ctx) }()
		select {
		case <-startEntered:
		case <-time.After(time.Second):
			t.Fatal("leader Start did not begin")
		}
		ticks <- t0.Add(20 * time.Millisecond)
		select {
		case <-ctxCanceled:
		case <-time.After(time.Second):
			t.Fatal("renewal failure did not cancel slow Host.Start context")
		}
		select {
		case err := <-reported:
			if !errors.Is(err, renewErr) {
				t.Fatalf("OnError = %v, want renewal error", err)
			}
		case <-time.After(time.Second):
			t.Fatal("renewal failure was not reported")
		}
		if fence == nil || fence.Owned() {
			t.Fatalf("fence = %+v, want owned=false after renewal failure", fence)
		}
		if activeCalls.Load() != 0 || leader.Active() {
			t.Fatalf("leader became active after renewal failure: calls=%d active=%v", activeCalls.Load(), leader.Active())
		}
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("leader Run did not stop after cancel")
		}
	})
}

// TestLeaderRecoversWithNewTermAfterRenewalFailure914 覆盖恢复行为：续约失败
// 结束旧 term（旧 fence 失效），随后获取更高 epoch 的新 term 并重新激活。
func TestLeaderRecoversWithNewTermAfterRenewalFailure914(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		renewErr := errors.New("transient renew failure 914")
		leases := newIssue914Leases(t0)
		leases.failRenew = renewErr
		failOnce := true
		var failMu sync.Mutex
		levels := make(chan *LeaderFence, 4)
		active := make(chan struct{}, 4)
		inactive := make(chan struct{}, 4)
		reported := make(chan error, 4)
		reg := issue914LeaderRegistry(t, "recover914", func(*Context) (any, error) {
			return "recover914", nil
		}, nil)
		ticks := make(chan time.Time, 4)
		leader, err := newLeaderWithHooks(LeaderConfig{
			Leases:        leases,
			Owner:         "node-a",
			TTL:           60 * time.Millisecond,
			RenewInterval: 20 * time.Millisecond,
			RetryInterval: time.Hour,
			NewHostWithFence: func(f *LeaderFence) (*Host, error) {
				failMu.Lock()
				if failOnce {
					failOnce = false
					failMu.Unlock()
				} else {
					leases.mu.Lock()
					leases.failRenew = nil
					leases.mu.Unlock()
					failMu.Unlock()
				}
				levels <- f
				return NewHost(HostConfig{Scope: ScopeCluster, Registry: reg})
			},
			OnActive:   func(*Host) { active <- struct{}{} },
			OnInactive: func(*Host) { inactive <- struct{}{} },
			OnError:    func(err error) { reported <- err },
		}, leaderHooks{
			now:       func() time.Time { return t0 },
			newTicker: func(time.Duration) (<-chan time.Time, func()) { return ticks, func() {} },
		})
		if err != nil {
			t.Fatalf("NewLeader: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- leader.Run(ctx) }()
		select {
		case <-active:
		case <-time.After(time.Second):
			t.Fatal("first term did not become active")
		}
		firstFence := <-levels
		ticks <- t0.Add(20 * time.Millisecond)
		select {
		case err := <-reported:
			if !errors.Is(err, renewErr) {
				t.Fatalf("OnError = %v, want transient renewal error", err)
			}
		case <-time.After(time.Second):
			t.Fatal("renewal failure not reported")
		}
		select {
		case <-inactive:
		case <-time.After(time.Second):
			t.Fatal("first term did not become inactive")
		}
		if firstFence.Owned() {
			t.Fatal("first fence still owned after renewal failure")
		}
		select {
		case <-active:
		case <-time.After(time.Second):
			t.Fatal("second term did not become active")
		}
		secondFence := <-levels
		if secondFence.Epoch() <= firstFence.Epoch() || !secondFence.Owned() {
			t.Fatalf("second fence = epoch %d owned %v, want > %d owned",
				secondFence.Epoch(), secondFence.Owned(), firstFence.Epoch())
		}
		if !leader.Active() {
			t.Fatal("leader not active in second term")
		}
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("leader Run did not stop")
		}
	})
}
