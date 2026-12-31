package scheduler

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

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/internal/leaktest"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/redisstore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

type testOwnership struct {
	mu    sync.RWMutex
	owner string
	epoch uint64
	owned bool
}

func newTestOwnership(owner string, epoch uint64, owned bool) *testOwnership {
	return &testOwnership{owner: owner, epoch: epoch, owned: owned}
}

func (o *testOwnership) Owner() string {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.owner
}

func (o *testOwnership) Epoch() uint64 {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.epoch
}

func (o *testOwnership) Owned() bool {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.owned
}

func (o *testOwnership) Set(owner string, epoch uint64, owned bool) {
	o.mu.Lock()
	o.owner = owner
	o.epoch = epoch
	o.owned = owned
	o.mu.Unlock()
}

type durableStoreEnv struct {
	name   string
	store  state.Store
	reopen func() state.Store
}

func forEachSchedulerBackend(t *testing.T, fn func(t *testing.T, env *durableStoreEnv)) {
	t.Helper()
	backends := []string{"memory", "file", "sqlite", "redis"}
	for _, name := range backends {
		t.Run(name, func(t *testing.T) {
			switch name {
			case "memory":
				st := state.NewMemory()
				fn(t, &durableStoreEnv{name: name, store: st, reopen: func() state.Store { return st }})
			case "file":
				dir := t.TempDir()
				open := func() state.Store {
					st, err := filestore.Open(filestore.Config{Dir: dir})
					if err != nil {
						t.Fatalf("filestore.Open: %v", err)
					}
					return st
				}
				fn(t, &durableStoreEnv{name: name, store: open(), reopen: open})
			case "sqlite":
				path := filepath.Join(t.TempDir(), "scheduler-state.db")
				open := func() state.Store {
					st, err := sqlitestore.Open(sqlitestore.Config{Path: path})
					if err != nil {
						t.Fatalf("sqlitestore.Open: %v", err)
					}
					t.Cleanup(func() { _ = st.Close() })
					return st
				}
				fn(t, &durableStoreEnv{name: name, store: open(), reopen: open})
			case "redis":
				rawURL := os.Getenv("REDIS_URL")
				if rawURL == "" {
					t.Skip("REDIS_URL not set: skipping Redis scheduler backend contract test (CI service runs it)")
				}
				opts, err := redis.ParseURL(rawURL)
				if err != nil {
					t.Fatalf("redis.ParseURL: %v", err)
				}
				client := redis.NewClient(opts)
				prefix := "state:" + testutil.UniqueName(t, "sched") + ":"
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
				fn(t, &durableStoreEnv{name: name, store: open(), reopen: open})
			}
		})
	}
}

func TestSchedulerDurablePersistenceParity(t *testing.T) {
	forEachSchedulerBackend(t, func(t *testing.T, env *durableStoreEnv) {
		now := time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)
		clk := newFakeClock(now)
		own := newTestOwnership("node-a", 1, true)
		s := New(
			WithClock(clk.Now),
			WithState(env.store),
			WithOwnership(own),
			WithMissedPolicy(MissedSkip),
			WithHistoryLimit(3),
		)
		if err := s.AddCronWithOptions("daily", "0 9 * * *", CronJobOptions{Timezone: "Asia/Shanghai", Singleton: true}, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("AddCron: %v", err)
		}
		if err := s.Every("ticker", time.Hour, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("Every: %v", err)
		}
		if err := s.Every("to-cancel", time.Hour, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("Every cancel: %v", err)
		}
		for range 4 {
			if err := s.RunNow(context.Background(), "ticker"); err != nil {
				t.Fatalf("RunNow ticker: %v", err)
			}
		}
		s.Remove("to-cancel")

		// 只读重启（尚未重新注册回调）也能查询持久化状态/历史。
		readOnly := New(WithClock(clk.Now), WithState(env.reopen()))
		st, ok := readOnly.Status("ticker")
		if !ok || st.Runs != 4 || st.HasRun != true || !st.LastSuccess || st.Kind != "every" {
			t.Fatalf("%s read-only status = %+v, ok=%v", env.name, st, ok)
		}
		history, ok := readOnly.History("ticker", 0)
		if !ok || len(history) != 3 {
			t.Fatalf("%s read-only history = %d, ok=%v", env.name, len(history), ok)
		}
		daily, ok := readOnly.Status("daily")
		if !ok || daily.Singleton != true || daily.Timezone != "Asia/Shanghai" || daily.Schedule != "0 9 * * *" || daily.MissedPolicy != MissedSkip {
			t.Fatalf("%s persisted daily metadata = %+v, ok=%v", env.name, daily, ok)
		}
		canceled, ok := readOnly.Status("to-cancel")
		if !ok || !canceled.Canceled || !canceled.Removed {
			t.Fatalf("%s persisted cancellation = %+v, ok=%v", env.name, canceled, ok)
		}

		// 重启并重新注册：计数/历史保留；显式取消在未重新注册时持久保持，
		// 同名重新注册后清除终态并激活（#532）。
		s2 := New(
			WithClock(clk.Now),
			WithState(env.reopen()),
			WithOwnership(newTestOwnership("node-a", 1, true)),
			WithMissedPolicy(MissedSkip),
			WithHistoryLimit(3),
		)
		var ran atomic.Int32
		if err := s2.Every("ticker", time.Hour, func(context.Context) error {
			ran.Add(1)
			return nil
		}); err != nil {
			t.Fatalf("%s re-register ticker: %v", env.name, err)
		}
		if st, ok := s2.Status("ticker"); !ok || st.Runs != 4 {
			t.Fatalf("%s restored ticker = %+v, ok=%v", env.name, st, ok)
		}
		if err := s2.RunNow(context.Background(), "ticker"); err != nil {
			t.Fatalf("%s RunNow after restart: %v", env.name, err)
		}
		if ran.Load() != 1 {
			t.Fatalf("%s runs after restart = %d", env.name, ran.Load())
		}
		if st, _ := s2.Status("ticker"); st.Runs != 5 {
			t.Fatalf("%s runs = %d, want 5", env.name, st.Runs)
		}
		history, _ = s2.History("ticker", 0)
		if len(history) != 3 {
			t.Fatalf("%s history after restart = %d, want bounded 3", env.name, len(history))
		}
		var canceledRan atomic.Int32
		if err := s2.Every("to-cancel", time.Hour, func(context.Context) error {
			canceledRan.Add(1)
			return nil
		}); err != nil {
			t.Fatalf("%s re-register canceled: %v", env.name, err)
		}
		if st, ok := s2.Status("to-cancel"); !ok || st.Canceled || st.Removed {
			t.Fatalf("%s re-registered cancellation not cleared: %+v ok=%v", env.name, st, ok)
		}
		if err := s2.RunNow(context.Background(), "to-cancel"); err != nil {
			t.Fatalf("%s RunNow re-registered canceled: %v", env.name, err)
		}
		if canceledRan.Load() != 1 {
			t.Fatalf("%s re-registered canceled runs = %d, want 1", env.name, canceledRan.Load())
		}
		reopened := New(WithClock(clk.Now), WithState(env.reopen()))
		if st, ok := reopened.Status("to-cancel"); !ok || st.Canceled || st.Removed || st.Runs != 1 {
			t.Fatalf("%s reactivated record not persisted: %+v ok=%v", env.name, st, ok)
		}
	})
}

