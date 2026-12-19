package job

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/leaktest"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/redisstore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

type durableOwnership struct {
	mu    sync.RWMutex
	owner string
	epoch uint64
	owned bool
}

func newDurableOwnership(owner string, epoch uint64, owned bool) *durableOwnership {
	return &durableOwnership{owner: owner, epoch: epoch, owned: owned}
}

func (o *durableOwnership) Owner() string {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.owner
}

func (o *durableOwnership) Epoch() uint64 {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.epoch
}

func (o *durableOwnership) Owned() bool {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.owned
}

func (o *durableOwnership) Set(owner string, epoch uint64, owned bool) {
	o.mu.Lock()
	o.owner = owner
	o.epoch = epoch
	o.owned = owned
	o.mu.Unlock()
}

type jobStoreEnv struct {
	name   string
	store  state.Store
	reopen func() state.Store
}

func forEachJobBackend(t *testing.T, fn func(t *testing.T, env *jobStoreEnv)) {
	t.Helper()
	for _, name := range []string{"memory", "file", "sqlite", "redis"} {
		t.Run(name, func(t *testing.T) {
			switch name {
			case "memory":
				st := state.NewMemory()
				fn(t, &jobStoreEnv{name: name, store: st, reopen: func() state.Store { return st }})
			case "file":
				dir := t.TempDir()
				open := func() state.Store {
					st, err := filestore.Open(filestore.Config{Dir: dir})
					if err != nil {
						t.Fatalf("filestore.Open: %v", err)
					}
					return st
				}
				fn(t, &jobStoreEnv{name: name, store: open(), reopen: open})
			case "sqlite":
				path := filepath.Join(t.TempDir(), "job-state.db")
				open := func() state.Store {
					st, err := sqlitestore.Open(sqlitestore.Config{Path: path})
					if err != nil {
						t.Fatalf("sqlitestore.Open: %v", err)
					}
					t.Cleanup(func() { _ = st.Close() })
					return st
				}
				fn(t, &jobStoreEnv{name: name, store: open(), reopen: open})
			case "redis":
				rawURL := os.Getenv("REDIS_URL")
				if rawURL == "" {
					t.Skip("REDIS_URL not set: skipping Redis job backend contract test (CI service runs it)")
				}
				opts, err := redis.ParseURL(rawURL)
				if err != nil {
					t.Fatalf("redis.ParseURL: %v", err)
				}
				client := redis.NewClient(opts)
				prefix := "state:" + testutil.UniqueName(t, "job") + ":"
				t.Cleanup(func() {
					ctx := context.Background()
					var cursor uint64
					for {
						keys, next, err := client.Scan(ctx, cursor, prefix+"*", 128).Result()
						if err != nil {
							break
						}
						for _, key := range keys {
							_ = client.Del(ctx, key).Err()
						}
						if next == 0 {
							break
						}
						cursor = next
					}
					_ = client.Close()
				})
				open := func() state.Store {
					st, err := redisstore.Open(context.Background(), redisstore.Config{Client: client, Prefix: prefix})
					if err != nil {
						t.Fatalf("redisstore.Open: %v", err)
					}
					return st
				}
				fn(t, &jobStoreEnv{name: name, store: open(), reopen: open})
			}
		})
	}
}

