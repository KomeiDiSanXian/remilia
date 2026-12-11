package main

import (
	"os"
	"path/filepath"
	"testing"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return path
}

func TestLoadConfigDefaults(t *testing.T) {
	path := writeConfig(t, `
accounts:
  - account: "10001"
    onebot:
      listen: "127.0.0.1:8080"
`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Node.ID == "" || cfg.HA.Lease.Backend != "memory" || cfg.HA.Spool.Backend != "wal" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	a := cfg.Accounts[0]
	if a.Tenant != "default" || a.Platform != "onebot" || a.OneBot.Path != "/" {
		t.Fatalf("unexpected account defaults: %+v", a)
	}
	if a.SpoolDir == "" || a.OutboxDir == "" {
		t.Fatalf("missing data dirs: %+v", a)
	}
}

func TestLoadConfigRejectsInvalid(t *testing.T) {
	path := writeConfig(t, `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
ha:
  spool: {backend: nope}
`)
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("expected invalid spool backend to fail")
	}
}

func TestLoadConfigRejectsDuplicateAccount(t *testing.T) {
	path := writeConfig(t, `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
  - account: "10001"
    onebot: {listen: "127.0.0.1:8081"}
`)
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("expected duplicate account to fail")
	}
}

func TestLoadConfigRejectsTokenWithoutAdmin(t *testing.T) {
	path := writeConfig(t, `
admin:
  token: secret
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`)
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("expected admin token without listen to fail")
	}
}