// #532 回归：durable scheduler 上 Remove/RemoveByPrefix 后同名重新注册必须
// 清除 canceled/removed 终态并恢复为可触发任务（同实例和新实例均成立）。
func TestSchedulerDurableRemoveReregisterSameInstanceAndRestartParity(t *testing.T) {
	forEachSchedulerBackend(t, func(t *testing.T, env *durableStoreEnv) {
		now := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
		clk := newFakeClock(now)
		own := newTestOwnership("node-a", 1, true)
		s := New(WithClock(clk.Now), WithState(env.store), WithOwnership(own), WithMissedPolicy(MissedSkip))
		const name = "workflow/r1/timer"
		var runs atomic.Int32
		fn := func(context.Context) error {
			runs.Add(1)
			return nil
		}
		if err := s.AddCron(name, "* * * * *", fn); err != nil {
			t.Fatalf("%s AddCron: %v", env.name, err)
		}
		clk.Set(time.Date(2026, 1, 1, 0, 1, 5, 0, time.UTC))
		if err := s.RunDue(context.Background()); err != nil {
			t.Fatalf("%s first RunDue: %v", env.name, err)
		}
		if runs.Load() != 1 {
			t.Fatalf("%s initial runs = %d, want 1", env.name, runs.Load())
		}
		// 模拟 workflow syncTimers / 插件卸载使用的 transient RemoveByPrefix。
		s.RemoveByPrefix("workflow/")
		if st, ok := s.Status(name); !ok || !st.Canceled || !st.Removed {
			t.Fatalf("%s removed status = %+v, ok=%v", env.name, st, ok)
		}
		if jobs := s.Jobs(); len(jobs) != 0 {
			t.Fatalf("%s Jobs after RemoveByPrefix = %v", env.name, jobs)
		}
		clk.Set(time.Date(2026, 1, 1, 0, 2, 5, 0, time.UTC))
		if err := s.RunDue(context.Background()); err != nil {
			t.Fatalf("%s RunDue while removed: %v", env.name, err)
		}
		if runs.Load() != 1 {
			t.Fatalf("%s removed job fired: runs=%d", env.name, runs.Load())
		}

		// 同一实例内同名重新注册：返回 nil 时必须真正激活并按新 Next 触发。
		if err := s.AddCron(name, "* * * * *", fn); err != nil {
			t.Fatalf("%s re-register same instance: %v", env.name, err)
		}
		if st, ok := s.Status(name); !ok || st.Canceled || st.Removed {
			t.Fatalf("%s same-instance re-register status = %+v, ok=%v", env.name, st, ok)
		}
		if jobs := s.Jobs(); len(jobs) != 1 || jobs[0] != name {
			t.Fatalf("%s Jobs after same-instance re-register = %v", env.name, jobs)
		}
		if next, ok := s.Next(name); !ok || !next.Equal(time.Date(2026, 1, 1, 0, 3, 0, 0, time.UTC)) {
			t.Fatalf("%s same-instance next = %s, ok=%v, want 00:03", env.name, next, ok)
		}
		clk.Set(time.Date(2026, 1, 1, 0, 3, 5, 0, time.UTC))
		if err := s.RunDue(context.Background()); err != nil {
			t.Fatalf("%s RunDue after same-instance re-register: %v", env.name, err)
		}
		if runs.Load() != 2 {
			t.Fatalf("%s runs after same-instance re-register = %d, want 2", env.name, runs.Load())
		}

		// 移除后新 scheduler 启动并重新注册：持久终态必须被清除且任务可触发。
		s.Remove(name)
		s2 := New(
			WithClock(clk.Now),
			WithState(env.reopen()),
			WithOwnership(newTestOwnership("node-a", 1, true)),
			WithMissedPolicy(MissedSkip),
		)
		var restartedRuns atomic.Int32
		if err := s2.AddCron(name, "* * * * *", func(context.Context) error {
			restartedRuns.Add(1)
			return nil
		}); err != nil {
			t.Fatalf("%s re-register after restart: %v", env.name, err)
		}
		if st, ok := s2.Status(name); !ok || st.Canceled || st.Removed {
			t.Fatalf("%s restart re-register status = %+v, ok=%v", env.name, st, ok)
		}
		if jobs := s2.Jobs(); len(jobs) != 1 || jobs[0] != name {
			t.Fatalf("%s restart Jobs = %v", env.name, jobs)
		}
		if next, ok := s2.Next(name); !ok || !next.Equal(time.Date(2026, 1, 1, 0, 4, 0, 0, time.UTC)) {
			t.Fatalf("%s restart next = %s, ok=%v, want 00:04", env.name, next, ok)
		}
		clk.Set(time.Date(2026, 1, 1, 0, 4, 5, 0, time.UTC))
		if err := s2.RunDue(context.Background()); err != nil {
			t.Fatalf("%s restart RunDue: %v", env.name, err)
		}
		if restartedRuns.Load() != 1 {
			t.Fatalf("%s restart runs = %d, want 1", env.name, restartedRuns.Load())
		}
		reopened := New(WithClock(clk.Now), WithState(env.reopen()))
		if st, ok := reopened.Status(name); !ok || st.Canceled || st.Removed || st.Runs != 3 {
			t.Fatalf("%s persisted reactivated status = %+v, ok=%v", env.name, st, ok)
		}
	})
}

