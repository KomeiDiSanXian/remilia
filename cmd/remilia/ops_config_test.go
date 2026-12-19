package main

import (
	"crypto/sha256"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type opsTestKey struct {
	ID  string
	Key string
}

type opsTestConfigOptions struct {
	Root           string
	Accounts       []cliTestAccount
	StateBackend   string
	StateDir       string
	StateAddr      string
	LeaseBackend   string
	LeaseDir       string
	LeaseAddr      string
	SpoolBackend   string
	SpoolAddr      string
	RedisUsername  string
	RedisPassword  string
	OutboxBackend  string
	OutboxAddr     string
	DLQEnabled     bool
	DLQDir         string
	Keys           []opsTestKey
	ActiveKeyID    string
	EncryptState   *bool
	EncryptAudit   *bool
	EncryptBackups *bool
	AllowLegacy    *bool
	AdminListen    string
	AdminAuditPath string
	MediaDir       string
}

func opsTestKeyMaterial(fill byte) string {
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = fill
	}
	return base64.StdEncoding.EncodeToString(raw)
}

//go:fix inline
func boolPtr(v bool) *bool { return new(v) }

func opsString(value string) string { return yamlString(value) }

func writeOpsConfig(t *testing.T, opts opsTestConfigOptions) string {
	t.Helper()
	root := opts.Root
	if root == "" {
		t.Fatal("writeOpsConfig: root is required")
	}
	if len(opts.Accounts) == 0 {
		opts.Accounts = []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}}
	}
	if opts.StateBackend == "" {
		opts.StateBackend = "file"
	}
	if opts.LeaseBackend == "" {
		opts.LeaseBackend = "memory"
	}
	if opts.SpoolBackend == "" {
		opts.SpoolBackend = "wal"
	}
	if opts.OutboxBackend == "" {
		opts.OutboxBackend = "file"
	}
	var b strings.Builder
	b.WriteString("version: 1\n")
	b.WriteString("node: {id: ops-cli-test-node}\n")
	b.WriteString("logging: {level: error, format: text}\n")
	b.WriteString("accounts:\n")
	for i, ac := range opts.Accounts {
		tenant := ac.Tenant
		if tenant == "" {
			tenant = "default"
		}
		platform := ac.Platform
		if platform == "" {
			platform = "onebot"
		}
		account := ac.Account
		if account == "" {
			account = "10001"
		}
		stateDir := ac.StateDir
		if stateDir == "" {
			stateDir = filepath.Join(root, "account-state", tenant, platform, account)
		}
		b.WriteString("  - tenant: " + opsString(tenant) + "\n")
		b.WriteString("    platform: " + opsString(platform) + "\n")
		b.WriteString("    account: " + opsString(account) + "\n")
		if platform == "onebot" {
			b.WriteString("    onebot: {mode: reverse, listen: \"127.0.0.1:0\", path: \"/\"}\n")
		} else if platform == "terminal" {
			b.WriteString("    terminal: {chat_id: terminal, prompt: \"> \"}\n")
		}
		b.WriteString("    spool_dir: " + opsString(filepath.Join(root, "account-spool", tenant, platform, account)) + "\n")
		b.WriteString("    outbox_dir: " + opsString(filepath.Join(root, "account-outbox", tenant, platform, account)) + "\n")
		b.WriteString("    state_dir: " + opsString(stateDir) + "\n")
		b.WriteString("    reply_policy: fail\n")
		_ = i
	}
	b.WriteString("state:\n")
	b.WriteString("  backend: " + opsString(opts.StateBackend) + "\n")
	if opts.StateDir != "" {
		b.WriteString("  dir: " + opsString(opts.StateDir) + "\n")
	}
	if opts.StateAddr != "" {
		b.WriteString("  addr: " + opsString(opts.StateAddr) + "\n")
	}
	if opts.DLQEnabled {
		b.WriteString("dlq:\n  enabled: true\n")
		if opts.DLQDir != "" {
			b.WriteString("  dir: " + opsString(opts.DLQDir) + "\n")
		}
	} else if opts.DLQDir != "" {
		b.WriteString("dlq:\n  enabled: false\n  dir: " + opsString(opts.DLQDir) + "\n")
	}
	if opts.AdminListen != "" || opts.AdminAuditPath != "" {
		b.WriteString("admin:\n")
		if opts.AdminListen != "" {
			b.WriteString("  listen: " + opsString(opts.AdminListen) + "\n")
		}
		if opts.AdminAuditPath != "" {
			b.WriteString("  audit_path: " + opsString(opts.AdminAuditPath) + "\n")
		}
	}
	if opts.MediaDir != "" {
		b.WriteString("media:\n  backend: local\n  dir: " + opsString(opts.MediaDir) + "\n")
	}
	if len(opts.Keys) > 0 {
		b.WriteString("secrets:\n  encryption:\n    enabled: true\n")
		if opts.ActiveKeyID != "" {
			b.WriteString("    active_key_id: " + opsString(opts.ActiveKeyID) + "\n")
		}
		b.WriteString("    keys:\n")
		for _, key := range opts.Keys {
			b.WriteString("      - id: " + opsString(key.ID) + "\n")
			b.WriteString("        key: " + opsString(key.Key) + "\n")
		}
		encryptState := true
		if opts.EncryptState != nil {
			encryptState = *opts.EncryptState
		}
		encryptAudit := true
		if opts.EncryptAudit != nil {
			encryptAudit = *opts.EncryptAudit
		}
		encryptBackups := true
		if opts.EncryptBackups != nil {
			encryptBackups = *opts.EncryptBackups
		}
		b.WriteString("    encrypt_state: " + boolText(encryptState) + "\n")
		b.WriteString("    encrypt_audit: " + boolText(encryptAudit) + "\n")
		b.WriteString("    encrypt_backups: " + boolText(encryptBackups) + "\n")
		if opts.AllowLegacy != nil {
			b.WriteString("    allow_legacy_plaintext: " + boolText(*opts.AllowLegacy) + "\n")
		}
	}
	b.WriteString("ha:\n  mode: process\n  profile: standard\n")
	b.WriteString("  lease:\n    backend: " + opsString(opts.LeaseBackend) + "\n")
	if opts.LeaseDir != "" {
		b.WriteString("    dir: " + opsString(opts.LeaseDir) + "\n")
	}
	if opts.LeaseAddr != "" {
		b.WriteString("    addr: " + opsString(opts.LeaseAddr) + "\n")
	}
	b.WriteString("    ttl: 10s\n    renew: 3s\n    grace: 0s\n")
	b.WriteString("  spool:\n    backend: " + opsString(opts.SpoolBackend) + "\n")
	if opts.SpoolAddr != "" {
		b.WriteString("    addr: " + opsString(opts.SpoolAddr) + "\n")
	}
	if opts.RedisUsername != "" {
		b.WriteString("    username: " + opsString(opts.RedisUsername) + "\n")
	}
	if opts.RedisPassword != "" {
		b.WriteString("    password: " + opsString(opts.RedisPassword) + "\n")
	}
	b.WriteString("  outbox:\n    backend: " + opsString(opts.OutboxBackend) + "\n")
	if opts.OutboxAddr != "" {
		b.WriteString("    addr: " + opsString(opts.OutboxAddr) + "\n")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatalf("mkdir ops config root: %v", err)
	}
	path := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatalf("write ops config: %v", err)
	}
	return path
}

func boolText(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

func hashFile(t *testing.T, path string) [32]byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return sha256.Sum256(raw)
}
