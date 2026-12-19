package plugin

import (
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

type statsProviderStub struct {
	stats Stats
}

func (s statsProviderStub) PluginStats() Stats { return s.stats }

func TestHostPluginStatsFiltersSortsAndFillsAccount(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	other := identity.AccountRef{Tenant: "t2", Platform: "p2", Account: "a2"}
	host := &Host{
		cfg: HostConfig{Account: &account},
		instances: map[string]any{
			"zeta":     statsProviderStub{stats: Stats{Healthy: true, State: "ready", Metrics: map[string]float64{"kb_documents": 2}}},
			"alpha":    statsProviderStub{stats: Stats{Healthy: false, State: "degraded"}},
			"plain":    struct{}{},
			"other":    statsProviderStub{stats: Stats{Healthy: true, Account: other}},
			"unloaded": nil,
		},
	}
	got := host.PluginStats()
	if len(got) != 3 {
		t.Fatalf("PluginStats = %+v, want 3 entries", got)
	}
	if got[0].Plugin != "alpha" || got[1].Plugin != "other" || got[2].Plugin != "zeta" {
		t.Fatalf("PluginStats order = %q,%q,%q", got[0].Plugin, got[1].Plugin, got[2].Plugin)
	}
	if got[0].Account != account || got[0].State != "degraded" || got[0].Healthy {
		t.Fatalf("alpha stats = %+v", got[0])
	}
	if got[1].Account != other {
		t.Fatalf("other account overwritten: %+v", got[1].Account)
	}
	if got[2].Account != account || !got[2].Healthy || got[2].Metrics["kb_documents"] != 2 {
		t.Fatalf("zeta stats = %+v", got[2])
	}
	var nilHost *Host
	if nilHost.PluginStats() != nil {
		t.Fatal("nil host PluginStats should be nil")
	}
	if (&Host{}).PluginStats() != nil {
		t.Fatal("empty host PluginStats should be nil")
	}
}
