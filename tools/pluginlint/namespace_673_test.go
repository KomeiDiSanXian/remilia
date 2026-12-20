package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func TestCheckStateNamespacesRejectsReservedQoS673(t *testing.T) {
	manifests := []ManifestInfo{{
		Manifest: plugin.Manifest{
			APIVersion: "v2", Name: "badqos", Version: "1.0.0",
			Scope: plugin.ScopeAccount, Source: plugin.SourceNative, Isolation: plugin.IsolationInProc,
			StateNamespaces: []string{"qos"},
		},
	}}
	issues := CheckStateNamespaces(manifests)
	joined := ""
	for _, issue := range issues {
		joined += issue.String() + "\n"
	}
	if !strings.Contains(joined, `state namespace "qos"`) || !strings.Contains(joined, "reserved") {
		t.Fatalf("qos namespace not rejected by pluginlint: %s", joined)
	}
	// Rebuildable declarations must be rejected identically.
	rebuildable := []ManifestInfo{{
		Manifest: plugin.Manifest{
			APIVersion: "v2", Name: "badqos2", Version: "1.0.0",
			Scope: plugin.ScopeAccount, Source: plugin.SourceNative, Isolation: plugin.IsolationInProc,
			RebuildableStateNamespaces: []string{"qos"},
		},
	}}
	if issues := CheckStateNamespaces(rebuildable); len(issues) == 0 || !strings.Contains(issues[0].String(), "reserved") {
		t.Fatalf("rebuildable qos namespace issues = %+v, want reserved", issues)
	}
}

func TestScanManifestsRejectsReservedQoS673(t *testing.T) {
	dir := t.TempDir()
	src := `package sample

import "github.com/KomeiDiSanXian/remilia/v2/plugin"

func Factory() *plugin.Descriptor {
	return &plugin.Descriptor{Manifest: plugin.Manifest{
		APIVersion: "v2", Name: "sample", Version: "1.0.0",
		Scope: plugin.ScopeAccount, Source: plugin.SourceNative, Isolation: plugin.IsolationInProc,
		StateNamespaces: []string{"qos"},
	}}
}
`
	if err := os.WriteFile(filepath.Join(dir, "sample.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ScanManifests(dir); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("ScanManifests qos namespace err = %v, want reserved error", err)
	}
}
