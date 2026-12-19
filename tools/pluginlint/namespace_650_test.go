package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func TestCheckStateNamespacesRejectsDuplicateAndReserved650(t *testing.T) {
	manifests := []ManifestInfo{
		{Manifest: plugin.Manifest{APIVersion: "v2", Name: "one", Version: "1.0.0", Scope: plugin.ScopeAccount, Source: plugin.SourceNative, Isolation: plugin.IsolationInProc, StateNamespaces: []string{"dup"}}},
		{Manifest: plugin.Manifest{APIVersion: "v2", Name: "two", Version: "1.0.0", Scope: plugin.ScopeAccount, Source: plugin.SourceNative, Isolation: plugin.IsolationInProc, StateNamespaces: []string{"dup"}}},
		{Manifest: plugin.Manifest{APIVersion: "v2", Name: "badbuiltin", Version: "1.0.0", Scope: plugin.ScopeAccount, Source: plugin.SourceNative, Isolation: plugin.IsolationInProc, StateNamespaces: []string{"permission"}}},
	}
	issues := CheckStateNamespaces(manifests)
	joined := ""
	for _, issue := range issues {
		joined += issue.String() + "\n"
	}
	if !strings.Contains(joined, `state namespace "dup" is already claimed`) {
		t.Fatalf("duplicate namespace not reported: %s", joined)
	}
	if !strings.Contains(joined, `state namespace "permission" is reserved`) {
		t.Fatalf("reserved builtin namespace not reported: %s", joined)
	}
}

func TestScanManifestsRejectsReservedStateNamespace650(t *testing.T) {
	dir := t.TempDir()
	src := `package sample

import "github.com/KomeiDiSanXian/remilia/v2/plugin"

func Factory() *plugin.Descriptor {
	return &plugin.Descriptor{Manifest: plugin.Manifest{
		APIVersion: "v2", Name: "sample", Version: "1.0.0",
		Scope: plugin.ScopeAccount, Source: plugin.SourceNative, Isolation: plugin.IsolationInProc,
		StateNamespaces: []string{"fsm"},
	}}
}
`
	if err := os.WriteFile(filepath.Join(dir, "sample.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ScanManifests(dir); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("ScanManifests reserved namespace err = %v, want reserved error", err)
	}
}
