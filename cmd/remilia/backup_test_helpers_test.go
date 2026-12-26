package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type cliTestAccount struct {
	Tenant   string
	Platform string
	Account  string
	StateDir string
}

type cliTestConfigOptions struct {
	NodeID            string
	Accounts          []cliTestAccount
	StateBackend      string
	StateDir          string
	StateAddr         string
	LeaseBackend      string
	LeaseDir          string
	LeaseUsername     string
	LeasePassword     string
	MediaDir          string
	EncryptionKeyID   string
	EncryptionKey     string
	EncryptStateOff   bool
	EncryptBackupsOff bool
	EncryptAuditOff   bool
	AllowLegacy       *bool
	StateMaxEntries   int
}

func yamlString(value string) string {
	return strconv.Quote(filepath.ToSlash(value))
}

func writeCLIBackupConfig(t *testing.T, root string, opts cliTestConfigOptions) string {
	t.Helper()
	if len(opts.Accounts) == 0 {
		opts.Accounts = []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}}
	}
	if opts.StateBackend == "" {
		opts.StateBackend = "file"
	}
	if opts.LeaseBackend == "" {
		opts.LeaseBackend = "memory"
	}
	if opts.NodeID == "" {
		opts.NodeID = "cli-test-node"
	}
	var b strings.Builder
	b.WriteString("version: 1\n")
	b.WriteString("node: {id: " + opts.NodeID + "}\n")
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
			stateDir = filepath.Join(root, fmt.Sprintf("account-%d-state", i))
		}
		b.WriteString("  - tenant: " + yamlString(tenant) + "\n")
		b.WriteString("    platform: " + yamlString(platform) + "\n")
		b.WriteString("    account: " + yamlString(account) + "\n")
		b.WriteString("    onebot: {mode: reverse, listen: \"127.0.0.1:0\", path: \"/\"}\n")
		b.WriteString("    spool_dir: " + yamlString(filepath.Join(root, fmt.Sprintf("account-%d-spool", i))) + "\n")
		b.WriteString("    outbox_dir: " + yamlString(filepath.Join(root, fmt.Sprintf("account-%d-outbox", i))) + "\n")
		b.WriteString("    state_dir: " + yamlString(stateDir) + "\n")
		b.WriteString("    reply_policy: fail\n")
	}
	b.WriteString("state:\n")
	b.WriteString("  backend: " + yamlString(opts.StateBackend) + "\n")
	if opts.StateDir != "" {
		b.WriteString("  dir: " + yamlString(opts.StateDir) + "\n")
	}
	if opts.StateAddr != "" {
		b.WriteString("  addr: " + yamlString(opts.StateAddr) + "\n")
	}
	if opts.StateMaxEntries > 0 {
		b.WriteString(fmt.Sprintf("  max_entries: %d\n", opts.StateMaxEntries))
	}
	if opts.MediaDir != "" {
		b.WriteString("media:\n")
		b.WriteString("  backend: local\n")
		b.WriteString("  dir: " + yamlString(opts.MediaDir) + "\n")
	}
	if opts.EncryptionKey != "" {
		b.WriteString("secrets:\n")
		b.WriteString("  encryption:\n")
		b.WriteString("    enabled: true\n")
		if opts.EncryptionKeyID != "" {
			b.WriteString("    active_key_id: " + yamlString(opts.EncryptionKeyID) + "\n")
		}
		b.WriteString("    keys:\n")
		b.WriteString("      - id: " + yamlString(opts.EncryptionKeyID) + "\n")
		b.WriteString("        key: " + yamlString(opts.EncryptionKey) + "\n")
		b.WriteString(fmt.Sprintf("    encrypt_state: %t\n", !opts.EncryptStateOff))
		b.WriteString(fmt.Sprintf("    encrypt_audit: %t\n", !opts.EncryptAuditOff))
		// encrypt_backups 默认 true；显式关闭由 EncryptBackupsOff 控制。
		b.WriteString(fmt.Sprintf("    encrypt_backups: %t\n", !opts.EncryptBackupsOff))
		if opts.AllowLegacy != nil {
			b.WriteString(fmt.Sprintf("    allow_legacy_plaintext: %t\n", *opts.AllowLegacy))
		}
	}
	b.WriteString("ha:\n")
	b.WriteString("  mode: process\n")
	b.WriteString("  profile: standard\n")
	b.WriteString("  lease:\n")
	b.WriteString("    backend: " + yamlString(opts.LeaseBackend) + "\n")
	if opts.LeaseDir != "" {
		b.WriteString("    dir: " + yamlString(opts.LeaseDir) + "\n")
	}
	if opts.LeaseUsername != "" {
		b.WriteString("    username: " + yamlString(opts.LeaseUsername) + "\n")
	}
	if opts.LeasePassword != "" {
		b.WriteString("    password: " + yamlString(opts.LeasePassword) + "\n")
	}
	b.WriteString("    ttl: 10s\n")
	b.WriteString("    renew: 3s\n")
	b.WriteString("    grace: 0s\n")
	b.WriteString("  spool: {backend: wal}\n")
	b.WriteString("  outbox: {backend: file}\n")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatalf("mkdir config root: %v", err)
	}
	path := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func loadCLITestConfig(t *testing.T, path string) *app.Config {
	t.Helper()
	cfg, err := app.LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig(%s): %v", path, err)
	}
	return cfg
}

