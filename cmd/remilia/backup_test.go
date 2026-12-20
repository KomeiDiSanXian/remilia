package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/backup"
	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/lease/filelease"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

func TestRemiliaBackupCreateVerifyRestoreComponentsRoundTrip(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	acctA := "default/onebot/10001"
	acctB := "tenant2/onebot/20002"
	srcCfgPath := writeCLIBackupConfig(t, root+"/src", cliTestConfigOptions{
		Accounts: []cliTestAccount{
			{Tenant: "tenant2", Platform: "onebot", Account: "20002"},
			{Tenant: "default", Platform: "onebot", Account: "10001"},
		},
		StateBackend: "file",
	})
	seedCLIAccountEntries(t, srcCfgPath, acctA, []cliSeedEntry{
		{Namespace: "fsm", Key: "machine/chat/user", Value: []byte(`{"schema_version":1,"machine":"signup","step":2}`), TTL: time.Hour},
		{Namespace: "permission", Key: "user:1", Value: []byte(`["owner"]`)},
		{Namespace: "acl", Key: "user:2", Value: []byte(`{"deny":true}`)},
		{Namespace: "jobs", Key: "job:1", Value: []byte(`{"schema_version":1,"state":"pending"}`)},
		{Namespace: "welcome", Key: "global:message", Value: []byte("欢迎")},
		{Namespace: "wasm/default/onebot/10001/echo/data", Key: "k", Value: []byte("wasm-state")},
		{Namespace: "misc", Key: "empty", Value: nil},
		{Namespace: "misc", Key: "unicode-键", Value: []byte("值")},
		{Namespace: "cache/idx", Key: "k", Value: []byte("rebuildable-cache")},
	})
	seedCLIAccountEntries(t, srcCfgPath, acctB, []cliSeedEntry{
		{Namespace: "permission", Key: "user:9", Value: []byte(`["admin"]`)},
		{Namespace: "misc", Key: "tenant2", Value: []byte("b-value")},
	})
	archive := filepath.Join(root, "archives", "backup.rbk")
	code, out, errOut := execBackupCLI(t, ctx, "backup", "create", "--config", srcCfgPath, "--out", archive, "--offline")
	assertCode(t, code, 0, out, errOut)
	assertContainsFold(t, out, "created archive=")
	assertContainsFold(t, out, "excluded component=rebuildable")
	assertContainsFold(t, out, "--include-cache")

	manifest, err := backup.InspectFile(archive)
	if err != nil {
		t.Fatalf("InspectFile: %v", err)
	}
	if manifest.SchemaVersion != backup.SchemaVersion || manifest.Format != backup.Format || manifest.Source.Backend != "file" || manifest.Source.StateFormat != "state/v1" {
		t.Fatalf("manifest metadata = %+v", manifest)
	}
	if len(manifest.Accounts) != 2 || manifest.Accounts[0] != acctA || manifest.Accounts[1] != acctB {
		t.Fatalf("manifest accounts = %v, want sorted both accounts", manifest.Accounts)
	}
	componentNames := make(map[string]bool)
	for _, comp := range manifest.Components {
		componentNames[comp.Account+"/"+comp.Name+"/"+comp.Kind] = true
	}
	for _, want := range []string{
		acctA + "/fsm/state", acctA + "/permission/state", acctA + "/acl/state",
		acctA + "/scheduler/state", acctA + "/plugin-state/state", acctA + "/state/state",
		acctB + "/permission/state", acctB + "/state/state",
	} {
		if !componentNames[want] {
			t.Fatalf("missing component %s in manifest: %v", want, componentNames)
		}
	}
	for name := range componentNames {
		if strings.Contains(name, "rebuildable") || strings.Contains(name, "/media/") {
			t.Fatalf("default-excluded component present without flag: %s", name)
		}
	}

	// verify（文本与 JSON）成功。
	code, out, errOut = execBackupCLI(t, ctx, "backup", "verify", "--archive", archive, "--config", srcCfgPath)
	assertCode(t, code, 0, out, errOut)
	assertContainsFold(t, out, "verified archive=")
	code, out, errOut = execBackupCLI(t, ctx, "backup", "verify", "--archive", archive, "--config", srcCfgPath, "--json")
	assertCode(t, code, 0, out, errOut)
	var report backup.VerifyReport
	if err := jsonx.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("decode verify JSON: %v\n%s", err, out)
	}
	if report.Manifest.SchemaVersion != backup.SchemaVersion || len(report.Components) != len(manifest.Components) {
		t.Fatalf("verify JSON report = %+v", report)
	}

	// 恢复到全新目标（空）配置并验证组件数据、TTL、空值、Unicode 与账号隔离。
	dstRoot := filepath.Join(root, "restore")
	dstCfgPath := writeCLIBackupConfig(t, dstRoot, cliTestConfigOptions{
		Accounts: []cliTestAccount{
			{Tenant: "default", Platform: "onebot", Account: "10001"},
			{Tenant: "tenant2", Platform: "onebot", Account: "20002"},
		},
		StateBackend: "file",
	})
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", dstCfgPath, "--archive", archive, "--offline")
	assertCode(t, code, 0, out, errOut)
	assertContainsFold(t, out, "restored archive=")
	assertContainsFold(t, out, "post-restore doctor:")
	assertContainsFold(t, out, "doctor=pass")

	checks := []struct {
		account, namespace, key, want string
		empty                         bool
	}{
		{acctA, "fsm", "machine/chat/user", `{"schema_version":1,"machine":"signup","step":2}`, false},
		{acctA, "permission", "user:1", `["owner"]`, false},
		{acctA, "acl", "user:2", `{"deny":true}`, false},
		{acctA, "jobs", "job:1", `{"schema_version":1,"state":"pending"}`, false},
		{acctA, "welcome", "global:message", "欢迎", false},
		{acctA, "wasm/default/onebot/10001/echo/data", "k", "wasm-state", false},
		{acctA, "misc", "empty", "", true},
		{acctA, "misc", "unicode-键", "值", false},
		{acctB, "permission", "user:9", `["admin"]`, false},
		{acctB, "misc", "tenant2", "b-value", false},
	}
	for _, tc := range checks {
		got, err := getCLIAccountValue(t, dstCfgPath, tc.account, tc.namespace, tc.key)
		if err != nil {
			t.Fatalf("restored Get %s/%s/%s: %v", tc.account, tc.namespace, tc.key, err)
		}
		if tc.empty {
			if got == nil || len(got) != 0 {
				t.Fatalf("restored empty %s/%s = %#v, want non-nil empty", tc.namespace, tc.key, got)
			}
		} else if string(got) != tc.want {
			t.Fatalf("restored %s/%s/%s = %q, want %q", tc.account, tc.namespace, tc.key, got, tc.want)
		}
	}
	if _, err := getCLIAccountValue(t, dstCfgPath, acctA, "cache/idx", "k"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("default-excluded cache restored: %v", err)
	}
	// TTL 保留（fsm 会话 key 仍有 ExpiresAt）。
	rawEntries := snapshotCLIAccountRaw(t, dstCfgPath, acctA)
	foundTTL := false
	for _, entry := range rawEntries {
		if strings.HasSuffix(entry.Namespace, "/fsm") && entry.Key == "machine/chat/user" {
			if entry.ExpiresAt == nil || !entry.ExpiresAt.After(time.Now()) {
				t.Fatalf("restored fsm TTL missing: %+v", entry)
			}
			foundTTL = true
		}
	}
	if !foundTTL {
		t.Fatal("restored fsm record not found in snapshot")
	}

	// --account 仅恢复所选账号。
	filterRoot := filepath.Join(root, "restore-filter")
	filterCfgPath := writeCLIBackupConfig(t, filterRoot, cliTestConfigOptions{
		Accounts: []cliTestAccount{
			{Tenant: "default", Platform: "onebot", Account: "10001"},
			{Tenant: "tenant2", Platform: "onebot", Account: "20002"},
		},
		StateBackend: "file",
	})
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", filterCfgPath, "--archive", archive, "--account", acctA, "--offline")
	assertCode(t, code, 0, out, errOut)
	if _, err := getCLIAccountValue(t, filterCfgPath, acctA, "misc", "unicode-键"); err != nil {
		t.Fatalf("filtered restore missing selected account data: %v", err)
	}
	if _, err := getCLIAccountValue(t, filterCfgPath, acctB, "permission", "user:9"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("filtered restore unexpectedly restored other account: %v", err)
	}
	// 目标配置缺少归档账号时必须拒绝。
	badRoot := filepath.Join(root, "restore-missing-account")
	badCfgPath := writeCLIBackupConfig(t, badRoot, cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "other", Platform: "onebot", Account: "999"}},
		StateBackend: "file",
	})
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", badCfgPath, "--archive", archive, "--offline")
	if code == 0 {
		t.Fatalf("restore into config missing archive accounts succeeded: %s", out)
	}
	assertContainsFold(t, errOut, "not configured")
}