// #532 边界：重新注册使用新 schedule/interval/delay 时必须按当前定义计算
// Next，不得沿用终态记录里的旧 Next；已完成一次性任务重新注册需重新计时。
func TestSchedulerDurableReregisterUsesNewDefinitionParity(t *testing.T) {
	forEachSchedulerBackend(t, func(t *testing.T, env *durableStoreEnv) {
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		clk := newFakeClock(now)
		own := newTestOwnership("node-a", 1, true)
		s := New(WithClock(clk.Now), WithState(env.store), WithOwnership(own), WithMissedPolicy(MissedSkip))
		fn := func(context.Context) error { return nil }
		if err := s.Every("interval", time.Hour, fn); err != nil {
			t.Fatalf("%s Every: %v", env.name, err)
		}
		if err := s.AddCron("cron", "* * * * *", fn); err != nil {
			t.Fatalf("%s AddCron: %v", env.name, err)
		}
		if err := s.After("once", time.Hour, fn); err != nil {
			t.Fatalf("%s After: %v", env.name, err)
		}
		s.Remove("interval")
		s.Remove("cron")
		s.Remove("once")
		clk.Set(time.Date(2026, 1, 1, 0, 6, 0, 0, time.UTC))
		if err := s.Every("interval", 10*time.Minute, fn); err != nil {
			t.Fatalf("%s re-register interval: %v", env.name, err)
		}
		if next, ok := s.Next("interval"); !ok || !next.Equal(time.Date(2026, 1, 1, 0, 16, 0, 0, time.UTC)) {
			t.Fatalf("%s interval next = %s ok=%v, want 00:16", env.name, next, ok)
		}
		if err := s.AddCron("cron", "*/5 * * * *", fn); err != nil {
			t.Fatalf("%s re-register cron: %v", env.name, err)
		}
		if next, ok := s.Next("cron"); !ok || !next.Equal(time.Date(2026, 1, 1, 0, 10, 0, 0, time.UTC)) {
			t.Fatalf("%s cron next = %s ok=%v, want 00:10", env.name, next, ok)
		}
		if err := s.After("once", 2*time.Minute, fn); err != nil {
			t.Fatalf("%s re-register once: %v", env.name, err)
		}
		if next, ok := s.Next("once"); !ok || !next.Equal(time.Date(2026, 1, 1, 0, 8, 0, 0, time.UTC)) {
			t.Fatalf("%s once next = %s ok=%v, want 00:08", env.name, next, ok)
		}
	})
}

// #532 显式取消/一次性任务语义：未重新注册时重启不复活显式取消；已完成一次性
// 任务重新注册后从新延迟开始；显式取消可由同名重注册重新激活。
func TestSchedulerDurableExplicitOneShotCancelSemanticsParity(t *testing.T) {
	forEachSchedulerBackend(t, func(t *testing.T, env *durableStoreEnv) {
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		clk := newFakeClock(now)
		own := newTestOwnership("node-a", 1, true)
		s := New(WithClock(clk.Now), WithState(env.store), WithOwnership(own))
		var canceledRuns atomic.Int32
		if err := s.After("operator-once", time.Hour, func(context.Context) error {
			canceledRuns.Add(1)
			return nil
		}); err != nil {
			t.Fatalf("%s After operator-once: %v", env.name, err)
		}
		s.Remove("operator-once")

		// 重启且不重新注册：状态保持 canceled/removed，推进时间也不会触发。
		restarted := New(WithClock(clk.Now), WithState(env.reopen()), WithOwnership(own))
		if st, ok := restarted.Status("operator-once"); !ok || !st.Canceled || !st.Removed {
			t.Fatalf("%s explicit cancel not persisted = %+v ok=%v", env.name, st, ok)
		}
		if jobs := restarted.Jobs(); len(jobs) != 0 {
			t.Fatalf("%s canceled job resurrected in Jobs = %v", env.name, jobs)
		}
		clk.Set(now.Add(2 * time.Hour))
		if err := restarted.RunDue(context.Background()); err != nil {
			t.Fatalf("%s RunDue canceled restart: %v", env.name, err)
		}
		if canceledRuns.Load() != 0 {
			t.Fatalf("%s canceled one-shot ran without re-registration: %d", env.name, canceledRuns.Load())
		}

		// 已完成一次性任务：Removed=true 但非显式 Cancel；重启只读仍保持结束态。
		clk.Set(now)
		var completedRuns atomic.Int32
		completed := New(WithClock(clk.Now), WithState(env.reopen()), WithOwnership(own))
		if err := completed.After("completed-once", time.Hour, func(context.Context) error {
			completedRuns.Add(1)
			return nil
		}); err != nil {
			t.Fatalf("%s After completed-once: %v", env.name, err)
		}
		clk.Set(now.Add(time.Hour))
		if err := completed.RunDue(context.Background()); err != nil {
			t.Fatalf("%s completed RunDue: %v", env.name, err)
		}
		if st, ok := completed.Status("completed-once"); !ok || !st.Removed || st.Canceled || st.Runs != 1 {
			t.Fatalf("%s completed status = %+v ok=%v", env.name, st, ok)
		}
		readOnly := New(WithClock(clk.Now), WithState(env.reopen()))
		if st, ok := readOnly.Status("completed-once"); !ok || !st.Removed || st.Canceled {
			t.Fatalf("%s completed restart status = %+v ok=%v", env.name, st, ok)
		}

		// 重新注册已完成一次性任务：按新 delay 重新计时，不沿用旧到期时间立即执行。
		rearmed := New(WithClock(clk.Now), WithState(env.reopen()), WithOwnership(own))
		if err := rearmed.After("completed-once", 30*time.Minute, func(context.Context) error {
			completedRuns.Add(1)
			return nil
		}); err != nil {
			t.Fatalf("%s re-register completed-once: %v", env.name, err)
		}
		if st, ok := rearmed.Status("completed-once"); !ok || st.Removed || st.Canceled {
			t.Fatalf("%s rearmed status = %+v ok=%v", env.name, st, ok)
		}
		if next, ok := rearmed.Next("completed-once"); !ok || !next.Equal(now.Add(90*time.Minute)) {
			t.Fatalf("%s rearmed next = %s ok=%v, want +30m from now", env.name, next, ok)
		}
		clk.Set(now.Add(90*time.Minute - time.Second))
		if err := rearmed.RunDue(context.Background()); err != nil {
			t.Fatalf("%s rearmed early RunDue: %v", env.name, err)
		}
		if completedRuns.Load() != 1 {
			t.Fatalf("%s rearmed ran early: runs=%d", env.name, completedRuns.Load())
		}
		clk.Set(now.Add(90 * time.Minute))
		if err := rearmed.RunDue(context.Background()); err != nil {
			t.Fatalf("%s rearmed due RunDue: %v", env.name, err)
		}
		if completedRuns.Load() != 2 {
			t.Fatalf("%s rearmed runs = %d, want 2", env.name, completedRuns.Load())
		}

		// 显式取消的一次性任务在同名重注册后重新激活并触发一次。
		reCanceled := New(WithClock(clk.Now), WithState(env.reopen()), WithOwnership(own))
		if err := reCanceled.After("operator-once", time.Hour, func(context.Context) error {
			canceledRuns.Add(1)
			return nil
		}); err != nil {
			t.Fatalf("%s re-register operator-once: %v", env.name, err)
		}
		if st, ok := reCanceled.Status("operator-once"); !ok || st.Canceled || st.Removed {
			t.Fatalf("%s operator-once reactivated status = %+v ok=%v", env.name, st, ok)
		}
		if next, ok := reCanceled.Next("operator-once"); !ok || !next.Equal(clk.Now().Add(time.Hour)) {
			t.Fatalf("%s operator-once next = %s ok=%v", env.name, next, ok)
		}
		clk.Set(clk.Now().Add(time.Hour))
		if err := reCanceled.RunDue(context.Background()); err != nil {
			t.Fatalf("%s operator-once RunDue: %v", env.name, err)
		}
		if canceledRuns.Load() != 1 {
			t.Fatalf("%s operator-once runs after re-register = %d, want 1", env.name, canceledRuns.Load())
		}
	})
}