func TestJobDurablePersistenceParity(t *testing.T) {
	forEachJobBackend(t, func(t *testing.T, env *jobStoreEnv) {
		now := time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)
		clk := &testClock{now: now}
		own := newDurableOwnership("node-a", 1, true)
		m := NewManager(
			WithClock(clk.Now),
			WithState(env.store),
			WithOwnership(own),
			WithHistoryLimit(3),
			WithSleeper(func(context.Context, time.Duration) error { return nil }),
		)
		if err := m.Register(Spec{ID: "manual"}, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("%s Register manual: %v", env.name, err)
		}
		for range 4 {
			if err := m.Run(context.Background(), "manual"); err != nil {
				t.Fatalf("%s Run manual: %v", env.name, err)
			}
		}
		if err := m.Register(Spec{
			ID: "cron", Schedule: "* * * * *", Timezone: "Asia/Shanghai",
			Singleton: true, MissedPolicy: MissedRunOnce, MaxBackfill: 2,
		}, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("%s Register cron: %v", env.name, err)
		}
		if err := m.Register(Spec{ID: "canceled"}, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("%s Register canceled: %v", env.name, err)
		}
		if !m.Cancel("canceled") {
			t.Fatalf("%s Cancel returned false", env.name)
		}

		// 只读重启（未重新注册回调）也能查询状态/历史。
		readOnly := NewManager(WithClock(clk.Now), WithState(env.reopen()))
		st, ok := readOnly.Status("manual")
		if !ok || st.Runs != 4 || !st.HasRun || !st.LastSuccess || st.State != StateSucceeded {
			t.Fatalf("%s read-only status = %+v ok=%v", env.name, st, ok)
		}
		history, ok := readOnly.History("manual", 0)
		if !ok || len(history) != 3 || history[len(history)-1].Run != 4 {
			t.Fatalf("%s read-only history = %+v ok=%v", env.name, history, ok)
		}
		cron, ok := readOnly.Status("cron")
		if !ok || cron.Schedule != "* * * * *" || cron.Timezone != "Asia/Shanghai" || !cron.Singleton ||
			cron.MissedPolicy != MissedRunOnce || cron.MaxBackfill != 2 {
			t.Fatalf("%s persisted cron metadata = %+v ok=%v", env.name, cron, ok)
		}
		canceled, ok := readOnly.Status("canceled")
		if !ok || canceled.State != StateCanceled {
			t.Fatalf("%s persisted cancel = %+v ok=%v", env.name, canceled, ok)
		}
		if got := len(readOnly.List()); got != 3 {
			t.Fatalf("%s list after restart = %d, want 3", env.name, got)
		}

		// 重启并重新注册：状态/历史保留，取消状态持续。
		m2 := NewManager(WithClock(clk.Now), WithState(env.reopen()), WithOwnership(newDurableOwnership("node-a", 1, true)), WithHistoryLimit(3))
		var ran atomic.Int32
		if err := m2.Register(Spec{ID: "manual"}, func(context.Context) error {
			ran.Add(1)
			return nil
		}); err != nil {
			t.Fatalf("%s re-register manual: %v", env.name, err)
		}
		if err := m2.Run(context.Background(), "manual"); err != nil {
			t.Fatalf("%s Run after restart: %v", env.name, err)
		}
		if ran.Load() != 1 {
			t.Fatalf("%s runs after restart = %d", env.name, ran.Load())
		}
		st, _ = m2.Status("manual")
		if st.Runs != 5 {
			t.Fatalf("%s runs = %d, want 5", env.name, st.Runs)
		}
		if err := m2.Register(Spec{ID: "canceled"}, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("%s re-register canceled: %v", env.name, err)
		}
		if err := m2.Run(context.Background(), "canceled"); !errors.Is(err, ErrCanceled) {
			t.Fatalf("%s Run canceled = %v, want ErrCanceled", env.name, err)
		}
		if st, ok := m2.Status("canceled"); !ok || st.State != StateCanceled {
			t.Fatalf("%s cancel state lost: %+v ok=%v", env.name, st, ok)
		}
	})
}

