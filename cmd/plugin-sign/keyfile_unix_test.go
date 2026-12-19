//go:build unix

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func assertPerm0600(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat %s: %v", path, err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("%s mode = %o, want 600", path, perm)
	}
}

// TestKeygenUnixPermissionsAndSymlink581 覆盖 Unix 权限：新建/强制覆盖后均为 0600，
// 无 force 不修改原权限；符号链接默认拒绝，-force 原子替换链接本身而不改目标。
func TestKeygenUnixPermissionsAndSymlink581(t *testing.T) {
	t.Run("fresh file is 0600", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "key.json")
		if err := runKeygen([]string{"-out", path}); err != nil {
			t.Fatalf("keygen: %v", err)
		}
		assertPerm0600(t, path)
		assertNoTempDebris(t, dir)
	})

	t.Run("force tightens permissive existing mode to 0600", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "key.json")
		old := []byte(`{"schema":1,"key_id":"old"}`)
		if err := os.WriteFile(path, old, 0o644); err != nil {
			t.Fatalf("write old key: %v", err)
		}
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatalf("chmod old key: %v", err)
		}
		if err := runKeygen([]string{"-out", path, "-id", "new"}); err == nil {
			t.Fatal("existing key overwritten without -force")
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("Stat preserved key: %v", err)
		}
		if info.Mode().Perm() != 0o644 {
			t.Fatalf("refused key mode changed to %o, want preserved 644", info.Mode().Perm())
		}
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, old) {
			t.Fatalf("refused overwrite changed key: %q err=%v", got, err)
		}
		if err := runKeygen([]string{"-out", path, "-id", "new", "-force"}); err != nil {
			t.Fatalf("forced keygen: %v", err)
		}
		assertPerm0600(t, path)
		if _, err := loadKeyFile(path); err != nil {
			t.Fatalf("forced key invalid: %v", err)
		}
		assertNoTempDebris(t, dir)
	})

	t.Run("symlink refused by default and replaced safely with force", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target.txt")
		if err := os.WriteFile(target, []byte("trusted-target"), 0o644); err != nil {
			t.Fatalf("write target: %v", err)
		}
		link := filepath.Join(dir, "key.json")
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("Symlink: %v", err)
		}
		if err := runKeygen([]string{"-out", link, "-id", "sym"}); err == nil {
			t.Fatal("symlink overwritten without -force")
		}
		info, err := os.Lstat(link)
		if err != nil {
			t.Fatalf("Lstat link: %v", err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("refused keygen replaced symlink: mode=%v", info.Mode())
		}
		if got, err := os.ReadFile(target); err != nil || string(got) != "trusted-target" {
			t.Fatalf("target modified after refusal: %q err=%v", got, err)
		}
		if err := runKeygen([]string{"-out", link, "-id", "sym", "-force"}); err != nil {
			t.Fatalf("forced symlink keygen: %v", err)
		}
		info, err = os.Lstat(link)
		if err != nil {
			t.Fatalf("Lstat replaced link: %v", err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			t.Fatalf("forced keygen did not replace symlink with regular file: %v", info.Mode())
		}
		assertPerm0600(t, link)
		if key, err := loadKeyFile(link); err != nil || key.KeyID != "sym" {
			t.Fatalf("forced symlink key invalid: key=%+v err=%v", key, err)
		}
		if got, err := os.ReadFile(target); err != nil || string(got) != "trusted-target" {
			t.Fatalf("forced keygen wrote through symlink and modified target: %q err=%v", got, err)
		}
	})
}
