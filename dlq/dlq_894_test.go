package dlq

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// 回归 #894：File.Prune 必须使用 Options.Now 注入时钟并按记录数/年龄裁剪，
// 同时保持 writer 内部缓存统计与磁盘一致，且不遗留轮转临时文件。

func assertNoHandlerDLQTemps894(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("leftover temp file after prune/compaction: %s", entry.Name())
		}
	}
}

func TestHandlerDLQFilePruneUsesConfiguredClock894(t *testing.T) {
	ctx := context.Background()
	t.Run("age prune follows configured clock boundaries", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "handler.jsonl")
		now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
		f, err := OpenWithOptions(path, Options{
			Retention: RetentionPolicy{MaxRecords: -1, MaxBytes: -1, MaxAge: -1},
			Now:       func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("OpenWithOptions: %v", err)
		}
		t.Cleanup(func() { _ = f.Close() })
		if err := f.Append(ctx, testEvent("e1"), errors.New("boom")); err != nil {
			t.Fatalf("Append e1: %v", err)
		}

		// 记录时间为 2030 年；30 秒后 1 分钟保留期尚未过期，必须保留。
		now = now.Add(30 * time.Second)
		stats, err := f.Prune(RetentionPolicy{MaxRecords: -1, MaxBytes: -1, MaxAge: time.Minute})
		if err != nil {
			t.Fatalf("Prune within max_age: %v", err)
		}
		if stats.Records != 1 {
			t.Fatalf("records after within-age prune = %d, want 1", stats.Records)
		}

		// 使用注入时钟推进 2 小时后，2030 年记录必须按 max_age=1m 删除；
		// 旧实现传入 nil 时钟读取真实 time.Now，会错误保留该记录。
		now = now.Add(2 * time.Hour)
		stats, err = f.Prune(RetentionPolicy{MaxRecords: -1, MaxBytes: -1, MaxAge: time.Minute})
		if err != nil {
			t.Fatalf("Prune after max_age: %v", err)
		}
		if stats.Records != 0 || stats.Bytes != 0 {
			t.Fatalf("stats after age prune = %+v, want empty file", stats)
		}
		if got, err := f.Stats(); err != nil || got.Records != 0 {
			t.Fatalf("File.Stats after prune = (%+v, %v), want 0 records", got, err)
		}
		if got, err := StatsFile(path); err != nil || got.Records != 0 {
			t.Fatalf("StatsFile after prune = (%+v, %v), want 0 records", got, err)
		}

		// 裁剪后继续写入仍使用同一注入时钟，文件与 writer 状态保持可用。
		if err := f.Append(ctx, testEvent("e2"), errors.New("after-prune")); err != nil {
			t.Fatalf("Append after prune: %v", err)
		}
		records := readRecords(t, path)
		if len(records) != 1 || records[0].Event.ID != "e2" || !records[0].Time.Equal(now) {
			t.Fatalf("records after post-prune append = %+v, want e2 at %s", records, now)
		}
		assertNoHandlerDLQTemps894(t, dir)
	})

	t.Run("zero policy uses open retention and injected clock", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "handler.jsonl")
		now := time.Date(2030, 5, 6, 7, 8, 9, 0, time.UTC)
		f, err := OpenWithOptions(path, Options{
			Retention: RetentionPolicy{MaxRecords: -1, MaxBytes: -1, MaxAge: time.Minute},
			Now:       func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("OpenWithOptions: %v", err)
		}
		t.Cleanup(func() { _ = f.Close() })
		if err := f.Append(ctx, testEvent("zero-a"), errors.New("boom")); err != nil {
			t.Fatalf("Append: %v", err)
		}
		now = now.Add(2 * time.Hour)
		stats, err := f.Prune(RetentionPolicy{})
		if err != nil {
			t.Fatalf("Prune zero policy: %v", err)
		}
		if stats.Records != 0 {
			t.Fatalf("records after zero-policy prune = %d, want 0", stats.Records)
		}
		assertNoHandlerDLQTemps894(t, dir)
	})

	t.Run("negative max age disables age pruning", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "handler.jsonl")
		now := time.Date(2030, 5, 6, 7, 8, 9, 0, time.UTC)
		f, err := OpenWithOptions(path, Options{
			Retention: RetentionPolicy{Disabled: true},
			Now:       func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("OpenWithOptions: %v", err)
		}
		t.Cleanup(func() { _ = f.Close() })
		if err := f.Append(ctx, testEvent("keep"), errors.New("boom")); err != nil {
			t.Fatalf("Append: %v", err)
		}
		now = now.Add(365 * 24 * time.Hour)
		stats, err := f.Prune(RetentionPolicy{MaxRecords: -1, MaxBytes: -1, MaxAge: -1})
		if err != nil {
			t.Fatalf("Prune negative max age: %v", err)
		}
		if stats.Records != 1 {
			t.Fatalf("records after disabled age prune = %d, want 1", stats.Records)
		}
		assertNoHandlerDLQTemps894(t, dir)
	})

	t.Run("repeated prune is idempotent and readable after reopen", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "handler.jsonl")
		now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
		f, err := OpenWithOptions(path, Options{
			Retention: RetentionPolicy{Disabled: true},
			Now:       func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("OpenWithOptions: %v", err)
		}
		for i, id := range []string{"a", "b", "c"} {
			now = now.Add(time.Duration(i) * time.Minute)
			if err := f.Append(ctx, testEvent(id), errors.New("boom")); err != nil {
				t.Fatalf("Append %s: %v", id, err)
			}
		}
		policy := RetentionPolicy{MaxRecords: 1, MaxBytes: -1, MaxAge: -1}
		first, err := f.Prune(policy)
		if err != nil || first.Records != 1 {
			t.Fatalf("first Prune = (%+v, %v), want 1 record", first, err)
		}
		second, err := f.Prune(policy)
		if err != nil || second.Records != 1 || second.Bytes != first.Bytes {
			t.Fatalf("second Prune = (%+v, %v), want idempotent 1 record", second, err)
		}
		records := readRecords(t, path)
		if len(records) != 1 || records[0].Event.ID != "c" {
			t.Fatalf("records after repeated prune = %+v, want only c", records)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		reopened, err := OpenWithOptions(path, Options{Retention: RetentionPolicy{Disabled: true}})
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		t.Cleanup(func() { _ = reopened.Close() })
		if stats, err := reopened.Stats(); err != nil || stats.Records != 1 || stats.TornTail {
			t.Fatalf("reopened Stats = (%+v, %v), want 1 intact record", stats, err)
		}
		assertNoHandlerDLQTemps894(t, dir)
	})
}