func TestJobDurableCorruptStateIsolatedParity(t *testing.T) {
	forEachJobBackend(t, func(t *testing.T, env *jobStoreEnv) {
		clk := &testClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
		own := newDurableOwnership("node-a", 1, true)
		seed := NewManager(WithClock(clk.Now), WithState(env.store), WithOwnership(own))
		if err := seed.Register(Spec{ID: "good"}, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("%s seed Register: %v", env.name, err)
		}
		if err := seed.Run(context.Background(), "good"); err != nil {
			t.Fatalf("%s seed Run: %v", env.name, err)
		}
		if err := env.store.Put(context.Background(), "jobs", "job/broken", []byte("{broken")); err != nil {
			t.Fatalf("%s Put corrupt: %v", env.name, err)
		}
		var reported []error
		m := NewManager(
			WithClock(clk.Now),
			WithState(env.reopen()),
			WithOwnership(own),
			WithOnPersistError(func(err error) { reported = append(reported, err) }),
		)
		if _, ok := m.Status("good"); !ok {
			t.Fatalf("%s good status missing after corrupt isolated", env.name)
		}
		if got := m.Stats().Corrupt; got != 1 {
			t.Fatalf("%s corrupt count = %d, want 1", env.name, got)
		}
		if len(reported) == 0 || !strings.Contains(reported[0].Error(), "corrupt") {
			t.Fatalf("%s reported = %v", env.name, reported)
		}
		if err := m.Run(context.Background(), "good"); err == nil || !errors.Is(err, ErrNotFound) {
			// 占位记录没有回调，禁止执行；重新注册后可执行。
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("%s Run placeholder err = %v, want ErrNotFound", env.name, err)
			}
		}
		corruptRaw, err := env.reopen().Get(context.Background(), "jobs", "job/broken")
		if err != nil {
			t.Fatalf("%s read corrupt: %v", env.name, err)
		}
		if err := m.Register(Spec{ID: "broken"}, func(context.Context) error { return nil }); !errors.Is(err, ErrRecordCorrupt) {
			t.Fatalf("%s overwrite corrupt err = %v, want ErrRecordCorrupt", env.name, err)
		}
		if raw, err := env.reopen().Get(context.Background(), "jobs", "job/broken"); err != nil || string(raw) != string(corruptRaw) {
			t.Fatalf("%s corrupt record changed = (%q, %v), want preserved", env.name, raw, err)
		}
		futureID := "future"
		futureRaw := []byte(`{"schema_version":99,"spec":{"id":"future"}}`)
		if err := m.dur.store.Put(context.Background(), "jobs", "job/"+futureID, futureRaw); err != nil {
			t.Fatalf("%s Put future: %v", env.name, err)
		}
		if err := m.Register(Spec{ID: futureID}, func(context.Context) error { return nil }); !errors.Is(err, ErrRecordIncompatible) {
			t.Fatalf("%s future record err = %v, want ErrRecordIncompatible", env.name, err)
		}
		if raw, err := m.dur.store.Get(context.Background(), "jobs", "job/"+futureID); err != nil || string(raw) != string(futureRaw) {
			t.Fatalf("%s future record changed = (%q, %v), want preserved", env.name, raw, err)
		}
		if err := m.Register(Spec{ID: "good"}, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("%s re-register good: %v", env.name, err)
		}
		if err := m.Run(context.Background(), "good"); err != nil {
			t.Fatalf("%s Run after re-register: %v", env.name, err)
		}
		if st, _ := m.Status("good"); st.Runs != 2 {
			t.Fatalf("%s good runs = %d, want 2", env.name, st.Runs)
		}
	})
}

