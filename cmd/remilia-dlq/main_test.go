package main

import "testing"

func TestParseAccount(t *testing.T) {
	ref, err := parseAccount("default/onebot/10001")
	if err != nil {
		t.Fatalf("parseAccount: %v", err)
	}
	if ref.Key() != "default/onebot/10001" {
		t.Fatalf("ref = %+v", ref)
	}
	if _, err := parseAccount("bad"); err == nil {
		t.Fatal("expected invalid account to fail")
	}
}
