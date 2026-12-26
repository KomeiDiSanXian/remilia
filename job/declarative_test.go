package job

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type faultStateStore struct {
	state.Store
	failCASKey    string
	failDeleteKey string
}

func (s *faultStateStore) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	if s.failCASKey != "" && key == s.failCASKey {
		return false, errors.New("injected CAS failure")
	}
	return s.Store.CAS(ctx, namespace, key, old, new)
}

func (s *faultStateStore) Delete(ctx context.Context, namespace, key string) error {
	if s.failDeleteKey != "" && key == s.failDeleteKey {
		return errors.New("injected delete failure")
	}
	return s.Store.Delete(ctx, namespace, key)
}

func TestManagerReplaceDeclarativeValidatesReplacesIdempotentlyAndPreservesOtherJobs(t *testing.T) {
	now := time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)
	fake := newFakeScheduler()
	m := NewManager(WithScheduler(fake), WithClock(func() time.Time { return now }))
	if err := m.Register(Spec{ID: "manual"}, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("Register manual: %v", err)
	}
	fn := func(context.Context) error { return nil }
	old := []Spec{
		{ID: "a", Schedule: "* * * * *"},
		{ID: "b", Schedule: "0 * * * *"},
	}
	for _, spec := range old {
		if err := m.Register(spec, fn); err != nil {
			t.Fatalf("Register %s: %v", spec.ID, err)
		}
	}
	if err := m.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = m.Stop(ctx)
	})
	for _, name := range []string{"jobs/a", "jobs/b"} {
		if !fake.Has(name) {
			t.Fatalf("missing initial schedule %s: %v", name, fake.schedules)
		}
	}

	next := []Spec{
		{ID: "a", Schedule: "*/5 * * * *"},
		{ID: "c", Schedule: "@hourly"},
	}
	if err := m.ReplaceDeclarative([]string{"a", "b"}, next, fn); err != nil {
		t.Fatalf("ReplaceDeclarative: %v", err)
	}
	if !fake.Has("jobs/a") || !fake.Has("jobs/c") || fake.Has("jobs/b") {
		t.Fatalf("schedules after replace = %v", fake.schedules)
	}
	fake.mu.Lock()
	exprA := fake.schedules["jobs/a"]
	fake.mu.Unlock()
	if exprA != "*/5 * * * *" {
		t.Fatalf("jobs/a expression = %q", exprA)
	}
	if _, ok := m.Status("b"); ok {
		t.Fatal("removed declarative job b still present")
	}
	if st, ok := m.Status("a"); !ok || st.Schedule != "*/5 * * * *" {
		t.Fatalf("updated job a = %+v ok=%v", st, ok)
	}
	if _, ok := m.Status("c"); !ok {
		t.Fatal("new declarative job c missing")
	}
	if _, ok := m.Status("manual"); !ok {
		t.Fatal("non-declarative job manual was removed")
	}
	if got := len(m.List()); got != 3 {
		t.Fatalf("List len = %d, want 3", got)
	}

	// 重复应用相同定义必须幂等：不重建定时器、不重复条目。
	if err := m.ReplaceDeclarative([]string{"a", "c"}, next, fn); err != nil {
		t.Fatalf("idempotent ReplaceDeclarative: %v", err)
	}
	if got := len(m.List()); got != 3 {
		t.Fatalf("List len after repeat = %d", got)
	}
	if !fake.Has("jobs/a") || !fake.Has("jobs/c") || fake.Has("jobs/b") {
		t.Fatalf("schedules after repeat = %v", fake.schedules)
	}

	// 校验失败不改任何状态/调度。
	if err := m.ReplaceDeclarative([]string{"a", "c"}, []Spec{{ID: "bad", Schedule: "* * *"}}, fn); err == nil {
		t.Fatal("invalid schedule accepted")
	}
	if err := m.ReplaceDeclarative([]string{"a", "c"}, []Spec{{ID: "dup", Schedule: "@daily"}, {ID: "dup", Schedule: "@hourly"}}, fn); err == nil {
		t.Fatal("duplicate declarative IDs accepted")
	}
	if err := m.ReplaceDeclarative([]string{"a", "c"}, []Spec{{ID: "manual", Schedule: "@daily"}}, fn); !errors.Is(err, ErrAlreadyRegistered) {
		t.Fatalf("conflict with manual job err = %v, want ErrAlreadyRegistered", err)
	}
	if !fake.Has("jobs/a") || !fake.Has("jobs/c") {
		t.Fatalf("failed validation changed schedules: %v", fake.schedules)
	}
	if _, ok := m.Status("a"); !ok {
		t.Fatal("failed validation removed a")
	}
	if _, ok := m.Status("c"); !ok {
		t.Fatal("failed validation removed c")
	}
}

func TestManagerReplaceDeclarativeRejectsRunningJob(t *testing.T) {
	// #729：拒绝替换运行中任务的屏障在 synctest 气泡内验证；失败路径同样释放任务。
	synctest.Test(t, func(t *testing.T) {
		fake := newFakeScheduler()
		m := NewManager(WithScheduler(fake), WithClock(func() time.Time { return time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC) }))
		fn := func(context.Context) error { return nil }
		if err := m.Register(Spec{ID: "run", Schedule: "* * * * *"}, fn); err != nil {
			t.Fatalf("Register: %v", err)
		}
		if err := m.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = m.Stop(ctx)
		})
		started := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseNow := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(releaseNow)
		if err := m.Register(Spec{ID: "block"}, func(context.Context) error {
			close(started)
			<-release
			return nil
		}); err != nil {
			t.Fatalf("Register block: %v", err)
		}
		done := make(chan error, 1)
		go func() { done <- m.Run(context.Background(), "block") }()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("blocking job did not start (test barrier)")
		}
		err := m.ReplaceDeclarative([]string{"block"}, []Spec{{ID: "block", Schedule: "@hourly"}}, fn)
		if !errors.Is(err, ErrOverlap) {
			releaseNow()
			<-done
			t.Fatalf("running job replacement err = %v, want ErrOverlap", err)
		}
		releaseNow()
		if runErr := <-done; runErr != nil {
			t.Fatalf("block Run: %v", runErr)
		}
		if _, ok := m.Status("block"); !ok {
			t.Fatal("running job removed after rejected replace")
		}
	})
}

