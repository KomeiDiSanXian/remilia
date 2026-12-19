package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/customcommands"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/replay"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func writeEncryptedReplayConfig(t *testing.T, env testEnv, stateDir, key string) string {
	t.Helper()
	quote := func(v string) string { return strconv.Quote(filepath.ToSlash(v)) }
	body := fmt.Sprintf(`
version: 1
node: {id: test}
state: {backend: file}
secrets:
  encryption:
    enabled: true
    active_key_id: k1
    keys:
      - id: k1
        key: %q
    encrypt_state: true
    allow_legacy_plaintext: false
ha:
  mode: process
  lease: {backend: memory}
  spool: {backend: wal, history_retention: 24h}
  outbox: {backend: file}
accounts:
  - tenant: default
    platform: terminal
    account: local
    terminal: {chat_id: terminal}
    spool_dir: %s
    outbox_dir: %s
    state_dir: %s
`, key, quote(env.spoolDir), quote(filepath.Join(env.dir, "outbox")), quote(stateDir))
	path := filepath.Join(t.TempDir(), "encrypted-config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile encrypted config: %v", err)
	}
	return path
}

func copyStateDir(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, raw, 0o600)
	})
	if err != nil {
		t.Fatalf("copy state dir %s -> %s: %v", src, dst, err)
	}
}

func seedCustomCommandState(t *testing.T, store state.Store, accountKey string) {
	t.Helper()
	rule := customcommands.Rule{ID: "cc-enc", Name: "hi", Response: "hello from encrypted state"}
	raw, err := jsonx.Marshal(rule)
	if err != nil {
		t.Fatalf("marshal rule: %v", err)
	}
	scoped := state.Scoped(store, accountKey)
	if err := scoped.Put(context.Background(), "customcommands", "rule:cc-enc", raw); err != nil {
		t.Fatalf("seed customcommand state: %v", err)
	}
}

func assertReportsEquivalent(t *testing.T, want, got *replay.Report) {
	t.Helper()
	if got.Summary.Events != want.Summary.Events ||
		got.Summary.Matched != want.Summary.Matched ||
		got.Summary.Handled != want.Summary.Handled ||
		got.Summary.Errors != want.Summary.Errors ||
		got.Summary.Effects != want.Summary.Effects {
		t.Fatalf("encrypted replay summary = %+v, want plaintext-equivalent %+v", got.Summary, want.Summary)
	}
	if len(got.Events) != len(want.Events) {
		t.Fatalf("encrypted replay events = %d, want %d", len(got.Events), len(want.Events))
	}
	for i := range want.Events {
		we, ge := want.Events[i], got.Events[i]
		if ge.Receipt != we.Receipt || !slices.Equal(ge.Handlers, we.Handlers) || len(ge.Effects) != len(we.Effects) {
			t.Fatalf("event[%d] encrypted = %+v, want plaintext-equivalent %+v", i, ge, we)
		}
		for j := range we.Effects {
			wf, gf := we.Effects[j], ge.Effects[j]
			if gf.Action != wf.Action || gf.ChatID != wf.ChatID || gf.MessageDigest != wf.MessageDigest || gf.DedupKey != wf.DedupKey {
				t.Fatalf("event[%d] effect[%d] encrypted = %+v, want plaintext-equivalent %+v", i, j, gf, wf)
			}
		}
	}
}

