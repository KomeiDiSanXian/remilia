package main

import (
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/backup"
)

func TestBackupStateNamespaceClassificationAndUnknownReporting650(t *testing.T) {
	cases := []struct {
		ns    string
		comp  string
		kind  string
		known bool
	}{
		{"fsm", "fsm", backup.KindState, true},
		{"scheduler/job/x", "scheduler", backup.KindState, true},
		{"permission", "permission", backup.KindState, true},
		{"acl", "acl", backup.KindState, true},
		{"workflow", "plugin-state", backup.KindState, true},
		{"workflow-dedup", "plugin-state", backup.KindState, true},
		{"ai.session", "plugin-state", backup.KindState, true},
		{"wasm/default/onebot/1/echo/data", "plugin-state", backup.KindState, true},
		{"plugin/thirdparty/data", "plugin-state", backup.KindState, true},
		{"connector:feed", "state", backup.KindState, true},
		{"cache/idx", "rebuildable", backup.KindRebuildable, true},
		{"mystery-namespace", "state", backup.KindState, false},
	}
	for _, tc := range cases {
		comp, kind := classifyStateNamespace(tc.ns)
		if comp != tc.comp || kind != tc.kind {
			t.Errorf("classifyStateNamespace(%q) = (%q,%q), want (%q,%q)", tc.ns, comp, kind, tc.comp, tc.kind)
		}
		if got := stateNamespaceKnown(tc.ns); got != tc.known {
			t.Errorf("stateNamespaceKnown(%q) = %v, want %v", tc.ns, got, tc.known)
		}
	}
}

func TestBackupRestoreRejectsForeignWasmAndPluginNamespaceOwnership650(t *testing.T) {
	account := "default/onebot/10001"
	valid := []string{
		account + "/wasm/" + account + "/echo/data",
		account + "/plugin/thirdparty/data",
		account + "/fsm",
		account + "/permission",
	}
	for _, ns := range valid {
		if err := validateRestoredStateNamespace(account, ns); err != nil {
			t.Errorf("valid restored namespace %q rejected: %v", ns, err)
		}
	}
	invalid := []string{
		account + "/wasm/other/onebot/999/echo/data",
		account + "/wasm/" + account + "/../escape",
		account + "/plugin/",
	}
	for _, ns := range invalid {
		if err := validateRestoredStateNamespace(account, ns); err == nil || !strings.Contains(err.Error(), "scope violation") {
			t.Errorf("invalid restored namespace %q err = %v, want scope violation", ns, err)
		}
	}
}