func TestJobDurableCrashRecoveryReconcilesRunningAndCancelParity(t *testing.T) {
	forEachJobBackend(t, func(t *testing.T, env *jobStoreEnv) {
		now := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
		clk := &testClock{now: now}
		own := newDurableOwnership("node-a", 1, true)
		m := NewManager(WithClock(clk.Now), WithState(env.store), WithOwnership(own))
		if err := m.Register(Spec{ID: "crashed"}, func(context.Context) error { return nil }); err != nil {
			t.Fatal(err)
		}
		// 直接写入 Running=true 的持久记录模拟进程中途崩溃。
		raw, err := env.store.Get(context.Background(), "jobs", "job/crashed")
		if err != nil {
			t.Fatal(err)
		}
		var rec persistedJob
		if err := jsonx.Unmarshal(raw, &rec); err != nil {
			t.Fatal(err)
		}
		rec.Running = true
		rec.State = StateRunning
		rec.LastStart = now.Add(-time.Minute)
		raw, _ = jsonx.Marshal(rec)
		if err := env.store.Put(context.Background(), "jobs", "job/crashed", raw); err != nil {
			t.Fatal(err)
		}
		clk.Set(now)
		restarted := NewManager(WithClock(clk.Now), WithState(env.reopen()), WithOwnership(own))
		st, ok := restarted.Status("crashed")
		if !ok || st.Running || st.State != StateFailed || !strings.Contains(st.LastError, "interrupted") {
			t.Fatalf("%s reconciled status = %+v ok=%v", env.name, st, ok)
		}
		history, _ := restarted.History("crashed", 0)
		if len(history) != 1 || !history[0].Interrupted || history[0].Success {
			t.Fatalf("%s reconciled history = %+v", env.name, history)
		}
		if got := restarted.Stats().Recovered; got == 0 {
			t.Fatalf("%s recovered metric = 0", env.name)
		}
		// 已取消记录即使 Running=true 也保持 canceled。
		if err := restarted.Register(Spec{ID: "canceled-running"}, func(context.Context) error { return nil }); err != nil {
			t.Fatal(err)
		}
		raw, _ = env.reopen().Get(context.Background(), "jobs", "job/canceled-running")
		var rec2 persistedJob
		_ = jsonx.Unmarshal(raw, &rec2)
		rec2.Running = true
		rec2.State = StateRunning
		rec2.Canceled = true
		raw, _ = jsonx.Marshal(rec2)
		if err := env.reopen().Put(context.Background(), "jobs", "job/canceled-running", raw); err != nil {
			t.Fatal(err)
		}
		m3 := NewManager(WithClock(clk.Now), WithState(env.reopen()), WithOwnership(own))
		if st, ok := m3.Status("canceled-running"); !ok || st.State != StateCanceled || st.Running {
			t.Fatalf("%s canceled crash reconcile = %+v ok=%v", env.name, st, ok)
		}
	})
}

func TestJobDurableEpochFencingRejectsStaleCommitParity(t *testing.T) {
	forEachJobBackend(t, func(t *testing.T, env *jobStoreEnv) {
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		clk := &testClock{now: now}
		ownA := newDurableOwnership("node-a", 1, true)
		mA := NewManager(WithClock(clk.Now), WithState(env.store), WithOwnership(ownA), WithHistoryLimit(10))
		started := make(chan struct{})
		release := make(chan struct{})
		var effects atomic.Int32
		if err := mA.Register(Spec{ID: "singleton", Singleton: true}, func(context.Context) error {
			effects.Add(1)
			close(started)
			<-release
			return nil
		}); err != nil {
			t.Fatalf("%s Register A: %v", env.name, err)
		}
		done := make(chan error, 1)
		go func() { done <- mA.Run(context.Background(), "singleton") }()
		<-started

		ownA.Set("node-a", 1, false)
		ownB := newDurableOwnership("node-b", 2, true)
		mB := NewManager(WithClock(clk.Now), WithState(env.reopen()), WithOwnership(ownB), WithHistoryLimit(10))
		var bEffects atomic.Int32
		if err := mB.Register(Spec{ID: "singleton", Singleton: true}, func(context.Context) error {
			bEffects.Add(1)
			return nil
		}); err != nil {
			t.Fatalf("%s Register B: %v", env.name, err)
		}
		if err := mB.Run(context.Background(), "singleton"); err != nil {
			t.Fatalf("%s Run B: %v", env.name, err)
		}
		if bEffects.Load() != 1 {
			t.Fatalf("%s B effects = %d", env.name, bEffects.Load())
		}
		close(release)
		if err := <-done; !errors.Is(err, ErrStaleOwner) {
			t.Fatalf("%s stale A Run = %v, want ErrStaleOwner", env.name, err)
		}
		if got := mA.Stats().StaleCommits; got == 0 {
			t.Fatalf("%s stale commit metric = 0", env.name)
		}
		read := NewManager(WithClock(clk.Now), WithState(env.reopen()), WithHistoryLimit(10))
		st, ok := read.Status("singleton")
		if !ok || st.Running || st.State != StateSucceeded || st.Runs != 1 || !st.LastSuccess {
			t.Fatalf("%s persisted status after stale commit = %+v ok=%v", env.name, st, ok)
		}
		history, _ := read.History("singleton", 0)
		successes := 0
		for _, r := range history {
			if r.Success && !r.Interrupted {
				successes++
			}
		}
		if successes != 1 {
			t.Fatalf("%s persisted success history = %+v (should only contain new owner commit)", env.name, history)
		}

		// 非 owner 的 singleton 作业不得执行/产生效果。
		ownC := newDurableOwnership("node-c", 3, false)
		mC := NewManager(WithClock(clk.Now), WithState(env.reopen()), WithOwnership(ownC))
		var cEffects atomic.Int32
		if err := mC.Register(Spec{ID: "singleton", Singleton: true}, func(context.Context) error {
			cEffects.Add(1)
			return nil
		}); err != nil {
			t.Fatalf("%s Register C: %v", env.name, err)
		}
		if err := mC.Run(context.Background(), "singleton"); !errors.Is(err, ErrNotOwner) {
			t.Fatalf("%s non-owner Run = %v, want ErrNotOwner", env.name, err)
		}
		if cEffects.Load() != 0 {
			t.Fatalf("%s non-owner effects = %d", env.name, cEffects.Load())
		}
		if mC.Stats().LeaderSkips == 0 {
			t.Fatalf("%s leader skip metric = 0", env.name)
		}
		if effects.Load() != 1 {
			t.Fatalf("%s total singleton effects = %d, want 1 (stale/non-owner rejected)", env.name, effects.Load())
		}
	})
}

