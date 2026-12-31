package permission

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func newAuthHotPathPlugin884() *Plugin {
	return &Plugin{
		store:   state.NewMemory(),
		owners:  map[string]bool{"owner": true},
		admins:  map[string]bool{"admin": true},
		trusted: map[string]bool{"trusted": true},
		grants: map[string]map[string]bool{
			"u_exact": {"command:weather": true},
			"u_wild":  {"command:*": true, "custom.*": true},
			"u_colon": {"command:weather:*": true},
			"u_glob":  {"*": true},
			"u_glob2": {"*:*": true},
			"u_many": {
				"command:p0": true, "command:p1": true, "command:p2": true, "command:p3": true, "command:p4": true,
				"command:p5": true, "command:p6": true, "command:p7": true, "command:p8": true, "command:p9": true,
			},
		},
		roles: map[string]Role{
			"moderator": {Name: "moderator", Level: 1, Permissions: []string{"message:delete", "chat-admin"}},
		},
		userRoles: map[string]map[string]bool{
			"u_role": {"moderator": true},
		},
	}
}

func TestAuthorizeIndexedMatchesFallback884(t *testing.T) {
	indexed := newAuthHotPathPlugin884()
	indexed.rebuildAuthIndexes()
	if len(indexed.authIndex) == 0 {
		t.Fatal("rebuildAuthIndexes did not build authIndex")
	}
	fallback := newAuthHotPathPlugin884()

	ev := func(user string) event.Event {
		return event.Event{Sender: event.User{ID: user}}
	}
	groupAdmin := event.Event{Sender: event.User{ID: "u_none", GroupRole: event.GroupRoleAdmin}}
	self := event.Event{Sender: event.User{ID: "owner", IsSelf: true}}
	ctx := context.Background()
	cases := []struct {
		name  string
		event event.Event
		perms []string
		want  bool
	}{
		{"empty permissions", ev("u_none"), nil, true},
		{"self sender", self, []string{"admin"}, false},
		{"owner admin", ev("owner"), []string{"admin"}, true},
		{"admin admin", ev("admin"), []string{"admin"}, true},
		{"trusted admin", ev("trusted"), []string{"admin"}, false},
		{"group admin chat-admin", groupAdmin, []string{permChatAdmin}, true},
		{"group admin admin", groupAdmin, []string{"admin"}, false},
		{"none admin", ev("u_none"), []string{"admin"}, false},
		{"exact hit", ev("u_exact"), []string{"command:weather"}, true},
		{"exact miss", ev("u_exact"), []string{"command:music"}, false},
		{"wildcard hit", ev("u_wild"), []string{"command:music"}, true},
		{"wildcard boundary miss", ev("u_wild"), []string{"commander"}, false},
		{"dot wildcard hit", ev("u_wild"), []string{"custom.foo"}, true},
		{"colon wildcard hit", ev("u_colon"), []string{"command:weather:run"}, true},
		{"colon wildcard miss", ev("u_colon"), []string{"command:music"}, false},
		{"global wildcard", ev("u_glob"), []string{"anything:at-all"}, true},
		{"global wildcard colon", ev("u_glob2"), []string{"anything:at-all"}, true},
		{"many exact hit", ev("u_many"), []string{"command:p5"}, true},
		{"many miss", ev("u_many"), []string{"command:z"}, false},
		{"role permission", ev("u_role"), []string{"message:delete"}, true},
		{"role chat-admin", ev("u_role"), []string{permChatAdmin}, true},
		{"role cannot escalate admin", ev("u_role"), []string{"admin"}, false},
		{"multiple permissions second hit", ev("u_exact"), []string{"admin", "command:weather"}, true},
		{"multiple permissions miss", ev("u_exact"), []string{"admin", "message:pin"}, false},
	}
	for _, tc := range cases {
		gotIndexed := indexed.Authorize(ctx, tc.event, tc.perms...)
		gotFallback := fallback.Authorize(ctx, tc.event, tc.perms...)
		if gotIndexed != tc.want || gotFallback != tc.want {
			t.Fatalf("%s: indexed=%v fallback=%v want=%v", tc.name, gotIndexed, gotFallback, tc.want)
		}
	}
}

