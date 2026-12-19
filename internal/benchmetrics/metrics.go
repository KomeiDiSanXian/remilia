// Package benchmetrics provides small benchmark/test helpers for percentile
// latency and backlog drain measurements (#642).
package benchmetrics

import (
	"math"
	"slices"
	"sync"
	"time"
)

// Summary is a duration percentile summary in nanoseconds.
type Summary struct {
	Count int           `json:"count"`
	Min   time.Duration `json:"min_ns"`
	P50   time.Duration `json:"p50_ns"`
	P95   time.Duration `json:"p95_ns"`
	P99   time.Duration `json:"p99_ns"`
	Max   time.Duration `json:"max_ns"`
	Mean  time.Duration `json:"mean_ns"`
}

// Summarize computes percentiles without mutating samples.
func Summarize(samples []time.Duration) Summary {
	if len(samples) == 0 {
		return Summary{}
	}
	sorted := append([]time.Duration(nil), samples...)
	slices.Sort(sorted)
	var total time.Duration
	for _, sample := range sorted {
		total += sample
	}
	pick := func(p float64) time.Duration {
		index := max(int(math.Ceil(float64(len(sorted))*p))-1, 0)
		if index >= len(sorted) {
			index = len(sorted) - 1
		}
		return sorted[index]
	}
	return Summary{
		Count: len(sorted),
		Min:   sorted[0],
		P50:   pick(0.50),
		P95:   pick(0.95),
		P99:   pick(0.99),
		Max:   sorted[len(sorted)-1],
		Mean:  total / time.Duration(len(sorted)),
	}
}

// Recorder collects durations concurrency-safely for Summarize.
type Recorder struct {
	mu      sync.Mutex
	samples []time.Duration
}

// Add appends one duration; negative values are clamped to zero.
func (r *Recorder) Add(d time.Duration) {
	if d < 0 {
		d = 0
	}
	r.mu.Lock()
	r.samples = append(r.samples, d)
	r.mu.Unlock()
}

// Summary returns the summary of recorded samples.
func (r *Recorder) Summary() Summary {
	r.mu.Lock()
	samples := append([]time.Duration(nil), r.samples...)
	r.mu.Unlock()
	return Summarize(samples)
}

// Reset clears recorded samples for benchmark reuse.
func (r *Recorder) Reset() {
	r.mu.Lock()
	r.samples = nil
	r.mu.Unlock()
}
