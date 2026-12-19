package plugin

import (
	"errors"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func TestParseCapabilitiesAndManifestValidation(t *testing.T) {
	caps, err := ParseCapabilities([]string{"state", " http ", "i18n"})
	if err != nil {
		t.Fatalf("ParseCapabilities: %v", err)
	}
	if len(caps) != 3 || caps[0] != CapabilityState || caps[1] != CapabilityHTTP || caps[2] != CapabilityI18N {
		t.Fatalf("caps = %v", caps)
	}
	if _, err := ParseCapabilities([]string{"state", "state"}); !errors.Is(err, ErrInvalidCapability) {
		t.Fatalf("duplicate capability error = %v, want ErrInvalidCapability", err)
	}
	if _, err := ParseCapabilities([]string{"network"}); !errors.Is(err, ErrInvalidCapability) {
		t.Fatalf("unknown capability error = %v, want ErrInvalidCapability", err)
	}

	m := validManifest()
	m.Source = SourceWASM
	m.Isolation = IsolationSandbox
	m.Capabilities = append([]Capability(nil), caps...)
	if err := m.Validate(); err != nil {
		t.Fatalf("Validate valid capabilities: %v", err)
	}
	if !m.HasCapability(CapabilityState) || m.HasCapability(CapabilityAudit) {
		t.Fatalf("HasCapability mismatch for %v", m.Capabilities)
	}
	set := m.CapabilitySet()
	if !set[CapabilityHTTP] || set[CapabilityAudit] {
		t.Fatalf("CapabilitySet = %v", set)
	}
	round, err := jsonx.Marshal(m)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if !strings.Contains(string(round), `"capabilities":["state","http","i18n"]`) {
		t.Fatalf("manifest JSON = %s", round)
	}

	bad := m
	bad.Capabilities = []Capability{"bogus"}
	if err := bad.Validate(); !errors.Is(err, ErrInvalidCapability) {
		t.Fatalf("unknown capability Validate = %v, want ErrInvalidCapability", err)
	}
	dup := m
	dup.Capabilities = []Capability{CapabilityState, CapabilityState}
	if err := dup.Validate(); !errors.Is(err, ErrInvalidCapability) {
		t.Fatalf("duplicate capability Validate = %v, want ErrInvalidCapability", err)
	}
}

func TestManifestWithoutCapabilitiesKeepsCanonicalJSON(t *testing.T) {
	m := validManifest()
	raw, err := jsonx.Marshal(m)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if strings.Contains(string(raw), "capabilities") {
		t.Fatalf("empty capabilities must be omitted for hash compatibility: %s", raw)
	}
}
