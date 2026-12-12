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
		{"*:*", "command:weather", true},
		{"*:*", "owner", true},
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
	if p.canManagePermission("admin", "*:*") {
		t.Fatal("admin must not grant v1 global wildcard")
	}
	if p.canManagePermission("admin", "owner:*") {
		t.Fatal("admin must not grant owner:*")
	}
	if !p.canManagePermission("owner", "owner") {
		t.Fatal("owner should grant owner")
	}
	if !p.canManagePermission("owner", "owner:*") {
		t.Fatal("owner should grant owner:*")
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

// TestImportedModeratorAuthorizesChatAdmin 覆盖 #222：v1 importer 写入的
// chat-admin 授权必须能通过 /mute、/kick、/warn 的鉴权，但不能升级为 admin。
func TestImportedModeratorAuthorizesChatAdmin(t *testing.T) {
	p := &Plugin{grants: map[string]map[string]bool{
		"u1": {
			"moderator":      true,
			"chat-admin":     true,
			"message:delete": true,
			"user:mute":      true,
			"user:kick":      true,
		},
	}}
	ev := event.Event{Sender: event.User{ID: "u1"}}
	if !p.Authorize(context.Background(), ev, permChatAdmin) {
		t.Fatal("imported moderator should satisfy chat-admin")
	}
	if p.Authorize(context.Background(), ev, "admin") {
		t.Fatal("imported moderator must not satisfy account-wide admin")
	}
}