func TestJobDurableRetentionBoundsParity(t *testing.T) {
	forEachJobBackend(t, func(t *testing.T, env *jobStoreEnv) {
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		clk := &testClock{now: now}
		own := newDurableOwnership("node-a", 1, true)
		m := NewManager(
			WithClock(clk.Now),
			WithState(env.store),
			WithOwnership(own),
			WithHistoryLimit(2),
			WithHistoryRetention(time.Hour),
			WithMaxRetainedJobs(2),
		)
		for i := range 4 {
			id := fmt.Sprintf("j%d", i)
			if err := m.Register(Spec{ID: id}, func(context.Context) error { return nil }); err != nil {
				t.Fatalf("%s Register %s: %v", env.name, id, err)
			}
			for range 3 {
				if err := m.Run(context.Background(), id); err != nil {
					t.Fatalf("%s Run %s: %v", env.name, id, err)
				}
			}
		}
		clk.Set(now.Add(2 * time.Hour))
		if err := m.Run(context.Background(), "j3"); err != nil && !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s Run after retention: %v", env.name, err)
		}
		if got := m.Stats().RetentionCleanup; got == 0 {
			t.Fatalf("%s retention cleanup metric = 0", env.name)
		}
		items, err := env.reopen().List(context.Background(), "jobs", "job/", 0)
		if err != nil {
			t.Fatalf("%s List: %v", env.name, err)
		}
		if len(items) > 2 {
			t.Fatalf("%s persisted jobs = %d, want <= 2", env.name, len(items))
		}
		for _, item := range items {
			var rec persistedJob
			if err := jsonx.Unmarshal(item.Value, &rec); err != nil {
				t.Fatalf("%s decode: %v", env.name, err)
			}
			if len(rec.History) > 2 {
				t.Fatalf("%s persisted history = %d, want <= 2", env.name, len(rec.History))
			}
		}
	})
}

func TestJobDurableStopCancelsInflightAndNoLeak(t *testing.T) {
	leaktest.Check(t)
	clk := &testClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	own := newDurableOwnership("node-a", 1, true)
	m := NewManager(WithClock(clk.Now), WithState(state.NewMemory()), WithOwnership(own))
	started := make(chan struct{})
	canceled := make(chan error, 1)
	if err := m.Register(Spec{ID: "slow"}, func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		canceled <- ctx.Err()
		return ctx.Err()
	}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- m.Run(context.Background(), "slow") }()
	<-started
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run after Stop = %v, want context.Canceled", err)
	}
	if err := <-canceled; !errors.Is(err, context.Canceled) {
		t.Fatalf("in-flight ctx = %v", err)
	}
	st, ok := m.Status("slow")
	if !ok || st.Running || st.State != StateFailed {
		t.Fatalf("status after stop = %+v ok=%v", st, ok)
	}
	// 重启后取消/失败状态仍可读。
	read := NewManager(WithClock(clk.Now), WithState(m.dur.store))
	if st, ok := read.Status("slow"); !ok || st.Runs != 1 || st.Running {
		t.Fatalf("persisted status after stop = %+v ok=%v", st, ok)
	}
}

