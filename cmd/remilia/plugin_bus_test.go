package main

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/ping"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func busTestManifest(name string) plugin.Manifest {
	return plugin.Manifest{
		APIVersion: "v2",
		Name:       name,
		Version:    "1.0.0",
		Scope:      plugin.ScopeAccount,
		Source:     plugin.SourceBuiltin,
		Isolation:  plugin.IsolationInProc,
	}
}

func testAccountRef() identity.AccountRef {
	return identity.AccountRef{Tenant: "t", Platform: "terminal", Account: "a"}
}

// subscribeLoadedInSetup 包装真实 builtin 工厂：在它的 Setup 里通过 Context.Bus
// 订阅 plugin.loaded，复现"插件在 Setup 中订阅内置生命周期事件"的生产路径。
func subscribeLoadedInSetup(factory plugin.Factory, record *[]string) plugin.Factory {
	return func() *plugin.Descriptor {
		descriptor := factory()
		setup := descriptor.Setup
		descriptor.Setup = func(ctx *plugin.Context) (any, error) {
			if ctx.Bus == nil {
				return nil, fmt.Errorf("plugin %s: Context.Bus is nil", descriptor.Manifest.Name)
			}
			ctx.Bus.Subscribe(plugin.TopicPluginLoaded, func(_ context.Context, payload any) error {
				event, ok := payload.(plugin.LoadedEvent)
				if !ok {
					return fmt.Errorf("unexpected payload %T", payload)
				}
				*record = append(*record, event.Name)
				return nil
			})
			return setup(ctx)
		}
		return descriptor
	}
}

// TestNewPluginHostPublishesLoadedToBuiltinSubscribers 走生产同一条 Host 构造路径
// （newPluginHost），证明账号 Host 会创建总线、发布 plugin.loaded，并且 builtin
// 插件能在 Setup 中通过 Context.Bus 订阅到这些事件。
func TestNewPluginHostPublishesLoadedToBuiltinSubscribers(t *testing.T) {
	ctx := context.Background()
	const derivedName = "zderived"
	registry := plugin.NewRegistry()

	var derivedEvents []string
	if err := registry.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: busTestManifest(derivedName),
			Setup: func(pctx *plugin.Context) (any, error) {
				if pctx.Bus == nil {
					return nil, errors.New("Context.Bus is nil for derived plugin")
				}
				pctx.Bus.Subscribe(plugin.TopicPluginLoaded, func(_ context.Context, payload any) error {
					event, ok := payload.(plugin.LoadedEvent)
					if !ok {
						return fmt.Errorf("unexpected payload %T", payload)
					}
					derivedEvents = append(derivedEvents, event.Name)
					return nil
				})
				return "derived", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register derived: %v", err)
	}

	var builtinEvents []string
	if err := registry.Register(subscribeLoadedInSetup(ping.New, &builtinEvents)); err != nil {
		t.Fatalf("Register ping: %v", err)
	}

	account := testAccountRef()
	host, err := newPluginHost(plugin.HostConfig{
		Scope:    plugin.ScopeAccount,
		Account:  &account,
		Registry: registry,
		Engine:   engine.New(),
	})
	if err != nil {
		t.Fatalf("newPluginHost: %v", err)
	}
	bus := host.Bus()
	if bus == nil {
		t.Fatal("newPluginHost did not create an event bus")
	}
	if err := host.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = host.Stop(ctx) }()
	if host.Bus() != bus {
		t.Fatal("host bus changed during its lifetime")
	}
	if _, ok := host.Get("ping"); !ok {
		t.Fatal("builtin ping instance missing")
	}

	// orderNames 按名字排序，Setup 顺序为 ping -> zderived；
	// loaded 事件在整批 Setup 之后按该顺序发布。
	want := []string{"ping", derivedName}
	if !reflect.DeepEqual(derivedEvents, want) {
		t.Fatalf("derived subscriber saw %v, want %v", derivedEvents, want)
	}
	if !reflect.DeepEqual(builtinEvents, want) {
		t.Fatalf("builtin subscriber saw %v, want %v", builtinEvents, want)
	}
}

type busObserver struct {
	events []string
}

// TestNewPluginHostUsesDedicatedBus 证明总线是 Host 局部的：两个账号 Host 不会
// 共享订阅，发布到其中一个不会惊动另一个。
func TestNewPluginHostUsesDedicatedBus(t *testing.T) {
	ctx := context.Background()
	newHost := func() *plugin.Host {
		t.Helper()
		registry := plugin.NewRegistry()
		if err := registry.Register(func() *plugin.Descriptor {
			return &plugin.Descriptor{
				Manifest: busTestManifest("observer"),
				Setup: func(pctx *plugin.Context) (any, error) {
					if pctx.Bus == nil {
						return nil, errors.New("Context.Bus is nil")
					}
					instance := &busObserver{}
					pctx.Bus.Subscribe("test.event", func(_ context.Context, payload any) error {
						instance.events = append(instance.events, fmt.Sprint(payload))
						return nil
					})
					return instance, nil
				},
			}
		}); err != nil {
			t.Fatalf("Register observer: %v", err)
		}
		account := testAccountRef()
		host, err := newPluginHost(plugin.HostConfig{
			Scope:    plugin.ScopeAccount,
			Account:  &account,
			Registry: registry,
		})
		if err != nil {
			t.Fatalf("newPluginHost: %v", err)
		}
		if err := host.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		return host
	}
	first, second := newHost(), newHost()
	defer func() { _ = first.Stop(ctx) }()
	defer func() { _ = second.Stop(ctx) }()

	if first.Bus() == second.Bus() {
		t.Fatal("account hosts must not share one event bus")
	}
	if err := first.Bus().Publish(ctx, "test.event", "one"); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	firstInstance, ok := first.Get("observer")
	if !ok {
		t.Fatal("first observer missing")
	}
	secondInstance, ok := second.Get("observer")
	if !ok {
		t.Fatal("second observer missing")
	}
	if got := firstInstance.(*busObserver).events; !reflect.DeepEqual(got, []string{"one"}) {
		t.Fatalf("first observer events = %v, want [one]", got)
	}
	if got := secondInstance.(*busObserver).events; len(got) != 0 {
		t.Fatalf("second observer events = %v, want none", got)
	}
}
