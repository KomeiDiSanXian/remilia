package job

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/encrypted"
)

// #685：回滚精确恢复同样覆盖加密状态包装后端（逻辑明文记录字节不变）。
func TestManagerReplaceDeclarativeRollbackEncrypted685(t *testing.T) {
	ring, err := envelope.NewKeyring("k1", envelope.Key{ID: "k1", Material: bytes.Repeat([]byte{0x61}, 32)})
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	inner := state.NewMemory()
	open := func() state.Store {
		enc, err := encrypted.New(inner, encrypted.Config{Scope: "acct/685", Keyring: ring})
		if err != nil {
			t.Fatalf("encrypted.New: %v", err)
		}
		return enc
	}
	now := time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)
	fault := &jobFaultStore{Store: open()}
	own := newDurableOwnership("node-a", 1, true)
	fake := newFakeScheduler()
	m := NewManager(
		WithScheduler(fake),
		WithClock(func() time.Time { return now }),
		WithState(fault),
		WithOwnership(own),
		WithHistoryLimit(5),
	)
	fn := func(context.Context) error { return nil }
	if err := m.Register(Spec{ID: "manual"}, fn); err != nil {
		t.Fatal(err)
	}
	if err := m.Register(Spec{ID: "keep", Schedule: "* * * * *"}, fn); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = m.Stop(ctx)
	})
	if err := m.Run(context.Background(), "keep"); err != nil {
		t.Fatal(err)
	}
	keepRaw := append([]byte(nil), rawJobRecord(t, open(), "keep")...)
	manualRaw := append([]byte(nil), rawJobRecord(t, open(), "manual")...)
	sentinelCAS := errors.New("injected encrypted CAS failure")
	fault.setFail(func(namespace, key, op string) error {
		if op == "cas" && namespace == "jobs" && key == jobStateKey("new") {
			return sentinelCAS
		}
		return nil
	})
	err = m.ReplaceDeclarative([]string{"keep"}, []Spec{
		{ID: "keep", Schedule: "*/5 * * * *"},
		{ID: "new", Schedule: "@daily"},
	}, fn)
	if !errors.Is(err, sentinelCAS) {
		t.Fatalf("encrypted Replace err = %v, want injected CAS failure", err)
	}
	reopened := open()
	if got := rawJobRecord(t, reopened, "keep"); !bytes.Equal(got, keepRaw) {
		t.Fatalf("encrypted persisted keep changed after rollback:\n got=%s\nwant=%s", got, keepRaw)
	}
	if got := rawJobRecord(t, reopened, "manual"); !bytes.Equal(got, manualRaw) {
		t.Fatalf("encrypted manual changed after rollback")
	}
	if _, err := reopened.Get(context.Background(), "jobs", jobStateKey("new")); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("encrypted new record after rollback err = %v, want ErrNotFound", err)
	}
	readOnly := NewManager(WithClock(func() time.Time { return now }), WithState(reopened), WithHistoryLimit(5))
	if st, ok := readOnly.Status("keep"); !ok || st.Schedule != "* * * * *" || st.Runs != 1 {
		t.Fatalf("encrypted reopened keep after rollback = %+v ok=%v", st, ok)
	}

	sentinelDelete := errors.New("injected encrypted delete failure")
	fault.setFail(func(namespace, key, op string) error {
		if op == "delete" && namespace == "jobs" && key == jobStateKey("keep") {
			return sentinelDelete
		}
		return nil
	})
	err = m.ReplaceDeclarative([]string{"keep"}, []Spec{{ID: "third", Schedule: "@daily"}}, fn)
	if !errors.Is(err, sentinelDelete) {
		t.Fatalf("encrypted delete failure err = %v, want injected delete failure", err)
	}
	reopened = open()
	if got := rawJobRecord(t, reopened, "keep"); !bytes.Equal(got, keepRaw) {
		t.Fatalf("encrypted keep changed after delete rollback")
	}
	if _, err := reopened.Get(context.Background(), "jobs", jobStateKey("third")); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("encrypted third after rollback err = %v, want ErrNotFound", err)
	}
}

// #685：ReplaceDeclarative 回滚必须按精确旧字节恢复持久记录，不能因本次覆盖/删除后
// 用旧 persistedRaw 做 CAS 而丢失旧作业。
type jobFaultStore struct {
	state.Store
	mu   sync.Mutex
	fail func(namespace, key, op string) error
}

func (s *jobFaultStore) setFail(fn func(namespace, key, op string) error) {
	s.mu.Lock()
	s.fail = fn
	s.mu.Unlock()
}

func (s *jobFaultStore) failure(namespace, key, op string) error {
	s.mu.Lock()
	fn := s.fail
	s.mu.Unlock()
	if fn == nil {
		return nil
	}
	return fn(namespace, key, op)
}

func (s *jobFaultStore) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	if err := s.failure(namespace, key, "cas"); err != nil {
		return false, err
	}
	return s.Store.CAS(ctx, namespace, key, old, new)
}

func (s *jobFaultStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	if err := s.failure(namespace, key, "put"); err != nil {
		return err
	}
	return s.Store.Put(ctx, namespace, key, value, opts...)
}