// TestReplayEncryptedStateMatchesProduction 是 #535 回归：使用生产配置加密写入
// 的 state 目录副本运行 `remilia-replay -state-dir` 必须像生产一样按账号作用域
// 解密（插件拿到明文规则并产生与未加密回放相同的效果），不得把 REMILIA-SEAL
// 密文交给插件 Get；错误 key 必须明确失败且不写报告。
func TestReplayEncryptedStateMatchesProduction(t *testing.T) {
	env := newTestEnv(t)
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	env.record(t, transport.Delivery{
		Receipt:    "r-enc-hi",
		Raw:        transport.RawEvent{Payload: []byte(`{"text":"/hi"}`)},
		ReceivedAt: at,
	})

	// 明文基线回放：直接使用 filestore。
	plainDir := filepath.Join(t.TempDir(), "plain-state")
	plainStore, err := filestore.Open(filestore.Config{Dir: plainDir})
	if err != nil {
		t.Fatalf("filestore.Open plain: %v", err)
	}
	seedCustomCommandState(t, plainStore, "default/terminal/local")
	plainOut := filepath.Join(env.dir, "plain-report.json")
	var stdout, stderr bytes.Buffer
	if code := run([]string{
		"-config", env.configPath,
		"-account", "default/terminal/local",
		"-state-dir", plainDir,
		"-out", plainOut,
	}, &stdout, &stderr); code != exitOK {
		t.Fatalf("plaintext replay code = %d (stderr: %s)", code, stderr.String())
	}
	plainReport := readReport(t, plainOut)
	if plainReport.Summary.Events != 1 || plainReport.Summary.Matched != 1 || plainReport.Summary.Effects != 1 {
		t.Fatalf("plaintext report summary = %+v", plainReport.Summary)
	}

	// 用生产 BuildState 加密写入状态目录。
	const key1 = "hex:" + "1111111111111111111111111111111111111111111111111111111111111111"
	prodStateDir := filepath.Join(t.TempDir(), "prod-state")
	encCfgPath := writeEncryptedReplayConfig(t, env, prodStateDir, key1)
	cfg, err := app.LoadConfig(encCfgPath)
	if err != nil {
		t.Fatalf("LoadConfig encrypted: %v", err)
	}
	ac, ok := findAccount(cfg, identity.AccountRef{Tenant: "default", Platform: "terminal", Account: "local"})
	if !ok {
		t.Fatal("encrypted config missing account")
	}
	prodStore, closeProd, err := app.BuildState(context.Background(), cfg, ac)
	if err != nil {
		t.Fatalf("BuildState encrypted: %v", err)
	}
	seedCustomCommandState(t, prodStore, ac.AccountRef().Key())
	if err := closeProd(); err != nil {
		t.Fatalf("close prod store: %v", err)
	}
	entries, err := os.ReadDir(prodStateDir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("read encrypted state dir: err=%v entries=%d", err, len(entries))
	}
	// filestore JSON 将 []byte 以 base64 存储；"REMILIA-SEAL-V1" 长 15 字节（3 的倍数），
	// 其 base64 是完整密文 base64 的固定前缀。
	sealedPrefix := base64.StdEncoding.EncodeToString([]byte("REMILIA-SEAL-V1"))
	foundSealed := false
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(prodStateDir, entry.Name()))
		if err != nil {
			t.Fatalf("read state file %s: %v", entry.Name(), err)
		}
		if strings.Contains(string(data), "hello from encrypted state") {
			t.Fatalf("encrypted state file %s leaked plaintext", entry.Name())
		}
		if strings.Contains(string(data), "REMILIA-SEAL-V1") || strings.Contains(string(data), sealedPrefix) {
			foundSealed = true
		}
	}
	if !foundSealed {
		t.Fatal("production state dir does not contain encrypted seal")
	}

	// 复制状态目录后回放：必须解密得到与明文基线等价的效果，且不修改副本。
	copyDir := filepath.Join(t.TempDir(), "state-copy")
	copyStateDir(t, prodStateDir, copyDir)
	before := snapshotDirFiles399(t, copyDir)
	encOut := filepath.Join(env.dir, "encrypted-report.json")
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{
		"-config", encCfgPath,
		"-account", "default/terminal/local",
		"-state-dir", copyDir,
		"-out", encOut,
	}, &stdout, &stderr); code != exitOK {
		t.Fatalf("encrypted replay code = %d (stderr: %s)", code, stderr.String())
	}
	encReport := readReport(t, encOut)
	assertReportsEquivalent(t, plainReport, encReport)
	after := snapshotDirFiles399(t, copyDir)
	for path, content := range before {
		if after[path] != content {
			t.Fatalf("encrypted replay modified state-dir file %s", path)
		}
	}

	// 错误 key：解密失败必须明确报错，不得静默把密文交给插件后继续输出报告。
	const key2 = "hex:" + "2222222222222222222222222222222222222222222222222222222222222222"
	wrongCfgPath := writeEncryptedReplayConfig(t, env, prodStateDir, key2)
	wrongOut := filepath.Join(env.dir, "wrong-key-report.json")
	stdout.Reset()
	stderr.Reset()
	code := run([]string{
		"-config", wrongCfgPath,
		"-account", "default/terminal/local",
		"-state-dir", copyDir,
		"-out", wrongOut,
	}, &stdout, &stderr)
	if code != exitError {
		t.Fatalf("wrong-key replay code = %d, want %d (stderr: %s)", code, exitError, stderr.String())
	}
	if !strings.Contains(strings.ToLower(stderr.String()), "wrong key") {
		t.Fatalf("wrong-key replay stderr = %q, want clear wrong-key error", stderr.String())
	}
	if _, err := os.Stat(wrongOut); !os.IsNotExist(err) {
		t.Fatalf("wrong-key replay wrote report: %v", err)
	}

	// 缺少密钥材料（未设置环境变量展开为空）：配置加载/回放必须明确失败。
	t.Setenv("REMILIA_REPLAY_MISSING_KEY_535", "")
	missingCfgPath := writeEncryptedReplayConfig(t, env, prodStateDir, "${REMILIA_REPLAY_MISSING_KEY_535}")
	missingOut := filepath.Join(env.dir, "missing-key-report.json")
	stdout.Reset()
	stderr.Reset()
	code = run([]string{
		"-config", missingCfgPath,
		"-account", "default/terminal/local",
		"-state-dir", copyDir,
		"-out", missingOut,
	}, &stdout, &stderr)
	if code != exitError {
		t.Fatalf("missing-key replay code = %d, want %d (stderr: %s)", code, exitError, stderr.String())
	}
	lowerErr := strings.ToLower(stderr.String())
	if !strings.Contains(lowerErr, "key") && !strings.Contains(lowerErr, "encryption") {
		t.Fatalf("missing-key replay stderr = %q, want clear key/encryption error", stderr.String())
	}
	if _, err := os.Stat(missingOut); !os.IsNotExist(err) {
		t.Fatalf("missing-key replay wrote report: %v", err)
	}
}