func TestManagerReplaceDeclarativeRollsBackOnPersistenceFailure(t *testing.T) {
	now := time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)
	fake := newFakeScheduler()
	mem := &faultStateStore{Store: state.NewMemory()}
	m := NewManager(
		WithScheduler(fake),
		WithClock(func() time.Time { return now }),
		WithState(mem),
		WithOwnership(newDurableOwnership("node-a", 1, true)),
	)
	fn := func(context.Context) error { return nil }
	if err := m.Register(Spec{ID: "keep", Schedule: "* * * * *"}, fn); err != nil {
		t.Fatalf("Register keep: %v", err)
	}
	if err := m.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = m.Stop(ctx)
	})

	mem.failCASKey = "job/new"
	err := m.ReplaceDeclarative([]string{"keep"}, []Spec{
		{ID: "keep", Schedule: "*/2 * * * *"},
		{ID: "new", Schedule: "@hourly"},
	}, fn)
	if err == nil {
		t.Fatal("persistence failure not returned")
	}
	if st, ok := m.Status("keep"); !ok || st.Schedule != "* * * * *" {
		t.Fatalf("keep after rollback = %+v ok=%v", st, ok)
	}
	if _, ok := m.Status("new"); ok {
		t.Fatal("failed new job remains in manager")
	}
	fake.mu.Lock()
	expr := fake.schedules["jobs/keep"]
	_, hasNew := fake.schedules["jobs/new"]
	fake.mu.Unlock()
	if expr != "* * * * *" || hasNew {
		t.Fatalf("schedules after rollback = %v", fake.schedules)
	}

	// 删除持久化记录失败也必须回滚移除与新增。
	if err := m.ReplaceDeclarative([]string{"keep"}, []Spec{
		{ID: "keep", Schedule: "* * * * *"},
		{ID: "second", Schedule: "@daily"},
	}, fn); err != nil {
		t.Fatalf("establish second job: %v", err)
	}
	mem.failCASKey = ""
	mem.failDeleteKey = "job/keep"
	err = m.ReplaceDeclarative([]string{"keep", "second"}, []Spec{{ID: "third", Schedule: "@daily"}}, fn)
	if err == nil || !strings.Contains(err.Error(), "delete") {
		t.Fatalf("delete failure err = %v", err)
	}
	for _, id := range []string{"keep", "second"} {
		if _, ok := m.Status(id); !ok {
			t.Fatalf("job %s missing after delete rollback", id)
		}
	}
	if _, ok := m.Status("third"); ok {
		t.Fatal("third job remains after delete failure")
	}
	for _, name := range []string{"jobs/keep", "jobs/second"} {
		if !fake.Has(name) {
			t.Fatalf("schedule %s missing after delete rollback", name)
		}
	}
	if fake.Has("jobs/third") {
		t.Fatalf("jobs/third remains after delete rollback: %v", fake.schedules)
	}
}

func TestManagerReplaceDeclarativePersistsAcrossRestart(t *testing.T) {
	forEachJobBackend(t, func(t *testing.T, env *jobStoreEnv) {
		now := time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)
		own := newDurableOwnership("node-a", 1, true)
		fake := newFakeScheduler()
		m := NewManager(
			WithScheduler(fake),
			WithClock(func() time.Time { return now }),
			WithState(env.store),
			WithOwnership(own),
		)
		fn := func(context.Context) error { return nil }
		if err := m.Register(Spec{ID: "old", Schedule: "* * * * *"}, fn); err != nil {
			t.Fatalf("%s Register old: %v", env.name, err)
		}
		if err := m.Start(); err != nil {
			t.Fatalf("%s Start: %v", env.name, err)
		}
		if err := m.ReplaceDeclarative([]string{"old"}, []Spec{{ID: "kept", Schedule: "@hourly"}}, fn); err != nil {
			t.Fatalf("%s Replace: %v", env.name, err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_ = m.Stop(ctx)
		cancel()

		reopened := env.reopen()
		fake2 := newFakeScheduler()
		m2 := NewManager(
			WithScheduler(fake2),
			WithClock(func() time.Time { return now }),
			WithState(reopened),
			WithOwnership(newDurableOwnership("node-a", 1, true)),
		)
		if err := m2.Register(Spec{ID: "kept", Schedule: "@hourly"}, fn); err != nil {
			t.Fatalf("%s re-Register kept: %v", env.name, err)
		}
		if err := m2.Start(); err != nil {
			t.Fatalf("%s restart: %v", env.name, err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = m2.Stop(ctx)
		})
		if _, ok := m2.Status("old"); ok {
			t.Fatalf("%s removed job old resurrected after restart", env.name)
		}
		if _, ok := m2.Status("kept"); !ok {
			t.Fatalf("%s kept job missing after restart", env.name)
		}
	})
}
