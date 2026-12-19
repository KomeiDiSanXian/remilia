// Package loadtest provides an end-to-end load harness for the runtime
// pipeline (source -> spool -> dispatch -> dedup -> ChatRunner -> Engine ->
// effects/outbox -> commit). It is additive tooling/tests only (#640).
package loadtest

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"time"
)

// Backend identifies the persistent adapters used by a scenario.
type Backend string

const (
	// BackendMemory uses in-memory spool and outbox.
	BackendMemory Backend = "memory"
	// BackendWAL uses durable fsync WAL spool with in-memory outbox.
	BackendWAL Backend = "wal"
	// BackendFileOutbox uses in-memory spool with durable file outbox.
	BackendFileOutbox Backend = "fileoutbox"
	// BackendWALFileOutbox uses durable WAL spool and file outbox.
	BackendWALFileOutbox Backend = "wal+fileoutbox"
	// BackendRedis uses Redis Streams spool and Redis outbox; requires REDIS_URL.
	BackendRedis Backend = "redis"
)

// Scenario describes a reproducible load run.
type Scenario struct {
	Name             string  `json:"name"`
	Accounts         int     `json:"accounts"`
	ChatsPerAccount  int     `json:"chats_per_account"`
	EventsPerAccount int     `json:"events_per_account"`
	OfferedPerSecond int     `json:"offered_per_second"` // per account; 0 = burst
	Workers          int     `json:"workers"`
	QueueSize        int     `json:"queue_size"`
	DispatchQueue    int     `json:"dispatch_queue"`
	Backend          Backend `json:"backend"`
	Backlog          bool    `json:"backlog"`
	Seed             uint64  `json:"seed"`
}

// Normalize fills optional defaults without changing required counts/rates.
func (s Scenario) Normalize() Scenario {
	if s.Name == "" {
		s.Name = "custom"
	}
	if s.Workers <= 0 {
		s.Workers = 16
	}
	if s.QueueSize <= 0 {
		s.QueueSize = 64
	}
	if s.Backend == "" {
		s.Backend = BackendMemory
	}
	return s
}

// Validate rejects invalid scenarios with actionable errors.
func (s Scenario) Validate() error {
	if s.Accounts <= 0 {
		return fmt.Errorf("loadtest: accounts must be > 0, got %d", s.Accounts)
	}
	if s.ChatsPerAccount <= 0 {
		return fmt.Errorf("loadtest: chats_per_account must be > 0, got %d", s.ChatsPerAccount)
	}
	if s.EventsPerAccount <= 0 {
		return fmt.Errorf("loadtest: events_per_account must be > 0, got %d", s.EventsPerAccount)
	}
	if s.OfferedPerSecond < 0 {
		return fmt.Errorf("loadtest: offered_per_second must be >= 0, got %d", s.OfferedPerSecond)
	}
	if s.Workers <= 0 {
		return fmt.Errorf("loadtest: workers must be > 0, got %d", s.Workers)
	}
	if s.QueueSize <= 0 {
		return fmt.Errorf("loadtest: queue_size must be > 0, got %d", s.QueueSize)
	}
	if s.DispatchQueue < 0 {
		return fmt.Errorf("loadtest: dispatch_queue must be >= 0, got %d", s.DispatchQueue)
	}
	switch s.Backend {
	case "", BackendMemory, BackendWAL, BackendFileOutbox, BackendWALFileOutbox, BackendRedis:
	default:
		return fmt.Errorf("loadtest: unsupported backend %q", s.Backend)
	}
	return nil
}

