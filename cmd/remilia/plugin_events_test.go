package main

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

type routerReceiver struct {
	name   string
	events *[]string
	err    error
}

func (r *routerReceiver) HandlePluginEvent(_ context.Context, ev event.Event, emitter effect.Emitter) error {
	if emitter == nil {
		return errors.New("nil emitter")
	}
	if r.events != nil {
		*r.events = append(*r.events, r.name+":"+ev.ID)
	}
	return r.err
}

func routerHost(t *testing.T, scope plugin.Scope, name string, receiver *routerReceiver) *plugin.Host {
	t.Helper()
	registry := plugin.NewRegistry()
	if err := registry.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2",
				Name:       name,
				Version:    "1.0.0",
				Scope:      scope,
				Source:     plugin.SourceBuiltin,
				Isolation:  plugin.IsolationInProc,
			},
			Setup: func(*plugin.Context) (any, error) { return receiver, nil },
		}
	}); err != nil {
		t.Fatalf("register %s: %v", name, err)
	}
	host, err := plugin.NewHost(plugin.HostConfig{Scope: scope, Registry: registry})
	if err != nil {
		t.Fatalf("NewHost %s: %v", scope, err)
	}
	if err := host.Start(context.Background()); err != nil {
		t.Fatalf("Start %s: %v", scope, err)
	}
	t.Cleanup(func() { _ = host.Stop(context.Background()) })
	return host
}

func TestNodeClusterEventRouterDispatchesToBothHosts(t *testing.T) {
	var calls []string
	node := routerHost(t, plugin.ScopeNode, "node-recv", &routerReceiver{name: "node", events: &calls})
	cluster := routerHost(t, plugin.ScopeCluster, "cluster-recv", &routerReceiver{name: "cluster", events: &calls})
	router := &nodeClusterEventRouter{node: node}
	router.cluster.Store(cluster)
	em := &noopEmitter{}
	if err := router.DispatchEvent(context.Background(), event.Event{ID: "e1", Kind: event.KindGroupMessage}, em); err != nil {
		t.Fatalf("DispatchEvent: %v", err)
	}
	want := []string{"node:e1", "cluster:e1"}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("dispatch calls = %v, want %v", calls, want)
	}
	router.cluster.Store(nil)
	if err := router.DispatchEvent(context.Background(), event.Event{ID: "e2"}, em); err != nil {
		t.Fatalf("DispatchEvent without cluster: %v", err)
	}
	want = append(want, "node:e2")
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("dispatch calls = %v, want %v", calls, want)
	}
}

type noopEmitter struct{}

func (noopEmitter) Emit(context.Context, effect.Effect) error { return nil }
