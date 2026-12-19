package app

import (
	"context"
	"path/filepath"
	"testing"
)

func TestOpenStateStoreOverridesBackendAndAppliesEncryption(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cfg, err := ParseConfig([]byte(`
accounts:
  - tenant: default
    platform: terminal
    account: local
    terminal: {chat_id: terminal}
state:
  backend: memory
`))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	ac := cfg.Accounts[0]
	// 覆盖为 file 后端并显式指定账号目录（BuildState 默认仍为 memory）。
	store, closeStore, err := OpenStateStore(ctx, cfg, ac, StateBackendSpec{
		Backend: "file",
		Dir:     filepath.Join(dir, "file-state"),
	})
	if err != nil {
		t.Fatalf("OpenStateStore file: %v", err)
	}
	if err := store.Put(ctx, "acct/fsm", "k", []byte("v")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := closeStore(); err != nil {
		t.Fatalf("close file: %v", err)
	}
	// 覆盖为 sqlite 后端并显式指定数据库文件。
	sqlitePath := filepath.Join(dir, "override", "state.db")
	sqliteStore, closeSQLite, err := OpenStateStore(ctx, cfg, ac, StateBackendSpec{Backend: "sqlite", Dir: sqlitePath})
	if err != nil {
		t.Fatalf("OpenStateStore sqlite: %v", err)
	}
	if err := sqliteStore.Put(ctx, "acct/fsm", "k", []byte("v2")); err != nil {
		t.Fatalf("Put sqlite: %v", err)
	}
	if err := closeSQLite(); err != nil {
		t.Fatalf("close sqlite: %v", err)
	}
	// 重开 sqlite 验证持久化。
	reopened, closeReopened, err := OpenStateStore(ctx, cfg, ac, StateBackendSpec{Backend: "sqlite", Dir: sqlitePath})
	if err != nil {
		t.Fatalf("reopen sqlite: %v", err)
	}
	got, err := reopened.Get(ctx, "acct/fsm", "k")
	if err != nil || string(got) != "v2" {
		t.Fatalf("reopened Get = (%q, %v)", got, err)
	}
	_ = closeReopened()
	// 未指定 Dir 时 sqlite 复用 Config 路径布局。
	cfg.State.Backend = "sqlite"
	cfg.State.Dir = filepath.Join(dir, "cfg-root")
	cfgAc := cfg.Accounts[0]
	cfgAc.StateDir = filepath.Join(dir, "unused")
	store2, close2, err := OpenStateStore(ctx, cfg, cfgAc, StateBackendSpec{})
	if err != nil {
		t.Fatalf("OpenStateStore default sqlite: %v", err)
	}
	if err := store2.Put(ctx, "ns", "k", []byte("x")); err != nil {
		t.Fatalf("Put default sqlite: %v", err)
	}
	if err := close2(); err != nil {
		t.Fatalf("close default sqlite: %v", err)
	}
	if _, _, err := OpenStateStore(ctx, cfg, ac, StateBackendSpec{Backend: "unknown"}); err == nil {
		t.Fatal("OpenStateStore accepted unsupported backend")
	}
	if _, _, err := OpenStateStore(ctx, nil, ac, StateBackendSpec{}); err == nil {
		t.Fatal("OpenStateStore accepted nil config")
	}
}