// SmokeScenarios is the bounded CI/nightly scenario matrix.
func SmokeScenarios() []Scenario {
	return []Scenario{
		{Name: "single-1chat-memory", Accounts: 1, ChatsPerAccount: 1, EventsPerAccount: 200, Workers: 16, QueueSize: 64, Backend: BackendMemory, Seed: 6401},
		{Name: "single-16chats-wal", Accounts: 1, ChatsPerAccount: 16, EventsPerAccount: 100, Workers: 16, QueueSize: 64, Backend: BackendWAL, Seed: 6402},
		{Name: "high-256chats-memory", Accounts: 1, ChatsPerAccount: 256, EventsPerAccount: 512, Workers: 16, QueueSize: 64, Backend: BackendMemory, Seed: 6403},
		{Name: "multi-4accounts-memory", Accounts: 4, ChatsPerAccount: 16, EventsPerAccount: 128, Workers: 8, QueueSize: 32, Backend: BackendMemory, Seed: 6404},
		{Name: "backlog-recovery-memory", Accounts: 1, ChatsPerAccount: 4, EventsPerAccount: 256, Workers: 4, QueueSize: 4, Backend: BackendMemory, Backlog: true, Seed: 6405},
		{Name: "persistence-fileoutbox", Accounts: 1, ChatsPerAccount: 4, EventsPerAccount: 64, Workers: 4, QueueSize: 16, Backend: BackendFileOutbox, Seed: 6406},
		{Name: "persistence-wal-fileoutbox", Accounts: 1, ChatsPerAccount: 4, EventsPerAccount: 32, Workers: 4, QueueSize: 16, Backend: BackendWALFileOutbox, Seed: 6407},
		{Name: "redis-stream-outbox", Accounts: 1, ChatsPerAccount: 4, EventsPerAccount: 32, Workers: 4, QueueSize: 16, Backend: BackendRedis, Seed: 6408},
	}
}

// MatrixScenarios documents the broader manual matrix; callers can use CLI
// flags to scale rates/backends. It keeps bounded event counts for CI safety.
func MatrixScenarios() []Scenario {
	return []Scenario{
		{Name: "single-1chat-rate100", Accounts: 1, ChatsPerAccount: 1, EventsPerAccount: 200, OfferedPerSecond: 100, Workers: 16, QueueSize: 64, Backend: BackendMemory, Seed: 6411},
		{Name: "single-16chats-rate1000", Accounts: 1, ChatsPerAccount: 16, EventsPerAccount: 500, OfferedPerSecond: 1000, Workers: 16, QueueSize: 64, Backend: BackendMemory, Seed: 6412},
		{Name: "single-256chats-memory", Accounts: 1, ChatsPerAccount: 256, EventsPerAccount: 512, Workers: 16, QueueSize: 64, Backend: BackendMemory, Seed: 6413},
		{Name: "high-1024chats-memory", Accounts: 1, ChatsPerAccount: 1024, EventsPerAccount: 1024, Workers: 16, QueueSize: 64, Backend: BackendMemory, Seed: 6414},
		{Name: "multi-16accounts-memory", Accounts: 16, ChatsPerAccount: 16, EventsPerAccount: 64, Workers: 4, QueueSize: 16, Backend: BackendMemory, Seed: 6415},
		{Name: "backlog-4chats-memory", Accounts: 1, ChatsPerAccount: 4, EventsPerAccount: 400, Workers: 4, QueueSize: 4, Backend: BackendMemory, Backlog: true, Seed: 6416},
		{Name: "persistence-wal-16chats", Accounts: 1, ChatsPerAccount: 16, EventsPerAccount: 100, Workers: 8, QueueSize: 32, Backend: BackendWAL, Seed: 6417},
		{Name: "persistence-fileoutbox", Accounts: 1, ChatsPerAccount: 8, EventsPerAccount: 64, Workers: 8, QueueSize: 32, Backend: BackendFileOutbox, Seed: 6418},
	}
}

type plannedEvent struct {
	account int
	seq     int
	chat    int
	receipt string
}

