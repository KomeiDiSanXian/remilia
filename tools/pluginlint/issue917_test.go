package main

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func writeLintFiles917(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(files[name]), 0o600); err != nil {
			t.Fatalf("WriteFile(%s): %v", name, err)
		}
	}
	return dir
}

// #917：pluginlint 必须按不动点跨文件/前向解析字符串常量。
func TestScanManifestsResolvesCrossFileForwardConsts917(t *testing.T) {
	dir := writeLintFiles917(t, map[string]string{
		"a.go": `package sample

import "github.com/KomeiDiSanXian/remilia/v2/plugin"

const pluginName = baseName

func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion: "v2",
			Name:       pluginName,
			Version:    version,
			Scope:      plugin.ScopeAccount,
			Source:     plugin.SourceBuiltin,
			Isolation:  plugin.IsolationInProc,
		},
	}
}
`,
		"z.go": `package sample

const baseName = "cross-917"
const version = versionPrefix + suffix
const versionPrefix = "1."
const suffix = "2.3"
`,
	})
	infos, err := ScanManifests(dir)
	if err != nil {
		t.Fatalf("ScanManifests: %v", err)
	}
	if len(infos) != 1 || infos[0].Manifest.Name != "cross-917" || infos[0].Manifest.Version != "1.2.3" {
		t.Fatalf("infos = %+v, want cross-917 version 1.2.3", infos)
	}
}

// #917：常量循环引用必须给出清晰错误，不能被静默跳过。
func TestScanManifestsReportsConstCycle917(t *testing.T) {
	dir := writeLintFiles917(t, map[string]string{
		"plugin.go": `package sample

import "github.com/KomeiDiSanXian/remilia/v2/plugin"

const cycleName = cycleBase
const cycleBase = cycleName

func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion: "v2",
			Name:       cycleName,
			Version:    "1.0.0",
			Scope:      plugin.ScopeAccount,
			Source:     plugin.SourceBuiltin,
			Isolation:  plugin.IsolationInProc,
		},
	}
}
`,
	})
	_, err := ScanManifests(dir)
	if err == nil || !strings.Contains(err.Error(), "field Name") || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("ScanManifests(cycle) = %v, want field Name cycle error", err)
	}
}

// #917：Manifest 类型匹配必须基于导入路径，支持 core.Manifest 与 plugin/core 别名导入。
func TestScanManifestsImportPathAwareManifestTypes917(t *testing.T) {
	t.Run("core aliased import", func(t *testing.T) {
		dir := writeLintFiles917(t, map[string]string{
			"plugin.go": `package sample

import pc "github.com/KomeiDiSanXian/remilia/v2/plugin/core"

func New() pc.Manifest {
	return pc.Manifest{
		APIVersion:   "v2",
		Name:         "core-alias-917",
		Version:      "1.0.0",
		Scope:        pc.ScopeNode,
		Source:       pc.SourceNative,
		Isolation:    pc.IsolationInProc,
		Capabilities: []pc.Capability{pc.CapabilityState},
	}
}
`,
		})
		infos, err := ScanManifests(dir)
		if err != nil {
			t.Fatalf("ScanManifests(core alias): %v", err)
		}
		if len(infos) != 1 || infos[0].Manifest.Name != "core-alias-917" ||
			infos[0].Manifest.Scope != plugin.ScopeNode ||
			len(infos[0].Manifest.Capabilities) != 1 ||
			infos[0].Manifest.Capabilities[0] != plugin.CapabilityState {
			t.Fatalf("infos = %+v, want core-alias-917 scan result", infos)
		}
	})

	t.Run("core manifest invalid is rejected", func(t *testing.T) {
		dir := writeLintFiles917(t, map[string]string{
			"plugin.go": `package sample

import "github.com/KomeiDiSanXian/remilia/v2/plugin/core"

func New() core.Manifest {
	return core.Manifest{
		APIVersion: "v2",
		Name:       "bad-core-917",
		Version:    "1.0.0",
		Scope:      core.ScopeNode,
		Source:     "process",
		Isolation:  "process",
	}
}
`,
		})
		if _, err := ScanManifests(dir); err == nil || !strings.Contains(err.Error(), "process runtime not implemented") {
			t.Fatalf("ScanManifests(invalid core.Manifest) = %v, want process rejection", err)
		}
	})

	t.Run("plugin aliased import", func(t *testing.T) {
		dir := writeLintFiles917(t, map[string]string{
			"plugin.go": `package sample

import p "github.com/KomeiDiSanXian/remilia/v2/plugin"

func New() *p.Descriptor {
	return &p.Descriptor{
		Manifest: p.Manifest{
			APIVersion:   "v2",
			Name:         "plugin-alias-917",
			Version:      "1.0.0",
			Scope:        p.ScopeCluster,
			Source:       p.SourceWASM,
			Isolation:    p.IsolationSandbox,
			Capabilities: []p.Capability{p.CapabilityConfig},
		},
	}
}
`,
		})
		infos, err := ScanManifests(dir)
		if err != nil {
			t.Fatalf("ScanManifests(plugin alias): %v", err)
		}
		if len(infos) != 1 || infos[0].Manifest.Name != "plugin-alias-917" ||
			infos[0].Manifest.Scope != plugin.ScopeCluster ||
			infos[0].Manifest.Source != plugin.SourceWASM {
			t.Fatalf("infos = %+v, want plugin-alias-917 scan result", infos)
		}
	})

	t.Run("dot import", func(t *testing.T) {
		dir := writeLintFiles917(t, map[string]string{
			"plugin.go": `package sample

import . "github.com/KomeiDiSanXian/remilia/v2/plugin"

func New() *Descriptor {
	return &Descriptor{
		Manifest: Manifest{
			APIVersion:   "v2",
			Name:         "dot-917",
			Version:      "1.0.0",
			Scope:        ScopeNode,
			Source:       SourceNative,
			Isolation:    IsolationInProc,
			Capabilities: []Capability{CapabilityConfig},
		},
	}
}
`,
		})
		infos, err := ScanManifests(dir)
		if err != nil {
			t.Fatalf("ScanManifests(dot import): %v", err)
		}
		if len(infos) != 1 || infos[0].Manifest.Name != "dot-917" ||
			infos[0].Manifest.Scope != plugin.ScopeNode {
			t.Fatalf("infos = %+v, want dot-917 scan result", infos)
		}
	})

	t.Run("unrelated plugin import ignored", func(t *testing.T) {
		dir := writeLintFiles917(t, map[string]string{
			"plugin.go": `package sample

import "example.com/other/plugin"

func New() any {
	return plugin.Manifest{
		APIVersion: "v1",
		Name:       "../not-remilia",
	}
}
`,
		})
		infos, err := ScanManifests(dir)
		if err != nil || len(infos) != 0 {
			t.Fatalf("ScanManifests(unrelated import) = (%+v, %v), want skipped", infos, err)
		}
	})
}
