package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/secret"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
	"github.com/KomeiDiSanXian/remilia/v2/state/encrypted"
)

func secretBaseConfig(extra string) string {
	return `
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot:
      mode: reverse
      listen: "127.0.0.1:8080"
` + extra
}

func writeSecretFile(t *testing.T, dir, name, value string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
		t.Fatalf("WriteFile %s: %v", name, err)
	}
}

func TestParseConfigResolvesSecretReferencesEnvFileAndPlugins(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("REMILIA429_TELEGRAM_TOKEN", "telegram-env-token")
	t.Setenv("REMILIA429_LITERAL_TOKEN", "literal-env-token")
	writeSecretFile(t, dir, "egress@v1", "egress-old-secret")
	writeSecretFile(t, dir, "egress@v2", "egress-new-secret")
	writeSecretFile(t, dir, "updater-token", "updater-secret-value")
	trustKey := "AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA=" // 32 bytes base64
	writeSecretFile(t, dir, "trust-pub", trustKey)
	body := secretBaseConfig(fmt.Sprintf(`
  - tenant: default
    platform: telegram
    account: "20002"
    telegram:
      token: secret:env/REMILIA429_TELEGRAM_TOKEN
      mode: polling
  - tenant: default
    platform: onebot
    account: "10002"
    onebot:
      mode: reverse
      listen: "127.0.0.1:8081"
      token: "${REMILIA429_LITERAL_TOKEN}"
secrets:
  timeout: 2s
  providers:
    file:
      dir: %q
egress:
  enabled: true
  dlq_dir: %q
  subscriptions:
    - name: audit
      url: "https://hooks.example.com/remilia"
      secret: secret:file/egress@v2
      secret_previous: secret:file/egress@v1
plugins:
  trust:
    keys:
      - id: deploy-2026
        public_key: secret:file/trust-pub
    lockfile: plugin.lock
    require_signature: true
  updater:
    api_token: secret:file/updater-token
`, dir, filepath.Join(dir, "dlq")))
	cfg, err := ParseConfig([]byte(body))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if cfg.Accounts[1].Telegram.Token != "telegram-env-token" {
		t.Fatalf("telegram token = %q", cfg.Accounts[1].Telegram.Token)
	}
	if cfg.Accounts[2].OneBot.Token != "literal-env-token" {
		t.Fatalf("literal env expansion = %q", cfg.Accounts[2].OneBot.Token)
	}
	if cfg.Plugins["updater"]["api_token"] != "updater-secret-value" {
		t.Fatalf("plugin upstream token = %v", cfg.Plugins["updater"]["api_token"])
	}
	if len(cfg.PluginTrust.Keys) != 1 || cfg.PluginTrust.Keys[0].PublicKey != trustKey {
		t.Fatalf("trust key = %+v", cfg.PluginTrust.Keys)
	}
	sub := cfg.Egress.Subscriptions[0]
	if sub.Secret != "egress-new-secret" || sub.SecretPrevious != "egress-old-secret" {
		t.Fatalf("egress secrets = %q / %q", sub.Secret, sub.SecretPrevious)
	}
	values := cfg.SecretValues()
	for _, want := range []string{"telegram-env-token", "egress-new-secret", "egress-old-secret", "updater-secret-value", trustKey} {
		if !containsString(values, want) {
			t.Fatalf("SecretValues missing %q: %v", want, values)
		}
	}
	refs := cfg.SecretRefs()
	if len(refs) < 5 {
		t.Fatalf("SecretRefs = %+v, want >=5 entries", refs)
	}
	for _, ref := range refs {
		if !ref.Resolved || ref.Pending {
			t.Fatalf("ref not resolved: %+v", ref)
		}
	}
}

func containsString(values []string, want string) bool {
	return slices.Contains(values, want)
}

