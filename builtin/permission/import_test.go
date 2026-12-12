package permission

import (
	"context"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
)

func TestGrantMatchesV1Wildcard(t *testing.T) {
	cases := []struct {
		have, required string
		want           bool
	}{
		{"command:*", "command:weather", true},
		{"command:*", "command:weather:run", true},
		{"command:weather:*", "command:weather", true},
		{"command:weather:*", "command:weather:run", true},
		{"command:weather:*", "command:music", false},
		{"command.*", "command.weather", true},
		{"command.*", "command:weather", false},
		{"admin", "admin", true},
		{"admin", "owner", false},
	}
	for _, c := range cases {
		if got := grantMatches(c.have, c.required); got != c.want {
			t.Errorf("grantMatches(%q,%q) = %v, want %v", c.have, c.required, got, c.want)
		}
	}
}

func TestCanManagePermissionPreventsEscalation(t *testing.T) {
	p := &Plugin{
		owners: map[string]bool{"owner": true},
		admins: map[string]bool{"admin": true},
	}
	if p.canManagePermission("admin", "owner") {
		t.Fatal("admin must not grant owner")
	}
	if p.canManagePermission("admin", "*") {
		t.Fatal("admin must not grant global wildcard")
	}
	if !p.canManagePermission("owner", "owner") {
		t.Fatal("owner should grant owner")
	}
	if !p.canManagePermission("admin", "command:weather") {
		t.Fatal("admin should manage ordinary permissions")
	}
}

func TestAuthorizeAcceptsImportedColonWildcard(t *testing.T) {
	p := &Plugin{grants: map[string]map[string]bool{
		"u1": {"command:weather:*": true},
	}}
	ev := event.Event{Sender: event.User{ID: "u1"}}
	if !p.Authorize(context.Background(), ev, "command:weather:run") {
		t.Fatal("imported colon wildcard should authorize action")
	}
	if !p.Authorize(context.Background(), ev, "command:weather") {
		t.Fatal("imported colon wildcard should authorize resource")
	}
	if p.Authorize(context.Background(), ev, "command:music") {
		t.Fatal("imported colon wildcard must not leak to other resources")
	}
}
