package loadtest

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	goruntime "runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/fileoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/effect/redisoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	remruntime "github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/spool/redisstream"
	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// Options controls harness resource locations. Zero values are safe.
type Options struct {
	// TempRoot is the parent directory for per-run temporary data (tests pass
	// t.TempDir()); empty uses os.MkdirTemp.
	TempRoot string
	// RedisURL overrides REDIS_URL for redis backend scenarios.
	RedisURL string
	// Timeout bounds the entire scenario; <=0 uses a generous 60s default.
	Timeout time.Duration
	// Commit overrides build-info/env commit metadata (CLI passes git HEAD).
	Commit string
}

const latencyPayloadSize = 24

type loadCodec struct{ ref identity.AccountRef }

func (c loadCodec) Decode(d transport.Delivery) (event.Event, error) {
	if len(d.Raw.Payload) < latencyPayloadSize {
		return event.Event{}, fmt.Errorf("loadtest: short payload %d", len(d.Raw.Payload))
	}
	chatIdx := binary.BigEndian.Uint64(d.Raw.Payload[0:8])
	seq := binary.BigEndian.Uint64(d.Raw.Payload[8:16])
	offerNs := int64(binary.BigEndian.Uint64(d.Raw.Payload[16:24]))
	offer := time.Unix(0, offerNs)
	received := d.ReceivedAt
	if received.IsZero() {
		received = offer
	}
	return event.Event{
		ID:         string(d.Receipt),
		DedupKey:   string(d.Receipt),
		NativeID:   string(d.Receipt),
		Kind:       event.KindGroupMessage,
		Tenant:     c.ref.Tenant,
		Platform:   c.ref.Platform,
		Account:    c.ref.Account,
		Chat:       event.Chat{ID: fmt.Sprintf("chat-%d", chatIdx)},
		Sender:     event.User{ID: "load-user"},
		Seq:        seq,
		OccurredAt: offer,
		ReceivedAt: received,
		Segments:   []event.Segment{{Type: event.SegmentText, Text: "/ping"}},
	}, nil
}

func (c loadCodec) Encode(effect.Effect) (transport.RawCommand, error) {
	return transport.RawCommand{Account: c.ref, ChatID: "chat-0"}, nil
}

type accountRecorder struct {
	expected int64
	handled  atomic.Int64
	done     chan struct{}
	doneOnce sync.Once

	backlogStarted chan struct{}
	startedOnce    sync.Once

	mu        sync.Mutex
	latencies []time.Duration
}

func newAccountRecorder(expected int) *accountRecorder {
	return &accountRecorder{
		expected:       int64(expected),
		done:           make(chan struct{}),
		backlogStarted: make(chan struct{}),
	}
}

func (r *accountRecorder) observe(ev event.Event) {
	if ev.OccurredAt.IsZero() {
		return
	}
	latency := max(time.Since(ev.OccurredAt), 0)
	r.mu.Lock()
	r.latencies = append(r.latencies, latency)
	r.mu.Unlock()
}

func (r *accountRecorder) markBacklogStarted() {
	r.startedOnce.Do(func() { close(r.backlogStarted) })
}

func (r *accountRecorder) markDone() {
	if r.handled.Add(1) == r.expected {
		r.doneOnce.Do(func() { close(r.done) })
	}
}

func (r *accountRecorder) samples() []time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]time.Duration(nil), r.latencies...)
}

type accountResources struct {
	ref         identity.AccountRef
	source      *syntheticSource
	spool       spool.Spool
	outbox      effect.Outbox
	spoolCloser func() error
	recorder    *accountRecorder
	engine      *engine.Engine
	walDir      string
	outboxDir   string
	rt          *remruntime.Runtime
}

type persistentCheck struct {
	walDir    string
	outboxDir string
}

func (p persistentCheck) verify(ctx context.Context) (bool, error) {
	checked := false
	if p.walDir != "" {
		checked = true
		w, err := wal.Open(p.walDir)
		if err != nil {
			return false, fmt.Errorf("loadtest: reopen WAL: %w", err)
		}
		stats := w.Stats()
		closeErr := w.Close()
		if stats.Pending != 0 {
			return false, fmt.Errorf("loadtest: WAL reopened with pending=%d", stats.Pending)
		}
		if closeErr != nil {
			return false, closeErr
		}
	}
	if p.outboxDir != "" {
		checked = true
		o, err := fileoutbox.Open(ctx, fileoutbox.Config{
			Dir:  p.outboxDir,
			Send: func(context.Context, effect.Effect) error { return nil },
		})
		if err != nil {
			return false, fmt.Errorf("loadtest: reopen fileoutbox: %w", err)
		}
		pending := o.Pending()
		closeErr := o.Close(ctx)
		if pending != 0 {
			return false, fmt.Errorf("loadtest: fileoutbox reopened with pending=%d", pending)
		}
		if closeErr != nil {
			return false, closeErr
		}
	}
	return checked, nil
}