func cliAccountByKey(t *testing.T, cfg *app.Config, key string) app.AccountConfig {
	t.Helper()
	for _, ac := range cfg.Accounts {
		if ac.AccountRef().Key() == key {
			return ac
		}
	}
	t.Fatalf("account %s not found in config accounts", key)
	return app.AccountConfig{}
}

type cliSeedEntry struct {
	Namespace string
	Key       string
	Value     []byte
	TTL       time.Duration
}

func seedCLIAccountEntries(t *testing.T, cfgPath, accountKey string, entries []cliSeedEntry) {
	t.Helper()
	cfg := loadCLITestConfig(t, cfgPath)
	ac := cliAccountByKey(t, cfg, accountKey)
	ctx := context.Background()
	store, closeStore, err := app.BuildState(ctx, cfg, ac)
	if err != nil {
		t.Fatalf("BuildState seed: %v", err)
	}
	scoped := state.Scoped(store, accountKey)
	for _, entry := range entries {
		var opts []state.Opt
		if entry.TTL > 0 {
			opts = append(opts, state.WithTTL(entry.TTL))
		}
		if err := scoped.Put(ctx, entry.Namespace, entry.Key, entry.Value, opts...); err != nil {
			_ = closeStore()
			t.Fatalf("seed Put %s/%s: %v", entry.Namespace, entry.Key, err)
		}
	}
	if err := closeStore(); err != nil {
		t.Fatalf("close seeded store: %v", err)
	}
}

func getCLIAccountValue(t *testing.T, cfgPath, accountKey, namespace, key string) ([]byte, error) {
	t.Helper()
	cfg := loadCLITestConfig(t, cfgPath)
	ac := cliAccountByKey(t, cfg, accountKey)
	ctx := context.Background()
	store, closeStore, err := app.BuildState(ctx, cfg, ac)
	if err != nil {
		t.Fatalf("BuildState get: %v", err)
	}
	scoped := state.Scoped(store, accountKey)
	value, getErr := scoped.Get(ctx, namespace, key)
	closeErr := closeStore()
	if getErr != nil {
		return nil, getErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return value, nil
}

func snapshotCLIAccountRaw(t *testing.T, cfgPath, accountKey string) []state.Entry {
	t.Helper()
	cfg := loadCLITestConfig(t, cfgPath)
	ac := cliAccountByKey(t, cfg, accountKey)
	ctx := context.Background()
	store, closeStore, err := app.BuildState(ctx, cfg, ac)
	if err != nil {
		t.Fatalf("BuildState snapshot: %v", err)
	}
	entries, snapErr := state.SnapshotFiltered(ctx, store, accountKey+"/")
	closeErr := closeStore()
	if err := snapErr; err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if closeErr != nil {
		t.Fatalf("close snapshot store: %v", closeErr)
	}
	return entries
}

func execBackupCLI(t *testing.T, ctx context.Context, args ...string) (int, string, string) {
	t.Helper()
	if ctx == nil {
		ctx = context.Background()
	}
	if len(args) > 0 && args[0] == "backup" {
		args = args[1:]
	}
	var stdout, stderr bytes.Buffer
	code := runBackupCommandContext(ctx, args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func execStateCLI(t *testing.T, ctx context.Context, args ...string) (int, string, string) {
	t.Helper()
	if ctx == nil {
		ctx = context.Background()
	}
	if len(args) > 0 && args[0] == "state" {
		args = args[1:]
	}
	var stdout, stderr bytes.Buffer
	code := runStateCommandContext(ctx, args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

type cliRedisInfo struct {
	Raw      string
	Addr     string
	Username string
	Password string
}

func cliRedisFromEnv(t *testing.T) cliRedisInfo {
	t.Helper()
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		t.Skip("REDIS_URL not set; skipping Redis integration test (explicit local skip)")
	}
	opt, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatalf("parse REDIS_URL: %v", err)
	}
	return cliRedisInfo{Raw: raw, Addr: opt.Addr, Username: opt.Username, Password: opt.Password}
}

func assertCode(t *testing.T, got, want int, stdout, stderr string) {
	t.Helper()
	if got != want {
		t.Fatalf("exit code = %d, want %d\nstdout:\n%s\nstderr:\n%s", got, want, stdout, stderr)
	}
}

func assertContainsFold(t *testing.T, text, want string) {
	t.Helper()
	if !strings.Contains(strings.ToLower(text), strings.ToLower(want)) {
		t.Fatalf("text does not contain %q:\n%s", want, text)
	}
}

func assertFileAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be absent, stat err=%v", path, err)
	}
}

func assertDirEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected empty dir %s, got %v", dir, entries)
	}
}
