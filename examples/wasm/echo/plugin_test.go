package main

import (
	"bytes"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm/sdk"
)

const wantPluginName = "echo"

func TestGuestModuleDeclaresConfigAndStateCalls(t *testing.T) {
	mod := guestModule()
	if mod.Name != wantPluginName {
		t.Fatalf("module name = %q, want %q", mod.Name, wantPluginName)
	}
	if len(mod.HostCalls) != 2 {
		t.Fatalf("host calls = %d, want 2 (config, state)", len(mod.HostCalls))
	}
	if mod.HostCalls[0].Function != sdk.FunctionConfig {
		t.Fatalf("first host call = %q, want host_config", mod.HostCalls[0].Function)
	}
	if mod.HostCalls[1].Function != sdk.FunctionState {
		t.Fatalf("second host call = %q, want host_state", mod.HostCalls[1].Function)
	}
	if len(mod.Effects) != 1 || mod.Effects[0].Action != sdk.SendAction {
		t.Fatalf("effects = %+v, want a single send effect", mod.Effects)
	}
	if len(mod.Effects[0].Message.Segments) != 1 || mod.Effects[0].Message.Segments[0].Type != "text" {
		t.Fatalf("segments = %+v, want one text segment", mod.Effects[0].Message.Segments)
	}
}

func TestBuildModuleProducesDeterministicWasm(t *testing.T) {
	first, err := sdk.BuildModule(guestModule())
	if err != nil {
		t.Fatalf("BuildModule: %v", err)
	}
	second, err := sdk.BuildModule(guestModule())
	if err != nil {
		t.Fatalf("BuildModule second: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("BuildModule output is not deterministic")
	}
	if len(first) < 8 || first[0] != 0x00 || first[1] != 0x61 || first[2] != 0x73 || first[3] != 0x6d {
		t.Fatalf("module is not a wasm binary: % x", first)
	}
}
