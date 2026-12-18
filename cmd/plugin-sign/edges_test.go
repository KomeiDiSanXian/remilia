package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

func TestPluginSignCLIErrorEdges(t *testing.T) {
	dir := t.TempDir()
	keyPath, manifestPath, artifactPath, lockPath := setupSignedExternal(t, dir, "edges", "deploy")

	t.Run("malformed lockfile verify exits 1", func(t *testing.T) {
		badLock := filepath.Join(t.TempDir(), "bad.lock")
		mustWriteFile(t, badLock, []byte("{not-a-lockfile"))
		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"verify", "-lockfile", badLock, "-name", "weather", "-key", keyPath}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("exit = %d, want 1", code)
		}
		if stdout.Len() != 0 {
			t.Fatalf("stdout = %q, want empty", stdout.String())
		}
		if got := stderr.String(); !strings.HasPrefix(got, "plugin-sign: ") || !strings.Contains(got, "decode lockfile") {
			t.Fatalf("stderr = %q, want decode lockfile", got)
		}
	})

	t.Run("missing artifact file verify exits 1", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runCLI([]string{
			"verify", "-lockfile", lockPath, "-manifest", manifestPath,
			"-artifact", filepath.Join(dir, "missing.wasm"), "-key", keyPath,
		}, &stdout, &stderr)
		if code != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "read artifact") {
			t.Fatalf("exit=%d stdout=%q stderr=%q, want read artifact error", code, stdout.String(), stderr.String())
		}
	})

	t.Run("missing key file verify exits 1", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runCLI([]string{
			"verify", "-lockfile", lockPath, "-manifest", manifestPath,
			"-artifact", artifactPath, "-key", filepath.Join(dir, "missing-key.json"),
		}, &stdout, &stderr)
		if code != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "read key") {
			t.Fatalf("exit=%d stdout=%q stderr=%q, want read key error", code, stdout.String(), stderr.String())
		}
	})

	t.Run("keygen write failure exits 1", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		missingDir := filepath.Join(dir, "no-such-dir", "key.json")
		code := runCLI([]string{"keygen", "-out", missingDir}, &stdout, &stderr)
		if code != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "write") {
			t.Fatalf("exit=%d stdout=%q stderr=%q, want write error", code, stdout.String(), stderr.String())
		}
		if _, err := os.Stat(missingDir); !os.IsNotExist(err) {
			t.Fatalf("failed keygen created file: %v", err)
		}
	})

	t.Run("signed builtin verifies by name without manifest", func(t *testing.T) {
		builtinDir := t.TempDir()
		builtinKey := writeTestKey(t, builtinDir, "key.json", "builtin-key")
		manifest := testManifest()
		manifest.Name = "ping"
		manifest.Source = plugin.SourceBuiltin
		manifest.Isolation = plugin.IsolationInProc
		manifestPath := filepath.Join(builtinDir, "manifest.json")
		writeJSON(t, manifestPath, manifest)
		lockPath := filepath.Join(builtinDir, "plugin.lock")
		if err := signPlugin(signOptions{KeyPath: builtinKey, ManifestPath: manifestPath, LockfilePath: lockPath}); err != nil {
			t.Fatalf("sign builtin: %v", err)
		}
		lock, err := trust.LoadLockfile(lockPath)
		if err != nil {
			t.Fatalf("LoadLockfile: %v", err)
		}
		if entry, ok := lock.Entry("ping"); !ok || !entry.Signed() || entry.ArtifactSHA256 != "" {
			t.Fatalf("builtin entry = %+v, ok=%v", entry, ok)
		}
		if err := verifyPlugin(verifyOptions{
			LockfilePath: lockPath,
			Name:         "ping",
			KeyPaths:     stringList{builtinKey},
		}); err != nil {
			t.Fatalf("verify builtin by name: %v", err)
		}
	})
}
