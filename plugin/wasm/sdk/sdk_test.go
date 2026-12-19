package sdk_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm/sdk"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func sdkManifest(name string, caps ...plugin.Capability) plugin.Manifest {
	return plugin.Manifest{
		APIVersion:   "v2",
		Name:         name,
		Version:      "1.0.0",
		Scope:        plugin.ScopeAccount,
		Source:       plugin.SourceWASM,
		Isolation:    plugin.IsolationSandbox,
		Capabilities: caps,
	}
}

func sdkEvent() event.Event {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	return event.Event{
		Schema:     event.SchemaVersion,
		ID:         "evt-1",
		DedupKey:   event.MakeDedupKey("default", "onebot", "10001", "20002", "msg-1"),
		NativeID:   "msg-1",
		Tenant:     "default",
		Platform:   "onebot",
		Account:    "10001",
		Kind:       event.KindGroupMessage,
		OccurredAt: at,
		ReceivedAt: at,
		Chat:       event.Chat{ID: "20002", IsGroup: true},
		Sender:     event.User{ID: "30003", DisplayName: "alice"},
		Segments:   []event.Segment{{Type: event.SegmentText, Text: "ping"}},
	}
}

func TestBuildModuleRunsUnderRealWasmHost(t *testing.T) {
	mod := sdk.Module{
		Name: "echo",
		HostCalls: []sdk.HostCall{
			sdk.LogCall(1, "sdk hello"),
			sdk.NowCall(),
			sdk.ConfigCall(),
			sdk.StatePut("echo", "last", "ping"),
		},
		Effects: []sdk.Effect{sdk.TextEffect("pong")},
	}
	first, err := sdk.BuildModule(mod)
	if err != nil {
		t.Fatalf("BuildModule: %v", err)
	}
	second, err := sdk.BuildModule(mod)
	if err != nil {
		t.Fatalf("BuildModule second: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("BuildModule is not deterministic")
	}
	if !bytes.HasPrefix(first, []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}) {
		t.Fatal("module does not start with wasm magic/version")
	}

	path := filepath.Join(t.TempDir(), "nested", "echo.wasm")
	if err := sdk.WriteModule(path, mod); err != nil {
		t.Fatalf("WriteModule: %v", err)
	}
	fixed := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var observed []wasm.HostCall
	var audits []plugin.AuditRecord
	store := state.NewMemoryWithClock(func() time.Time { return fixed })
	account := identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "10001"}
	p, err := wasm.New(context.Background(), path, sdkManifest("echo", plugin.CapabilityConfig, plugin.CapabilityState), wasm.Options{
		ConfigSchema: []plugin.ConfigField{
			{Key: "greeting", Type: plugin.ConfigTypeString, Default: "hello"},
		},
		Config:  map[string]any{"greeting": "hi"},
		State:   store,
		Account: &account,
		Now:     func() time.Time { return fixed },
		Audit:   func(rec plugin.AuditRecord) { audits = append(audits, rec) },
		HostCallObserver: func(call wasm.HostCall) {
			observed = append(observed, call)
		},
	})
	if err != nil {
		t.Fatalf("wasm.New: %v", err)
	}
	defer func() { _ = p.Close() }()

	effects, err := p.Handle(context.Background(), sdkEvent())
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(effects) != 1 || len(effects[0].Message.Segments) != 1 || effects[0].Message.Segments[0].Text != "pong" {
		t.Fatalf("effects = %+v", effects)
	}
	if len(observed) != 4 {
		t.Fatalf("observed host calls = %d, want 4: %+v", len(observed), observed)
	}
	wantFunctions := []string{wasm.HostLog, wasm.HostNow, wasm.HostConfig, wasm.HostState}
	for i, want := range wantFunctions {
		if observed[i].Function != want {
			t.Fatalf("host call[%d].function = %q, want %q", i, observed[i].Function, want)
		}
	}
	if observed[0].Request != "sdk hello" || observed[0].Level != 1 {
		t.Fatalf("log observation = %+v", observed[0])
	}
	if observed[1].Response != "1767225600000" {
		t.Fatalf("host_now response = %q, want deterministic fixed millis", observed[1].Response)
	}
	if !observed[2].OK || !strings.Contains(observed[2].Response, `"greeting":"hi"`) {
		t.Fatalf("config observation = %+v", observed[2])
	}
	if !observed[3].OK || !strings.Contains(observed[3].Response, `"stored":true`) {
		t.Fatalf("state observation = %+v", observed[3])
	}
	got, err := state.Scoped(store, "wasm/"+account.Key()+"/echo").Get(context.Background(), "echo", "last")
	if err != nil || string(got) != "ping" {
		t.Fatalf("scoped state = %q, %v", got, err)
	}
	if len(audits) != 0 {
		t.Fatalf("unexpected audits: %+v", audits)
	}
}

