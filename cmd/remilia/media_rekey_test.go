package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/media"
)

func rekeyTestKey(seed byte) string {
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = seed + byte(i)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func mediaRekeyConfigYAML(root, dir, mediaExtra string) string {
	return `version: 1
node: {id: media-rekey}
state: {backend: memory}
ha:
  mode: process
  profile: standard
  lease: {backend: memory}
  spool: {backend: wal}
  outbox: {backend: file}
media:
  dir: ` + filepath.ToSlash(dir) + `
  max_bytes: 1048576
  max_entries: 100
  ttl: 24h
  upload_ttl: 24h
  gc_interval: 1h
` + mediaExtra + `accounts:
  - tenant: t
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:0"}
    spool_dir: ` + filepath.ToSlash(filepath.Join(root, "spool")) + `
    outbox_dir: ` + filepath.ToSlash(filepath.Join(root, "outbox")) + `
    state_dir: ` + filepath.ToSlash(filepath.Join(root, "state")) + `
`
}

func runMediaRekeyCLI(t *testing.T, ctx context.Context, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runMediaCommandContext(ctx, args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestRemiliaMediaRekeyCLILocalDryRunApplyActiveOnlyAndIdempotent583(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	mediaDir := filepath.Join(root, "media")
	oldKey := rekeyTestKey(11)
	k1 := rekeyTestKey(22)
	k2 := rekeyTestKey(33)

	// 阶段 1：legacy encrypt_key（RMEDIAC1）写入。
	legacyCfgPath := writeConfig(t, mediaRekeyConfigYAML(root, mediaDir, "  encrypt_key: "+oldKey+"\n"))
	legacyCfg, err := app.LoadConfig(legacyCfgPath)
	if err != nil {
		t.Fatalf("LoadConfig legacy: %v", err)
	}
	legacyCache, err := app.BuildMedia(legacyCfg)
	if err != nil {
		t.Fatalf("BuildMedia legacy: %v", err)
	}
	legacyData := []byte("cli legacy encrypted media 583")
	legacyRef, err := legacyCache.Store.Put(ctx, legacyData, media.Meta{MIME: "image/png", Name: "legacy.png"})
	if err != nil {
		t.Fatalf("Put legacy: %v", err)
	}
	if err := legacyCache.Uploads.Remember("satori", "acct", legacyRef.Hash, "legacy-upload-id"); err != nil {
		t.Fatalf("Remember legacy: %v", err)
	}
	if err := legacyCache.Close(); err != nil {
		t.Fatalf("Close legacy: %v", err)
	}

	// 阶段 2：旧 keyring k1 写入（RMEDIAC2/k1），同时保留 legacy encrypt_key。
	k1CfgPath := writeConfig(t, mediaRekeyConfigYAML(root, mediaDir, "  encrypt_key: "+oldKey+`
  encryption:
    active_key_id: k1
    keys:
      - id: k1
        key: `+k1+`
`))
	k1Cfg, err := app.LoadConfig(k1CfgPath)
	if err != nil {
		t.Fatalf("LoadConfig k1: %v", err)
	}
	k1Cache, err := app.BuildMedia(k1Cfg)
	if err != nil {
		t.Fatalf("BuildMedia k1: %v", err)
	}
	keyedData := []byte("cli k1 encrypted media 583")
	keyedRef, err := k1Cache.Store.Put(ctx, keyedData, media.Meta{MIME: "text/plain", Name: "keyed.txt"})
	if err != nil {
		t.Fatalf("Put keyed: %v", err)
	}
	if err := k1Cache.Close(); err != nil {
		t.Fatalf("Close k1: %v", err)
	}

	rawLegacyBefore, err := os.ReadFile(filepath.Join(mediaDir, legacyRef.Hash[:2], legacyRef.Hash[2:4], legacyRef.Hash))
	if err != nil {
		t.Fatalf("read legacy raw before: %v", err)
	}
	rawKeyedBefore, err := os.ReadFile(filepath.Join(mediaDir, keyedRef.Hash[:2], keyedRef.Hash[2:4], keyedRef.Hash))
	if err != nil {
		t.Fatalf("read keyed raw before: %v", err)
	}

	// CLI 配置：保留 legacy+k1，active k2。
	rotatedPath := writeConfig(t, mediaRekeyConfigYAML(root, mediaDir, "  encrypt_key: "+oldKey+`
  encryption:
    active_key_id: k2
    keys:
      - id: k1
        key: `+k1+`
      - id: k2
        key: `+k2+`
`))

	// dry-run：报告将迁移数量且不修改对象。
	code, out, errOut := runMediaRekeyCLI(t, ctx, "rekey", "--config", rotatedPath, "--dry-run", "--json", "--offline")
	if code != 0 {
		t.Fatalf("dry-run exit = %d stderr=%s", code, errOut)
	}
	var dry media.RekeyReport
	if err := jsonx.Unmarshal([]byte(strings.TrimSpace(out)), &dry); err != nil {
		t.Fatalf("decode dry-run JSON: %v\n%s", err, out)
	}
	if !dry.DryRun || dry.Scanned != 2 || dry.Migrated != 2 || dry.LegacyMigrated != 1 || dry.OldKeyObjects != 2 {
		t.Fatalf("dry-run report = %+v", dry)
	}
	if got, _ := os.ReadFile(filepath.Join(mediaDir, legacyRef.Hash[:2], legacyRef.Hash[2:4], legacyRef.Hash)); !bytes.Equal(got, rawLegacyBefore) {
		t.Fatal("dry-run modified legacy object")
	}
	if got, _ := os.ReadFile(filepath.Join(mediaDir, keyedRef.Hash[:2], keyedRef.Hash[2:4], keyedRef.Hash)); !bytes.Equal(got, rawKeyedBefore) {
		t.Fatal("dry-run modified keyed object")
	}

	// apply：human 输出计数；对象全部迁移到 active k2。
	code, out, errOut = runMediaRekeyCLI(t, ctx, "rekey", "--config", rotatedPath, "--offline")
	if code != 0 {
		t.Fatalf("apply exit = %d stderr=%s", code, errOut)
	}
	for _, want := range []string{
		"media rekey complete", "backend=local", "active_key_id=k2",
		"scanned=2", "migrated=2", "legacy_migrated=1", "old_key_objects=0", "failed=0",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("apply output missing %q: %s", want, out)
		}
	}
	for _, ref := range []media.Ref{legacyRef, keyedRef} {
		raw, err := os.ReadFile(filepath.Join(mediaDir, ref.Hash[:2], ref.Hash[2:4], ref.Hash))
		if err != nil {
			t.Fatalf("read raw after: %v", err)
		}
		if !bytes.HasPrefix(raw, []byte("RMEDIAC2")) || !bytes.Contains(raw[:min(64, len(raw))], []byte("k2")) {
			t.Fatalf("object %s not rekeyed to RMEDIAC2/k2", ref.Hash)
		}
	}

	// idempotent rerun：全部 already_active。
	code, out, errOut = runMediaRekeyCLI(t, ctx, "rekey", "--config", rotatedPath, "--json", "--offline")
	if code != 0 {
		t.Fatalf("rerun exit = %d stderr=%s", code, errOut)
	}
	var rerun media.RekeyReport
	if err := jsonx.Unmarshal([]byte(strings.TrimSpace(out)), &rerun); err != nil {
		t.Fatalf("decode rerun JSON: %v\n%s", err, out)
	}
	if rerun.Migrated != 0 || rerun.AlreadyActive != 2 || rerun.OldKeyObjects != 0 {
		t.Fatalf("rerun report = %+v", rerun)
	}

	// 仅 active k2 的新配置读取全部对象，上传映射仍在。
	activeOnlyPath := writeConfig(t, mediaRekeyConfigYAML(root, mediaDir, `  encryption:
    active_key_id: k2
    keys:
      - id: k2
        key: `+k2+`
`))
	activeCfg, err := app.LoadConfig(activeOnlyPath)
	if err != nil {
		t.Fatalf("LoadConfig active-only: %v", err)
	}
	activeCache, err := app.BuildMedia(activeCfg)
	if err != nil {
		t.Fatalf("BuildMedia active-only: %v", err)
	}
	defer activeCache.Close()
	if got, err := activeCache.Store.Get(ctx, legacyRef); err != nil || !bytes.Equal(got, legacyData) {
		t.Fatalf("active-only Get legacy = %q, %v", got, err)
	}
	if got, err := activeCache.Store.Get(ctx, keyedRef); err != nil || !bytes.Equal(got, keyedData) {
		t.Fatalf("active-only Get keyed = %q, %v", got, err)
	}
	if entry, ok := activeCache.Uploads.Lookup("satori", "acct", legacyRef.Hash); !ok || entry.MediaID != "legacy-upload-id" {
		t.Fatalf("upload mapping lost: %+v, %v", entry, ok)
	}
}

func TestRemiliaMediaRekeyCLIErrorsMissingKeyCanceledAndFlags583(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	mediaDir := filepath.Join(root, "media")
	oldKey := rekeyTestKey(44)
	newKey := rekeyTestKey(55)

	legacyPath := writeConfig(t, mediaRekeyConfigYAML(root, mediaDir, "  encrypt_key: "+oldKey+"\n"))
	cfg, err := app.LoadConfig(legacyPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cache, err := app.BuildMedia(cfg)
	if err != nil {
		t.Fatalf("BuildMedia: %v", err)
	}
	data := []byte("must remain readable with old key 583")
	ref, err := cache.Store.Put(ctx, data, media.Meta{})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	_ = cache.Close()
	rawPath := filepath.Join(mediaDir, ref.Hash[:2], ref.Hash[2:4], ref.Hash)
	rawBefore, _ := os.ReadFile(rawPath)

	// 旧 key 已移除（仅新 key active）：CLI 非零退出、错误脱敏且对象字节不变。
	missingKeyPath := writeConfig(t, mediaRekeyConfigYAML(root, mediaDir, `  encryption:
    active_key_id: k2
    keys:
      - id: k2
        key: `+newKey+`
`))
	code, _, errOut := runMediaRekeyCLI(t, ctx, "rekey", "--config", missingKeyPath, "--offline")
	if code != 1 {
		t.Fatalf("missing key exit = %d, want 1", code)
	}
	if !strings.Contains(errOut, "rekey") || !strings.Contains(errOut, "legacy") {
		t.Fatalf("missing key stderr not actionable: %s", errOut)
	}
	for _, secret := range []string{oldKey, newKey} {
		if strings.Contains(errOut, secret) {
			t.Fatalf("missing key error leaked key material: %s", errOut)
		}
	}
	if got, _ := os.ReadFile(rawPath); !bytes.Equal(got, rawBefore) {
		t.Fatal("failed CLI rekey modified legacy object")
	}

	// 取消的 context：退出 1 且不写对象。
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	code, _, _ = runMediaRekeyCLI(t, cancelCtx, "rekey", "--config", legacyPath, "--offline")
	if code != 1 {
		t.Fatalf("canceled CLI exit = %d, want 1", code)
	}
	if got, _ := os.ReadFile(rawPath); !bytes.Equal(got, rawBefore) {
		t.Fatal("canceled CLI rekey modified object")
	}

	// 参数校验。
	if opts, err := parseMediaRekeyArgs([]string{"--dry-run", "--json", "--backend", "local", "--account", "t/onebot/1"}, &bytes.Buffer{}); err != nil ||
		!opts.DryRun || !opts.JSON || opts.Backend != "local" || opts.Account != "t/onebot/1" {
		t.Fatalf("parse flags = %+v, %v", opts, err)
	}
	for _, args := range [][]string{
		{"--backend", "cloud"},
		{"--offline", "--lease-protected"},
		{"extra"},
	} {
		if _, err := parseMediaRekeyArgs(args, &bytes.Buffer{}); err == nil {
			t.Fatalf("parseMediaRekeyArgs(%v) succeeded, want error", args)
		}
	}
	code, out, errOut := runMediaRekeyCLI(t, ctx, "rekey", "--config", missingKeyPath, "--offline", "--account", "missing/account/1")
	if code != 1 || !strings.Contains(errOut, "not found") {
		t.Fatalf("unknown account exit=%d out=%q err=%q", code, out, errOut)
	}
}

// TestRemiliaMediaRekeyRunbookDoctorAndConfigCheck583 验证运行手册流程：
// 旧 key 对象未迁移时 doctor 失败并报告数量；CLI rekey 后 doctor 通过；
// --check 拒绝非法 keyring 配置且不泄漏密钥材料。
func TestRemiliaMediaRekeyRunbookDoctorAndConfigCheck583(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	mediaDir := filepath.Join(root, "media")
	oldKey := rekeyTestKey(61)
	newKey := rekeyTestKey(62)

	// 旧 legacy 对象。
	legacyPath := writeConfig(t, mediaRekeyConfigYAML(root, mediaDir, "  encrypt_key: "+oldKey+"\n"))
	legacyCfg, err := app.LoadConfig(legacyPath)
	if err != nil {
		t.Fatalf("LoadConfig legacy: %v", err)
	}
	legacyCache, err := app.BuildMedia(legacyCfg)
	if err != nil {
		t.Fatalf("BuildMedia legacy: %v", err)
	}
	data := []byte("runbook legacy media 583")
	ref, err := legacyCache.Store.Put(ctx, data, media.Meta{MIME: "image/png", Name: "a.png"})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	_ = legacyCache.Close()
	indexBefore, err := os.ReadFile(filepath.Join(mediaDir, "index.json"))
	if err != nil {
		t.Fatalf("read index before doctor: %v", err)
	}

	// 轮换配置（保留旧 key + 新 active key）。
	rotatedPath := writeConfig(t, mediaRekeyConfigYAML(root, mediaDir, "  encrypt_key: "+oldKey+`
  encryption:
    active_key_id: k2
    keys:
      - id: k2
        key: `+newKey+`
`))
	var stdout, stderr bytes.Buffer
	code := runDoctorCommand([]string{"--config", rotatedPath, "--json"}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("doctor before rekey exit = %d out=%s err=%s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "old-key") || !strings.Contains(stdout.String(), "remilia media rekey") {
		t.Fatalf("doctor before rekey missing actionable old-key message: %s", stdout.String())
	}
	for _, secret := range []string{oldKey, newKey} {
		if strings.Contains(stdout.String(), secret) || strings.Contains(stderr.String(), secret) {
			t.Fatalf("doctor output leaked key material")
		}
	}
	if indexAfter, err := os.ReadFile(filepath.Join(mediaDir, "index.json")); err != nil || !bytes.Equal(indexBefore, indexAfter) {
		t.Fatalf("doctor modified media index: %v", err)
	}

	// 按运行手册 dry-run 后 apply。
	code, out, errOut := runMediaRekeyCLI(t, ctx, "rekey", "--config", rotatedPath, "--dry-run", "--offline")
	if code != 0 || !strings.Contains(out, "dry-run") || !strings.Contains(out, "migrated=1") {
		t.Fatalf("dry-run exit=%d out=%s err=%s", code, out, errOut)
	}
	code, out, errOut = runMediaRekeyCLI(t, ctx, "rekey", "--config", rotatedPath, "--offline")
	if code != 0 || !strings.Contains(out, "legacy_migrated=1") {
		t.Fatalf("apply exit=%d out=%s err=%s", code, out, errOut)
	}
	stdout.Reset()
	stderr.Reset()
	if code := runDoctorCommand([]string{"--config", rotatedPath, "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("doctor after rekey exit = %d out=%s err=%s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), `"old_key_objects":0`) {
		t.Fatalf("doctor after rekey did not report zero old-key objects: %s", stdout.String())
	}

	// 仅 active key 读取迁移后的对象。
	activeOnlyPath := writeConfig(t, mediaRekeyConfigYAML(root, mediaDir, `  encryption:
    active_key_id: k2
    keys:
      - id: k2
        key: `+newKey+`
`))
	var checkOut, checkErr bytes.Buffer
	if err := runWith(ctx, []string{"--check", "--config", activeOnlyPath}, &checkOut, &checkErr); err != nil {
		t.Fatalf("--check valid media keyring: %v (%s)", err, checkErr.String())
	}
	activeCfg, err := app.LoadConfig(activeOnlyPath)
	if err != nil {
		t.Fatalf("LoadConfig active-only: %v", err)
	}
	activeCache, err := app.BuildMedia(activeCfg)
	if err != nil {
		t.Fatalf("BuildMedia active-only: %v", err)
	}
	if got, err := activeCache.Store.Get(ctx, ref); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("active-only Get = %q, %v", got, err)
	}
	_ = activeCache.Close()

	// --check 拒绝非法配置（重复 key id / 缺失 key material）且不泄漏密钥。
	badPath := writeConfig(t, mediaRekeyConfigYAML(root, mediaDir, `  encryption:
    active_key_id: k2
    keys:
      - id: k2
        key: `+newKey+`
      - id: k2
        key: `+oldKey+`
`))
	checkOut.Reset()
	checkErr.Reset()
	err = runWith(ctx, []string{"--check", "--config", badPath}, &checkOut, &checkErr)
	if err == nil || !strings.Contains(err.Error(), "duplicate key id") {
		t.Fatalf("--check duplicate key id err = %v", err)
	}
	for _, secret := range []string{oldKey, newKey} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("--check error leaked key material: %v", err)
		}
	}
}
