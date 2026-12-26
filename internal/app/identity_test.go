package app

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func TestLoadConfigIdentityDefaults(t *testing.T) {
	cfg, err := LoadConfig(writeConfigFile(t, `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Identity.Enabled || cfg.Identity.Backend != "memory" {
		t.Fatalf("identity defaults = %+v", cfg.Identity)
	}

	enabled, err := LoadConfig(writeConfigFile(t, `
identity:
  enabled: true
  backend: file
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`))
	if err != nil {
		t.Fatalf("LoadConfig identity file: %v", err)
	}
	if !enabled.Identity.Enabled || enabled.Identity.Backend != "file" {
		t.Fatalf("identity = %+v", enabled.Identity)
	}
	if enabled.Identity.Dir != filepath.Join("data", "v2", "identity") {
		t.Fatalf("identity.dir = %q", enabled.Identity.Dir)
	}

	if _, err := LoadConfig(writeConfigFile(t, `
identity: {enabled: true, backend: sqlite}
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`)); err == nil {
		t.Fatal("unsupported identity backend should fail")
	}
	if _, err := LoadConfig(writeConfigFile(t, `
identity: {enabled: true, max_entries: -1}
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`)); err == nil {
		t.Fatal("negative identity.max_entries should fail")
	}
}

func TestLoadConfigIdentityNodeRequiresRedis(t *testing.T) {
	body := `
ha:
  mode: node
  lease:
    backend: etcd
    endpoints: ["etcd.internal:2379"]
  spool:
    backend: redis
    addr: "10.0.0.5:6379"
  outbox:
    backend: redis
state:
  backend: redis
  addr: "10.0.0.5:6379"
identity:
  enabled: true
  backend: memory
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`
	if _, err := LoadConfig(writeConfigFile(t, body)); err == nil {
		t.Fatal("node mode with identity memory should fail")
	}
	redisBody := `
ha:
  mode: node
  lease:
    backend: etcd
    endpoints: ["etcd.internal:2379"]
  spool:
    backend: redis
    addr: "10.0.0.5:6379"
  outbox:
    backend: redis
state:
  backend: redis
  addr: "10.0.0.5:6379"
identity:
  enabled: true
  backend: redis
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`
	if _, err := LoadConfig(writeConfigFile(t, redisBody)); err != nil {
		t.Fatalf("node mode with identity redis: %v", err)
	}
}

func TestBuildIdentityDisabledAndInjected(t *testing.T) {
	manager, closeFn, err := BuildIdentity(context.Background(), &Config{})
	if err != nil {
		t.Fatalf("BuildIdentity disabled: %v", err)
	}
	if manager != nil {
		t.Fatalf("disabled identity returned %T", manager)
	}
	if err := closeFn(); err != nil {
		t.Fatalf("close: %v", err)
	}
	services := accountServices(nil, Deps{})
	if _, ok := services["identity"]; ok {
		t.Fatal("disabled identity must not be injected")
	}

	hub := identity.NewHub(state.NewMemory())
	services = accountServices(nil, Deps{Identity: hub})
	if services["identity"] != hub {
		t.Fatalf("identity service = %T", services["identity"])
	}
	offline := offlineServices(Deps{Identity: hub})
	if offline["identity"] != hub {
		t.Fatalf("offline identity service = %T", offline["identity"])
	}
}

func TestBuildIdentityFilePersistence(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "identity")
	cfg := &Config{Identity: IdentityConfig{Enabled: true, Backend: "file", Dir: dir}}
	first, closeFirst, err := BuildIdentity(ctx, cfg)
	if err != nil {
		t.Fatalf("BuildIdentity: %v", err)
	}
	user, err := first.Graph("t").Link(ctx, "t", "", identity.Link{Platform: "p", Account: "a", UID: "u1"})
	if err != nil {
		t.Fatalf("Link: %v", err)
	}
	if err := closeFirst(); err != nil {
		t.Fatalf("close: %v", err)
	}
	second, closeSecond, err := BuildIdentity(ctx, cfg)
	if err != nil {
		t.Fatalf("BuildIdentity second: %v", err)
	}
	defer func() { _ = closeSecond() }()
	got, ok := second.ResolveUser(ctx, identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}, "u1")
	if !ok || got != user.ID {
		t.Fatalf("resolved after reopen = (%q, %v), want %s", got, ok, user.ID)
	}
	if other, ok := second.ResolveUser(ctx, identity.AccountRef{Tenant: "other", Platform: "p", Account: "a"}, "u1"); ok || other != "" {
		t.Fatalf("cross-tenant resolve = (%q, %v)", other, ok)
	}
}
