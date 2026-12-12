package app

import (
	"context"
	"log/slog"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type serviceCapture struct {
	services map[string]any
}

func captureRegistry(t *testing.T, sink *serviceCapture) *plugin.Registry {
	t.Helper()
	reg := plugin.NewRegistry()
	err := reg.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2",
				Name:       "servicecapture",
				Version:    "1.0.0",
				Scope:      plugin.ScopeAccount,
				Source:     plugin.SourceBuiltin,
				Isolation:  plugin.IsolationInProc,
			},
			Setup: func(pctx *plugin.Context) (any, error) {
				sink.services = pctx.Services
				return nil, nil
			},
		}
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	return reg
}

func TestBuildRuntimeInjectsAccountServices(t *testing.T) {
	dir := t.TempDir()
	cfg, ac := baseConfig(dir)
	capture := &serviceCapture{}
	shutdownCalled := false
	rt, err := BuildRuntimeWithOptions(context.Background(), cfg, ac, Deps{
		Registry: captureRegistry(t, capture),
		Logger:   slog.Default(),
		Version:  plugin.VersionInfo{Distribution: "2.0.1", Framework: "v2.0.0"},
		Shutdown: func() { shutdownCalled = true },
	}, RuntimeOptions{Outbox: &noopOutbox{}, State: state.NewMemory()})
	if err != nil {
		t.Fatalf("BuildRuntimeWithOptions: %v", err)
	}
	defer func() { _ = rt.Stop(context.Background()) }()

	if capture.services == nil {
		t.Fatal("plugin did not receive services")
	}
	version, ok := capture.services[plugin.ServiceVersion].(plugin.VersionInfo)
	if !ok || version.Distribution != "2.0.1" || version.Framework != "v2.0.0" {
		t.Fatalf("version service = %+v (%T)", capture.services[plugin.ServiceVersion], capture.services[plugin.ServiceVersion])
	}
	shutdown, ok := capture.services[plugin.ServiceShutdown].(func())
	if !ok {
		t.Fatalf("shutdown service = %T", capture.services[plugin.ServiceShutdown])
	}
	shutdown()
	if !shutdownCalled {
		t.Fatal("shutdown service did not call the injected callback")
	}
	if capture.services["platform"] == nil {
		t.Fatal("account host must still inject the platform service")
	}
	if _, ok := capture.services[plugin.ServiceOffline]; ok {
		t.Fatal("online runtime must not be marked offline")
	}
}

func TestBuildOfflineInjectsVersionAndOfflineService(t *testing.T) {
	dir := t.TempDir()
	cfg, ac := baseConfig(dir)
	capture := &serviceCapture{}
	acct, err := BuildOffline(context.Background(), cfg, ac, Deps{
		Registry: captureRegistry(t, capture),
		Logger:   slog.Default(),
		Version:  plugin.VersionInfo{Distribution: "2.0.1"},
	}, OfflineOptions{Emitter: &captureEmitter{}})
	if err != nil {
		t.Fatalf("BuildOffline: %v", err)
	}
	defer func() { _ = acct.Close(context.Background()) }()

	if capture.services == nil {
		t.Fatal("plugin did not receive services")
	}
	version, ok := capture.services[plugin.ServiceVersion].(plugin.VersionInfo)
	if !ok || version.Distribution != "2.0.1" {
		t.Fatalf("version service = %+v", capture.services[plugin.ServiceVersion])
	}
	if offline, _ := capture.services[plugin.ServiceOffline].(bool); !offline {
		t.Fatal("offline account must mark ServiceOffline")
	}
}
