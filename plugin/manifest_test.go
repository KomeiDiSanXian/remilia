package plugin

import (
	"errors"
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
	m.Source = SourceProcess
	m.Isolation = IsolationProcess
	err := m.Validate()
	if !errors.Is(err, ErrProcessNotImplemented) {
		t.Fatalf("Validate = %v, want ErrProcessNotImplemented", err)
	}
	if !strings.Contains(err.Error(), "process runtime not implemented (use wasm)") {
		t.Fatalf("error = %v, want actionable message", err)
	}
	// 即使 isolation 不匹配也必须先报“未实现”，避免把问题误诊为配置错误。
	m.Isolation = IsolationInProc
	if err := m.Validate(); !errors.Is(err, ErrProcessNotImplemented) {
		t.Fatalf("Validate with inproc isolation = %v, want ErrProcessNotImplemented", err)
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
		m.Source = SourceProcess
		m.Isolation = IsolationProcess
		return &Descriptor{Manifest: m}
	})
	if !errors.Is(err, ErrProcessNotImplemented) {
		t.Fatalf("Register = %v, want ErrProcessNotImplemented", err)
	}
	if names := registry.Names(); len(names) != 0 {
		t.Fatalf("registry names = %v, want empty", names)
	}
}