func TestBuildModuleCapabilityDenialIsObserved(t *testing.T) {
	mod := sdk.Module{
		Name:      "deny",
		HostCalls: []sdk.HostCall{sdk.StatePut("echo", "k", "v")},
		Effects:   []sdk.Effect{sdk.TextEffect("pong")},
	}
	path := filepath.Join(t.TempDir(), "deny.wasm")
	if err := sdk.WriteModule(path, mod); err != nil {
		t.Fatalf("WriteModule: %v", err)
	}
	var observed []wasm.HostCall
	var audits []plugin.AuditRecord
	p, err := wasm.New(context.Background(), path, sdkManifest("deny"), wasm.Options{
		Audit:            func(rec plugin.AuditRecord) { audits = append(audits, rec) },
		HostCallObserver: func(call wasm.HostCall) { observed = append(observed, call) },
	})
	if err != nil {
		t.Fatalf("wasm.New: %v", err)
	}
	defer func() { _ = p.Close() }()
	if _, err := p.Handle(context.Background(), sdkEvent()); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(observed) != 1 {
		t.Fatalf("observed = %+v, want 1 call", observed)
	}
	call := observed[0]
	if call.Function != wasm.HostState || call.Capability != plugin.CapabilityState ||
		call.OK || call.Status != wasm.HostStatusDenied || call.ErrorCode != wasm.HostErrCapabilityDenied {
		t.Fatalf("denied observation = %+v", call)
	}
	if len(audits) != 1 || audits[0].Action != "wasm.capability.denied" {
		t.Fatalf("audits = %+v, want wasm.capability.denied", audits)
	}
}

func TestBuildModuleRejectsInvalidDeclarations(t *testing.T) {
	cases := []struct {
		name string
		mod  sdk.Module
		want string
	}{
		{name: "unknown function", mod: sdk.Module{HostCalls: []sdk.HostCall{{Function: "host_bogus", Request: `{}`}}}, want: "unknown function"},
		{name: "capability empty request", mod: sdk.Module{HostCalls: []sdk.HostCall{{Function: sdk.FunctionState}}}, want: "requires a JSON request"},
		{name: "capability invalid json", mod: sdk.Module{HostCalls: []sdk.HostCall{{Function: sdk.FunctionState, Request: `{not-json`}}}, want: "not valid JSON"},
		{name: "log level", mod: sdk.Module{HostCalls: []sdk.HostCall{{Function: sdk.FunctionLog, Level: 9}}}, want: "log level"},
		{name: "response override conflict", mod: sdk.Module{ResponseJSON: `{"schema":1}`, Effects: []sdk.Effect{sdk.TextEffect("x")}}, want: "cannot be combined"},
		{name: "response override invalid", mod: sdk.Module{ResponseJSON: `not-json`}, want: "not a JSON object"},
		{name: "out cap", mod: sdk.Module{HostCalls: []sdk.HostCall{{Function: sdk.FunctionConfig, Request: `{}`, OutCap: sdk.MaxOutCap + 1}}}, want: "out_cap"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := sdk.BuildModule(tc.mod); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("BuildModule error = %v, want %q", err, tc.want)
			}
		})
	}
	if err := sdk.WriteModule("", sdk.Module{}); err == nil {
		t.Fatal("WriteModule accepted empty path")
	}
	if err := os.WriteFile(filepath.Join(t.TempDir(), "exists"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestModuleErrorResponseSurfacesGuestError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "err.wasm")
	if err := sdk.WriteModule(path, sdk.Module{Name: "err", Error: "boom"}); err != nil {
		t.Fatalf("WriteModule: %v", err)
	}
	p, err := wasm.New(context.Background(), path, sdkManifest("err"), wasm.Options{})
	if err != nil {
		t.Fatalf("wasm.New: %v", err)
	}
	defer func() { _ = p.Close() }()
	if _, err := p.Handle(context.Background(), sdkEvent()); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("Handle error = %v, want guest boom", err)
	}
}