func TestHandlerDLQConcurrentAppendAndPrunePreservesValidRecords894(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "handler.jsonl")
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	f, err := OpenWithOptions(path, Options{
		Retention: RetentionPolicy{MaxRecords: 4, MaxBytes: -1, MaxAge: -1},
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("OpenWithOptions: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })

	const workers = 8
	const perWorker = 5
	start := make(chan struct{})
	errCh := make(chan error, workers*(perWorker+1))
	var wg sync.WaitGroup
	for worker := range workers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			<-start
			for i := range perWorker {
				if err := f.Append(ctx, testEvent(fmt.Sprintf("e-%d-%d", worker, i)), errors.New("boom")); err != nil {
					errCh <- fmt.Errorf("worker %d append %d: %w", worker, i, err)
				}
			}
			if worker%2 == 0 {
				if _, err := f.Prune(RetentionPolicy{MaxRecords: 2, MaxBytes: -1, MaxAge: -1}); err != nil {
					errCh <- fmt.Errorf("worker %d prune: %w", worker, err)
				}
			}
		}(worker)
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	stats, err := f.Stats()
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.Records == 0 || stats.Records > 4 || stats.Malformed != 0 || stats.TornTail {
		t.Fatalf("stats after concurrent append/prune = %+v, want 1..4 valid records", stats)
	}
	records := readRecords(t, path)
	if len(records) != stats.Records {
		t.Fatalf("parsed records = %d, stats.Records = %d", len(records), stats.Records)
	}
	for _, rec := range records {
		if rec.Event.ID == "" || rec.Error != "boom" || rec.Time.IsZero() {
			t.Fatalf("invalid record after concurrent append/prune: %+v", rec)
		}
	}
	assertNoHandlerDLQTemps894(t, dir)
}
