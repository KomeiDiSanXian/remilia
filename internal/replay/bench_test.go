package replay

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// BenchmarkDeterministicLargeHistoryReplay 测量确定性回放 1000 条历史事件的
// 吞吐与内存分配（负载 1000 条事件、单并发、测量 Run 端到端；不含 WAL I/O，
// 历史源为内存 fixture，外部调用为切面内零网络）。
func BenchmarkDeterministicLargeHistoryReplay(b *testing.B) {
	const events = 1000
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	deliveries := make([]transport.Delivery, 0, events)
	for i := range events {
		deliveries = append(deliveries, transport.Delivery{
			Receipt:    transport.Receipt("r-" + itoaBench(i)),
			Seq:        uint64(i + 1),
			Raw:        transport.RawEvent{Payload: []byte("/ping")},
			ReceivedAt: start.Add(time.Duration(i) * time.Second),
		})
	}
	reg := plugin.NewRegistry()
	if err := reg.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2", Name: "benchping", Version: "1.0.0",
				Scope: plugin.ScopeAccount, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
			},
			Setup: func(pctx *plugin.Context) (any, error) {
				pctx.Engine.OnCommand(event.KindGroupMessage, "ping").ID("bench/ping").Handle(func(c *engine.Context) error {
					return c.Reply(event.Segment{Type: event.SegmentText, Text: "pong"})
				})
				return struct{}{}, nil
			},
		}
	}); err != nil {
		b.Fatalf("Register: %v", err)
	}
	cfg := &app.Config{
		Version: 1,
		HA: app.HAConfig{
			Mode: "process", Profile: "standard",
			Lease:  app.LeaseConfig{Backend: "memory"},
			Spool:  app.SpoolConfig{Backend: "wal"},
			Outbox: app.OutboxConfig{Backend: "file"},
		},
		State:    app.StateConfig{Backend: "memory"},
		Accounts: []app.AccountConfig{{Tenant: "default", Platform: "terminal", Account: "local"}},
	}
	opts := Options{
		Config:        cfg,
		Account:       cfg.Accounts[0],
		Deps:          app.Deps{Registry: reg, Logger: slog.Default()},
		Codec:         testCodec{},
		Historian:     testHistorian(deliveries),
		Deterministic: true,
		Seed:          42,
		VirtualStart:  start,
		VirtualEnd:    start.Add(events * time.Second),
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		report, err := Run(context.Background(), opts)
		if err != nil {
			b.Fatalf("Run: %v", err)
		}
		if report.Summary.Events != events {
			b.Fatalf("events = %d", report.Summary.Events)
		}
	}
}

func itoaBench(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