// #532：非 owner（standby/预准备）重新注册终态任务时本地先激活；取得所有权
// 后的首次执行/同步必须补写 active 记录并正常触发，不能被旧终态覆盖回去。
func TestSchedulerDurableNonOwnerReregisterActivatesOnOwnership(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
	clk := newFakeClock(now)
	st := state.NewMemory()
	owned := newTestOwnership("node-a", 1, true)
	seed := New(WithClock(clk.Now), WithState(st), WithOwnership(owned))
	if err := seed.AddCron("workflow/r1/timer", "* * * * *", func(context.Context) error { return nil }); err != nil {
		t.Fatalf("seed AddCron: %v", err)
	}
	seed.RemoveByPrefix("workflow/")

	standbyOwn := newTestOwnership("node-a", 1, false)
	standby := New(WithClock(clk.Now), WithState(st), WithOwnership(standbyOwn))
	var runs atomic.Int32
	if err := standby.AddCron("workflow/r1/timer", "* * * * *", func(context.Context) error {
		runs.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("standby AddCron: %v", err)
	}
	if st, ok := standby.Status("workflow/r1/timer"); !ok || st.Canceled || st.Removed {
		t.Fatalf("standby local status = %+v ok=%v, want active", st, ok)
	}
	// 非 owner 不覆盖共享状态，仍保留旧候选终态，等待所有权转移后修复。
	readOnly := New(WithClock(clk.Now), WithState(st))
	if st, ok := readOnly.Status("workflow/r1/timer"); !ok || !st.Canceled || !st.Removed {
		t.Fatalf("shared standby status = %+v ok=%v, want persisted terminal before ownership", st, ok)
	}
	standbyOwn.Set("node-a", 1, true)
	clk.Set(time.Date(2026, 1, 1, 0, 1, 5, 0, time.UTC))
	if err := standby.RunDue(context.Background()); err != nil {
		t.Fatalf("standby RunDue after ownership: %v", err)
	}
	if runs.Load() != 1 {
		t.Fatalf("standby runs after ownership = %d, want 1", runs.Load())
	}
	reopened := New(WithClock(clk.Now), WithState(st))
	if st, ok := reopened.Status("workflow/r1/timer"); !ok || st.Canceled || st.Removed || st.Runs != 1 {
		t.Fatalf("persisted active after ownership = %+v ok=%v", st, ok)
	}
}

type faultSchedulerStore struct {
	state.Store
	mu   sync.Mutex
	fail func(namespace, key string, op string) error
}

func (s *faultSchedulerStore) setFail(fn func(namespace, key string, op string) error) {
	s.mu.Lock()
	s.fail = fn
	s.mu.Unlock()
}

func (s *faultSchedulerStore) failure(namespace, key, op string) error {
	s.mu.Lock()
	fn := s.fail
	s.mu.Unlock()
	if fn == nil {
		return nil
	}
	return fn(namespace, key, op)
}

func (s *faultSchedulerStore) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	if err := s.failure(namespace, key, "cas"); err != nil {
		return false, err
	}
	return s.Store.CAS(ctx, namespace, key, old, new)
}

func (s *faultSchedulerStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	if err := s.failure(namespace, key, "put"); err != nil {
		return err
	}
	return s.Store.Put(ctx, namespace, key, value, opts...)
}

func (s *faultSchedulerStore) Delete(ctx context.Context, namespace, key string) error {
	if err := s.failure(namespace, key, "delete"); err != nil {
		return err
	}
	return s.Store.Delete(ctx, namespace, key)
}

// #532 错误/故障路径：重新注册时持久化失败必须返回明确错误并回滚内存注册，
// 不得留下“Add 成功但任务不可见/不触发”的半状态。
func TestSchedulerDurableReregisterPersistFailureRollsBack(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clk := newFakeClock(now)
	base := state.NewMemory()
	fault := &faultSchedulerStore{Store: base}
	sentinel := errors.New("injected persist failure")
	var reported []error
	s := New(
		WithClock(clk.Now),
		WithState(fault),
		WithPersistError(func(err error) { reported = append(reported, err) }),
	)
	if err := s.Every("flaky", time.Hour, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("seed Every: %v", err)
	}
	s.Remove("flaky")
	if len(reported) != 0 {
		t.Fatalf("unexpected persist error after remove: %v", reported)
	}
	fault.setFail(func(namespace, key, op string) error {
		if op == "cas" && namespace == "scheduler" && key == "job/flaky" {
			return sentinel
		}
		return nil
	})
	err := s.Every("flaky", time.Hour, func(context.Context) error { return nil })
	if !errors.Is(err, sentinel) {
		t.Fatalf("re-register persist failure err = %v, want sentinel", err)
	}
	if st, ok := s.Status("flaky"); !ok || !st.Canceled || !st.Removed {
		t.Fatalf("failed re-register left half-state: %+v ok=%v", st, ok)
	}
	if jobs := s.Jobs(); len(jobs) != 0 {
		t.Fatalf("failed re-register exposed active job: %v", jobs)
	}
	readOnly := New(WithClock(clk.Now), WithState(base))
	if st, ok := readOnly.Status("flaky"); !ok || !st.Canceled || !st.Removed {
		t.Fatalf("persisted record changed on failed re-register: %+v ok=%v", st, ok)
	}

	// 故障恢复后重试重新注册成功并激活。
	fault.setFail(nil)
	if err := s.Every("flaky", time.Hour, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("retry re-register: %v", err)
	}
	if st, ok := s.Status("flaky"); !ok || st.Canceled || st.Removed {
		t.Fatalf("retry status = %+v ok=%v", st, ok)
	}
	if err := s.RunNow(context.Background(), "flaky"); err != nil {
		t.Fatalf("RunNow after retry: %v", err)
	}

	// Remove 持久化失败：仍立即停止本地触发并通过 OnPersistError 报告。
	reported = nil
	fault.setFail(func(namespace, key, op string) error {
		if op == "cas" && namespace == "scheduler" && key == "job/flaky" {
			return sentinel
		}
		return nil
	})
	s.Remove("flaky")
	if len(reported) == 0 || !errors.Is(reported[0], sentinel) {
		t.Fatalf("remove persist failure not reported: %v", reported)
	}
	if st, ok := s.Status("flaky"); !ok || !st.Canceled || !st.Removed {
		t.Fatalf("remove persist failure did not stop local job: %+v ok=%v", st, ok)
	}
	if err := s.RunNow(context.Background(), "flaky"); !errors.Is(err, ErrJobNotFound) {
		t.Fatalf("RunNow after failed remove persist = %v, want ErrJobNotFound", err)
	}
}

