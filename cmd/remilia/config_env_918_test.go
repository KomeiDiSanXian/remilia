package main

// Regression tests for #918: CLI --check uses ParseConfig scalar-node env
// expansion so metacharacters/newlines stay literal values and cannot inject
// YAML structure.

import (
	"bytes"
	"testing"
)

func TestCheck918EnvMetacharactersRemainScalar(t *testing.T) {
	const (
		envName  = "REMILIA918_CLI_TOKEN"
		envValue = "group #ops: value\ninjected: true"
	)
	t.Setenv(envName, envValue)
	path := writeConfig(t, `logging:
  level: info
  format: text
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot:
      listen: "127.0.0.1:8080"
      token: ${`+envName+`}
`)

	var stdout, stderr bytes.Buffer
	if err := runWith(t.Context(), []string{"--check", "--config", path}, &stdout, &stderr); err != nil {
		t.Fatalf("--check rejected valid env metacharacter config: %v (stdout=%q stderr=%q)", err, stdout.String(), stderr.String())
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("--check wrote output on success: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(cfg.Accounts) != 1 {
		t.Fatalf("accounts = %d, want 1 (no injected structure)", len(cfg.Accounts))
	}
	if got := cfg.Accounts[0].OneBot.Token; got != envValue {
		t.Fatalf("token = %q, want %q", got, envValue)
	}
	if cfg.Logging.Level != "info" {
		t.Fatalf("logging.level = %q, want info", cfg.Logging.Level)
	}
}