// #532 回归：job.Manager 的 cron 作业在 durable scheduler 上经 Stop/Start、
// 新 Manager + 新 scheduler 重启后必须继续触发；显式 Cancel 不随重启复活。
func TestJobDurableCronSurvivesManagerStopStartAndRestart(t *testing.T) {
	forEachJobBackend(t, func(t *testing.T, env *jobStoreEnv) {
		start := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
		clk := &testClock{now: start}
		own := newDurableOwnership("node-a", 1, true)
		newSched := func(store state.Store) *scheduler.Scheduler {
			return scheduler.New(
				scheduler.WithClock(clk.Now),
				scheduler.WithState(store),
				scheduler.WithOwnership(own),
				scheduler.WithMissedPolicy(scheduler.MissedSkip),
			)
		}
		sched := newSched(env.store)
		mgr := NewManager(
			WithScheduler(sched),
			WithClock(clk.Now),
			WithState(env.store),
			WithOwnership(own),
			WithMissedPolicy(MissedSkip),
		)
		var runs atomic.Int32
		if err := mgr.Register(Spec{ID: "cron", Schedule: "* * * * *"}, func(context.Context) error {
			runs.Add(1)
			return nil
		}); err != nil {
			t.Fatalf("%s Register: %v", env.name, err)
		}
		if err := mgr.Start(); err != nil {
			t.Fatalf("%s Start: %v", env.name, err)
		}
		assertActive := func(t *testing.T, s *scheduler.Scheduler, label string) {
			t.Helper()
			st, ok := s.Status("jobs/cron")
			if !ok || st.Canceled || st.Removed {
				t.Fatalf("%s %s scheduler status = %+v ok=%v", env.name, label, st, ok)
			}
			jobs := s.Jobs()
			found := false
			for _, name := range jobs {
				if name == "jobs/cron" {
					found = true
				}
			}
			if !found {
				t.Fatalf("%s %s scheduler Jobs = %v, want jobs/cron", env.name, label, jobs)
			}
		}
		assertActive(t, sched, "initial")
		clk.Set(time.Date(2026, 1, 1, 0, 1, 5, 0, time.UTC))
		if err := sched.RunDue(context.Background()); err != nil {
			t.Fatalf("%s first RunDue: %v", env.name, err)
		}
		if runs.Load() != 1 {
			t.Fatalf("%s initial runs = %d, want 1", env.name, runs.Load())
		}

		if err := mgr.Stop(context.Background()); err != nil {
			t.Fatalf("%s Stop: %v", env.name, err)
		}
		if jobs := sched.Jobs(); len(jobs) != 0 {
			t.Fatalf("%s Jobs after Stop = %v", env.name, jobs)
		}
		if err := mgr.Run(context.Background(), "cron"); !errors.Is(err, ErrStopped) {
			t.Fatalf("%s Run after Stop = %v, want ErrStopped", env.name, err)
		}
		// 同一 Manager 的 Stop/Start 周期：durable scheduler 必须清除 removed/canceled。
		if err := mgr.Start(); err != nil {
			t.Fatalf("%s restart same manager: %v", env.name, err)
		}
		assertActive(t, sched, "same-manager-stop-start")
		clk.Set(time.Date(2026, 1, 1, 0, 2, 5, 0, time.UTC))
		if err := sched.RunDue(context.Background()); err != nil {
			t.Fatalf("%s second RunDue: %v", env.name, err)
		}
		if runs.Load() != 2 {
			t.Fatalf("%s runs after Stop/Start = %d, want 2", env.name, runs.Load())
		}
		if err := mgr.Stop(context.Background()); err != nil {
			t.Fatalf("%s second Stop: %v", env.name, err)
		}

		// 模拟进程重启：新 scheduler + 新 Manager 共享同一持久化状态。
		reopened := env.reopen()
		sched2 := newSched(reopened)
		mgr2 := NewManager(
			WithScheduler(sched2),
			WithClock(clk.Now),
			WithState(reopened),
			WithOwnership(own),
			WithMissedPolicy(MissedSkip),
		)
		var restartedRuns atomic.Int32
		if err := mgr2.Register(Spec{ID: "cron", Schedule: "* * * * *"}, func(context.Context) error {
			restartedRuns.Add(1)
			return nil
		}); err != nil {
			t.Fatalf("%s Register after restart: %v", env.name, err)
		}
		if err := mgr2.Start(); err != nil {
			t.Fatalf("%s Start after restart: %v", env.name, err)
		}
		assertActive(t, sched2, "restart")
		clk.Set(time.Date(2026, 1, 1, 0, 3, 5, 0, time.UTC))
		if err := sched2.RunDue(context.Background()); err != nil {
			t.Fatalf("%s restart RunDue: %v", env.name, err)
		}
		if restartedRuns.Load() != 1 {
			t.Fatalf("%s restart runs = %d, want 1", env.name, restartedRuns.Load())
		}
		st, ok := mgr2.Status("cron")
		if !ok || st.Runs != 3 || !st.HasRun || !st.LastSuccess {
			t.Fatalf("%s manager status after restart = %+v ok=%v", env.name, st, ok)
		}

		// 显式取消：移除调度并持久化 canceled；Stop/Start 后不 resurrect。
		if !mgr2.Cancel("cron") {
			t.Fatalf("%s Cancel = false", env.name)
		}
		if jobs := sched2.Jobs(); len(jobs) != 0 {
			t.Fatalf("%s Jobs after Cancel = %v", env.name, jobs)
		}
		if err := mgr2.Stop(context.Background()); err != nil {
			t.Fatalf("%s Stop canceled manager: %v", env.name, err)
		}
		if err := mgr2.Start(); err != nil {
			t.Fatalf("%s Start canceled manager: %v", env.name, err)
		}
		if jobs := sched2.Jobs(); len(jobs) != 0 {
			t.Fatalf("%s canceled cron resurrected after Stop/Start: %v", env.name, jobs)
		}
		clk.Set(time.Date(2026, 1, 1, 0, 4, 5, 0, time.UTC))
		if err := sched2.RunDue(context.Background()); err != nil {
			t.Fatalf("%s RunDue after cancel/start: %v", env.name, err)
		}
		if restartedRuns.Load() != 1 {
			t.Fatalf("%s canceled cron fired after cancel/start: %d", env.name, restartedRuns.Load())
		}
	})
}

