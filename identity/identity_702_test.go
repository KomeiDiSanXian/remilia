package identity

import (
	"errors"
	"strings"
	"testing"
)

func TestAccountRefAcceptsResolvableTenantsAndRejectsReservedScopeRoots702(t *testing.T) {
	for _, ref := range []AccountRef{
		{Tenant: "default", Platform: "onebot", Account: "10001"},
		{Tenant: "plugin", Platform: "onebot", Account: "10001"},
		{Tenant: "wasm", Platform: "onebot", Account: "10001"},
		{Tenant: "connector", Platform: "onebot", Account: "10001"},
		{Tenant: "@tenant", Platform: "onebot", Account: "10001"},
	} {
		if err := ref.Validate(); err != nil {
			t.Fatalf("AccountRef%+v.Validate() = %v, want nil", ref, err)
		}
		parsed, err := ParseKey(ref.Key())
		if err != nil || parsed != ref {
			t.Fatalf("ParseKey(%q) = (%+v, %v), want %+v", ref.Key(), parsed, err, ref)
		}
	}
	for _, tenant := range []string{"@node", "@cluster"} {
		ref := AccountRef{Tenant: tenant, Platform: "onebot", Account: "10001"}
		err := ref.Validate()
		if !errors.Is(err, ErrInvalidAccountRef) {
			t.Fatalf("reserved tenant %q Validate err = %v, want ErrInvalidAccountRef", tenant, err)
		}
		if !strings.Contains(err.Error(), tenant) || !strings.Contains(err.Error(), "reserved") ||
			!strings.Contains(err.Error(), "choose a different tenant") {
			t.Fatalf("reserved tenant %q error is not actionable: %v", tenant, err)
		}
		if _, err := ParseKey(tenant + "/onebot/10001"); !errors.Is(err, ErrInvalidAccountRef) {
			t.Fatalf("ParseKey with reserved tenant %q err = %v, want ErrInvalidAccountRef", tenant, err)
		}
		if err := ValidateTenant(tenant); !errors.Is(err, ErrInvalidTenant) {
			t.Fatalf("ValidateTenant(%q) err = %v, want ErrInvalidTenant", tenant, err)
		} else if !strings.Contains(err.Error(), "reserved") || !strings.Contains(err.Error(), tenant) {
			t.Fatalf("ValidateTenant(%q) error is not actionable: %v", tenant, err)
		}
	}
	for _, tenant := range []string{"default", "plugin", "wasm", "connector", "@tenant"} {
		if err := ValidateTenant(tenant); err != nil {
			t.Fatalf("ValidateTenant(%q) = %v, want nil", tenant, err)
		}
	}
	for _, tenant := range []string{"", " ", "a/b", "a\x00b"} {
		if err := ValidateTenant(tenant); !errors.Is(err, ErrInvalidTenant) {
			t.Fatalf("ValidateTenant(%q) err = %v, want ErrInvalidTenant", tenant, err)
		}
	}
}
