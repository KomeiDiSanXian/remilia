package engine

import (
	"context"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

type primitiveSample struct {
	now  time.Time
	id   string
	roll int
	rnd  float64
}

func collectSamples(t *testing.T, eng *Engine, count int) []primitiveSample {
	t.Helper()
	var samples []primitiveSample
	eng.OnCommand(event.KindGroupMessage, "roll").ID("test/roll").Handle(func(c *Context) error {
		samples = append(samples, primitiveSample{
			now:  c.Now(),
			id:   c.NewID("evt"),
			roll: c.RandIntN(1000),
			rnd:  c.RandFloat64(),
		})
		return nil
	})
	em := &captureEmitter{}
	ctx := WithEmitter(context.Background(), em)
	for range count {
		if err := eng.Process(ctx, testEvent(event.KindGroupMessage, "/roll")); err != nil {
			t.Fatalf("Process: %v", err)
		}
	}
	return samples
}

func TestEngineContextPrimitivesDefaultToRealImplementations(t *testing.T) {
	eng := New()
	samples := collectSamples(t, eng, 2)
	if len(samples) != 2 {
		t.Fatalf("samples = %d", len(samples))
	}
	for i, sample := range samples {
		if sample.now.IsZero() || sample.id == "" || sample.roll < 0 || sample.roll >= 1000 || sample.rnd < 0 || sample.rnd >= 1 {
			t.Fatalf("sample %d = %+v", i, sample)
		}
	}
	if samples[0].id == samples[1].id {
		t.Fatalf("default ID generator returned duplicate: %q", samples[0].id)
	}
	ctx := NewContext(context.Background(), testEvent(event.KindGroupMessage, "/roll"), nil)
	if ctx.Clock() == nil || ctx.Random() == nil || ctx.IDGenerator() == nil {
		t.Fatal("default Context primitives are nil")
	}
	if ctx.Now().IsZero() || ctx.NewID("x") == "" {
		t.Fatal("default Context convenience methods returned zero values")
	}
}

func TestEngineContextPrimitivesAreSeedReproducible(t *testing.T) {
	fixed := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	build := func(seed uint64) *Engine {
		src := clock.Deterministic(seed)
		src.Clock = clock.Func(func() time.Time { return fixed })
		eng := New()
		eng.SetPrimitives(src)
		return eng
	}
	first := collectSamples(t, build(42), 3)
	second := collectSamples(t, build(42), 3)
	other := collectSamples(t, build(43), 3)
	for i := range first {
		if first[i].now != fixed || !first[i].now.Equal(fixed) {
			t.Fatalf("sample %d now = %v, want %v", i, first[i].now, fixed)
		}
		if first[i].id != second[i].id || first[i].roll != second[i].roll || first[i].rnd != second[i].rnd {
			t.Fatalf("same seed diverged at sample %d: %+v != %+v", i, first[i], second[i])
		}
	}
	if first[0].id == other[0].id && first[0].roll == other[0].roll && first[0].rnd == other[0].rnd {
		t.Fatalf("different seeds produced identical sample: %+v", first[0])
	}
}

func TestEngineSetClockKeepsPrimitivesAndDefaultsRandomIDs(t *testing.T) {
	fixed := time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)
	eng := New()
	eng.SetPrimitives(clock.Source{
		Random:      clock.NewSeededRandom(9),
		IDGenerator: clock.NewSeededIDGenerator(9),
	})
	eng.SetClock(func() time.Time { return fixed })
	samples := collectSamples(t, eng, 2)
	if !samples[0].now.Equal(fixed) || !samples[1].now.Equal(fixed) {
		t.Fatalf("SetClock not applied: %+v", samples)
	}
	if samples[0].id == "" || samples[1].id == "" || samples[0].id == samples[1].id {
		t.Fatalf("SetClock disturbed ID generator: %+v", samples)
	}
}