func TestSchedulerDurableCorruptStateIsolatedParity(t *testing.T) {
	forEachSchedulerBackend(t, func(t *testing.T, env *durableStoreEnv) {
		clk := newFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		own := newTestOwnership("node-a", 1, true)
		good := New(WithClock(clk.Now), WithState(env.store), WithOwnership(own))
		if err := good.Every("good", time.Hour, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("Every good: %v", err)
		}
		if err := good.RunNow(context.Background(), "good"); err != nil {
			t.Fatalf("RunNow good: %v", err)
		}
		if err := env.store.Put(context.Background(), "scheduler", "job/broken", []byte("{not-json")); err != nil {
			t.Fatalf("Put corrupt: %v", err)
		}
		var reported []error
		s := New(
			WithClock(clk.Now),
			WithState(env.reopen()),
			WithOwnership(own),
			WithPersistError(func(err error) { reported = append(reported, err) }),
		)
		if _, ok := s.Status("missing"); ok {
			t.Fatalf("%s missing status should be false", env.name)
		}
		if got := s.Stats().Corrupt; got != 1 {
			t.Fatalf("%s corrupt count = %d, want 1", env.name, got)
		}
		if len(reported) == 0 || !strings.Contains(reported[0].Error(), "corrupt") {
			t.Fatalf("%s reported errors = %v", env.name, reported)
		}
		st, ok := s.Status("good")
		if !ok || st.Runs != 1 {
			t.Fatalf("%s good status after corrupt isolated = %+v, ok=%v", env.name, st, ok)
		}
		if err := s.Every("after-corrupt", time.Hour, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("%s register after corrupt: %v", env.name, err)
		}
		// 重新注册回调后继续运行，历史保留。
		if err := s.Every("good", time.Hour, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("%s re-register good: %v", env.name, err)
		}
		if err := s.RunNow(context.Background(), "good"); err != nil {
			t.Fatalf("%s RunNow after corrupt: %v", env.name, err)
		}
		if st, _ := s.Status("good"); st.Runs != 2 {
			t.Fatalf("%s good runs after re-register = %d, want 2", env.name, st.Runs)
		}

		// 损坏/未来版本记录不能被新注册覆盖，必须返回 typed error 且保留原字节（#649）。
		corruptRaw, err := env.reopen().Get(context.Background(), "scheduler", "job/broken")
		if err != nil {
			t.Fatalf("%s read corrupt record: %v", env.name, err)
		}
		if err := s.Every("broken", time.Hour, func(context.Context) error { return nil }); !errors.Is(err, ErrRecordCorrupt) {
			t.Fatalf("%s overwrite corrupt err = %v, want ErrRecordCorrupt", env.name, err)
		}
		afterRaw, err := env.reopen().Get(context.Background(), "scheduler", "job/broken")
		if err != nil || string(afterRaw) != string(corruptRaw) {
			t.Fatalf("%s corrupt record changed = (%q, %v), want preserved %q", env.name, afterRaw, err, corruptRaw)
		}
		futureRaw := []byte(`{"schema_version":99,"name":"future"}`)
		if err := s.dur.store.Put(context.Background(), "scheduler", "job/future", futureRaw); err != nil {
			t.Fatalf("%s Put future: %v", env.name, err)
		}
		if err := s.Every("future", time.Hour, func(context.Context) error { return nil }); !errors.Is(err, ErrRecordIncompatible) {
			t.Fatalf("%s future record err = %v, want ErrRecordIncompatible", env.name, err)
		}
		if raw, err := s.dur.store.Get(context.Background(), "scheduler", "job/future"); err != nil || string(raw) != string(futureRaw) {
			t.Fatalf("%s future record changed = (%q, %v), want preserved", env.name, raw, err)
		}

		// 损坏 claim 记录必须隔离并阻止重复执行（fail-closed），不 panic。
		occ := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
		if err := s.dur.store.Put(context.Background(), "scheduler", schedulerClaimKey("good", occ), []byte("corrupt-claim")); err != nil {
			t.Fatalf("%s Put corrupt claim: %v", env.name, err)
		}
		claimed, err := s.claimOccurrenceFor(context.Background(), "good", occ, "node-a", 1)
		if err != nil || claimed {
			t.Fatalf("%s corrupt claim = claimed %v err %v, want false nil", env.name, claimed, err)
		}
	})
}