// planEvents deterministically maps seed/account/seq to chat assignments and
// receipts; the digest lets tests prove reproducible offered loads.
func planEvents(s Scenario) ([]plannedEvent, string) {
	s = s.Normalize()
	events := make([]plannedEvent, 0, s.Accounts*s.EventsPerAccount)
	hash := sha256.New()
	for ai := 0; ai < s.Accounts; ai++ {
		rng := rand.New(rand.NewPCG(s.Seed^uint64(ai+1)*0x9e3779b97f4a7c15, 0x517cc1b727220a95))
		for seq := 0; seq < s.EventsPerAccount; seq++ {
			chat := 0
			if s.ChatsPerAccount > 1 {
				chat = rng.IntN(s.ChatsPerAccount)
			}
			if seq == 0 {
				chat = 0
			}
			if s.Backlog && seq%2 == 0 {
				chat = 0
			}
			receipt := fmt.Sprintf("load-a%d-e%d", ai, seq)
			ev := plannedEvent{account: ai, seq: seq, chat: chat, receipt: receipt}
			events = append(events, ev)
			fmt.Fprintf(hash, "%d:%d:%d:%s\n", ai, seq, chat, receipt)
		}
	}
	return events, hex.EncodeToString(hash.Sum(nil))
}

// Metadata captures the environment alongside benchmark/load results.
type Metadata struct {
	GoVersion  string `json:"go_version"`
	GOOS       string `json:"goos"`
	GOARCH     string `json:"goarch"`
	NumCPU     int    `json:"num_cpu"`
	GOMAXPROCS int    `json:"gomaxprocs"`
	Hostname   string `json:"hostname,omitempty"`
	CPUModel   string `json:"cpu_model,omitempty"`
	Commit     string `json:"commit,omitempty"`
}

// LatencySummary is a millisecond summary of observed samples.
type LatencySummary struct {
	Count  int     `json:"count"`
	MinMs  float64 `json:"min_ms"`
	P50Ms  float64 `json:"p50_ms"`
	P95Ms  float64 `json:"p95_ms"`
	P99Ms  float64 `json:"p99_ms"`
	MaxMs  float64 `json:"max_ms"`
	MeanMs float64 `json:"mean_ms"`
}

// DispatchWaitSummary summarizes runtime spool->dispatch queue wait buckets.
type DispatchWaitSummary struct {
	Count    uint64  `json:"count"`
	SumSecs  float64 `json:"sum_seconds"`
	MeanMs   float64 `json:"mean_ms"`
	P50Ms    float64 `json:"p50_ms"`
	P95Ms    float64 `json:"p95_ms"`
	P99Ms    float64 `json:"p99_ms"`
	QueueAge float64 `json:"queue_age_seconds"`
}

// Report is the machine-readable result for one scenario.
type Report struct {
	SchemaVersion      int                 `json:"schema_version"`
	Scenario           Scenario            `json:"scenario"`
	Metadata           Metadata            `json:"metadata"`
	PlanDigest         string              `json:"plan_digest"`
	StartedAt          time.Time           `json:"started_at"`
	DurationSeconds    float64             `json:"duration_seconds"`
	EventsOffered      int                 `json:"events_offered"`
	EventsHandled      int                 `json:"events_handled"`
	EffectsSent        int                 `json:"effects_sent"`
	ThroughputPerSec   float64             `json:"throughput_per_second"`
	EndToEndLatency    LatencySummary      `json:"end_to_end_latency"`
	DispatchWait       DispatchWaitSummary `json:"dispatch_wait"`
	RecoveryMs         float64             `json:"recovery_ms,omitempty"`
	BacklogPending     int                 `json:"backlog_pending_at_release,omitempty"`
	DrainMs            float64             `json:"drain_ms"`
	RestartVerified    bool                `json:"restart_verified"`
	AllocBytesPerEvent float64             `json:"alloc_bytes_per_event"`
	AllocsPerEvent     float64             `json:"allocs_per_event"`
	HeapAllocBytes     uint64              `json:"heap_alloc_bytes"`
	GoroutinesBefore   int                 `json:"goroutines_before"`
	GoroutinesAfter    int                 `json:"goroutines_after"`
	Skipped            bool                `json:"skipped,omitempty"`
	SkipReason         string              `json:"skip_reason,omitempty"`
	Error              string              `json:"error,omitempty"`
}

// SuiteReport bundles scenario reports with shared metadata.
type SuiteReport struct {
	SchemaVersion int       `json:"schema_version"`
	GeneratedAt   time.Time `json:"generated_at"`
	Metadata      Metadata  `json:"metadata"`
	Reports       []Report  `json:"reports"`
}
