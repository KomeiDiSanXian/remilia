package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// 回归 #773：从 docs/v2/getting-started.md 提取最小快速开始 YAML 并执行严格
// --check，确保发布文档片段在字段/默认值变化后不会静默失效。
func TestQuickstartMinimalConfigPassesCheck773(t *testing.T) {
	doc := readRepoFile(t, "docs", "v2", "getting-started.md")
	snippet := extractYAMLBlockAfter(t, doc, "编辑 `config.v2.yaml` 的最小账号配置：")
	if !strings.Contains(snippet, "version: 1") || !strings.Contains(snippet, "state:") {
		t.Fatalf("unexpected quickstart YAML snippet:\n%s", snippet)
	}
	path := writeConfig(t, snippet)

	var stdout, stderr strings.Builder
	if err := runWith(context.Background(), []string{"--check", "--config", path}, &stdout, &stderr); err != nil {
		t.Fatalf("quickstart snippet failed --check: %v (stdout=%s stderr=%s)", err, stdout.String(), stderr.String())
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig quickstart snippet: %v", err)
	}
	if cfg.Version != 1 {
		t.Fatalf("quickstart version = %d, want 1", cfg.Version)
	}
	if cfg.Node.ID != "node-a" {
		t.Fatalf("quickstart node.id = %q, want node-a", cfg.Node.ID)
	}
	if len(cfg.Accounts) != 1 {
		t.Fatalf("quickstart accounts = %d, want 1", len(cfg.Accounts))
	}
	ac := cfg.Accounts[0]
	if ac.Tenant != "default" || ac.Platform != "onebot" || ac.Account != "10001" {
		t.Fatalf("quickstart account ref = %s/%s/%s, want default/onebot/10001", ac.Tenant, ac.Platform, ac.Account)
	}
	if ac.OneBot.Mode != "reverse" || ac.OneBot.Listen != "127.0.0.1:8080" || ac.OneBot.Path != "/" {
		t.Fatalf("quickstart onebot = %+v, want reverse 127.0.0.1:8080 /", ac.OneBot)
	}
	for name, got := range map[string]string{
		"spool_dir":  ac.SpoolDir,
		"outbox_dir": ac.OutboxDir,
		"state_dir":  ac.StateDir,
	} {
		if slash := filepath.ToSlash(got); !strings.HasPrefix(slash, "data/v2/") {
			t.Errorf("quickstart %s = %q, want data/v2/... isolation path", name, got)
		}
	}
	if cfg.State.Backend != "sqlite" {
		t.Fatalf("quickstart state.backend = %q, want sqlite", cfg.State.Backend)
	}
	// 单节点最小快速开始不得暗中要求 Redis/etcd/插件配置。
	if cfg.HA.Mode != "process" || cfg.HA.Lease.Backend != "memory" ||
		cfg.HA.Spool.Backend != "wal" || cfg.HA.Outbox.Backend != "file" {
		t.Fatalf("quickstart ha = mode:%q lease:%q spool:%q outbox:%q, want local process defaults",
			cfg.HA.Mode, cfg.HA.Lease.Backend, cfg.HA.Spool.Backend, cfg.HA.Outbox.Backend)
	}
	if len(cfg.ExternalPlugins) != 0 {
		t.Fatalf("quickstart external_plugins = %d, want 0", len(cfg.ExternalPlugins))
	}

	// 文档必须保留首次连接验证说明与源码/发布产物两种--check 命令。
	for _, want := range []string{
		"go run ./cmd/remilia --config=config.v2.yaml --check",
		"./remilia --config=config.v2.yaml --check",
		"/ping",
		"pong",
		"/help",
		"deployment-modes.md",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("docs/v2/getting-started.md missing quickstart content %q", want)
		}
	}
	if out := stdout.String() + stderr.String(); strings.Contains(out, "secret") || strings.Contains(out, "token=") {
		t.Fatalf("--check output unexpectedly includes sensitive fields: %q", out)
	}
}
