package app

import (
	"fmt"
	"strings"
	"testing"
)

func TestConfigValidationReservedTenants702(t *testing.T) {
	accounts := []struct {
		tenant, platform, account, listen string
	}{
		{"plugin", "onebot", "10001", "127.0.0.1:18201"},
		{"wasm", "onebot", "10002", "127.0.0.1:18202"},
		{"connector", "onebot", "10003", "127.0.0.1:18203"},
		{"@tenant", "onebot", "10004", "127.0.0.1:18204"},
	}
	var b strings.Builder
	b.WriteString("version: 1\naccounts:\n")
	for _, ac := range accounts {
		fmt.Fprintf(&b, "  - tenant: %q\n    platform: %q\n    account: %q\n    onebot: {mode: reverse, listen: %q, path: \"/\"}\n",
			ac.tenant, ac.platform, ac.account, ac.listen)
	}
	cfg, err := LoadConfig(writeConfigFile(t, b.String()))
	if err != nil {
		t.Fatalf("LoadConfig with resolvable reserved tenant names rejected: %v", err)
	}
	if len(cfg.Accounts) != len(accounts) {
		t.Fatalf("accounts = %d, want %d", len(cfg.Accounts), len(accounts))
	}
	for i, want := range accounts {
		ref := cfg.Accounts[i].AccountRef()
		if ref.Tenant != want.tenant || ref.Key() != want.tenant+"/onebot/"+want.account {
			t.Fatalf("account[%d] ref = %+v (%s), want tenant %q", i, ref, ref.Key(), want.tenant)
		}
	}

	for _, tenant := range []string{"@node", "@cluster"} {
		body := fmt.Sprintf(`version: 1
accounts:
  - tenant: %q
    platform: onebot
    account: "10001"
    onebot: {mode: reverse, listen: "127.0.0.1:18210", path: "/"}
`, tenant)
		_, err := LoadConfig(writeConfigFile(t, body))
		if err == nil {
			t.Fatalf("LoadConfig accepted reserved tenant %q", tenant)
		}
		for _, want := range []string{"account[0]", "identity: invalid account ref", tenant, "reserved", "node/cluster", "choose a different tenant"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("reserved tenant %q error missing %q: %v", tenant, want, err)
			}
		}
	}
}
