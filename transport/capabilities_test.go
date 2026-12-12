package transport

import "testing"

func TestActionMask(t *testing.T) {
	m := CapSend | CapDelete
	if !m.Supports(CapSend) || !m.Supports(CapDelete) {
		t.Fatal("expected send/delete")
	}
	if m.Supports(CapEdit) || m.Supports(CapReact) {
		t.Fatal("unexpected edit/react")
	}
}

func TestCapabilityReporterCompiles(t *testing.T) {
	var c Capabilities
	c.Actions = CapSend
	c.Passive.MaxAge = 0
	if c.Actions.Supports(CapEdit) {
		t.Fatal("zero capabilities must not support edit")
	}
}
