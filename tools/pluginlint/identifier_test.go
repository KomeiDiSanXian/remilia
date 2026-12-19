package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestScanManifestsRejectsInvalidPluginNames609(t *testing.T) {
	invalid := []string{"../evil", "foo/bar", `foo\bar`, "foo:bar", "foo..bar", ".hidden", "-bad", "_bad", "trust", "registry"}
	for _, name := range invalid {
		t.Run(name, func(t *testing.T) {
			dir := writeManifestJSONProject(t, wasmManifestForLint(name), nil)
			if _, err := ScanManifests(dir); err == nil {
				t.Fatalf("ScanManifests accepted manifest.json name %q", name)
			}
		})
	}
	validDir := writeManifestJSONProject(t, wasmManifestForLint("echo-demo.v2_1"), nil)
	infos, err := ScanManifests(validDir)
	if err != nil || len(infos) != 1 || infos[0].Manifest.Name != "echo-demo.v2_1" {
		t.Fatalf("ScanManifests valid dotted name = (%+v, %v)", infos, err)
	}

	// Go 源码字面量走同一条 Manifest.Validate 校验。
	goDir := t.TempDir()
	src := `package sample

import "github.com/KomeiDiSanXian/remilia/v2/plugin"

func descriptor() *plugin.Descriptor {
	return &plugin.Descriptor{Manifest: plugin.Manifest{
		APIVersion: "v2",
		Name:       "../evil",
		Version:    "1.0.0",
		Scope:      plugin.ScopeAccount,
		Source:     plugin.SourceBuiltin,
		Isolation:  plugin.IsolationInProc,
	}}
}
`
	if err := os.WriteFile(filepath.Join(goDir, "plugin.go"), []byte(src), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := ScanManifests(goDir); err == nil || !strings.Contains(err.Error(), "manifest") {
		t.Fatalf("ScanManifests Go manifest invalid name error = %v", err)
	}
}