func TestParseConfigRejectsUnresolvedAndMalformedRefsWithPathOnly(t *testing.T) {
	dir := t.TempDir()
	writeSecretFile(t, dir, "present", "PRESENT_SECRET_SENTINEL")
	// 用 telegram.token 验证 env/file/malformed 三类错误均带配置路径且不包含值。
	withTelegram := func(tokenRef string) string {
		return fmt.Sprintf(`
accounts:
  - tenant: default
    platform: telegram
    account: "20002"
    telegram:
      token: %s
      mode: polling
secrets:
  providers:
    file:
      dir: %q
`, tokenRef, dir)
	}
	missingEnv := withTelegram("secret:env/REMILIA429_MISSING_REF")
	if _, err := ParseConfig([]byte(missingEnv)); err == nil ||
		!strings.Contains(err.Error(), "accounts[0].telegram.token") ||
		!strings.Contains(err.Error(), "not found") {
		t.Fatalf("missing env error = %v", err)
	}
	missingFile := withTelegram("secret:file/missing")
	if _, err := ParseConfig([]byte(missingFile)); err == nil ||
		!strings.Contains(err.Error(), "accounts[0].telegram.token") ||
		strings.Contains(err.Error(), "PRESENT_SECRET_SENTINEL") {
		t.Fatalf("missing file error = %v", err)
	}
	malformed := withTelegram("secret:file/../escape")
	if err := func() error {
		_, err := ParseConfig([]byte(malformed))
		return err
	}(); err == nil ||
		!strings.Contains(err.Error(), "accounts[0].telegram.token") ||
		!strings.Contains(err.Error(), "malformed secret reference") {
		t.Fatalf("malformed ref error = %v", err)
	}
	if _, err := ParseConfig([]byte(withTelegram("secret:unknown/name"))); err == nil ||
		!strings.Contains(err.Error(), "accounts[0].telegram.token") ||
		!strings.Contains(err.Error(), "unknown provider") {
		t.Fatalf("unknown provider error = %v", err)
	}
	// 解析后的校验错误必须脱敏（配置值来自密钥引用）。
	writeSecretFile(t, dir, "bad-level", "SENTINEL_INVALID_LEVEL_429")
	if _, err := ParseConfig([]byte(secretBaseConfig(fmt.Sprintf(`
logging:
  level: secret:file/bad-level
secrets:
  providers:
    file:
      dir: %q
`, dir)))); err == nil ||
		strings.Contains(err.Error(), "SENTINEL_INVALID_LEVEL_429") ||
		!strings.Contains(err.Error(), "<redacted>") {
		t.Fatalf("validation error leaked resolved secret: %v", err)
	}
}

