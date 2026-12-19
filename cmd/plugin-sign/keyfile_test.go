package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func dirEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir %s: %v", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func assertNoTempDebris(t *testing.T, dir string) {
	t.Helper()
	for _, name := range dirEntries(t, dir) {
		if strings.Contains(name, ".tmp-") || strings.HasPrefix(name, ".") {
			t.Fatalf("leftover temp file in %s: %q", dir, name)
		}
	}
}

// TestKeygenRefusesExistingKeyWithoutForce581 复现 #581：已存在私钥必须拒绝覆盖，
// 原文件字节与权限不变，CLI 返回非零且不打印成功消息。
func TestKeygenRefusesExistingKeyWithoutForce581(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "key.json")
	if err := runKeygen([]string{"-out", path, "-id", "original"}); err != nil {
		t.Fatalf("initial keygen: %v", err)
	}
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read original key: %v", err)
	}

	var stdout, stderr bytes.Buffer
	code := runCLI([]string{"keygen", "-out", path, "-id", "replacement"}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("overwrite exit = %d, want 1", code)
	}
	if stdout.Len() != 0 {
		t.Fatalf("failed keygen printed success: %q", stdout.String())
	}
	for _, want := range []string{"already exists", "refusing to overwrite", "-force"} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("stderr missing %q: %s", want, stderr.String())
		}
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read preserved key: %v", err)
	}
	if !bytes.Equal(original, after) {
		t.Fatalf("existing key modified without -force")
	}
	key, err := loadKeyFile(path)
	if err != nil {
		t.Fatalf("preserved key invalid: %v", err)
	}
	if key.KeyID != "original" {
		t.Fatalf("preserved key id = %q, want original", key.KeyID)
	}
	assertNoTempDebris(t, dir)
	if entries := dirEntries(t, dir); len(entries) != 1 || entries[0] != "key.json" {
		t.Fatalf("unexpected directory entries: %v", entries)
	}
}

// TestKeygenForceOverwritesExistingKeyAndRoundtrips581 覆盖 -force 原子覆盖后输出格式
// 可用（sign/verify 流程）且不残留临时文件；不传 -force 仍拒绝。
func TestKeygenForceOverwritesExistingKeyAndRoundtrips581(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "key.json")
	if err := runKeygen([]string{"-out", path, "-id", "old-key"}); err != nil {
		t.Fatalf("initial keygen: %v", err)
	}
	oldData, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read old key: %v", err)
	}
	oldKey, err := loadKeyFile(path)
	if err != nil {
		t.Fatalf("load old key: %v", err)
	}

	var stdout, stderr bytes.Buffer
	if code := runCLI([]string{"keygen", "-out", path, "-id", "new-key"}, &stdout, &stderr); code != 1 {
		t.Fatalf("without -force exit = %d, want 1", code)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, oldData) {
		t.Fatalf("without -force changed key (err=%v)", err)
	}

	stdout.Reset()
	stderr.Reset()
	code := runCLI([]string{"keygen", "-out", path, "-id", "new-key", "-force"}, &stdout, &stderr)
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("forced keygen exit=%d stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "wrote ") || !strings.Contains(stdout.String(), "key_id=new-key") {
		t.Fatalf("forced keygen stdout = %q", stdout.String())
	}
	newData, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read new key: %v", err)
	}
	if bytes.Equal(oldData, newData) {
		t.Fatal("forced keygen did not replace key material")
	}
	newKey, err := loadKeyFile(path)
	if err != nil {
		t.Fatalf("load new key: %v", err)
	}
	if newKey.KeyID != "new-key" || newKey.PrivateKey == oldKey.PrivateKey {
		t.Fatalf("new key = %+v", newKey)
	}
	assertNoTempDebris(t, dir)

	// 生成的新密钥可直接用于签名/验签流程。
	manifestPath := filepath.Join(dir, "manifest.json")
	writeJSON(t, manifestPath, testManifest())
	artifactPath := filepath.Join(dir, "plugin.wasm")
	mustWriteFile(t, artifactPath, []byte("wasm-force"))
	lockPath := filepath.Join(dir, "plugin.lock")
	if err := signPlugin(signOptions{
		KeyPath: path, ManifestPath: manifestPath, ArtifactPath: artifactPath, LockfilePath: lockPath,
	}); err != nil {
		t.Fatalf("sign with forced key: %v", err)
	}
	if err := verifyPlugin(verifyOptions{
		LockfilePath: lockPath, ManifestPath: manifestPath, ArtifactPath: artifactPath,
		KeyPaths: stringList{path},
	}); err != nil {
		t.Fatalf("verify with forced key: %v", err)
	}
}

