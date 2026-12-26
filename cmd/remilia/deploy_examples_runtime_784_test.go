package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
	"gopkg.in/yaml.v3"
)

// 回归 #784：真实 config.example.yaml 仅替换临时路径/动态端口后应可通过
// runWith 完整启动/优雅停机，并生成可重开的 WAL/outbox/sqlite state 产物。
func TestDeploySingleNodeExampleRuntime784(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := t.TempDir()
	raw := readRepoFile(t, "config.example.yaml")
	cfg, err := LoadConfig(writeConfig(t, raw))
	if err != nil {
		t.Fatalf("LoadConfig config.example.yaml: %v", err)
	}
	if len(cfg.Accounts) == 0 {
		t.Fatal("config.example has no accounts")
	}
	cfg.Admin.Listen = "127.0.0.1:0"
	cfg.Admin.AuditPath = filepath.Join(dir, "admin", "audit.jsonl")
	cfg.Admin.IdempotencyPath = filepath.Join(dir, "admin", "idempotency.json")
	ac := &cfg.Accounts[0]
	ac.OneBot.Listen = "127.0.0.1:0"
	spoolDir := filepath.Join(dir, "account", "spool")
	outboxDir := filepath.Join(dir, "account", "outbox")
	stateDir := filepath.Join(dir, "account", "state")
	ac.SpoolDir = spoolDir
	ac.OutboxDir = outboxDir
	ac.StateDir = stateDir
	cfg.Egress.DLQDir = filepath.Join(dir, "egress-dlq")
	encoded, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatalf("yaml.Marshal config: %v", err)
	}
	configPath := filepath.Join(dir, "config.v2.yaml")
	if err := os.WriteFile(configPath, encoded, 0o600); err != nil {
		t.Fatalf("write temp config: %v", err)
	}
	if _, err := LoadConfig(configPath); err != nil {
		t.Fatalf("LoadConfig rewritten example: %v", err)
	}

	var stdout bytes.Buffer
	stderr := newCancelOnNeedleWriter("[remilia] v2 running:", cancel)
	errCh := make(chan error, 1)
	go func() {
		errCh <- runWith(ctx, []string{"-config", configPath}, &stdout, stderr)
	}()
	select {
	case <-stderr.found:
	case <-time.After(20 * time.Second):
		cancel()
		t.Fatalf("config.example runtime did not reach running state:\nstdout=%s\nstderr=%s", stdout.String(), stderr.String())
	}
	var runErr error
	select {
	case runErr = <-errCh:
	case <-time.After(20 * time.Second):
		cancel()
		t.Fatal("config.example runtime did not shut down after cancellation")
	}
	if runErr != nil {
		t.Fatalf("runWith returned error: %v\nstderr=%s", runErr, stderr.String())
	}
	logs := stderr.String()
	for _, want := range []string{
		"[remilia] v2 running:",
		"distribution_version=",
		"framework_version=",
		"node=node-a",
		"[remilia] admin listening on 127.0.0.1:",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("startup logs missing %q:\n%s", want, logs)
		}
	}
	if strings.Contains(logs, "admin stop:") {
		t.Fatalf("shutdown logged admin stop error:\n%s", logs)
	}
	if info, err := os.Stat(filepath.Join(stateDir, "state.db")); err != nil || info.IsDir() {
		t.Fatalf("sqlite state db missing after config.example runtime: info=%v err=%v", info, err)
	}
	if _, err := os.Stat(filepath.Join(outboxDir, "outbox.log")); err != nil {
		t.Fatalf("file outbox log missing after config.example runtime: %v", err)
	}
	if _, err := os.Stat(spoolDir); err != nil {
		t.Fatalf("WAL spool dir missing after config.example runtime: %v", err)
	}
	w, err := wal.Open(spoolDir)
	if err != nil {
		t.Fatalf("reopen WAL after config.example shutdown: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close reopened WAL: %v", err)
	}
}
