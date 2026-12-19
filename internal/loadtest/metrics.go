package loadtest

import (
	"math"
	"slices"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/runtime"
)

// Summarize converts latency samples into a millisecond summary. It does not
// mutate the input slice.
func Summarize(samples []time.Duration) LatencySummary {
	if len(samples) == 0 {
		return LatencySummary{}
	}
	sorted := append([]time.Duration(nil), samples...)
	slices.Sort(sorted)
	var total time.Duration
	for _, sample := range sorted {
		total += sample
	}
	toMs := func(d time.Duration) float64 {
		if d < 0 {
			d = 0
		}
		return float64(d) / float64(time.Millisecond)
	}
	pick := func(p float64) time.Duration {
		index := max(int(math.Ceil(float64(len(sorted))*p))-1, 0)
		if index >= len(sorted) {
			index = len(sorted) - 1
		}
		return sorted[index]
	}
	return LatencySummary{
		Count:  len(sorted),
		MinMs:  toMs(sorted[0]),
		P50Ms:  toMs(pick(0.50)),
		P95Ms:  toMs(pick(0.95)),
		P99Ms:  toMs(pick(0.99)),
		MaxMs:  toMs(sorted[len(sorted)-1]),
		MeanMs: toMs(total / time.Duration(len(sorted))),
	}
}

// SummarizeDispatchWait derives p50/p95/p99 dispatch wait from runtime's
// cumulative Prometheus-style queue wait histogram buckets.
func SummarizeDispatchWait(count uint64, sumSecs float64, buckets []uint64, queueAge float64) DispatchWaitSummary {
	out := DispatchWaitSummary{Count: count, SumSecs: sumSecs, QueueAge: queueAge}
	if count > 0 {
		out.MeanMs = sumSecs * 1000 / float64(count)
	}
	if len(buckets) == 0 {
		return out
	}
	bounds := runtime.QueueWaitBuckets
	percentile := func(p float64) float64 {
		target := uint64(math.Ceil(float64(count) * p))
		for i, bound := range bounds {
			if i >= len(buckets) {
				break
			}
			if buckets[i] >= target {
				return bound * 1000
			}
		}
		if len(bounds) > 0 {
			return bounds[len(bounds)-1] * 1000
		}
		return 0
	}
	out.P50Ms = percentile(0.50)
	out.P95Ms = percentile(0.95)
	out.P99Ms = percentile(0.99)
	return out
}