func collectMetadata(commitOverride string) Metadata {
	hostname, _ := os.Hostname()
	cpu := os.Getenv("PROCESSOR_IDENTIFIER")
	if cpu == "" {
		if data, err := os.ReadFile("/proc/cpuinfo"); err == nil {
			for line := range strings.SplitSeq(string(data), "\n") {
				if strings.HasPrefix(line, "model name") {
					if _, value, ok := strings.Cut(line, ":"); ok {
						cpu = strings.TrimSpace(value)
					}
					break
				}
			}
		}
	}
	commit := commitOverride
	if commit == "" {
		commit = os.Getenv("GITHUB_SHA")
	}
	if commit == "" {
		commit = os.Getenv("REMILIA_COMMIT")
	}
	if commit == "" {
		if info, ok := debug.ReadBuildInfo(); ok {
			for _, setting := range info.Settings {
				if setting.Key == "vcs.revision" {
					commit = setting.Value
					break
				}
			}
		}
	}
	return Metadata{
		GoVersion:  goruntime.Version(),
		GOOS:       goruntime.GOOS,
		GOARCH:     goruntime.GOARCH,
		NumCPU:     goruntime.NumCPU(),
		GOMAXPROCS: goruntime.GOMAXPROCS(0),
		Hostname:   hostname,
		CPUModel:   cpu,
		Commit:     commit,
	}
}

func waitFor(ctx context.Context, timeout time.Duration, what string, cond func() bool) error {
	if cond() {
		return nil
	}
	deadline, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-deadline.Done():
			return fmt.Errorf("loadtest: timeout waiting for %s: %w", what, deadline.Err())
		case <-ticker.C:
			if cond() {
				return nil
			}
		}
	}
}

// Run executes a scenario with default options.
func Run(ctx context.Context, scenario Scenario) (Report, error) {
	return RunWithOptions(ctx, scenario, Options{})
}

