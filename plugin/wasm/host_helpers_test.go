package wasm

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

type hostCallOutcome struct {
	Status uint32
	Raw    []byte
	OK     bool
	Result any
	Error  *HostError
}

func manifestWithCapabilities(name string, scope plugin.Scope, capabilities ...plugin.Capability) plugin.Manifest {
	m := testManifest(name)
	m.Scope = scope
	m.Capabilities = append([]plugin.Capability(nil), capabilities...)
	return m
}

func readHostCallOutcome(t *testing.T, p *Plugin, layout hostCallLayout) hostCallOutcome {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.module == nil || p.module.Memory() == nil {
		t.Fatal("guest memory unavailable")
	}
	mem := p.module.Memory()
	statusBytes, ok := mem.Read(layout.StatusPtr, 8)
	if !ok {
		t.Fatalf("read status at %d failed", layout.StatusPtr)
	}
	packed := binary.LittleEndian.Uint64(bytes.Clone(statusBytes))
	status := uint32(packed >> 32)
	length := uint32(packed)
	if length > layout.OutCap {
		t.Fatalf("host response length %d exceeds guest outCap %d", length, layout.OutCap)
	}
	var raw []byte
	if length > 0 {
		data, ok := mem.Read(layout.OutPtr, length)
		if !ok {
			t.Fatalf("read host response at %d len %d failed", layout.OutPtr, length)
		}
		raw = bytes.Clone(data)
	}
	out := hostCallOutcome{Status: status, Raw: raw}
	if len(raw) > 0 {
		var resp struct {
			OK     bool       `json:"ok"`
			Result any        `json:"result"`
			Error  *HostError `json:"error"`
		}
		if err := jsonx.Unmarshal(raw, &resp); err != nil {
			t.Fatalf("decode host response %q: %v", raw, err)
		}
		out.OK = resp.OK
		out.Result = resp.Result
		out.Error = resp.Error
	}
	return out
}

func requireResultMap(t *testing.T, result any) map[string]any {
	t.Helper()
	m, ok := result.(map[string]any)
	if !ok {
		t.Fatalf("result type = %T (%v), want map[string]any", result, result)
	}
	return m
}

func requireOutcomeOK(t *testing.T, out hostCallOutcome) map[string]any {
	t.Helper()
	if out.Status != HostStatusOK || !out.OK || out.Error != nil {
		t.Fatalf("host call failed: status=%d ok=%v error=%v raw=%s", out.Status, out.OK, out.Error, out.Raw)
	}
	return requireResultMap(t, out.Result)
}

func requireOutcomeError(t *testing.T, out hostCallOutcome, status uint32, code HostErrorCode) *HostError {
	t.Helper()
	if out.Status != status || out.OK || out.Error == nil {
		t.Fatalf("host call outcome = status:%d ok:%v err:%v raw:%s, want status %d code %s", out.Status, out.OK, out.Error, out.Raw, status, code)
	}
	if out.Error.Code != code {
		t.Fatalf("host error code = %q, want %q (raw=%s)", out.Error.Code, code, out.Raw)
	}
	return out.Error
}
