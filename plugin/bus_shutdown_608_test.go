package plugin

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type blockingErrContext struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newBlockingErrContext() *blockingErrContext {
	return &blockingErrContext{entered: make(chan struct{}), release: make(chan struct{})}
}

func (c *blockingErrContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *blockingErrContext) Done() <-chan struct{}       { return nil }
func (c *blockingErrContext) Value(any) any               { return nil }
func (c *blockingErrContext) Err() error {
	c.once.Do(func() { close(c.entered) })
	<-c.release
	return nil
}

// TestBusBlockedPublishDoesNotInvokeAfterUnsubscribe608 复现 #608：Publish
// 已捕获快照并阻塞在 ctx.Err()，随后 unsubscribe/closeOwner 返回；解除阻塞后
// handler 不得再被调用。
func TestBusBlockedPublishDoesNotInvokeAfterUnsubscribe608(t *testing.T) {
	cases := []struct {
		name      string
		subscribe func(bus *Bus, topic string, handler Handler) func()
		close     func(bus *Bus)
	}{
		{
			name: "unsubscribe",
			subscribe: func(bus *Bus, topic string, handler Handler) func() {
				return bus.Subscribe(topic, handler)
			},
			close: func(bus *Bus) {},
		},
		{
			name: "closeOwner",
			subscribe: func(bus *Bus, topic string, handler Handler) func() {
				return bus.withOwner("owner").Subscribe(topic, handler)
			},
			close: func(bus *Bus) { bus.closeOwner("owner") },
		},
		{
			name: "closeOwnerEpoch",
			subscribe: func(bus *Bus, topic string, handler Handler) func() {
				return bus.withOwner("owner").withEpoch(7).Subscribe(topic, handler)
			},
			close: func(bus *Bus) { bus.closeOwnerEpoch("owner", 7) },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// #729：在 synctest 气泡内验证取消/关闭后的总线快照语义。
			synctest.Test(t, func(t *testing.T) {
				bus := NewBus()
				var calls atomic.Int32
				unsubscribe := tc.subscribe(bus, "topic", func(context.Context, any) error {
					calls.Add(1)
					return nil
				})
				ctx := newBlockingErrContext()
				var releaseOnce sync.Once
				releaseNow := func() { releaseOnce.Do(func() { close(ctx.release) }) }
				t.Cleanup(releaseNow)
				done := make(chan error, 1)
				go func() { done <- bus.Publish(ctx, "topic", nil) }()
				<-ctx.entered
				tc.close(bus)
				if tc.name == "unsubscribe" {
					unsubscribe()
				}
				releaseNow()
				select {
				case err := <-done:
					if err != nil {
						t.Fatalf("Publish error = %v, want nil", err)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("Publish did not return after blocked context released")
				}
				if calls.Load() != 0 {
					t.Fatalf("handler invoked %d times after unsubscribe returned", calls.Load())
				}
			})
		})
	}
}