// RunWithOptions executes one scenario end-to-end through real Runtime,
// AccountManager, ChatRunner, Engine, spool and outbox adapters.
func RunWithOptions(parentCtx context.Context, scenario Scenario, opts Options) (report Report, retErr error) {
	scenario = scenario.Normalize()
	if err := scenario.Validate(); err != nil {
		return report, err
	}
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	plan, digest := planEvents(scenario)
	meta := collectMetadata(opts.Commit)
	startedAt := time.Now().UTC()
	report = Report{
		SchemaVersion: 1,
		Scenario:      scenario,
		Metadata:      meta,
		PlanDigest:    digest,
		StartedAt:     startedAt,
		EventsOffered: len(plan),
	}

	if scenario.Backend == BackendRedis {
		redisURL := opts.RedisURL
		if redisURL == "" {
			redisURL = os.Getenv("REDIS_URL")
		}
		if redisURL == "" {
			report.Skipped = true
			report.SkipReason = "REDIS_URL not set; redis backend scenario skipped (configure Redis service to run)"
			return report, nil
		}
	}

	var baseDir string
	if opts.TempRoot != "" {
		dir, err := os.MkdirTemp(opts.TempRoot, "remilia-load-")
		if err != nil {
			return report, fmt.Errorf("loadtest: temp dir: %w", err)
		}
		baseDir = dir
	} else {
		dir, err := os.MkdirTemp("", "remilia-load-*")
		if err != nil {
			return report, fmt.Errorf("loadtest: temp dir: %w", err)
		}
		baseDir = dir
	}
	defer func() {
		_ = os.RemoveAll(baseDir)
	}()

	var redisClient *redis.Client
	var redisURL string
	if scenario.Backend == BackendRedis {
		redisURL = opts.RedisURL
		if redisURL == "" {
			redisURL = os.Getenv("REDIS_URL")
		}
		opt, err := redis.ParseURL(redisURL)
		if err != nil {
			return report, fmt.Errorf("loadtest: parse REDIS_URL: %w", err)
		}
		redisClient = redis.NewClient(opt)
		pingCtx, pingCancel := context.WithTimeout(ctx, 5*time.Second)
		err = redisClient.Ping(pingCtx).Err()
		pingCancel()
		if err != nil {
			_ = redisClient.Close()
			return report, fmt.Errorf("loadtest: ping Redis: %w", err)
		}
	}
	suffix := fmt.Sprintf("%d-%s", os.Getpid(), strings.ToLower(rand.Text()[:10]))
	refs := make([]identity.AccountRef, scenario.Accounts)
	resources := make(map[string]*accountResources, scenario.Accounts)
	for i := range scenario.Accounts {
		refs[i] = identity.AccountRef{
			Tenant:   "load",
			Platform: "synthetic",
			Account:  fmt.Sprintf("acct-%d-%s", i, suffix),
		}
	}

	var effectsSent atomic.Int64
	sendEffect := func(context.Context, effect.Effect) error {
		effectsSent.Add(1)
		return nil
	}
	gate := make(chan struct{})
	var gateOnce sync.Once
	releaseGate := func() { gateOnce.Do(func() { close(gate) }) }
	defer releaseGate()

	persistentChecks := make([]persistentCheck, 0, scenario.Accounts)
	for ai := range scenario.Accounts {
		ref := refs[ai]
		rec := newAccountRecorder(scenario.EventsPerAccount)
		src := newSyntheticSource(ref, scenario.EventsPerAccount+16)
		eng := engine.New()
		eng.OnCommand(event.KindGroupMessage, "ping").ID("loadtest/ping").Handle(func(c *engine.Context) error {
			ev := c.Event()
			rec.observe(ev)
			if scenario.Backlog && ev.Chat.ID == "chat-0" {
				rec.markBacklogStarted()
				<-gate
			}
			if err := c.Reply(event.Segment{Type: event.SegmentText, Text: "pong"}); err != nil {
				return err
			}
			rec.markDone()
			return nil
		})
		rs := &accountResources{ref: ref, source: src, recorder: rec, engine: eng}

		useWAL := scenario.Backend == BackendWAL || scenario.Backend == BackendWALFileOutbox
		useFileOutbox := scenario.Backend == BackendFileOutbox || scenario.Backend == BackendWALFileOutbox
		useRedis := scenario.Backend == BackendRedis
		switch {
		case useWAL:
			dir := fmt.Sprintf("%s/wal-%d", baseDir, ai)
			w, err := wal.Open(dir)
			if err != nil {
				report.Error = err.Error()
				return report, fmt.Errorf("loadtest: open WAL: %w", err)
			}
			rs.spool = w
			rs.spoolCloser = w.Close
			rs.walDir = dir
		case useRedis:
			s, err := redisstream.Open(ctx, redisstream.Config{
				Account: ref,
				Client:  redisClient,
			})
			if err != nil {
				report.Error = err.Error()
				return report, fmt.Errorf("loadtest: open redis stream: %w", err)
			}
			rs.spool = s
			rs.spoolCloser = s.Close
		default:
			rs.spool = spool.NewMemory()
		}

		outboxCapacity := max(1024, scenario.EventsPerAccount)
		switch {
		case useFileOutbox:
			dir := fmt.Sprintf("%s/outbox-%d", baseDir, ai)
			o, err := fileoutbox.Open(ctx, fileoutbox.Config{
				Dir:       dir,
				Workers:   max(1, min(4, scenario.Workers)),
				QueueSize: outboxCapacity,
				Send:      sendEffect,
			})
			if err != nil {
				report.Error = err.Error()
				return report, fmt.Errorf("loadtest: open fileoutbox: %w", err)
			}
			rs.outbox = o
			rs.outboxDir = dir
		case useRedis:
			o, err := redisoutbox.Open(ctx, redisoutbox.Config{
				Account:        ref,
				Client:         redisClient,
				Workers:        max(1, min(4, scenario.Workers)),
				PollInterval:   5 * time.Millisecond,
				ShardQueueSize: int64(outboxCapacity),
				SendTimeout:    5 * time.Second,
				Send:           sendEffect,
			})
			if err != nil {
				report.Error = err.Error()
				return report, fmt.Errorf("loadtest: open redis outbox: %w", err)
			}
			rs.outbox = o
		default:
			o, err := effect.NewMemoryOutbox(ctx, effect.OutboxConfig{
				Workers:   max(1, min(4, scenario.Workers)),
				QueueSize: outboxCapacity,
				Send:      sendEffect,
			})
			if err != nil {
				report.Error = err.Error()
				return report, fmt.Errorf("loadtest: open memory outbox: %w", err)
			}
			rs.outbox = o
		}
		resources[ref.Key()] = rs
		if rs.walDir != "" || rs.outboxDir != "" {
			persistentChecks = append(persistentChecks, persistentCheck{walDir: rs.walDir, outboxDir: rs.outboxDir})
		}
	}

	// Cleanup guarantees resources are stopped and temp/redis state removed even
	// on early errors.
	drained := false
	closedSpools := false
	cleanupRedis := func() {
		if redisClient == nil {
			return
		}
		cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelCleanup()
		for _, ref := range refs {
			pattern := "{a:" + ref.Key() + "}:*"
			iter := redisClient.Scan(cleanupCtx, 0, pattern, 256).Iterator()
			var keys []string
			for key := range iter.Vals(cleanupCtx) {
				keys = append(keys, key)
			}
			if len(keys) > 0 {
				_ = redisClient.Del(cleanupCtx, keys...).Err()
			}
		}
		_ = redisClient.Close()
	}
	closeSpools := func() {
		if closedSpools {
			return
		}
		closedSpools = true
		for _, rs := range resources {
			if rs.spoolCloser != nil {
				_ = rs.spoolCloser()
			}
		}
	}
	var manager *remruntime.AccountManager
	defer func() {
		if manager != nil && !drained {
			stopCtx, cancelStop := context.WithTimeout(context.Background(), 5*time.Second)
			_ = manager.Stop(stopCtx)
			cancelStop()
		}
		closeSpools()
		cleanupRedis()
	}()

	leases := lease.NewMemory()
	defer leases.Close()
	factory := func(ref identity.AccountRef) (*remruntime.Runtime, error) {
		rs := resources[ref.Key()]
		if rs == nil {
			return nil, fmt.Errorf("loadtest: unknown account %s", ref.Key())
		}
		dispatchQueue := scenario.DispatchQueue
		if dispatchQueue <= 0 {
			dispatchQueue = scenario.EventsPerAccount + 64
		} else {
			dispatchQueue = max(dispatchQueue, scenario.EventsPerAccount+64)
		}
		rt, err := remruntime.New(remruntime.Config{
			Account:           ref,
			Sources:           []transport.Source{rs.source},
			Codec:             loadCodec{ref: ref},
			Spool:             rs.spool,
			Outbox:            rs.outbox,
			CloseOutbox:       true,
			Handler:           rs.engine,
			Dedup:             state.NewMemoryDedup(),
			Epoch:             1,
			ChatWorkers:       scenario.Workers,
			ChatQueueSize:     scenario.QueueSize,
			DispatchQueueSize: dispatchQueue,
			ChatBatch:         32,
		})
		if err != nil {
			return nil, err
		}
		rs.rt = rt
		return rt, nil
	}
	var err error
	manager, err = remruntime.NewAccountManager(remruntime.ManagerConfig{
		Leases:        leases,
		LeaseTTL:      time.Minute,
		RenewInterval: 30 * time.Second,
		NewRuntime:    factory,
	})
	if err != nil {
		report.Error = err.Error()
		return report, fmt.Errorf("loadtest: NewAccountManager: %w", err)
	}
	if err := manager.Start(ctx, refs); err != nil {
		report.Error = err.Error()
		return report, fmt.Errorf("loadtest: manager start: %w", err)
	}

	// Capture baseline goroutines/memory after startup.
	goruntime.GC()
	var memBefore goruntime.MemStats
	goruntime.ReadMemStats(&memBefore)
	goroutinesBefore := goruntime.NumGoroutine()
	report.GoroutinesBefore = goroutinesBefore

	// Feed synthetic deliveries. The plan is deterministic; timestamps/rate
	// pacing are wall-clock by design.
	loadStart := time.Now()
	offerErrCh := make(chan error, scenario.Accounts)
	var offerWG sync.WaitGroup
	rate := scenario.OfferedPerSecond
	var interval time.Duration
	if rate > 0 {
		interval = time.Second / time.Duration(rate)
		if interval <= 0 {
			interval = time.Nanosecond
		}
	}
	for ai := range scenario.Accounts {
		rs := resources[refs[ai].Key()]
		accountEvents := make([]plannedEvent, 0, scenario.EventsPerAccount)
		for _, ev := range plan {
			if ev.account == ai {
				accountEvents = append(accountEvents, ev)
			}
		}
		offerWG.Add(1)
		go func(rs *accountResources, events []plannedEvent) {
			defer offerWG.Done()
			var ticker *time.Ticker
			if interval > 0 {
				ticker = time.NewTicker(interval)
				defer ticker.Stop()
			}
			for i, ev := range events {
				if i > 0 && ticker != nil {
					select {
					case <-ctx.Done():
						offerErrCh <- ctx.Err()
						return
					case <-ticker.C:
					}
				}
				offer := time.Now()
				var payload [latencyPayloadSize]byte
				binary.BigEndian.PutUint64(payload[0:8], uint64(ev.chat))
				binary.BigEndian.PutUint64(payload[8:16], uint64(ev.seq))
				binary.BigEndian.PutUint64(payload[16:24], uint64(offer.UnixNano()))
				delivery := transport.Delivery{
					Receipt:    transport.Receipt(ev.receipt),
					Raw:        transport.RawEvent{Payload: payload[:]},
					ReceivedAt: offer.UTC(),
				}
				if err := rs.source.push(ctx, delivery); err != nil {
					offerErrCh <- err
					return
				}
			}
		}(rs, accountEvents)
	}
	offerDone := make(chan struct{})
	go func() {
		offerWG.Wait()
		close(offerDone)
	}()

	var recoveryMs float64
	var backlogPending int
	if scenario.Backlog {
		select {
		case err := <-offerErrCh:
			report.Error = err.Error()
			return report, fmt.Errorf("loadtest: offer: %w", err)
		case <-offerDone:
		case <-ctx.Done():
			report.Error = ctx.Err().Error()
			return report, ctx.Err()
		}
		// Wait until all events are durably appended and every account's
		// backlog chat has entered its blocked handler, then snapshot backlog.
		if err := waitFor(ctx, timeout/2, "backlog ingested", func() bool {
			for _, ref := range refs {
				rs := resources[ref.Key()]
				if rs.rt == nil || rs.rt.Stats().Ingested < uint64(scenario.EventsPerAccount) {
					return false
				}
				select {
				case <-rs.recorder.backlogStarted:
				default:
					return false
				}
			}
			return true
		}); err != nil {
			report.Error = err.Error()
			return report, err
		}
		for _, ref := range refs {
			rs := resources[ref.Key()]
			backlogPending += int(rs.rt.SpoolStats().Pending) + rs.rt.AdmissionPending()
		}
		releaseAt := time.Now()
		releaseGate()
		if err := waitRecorders(ctx, timeout/2, refs, resources, scenario); err != nil {
			report.Error = err.Error()
			return report, err
		}
		recoveryMs = float64(time.Since(releaseAt)) / float64(time.Millisecond)
	} else {
		if err := waitRecorders(ctx, timeout/2, refs, resources, scenario); err != nil {
			report.Error = err.Error()
			return report, err
		}
	}
	loadDuration := time.Since(loadStart)

	select {
	case err := <-offerErrCh:
		report.Error = err.Error()
		return report, fmt.Errorf("loadtest: offer: %w", err)
	default:
	}
	// Ensure feeders have finished (they should, since all events were handled).
	select {
	case <-offerDone:
	case <-ctx.Done():
		report.Error = ctx.Err().Error()
		return report, ctx.Err()
	}

	// Aggregate runtime QoS dispatch wait histograms before Drain/Stop.
	var waitCount uint64
	var waitSum float64
	var waitBuckets []uint64
	var queueAge float64
	for _, ref := range refs {
		rs := resources[ref.Key()]
		if rs.rt == nil {
			continue
		}
		qos := rs.rt.QoSStatus()
		waitCount += qos.QueueWaitCount
		waitSum += qos.QueueWaitSumSeconds
		if len(waitBuckets) == 0 && len(qos.QueueWaitBuckets) > 0 {
			waitBuckets = make([]uint64, len(qos.QueueWaitBuckets))
		}
		for i := range qos.QueueWaitBuckets {
			if i < len(waitBuckets) {
				waitBuckets[i] += qos.QueueWaitBuckets[i]
			}
		}
		if qos.QueueAgeSeconds > queueAge {
			queueAge = qos.QueueAgeSeconds
		}
	}

	// DrainAll verifies spool/outbox settle, stops runtimes and releases leases.
	drainCtx, cancelDrain := context.WithTimeout(ctx, timeout/2)
	drainStart := time.Now()
	_, drainErr := manager.DrainAll(drainCtx)
	cancelDrain()
	drained = true
	drainDuration := time.Since(drainStart)
	report.DrainMs = float64(drainDuration) / float64(time.Millisecond)
	if drainErr != nil {
		report.Error = drainErr.Error()
		return report, fmt.Errorf("loadtest: drain: %w", drainErr)
	}
	closeSpools()

	restartVerified := len(persistentChecks) > 0
	for _, check := range persistentChecks {
		ok, err := check.verify(context.Background())
		if err != nil {
			report.Error = err.Error()
			return report, err
		}
		if !ok {
			restartVerified = false
		}
	}

	// Gather latency samples and counts.
	var samples []time.Duration
	var handled int
	for _, ref := range refs {
		rs := resources[ref.Key()]
		handled += int(rs.recorder.handled.Load())
		samples = append(samples, rs.recorder.samples()...)
	}
	goruntime.GC()
	var memAfter goruntime.MemStats
	goruntime.ReadMemStats(&memAfter)
	goroutinesAfter := goruntime.NumGoroutine()

	report.EventsHandled = handled
	report.EffectsSent = int(effectsSent.Load())
	report.DurationSeconds = loadDuration.Seconds()
	if loadDuration > 0 {
		report.ThroughputPerSec = float64(handled) / loadDuration.Seconds()
	}
	report.EndToEndLatency = Summarize(samples)
	report.DispatchWait = SummarizeDispatchWait(waitCount, waitSum, waitBuckets, queueAge)
	report.RecoveryMs = recoveryMs
	report.BacklogPending = backlogPending
	report.RestartVerified = restartVerified
	if len(plan) > 0 {
		memDelta := uint64(0)
		if memAfter.TotalAlloc >= memBefore.TotalAlloc {
			memDelta = memAfter.TotalAlloc - memBefore.TotalAlloc
		}
		allocDelta := uint64(0)
		if memAfter.Mallocs >= memBefore.Mallocs {
			allocDelta = memAfter.Mallocs - memBefore.Mallocs
		}
		report.AllocBytesPerEvent = float64(memDelta) / float64(len(plan))
		report.AllocsPerEvent = float64(allocDelta) / float64(len(plan))
	}
	report.HeapAllocBytes = memAfter.HeapAlloc
	report.GoroutinesAfter = goroutinesAfter

	if handled != len(plan) {
		err := fmt.Errorf("loadtest: handled %d events, want %d", handled, len(plan))
		report.Error = err.Error()
		return report, err
	}
	if effectsSent.Load() != int64(len(plan)) {
		err := fmt.Errorf("loadtest: effects sent %d, want %d", effectsSent.Load(), len(plan))
		report.Error = err.Error()
		return report, err
	}
	return report, nil
}