func TestAuthorizeIndexUpdatesAfterMutations884(t *testing.T) {
	p := newAuthHotPathPlugin884()
	p.rebuildAuthIndexes()
	ctx := context.Background()
	u := event.Event{Sender: event.User{ID: "u_mutate"}}
	if p.Authorize(ctx, u, "command:weather") {
		t.Fatal("initial miss should deny")
	}
	if err := p.Grant(ctx, "u_mutate", "command:weather"); err != nil {
		t.Fatalf("Grant exact: %v", err)
	}
	if !p.Authorize(ctx, u, "command:weather") {
		t.Fatal("exact grant did not take effect in indexed path")
	}
	if err := p.Grant(ctx, "u_mutate", "command:*"); err != nil {
		t.Fatalf("Grant wildcard: %v", err)
	}
	if !p.Authorize(ctx, u, "command:music") {
		t.Fatal("wildcard grant did not take effect in indexed path")
	}
	if err := p.Revoke(ctx, "u_mutate", "command:*"); err != nil {
		t.Fatalf("Revoke wildcard: %v", err)
	}
	if p.Authorize(ctx, u, "command:music") {
		t.Fatal("revoked wildcard grant still authorized")
	}
	if !p.Authorize(ctx, u, "command:weather") {
		t.Fatal("revoking wildcard must keep exact grant")
	}
	if err := p.Revoke(ctx, "u_mutate", "command:weather"); err != nil {
		t.Fatalf("Revoke exact: %v", err)
	}
	if p.Authorize(ctx, u, "command:weather") {
		t.Fatal("revoked exact grant still authorized")
	}

	sharedUser := event.Event{Sender: event.User{ID: "u_shared"}}
	p.applySharedGrants("u_shared", map[string]bool{"queue:*": true})
	if !p.Authorize(ctx, sharedUser, "queue:job") {
		t.Fatal("shared grant snapshot not reflected in indexed path")
	}
	p.applySharedGrants("u_shared", map[string]bool{})
	if p.Authorize(ctx, sharedUser, "queue:job") {
		t.Fatal("empty shared grant snapshot did not clear indexed path")
	}
}

func TestAuthorizeHotPathZeroAllocs884(t *testing.T) {
	p := newAuthHotPathPlugin884()
	p.rebuildAuthIndexes()
	ctx := context.Background()
	cases := []struct {
		name string
		ev   event.Event
		perm string
	}{
		{"exact", event.Event{Sender: event.User{ID: "u_exact"}}, "command:weather"},
		{"prefix", event.Event{Sender: event.User{ID: "u_wild"}}, "command:music"},
		{"many miss", event.Event{Sender: event.User{ID: "u_many"}}, "command:z"},
		{"deny", event.Event{Sender: event.User{ID: "u_none"}}, "admin"},
	}
	for _, tc := range cases {
		allocs := testing.AllocsPerRun(1000, func() {
			_ = p.Authorize(ctx, tc.ev, tc.perm)
		})
		if allocs != 0 {
			t.Errorf("%s: Authorize allocations = %v, want 0", tc.name, allocs)
		}
	}
}

func TestAuthorizeSkipsIdentityHooksWhenDisabled884(t *testing.T) {
	src, err := os.ReadFile("permission.go")
	if err != nil {
		t.Fatalf("read permission.go: %v", err)
	}
	text := string(src)
	start := strings.Index(text, "func (p *Plugin) Authorize(")
	if start < 0 {
		t.Fatal("Authorize definition not found")
	}
	body := text[start:]
	if end := strings.Index(body, "\n}\n"); end >= 0 {
		body = body[:end]
	}
	guard := strings.Index(body, "if p.resolver != nil || p.subjectStore != nil {")
	if guard < 0 {
		t.Fatal("Authorize must gate identity/shared-subject hooks behind resolver/subjectStore check")
	}
	for _, hook := range []string{"p.subject(", "p.syncSubject(", "p.visibleIDs(", "p.refreshRolesForIDs("} {
		idx := strings.Index(body, hook)
		if idx < 0 || idx < guard {
			t.Fatalf("Authorize hook %s is missing or outside the identity guard", hook)
		}
	}
}

func TestParityPermissionFixturesAligned884(t *testing.T) {
	v1Src, err := os.ReadFile("../../scripts/perf/v1/core/permission/parity_bench_test.go.txt")
	if err != nil {
		t.Fatalf("read v1 fixture: %v", err)
	}
	v1 := string(v1Src)
	if strings.Contains(v1, "Any/User") || strings.Contains(v1, "command.*") {
		t.Fatal("v1 permission fixture contains misaligned Any/User or command.* case")
	}
	for _, want := range []string{
		`GrantPermission("prefix", Permission{Resource: "command:*", Action: "execute"})`,
		`{"Grant/Prefix", "prefix", prefix}`,
		`{"Many/Miss", "many", long}`,
	} {
		if !strings.Contains(v1, want) {
			t.Fatalf("v1 permission fixture missing aligned case %q", want)
		}
	}
	v2Src, err := os.ReadFile("parity_bench_test.go")
	if err != nil {
		t.Fatalf("read v2 fixture: %v", err)
	}
	v2 := string(v2Src)
	for _, want := range []string{
		`"prefix":  {"command:*": true}`,
		`{"Grant/Prefix", benchEvent("prefix", ""), "command:music"}`,
		`{"Many/Miss", benchEvent("many", ""), "command:z"}`,
		`TestParityAuthorizeOutcomes`,
	} {
		if !strings.Contains(v2, want) {
			t.Fatalf("v2 permission fixture missing aligned case %q", want)
		}
	}
}
