package qos

import (
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
)

func TestClassOf(t *testing.T) {
	cases := []struct {
		name string
		ev   event.Event
		want Class
	}{
		{"interaction", event.Event{Kind: event.KindInteraction}, ClassInteractive},
		{"request", event.Event{Kind: event.KindRequest}, ClassInteractive},
		{"private", event.Event{Kind: event.KindPrivateMessage}, ClassInteractive},
		{"group mention", event.Event{Kind: event.KindGroupMessage, Caps: event.Caps{DirectedAtBot: true}}, ClassInteractive},
		{"group slash", event.Event{Kind: event.KindGroupMessage, Segments: []event.Segment{{Type: event.SegmentText, Text: "  /ban alice"}}}, ClassInteractive},
		{"group bang", event.Event{Kind: event.KindGroupMessage, Segments: []event.Segment{{Type: event.SegmentText, Text: "!ping"}}}, ClassInteractive},
		{"group chat", event.Event{Kind: event.KindGroupMessage, Segments: []event.Segment{{Type: event.SegmentText, Text: "hello"}}}, ClassBulk},
		{"notice", event.Event{Kind: event.KindNotice}, ClassBulk},
		{"reaction", event.Event{Kind: event.KindReaction}, ClassBulk},
		{"unknown", event.Event{}, ClassBulk},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassOf(tc.ev); got != tc.want {
				t.Fatalf("ClassOf = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestConfigNormalizeAndValidate(t *testing.T) {
	cfg := DefaultConfig().Normalize()
	if cfg.Workers != DefaultWorkers || cfg.MaxBatch != DefaultMaxBatch ||
		cfg.DispatchBatch != DefaultDispatchBatch || cfg.ShardIdleTTL != DefaultShardIdleTTL {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if cfg.QuotaEnabled() {
		t.Fatal("quota should be disabled by default")
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("defaults should validate: %v", err)
	}

	bad := []Config{
		func() Config { c := cfg; c.Workers = 5000; return c }(),
		func() Config { c := cfg; c.DefaultWeight = 0; return c }(),
		func() Config { c := cfg; c.Weights = map[string]int{"x": 0}; return c }(),
		func() Config { c := cfg; c.MaxBatch = -1; return c }(),
		func() Config { c := cfg; c.ShardIdleTTL = -time.Second; return c }(),
		func() Config { c := cfg; c.PerSecond = -1; return c }(),
		func() Config { c := cfg; c.Burst = 2; return c }(),
		func() Config { c := cfg; c.DailyQuota = -1; return c }(),
		func() Config { c := cfg; c.DispatchBatch = 0; return c }(),
		func() Config { c := cfg; c.InteractiveWeight = 0; return c }(),
	}
	for i, c := range bad {
		if err := c.Validate(); err == nil {
			t.Fatalf("bad config %d should fail: %+v", i, c)
		}
	}
}

func TestPickTableWeightBound(t *testing.T) {
	p := NewPickTable(4, 1)
	// 两档都持续就绪时，稳态序列是 4 个 interactive + 1 个 bulk。
	var got []NextIndex
	for i := 0; i < 10; i++ {
		idx, ok := p.Next(true, true)
		if !ok {
			t.Fatal("Next should be ok")
		}
		got = append(got, idx)
	}
	want := []NextIndex{NextInteractive, NextInteractive, NextInteractive, NextInteractive, NextBulk}
	for i, idx := range got {
		if idx != want[i%len(want)] {
			t.Fatalf("pick[%d] = %v, want %v (sequence %v)", i, idx, want[i%len(want)], got)
		}
	}
	// bulk 为空时 interactive 不应被信用阻塞。
	if idx, ok := p.Next(true, false); !ok || idx != NextInteractive {
		t.Fatalf("interactive-only pick = %v,%v", idx, ok)
	}
	if _, ok := p.Next(false, false); ok {
		t.Fatal("empty queues should not pick")
	}
}