func waitRecorders(ctx context.Context, timeout time.Duration, refs []identity.AccountRef, resources map[string]*accountResources, scenario Scenario) error {
	deadline, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for _, ref := range refs {
		rs := resources[ref.Key()]
		select {
		case <-rs.recorder.done:
		case <-deadline.Done():
			return fmt.Errorf("loadtest: timeout waiting for %d/%d events on %s (handled=%d): %w",
				rs.recorder.handled.Load(), scenario.EventsPerAccount, ref.Key(), rs.recorder.handled.Load(), deadline.Err())
		}
	}
	return nil
}

// RunSuite executes scenarios sequentially and returns a suite report. If one
// scenario errors, the report includes its error and the error is returned.
func RunSuite(ctx context.Context, scenarios []Scenario, opts Options) (SuiteReport, error) {
	reports := make([]Report, 0, len(scenarios))
	var errs []error
	for _, scenario := range scenarios {
		report, err := RunWithOptions(ctx, scenario, opts)
		reports = append(reports, report)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", scenario.Name, err))
		}
	}
	return SuiteReport{
		SchemaVersion: 1,
		GeneratedAt:   time.Now().UTC(),
		Metadata:      collectMetadata(opts.Commit),
		Reports:       reports,
	}, errors.Join(errs...)
}