func TestSchedulerAtomicClaimConcurrentInstancesParity(t *testing.T) {
	forEachSchedulerBackend(t, func(t *testing.T, env *durableStoreEnv) {
		start := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
		clk := newFakeClock(start)
		ownA := newTestOwnership("node-a", 1, true)
		ownB := newTestOwnership("node-a", 1, true)
		// 并发 scheduler 实例共享同一 Store（真实进程中同账号共享 store；file/sqlite
		// 后端不支持跨进程并发写，由单账号 lease 保证单 writer）。
		a := New(WithClock(clk.Now), WithState(env.store), WithOwnership(ownA), WithMissedPolicy(MissedSkip))
		b := New(WithClock(clk.Now), WithState(env.store), WithOwnership(ownB), WithMissedPolicy(MissedSkip))
		var executions atomic.Int32
		fn := func(context.Context) error {
			executions.Add(1)
			return nil
		}
		if err := a.AddCron("minute", "* * * * *", fn); err != nil {
			t.Fatalf("%s AddCron a: %v", env.name, err)
		}
		// 第二个实例启动前加载同一持久化定义/历史。
		if err := b.AddCron("minute", "* * * * *", fn); err != nil {
			t.Fatalf("%s AddCron b: %v", env.name, err)
		}
		clk.Set(time.Date(2026, 1, 1, 0, 1, 5, 0, time.UTC))
		startCh := make(chan struct{})
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		for _, s := range []*Scheduler{a, b} {
			wg.Add(1)
			go func(s *Scheduler) {
				defer wg.Done()
				<-startCh
				errs <- s.RunDue(context.Background())
			}(s)
		}
		close(startCh)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil && !errors.Is(err, ErrStaleOwner) {
				t.Fatalf("%s concurrent RunDue error: %v", env.name, err)
			}
		}
		if got := executions.Load(); got != 1 {
			t.Fatalf("%s concurrent instances executed %d times for one occurrence, want exactly 1", env.name, got)
		}
		// 下一次触发由重新读取持久化状态的新实例继续执行（准点边界）。
		clk.Set(time.Date(2026, 1, 1, 0, 2, 0, 0, time.UTC))
		next := New(WithClock(clk.Now), WithState(env.reopen()), WithOwnership(newTestOwnership("node-a", 1, true)), WithMissedPolicy(MissedSkip))
		if err := next.AddCron("minute", "* * * * *", fn); err != nil {
			t.Fatalf("%s AddCron next: %v", env.name, err)
		}
		if err := next.RunDue(context.Background()); err != nil {
			t.Fatalf("%s second RunDue: %v", env.name, err)
		}
		if got := executions.Load(); got != 2 {
			t.Fatalf("%s runs after next tick = %d, want 2", env.name, got)
		}
	})
}

func TestSchedulerMissedPolicyDeterministicParity(t *testing.T) {
	policies := []struct {
		name      string
		policy    MissedPolicy
		max       int
		wantRuns  int
		wantStart []time.Time
		wantNext  time.Time
	}{
		{
			name:     "skip",
			policy:   MissedSkip,
			wantRuns: 0,
			wantNext: time.Date(2026, 1, 1, 0, 6, 0, 0, time.UTC),
		},
		{
			name:      "run-once",
			policy:    MissedRunOnce,
			wantRuns:  1,
			wantStart: []time.Time{time.Date(2026, 1, 1, 0, 5, 0, 0, time.UTC)},
			wantNext:  time.Date(2026, 1, 1, 0, 6, 0, 0, time.UTC),
		},
		{
			name:      "bounded-backfill",
			policy:    MissedBackfill,
			max:       2,
			wantRuns:  2,
			wantStart: []time.Time{time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC), time.Date(2026, 1, 1, 0, 2, 0, 0, time.UTC)},
			wantNext:  time.Date(2026, 1, 1, 0, 6, 0, 0, time.UTC),
		},
	}
	for _, tc := range policies {
		t.Run(tc.name, func(t *testing.T) {
			forEachSchedulerBackend(t, func(t *testing.T, env *durableStoreEnv) {
				clk := newFakeClock(time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC))
				own := newTestOwnership("node-a", 1, true)
				seed := New(WithClock(clk.Now), WithState(env.store), WithOwnership(own), WithMissedPolicy(tc.policy), WithMaxBackfill(tc.max))
				if err := seed.AddCron("minute", "* * * * *", func(context.Context) error { return nil }); err != nil {
					t.Fatalf("%s seed AddCron: %v", env.name, err)
				}
				// 模拟停机到 00:05:30（错过 00:01..00:05 共 5 个触发点）。
				clk.Set(time.Date(2026, 1, 1, 0, 5, 30, 0, time.UTC))
				var scheduled []time.Time
				var runs atomic.Int32
				s := New(
					WithClock(clk.Now),
					WithState(env.reopen()),
					WithOwnership(newTestOwnership("node-a", 1, true)),
					WithMissedPolicy(tc.policy),
					WithMaxBackfill(tc.max),
				)
				if err := s.AddCron("minute", "* * * * *", func(context.Context) error {
					runs.Add(1)
					scheduled = append(scheduled, clk.Now())
					return nil
				}); err != nil {
					t.Fatalf("%s restart AddCron: %v", env.name, err)
				}
				if err := s.RunDue(context.Background()); err != nil {
					t.Fatalf("%s RunDue: %v", env.name, err)
				}
				if int(runs.Load()) != tc.wantRuns {
					t.Fatalf("%s runs = %d, want %d", env.name, runs.Load(), tc.wantRuns)
				}
				history, _ := s.History("minute", 0)
				var gotScheduled []time.Time
				for _, rec := range history {
					if !rec.Skipped {
						gotScheduled = append(gotScheduled, rec.Scheduled)
					}
				}
				if len(gotScheduled) != len(tc.wantStart) {
					t.Fatalf("%s scheduled history = %v, want %v", env.name, gotScheduled, tc.wantStart)
				}
				for i, want := range tc.wantStart {
					if !gotScheduled[i].Equal(want) {
						t.Fatalf("%s scheduled[%d] = %s, want %s", env.name, i, gotScheduled[i], want)
					}
				}
				if next, ok := s.Next("minute"); !ok || !next.Equal(tc.wantNext) {
					t.Fatalf("%s next = %s ok=%v, want %s", env.name, next, ok, tc.wantNext)
				}
				stats := s.Stats()
				wantMissed := uint64(5 - tc.wantRuns)
				if stats.Missed != wantMissed {
					t.Fatalf("%s missed metric = %d, want %d", env.name, stats.Missed, wantMissed)
				}
				// 下一分钟正常触发一次。
				clk.Set(time.Date(2026, 1, 1, 0, 6, 1, 0, time.UTC))
				if err := s.RunDue(context.Background()); err != nil {
					t.Fatalf("%s next tick: %v", env.name, err)
				}
				if int(runs.Load()) != tc.wantRuns+1 {
					t.Fatalf("%s runs after next tick = %d, want %d", env.name, runs.Load(), tc.wantRuns+1)
				}
			})
		})
	}
}