func TestParseConfigSecretsOfflineAndOnlineVaultProvider(t *testing.T) {
	var valueHits, healthHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app/token":
			valueHits.Add(1)
			if r.Header.Get("X-Vault-Token") != "vault-token" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{"value":"remote-secret-value","version":"v3"}`))
		case "/health":
			healthHits.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	body := fmt.Sprintf(`
accounts:
  - tenant: default
    platform: telegram
    account: "20002"
    telegram:
      token: secret:vault/app/token@v3
      mode: polling
secrets:
  timeout: 2s
  providers:
    vault:
      url: %q
      token: ${REMILIA429_VAULT_TOKEN}
      health_path: /health
`, srv.URL)
	t.Setenv("REMILIA429_VAULT_TOKEN", "vault-token")

	// 离线解析不产生网络请求，引用保留为占位并记录 pending。
	offlineCfg, err := ParseConfigWithOptions([]byte(body), ParseOptions{Offline: true})
	if err != nil {
		t.Fatalf("offline ParseConfig: %v", err)
	}
	if valueHits.Load() != 0 || healthHits.Load() != 0 {
		t.Fatalf("offline parse performed network calls: value=%d health=%d", valueHits.Load(), healthHits.Load())
	}
	if offlineCfg.Accounts[0].Telegram.Token != "secret:vault/app/token@v3" {
		t.Fatalf("offline token = %q, want unresolved placeholder", offlineCfg.Accounts[0].Telegram.Token)
	}
	refs := offlineCfg.SecretRefs()
	if len(refs) != 1 || !refs[0].Pending || refs[0].Resolved {
		t.Fatalf("offline refs = %+v", refs)
	}
	if containsString(offlineCfg.SecretValues(), "remote-secret-value") {
		t.Fatal("offline config contains unresolved secret value")
	}
	status := offlineCfg.SecretStatus(context.Background(), false)
	if valueHits.Load() != 0 || healthHits.Load() != 0 {
		t.Fatalf("offline SecretStatus performed network calls")
	}
	if len(status.Refs) != 1 || !status.Refs[0].Pending {
		t.Fatalf("offline status refs = %+v", status.Refs)
	}
	var vaultSkipped bool
	for _, p := range status.Providers {
		if p.Name == "vault" && p.Skipped {
			vaultSkipped = true
		}
	}
	if !vaultSkipped {
		t.Fatalf("offline status providers = %+v, want skipped vault", status.Providers)
	}

	// 在线解析解析外部 provider 并记录值用于脱敏。
	onlineCfg, err := ParseConfigWithOptions([]byte(body), ParseOptions{})
	if err != nil {
		t.Fatalf("online ParseConfig: %v", err)
	}
	if onlineCfg.Accounts[0].Telegram.Token != "remote-secret-value" {
		t.Fatalf("online token = %q", onlineCfg.Accounts[0].Telegram.Token)
	}
	if valueHits.Load() == 0 || !containsString(onlineCfg.SecretValues(), "remote-secret-value") {
		t.Fatalf("online parse did not resolve/record secret: hits=%d values=%v", valueHits.Load(), onlineCfg.SecretValues())
	}
	onlineStatus := offlineCfg.SecretStatus(context.Background(), true)
	if len(onlineStatus.Refs) != 1 || !onlineStatus.Refs[0].Resolved || onlineStatus.Refs[0].Error != "" {
		t.Fatalf("online status refs = %+v", onlineStatus.Refs)
	}
	var vaultOK bool
	for _, p := range onlineStatus.Providers {
		if p.Name == "vault" && p.Checked && p.OK {
			vaultOK = true
		}
	}
	if !vaultOK || healthHits.Load() == 0 {
		t.Fatalf("online provider health not checked: status=%+v healthHits=%d", onlineStatus.Providers, healthHits.Load())
	}
}

func TestParseConfigEncryptionValidationAndReadiness(t *testing.T) {
	key1 := "hex:" + strings.Repeat("11", 32)
	key2 := "hex:" + strings.Repeat("22", 32)
	body := func(extra string) string {
		return secretBaseConfig("secrets:\n  encryption:\n" + extra)
	}
	valid, err := ParseConfig([]byte(body(fmt.Sprintf(`    enabled: true
    active_key_id: k1
    keys:
      - id: k1
        key: %q
`, key1))))
	if err != nil {
		t.Fatalf("valid encryption ParseConfig: %v", err)
	}
	ring, err := valid.EncryptionKeyring()
	if err != nil || ring.ActiveKeyID() != "k1" || len(ring.KeyIDs()) != 1 {
		t.Fatalf("EncryptionKeyring = (%+v, %v)", ring, err)
	}
	if !valid.EncryptsState() || !valid.EncryptsAudit() || !valid.EncryptsBackups() {
		t.Fatal("default encryption scopes should all be true")
	}
	off, err := ParseConfig([]byte(body(fmt.Sprintf(`    enabled: true
    active_key_id: k2
    encrypt_state: false
    encrypt_audit: false
    encrypt_backups: false
    allow_legacy_plaintext: false
    keys:
      - id: k1
        key: %q
      - id: k2
        key: %q
`, key1, key2))))
	if err != nil {
		t.Fatalf("scoped encryption ParseConfig: %v", err)
	}
	if off.EncryptsState() || off.EncryptsAudit() || off.EncryptsBackups() || off.Secrets.Encryption.AllowsLegacyPlaintext() {
		t.Fatal("explicit encryption scope flags were not honored")
	}
	invalid := []struct {
		name string
		body string
		want string
	}{
		{"missing-keys", `    enabled: true
`, "requires at least one encryption key"},
		{"missing-active", fmt.Sprintf(`    enabled: true
    keys:
      - id: k1
        key: %q
      - id: k2
        key: %q
`, key1, key2), "active_key_id"},
		{"missing-active-present", fmt.Sprintf(`    enabled: true
    active_key_id: missing
    keys:
      - id: k1
        key: %q
`, key1), "not present"},
		{"duplicate", fmt.Sprintf(`    enabled: true
    active_key_id: k1
    keys:
      - id: k1
        key: %q
      - id: k1
        key: %q
`, key1, key2), "duplicate"},
		{"bad-key", `    enabled: true
    active_key_id: k1
    keys:
      - id: k1
        key: "not-a-key-SENTINEL"
`, "16, 24 or 32"},
	}
	for _, tc := range invalid {
		_, err := ParseConfig([]byte(body(tc.body)))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s error = %v, want contains %q", tc.name, err, tc.want)
		}
		if strings.Contains(err.Error(), "not-a-key-SENTINEL") {
			t.Fatalf("%s error leaked key text: %v", tc.name, err)
		}
	}
	// 单 key 可省略 active_key_id。
	single, err := ParseConfig([]byte(body(fmt.Sprintf(`    enabled: true
    keys:
      - id: sole
        key: %q
`, key1))))
	if err != nil {
		t.Fatalf("single key default active: %v", err)
	}
	ring, err = single.EncryptionKeyring()
	if err != nil || ring.ActiveKeyID() != "sole" {
		t.Fatalf("single key ring = (%+v, %v)", ring, err)
	}
}

// TestEncryptionKeyConfigUsesUnambiguousDecode604 覆盖 #604 的配置/Keyring 集成：
// 32 位 hex 配置按 16 字节密钥生效，raw: 可固定字面原文，畸形配置早期失败且不回显密钥。
func TestEncryptionKeyConfigUsesUnambiguousDecode604(t *testing.T) {
	hexKey := strings.Repeat("7a", 16)
	rawKey := "raw:" + strings.Repeat("G", 32)
	body := secretBaseConfig(fmt.Sprintf(`
secrets:
  encryption:
    enabled: true
    active_key_id: k1
    keys:
      - id: k1
        key: %q
      - id: k2
        key: %q
`, hexKey, rawKey))
	cfg, err := ParseConfig([]byte(body))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	ring, err := cfg.EncryptionKeyring()
	if err != nil {
		t.Fatalf("EncryptionKeyring: %v", err)
	}
	blob, err := ring.Seal("acct/604", []byte("config-key-roundtrip"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	expected, err := envelope.NewKeyring("k1",
		envelope.Key{ID: "k1", Material: bytes.Repeat([]byte{0x7a}, 16)},
		envelope.Key{ID: "k2", Material: []byte(strings.Repeat("G", 32))},
	)
	if err != nil {
		t.Fatalf("expected keyring: %v", err)
	}
	got, err := expected.Open("acct/604", blob)
	if err != nil || string(got) != "config-key-roundtrip" {
		t.Fatalf("expected key did not open config ciphertext: (%q, %v)", got, err)
	}

	badBody := secretBaseConfig(`
secrets:
  encryption:
    enabled: true
    active_key_id: k1
    keys:
      - id: k1
        key: "raw:CONFIG-SECRET-LEAK-604"
`)
	if _, err := ParseConfig([]byte(badBody)); err == nil || !strings.Contains(err.Error(), "16, 24 or 32") {
		t.Fatalf("ParseConfig malformed key error = %v, want key length validation error", err)
	} else if strings.Contains(err.Error(), "CONFIG-SECRET-LEAK-604") {
		t.Fatalf("ParseConfig error leaked key material: %v", err)
	}
}

func TestParseConfigEncryptionKeyFromExternalProviderOfflinePending(t *testing.T) {
	key := strings.Repeat("33", 32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/enc-key" {
			_, _ = w.Write([]byte(`{"value":"` + key + `"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	body := fmt.Sprintf(`
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot:
      mode: reverse
      listen: "127.0.0.1:8080"
secrets:
  timeout: 1s
  providers:
    vault:
      url: %q
  encryption:
    enabled: true
    active_key_id: k1
    keys:
      - id: k1
        key: secret:vault/enc-key
`, srv.URL)
	offline, err := ParseConfigWithOptions([]byte(body), ParseOptions{Offline: true})
	if err != nil {
		t.Fatalf("offline pending encryption key ParseConfig: %v", err)
	}
	if _, err := offline.EncryptionKeyring(); err == nil || !strings.Contains(err.Error(), "unresolved secret reference") {
		t.Fatalf("offline EncryptionKeyring = %v, want unresolved error", err)
	}
	status := offline.SecretStatus(context.Background(), false)
	if !status.Encryption.Pending || status.Encryption.Ready {
		t.Fatalf("offline encryption status = %+v, want pending/not ready", status.Encryption)
	}
	online, err := ParseConfigWithOptions([]byte(body), ParseOptions{})
	if err != nil {
		t.Fatalf("online encryption key ParseConfig: %v", err)
	}
	ring, err := online.EncryptionKeyring()
	if err != nil || ring.ActiveKeyID() != "k1" {
		t.Fatalf("online ring = (%+v, %v)", ring, err)
	}
	status = online.SecretStatus(context.Background(), true)
	if !status.Encryption.Ready || status.Encryption.Error != "" {
		t.Fatalf("online encryption status = %+v, want ready", status.Encryption)
	}
}

func TestBuildStateEncryptedRotationLegacyAndTypedErrors(t *testing.T) {
	ctx := context.Background()
	stateDir := filepath.Join(t.TempDir(), "state")
	bodyWithKey := func(active string, keys []struct{ id, material string }, allowLegacy bool) *Config {
		var keyBlock strings.Builder
		for _, key := range keys {
			fmt.Fprintf(&keyBlock, "      - id: %s\n        key: hex:%s\n", key.id, key.material)
		}
		legacy := "true"
		if !allowLegacy {
			legacy = "false"
		}
		body := fmt.Sprintf(`
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    state_dir: %q
    onebot:
      mode: reverse
      listen: "127.0.0.1:8080"
state:
  backend: file
secrets:
  encryption:
    enabled: true
    active_key_id: %s
    allow_legacy_plaintext: %s
    keys:
%s`, stateDir, active, legacy, keyBlock.String())
		cfg, err := ParseConfig([]byte(body))
		if err != nil {
			t.Fatalf("ParseConfig: %v\n%s", err, body)
		}
		return cfg
	}
	k1 := strings.Repeat("55", 32)
	k2 := strings.Repeat("66", 32)
	k1Key := struct{ id, material string }{"k1", k1}
	k2Key := struct{ id, material string }{"k2", k2}
	cfg1 := bodyWithKey("k1", []struct{ id, material string }{k1Key}, true)
	ac := cfg1.Accounts[0]
	store, closeStore, err := BuildState(ctx, cfg1, ac)
	if err != nil {
		t.Fatalf("BuildState: %v", err)
	}
	const sentinel = "STATE-AT-REST-SENTINEL-429"
	if err := store.Put(ctx, "ns", "secret", []byte(sentinel)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := store.Put(ctx, "ns", "legacy", []byte("legacy")); err != nil {
		t.Fatalf("Put legacy: %v", err)
	}
	_ = closeStore()
	if err := filepath.WalkDir(stateDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if bytes.Contains(raw, []byte(sentinel)) {
			t.Fatalf("state file %s contains plaintext sentinel", path)
		}
		return nil
	}); err != nil {
		t.Fatalf("walk state dir: %v", err)
	}
	// 持久化重开后可读。
	reopened, closeReopened, err := BuildState(ctx, cfg1, ac)
	if err != nil {
		t.Fatalf("reopen BuildState: %v", err)
	}
	got, err := reopened.Get(ctx, "ns", "secret")
	if err != nil || string(got) != sentinel {
		t.Fatalf("reopen Get = (%q, %v)", got, err)
	}
	_ = closeReopened()

	// 密钥轮换：旧数据可读，迁移后移除旧 key 仍可读。
	cfg2 := bodyWithKey("k2", []struct{ id, material string }{k1Key, k2Key}, true)
	st2, close2, err := BuildState(ctx, cfg2, cfg2.Accounts[0])
	if err != nil {
		t.Fatalf("BuildState rotated: %v", err)
	}
	if got, err := st2.Get(ctx, "ns", "secret"); err != nil || string(got) != sentinel {
		t.Fatalf("rotated Get = (%q, %v)", got, err)
	}
	encStore, ok := st2.(*encrypted.Store)
	if !ok {
		t.Fatalf("encrypted BuildState type = %T", st2)
	}
	migrated, err := encStore.MigrateNamespace(ctx, "ns")
	if err != nil || migrated.Migrated != 2 {
		t.Fatalf("MigrateNamespace = (%+v, %v)", migrated, err)
	}
	_ = close2()
	cfg3 := bodyWithKey("k2", []struct{ id, material string }{k2Key}, false)
	st3, close3, err := BuildState(ctx, cfg3, cfg3.Accounts[0])
	if err != nil {
		t.Fatalf("BuildState only k2: %v", err)
	}
	if got, err := st3.Get(ctx, "ns", "secret"); err != nil || string(got) != sentinel {
		t.Fatalf("post-rotation Get = (%q, %v)", got, err)
	}
	_ = close3()

	// 历史明文兼容：先写明文，再启用加密读取/覆盖。
	legacyDir := filepath.Join(t.TempDir(), "legacy-state")
	plainBody := fmt.Sprintf(`
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    state_dir: %q
    onebot: {mode: reverse, listen: "127.0.0.1:8080"}
state: {backend: file}
`, legacyDir)
	plainCfg, err := ParseConfig([]byte(plainBody))
	if err != nil {
		t.Fatalf("plain ParseConfig: %v", err)
	}
	plainStore, closePlain, err := BuildState(ctx, plainCfg, plainCfg.Accounts[0])
	if err != nil {
		t.Fatalf("plain BuildState: %v", err)
	}
	if err := plainStore.Put(ctx, "ns", "legacy", []byte("legacy-plain")); err != nil {
		t.Fatalf("plain Put: %v", err)
	}
	_ = closePlain()
	makeEncCfg := func(allow bool) *Config {
		body := fmt.Sprintf(`
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    state_dir: %q
    onebot: {mode: reverse, listen: "127.0.0.1:8080"}
state: {backend: file}
secrets:
  encryption:
    enabled: true
    active_key_id: k1
    allow_legacy_plaintext: %t
    keys:
      - id: k1
        key: hex:%s
`, legacyDir, allow, k1)
		cfg, err := ParseConfig([]byte(body))
		if err != nil {
			t.Fatalf("enc cfg ParseConfig: %v", err)
		}
		return cfg
	}
	compatCfg := makeEncCfg(true)
	compatStore, closeCompat, err := BuildState(ctx, compatCfg, compatCfg.Accounts[0])
	if err != nil {
		t.Fatalf("compat BuildState: %v", err)
	}
	if got, err := compatStore.Get(ctx, "ns", "legacy"); err != nil || string(got) != "legacy-plain" {
		t.Fatalf("legacy compat Get = (%q, %v)", got, err)
	}
	if err := compatStore.Put(ctx, "ns", "fresh", []byte("fresh-value")); err != nil {
		t.Fatalf("compat Put: %v", err)
	}
	_ = closeCompat()
	strictCfg := makeEncCfg(false)
	strictStore, closeStrict, err := BuildState(ctx, strictCfg, strictCfg.Accounts[0])
	if err != nil {
		t.Fatalf("strict BuildState: %v", err)
	}
	defer func() { _ = closeStrict() }()
	if _, err := strictStore.Get(ctx, "ns", "legacy"); !errors.Is(err, envelope.ErrPlaintext) {
		t.Fatalf("strict legacy Get = %v, want ErrPlaintext", err)
	}
	if got, err := strictStore.Get(ctx, "ns", "fresh"); err != nil || string(got) != "fresh-value" {
		t.Fatalf("strict fresh Get = (%q, %v)", got, err)
	}
}

func TestStateBackupEncryptionRotationLegacyAndScope(t *testing.T) {
	ctx := context.Background()
	stateDir := filepath.Join(t.TempDir(), "state")
	cfgBody := func(active, keyHex, statePath, allowLegacy string) string {
		return fmt.Sprintf(`
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    state_dir: %q
    onebot: {mode: reverse, listen: "127.0.0.1:8080"}
state: {backend: file}
secrets:
  encryption:
    enabled: true
    active_key_id: %s
    allow_legacy_plaintext: %s
    keys:
      - id: %s
        key: hex:%s
`, statePath, active, allowLegacy, active, keyHex)
	}
	k1 := strings.Repeat("77", 32)
	k2 := strings.Repeat("88", 32)
	cfg, err := ParseConfig([]byte(cfgBody("k1", k1, stateDir, "true")))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	ac := cfg.Accounts[0]
	st, closeSt, err := BuildState(ctx, cfg, ac)
	if err != nil {
		t.Fatalf("BuildState: %v", err)
	}
	const sentinel = "BACKUP-STATE-SENTINEL-429"
	if err := st.Put(ctx, "ns", "secret", []byte(sentinel)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	_ = closeSt()
	data, err := CreateStateBackup(ctx, cfg, ac, []string{"ns"})
	if err != nil {
		t.Fatalf("CreateStateBackup: %v", err)
	}
	if bytes.Contains(data, []byte(sentinel)) {
		t.Fatal("encrypted backup contains plaintext state sentinel")
	}
	// 使用相同账号作用域恢复到新目录。
	dstAc := ac
	dstDir := filepath.Join(t.TempDir(), "state-dst")
	dstAc.StateDir = dstDir
	n, err := RestoreStateBackup(ctx, cfg, dstAc, data)
	if err != nil || n != 1 {
		t.Fatalf("RestoreStateBackup = (%d, %v)", n, err)
	}
	restored, closeRestored, err := BuildState(ctx, cfg, dstAc)
	if err != nil {
		t.Fatalf("BuildState restored: %v", err)
	}
	if got, err := restored.Get(ctx, "ns", "secret"); err != nil || string(got) != sentinel {
		t.Fatalf("restored Get = (%q, %v)", got, err)
	}
	_ = closeRestored()

	// 跨账号 scope 恢复被拒绝。
	otherAc := dstAc
	otherAc.Account = "99999"
	if _, err := RestoreStateBackup(ctx, cfg, otherAc, data); !errors.Is(err, envelope.ErrScopeMismatch) {
		t.Fatalf("wrong scope restore = %v, want ErrScopeMismatch", err)
	}
	// 同 key id 错误密钥材料恢复返回 ErrWrongKey。
	wrongKeyCfg, err := ParseConfig([]byte(cfgBody("k1", k2, filepath.Join(t.TempDir(), "wrong"), "true")))
	if err != nil {
		t.Fatalf("wrong key cfg: %v", err)
	}
	wrongAc := wrongKeyCfg.Accounts[0]
	if _, err := RestoreStateBackup(ctx, wrongKeyCfg, wrongAc, data); !errors.Is(err, envelope.ErrWrongKey) {
		t.Fatalf("wrong key restore = %v, want ErrWrongKey", err)
	}
	// 损坏备份返回 ErrCorrupt。
	corrupt := append([]byte(nil), data...)
	corrupt[len(corrupt)-2] ^= 0x01
	if _, err := RestoreStateBackup(ctx, cfg, dstAc, corrupt); !errors.Is(err, envelope.ErrCorrupt) {
		t.Fatalf("corrupt restore = %v, want ErrCorrupt", err)
	}
	// 旧 key 加密备份在新 keyring（旧+新）下仍可恢复；随后新 keyring 写入使用新 key。
	rotatedCfg, err := ParseConfig([]byte(fmt.Sprintf(`
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    state_dir: %q
    onebot: {mode: reverse, listen: "127.0.0.1:8080"}
state: {backend: file}
secrets:
  encryption:
    enabled: true
    active_key_id: k2
    keys:
      - id: k1
        key: hex:%s
      - id: k2
        key: hex:%s
`, dstDir, k1, k2)))
	if err != nil {
		t.Fatalf("rotated cfg: %v", err)
	}
	rotAc := rotatedCfg.Accounts[0]
	rotAc.StateDir = filepath.Join(t.TempDir(), "rot-dst")
	if _, err := RestoreStateBackup(ctx, rotatedCfg, rotAc, data); err != nil {
		t.Fatalf("restore old backup under rotated keyring: %v", err)
	}
	data2, err := CreateStateBackup(ctx, rotatedCfg, rotAc, []string{"ns"})
	if err != nil {
		t.Fatalf("CreateStateBackup rotated: %v", err)
	}
	if bytes.Equal(data, data2) {
		t.Fatal("expected rotated backup format/ciphertext to differ")
	}

	// 未加密历史备份在 allow_legacy_plaintext=true 时可由启用加密的配置恢复。
	legacyDir := filepath.Join(t.TempDir(), "legacy-src")
	plainCfg, err := ParseConfig([]byte(fmt.Sprintf(`
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    state_dir: %q
    onebot: {mode: reverse, listen: "127.0.0.1:8080"}
state: {backend: file}
`, legacyDir)))
	if err != nil {
		t.Fatalf("plain cfg: %v", err)
	}
	pstore, closeP, err := BuildState(ctx, plainCfg, plainCfg.Accounts[0])
	if err != nil {
		t.Fatalf("plain BuildState: %v", err)
	}
	if err := pstore.Put(ctx, "ns", "legacy", []byte("legacy-value")); err != nil {
		t.Fatalf("plain Put: %v", err)
	}
	_ = closeP()
	legacyBackup, err := CreateStateBackup(ctx, plainCfg, plainCfg.Accounts[0], []string{"ns"})
	if err != nil {
		t.Fatalf("legacy CreateStateBackup: %v", err)
	}
	if !bytes.Contains(legacyBackup, []byte(`"schema":0`)) {
		t.Fatalf("expected schema 0 legacy backup: %s", legacyBackup)
	}
	dst2 := dstAc
	dst2.StateDir = filepath.Join(t.TempDir(), "legacy-dst")
	if _, err := RestoreStateBackup(ctx, cfg, dst2, legacyBackup); err != nil {
		t.Fatalf("restore legacy backup with allow legacy: %v", err)
	}
	strictCfg, err := ParseConfig([]byte(cfgBody("k1", k1, filepath.Join(t.TempDir(), "strict"), "false")))
	if err != nil {
		t.Fatalf("strict cfg: %v", err)
	}
	strictAc := strictCfg.Accounts[0]
	strictAc.StateDir = filepath.Join(t.TempDir(), "strict-dst")
	if _, err := RestoreStateBackup(ctx, strictCfg, strictAc, legacyBackup); !errors.Is(err, envelope.ErrPlaintext) {
		t.Fatalf("strict restore legacy backup = %v, want ErrPlaintext", err)
	}
}

func TestSecretDeclarationOfflineBackupNotEncryptedWhenDisabled(t *testing.T) {
	// 未启用 encryption 时 backup 输出 legacy schema=0 且不改变其它配置行为。
	cfg, err := ParseConfig([]byte(secretBaseConfig("")))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if cfg.CheckSecretsConfigured() == nil {
		t.Fatal("plain config should report secrets not configured")
	}
	if cfg.EncryptionEnabled() || cfg.EncryptsState() || cfg.EncryptsAudit() || cfg.EncryptsBackups() {
		t.Fatal("plain config unexpectedly enables encryption")
	}
	if _, err := cfg.EncryptionKeyring(); err != nil {
		t.Fatalf("plain EncryptionKeyring: %v", err)
	}
	if err := secret.ResolveErrorPath("x", errors.New("boom")); err == nil {
		t.Fatal("ResolveErrorPath nil error")
	}
}
