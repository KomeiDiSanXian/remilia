package plugin

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

type primitiveProbe struct {
	now  time.Time
	id   string
	roll int
	rnd  float64
}

func probeHost(t *testing.T, primitives clock.Source) primitiveProbe {
	t.Helper()
	var probe primitiveProbe
	reg := NewRegistry()
	err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: Manifest{
				APIVersion: "v2", Name: "probe", Version: "1.0.0",
				Scope: ScopeAccount, Source: SourceBuiltin, Isolation: IsolationInProc,
			},
			Setup: func(pctx *Context) (any, error) {
				if pctx.Clock == nil || pctx.Random == nil || pctx.IDGenerator == nil {
					t.Error("plugin Context primitives are nil")
				}
				probe = primitiveProbe{
					now:  pctx.Now(),
					id:   pctx.NewID("probe"),
					roll: pctx.RandIntN(1000),
					rnd:  pctx.RandFloat64(),
				}
				return struct{}{}, nil
			},
		}
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	host, err := NewHost(HostConfig{
		Scope:      ScopeAccount,
		Account:    &account,
		Registry:   reg,
		Engine:     engine.New(),
		Primitives: primitives,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Prepare(context.Background()); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	t.Cleanup(func() { _ = host.Stop(context.Background()) })
	return probe
}

func TestPluginContextPrimitivesDefaultsAndSeedReproducibility(t *testing.T) {
	def := probeHost(t, clock.Source{})
	if def.now.IsZero() || def.id == "" || def.roll < 0 || def.roll >= 1000 || def.rnd < 0 || def.rnd >= 1 {
		t.Fatalf("default probe = %+v", def)
	}
	fixed := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	makeSource := func(seed uint64) clock.Source {
		src := clock.Deterministic(seed)
		src.Clock = clock.Func(func() time.Time { return fixed })
		return src
	}
	first := probeHost(t, makeSource(7))
	second := probeHost(t, makeSource(7))
	other := probeHost(t, makeSource(8))
	if !first.now.Equal(fixed) || first.id == "" {
		t.Fatalf("first probe = %+v", first)
	}
	if first.id != second.id || first.roll != second.roll || first.rnd != second.rnd {
		t.Fatalf("same seed diverged: %+v != %+v", first, second)
	}
	if first.id == other.id && first.roll == other.roll && first.rnd == other.rnd {
		t.Fatalf("different seed produced same probe: %+v", first)
	}
}

type httpProviderStub struct{ service string }

func (p *httpProviderStub) Client(service string) *http.Client {
	p.service = service
	return &http.Client{}
}

func TestPluginContextHTTPClientInjection(t *testing.T) {
	provider := &httpProviderStub{}
	ctx := &Context{Services: map[string]any{ServiceHTTPClient: provider}}
	if client := ctx.HTTPClient("openai"); client == nil {
		t.Fatal("provider client is nil")
	}
	if provider.service != "openai" {
		t.Fatalf("service = %q", provider.service)
	}
	fnCtx := &Context{Services: map[string]any{ServiceHTTPClient: func(service string) *http.Client {
		if service != "mcp:docs" {
			t.Errorf("service = %q", service)
		}
		return &http.Client{}
	}}}
	if fnCtx.HTTPClient("mcp:docs") == nil {
		t.Fatal("func provider client is nil")
	}
	direct := &http.Client{}
	directCtx := &Context{Services: map[string]any{ServiceHTTPClient: direct}}
	if directCtx.HTTPClient("any") != direct {
		t.Fatal("direct client not returned")
	}
	if (&Context{}).HTTPClient("any") != nil {
		t.Fatal("nil services should return nil client")
	}
}

type auditCaptureSink struct{ records []AuditRecord }

func (s *auditCaptureSink) Audit(rec AuditRecord) error {
	s.records = append(s.records, rec)
	return nil
}

func TestHostAuditUsesInjectedClock(t *testing.T) {
	fixed := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	sink := &auditCaptureSink{}
	reg := NewRegistry()
	err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: Manifest{
				APIVersion: "v2", Name: "auditlog", Version: "1.0.0",
				Scope: ScopeAccount, Source: SourceBuiltin, Isolation: IsolationInProc,
			},
			Setup: func(*Context) (any, error) { return sink, nil },
		}
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	host, err := NewHost(HostConfig{
		Scope: ScopeAccount, Account: &account, Registry: reg, Engine: engine.New(),
		Primitives: clock.Source{Clock: clock.Func(func() time.Time { return fixed })},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Prepare(context.Background()); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	t.Cleanup(func() { _ = host.Stop(context.Background()) })
	host.Audit(AuditRecord{Action: "probe"})
	if len(sink.records) != 1 || !sink.records[0].Time.Equal(fixed) {
		t.Fatalf("audit records = %+v", sink.records)
	}
}
