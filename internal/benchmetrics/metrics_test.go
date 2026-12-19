package benchmetrics

// 回归/基线 #642：性能审计负载、对等回放与持久化基准的确定性测试。

import (
	"sync"
	"testing"
	"time"
)

func TestSummarizeAndRecorder(t *testing.T) {
	samples := []time.Duration{
		5 * time.Millisecond, 1 * time.Millisecond, 4 * time.Millisecond,
		2 * time.Millisecond, 3 * time.Millisecond,
	}
	summary := Summarize(samples)
	if summary.Count != 5 || summary.Min != time.Millisecond ||
		summary.P50 != 3*time.Millisecond || summary.P95 != 5*time.Millisecond ||
		summary.P99 != 5*time.Millisecond || summary.Max != 5*time.Millisecond ||
		summary.Mean != 3*time.Millisecond {
		t.Fatalf("summary = %+v", summary)
	}
	if samples[0] != 5*time.Millisecond {
		t.Fatal("Summarize mutated input order")
	}
	if empty := Summarize(nil); empty.Count != 0 {
		t.Fatalf("empty summary = %+v", empty)
	}

	var rec Recorder
	var wg sync.WaitGroup
	for worker := range 4 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 25 {
				rec.Add(time.Duration(worker*25+i+1) * time.Microsecond)
			}
		}(worker)
	}
	wg.Wait()
	got := rec.Summary()
	if got.Count != 100 || got.Min != time.Microsecond || got.Max != 100*time.Microsecond {
		t.Fatalf("recorder summary = %+v", got)
	}
	rec.Add(-time.Second)
	if normalized := rec.Summary(); normalized.Min != 0 {
		t.Fatalf("negative sample not clamped: %+v", normalized)
	}
	rec.Reset()
	if got := rec.Summary(); got.Count != 0 {
		t.Fatalf("reset summary = %+v", got)
	}
}