func TestSchedulerMissedSkipSingleRecoveredOccurrence(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
	clk := newFakeClock(start)
	st := state.NewMemory()
	own := newTestOwnership("node-a", 1, true)
	seed := New(WithClock(clk.Now), WithState(st), WithOwnership(own), WithMissedPolicy(MissedSkip))
	if err := seed.AddCron("minute", "* * * * *", func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	clk.Set(time.Date(2026, 1, 1, 0, 1, 30, 0, time.UTC))
	var runs atomic.Int32
	s := New(WithClock(clk.Now), WithState(st), WithOwnership(own), WithMissedPolicy(MissedSkip))
	if err := s.AddCron("minute", "* * * * *", func(context.Context) error {
		runs.Add(1)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil { // Start 标记 recoveredDue
		t.Fatal(err)
	}
	defer stopScheduler(t, s)
	if err := s.RunDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if runs.Load() != 0 {
		t.Fatalf("skip policy ran single recovered missed occurrence: %d", runs.Load())
	}
	if got := s.Stats().Missed; got != 1 {
		t.Fatalf("missed metric = %d, want 1", got)
	}
	if next, ok := s.Next("minute"); !ok || !next.Equal(time.Date(2026, 1, 1, 0, 2, 0, 0, time.UTC)) {
		t.Fatalf("next = %s ok=%v", next, ok)
	}
	// 正常准点 tick 不受影响。
	clk.Set(time.Date(2026, 1, 1, 0, 2, 0, 0, time.UTC))
	if err := s.RunDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if runs.Load() != 1 {
		t.Fatalf("normal tick runs = %d, want 1", runs.Load())
	}
}

func TestSchedulerMissedBackfillNeverUnbounded(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
	clk := newFakeClock(now)
	st := state.NewMemory()
	own := newTestOwnership("node-a", 1, true)
	seed := New(WithClock(clk.Now), WithState(st), WithOwnership(own), WithMissedPolicy(MissedBackfill), WithMaxBackfill(2))
	if err := seed.AddCron("minute", "* * * * *", func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	// 跳过一个多月：不能无界重放。
	clk.Set(now.Add(31 * 24 * time.Hour))
	var runs atomic.Int32
	var starts []time.Time
	s := New(WithClock(clk.Now), WithState(st), WithOwnership(own), WithMissedPolicy(MissedBackfill), WithMaxBackfill(2))
	if err := s.AddCron("minute", "* * * * *", func(context.Context) error {
		runs.Add(1)
		starts = append(starts, s.now())
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RunDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if runs.Load() != 2 {
		t.Fatalf("backfill runs = %d, want bounded 2", runs.Load())
	}
	history, _ := s.History("minute", 0)
	n := 0
	for _, r := range history {
		if !r.Skipped {
			n++
			if r.Scheduled.After(clk.Now()) {
				t.Fatalf("replayed future occurrence %s", r.Scheduled)
			}
		}
	}
	if n != 2 {
		t.Fatalf("history runs = %d, want 2", n)
	}
	if next, ok := s.Next("minute"); !ok || !next.After(clk.Now()) {
		t.Fatalf("next = %s ok=%v, want > now", next, ok)
	}
}

func TestSchedulerEpochFencingRejectsStaleCommitParity(t *testing.T) {
	forEachSchedulerBackend(t, func(t *testing.T, env *durableStoreEnv) {
		start := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
		clk := newFakeClock(start)
		ownA := newTestOwnership("node-a", 1, true)
		a := New(WithClock(clk.Now), WithState(env.store), WithOwnership(ownA), WithMissedPolicy(MissedSkip))
		started := make(chan struct{})
		release := make(chan struct{})
		var effects atomic.Int32
		if err := a.AddCronWithOptions("singleton", "* * * * *", CronJobOptions{Singleton: true}, func(ctx context.Context) error {
			effects.Add(1)
			close(started)
			<-release
			return nil
		}); err != nil {
			t.Fatalf("%s AddCron: %v", env.name, err)
		}
		clk.Set(time.Date(2026, 1, 1, 0, 1, 5, 0, time.UTC))
		done := make(chan error, 1)
		go func() { done <- a.RunDue(context.Background()) }()
		select {
		case <-started:
		case err := <-done:
			t.Fatalf("%s A RunDue returned before job start: %v; stats=%+v next=%v", env.name, err, a.Stats(), func() time.Time { n, _ := a.Next("singleton"); return n }())
		case <-time.After(5 * time.Second):
			t.Fatalf("%s A job did not start (deadlock guard); stats=%+v", env.name, a.Stats())
		}

		// A 失去租约；B 以更高 epoch 接管并重放/执行。
		ownA.Set("node-a", 1, false)
		ownB := newTestOwnership("node-b", 2, true)
		// B 接管后重放同一错过触发点（run-once），验证旧 epoch claim 可有限回收。
		b := New(WithClock(clk.Now), WithState(env.reopen()), WithOwnership(ownB), WithMissedPolicy(MissedRunOnce))
		var bRuns atomic.Int32
		if err := b.AddCronWithOptions("singleton", "* * * * *", CronJobOptions{Singleton: true}, func(context.Context) error {
			bRuns.Add(1)
			return nil
		}); err != nil {
			t.Fatalf("%s B AddCron: %v", env.name, err)
		}
		if err := b.RunDue(context.Background()); err != nil {
			t.Fatalf("%s B RunDue: %v", env.name, err)
		}
		if bRuns.Load() != 1 {
			t.Fatalf("%s new owner runs = %d, want 1 (reclaim stale epoch claim bounded)", env.name, bRuns.Load())
		}
		close(release)
		if err := <-done; !errors.Is(err, ErrStaleOwner) {
			t.Fatalf("%s stale owner RunDue err = %v, want ErrStaleOwner", env.name, err)
		}
		if got := a.Stats().StaleCommits; got == 0 {
			t.Fatalf("%s stale commit metric = 0, want >0", env.name)
		}
		// 共享状态保留新 owner 的记录，不被旧 owner 的迟到成功结果覆盖。
		read := New(WithClock(clk.Now), WithState(env.reopen()))
		st, ok := read.Status("singleton")
		if !ok || st.Runs != 1 || !st.LastSuccess {
			t.Fatalf("%s persisted status after stale commit = %+v, ok=%v", env.name, st, ok)
		}
		hist, _ := read.History("singleton", 0)
		if len(hist) != 1 || !hist[0].Success {
			t.Fatalf("%s persisted history after stale commit = %+v", env.name, hist)
		}

		// 非 owner（owned=false）不得执行效果，手动 RunNow 也被拒绝。
		ownC := newTestOwnership("node-c", 3, false)
		c := New(WithClock(clk.Now), WithState(env.reopen()), WithOwnership(ownC), WithMissedPolicy(MissedRunOnce))
		var cRuns atomic.Int32
		if err := c.AddCron("singleton", "* * * * *", func(context.Context) error {
			cRuns.Add(1)
			return nil
		}); err != nil {
			t.Fatalf("%s C AddCron: %v", env.name, err)
		}
		clk.Set(time.Date(2026, 1, 1, 0, 2, 5, 0, time.UTC))
		if err := c.RunDue(context.Background()); err != nil {
			t.Fatalf("%s C RunDue: %v", env.name, err)
		}
		if cRuns.Load() != 0 {
			t.Fatalf("%s non-owner executed %d times", env.name, cRuns.Load())
		}
		if err := c.RunNow(context.Background(), "singleton"); !errors.Is(err, ErrNotOwner) {
			t.Fatalf("%s non-owner RunNow = %v, want ErrNotOwner", env.name, err)
		}
		if c.Stats().LeaderSkips == 0 {
			t.Fatalf("%s leader skip metric = 0", env.name)
		}
		if effects.Load() != 1 {
			t.Fatalf("%s total effects = %d, want 1 (only original owner)", env.name, effects.Load())
		}
	})
}

func TestSchedulerRetentionBoundsAndCleanupParity(t *testing.T) {
	forEachSchedulerBackend(t, func(t *testing.T, env *durableStoreEnv) {
		clk := newFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		own := newTestOwnership("node-a", 1, true)
		s := New(
			WithClock(clk.Now),
			WithState(env.store),
			WithOwnership(own),
			WithHistoryLimit(2),
			WithMaxRetainedJobs(2),
			WithHistoryRetention(time.Hour),
		)
		for i := range 4 {
			name := fmt.Sprintf("j%d", i)
			if err := s.Every(name, time.Hour, func(context.Context) error { return nil }); err != nil {
				t.Fatalf("%s register %s: %v", env.name, name, err)
			}
			for range 3 {
				if err := s.RunNow(context.Background(), name); err != nil {
					t.Fatalf("%s RunNow %s: %v", env.name, name, err)
				}
			}
		}
		// 将 j0/j1 显式移除为终态；活跃 j2/j3 必须保留（#892）。
		s.Remove("j0")
		s.Remove("j1")
		// 推进时钟触发历史时间保留淘汰。
		clk.Set(clk.Now().Add(2 * time.Hour))
		if err := s.RunNow(context.Background(), "j3"); err != nil {
			t.Fatalf("%s RunNow after retention: %v", env.name, err)
		}
		history, _ := s.History("j3", 0)
		if len(history) != 1 {
			t.Fatalf("%s history after age retention = %d, want 1", env.name, len(history))
		}
		if got := s.Stats().RetentionCleanup; got == 0 {
			t.Fatalf("%s retention cleanup metric = 0", env.name)
		}
		if err := s.Start(); err != nil {
			t.Fatalf("%s Start: %v", env.name, err)
		}
		defer stopScheduler(t, s)
		items, err := env.store.List(context.Background(), "scheduler", "job/", 0)
		if err != nil {
			t.Fatalf("%s List: %v", env.name, err)
		}
		if len(items) > 2 {
			t.Fatalf("%s persisted jobs = %d, want <= 2 (max_jobs)", env.name, len(items))
		}
		maxHistory := 0
		for _, item := range items {
			rec, decErr := s.decodeJobRecord(item.Value)
			if decErr != nil {
				t.Fatalf("%s decode: %v", env.name, decErr)
			}
			if len(rec.History) > 2 {
				maxHistory = len(rec.History)
			}
		}
		if maxHistory > 2 {
			t.Fatalf("%s persisted history = %d, want <= 2", env.name, maxHistory)
		}
	})
}

// TestSchedulerDurableLongRunBoundedState 是长期稳定性测试：虚拟/假时钟推进
// 300 个 cron 触发点，验证历史、claim 记录与持久状态增长有界，且清理指标生效。
func TestSchedulerDurableLongRunBoundedState(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
	clk := newFakeClock(start)
	st := state.NewMemory()
	own := newTestOwnership("node-a", 1, true)
	const (
		iterations   = 300
		historyLimit = 10
	)
	s := New(
		WithClock(clk.Now),
		WithState(st),
		WithOwnership(own),
		WithMissedPolicy(MissedSkip),
		WithHistoryLimit(historyLimit),
		WithClaimRetention(30*time.Minute),
		WithMaxRetainedJobs(8),
	)
	if err := s.AddCron("minute", "* * * * *", func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= iterations; i++ {
		clk.Set(start.Add(time.Duration(i) * time.Minute))
		if err := s.RunDue(context.Background()); err != nil {
			t.Fatalf("RunDue %d: %v", i, err)
		}
	}
	status, ok := s.Status("minute")
	if !ok || status.Runs != iterations || status.Failures != 0 {
		t.Fatalf("status = %+v, want runs=%d", status, iterations)
	}
	history, _ := s.History("minute", 0)
	if len(history) != historyLimit {
		t.Fatalf("history len = %d, want bounded %d", len(history), historyLimit)
	}
	claims, err := st.List(context.Background(), "scheduler", "claim/", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(claims) > 128 {
		t.Fatalf("claim records = %d, want bounded by retention cleanup", len(claims))
	}
	if got := s.Stats().RetentionCleanup; got == 0 {
		t.Fatalf("retention cleanup metric = 0")
	}
	items, err := st.List(context.Background(), "scheduler", "job/", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("persisted jobs = %d, want 1", len(items))
	}
}

func TestSchedulerShutdownCancelsInflightAndStopsTimers(t *testing.T) {
	leaktest.Check(t)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	v := clock.NewVirtual(start)
	st := state.NewMemory()
	own := newTestOwnership("node-a", 1, true)
	s := New(WithTimeSource(v), WithState(st), WithOwnership(own), WithMissedPolicy(MissedSkip))
	started := make(chan struct{})
	canceled := make(chan error, 1)
	if err := s.Every("slow", time.Hour, func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		canceled <- ctx.Err()
		return ctx.Err()
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	if err := v.Advance(time.Hour); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("job did not start")
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	select {
	case err := <-canceled:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("in-flight ctx err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight job was not canceled")
	}
	if pending := v.Pending(); pending != 0 {
		t.Fatalf("virtual timers pending after Stop = %d", pending)
	}
	if _, ok := s.Status("slow"); !ok {
		t.Fatal("status missing after Stop")
	}
}