func TestRemiliaBackupMediaAndCacheExcludedByDefaultIncludedWithFlags(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	mediaDir := filepath.Join(root, "media-src")
	if err := os.MkdirAll(filepath.Join(mediaDir, "ab", "cd"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mediaDir, "index.json"), []byte(`{"v":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mediaDir, "ab", "cd", "hash"), []byte("media-payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	srcCfgPath := writeCLIBackupConfig(t, filepath.Join(root, "src"), cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
		MediaDir:     mediaDir,
	})
	seedCLIAccountEntries(t, srcCfgPath, "default/onebot/10001", []cliSeedEntry{
		{Namespace: "misc", Key: "k", Value: []byte("state")},
		{Namespace: "cache/idx", Key: "k", Value: []byte("cache-state")},
	})
	defaultArchive := filepath.Join(root, "default.rbk")
	code, out, errOut := execBackupCLI(t, ctx, "backup", "create", "--config", srcCfgPath, "--out", defaultArchive, "--offline")
	assertCode(t, code, 0, out, errOut)
	manifest, err := backup.InspectFile(defaultArchive)
	if err != nil {
		t.Fatalf("InspectFile default: %v", err)
	}
	for _, comp := range manifest.Components {
		if comp.Kind == backup.KindMedia || comp.Kind == backup.KindRebuildable {
			t.Fatalf("default archive contains excluded component: %+v", comp)
		}
	}
	excludedFlags := map[string]bool{}
	for _, item := range manifest.Excluded {
		excludedFlags[item.Name+":"+item.Flag] = true
	}
	if !excludedFlags["media:--include-media"] || !excludedFlags["rebuildable:--include-cache"] {
		t.Fatalf("manifest excluded entries = %+v", manifest.Excluded)
	}

	// 显式包含 flag 后：media/rebuildable 是独立 manifest 条目并带 default_excluded/included_by。
	fullArchive := filepath.Join(root, "full.rbk")
	code, out, errOut = execBackupCLI(t, ctx, "backup", "create", "--config", srcCfgPath, "--out", fullArchive, "--offline", "--include-media", "--include-cache")
	assertCode(t, code, 0, out, errOut)
	manifest, err = backup.InspectFile(fullArchive)
	if err != nil {
		t.Fatalf("InspectFile full: %v", err)
	}
	var mediaComp, cacheComp *backup.Component
	for i := range manifest.Components {
		comp := &manifest.Components[i]
		switch comp.Kind {
		case backup.KindMedia:
			mediaComp = comp
		case backup.KindRebuildable:
			cacheComp = comp
		}
	}
	if mediaComp == nil || mediaComp.Name != "media" || mediaComp.DefaultExcluded != true || mediaComp.IncludedBy != "--include-media" || mediaComp.Account != "" {
		t.Fatalf("media component = %+v", mediaComp)
	}
	if cacheComp == nil || cacheComp.Name != "rebuildable" || cacheComp.Account != "default/onebot/10001" {
		t.Fatalf("rebuildable component = %+v", cacheComp)
	}
	code, out, errOut = execBackupCLI(t, ctx, "backup", "verify", "--archive", fullArchive, "--config", srcCfgPath)
	assertCode(t, code, 0, out, errOut)

	// 恢复到空目标：媒体文件与 cache 状态都恢复。
	targetRoot := filepath.Join(root, "target")
	targetMedia := filepath.Join(targetRoot, "media-dst")
	dstCfgPath := writeCLIBackupConfig(t, targetRoot, cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
		MediaDir:     targetMedia,
	})
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", dstCfgPath, "--archive", fullArchive, "--offline")
	assertCode(t, code, 0, out, errOut)
	assertContainsFold(t, out, "media=true")
	if data, err := os.ReadFile(filepath.Join(targetMedia, "ab", "cd", "hash")); err != nil || string(data) != "media-payload" {
		t.Fatalf("restored media file = (%q, %v)", data, err)
	}
	if got, err := getCLIAccountValue(t, dstCfgPath, "default/onebot/10001", "cache/idx", "k"); err != nil || string(got) != "cache-state" {
		t.Fatalf("restored cache state = (%q, %v)", got, err)
	}

	// 非空媒体目标默认拒绝，--overwrite 替换并审计。
	if err := os.WriteFile(filepath.Join(targetMedia, "old-file"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	auditPath := filepath.Join(root, "media-audit.jsonl")
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", dstCfgPath, "--archive", fullArchive, "--offline", "--overwrite", "--audit-path", auditPath)
	assertCode(t, code, 0, out, errOut)
	if _, err := os.Stat(filepath.Join(targetMedia, "old-file")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old media file not replaced by overwrite: %v", err)
	}
	if _, err := os.Stat(auditPath); err != nil {
		t.Fatalf("media overwrite audit missing: %v", err)
	}
	// 第二次显式 overwrite 幂等成功。
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", dstCfgPath, "--archive", fullArchive, "--offline", "--overwrite", "--audit-path", auditPath)
	assertCode(t, code, 0, out, errOut)
}

func TestRemiliaBackupVerifyCorruptionTruncationAndEncryptionPolicy(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	key1 := "hex:" + strings.Repeat("11", 32)
	key2 := "hex:" + strings.Repeat("22", 32)
	srcCfgPath := writeCLIBackupConfig(t, filepath.Join(root, "src"), cliTestConfigOptions{
		Accounts:        []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend:    "file",
		EncryptionKeyID: "k1",
		EncryptionKey:   key1,
	})
	const sentinel = "ENCRYPTED-STATE-SENTINEL-428"
	seedCLIAccountEntries(t, srcCfgPath, "default/onebot/10001", []cliSeedEntry{
		{Namespace: "misc", Key: "secret", Value: []byte(sentinel)},
		{Namespace: "fsm", Key: "s", Value: []byte(`{"schema_version":1,"value":"value"}`), TTL: time.Hour},
	})
	archive := filepath.Join(root, "encrypted.rbk")
	code, out, errOut := execBackupCLI(t, ctx, "backup", "create", "--config", srcCfgPath, "--out", archive, "--offline")
	assertCode(t, code, 0, out, errOut)
	rawArchive, err := os.ReadFile(archive)
	if err != nil {
		t.Fatalf("ReadFile archive: %v", err)
	}
	if bytes.Contains(rawArchive, []byte(sentinel)) {
		t.Fatal("encrypted archive contains plaintext state sentinel")
	}
	if bytes.Contains(rawArchive, []byte(base64.StdEncoding.EncodeToString([]byte(sentinel)))) {
		t.Fatal("encrypted archive contains base64-encoded plaintext state sentinel")
	}
	rawKeyBytes, _ := hex.DecodeString(strings.Repeat("11", 32))
	if bytes.Contains(rawArchive, rawKeyBytes) || bytes.Contains(rawArchive, []byte(key1)) || strings.Contains(out, key1) || strings.Contains(errOut, key1) {
		t.Fatal("archive/output leaked encryption key material")
	}
	manifest, err := backup.InspectFile(archive)
	if err != nil {
		t.Fatalf("InspectFile: %v", err)
	}
	if !manifest.Encryption.Enabled || manifest.Encryption.Algorithm != backup.EncryptionAlgorithm ||
		len(manifest.Encryption.KeyIDs) != 1 || manifest.Encryption.KeyIDs[0] != "k1" {
		t.Fatalf("manifest encryption metadata = %+v", manifest.Encryption)
	}
	if bytes.Contains(rawArchive, []byte(`"algorithm"`)) == false {
		t.Fatal("manifest missing encryption algorithm metadata")
	}
	// 正确 key + config verify 成功；错误 key / 无加密 config 失败且 stderr 不含密钥/明文。
	code, out, errOut = execBackupCLI(t, ctx, "backup", "verify", "--archive", archive, "--config", srcCfgPath)
	assertCode(t, code, 0, out, errOut)
	wrongCfgPath := writeCLIBackupConfig(t, filepath.Join(root, "wrong"), cliTestConfigOptions{
		Accounts:        []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend:    "file",
		EncryptionKeyID: "k1",
		EncryptionKey:   key2,
	})
	code, out, errOut = execBackupCLI(t, ctx, "backup", "verify", "--archive", archive, "--config", wrongCfgPath)
	if code == 0 {
		t.Fatalf("verify with wrong key succeeded: %s", out)
	}
	assertContainsFold(t, errOut, "wrong key")
	if strings.Contains(errOut, key1) || strings.Contains(errOut, key2) || strings.Contains(errOut, sentinel) || strings.Contains(out, sentinel) {
		t.Fatalf("wrong-key output leaked secret material: out=%s err=%s", out, errOut)
	}
	noEncCfgPath := writeCLIBackupConfig(t, filepath.Join(root, "noenc"), cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
	})
	code, out, errOut = execBackupCLI(t, ctx, "backup", "verify", "--archive", archive, "--config", noEncCfgPath)
	if code == 0 {
		t.Fatalf("verify encrypted archive without encryption succeeded: %s", out)
	}
	assertContainsFold(t, errOut, "encrypted")
	// 恢复：错误 key 拒绝且目标不写入；正确 key 成功且明文恢复。
	wrongTargetCfg := writeCLIBackupConfig(t, filepath.Join(root, "wrong-target"), cliTestConfigOptions{
		Accounts:        []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend:    "file",
		EncryptionKeyID: "k1",
		EncryptionKey:   key2,
	})
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", wrongTargetCfg, "--archive", archive, "--offline")
	if code == 0 {
		t.Fatalf("restore with wrong key succeeded: %s", out)
	}
	assertContainsFold(t, errOut, "wrong key")
	if _, statErr := os.Stat(filepath.Join(root, "wrong-target", "account-0-state")); !os.IsNotExist(statErr) {
		t.Fatalf("wrong-key restore created target state: %v", statErr)
	}
	goodTargetCfg := writeCLIBackupConfig(t, filepath.Join(root, "good-target"), cliTestConfigOptions{
		Accounts:        []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend:    "file",
		EncryptionKeyID: "k1",
		EncryptionKey:   key1,
	})
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", goodTargetCfg, "--archive", archive, "--offline")
	assertCode(t, code, 0, out, errOut)
	if got, err := getCLIAccountValue(t, goodTargetCfg, "default/onebot/10001", "misc", "secret"); err != nil || string(got) != sentinel {
		t.Fatalf("restored secret = (%q, %v)", got, err)
	}

	// 明文归档在 strict 加密策略（allow_legacy_plaintext: false）下 verify/restore 拒绝。
	plainCfgPath := writeCLIBackupConfig(t, filepath.Join(root, "plain-src"), cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
	})
	seedCLIAccountEntries(t, plainCfgPath, "default/onebot/10001", []cliSeedEntry{{Namespace: "misc", Key: "k", Value: []byte("plain")}})
	plainArchive := filepath.Join(root, "plain.rbk")
	code, out, errOut = execBackupCLI(t, ctx, "backup", "create", "--config", plainCfgPath, "--out", plainArchive, "--offline")
	assertCode(t, code, 0, out, errOut)
	allowFalse := false
	strictCfgPath := writeCLIBackupConfig(t, filepath.Join(root, "strict"), cliTestConfigOptions{
		Accounts:        []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend:    "file",
		EncryptionKeyID: "k1",
		EncryptionKey:   key1,
		AllowLegacy:     &allowFalse,
	})
	code, out, errOut = execBackupCLI(t, ctx, "backup", "verify", "--archive", plainArchive, "--config", strictCfgPath)
	if code == 0 {
		t.Fatalf("strict verify accepted plaintext archive: %s", out)
	}
	assertContainsFold(t, errOut, "plaintext")
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", strictCfgPath, "--archive", plainArchive, "--offline")
	if code == 0 {
		t.Fatalf("strict restore accepted plaintext archive: %s", out)
	}
	assertContainsFold(t, errOut, "plaintext")

	// 篡改 payload / manifest 与截断归档：非零退出并检测校验和/截断。
	tampered := bytes.Replace(rawArchive, []byte(`"k1"`), []byte(`"k2"`), 1)
	if bytes.Equal(tampered, rawArchive) {
		// 可能 "k1" 仅出现在密文头 base64 中；改为翻转归档中间字节验证校验和/损坏检测。
		tampered = append([]byte(nil), rawArchive...)
		tampered[len(tampered)/2] ^= 0x01
	}
	tamperedPath := filepath.Join(root, "tampered.rbk")
	if err := os.WriteFile(tamperedPath, tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = execBackupCLI(t, ctx, "backup", "verify", "--archive", tamperedPath, "--config", srcCfgPath)
	if code == 0 {
		t.Fatalf("verify tampered archive succeeded: %s", out)
	}
	if !strings.Contains(strings.ToLower(errOut), "corrupt") && !strings.Contains(strings.ToLower(errOut), "checksum") && !strings.Contains(strings.ToLower(errOut), "truncated") {
		t.Fatalf("tampered verify error not actionable: %s", errOut)
	}
	truncatedPath := filepath.Join(root, "truncated.rbk")
	if err := os.WriteFile(truncatedPath, rawArchive[:len(rawArchive)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = execBackupCLI(t, ctx, "backup", "verify", "--archive", truncatedPath, "--config", srcCfgPath)
	if code == 0 {
		t.Fatalf("verify truncated archive succeeded: %s", out)
	}
	assertContainsFold(t, errOut, "truncated")
}

func TestRemiliaBackupRestoreDryRunNonEmptyOverwriteAuditAndDoctor(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	acct := "default/onebot/10001"
	srcCfgPath := writeCLIBackupConfig(t, filepath.Join(root, "src"), cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
	})
	seedCLIAccountEntries(t, srcCfgPath, acct, []cliSeedEntry{
		{Namespace: "misc", Key: "new", Value: []byte("new-value")},
		{Namespace: "fsm", Key: "session", Value: []byte(`{"schema_version":1,"value":"session"}`), TTL: time.Hour},
	})
	archive := filepath.Join(root, "backup.rbk")
	code, out, errOut := execBackupCLI(t, ctx, "backup", "create", "--config", srcCfgPath, "--out", archive, "--offline")
	assertCode(t, code, 0, out, errOut)

	// dry-run 到空目标：不创建目标目录、不写审计文件。
	emptyRoot := filepath.Join(root, "empty-target")
	emptyCfgPath := writeCLIBackupConfig(t, emptyRoot, cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
	})
	auditPath := filepath.Join(root, "audit.jsonl")
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", emptyCfgPath, "--archive", archive, "--offline",
		"--dry-run", "--overwrite", "--audit-path", auditPath)
	assertCode(t, code, 0, out, errOut)
	assertContainsFold(t, out, "dry-run")
	assertFileAbsent(t, filepath.Join(emptyRoot, "account-0-state"))
	assertFileAbsent(t, auditPath)
	// 实际恢复到空目标成功。
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", emptyCfgPath, "--archive", archive, "--offline")
	assertCode(t, code, 0, out, errOut)
	assertContainsFold(t, out, "doctor=pass")

	// 非空目标：dry-run / 实际 restore 默认都拒绝，旧值保持不变。
	occupiedRoot := filepath.Join(root, "occupied-target")
	occupiedCfgPath := writeCLIBackupConfig(t, occupiedRoot, cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
	})
	seedCLIAccountEntries(t, occupiedCfgPath, acct, []cliSeedEntry{
		{Namespace: "misc", Key: "old", Value: []byte("old-value")},
		{Namespace: "misc", Key: "new", Value: []byte("stale-value")},
	})
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", occupiedCfgPath, "--archive", archive, "--offline", "--dry-run")
	if code == 0 {
		t.Fatalf("dry-run into non-empty target succeeded: %s", out)
	}
	assertContainsFold(t, errOut, "not empty")
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", occupiedCfgPath, "--archive", archive, "--offline")
	if code == 0 {
		t.Fatalf("restore into non-empty target without overwrite succeeded: %s", out)
	}
	assertContainsFold(t, errOut, "overwrite")
	if got, err := getCLIAccountValue(t, occupiedCfgPath, acct, "misc", "old"); err != nil || string(got) != "old-value" {
		t.Fatalf("refused restore modified target: (%q, %v)", got, err)
	}

	// 显式 --overwrite：替换旧值、移除旧多余 key、写审计事件并运行 doctor。
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", occupiedCfgPath, "--archive", archive, "--offline",
		"--overwrite", "--audit-path", auditPath)
	assertCode(t, code, 0, out, errOut)
	assertContainsFold(t, out, "overwrite=true")
	assertContainsFold(t, out, "post-restore doctor:")
	assertContainsFold(t, out, "doctor=pass")
	if got, err := getCLIAccountValue(t, occupiedCfgPath, acct, "misc", "new"); err != nil || string(got) != "new-value" {
		t.Fatalf("overwrite restored value = (%q, %v)", got, err)
	}
	if _, err := getCLIAccountValue(t, occupiedCfgPath, acct, "misc", "old"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("overwrite retained old key: %v", err)
	}
	auditRaw, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatalf("read audit: %v", err)
	}
	if !bytes.Contains(auditRaw, []byte(`"backup.restore.overwrite"`)) {
		t.Fatalf("overwrite audit missing action: %s", auditRaw)
	}
	var auditEvent control.AuditEvent
	lines := strings.Split(strings.TrimSpace(string(auditRaw)), "\n")
	if len(lines) == 0 {
		t.Fatal("audit file empty")
	}
	if err := jsonx.Unmarshal([]byte(lines[len(lines)-1]), &auditEvent); err != nil {
		t.Fatalf("decode audit event: %v\n%s", err, lines[len(lines)-1])
	}
	if auditEvent.Action != "backup.restore.overwrite" || auditEvent.Result != control.AuditResultSuccess || auditEvent.Account.Key() != acct {
		t.Fatalf("audit event = %+v", auditEvent)
	}

	// 归档账号未配置：拒绝且不创建目标。
	badCfgPath := writeCLIBackupConfig(t, filepath.Join(root, "bad-account"), cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "other", Platform: "onebot", Account: "999"}},
		StateBackend: "file",
	})
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", badCfgPath, "--archive", archive, "--offline")
	if code == 0 {
		t.Fatalf("restore into unconfigured account succeeded: %s", out)
	}
	assertContainsFold(t, errOut, "not configured")
}

func TestRemiliaBackupLeaseGuardsOfflineLeaseProtectedAndStoreErrors(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	acct := "default/onebot/10001"
	leaseDir := filepath.Join(root, "lease")
	srcCfgPath := writeCLIBackupConfig(t, filepath.Join(root, "src"), cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
		LeaseBackend: "file",
		LeaseDir:     leaseDir,
	})
	seedCLIAccountEntries(t, srcCfgPath, acct, []cliSeedEntry{{Namespace: "misc", Key: "k", Value: []byte("v")}})
	archive := filepath.Join(root, "backup.rbk")

	owner, err := filelease.Open(filelease.Config{Dir: leaseDir, Owner: "node-active"})
	if err != nil {
		t.Fatalf("filelease.Open: %v", err)
	}
	t.Cleanup(func() { _ = owner.Close() })
	activeLease, err := owner.Acquire(ctx, "account/"+acct, time.Minute)
	if err != nil {
		t.Fatalf("owner Acquire: %v", err)
	}
	for _, modeArgs := range [][]string{{}, {"--offline"}, {"--lease-protected"}} {
		args := []string{"backup", "create", "--config", srcCfgPath, "--out", archive}
		args = append(args, modeArgs...)
		code, out, errOut := execBackupCLI(t, ctx, args...)
		if code == 0 {
			t.Fatalf("create with active lease (%v) succeeded: %s", modeArgs, out)
		}
		assertContainsFold(t, errOut, "actively owned")
		assertFileAbsent(t, archive)
	}
	// 互斥 flag 报用法错误。
	code, out, errOut := execBackupCLI(t, ctx, "backup", "create", "--config", srcCfgPath, "--out", archive, "--offline", "--lease-protected")
	assertCode(t, code, 2, out, errOut)
	// 释放活跃租约后 lease-protected 成功，并在结束时释放自己持有的租约。
	if err := owner.Release(ctx, activeLease); err != nil {
		t.Fatalf("owner Release: %v", err)
	}
	code, out, errOut = execBackupCLI(t, ctx, "backup", "create", "--config", srcCfgPath, "--out", archive, "--lease-protected")
	assertCode(t, code, 0, out, errOut)
	checker, err := filelease.Open(filelease.Config{Dir: leaseDir, Owner: "lease-checker"})
	if err != nil {
		t.Fatalf("filelease.Open checker: %v", err)
	}
	leaseAfter, err := checker.Acquire(ctx, "account/"+acct, time.Minute)
	if err != nil {
		t.Fatalf("backup create did not release lease: %v", err)
	}
	if err := checker.Release(ctx, leaseAfter); err != nil {
		t.Fatalf("checker Release: %v", err)
	}
	_ = checker.Close()

	// restore 在活跃租约下同样拒绝且目标不被创建/修改。
	dstRoot := filepath.Join(root, "dst")
	dstCfgPath := writeCLIBackupConfig(t, dstRoot, cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
		LeaseBackend: "file",
		LeaseDir:     filepath.Join(root, "lease-dst"),
	})
	dstOwner, err := filelease.Open(filelease.Config{Dir: filepath.Join(root, "lease-dst"), Owner: "node-active-dst"})
	if err != nil {
		t.Fatalf("dst filelease.Open: %v", err)
	}
	t.Cleanup(func() { _ = dstOwner.Close() })
	dstLease, err := dstOwner.Acquire(ctx, "account/"+acct, time.Minute)
	if err != nil {
		t.Fatalf("dst Acquire: %v", err)
	}
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", dstCfgPath, "--archive", archive, "--lease-protected")
	if code == 0 {
		t.Fatalf("restore with active lease succeeded: %s", out)
	}
	assertContainsFold(t, errOut, "actively owned")
	assertFileAbsent(t, filepath.Join(dstRoot, "account-0-state"))
	if err := dstOwner.Release(ctx, dstLease); err != nil {
		t.Fatalf("dst Release: %v", err)
	}

	// 租约存储错误（file lease dir 是普通文件）必须干净失败且不产出归档。
	blockedDir := filepath.Join(root, "lease-blocked")
	if err := os.WriteFile(blockedDir, []byte("not a dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	badLeaseCfgPath := writeCLIBackupConfig(t, filepath.Join(root, "bad-lease"), cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
		LeaseBackend: "file",
		LeaseDir:     blockedDir,
	})
	badArchive := filepath.Join(root, "bad-lease.rbk")
	code, out, errOut = execBackupCLI(t, ctx, "backup", "create", "--config", badLeaseCfgPath, "--out", badArchive, "--offline")
	if code == 0 {
		t.Fatalf("create with broken lease store succeeded: out=%s err=%s", out, errOut)
	}
	assertFileAbsent(t, badArchive)
}

func TestRemiliaBackupCancellationCorruptRestoreAndInterruptedJournalRecovery(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	acct := "default/onebot/10001"
	srcCfgPath := writeCLIBackupConfig(t, filepath.Join(root, "src"), cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
	})
	seedCLIAccountEntries(t, srcCfgPath, acct, []cliSeedEntry{{Namespace: "misc", Key: "k", Value: []byte("value")}})
	archive := filepath.Join(root, "backup.rbk")
	code, out, errOut := execBackupCLI(t, ctx, "backup", "create", "--config", srcCfgPath, "--out", archive, "--offline")
	assertCode(t, code, 0, out, errOut)

	// context 取消：备份不产出归档/临时文件。
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	outDir := filepath.Join(root, "cancel-out")
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		t.Fatal(err)
	}
	code, out, _ = execBackupCLI(t, canceled, "backup", "create", "--config", srcCfgPath, "--out", filepath.Join(outDir, "canceled.rbk"), "--offline")
	if code == 0 {
		t.Fatalf("canceled create succeeded: %s", out)
	}
	assertDirEmpty(t, outDir)

	// 损坏归档 restore（显式 overwrite）失败且旧目标保持不变、不留下部分目录。
	dstRoot := filepath.Join(root, "dst")
	dstCfgPath := writeCLIBackupConfig(t, dstRoot, cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
	})
	seedCLIAccountEntries(t, dstCfgPath, acct, []cliSeedEntry{{Namespace: "misc", Key: "old", Value: []byte("old")}})
	rawArchive, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	corruptPath := filepath.Join(root, "corrupt.rbk")
	corrupt := append([]byte(nil), rawArchive...)
	corrupt[len(corrupt)-3] ^= 0xff
	if err := os.WriteFile(corruptPath, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, _ = execBackupCLI(t, ctx, "backup", "restore", "--config", dstCfgPath, "--archive", corruptPath, "--overwrite", "--offline")
	if code == 0 {
		t.Fatalf("restore corrupt archive succeeded: %s", out)
	}
	if got, err := getCLIAccountValue(t, dstCfgPath, acct, "misc", "old"); err != nil || string(got) != "old" {
		t.Fatalf("corrupt restore changed old target: (%q, %v)", got, err)
	}
	// 取消迁移：不创建目标。
	migRoot := filepath.Join(root, "migrate-cancel")
	migCfgPath := writeCLIBackupConfig(t, migRoot, cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
	})
	code, out, _ = execStateCLI(t, canceled, "state", "migrate", "--config", migCfgPath, "--to-backend", "sqlite", "--to-dir", filepath.Join(root, "migrate-cancel-out"), "--lease-protected")
	if code == 0 {
		t.Fatalf("canceled migrate succeeded: %s", out)
	}
	assertFileAbsent(t, filepath.Join(root, "migrate-cancel-out"))

	// 模拟 restore 激活阶段崩溃遗留的 journal（旧目标已移动到 old，stage 未激活）：
	// 恢复必须先回滚旧目标，默认非空检查必须拒绝并保留旧数据，而不是静默覆盖。
	crashRoot := filepath.Join(root, "crash-target")
	crashCfgPath := writeCLIBackupConfig(t, crashRoot, cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
	})
	targetState := filepath.Join(crashRoot, "account-0-state")
	oldDir := filepath.Join(crashRoot, ".account-0-state.old-crash")
	stageDir := filepath.Join(crashRoot, ".account-0-state.stage-crash")
	oldStore, err := filestore.Open(filestore.Config{Dir: oldDir})
	if err != nil {
		t.Fatalf("open old store: %v", err)
	}
	if err := oldStore.Put(ctx, acct+"/misc", "old", []byte("old-crash-value")); err != nil {
		t.Fatalf("seed old crash store: %v", err)
	}
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		t.Fatal(err)
	}
	journal := map[string]any{
		"phase":      "old_moved",
		"target":     targetState,
		"stage":      stageDir,
		"old":        oldDir,
		"had_target": true,
	}
	journalRaw, _ := jsonx.Marshal(journal)
	if err := os.WriteFile(filepath.Join(crashRoot, ".account-0-state.remilia-replace.json"), journalRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", crashCfgPath, "--archive", archive, "--offline")
	if code == 0 {
		t.Fatalf("restore over recovered non-empty target without overwrite succeeded: %s", out)
	}
	assertContainsFold(t, errOut, "not empty")
	if got, err := getCLIAccountValue(t, crashCfgPath, acct, "misc", "old"); err != nil || string(got) != "old-crash-value" {
		t.Fatalf("journal recovery lost old target: (%q, %v)", got, err)
	}
	if _, err := os.Stat(edgeJoin(crashRoot, ".account-0-state.remilia-replace.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal not cleaned after recovery: %v", err)
	}
	// 显式 overwrite 重跑成功后 journal/stage 清理，目标为新数据。
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", crashCfgPath, "--archive", archive, "--overwrite", "--offline", "--audit-path", filepath.Join(root, "crash-audit.jsonl"))
	assertCode(t, code, 0, out, errOut)
	if got, err := getCLIAccountValue(t, crashCfgPath, acct, "misc", "k"); err != nil || string(got) != "value" {
		t.Fatalf("overwrite after recovery = (%q, %v)", got, err)
	}
}

func edgeJoin(root, name string) string {
	return filepath.Join(root, name)
}