func (s *jobFaultStore) Delete(ctx context.Context, namespace, key string) error {
	if err := s.failure(namespace, key, "delete"); err != nil {
		return err
	}
	return s.Store.Delete(ctx, namespace, key)
}

func rawJobRecord(t *testing.T, store state.Store, id string) []byte {
	t.Helper()
	raw, err := store.Get(context.Background(), "jobs", jobStateKey(id))
	if err != nil {
		t.Fatalf("Get persisted job %s: %v", id, err)
	}
	return raw
}

func TestManagerReplaceDeclarativeRollbackRestoresDurableRecords685(t *testing.T) {
	forEachJobBackend(t, func(t *testing.T, env *jobStoreEnv) {
		now := time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)
		clk := &testClock{now: now}
		fault := &jobFaultStore{Store: env.store}
		own := newDurableOwnership("node-a", 1, true)
		fake := newFakeScheduler()
		m := NewManager(
			WithScheduler(fake),
			WithClock(clk.Now),
			WithState(fault),
			WithOwnership(own),
			WithHistoryLimit(5),
		)
		fn := func(context.Context) error { return nil }
		if err := m.Register(Spec{ID: "manual"}, fn); err != nil {
			t.Fatalf("%s Register manual: %v", env.name, err)
		}
		if err := m.Register(Spec{ID: "keep", Schedule: "* * * * *"}, fn); err != nil {
			t.Fatalf("%s Register keep: %v", env.name, err)
		}
		if err := m.Register(Spec{ID: "drop", Schedule: "@hourly"}, fn); err != nil {
			t.Fatalf("%s Register drop: %v", env.name, err)
		}
		if err := m.Start(); err != nil {
			t.Fatalf("%s Start: %v", env.name, err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = m.Stop(ctx)
		})
		if err := m.Run(context.Background(), "keep"); err != nil {
			t.Fatalf("%s Run keep: %v", env.name, err)
		}

		keepRaw := append([]byte(nil), rawJobRecord(t, env.reopen(), "keep")...)
		dropRaw := append([]byte(nil), rawJobRecord(t, env.reopen(), "drop")...)
		manualRaw := append([]byte(nil), rawJobRecord(t, env.reopen(), "manual")...)

		sentinelCAS := errors.New("injected replace CAS failure")
		fault.setFail(func(namespace, key, op string) error {
			if op == "cas" && namespace == "jobs" && key == jobStateKey("new") {
				return sentinelCAS
			}
			return nil
		})
		err := m.ReplaceDeclarative([]string{"keep", "drop"}, []Spec{
			{ID: "keep", Schedule: "*/5 * * * *"},
			{ID: "new", Schedule: "@daily"},
		}, fn)
		if !errors.Is(err, sentinelCAS) {
			t.Fatalf("%s Replace error = %v, want injected CAS failure", env.name, err)
		}
		if st, ok := m.Status("keep"); !ok || st.Schedule != "* * * * *" || st.Runs != 1 {
			t.Fatalf("%s keep memory after rollback = %+v ok=%v", env.name, st, ok)
		}
		if st, ok := m.Status("drop"); !ok || st.Schedule != "@hourly" {
			t.Fatalf("%s drop memory after rollback = %+v ok=%v", env.name, st, ok)
		}
		if _, ok := m.Status("new"); ok {
			t.Fatalf("%s failed new job remained in memory", env.name)
		}
		if _, ok := m.Status("manual"); !ok {
			t.Fatalf("%s untouched manual job disappeared", env.name)
		}
		fake.mu.Lock()
		exprKeep := fake.schedules["jobs/keep"]
		_, hasDrop := fake.schedules["jobs/drop"]
		_, hasNew := fake.schedules["jobs/new"]
		fake.mu.Unlock()
		if exprKeep != "* * * * *" || !hasDrop || hasNew {
			t.Fatalf("%s schedules after rollback keep=%q drop=%v new=%v", env.name, exprKeep, hasDrop, hasNew)
		}

		reopened := env.reopen()
		if got := rawJobRecord(t, reopened, "keep"); !bytes.Equal(got, keepRaw) {
			t.Fatalf("%s persisted keep bytes changed after rollback:\n got=%s\nwant=%s", env.name, got, keepRaw)
		}
		if got := rawJobRecord(t, reopened, "drop"); !bytes.Equal(got, dropRaw) {
			t.Fatalf("%s persisted drop bytes changed after rollback:\n got=%s\nwant=%s", env.name, got, dropRaw)
		}
		if got := rawJobRecord(t, reopened, "manual"); !bytes.Equal(got, manualRaw) {
			t.Fatalf("%s untouched manual bytes changed after rollback", env.name)
		}
		if _, err := reopened.Get(context.Background(), "jobs", jobStateKey("new")); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("%s new job record after rollback err = %v, want ErrNotFound", env.name, err)
		}
		readOnly := NewManager(WithClock(clk.Now), WithState(env.reopen()), WithHistoryLimit(5))
		st, ok := readOnly.Status("keep")
		if !ok || st.Schedule != "* * * * *" || st.Runs != 1 || !st.LastSuccess {
			t.Fatalf("%s reopened keep after rollback = %+v ok=%v", env.name, st, ok)
		}
		if hist, ok := readOnly.History("keep", 0); !ok || len(hist) != 1 || !hist[0].Success {
			t.Fatalf("%s reopened keep history after rollback = %+v ok=%v", env.name, hist, ok)
		}

		// 删除旧作业失败：已加入的新作业必须删除，旧作业仍保持原持久字节。
		sentinelDelete := errors.New("injected replace delete failure")
		fault.setFail(func(namespace, key, op string) error {
			if op == "delete" && namespace == "jobs" && key == jobStateKey("drop") {
				return sentinelDelete
			}
			return nil
		})
		err = m.ReplaceDeclarative([]string{"drop"}, []Spec{{ID: "third", Schedule: "@daily"}}, fn)
		if !errors.Is(err, sentinelDelete) {
			t.Fatalf("%s delete failure Replace err = %v, want injected delete failure", env.name, err)
		}
		if _, ok := m.Status("third"); ok {
			t.Fatalf("%s third job remained after delete rollback", env.name)
		}
		if _, ok := m.Status("drop"); !ok {
			t.Fatalf("%s drop job missing after delete rollback", env.name)
		}
		reopened = env.reopen()
		if got := rawJobRecord(t, reopened, "drop"); !bytes.Equal(got, dropRaw) {
			t.Fatalf("%s drop bytes changed after delete rollback", env.name)
		}
		if got := rawJobRecord(t, reopened, "keep"); !bytes.Equal(got, keepRaw) {
			t.Fatalf("%s keep bytes changed after delete rollback", env.name)
		}
		if got := rawJobRecord(t, reopened, "manual"); !bytes.Equal(got, manualRaw) {
			t.Fatalf("%s manual bytes changed after delete rollback", env.name)
		}
		if _, err := reopened.Get(context.Background(), "jobs", jobStateKey("third")); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("%s third record after rollback err = %v, want ErrNotFound", env.name, err)
		}
		if fake.Has("jobs/third") || !fake.Has("jobs/drop") || !fake.Has("jobs/keep") {
			t.Fatalf("%s schedules after delete rollback = %v", env.name, fake.schedules)
		}

		// 回滚自身恢复持久化失败：必须明确报告 rollback incomplete，不能静默只返回原错误。
		sentinelPut := errors.New("injected rollback put failure")
		fault.setFail(func(namespace, key, op string) error {
			if namespace != "jobs" {
				return nil
			}
			switch {
			case op == "cas" && key == jobStateKey("new"):
				return sentinelCAS
			case op == "put" && key == jobStateKey("keep"):
				return sentinelPut
			}
			return nil
		})
		err = m.ReplaceDeclarative([]string{"keep", "drop"}, []Spec{
			{ID: "keep", Schedule: "*/7 * * * *"},
			{ID: "new", Schedule: "@daily"},
		}, fn)
		if !errors.Is(err, sentinelCAS) || !errors.Is(err, sentinelPut) || !strings.Contains(err.Error(), "rollback incomplete") {
			t.Fatalf("%s rollback failure err = %v, want sentinelCAS+sentinelPut+rollback incomplete", env.name, err)
		}
		if st, ok := m.Status("keep"); !ok || st.Schedule != "* * * * *" {
			t.Fatalf("%s keep memory after incomplete rollback = %+v ok=%v", env.name, st, ok)
		}
		if _, err := env.reopen().Get(context.Background(), "jobs", jobStateKey("new")); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("%s new record after incomplete rollback err = %v, want ErrNotFound", env.name, err)
		}
	})
}

