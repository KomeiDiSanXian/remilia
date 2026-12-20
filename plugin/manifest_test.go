package plugin

import (
	"strings"
	"testing"
)

func validManifest() Manifest {
	return Manifest{
		APIVersion: "v2",
		Name:       "sample",
		Version:    "1.0.0",
		Scope:      ScopeNode,
		Source:     SourceBuiltin,
		Isolation:  IsolationInProc,
	}
}

func TestManifestValidateRejectsProcessSource(t *testing.T) {
	m := validManifest()
	m.Name = "legacy"
	m.Source = SourceKind("process")
	m.Isolation = Isolation("process")
	err := m.Validate()
	if err == nil || !strings.Contains(err.Error(), "process runtime not implemented (use wasm)") {
		t.Fatalf("Validate = %v, want actionable process rejection", err)
	}
	// 即使 isolation 不匹配也必须先报“未实现”，避免把问题误诊为配置错误。
	m.Isolation = IsolationInProc
	if err := m.Validate(); err == nil || !strings.Contains(err.Error(), "process runtime not implemented (use wasm)") {
		t.Fatalf("Validate with inproc isolation = %v, want actionable process rejection", err)
	}
}

func TestManifestValidateWASMRequiresSandbox(t *testing.T) {
	m := validManifest()
	m.Source = SourceWASM
	m.Isolation = IsolationInProc
	if err := m.Validate(); err == nil || !strings.Contains(err.Error(), "sandbox") {
		t.Fatalf("Validate = %v, want sandbox isolation error", err)
	}
	m.Isolation = IsolationSandbox
	if err := m.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestRegistryRegisterRejectsProcessSource(t *testing.T) {
	registry := NewRegistry()
	err := registry.Register(func() *Descriptor {
		m := validManifest()
		m.Source = SourceKind("process")
		m.Isolation = Isolation("process")
		return &Descriptor{Manifest: m}
	})
	if err == nil || !strings.Contains(err.Error(), "process runtime not implemented (use wasm)") {
		t.Fatalf("Register = %v, want actionable process rejection", err)
	}
	if names := registry.Names(); len(names) != 0 {
		t.Fatalf("registry names = %v, want empty", names)
	}
}
