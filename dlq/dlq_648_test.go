package dlq

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHandlerDLQRetentionRotationAgeTornTailAndPrune648(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "handler.jsonl")
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	archiveDir := filepath.Join(dir, "archive")
	f, err := OpenWithOptions(path, Options{
		Retention: RetentionPolicy{MaxRecords: 2, MaxBytes: 1 << 20, MaxAge: 24 * time.Hour, ArchiveDir: archiveDir, MaxArchives: 2},
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"e1", "e2", "e3", "e4"} {
		f.now = func() time.Time { return now.Add(time.Duration(i) * time.Minute) }
		if err := f.Append(ctx, testEvent(id), errors.New("boom-"+id)); err != nil {
			t.Fatalf("Append %s: %v", id, err)
		}
	}
	stats, err := f.Stats()
	if err != nil || stats.Records != 2 || stats.Malformed != 0 {
		t.Fatalf("Stats = (%+v, %v), want 2 records", stats, err)
	}
	records := readRecords(t, path)
	if len(records) != 2 || records[0].Event.ID != "e3" || records[1].Event.ID != "e4" {
		t.Fatalf("records after rotation = %+v, want e3,e4", records)
	}
	archives, err := os.ReadDir(archiveDir)
	if err != nil || len(archives) == 0 {
		t.Fatalf("archives = %v err=%v, want >=1", archives, err)
	}
	// 撕裂尾在下次 Append 时修复，不污染新行。
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(raw, []byte(`{"time":"2026-01-01`)...), 0o600); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenWithOptions(path, Options{Retention: RetentionPolicy{MaxRecords: 2, MaxBytes: 1 << 20, MaxAge: -1}, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	reopened.now = func() time.Time { return now.Add(10 * time.Minute) }
	if err := reopened.Append(ctx, testEvent("e5"), errors.New("after-torn")); err != nil {
		t.Fatalf("Append after torn tail: %v", err)
	}
	records = readRecords(t, path)
	if len(records) != 2 || records[len(records)-1].Event.ID != "e5" {
		t.Fatalf("records after torn-tail repair = %+v", records)
	}
	if strings.Contains(string(mustReadFile(t, path)), `{"time":"2026-01-01`) {
		t.Fatal("torn tail not removed")
	}
	// Prune 按年龄清空过期记录并保留文件有效。
	if _, err := PruneFile(path, RetentionPolicy{MaxRecords: 10, MaxBytes: -1, MaxAge: time.Minute}, func() time.Time { return now.Add(48 * time.Hour) }); err != nil {
		t.Fatal(err)
	}
	if stats, err := StatsFile(path); err != nil || stats.Records != 0 {
		t.Fatalf("Stats after age prune = (%+v, %v), want 0", stats, err)
	}
}

func TestHandlerDLQDisabledPolicyAndConcurrentAppend648(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "handler.jsonl")
	f, err := OpenWithOptions(path, Options{Retention: RetentionPolicy{Disabled: true}})
	if err != nil {
		t.Fatal(err)
	}
	var wg syncGroup
	start := make(chan struct{})
	for range 8 {
		wg.Go(func() {
			<-start
			for range 5 {
				_ = f.Append(ctx, testEvent("c"), errors.New("boom"))
			}
		})
	}
	close(start)
	wg.Wait()
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if stats, err := StatsFile(path); err != nil || stats.Records != 40 {
		t.Fatalf("disabled policy stats = (%+v, %v), want 40 preserved records", stats, err)
	}
	// 显式禁用策略仍然可以手工 prune 成有界策略。
	if _, err := PruneFile(path, RetentionPolicy{MaxRecords: 5, MaxBytes: -1, MaxAge: -1}, nil); err != nil {
		t.Fatal(err)
	}
	if stats, err := StatsFile(path); err != nil || stats.Records != 5 {
		t.Fatalf("manual prune stats = (%+v, %v), want 5", stats, err)
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// syncGroup avoids importing sync just for WaitGroup method wrappers in this file.
type syncGroup struct {
	done chan struct{}
	n    int
}

func (g *syncGroup) Go(fn func()) {
	if g.done == nil {
		g.done = make(chan struct{}, 64)
	}
	g.n++
	go func() {
		defer func() { g.done <- struct{}{} }()
		fn()
	}()
}

func (g *syncGroup) Wait() {
	for i := 0; i < g.n; i++ {
		<-g.done
	}
}