// #685：改名为新作业时若已存在损坏/未来版本记录，回滚不得删除该记录。
func TestManagerReplaceDeclarativeCorruptNewRecordPreserved685(t *testing.T) {
	now := time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)
	st := state.NewMemory()
	corruptRaw := []byte(`{"schema_version":1,"spec":{"id":"broken"`)
	if err := st.Put(context.Background(), "jobs", jobStateKey("broken"), corruptRaw); err != nil {
		t.Fatalf("Put corrupt: %v", err)
	}
	own := newDurableOwnership("node-a", 1, true)
	m := NewManager(WithClock(func() time.Time { return now }), WithState(st), WithOwnership(own))
	err := m.ReplaceDeclarative(nil, []Spec{{ID: "broken", Schedule: "@daily"}}, func(context.Context) error { return nil })
	if !errors.Is(err, ErrRecordCorrupt) {
		t.Fatalf("Replace corrupt record err = %v, want ErrRecordCorrupt", err)
	}
	got, err := st.Get(context.Background(), "jobs", jobStateKey("broken"))
	if err != nil || !bytes.Equal(got, corruptRaw) {
		t.Fatalf("corrupt record after rollback = (%q, %v), want preserved %q", got, err, corruptRaw)
	}
	if _, ok := m.Status("broken"); ok {
		t.Fatal("corrupt record became visible job after failed replace")
	}
}
