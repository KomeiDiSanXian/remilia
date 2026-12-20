package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/doctor"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

func TestStorageInspectAndDoctorReportPluginScopeFindings677(t *testing.T) {
	ctx := context.Background()
	key1, key2 := opsTestKeyMaterial(0x91), opsTestKeyMaterial(0x92)

	t.Run("plaintext", func(t *testing.T) {
		root := t.TempDir()
		stateDir := filepath.Join(root, "state")
		cfgPath := writeOpsConfig(t, opsTestConfigOptions{
			Root: root, Accounts: []cliTestAccount{{StateDir: filepath.Join(root, "acct-state")}},
			StateBackend: "file", StateDir: stateDir,
			Keys: []opsTestKey{{ID: "k1", Key: key1}}, ActiveKeyID: "k1", AllowLegacy: new(false),
		})
		raw, err := filestore.Open(filestore.Config{Dir: filepath.Join(stateDir, app.PluginScopeFileDirName)})
		if err != nil {
			t.Fatal(err)
		}
		if err := raw.Put(ctx, "@cluster/plugin", "plain", []byte("legacy-plaintext")); err != nil {
			t.Fatal(err)
		}
		code, stdout, stderr := execStorageCLI(t, ctx, "inspect", "--config", cfgPath, "--json")
		assertCode(t, code, 3, stdout, stderr)
		var report storageReport
		if err := jsonx.Unmarshal([]byte(strings.TrimSpace(stdout)), &report); err != nil {
			t.Fatalf("decode inspect report: %v\n%s", err, stdout)
		}
		if report.PluginScope == nil || report.PluginScope.PlaintextRecords != 1 || report.PluginScope.Records != 1 {
			t.Fatalf("plaintext plugin_scope report = %+v", report.PluginScope)
		}
		if report.PluginScope.Status != "warning" || report.Status != "warning" {
			t.Fatalf("plaintext statuses = plugin:%s top:%s, want warning", report.PluginScope.Status, report.Status)
		}
		code, docOut, docErr := runDoctorJSON(t, cfgPath)
		if code != 1 {
			t.Fatalf("doctor exit = %d, want 1; out=%s err=%s", code, docOut, docErr)
		}
		reportDoc := decodeDoctorReport(t, docOut)
		check, ok := findDoctorCheck(reportDoc, "plugin-scope-state")
		if !ok || check.Status != doctor.StatusFail || !strings.Contains(check.Message, "plaintext") {
			t.Fatalf("doctor plugin-scope check = %+v (found=%v)", check, ok)
		}
	})

	t.Run("plaintext_allowed", func(t *testing.T) {
		root := t.TempDir()
		stateDir := filepath.Join(root, "state")
		cfgPath := writeOpsConfig(t, opsTestConfigOptions{
			Root: root, Accounts: []cliTestAccount{{StateDir: filepath.Join(root, "acct-state")}},
			StateBackend: "file", StateDir: stateDir,
			Keys: []opsTestKey{{ID: "k1", Key: key1}}, ActiveKeyID: "k1", AllowLegacy: new(true),
		})
		raw, err := filestore.Open(filestore.Config{Dir: filepath.Join(stateDir, app.PluginScopeFileDirName)})
		if err != nil {
			t.Fatal(err)
		}
		if err := raw.Put(ctx, "@cluster/plugin", "plain", []byte("legacy-plaintext")); err != nil {
			t.Fatal(err)
		}
		code, stdout, stderr := execStorageCLI(t, ctx, "inspect", "--config", cfgPath, "--json")
		assertCode(t, code, 3, stdout, stderr)
		code, docOut, docErr := runDoctorJSON(t, cfgPath)
		if code != 0 {
			t.Fatalf("doctor exit = %d, want 0; out=%s err=%s", code, docOut, docErr)
		}
		reportDoc := decodeDoctorReport(t, docOut)
		check, ok := findDoctorCheck(reportDoc, "plugin-scope-state")
		if !ok || check.Status != doctor.StatusPass || !strings.Contains(check.Message, "plaintext") {
			t.Fatalf("allowed plaintext doctor check = %+v (found=%v)", check, ok)
		}
	})

	t.Run("old_key", func(t *testing.T) {
		root := t.TempDir()
		stateDir := filepath.Join(root, "state")
		oldCfgPath := writeOpsConfig(t, opsTestConfigOptions{
			Root: root, Accounts: []cliTestAccount{{StateDir: filepath.Join(root, "acct-state")}},
			StateBackend: "file", StateDir: stateDir,
			Keys: []opsTestKey{{ID: "k1", Key: key1}}, ActiveKeyID: "k1", AllowLegacy: new(true),
		})
		seedPluginScope(t, oldCfgPath, "node-a",
			[]cliSeedEntry{{Namespace: "plugin", Key: "old", Value: []byte("old-key-value")}},
			nil,
		)
		newCfgPath := writeOpsConfig(t, opsTestConfigOptions{
			Root: root, Accounts: []cliTestAccount{{StateDir: filepath.Join(root, "acct-state")}},
			StateBackend: "file", StateDir: stateDir,
			Keys: []opsTestKey{{ID: "k1", Key: key1}, {ID: "k2", Key: key2}}, ActiveKeyID: "k2", AllowLegacy: new(false),
		})
		code, stdout, stderr := execStorageCLI(t, ctx, "inspect", "--config", newCfgPath, "--json")
		assertCode(t, code, 3, stdout, stderr)
		var report storageReport
		if err := jsonx.Unmarshal([]byte(strings.TrimSpace(stdout)), &report); err != nil {
			t.Fatalf("decode inspect report: %v\n%s", err, stdout)
		}
		if report.PluginScope == nil || report.PluginScope.OldKeyRecords != 1 || report.PluginScope.UnknownKeyRecords != 0 {
			t.Fatalf("old-key plugin_scope report = %+v", report.PluginScope)
		}
		code, docOut, docErr := runDoctorJSON(t, newCfgPath)
		if code != 1 {
			t.Fatalf("doctor exit = %d, want 1; out=%s err=%s", code, docOut, docErr)
		}
		check, ok := findDoctorCheck(decodeDoctorReport(t, docOut), "plugin-scope-state")
		if !ok || check.Status != doctor.StatusFail || !strings.Contains(check.Message, "old-key") {
			t.Fatalf("doctor old-key check = %+v (found=%v)", check, ok)
		}
	})

	t.Run("incompatible", func(t *testing.T) {
		root := t.TempDir()
		stateDir := filepath.Join(root, "state")
		cfgPath := writeOpsConfig(t, opsTestConfigOptions{
			Root: root, Accounts: []cliTestAccount{{StateDir: filepath.Join(root, "acct-state")}},
			StateBackend: "file", StateDir: stateDir,
			Keys: []opsTestKey{{ID: "k1", Key: key1}}, ActiveKeyID: "k1", AllowLegacy: new(true),
		})
		raw, err := filestore.Open(filestore.Config{Dir: filepath.Join(stateDir, app.PluginScopeFileDirName)})
		if err != nil {
			t.Fatal(err)
		}
		bad := append([]byte("REMILIA-SEAL-V1\n"), []byte("corrupt-envelope")...)
		if err := raw.Put(ctx, "@cluster/plugin", "bad", bad); err != nil {
			t.Fatal(err)
		}
		code, stdout, stderr := execStorageCLI(t, ctx, "inspect", "--config", cfgPath, "--json")
		assertCode(t, code, 1, stdout, stderr)
		var report storageReport
		if err := jsonx.Unmarshal([]byte(strings.TrimSpace(stdout)), &report); err != nil {
			t.Fatalf("decode inspect report: %v\n%s", err, stdout)
		}
		if report.PluginScope == nil || report.PluginScope.IncompatibleRecords != 1 || report.PluginScope.Status != "error" {
			t.Fatalf("incompatible plugin_scope report = %+v", report.PluginScope)
		}
		code, docOut, docErr := runDoctorJSON(t, cfgPath)
		if code != 1 {
			t.Fatalf("doctor exit = %d, want 1; out=%s err=%s", code, docOut, docErr)
		}
		check, ok := findDoctorCheck(decodeDoctorReport(t, docOut), "plugin-scope-state")
		if !ok || check.Status != doctor.StatusFail || !strings.Contains(check.Message, "incompatible") {
			t.Fatalf("doctor incompatible check = %+v (found=%v)", check, ok)
		}
	})

	t.Run("leftover", func(t *testing.T) {
		root := t.TempDir()
		stateDir := filepath.Join(root, "state")
		cfgPath := writeOpsConfig(t, opsTestConfigOptions{
			Root: root, Accounts: []cliTestAccount{{StateDir: filepath.Join(root, "acct-state")}},
			StateBackend: "sqlite", StateDir: stateDir,
		})
		oldPath := filepath.Join(stateDir, app.PluginScopeFileDirName)
		raw, err := filestore.Open(filestore.Config{Dir: oldPath})
		if err != nil {
			t.Fatal(err)
		}
		if err := raw.Put(ctx, "@cluster/plugin", "leftover", []byte("old-file-store")); err != nil {
			t.Fatal(err)
		}
		code, stdout, stderr := execStorageCLI(t, ctx, "inspect", "--config", cfgPath, "--json")
		assertCode(t, code, 3, stdout, stderr)
		var report storageReport
		if err := jsonx.Unmarshal([]byte(strings.TrimSpace(stdout)), &report); err != nil {
			t.Fatalf("decode inspect report: %v\n%s", err, stdout)
		}
		if report.PluginScope == nil || !report.PluginScope.Leftover || len(report.PluginScope.LeftoverPaths) == 0 ||
			!strings.Contains(report.PluginScope.LeftoverPaths[0], app.PluginScopeFileDirName) {
			t.Fatalf("leftover plugin_scope report = %+v", report.PluginScope)
		}
		code, docOut, docErr := runDoctorJSON(t, cfgPath)
		if code != 1 {
			t.Fatalf("doctor exit = %d, want 1; out=%s err=%s", code, docOut, docErr)
		}
		check, ok := findDoctorCheck(decodeDoctorReport(t, docOut), "plugin-scope-state")
		if !ok || check.Status != doctor.StatusFail || !strings.Contains(check.Message, "leftover") {
			t.Fatalf("doctor leftover check = %+v (found=%v)", check, ok)
		}
	})
}

func runDoctorJSON(t *testing.T, cfgPath string) (int, string, string) {
	t.Helper()
	var stdout, stderr strings.Builder
	code := runDoctorCommand([]string{"--config", cfgPath, "--json"}, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}