func TestBusSelfUnsubscribeAndCloseOwnerDuringHandler608(t *testing.T) {
	bus := NewBus()
	var calls atomic.Int32
	var unsubscribe func()
	unsubscribe = bus.Subscribe("self", func(context.Context, any) error {
		calls.Add(1)
		unsubscribe()
		return nil
	})
	if err := bus.Publish(context.Background(), "self", nil); err != nil {
		t.Fatalf("Publish self: %v", err)
	}
	unsubscribe()
	if err := bus.Publish(context.Background(), "self", nil); err != nil {
		t.Fatalf("Publish after self unsubscribe: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("self-unsubscribe handler calls = %d, want 1", calls.Load())
	}

	var ownerCalls atomic.Int32
	bus.withOwner("owner").Subscribe("close", func(context.Context, any) error {
		ownerCalls.Add(1)
		bus.closeOwner("owner")
		return nil
	})
	if err := bus.Publish(context.Background(), "close", nil); err != nil {
		t.Fatalf("Publish closeOwner: %v", err)
	}
	if err := bus.Publish(context.Background(), "close", nil); err != nil {
		t.Fatalf("Publish after closeOwner: %v", err)
	}
	if ownerCalls.Load() != 1 {
		t.Fatalf("closeOwner handler calls = %d, want 1", ownerCalls.Load())
	}
}

// TestHostLifecycleDrainsInFlightBusHandlerBeforeTeardown608 覆盖组件契约：
// Disable/Reload/Stop 在调用插件 Teardown、销毁实例前等待在途 Bus handler 退出，
// 且 teardown 返回后旧订阅不再收到事件。
func TestHostLifecycleDrainsInFlightBusHandlerBeforeTeardown608(t *testing.T) {
	for _, op := range []string{"disable", "reload", "stop"} {
		t.Run(op, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				bus := NewBus()
				reg := NewRegistry()
				entered := make(chan struct{})
				release := make(chan struct{})
				var releaseOnce sync.Once
				releaseNow := func() { releaseOnce.Do(func() { close(release) }) }
				handlerExited := make(chan struct{})
				teardownCalls := make(chan string, 4)
				var setups, oldHandlerCalls atomic.Int32
				if err := reg.Register(func() *Descriptor {
					return &Descriptor{
						Manifest: testManifest("drain", ScopeAccount),
						Setup: func(pctx *Context) (any, error) {
							if setups.Add(1) == 1 {
								pctx.Bus.Subscribe("drain.event", func(context.Context, any) error {
									if oldHandlerCalls.Add(1) == 1 {
										close(entered)
										<-release
										close(handlerExited)
									}
									return nil
								})
							}
							return "drain", nil
						},
						Teardown: func(*Context) error {
							teardownCalls <- "teardown"
							return nil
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
				t.Cleanup(func() { _ = h.Stop(context.Background()) })
				t.Cleanup(releaseNow)
				if err := h.Start(ctx); err != nil {
					t.Fatalf("Start: %v", err)
				}

				publishDone := make(chan error, 1)
				go func() { publishDone <- bus.Publish(ctx, "drain.event", nil) }()
				<-entered

				opDone := make(chan error, 1)
				go func() {
					switch op {
					case "disable":
						opDone <- h.DisablePlugin(ctx, "drain")
					case "reload":
						opDone <- h.ReloadPlugin(ctx, "drain")
					default:
						opDone <- h.Stop(ctx)
					}
				}()
				synctest.Wait()
				select {
				case <-teardownCalls:
					t.Fatalf("%s: Teardown started while in-flight bus handler was blocked", op)
				case err := <-opDone:
					t.Fatalf("%s returned before in-flight bus handler exited: %v", op, err)
				default:
				}

				releaseNow()
				if err := <-publishDone; err != nil {
					t.Fatalf("Publish: %v", err)
				}
				<-handlerExited
				select {
				case err := <-opDone:
					if err != nil {
						t.Fatalf("%s: %v", op, err)
					}
				case <-time.After(2 * time.Second):
					t.Fatalf("%s did not return after handler exited", op)
				}
				select {
				case <-teardownCalls:
				default:
					t.Fatalf("%s: Teardown was not called", op)
				}
				if op == "reload" && setups.Load() != 2 {
					t.Fatalf("reload setup count = %d, want 2", setups.Load())
				}
				if err := bus.Publish(ctx, "drain.event", nil); err != nil {
					t.Fatalf("Publish after teardown: %v", err)
				}
				if got := oldHandlerCalls.Load(); got != 1 {
					t.Fatalf("old handler calls after teardown = %d, want 1", got)
				}
				if op != "stop" {
					if err := h.Stop(ctx); err != nil {
						t.Fatalf("cleanup Stop: %v", err)
					}
				}
			})
		})
	}
}

func TestHostDisableFromBusHandlerDoesNotDeadlock608(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		bus := NewBus()
		reg := NewRegistry()
		var h *Host
		var calls atomic.Int32
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("selfstop", ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					pctx.Bus.Subscribe("self.stop", func(ctx context.Context, _ any) error {
						calls.Add(1)
						return h.DisablePlugin(ctx, "selfstop")
					})
					return "selfstop", nil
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
		if err := h.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		done := make(chan error, 1)
		go func() { done <- bus.Publish(ctx, "self.stop", nil) }()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Fatalf("Publish self-stop: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("DisablePlugin called from bus handler deadlocked")
		}
		if err := bus.Publish(ctx, "self.stop", nil); err != nil {
			t.Fatalf("Publish after self-stop: %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("handler calls = %d, want 1", calls.Load())
		}
	})
}
