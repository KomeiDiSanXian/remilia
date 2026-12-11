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

func TestInstanceIDValidate(t *testing.T) {
	if err := InstanceID("node-a").Validate(); err != nil {
		t.Fatalf("valid instance rejected: %v", err)
	}
	if err := InstanceID("  ").Validate(); err == nil {
		t.Fatal("expected empty instance to fail")
	}
}