// #532 回归：Manager.Start 回滚会 Remove 已注册 cron（持久化 canceled），
// 重试 Start 时必须能重新激活而不是静默失败。
func TestJobDurableStartRollbackReregistersCron(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
	clk := &testClock{now: start}
	own := newDurableOwnership("node-a", 1, true)
	st := state.NewMemory()
	sched := scheduler.New(
		scheduler.WithClock(clk.Now),
		scheduler.WithState(st),
		scheduler.WithOwnership(own),
		scheduler.WithMissedPolicy(scheduler.MissedSkip),
	)
	// 预占 jobs/b 让 Manager.Start 在注册 b 时失败，从而触发已添加 a 的回滚。
	if err := sched.AddCron("jobs/b", "* * * * *", func(context.Context) error { return nil }); err != nil {
		t.Fatalf("pre-register jobs/b: %v", err)
	}
	mgr := NewManager(
		WithScheduler(sched),
		WithClock(clk.Now),
		WithState(st),
		WithOwnership(own),
		WithMissedPolicy(MissedSkip),
	)
	var aRuns atomic.Int32
	if err := mgr.Register(Spec{ID: "a", Schedule: "* * * * *"}, func(context.Context) error {
		aRuns.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("Register a: %v", err)
	}
	if err := mgr.Register(Spec{ID: "b", Schedule: "*/5 * * * *"}, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("Register b: %v", err)
	}
	if err := mgr.Start(); err == nil {
		t.Fatal("Start should fail because jobs/b is already registered")
	}
	if st, ok := sched.Status("jobs/a"); !ok || !st.Canceled || !st.Removed {
		t.Fatalf("rollback did not persist cancellation for jobs/a: %+v ok=%v", st, ok)
	}
	if !mgr.Cancel("b") {
		t.Fatal("Cancel b = false")
	}
	if err := mgr.Start(); err != nil {
		t.Fatalf("Start retry after rollback: %v", err)
	}
	if st, ok := sched.Status("jobs/a"); !ok || st.Canceled || st.Removed {
		t.Fatalf("jobs/a not reactivated after Start retry: %+v ok=%v", st, ok)
	}
	clk.Set(time.Date(2026, 1, 1, 0, 1, 5, 0, time.UTC))
	if err := sched.RunDue(context.Background()); err != nil {
		t.Fatalf("RunDue after retry: %v", err)
	}
	if aRuns.Load() != 1 {
		t.Fatalf("jobs/a runs after retry = %d, want 1", aRuns.Load())
	}
	if err := mgr.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestJobDurableMissedCronRecoveryWithScheduler(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
	clk := &testClock{now: now}
	st := state.NewMemory()
	own := newDurableOwnership("node-a", 1, true)
	newPair := func() (*scheduler.Scheduler, *Manager) {
		sched := scheduler.New(
			scheduler.WithClock(clk.Now),
			scheduler.WithState(st),
			scheduler.WithOwnership(own),
			scheduler.WithMissedPolicy(scheduler.MissedBackfill),
			scheduler.WithMaxBackfill(2),
		)
		mgr := NewManager(
			WithScheduler(sched),
			WithClock(clk.Now),
			WithState(st),
			WithOwnership(own),
			WithMissedPolicy(MissedBackfill),
			WithMaxBackfill(2),
		)
		return sched, mgr
	}
	sched1, mgr1 := newPair()
	if err := mgr1.Register(Spec{
		ID: "cron", Schedule: "* * * * *", Timezone: "Asia/Shanghai",
		MissedPolicy: MissedBackfill, MaxBackfill: 2,
	}, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("Register seed: %v", err)
	}
	if err := mgr1.Start(); err != nil {
		t.Fatalf("Start seed: %v", err)
	}
	// AddCron 已由 mgr1.Start 注册到 sched1；不需要真实 ticker，手动推进时钟。
	_ = sched1

	clk.Set(time.Date(2026, 1, 1, 0, 5, 30, 0, time.UTC))
	sched2, mgr2 := newPair()
	var runs atomic.Int32
	if err := mgr2.Register(Spec{
		ID: "cron", Schedule: "* * * * *", Timezone: "Asia/Shanghai",
		MissedPolicy: MissedBackfill, MaxBackfill: 2,
	}, func(context.Context) error {
		runs.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("Register recovered: %v", err)
	}
	if err := mgr2.Start(); err != nil {
		t.Fatalf("Start recovered: %v", err)
	}
	if err := sched2.RunDue(context.Background()); err != nil {
		t.Fatalf("RunDue recovered: %v", err)
	}
	if runs.Load() != 2 {
		t.Fatalf("backfill runs = %d, want 2", runs.Load())
	}
	st2, ok := mgr2.Status("cron")
	if !ok || st2.Runs != 2 || !st2.HasRun || !st2.LastSuccess {
		t.Fatalf("manager status after backfill = %+v ok=%v", st2, ok)
	}
	history, _ := mgr2.History("cron", 0)
	if len(history) != 2 || !history[0].Success || !history[1].Success {
		t.Fatalf("manager history after backfill = %+v", history)
	}
	if got := sched2.Stats().Missed; got != 3 {
		t.Fatalf("scheduler missed metric = %d, want 3", got)
	}
	if next, ok := sched2.Next("jobs/cron"); !ok || !next.Equal(time.Date(2026, 1, 1, 0, 6, 0, 0, time.UTC)) {
		t.Fatalf("next = %s ok=%v", next, ok)
	}
	readOnly := NewManager(WithClock(clk.Now), WithState(st))
	persisted, ok := readOnly.Status("cron")
	if !ok || !persisted.Next.Equal(time.Date(2026, 1, 1, 0, 6, 0, 0, time.UTC)) {
		t.Fatalf("persisted next = %s ok=%v, want 00:06", persisted.Next, ok)
	}
}