// TestKeygenAtomicWriteFailureInjection581 验证临时文件写入/rename 失败时清理临时文件、
// 保留原密钥不变，且不输出成功消息；同时覆盖无硬链接文件系统的安全回退。
func TestKeygenAtomicWriteFailureInjection581(t *testing.T) {
	t.Run("forced rename failure preserves existing key and removes temp", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "key.json")
		original := []byte("original-key-material")
		mustWriteFile(t, path, original)
		ops := defaultKeyFileWriteOps()
		ops.rename = func(oldpath, newpath string) error {
			return errors.New("injected rename failure")
		}
		err := writeKeyFileAtomicWithOps(path, []byte("new-key-material"), true, ops)
		if err == nil || !strings.Contains(err.Error(), "injected rename failure") {
			t.Fatalf("write error = %v, want injected rename failure", err)
		}
		got, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatalf("read original: %v", readErr)
		}
		if !bytes.Equal(got, original) {
			t.Fatalf("failed forced write modified original: %q", got)
		}
		if entries := dirEntries(t, dir); len(entries) != 1 || entries[0] != "key.json" {
			t.Fatalf("temp files left after failed forced write: %v", entries)
		}
	})

	t.Run("temp write failure cleans temp and reports no success", func(t *testing.T) {
		dir := t.TempDir()
		closedPath := filepath.Join(dir, "closed-temp")
		f, err := os.Create(closedPath)
		if err != nil {
			t.Fatalf("create closed temp: %v", err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("close temp: %v", err)
		}
		ops := defaultKeyFileWriteOps()
		ops.createTemp = func(string, string) (*os.File, error) {
			return f, nil
		}
		path := filepath.Join(dir, "new-key.json")
		err = writeKeyFileAtomicWithOps(path, []byte("payload"), false, ops)
		if err == nil {
			t.Fatal("closed temp file write should fail")
		}
		if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
			t.Fatalf("failed write created target: %v", statErr)
		}
		if entries := dirEntries(t, dir); len(entries) != 0 {
			t.Fatalf("temp file not cleaned after write failure: %v", entries)
		}
	})

	t.Run("no-force failure before publish leaves target absent", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "key.json")
		ops := defaultKeyFileWriteOps()
		// 模拟硬链接不支持的平台错误：回退路径同样使用注入的 rename 失败。
		ops.link = func(oldpath, newpath string) error {
			return errors.New("link not supported")
		}
		ops.rename = func(oldpath, newpath string) error {
			return errors.New("injected rename failure")
		}
		err := writeKeyFileAtomicWithOps(path, []byte("payload"), false, ops)
		if err == nil || !strings.Contains(err.Error(), "injected rename failure") {
			t.Fatalf("write error = %v, want injected rename failure", err)
		}
		if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
			t.Fatalf("failed fallback left target behind: %v", statErr)
		}
		if entries := dirEntries(t, dir); len(entries) != 0 {
			t.Fatalf("fallback failure left temp/placeholder: %v", entries)
		}
	})

	t.Run("hardlink unavailable falls back atomically", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "key.json")
		ops := defaultKeyFileWriteOps()
		ops.link = func(oldpath, newpath string) error {
			return errors.New("link not supported")
		}
		if err := writeKeyFileAtomicWithOps(path, []byte("fallback-key"), false, ops); err != nil {
			t.Fatalf("fallback write: %v", err)
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != "fallback-key" {
			t.Fatalf("fallback content = %q err=%v", got, err)
		}
		if entries := dirEntries(t, dir); len(entries) != 1 || entries[0] != "key.json" {
			t.Fatalf("fallback left temp debris: %v", entries)
		}
	})
}

// TestKeygenConcurrentSameTargetSingleWinner581 验证并发无 force keygen 同一路径时
// 至多一个成功，产物是完整可解析密钥且无临时文件残留。
func TestKeygenConcurrentSameTargetSingleWinner581(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "key.json")
	const workers = 8
	start := make(chan struct{})
	type outcome struct {
		err error
		out string
	}
	results := make(chan outcome, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			var stdout, stderr bytes.Buffer
			err := runKeygenIO([]string{"-out", path, "-id", "worker-" + strings.Repeat("x", i+1)}, &stdout, &stderr)
			results <- outcome{err: err, out: stdout.String()}
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)

	var successes, existsFailures int
	for res := range results {
		if res.err == nil {
			successes++
			if !strings.Contains(res.out, "wrote ") {
				t.Fatalf("successful keygen stdout = %q", res.out)
			}
			continue
		}
		if !strings.Contains(res.err.Error(), "already exists") || !strings.Contains(res.err.Error(), "-force") {
			t.Fatalf("unexpected concurrent keygen error: %v", res.err)
		}
		existsFailures++
	}
	if successes != 1 || existsFailures != workers-1 {
		t.Fatalf("concurrent outcomes: successes=%d existsFailures=%d, want 1/%d", successes, existsFailures, workers-1)
	}
	key, err := loadKeyFile(path)
	if err != nil {
		t.Fatalf("winning key invalid: %v", err)
	}
	if !strings.HasPrefix(key.KeyID, "worker-") {
		t.Fatalf("winning key id = %q", key.KeyID)
	}
	assertNoTempDebris(t, dir)
	if entries := dirEntries(t, dir); len(entries) != 1 || entries[0] != "key.json" {
		t.Fatalf("concurrent keygen left files: %v", entries)
	}
}
