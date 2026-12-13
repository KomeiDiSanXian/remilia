package identity

import (
	"errors"
	"testing"
)

func TestAccountRefValidate(t *testing.T) {
	valid := AccountRef{Tenant: "default", Platform: "onebot", Account: "10001"}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid ref rejected: %v", err)
	}
	if got, want := valid.Key(), "default/onebot/10001"; got != want {
		t.Fatalf("Key() = %q, want %q", got, want)
	}

	for _, ref := range []AccountRef{
		{Tenant: "", Platform: "onebot", Account: "1"},
		{Tenant: "default", Platform: "", Account: "1"},
		{Tenant: "default", Platform: "onebot", Account: ""},
		{Tenant: "a/b", Platform: "onebot", Account: "1"},
		{Tenant: "a\x00b", Platform: "onebot", Account: "1"},
	} {
		if err := ref.Validate(); !errors.Is(err, ErrInvalidAccountRef) {
			t.Fatalf("ref %+v: expected ErrInvalidAccountRef, got %v", ref, err)
		}
	}
}

func TestParseKey(t *testing.T) {
	ref, err := ParseKey("default/onebot/10001")
	if err != nil {
		t.Fatalf("ParseKey: %v", err)
	}
	if ref.Tenant != "default" || ref.Platform != "onebot" || ref.Account != "10001" {
		t.Fatalf("ParseKey = %+v", ref)
	}
	for _, key := range []string{"", "default", "default/onebot", "default/onebot/", "a/b/c/d", "/onebot/1"} {
		if _, err := ParseKey(key); !errors.Is(err, ErrInvalidAccountRef) {
			t.Fatalf("ParseKey(%q) error = %v, want ErrInvalidAccountRef", key, err)
		}
	}
}

func TestInstanceIDValidate(t *testing.T) {
	if err := InstanceID("node-a").Validate(); err != nil {
		t.Fatalf("valid instance rejected: %v", err)
	}
	if err := InstanceID("  ").Validate(); err == nil {
		t.Fatal("expected empty instance to fail")
	}
}
