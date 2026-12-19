package fsm

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

func benchFSMManager(b *testing.B) (*Manager, *sqlitestore.Store) {
	b.Helper()
	sqlite, err := sqlitestore.Open(sqlitestore.Config{Path: filepath.Join(b.TempDir(), "fsm.db")})
	if err != nil {
		b.Fatalf("sqlitestore.Open: %v", err)
	}
	b.Cleanup(func() { _ = sqlite.Close() })
	m := New(sqlite)
	if err := m.Register(Definition{
		Name:    "form",
		Initial: "start",
		Handler: func(*engine.Context, *Session) error { return nil },
	}); err != nil {
		b.Fatalf("Register: %v", err)
	}
	return m, sqlite
}

func benchFSMContext(worker int) *engine.Context {
	ev := event.Event{
		Kind:   event.KindGroupMessage,
		Chat:   event.Chat{ID: fmt.Sprintf("chat-%d", worker)},
		Sender: event.User{ID: fmt.Sprintf("user-%d", worker)},
	}
	return engine.NewContext(context.Background(), ev, nil)
}

// BenchmarkFSMSQLiteSave measures the FSM Save path (session JSON encode +
// state CAS + TTL refresh over SQLite) on one goroutine with pre-created
// session; ns/op/allocs and b.TempDir isolation.
func BenchmarkFSMSQLiteSave(b *testing.B) {
	ctx := context.Background()
	m, _ := benchFSMManager(b)
	c := benchFSMContext(0)
	s, err := m.Begin(ctx, c, "form")
	if err != nil {
		b.Fatalf("Begin: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.Set("n", i)
		s.Data["note"] = "benchmark-session-payload"
		if err := m.Save(ctx, s); err != nil {
			b.Fatalf("Save: %v", err)
		}
	}
}

// BenchmarkFSMSQLiteSaveConcurrent measures 16 concurrent goroutines saving
// distinct FSM sessions against one SQLite store (single connection); total
// b.N Save operations; setup outside timer.
func BenchmarkFSMSQLiteSaveConcurrent(b *testing.B) {
	ctx := context.Background()
	m, _ := benchFSMManager(b)
	const workers = 16
	sessions := make([]*Session, workers)
	for i := range workers {
		s, err := m.Begin(ctx, benchFSMContext(i), "form")
		if err != nil {
			b.Fatalf("Begin %d: %v", i, err)
		}
		sessions[i] = s
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	b.ReportAllocs()
	b.ResetTimer()
	for worker := range workers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			s := sessions[worker]
			for {
				i := int(next.Add(1) - 1)
				if i >= b.N {
					return
				}
				s.Set("n", i)
				if err := m.Save(ctx, s); err != nil {
					select {
					case errCh <- err:
					default:
					}
					return
				}
			}
		}(worker)
	}
	wg.Wait()
	b.StopTimer()
	select {
	case err := <-errCh:
		b.Fatalf("concurrent Save: %v", err)
	default:
	}
	b.ReportMetric(float64(workers), "workers")
}
