package job

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// job703FaultStore 为 #703 回归测试提供确定性的 Get/Put/CAS/Delete 故障与
// 并发写入注入点；调用 hook 时不持有内部锁，允许 hook 直接写底层 store 模拟
// 另一个 owner/实例获胜。
type job703FaultStore struct {
	state.Store
	mu   sync.Mutex
	hook func(op, namespace, key string, old, new []byte) error
}

func (s *job703FaultStore) setHook(fn func(op, namespace, key string, old, new []byte) error) {
	s.mu.Lock()
	s.hook = fn
	s.mu.Unlock()
}

func (s *job703FaultStore) before(op, namespace, key string, old, new []byte) error {
	s.mu.Lock()
	fn := s.hook
	s.mu.Unlock()
	if fn == nil {
		return nil
	}
	return fn(op, namespace, key, old, new)
}

func (s *job703FaultStore) Get(ctx context.Context, namespace, key string) ([]byte, error) {
	if err := s.before("get", namespace, key, nil, nil); err != nil {
		return nil, err
	}
	return s.Store.Get(ctx, namespace, key)
}

func (s *job703FaultStore) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	if err := s.before("cas", namespace, key, old, new); err != nil {
		return false, err
	}
	return s.Store.CAS(ctx, namespace, key, old, new)
}

func (s *job703FaultStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	if err := s.before("put", namespace, key, nil, value); err != nil {
		return err
	}
	return s.Store.Put(ctx, namespace, key, value, opts...)
}

func (s *job703FaultStore) Delete(ctx context.Context, namespace, key string) error {
	if err := s.before("delete", namespace, key, nil, nil); err != nil {
		return err
	}
	return s.Store.Delete(ctx, namespace, key)
}

func job703Raw(t *testing.T, rec persistedJob) []byte {
	t.Helper()
	if rec.SchemaVersion == 0 {
		rec.SchemaVersion = jobSchemaVersion
	}
	raw, err := jsonx.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal persisted job: %v", err)
	}
	return raw
}

func job703Persisted(id, schedule, owner string, epoch uint64, runs int64, at time.Time) persistedJob {
	return persistedJob{
		SchemaVersion: jobSchemaVersion,
		Spec:          Spec{ID: id, Schedule: schedule},
		State:         StateSucceeded,
		Runs:          runs,
		HasRun:        runs > 0,
		LastSuccess:   runs > 0,
		Owner:         owner,
		Epoch:         epoch,
		UpdatedAt:     at,
	}
}

func job703AssertRecord(t *testing.T, label string, store state.Store, id string, want []byte) {
	t.Helper()
	got, err := store.Get(context.Background(), "jobs", jobStateKey(id))
	if err != nil {
		t.Fatalf("%s Get persisted job %s: %v", label, id, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s persisted job %s bytes changed:\n got=%s\nwant=%s", label, id, got, want)
	}
}

// #703：standby/非 owner 预准备在 create-CAS 冲突中观察到 leader 并发创建的记录，
// 后续 spec 失败回滚时不得删除 leader 记录；记录必须逐字节保持且 owner/epoch 不变。
func TestManagerReplaceDeclarativeStandbyConcurrentCreatePreserved703(t *testing.T) {
	forEachJobBackend(t, func(t *testing.T, env *jobStoreEnv) {
		now := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
		base := env.store
		leaderRaw := job703Raw(t, job703Persisted("existing", "@daily", "leader", 7, 1, now))
		sentinelBoom := errors.New("job703 injected boom create failure")
		fault := &job703FaultStore{Store: base}
		fault.setHook(func(op, namespace, key string, old, new []byte) error {
			if namespace != "jobs" {
				return nil
			}
			switch {
			case op == "cas" && key == jobStateKey("existing") && len(old) == 0:
				// 模拟 leader 在 standby create-CAS 前写入有效持久记录。
				if err := base.Put(context.Background(), "jobs", key, leaderRaw); err != nil {
					return fmt.Errorf("job703 leader write: %w", err)
				}
				return nil
			case op == "cas" && key == jobStateKey("boom"):
				return sentinelBoom
			}
			return nil
		})
		standby := NewManager(
			WithClock(func() time.Time { return now }),
			WithState(fault),
			WithOwnership(newDurableOwnership("standby", 1, false)),
		)
		fn := func(context.Context) error { return nil }
		err := standby.ReplaceDeclarative(nil, []Spec{
			{ID: "existing", Schedule: "@daily"},
			{ID: "boom", Schedule: "@hourly"},
		}, fn)
		if !errors.Is(err, sentinelBoom) {
			t.Fatalf("%s standby ReplaceDeclarative err = %v, want injected boom failure", env.name, err)
		}
		if _, ok := standby.Status("existing"); ok {
			t.Fatalf("%s standby memory retained existing after rollback", env.name)
		}
		if _, ok := standby.Status("boom"); ok {
			t.Fatalf("%s standby memory retained boom after rollback", env.name)
		}
		reopened := env.reopen()
		job703AssertRecord(t, env.name+" after standby rollback", reopened, "existing", leaderRaw)
		rec, decErr := standby.decodeJobRecord(mustGet703(t, reopened, "existing"))
		if decErr != nil {
			t.Fatalf("%s decode preserved leader record: %v", env.name, decErr)
		}
		if rec.Owner != "leader" || rec.Epoch != 7 {
			t.Fatalf("%s preserved owner/epoch = (%q,%d), want (leader,7)", env.name, rec.Owner, rec.Epoch)
		}
		if _, err := reopened.Get(context.Background(), "jobs", jobStateKey("boom")); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("%s boom record after rollback err = %v, want ErrNotFound", env.name, err)
		}
		// leader 可以继续更新该记录（证明记录未丢失/未损坏）。
		leader := NewManager(
			WithClock(func() time.Time { return now }),
			WithState(reopened),
			WithOwnership(newDurableOwnership("leader", 7, true)),
		)
		if err := leader.Register(Spec{ID: "existing", Schedule: "@daily"}, fn); err != nil {
			t.Fatalf("%s leader continue after standby rollback: %v", env.name, err)
		}
	})
}

func mustGet703(t *testing.T, store state.Store, id string) []byte {
	t.Helper()
	raw, err := store.Get(context.Background(), "jobs", jobStateKey(id))
	if err != nil {
		t.Fatalf("Get job %s: %v", id, err)
	}
	return raw
}

// #703：owner 在 ReplaceDeclarative 中处理新建 spec 时，若持久层内部 Get 发现
// 并发创建的已有记录并 CAS 覆盖，随后失败必须恢复外部记录的精确字节，而不是删除它。
func TestManagerReplaceDeclarativeOwnerConcurrentCreateRestoresLeader703(t *testing.T) {
	forEachJobBackend(t, func(t *testing.T, env *jobStoreEnv) {
		now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
		base := env.store
		leaderRaw := job703Raw(t, job703Persisted("race", "@daily", "leader", 7, 1, now))
		sentinelBoom := errors.New("job703 injected boom create failure")
		fault := &job703FaultStore{Store: base}
		var mu sync.Mutex
		raceGets := 0
		fault.setHook(func(op, namespace, key string, old, new []byte) error {
			if namespace != "jobs" {
				return nil
			}
			if op == "get" && key == jobStateKey("race") {
				mu.Lock()
				raceGets++
				n := raceGets
				mu.Unlock()
				if n == 2 {
					// 第一次 Get 来自 loadPersistedJob（NotFound）；第二次来自
					// persistJobLocked 内部检查，此时 leader 并发写入记录。
					if err := base.Put(context.Background(), "jobs", key, leaderRaw); err != nil {
						return fmt.Errorf("job703 leader write: %w", err)
					}
				}
			}
			if op == "cas" && key == jobStateKey("boom") {
				return sentinelBoom
			}
			return nil
		})
		m := NewManager(
			WithClock(func() time.Time { return now }),
			WithState(fault),
			WithOwnership(newDurableOwnership("node-a", 1, true)),
		)
		fn := func(context.Context) error { return nil }
		err := m.ReplaceDeclarative(nil, []Spec{
			{ID: "race", Schedule: "@daily"},
			{ID: "boom", Schedule: "@hourly"},
		}, fn)
		if !errors.Is(err, sentinelBoom) {
			t.Fatalf("%s owner ReplaceDeclarative err = %v, want injected boom failure", env.name, err)
		}
		if _, ok := m.Status("race"); ok {
			t.Fatalf("%s owner memory retained race after rollback", env.name)
		}
		reopened := env.reopen()
		job703AssertRecord(t, env.name+" owner concurrent create rollback", reopened, "race", leaderRaw)
		if _, err := reopened.Get(context.Background(), "jobs", jobStateKey("boom")); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("%s boom after rollback err = %v, want ErrNotFound", env.name, err)
		}
		// 回滚后下一次替换应能正常进行（恢复而非留下损坏状态）。
		fault.setHook(nil)
		if err := m.ReplaceDeclarative(nil, []Spec{{ID: "race", Schedule: "@hourly"}}, fn); err != nil {
			t.Fatalf("%s replace retry after rollback: %v", env.name, err)
		}
		got := mustGet703(t, env.reopen(), "race")
		rec, decErr := m.decodeJobRecord(got)
		if decErr != nil {
			t.Fatalf("%s decode retried record: %v", env.name, decErr)
		}
		if rec.Spec.Schedule != "@hourly" || rec.Owner != "node-a" || rec.Epoch != 1 {
			t.Fatalf("%s retried record = {schedule:%q owner:%q epoch:%d}, want (@hourly,node-a,1)",
				env.name, rec.Spec.Schedule, rec.Owner, rec.Epoch)
		}
	})
}

// #703：owner 更新已有记录时 CAS 冲突（attempt 未写入）触发回滚，不得用尝试前
// 旧字节覆盖并发写入者留下的外部记录。
func TestManagerReplaceDeclarativeOwnerUpdateConflictPreservesExternal703(t *testing.T) {
	forEachJobBackend(t, func(t *testing.T, env *jobStoreEnv) {
		now := time.Date(2026, 1, 2, 11, 0, 0, 0, time.UTC)
		base := env.store
		oldRaw := job703Raw(t, job703Persisted("keep", "* * * * *", "node-a", 1, 1, now))
		externalRaw := job703Raw(t, job703Persisted("keep", "* * * * *", "leader", 9, 4, now.Add(time.Minute)))
		if err := base.Put(context.Background(), "jobs", jobStateKey("keep"), oldRaw); err != nil {
			t.Fatalf("%s seed keep: %v", env.name, err)
		}
		fault := &job703FaultStore{Store: base}
		var wrote bool
		fault.setHook(func(op, namespace, key string, old, new []byte) error {
			if namespace != "jobs" || op != "cas" || key != jobStateKey("keep") {
				return nil
			}
			if !wrote && bytes.Equal(old, oldRaw) {
				wrote = true
				if err := base.Put(context.Background(), "jobs", key, externalRaw); err != nil {
					return fmt.Errorf("job703 external update: %w", err)
				}
			}
			return nil
		})
		m := NewManager(
			WithClock(func() time.Time { return now }),
			WithState(fault),
			WithOwnership(newDurableOwnership("node-a", 1, true)),
		)
		err := m.ReplaceDeclarative([]string{"keep"}, []Spec{
			{ID: "keep", Schedule: "*/5 * * * *"},
		}, func(context.Context) error { return nil })
		if !errors.Is(err, ErrStaleOwner) {
			t.Fatalf("%s update conflict err = %v, want ErrStaleOwner", env.name, err)
		}
		if !wrote {
			t.Fatalf("%s test hook did not simulate external update", env.name)
		}
		reopened := env.reopen()
		job703AssertRecord(t, env.name+" owner update conflict", reopened, "keep", externalRaw)
		rec, decErr := m.decodeJobRecord(mustGet703(t, reopened, "keep"))
		if decErr != nil {
			t.Fatalf("%s decode external record: %v", env.name, decErr)
		}
		if rec.Owner != "leader" || rec.Epoch != 9 || rec.Runs != 4 {
			t.Fatalf("%s external record = {owner:%q epoch:%d runs:%d}, want (leader,9,4)",
				env.name, rec.Owner, rec.Epoch, rec.Runs)
		}
	})
}

// #703：owner 写入更新后、随后 spec 失败前记录又被外部更新，回滚必须保留外部
// 字节并通过 rollback incomplete 显式报告冲突，不能把外部更新覆盖回尝试前旧值。
func TestManagerReplaceDeclarativeOwnerUpdateChangedAfterWrite703(t *testing.T) {
	forEachJobBackend(t, func(t *testing.T, env *jobStoreEnv) {
		now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
		base := env.store
		oldRaw := job703Raw(t, job703Persisted("keep", "* * * * *", "node-a", 1, 1, now))
		externalRaw := job703Raw(t, job703Persisted("keep", "*/5 * * * *", "leader", 9, 5, now.Add(time.Minute)))
		if err := base.Put(context.Background(), "jobs", jobStateKey("keep"), oldRaw); err != nil {
			t.Fatalf("%s seed keep: %v", env.name, err)
		}
		sentinelBoom := errors.New("job703 injected boom create failure")
		fault := &job703FaultStore{Store: base}
		var mu sync.Mutex
		externalized := false
		fault.setHook(func(op, namespace, key string, old, new []byte) error {
			if namespace != "jobs" {
				return nil
			}
			if op == "cas" && key == jobStateKey("boom") {
				mu.Lock()
				first := !externalized
				externalized = true
				mu.Unlock()
				if first {
					if err := base.Put(context.Background(), "jobs", jobStateKey("keep"), externalRaw); err != nil {
						return fmt.Errorf("job703 external update: %w", err)
					}
				}
				return sentinelBoom
			}
			return nil
		})
		m := NewManager(
			WithClock(func() time.Time { return now }),
			WithState(fault),
			WithOwnership(newDurableOwnership("node-a", 1, true)),
		)
		err := m.ReplaceDeclarative([]string{"keep"}, []Spec{
			{ID: "keep", Schedule: "*/5 * * * *"},
			{ID: "boom", Schedule: "@hourly"},
		}, func(context.Context) error { return nil })
		if !errors.Is(err, sentinelBoom) {
			t.Fatalf("%s changed-after-write err = %v, want sentinel boom", env.name, err)
		}
		if !strings.Contains(err.Error(), "rollback incomplete") || !strings.Contains(err.Error(), "record changed after write") {
			t.Fatalf("%s changed-after-write err = %v, want rollback incomplete + record changed after write", env.name, err)
		}
		reopened := env.reopen()
		job703AssertRecord(t, env.name+" changed-after-write", reopened, "keep", externalRaw)
		if _, err := reopened.Get(context.Background(), "jobs", jobStateKey("boom")); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("%s boom after rollback err = %v, want ErrNotFound", env.name, err)
		}
		if st, ok := m.Status("keep"); !ok || st.Schedule != "* * * * *" {
			t.Fatalf("%s memory keep after rollback = %+v ok=%v, want old schedule", env.name, st, ok)
		}
	})
}

// #703：owner 删除被移除旧作业时，记录已被并发外部更新则条件删除失败并整体回滚；
// 外部记录逐字节保留，本次新建记录被清理。
func TestManagerReplaceDeclarativeOwnerDeleteConflictPreservesExternal703(t *testing.T) {
	forEachJobBackend(t, func(t *testing.T, env *jobStoreEnv) {
		now := time.Date(2026, 1, 2, 13, 0, 0, 0, time.UTC)
		base := env.store
		oldRaw := job703Raw(t, job703Persisted("drop", "@hourly", "node-a", 1, 2, now))
		externalRaw := job703Raw(t, job703Persisted("drop", "@hourly", "leader", 11, 6, now.Add(time.Minute)))
		if err := base.Put(context.Background(), "jobs", jobStateKey("drop"), oldRaw); err != nil {
			t.Fatalf("%s seed drop: %v", env.name, err)
		}
		fault := &job703FaultStore{Store: base}
		var mu sync.Mutex
		updated := false
		fault.setHook(func(op, namespace, key string, old, new []byte) error {
			if namespace != "jobs" || op != "cas" || key != jobStateKey("new") || len(old) != 0 {
				return nil
			}
			mu.Lock()
			first := !updated
			updated = true
			mu.Unlock()
			if first {
				if err := base.Put(context.Background(), "jobs", jobStateKey("drop"), externalRaw); err != nil {
					return fmt.Errorf("job703 external update: %w", err)
				}
			}
			return nil
		})
		m := NewManager(
			WithClock(func() time.Time { return now }),
			WithState(fault),
			WithOwnership(newDurableOwnership("node-a", 1, true)),
		)
		err := m.ReplaceDeclarative([]string{"drop"}, []Spec{
			{ID: "new", Schedule: "@daily"},
		}, func(context.Context) error { return nil })
		if !errors.Is(err, ErrStaleOwner) || !strings.Contains(err.Error(), "delete conflicted") {
			t.Fatalf("%s delete conflict err = %v, want ErrStaleOwner delete conflicted", env.name, err)
		}
		reopened := env.reopen()
		job703AssertRecord(t, env.name+" delete conflict", reopened, "drop", externalRaw)
		if _, err := reopened.Get(context.Background(), "jobs", jobStateKey("new")); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("%s new after delete-conflict rollback err = %v, want ErrNotFound", env.name, err)
		}
		if st, ok := m.Status("drop"); !ok || st.Runs != 2 {
			t.Fatalf("%s memory drop after rollback = %+v ok=%v, want restored old state", env.name, st, ok)
		}
	})
}

// #703：两个 Manager 共享 store 的真实并发交错（channel barrier 确定性同步）：
// standby 阻塞在 create-CAS 时 leader 创建记录，随后 standby 后续 spec 失败回滚。
func TestManagerReplaceDeclarativeConcurrentStandbyLeaderRace703(t *testing.T) {
	// #729：内存 store 的并发交错由通道屏障驱动，在 synctest 气泡内验证。
	synctest.Test(t, func(t *testing.T) {
		now := time.Date(2026, 1, 2, 14, 0, 0, 0, time.UTC)
		base := state.NewMemory()
		sentinelBoom := errors.New("job703 injected boom create failure")
		fault := &job703FaultStore{Store: base}
		entered := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseNow := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(releaseNow)
		fault.setHook(func(op, namespace, key string, old, new []byte) error {
			if namespace != "jobs" {
				return nil
			}
			if op == "cas" && key == jobStateKey("shared") && len(old) == 0 {
				close(entered)
				<-release
				return nil
			}
			if op == "cas" && key == jobStateKey("boom") {
				return sentinelBoom
			}
			return nil
		})
		standby := NewManager(
			WithClock(func() time.Time { return now }),
			WithState(fault),
			WithOwnership(newDurableOwnership("standby", 1, false)),
		)
		leader := NewManager(
			WithClock(func() time.Time { return now }),
			WithState(base),
			WithOwnership(newDurableOwnership("leader", 7, true)),
		)
		fn := func(context.Context) error { return nil }
		done := make(chan error, 1)
		go func() {
			done <- standby.ReplaceDeclarative(nil, []Spec{
				{ID: "shared", Schedule: "@daily"},
				{ID: "boom", Schedule: "@hourly"},
			}, fn)
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("deadlock guard: standby did not reach create CAS")
		}
		if err := leader.Register(Spec{ID: "shared", Schedule: "@daily"}, fn); err != nil {
			releaseNow()
			t.Fatalf("leader Register during standby prepare: %v", err)
		}
		leaderRaw, err := base.Get(context.Background(), "jobs", jobStateKey("shared"))
		if err != nil {
			releaseNow()
			t.Fatalf("leader record after Register: %v", err)
		}
		leaderRaw = append([]byte(nil), leaderRaw...)
		releaseNow()
		if err := <-done; !errors.Is(err, sentinelBoom) {
			t.Fatalf("standby Replace err = %v, want injected boom failure", err)
		}
		job703AssertRecord(t, "concurrent race", base, "shared", leaderRaw)
		rec, decErr := standby.decodeJobRecord(mustGet703(t, base, "shared"))
		if decErr != nil {
			t.Fatalf("decode leader record: %v", decErr)
		}
		if rec.Owner != "leader" || rec.Epoch != 7 {
			t.Fatalf("leader owner/epoch = (%q,%d), want (leader,7)", rec.Owner, rec.Epoch)
		}
		if _, ok := standby.Status("shared"); ok {
			t.Fatal("standby memory retained shared after rollback")
		}
	})
}

// #703：回滚路径注入 Get/Put/Delete 故障必须显式返回（rollback incomplete）并保留
// 其余状态；非 owner 自建占位仍清理，观测记录不删除，篡改/冲突不覆盖外部字节。
func TestManagerReplaceDeclarativeRollbackFaults703(t *testing.T) {
	now := time.Date(2026, 1, 2, 15, 0, 0, 0, time.UTC)
	fn := func(context.Context) error { return nil }

	t.Run("non_owner_delete_fault", func(t *testing.T) {
		base := state.NewMemory()
		sentinelBoom := errors.New("job703 boom create failure")
		sentinelDelete := errors.New("job703 injected rollback delete failure")
		fault := &job703FaultStore{Store: base}
		fault.setHook(func(op, namespace, key string, old, new []byte) error {
			if namespace != "jobs" {
				return nil
			}
			switch {
			case op == "cas" && key == jobStateKey("boom"):
				return sentinelBoom
			case op == "delete" && key == jobStateKey("placeholder"):
				return sentinelDelete
			}
			return nil
		})
		m := NewManager(WithClock(func() time.Time { return now }), WithState(fault),
			WithOwnership(newDurableOwnership("standby", 1, false)))
		err := m.ReplaceDeclarative(nil, []Spec{
			{ID: "placeholder", Schedule: "@daily"},
			{ID: "boom", Schedule: "@hourly"},
		}, fn)
		if !errors.Is(err, sentinelBoom) || !errors.Is(err, sentinelDelete) || !strings.Contains(err.Error(), "rollback incomplete") {
			t.Fatalf("non-owner delete fault err = %v, want boom+delete+rollback incomplete", err)
		}
		if _, err := base.Get(context.Background(), "jobs", jobStateKey("placeholder")); err != nil {
			t.Fatalf("placeholder missing after delete fault: %v", err)
		}
	})

	t.Run("non_owner_get_fault", func(t *testing.T) {
		base := state.NewMemory()
		sentinelBoom := errors.New("job703 boom create failure")
		sentinelGet := errors.New("job703 injected rollback get failure")
		fault := &job703FaultStore{Store: base}
		rollbackGet := false
		fault.setHook(func(op, namespace, key string, old, new []byte) error {
			if namespace != "jobs" {
				return nil
			}
			if op == "cas" && key == jobStateKey("boom") {
				rollbackGet = true
				return sentinelBoom
			}
			if op == "get" && key == jobStateKey("placeholder") && rollbackGet {
				return sentinelGet
			}
			return nil
		})
		m := NewManager(WithClock(func() time.Time { return now }), WithState(fault),
			WithOwnership(newDurableOwnership("standby", 1, false)))
		err := m.ReplaceDeclarative(nil, []Spec{
			{ID: "placeholder", Schedule: "@daily"},
			{ID: "boom", Schedule: "@hourly"},
		}, fn)
		if !errors.Is(err, sentinelBoom) || !errors.Is(err, sentinelGet) || !strings.Contains(err.Error(), "rollback incomplete") {
			t.Fatalf("non-owner get fault err = %v, want boom+get+rollback incomplete", err)
		}
	})

	t.Run("owner_restore_get_fault", func(t *testing.T) {
		base := state.NewMemory()
		oldRaw := job703Raw(t, job703Persisted("keep", "* * * * *", "node-a", 1, 1, now))
		if err := base.Put(context.Background(), "jobs", jobStateKey("keep"), oldRaw); err != nil {
			t.Fatal(err)
		}
		sentinelBoom := errors.New("job703 boom create failure")
		sentinelGet := errors.New("job703 injected restore get failure")
		fault := &job703FaultStore{Store: base}
		var mu sync.Mutex
		keepGets := 0
		fault.setHook(func(op, namespace, key string, old, new []byte) error {
			if namespace != "jobs" {
				return nil
			}
			if op == "get" && key == jobStateKey("keep") {
				mu.Lock()
				keepGets++
				n := keepGets
				mu.Unlock()
				if n >= 2 {
					return sentinelGet
				}
			}
			if op == "cas" && key == jobStateKey("boom") {
				return sentinelBoom
			}
			return nil
		})
		m := NewManager(WithClock(func() time.Time { return now }), WithState(fault),
			WithOwnership(newDurableOwnership("node-a", 1, true)))
		err := m.ReplaceDeclarative([]string{"keep"}, []Spec{
			{ID: "keep", Schedule: "*/5 * * * *"},
			{ID: "boom", Schedule: "@hourly"},
		}, fn)
		if !errors.Is(err, sentinelBoom) || !errors.Is(err, sentinelGet) || !strings.Contains(err.Error(), "rollback incomplete") {
			t.Fatalf("restore get fault err = %v, want boom+get+rollback incomplete", err)
		}
		got := mustGet703(t, base, "keep")
		rec, decErr := m.decodeJobRecord(got)
		if decErr != nil {
			t.Fatalf("decode keep after restore fault: %v", decErr)
		}
		if rec.Spec.Schedule != "*/5 * * * *" {
			t.Fatalf("keep schedule after restore get fault = %q, want attempted new schedule preserved", rec.Spec.Schedule)
		}
	})

	t.Run("owner_restore_put_fault", func(t *testing.T) {
		base := state.NewMemory()
		oldRaw := job703Raw(t, job703Persisted("keep", "* * * * *", "node-a", 1, 1, now))
		if err := base.Put(context.Background(), "jobs", jobStateKey("keep"), oldRaw); err != nil {
			t.Fatal(err)
		}
		sentinelBoom := errors.New("job703 boom create failure")
		sentinelPut := errors.New("job703 injected restore put failure")
		fault := &job703FaultStore{Store: base}
		fault.setHook(func(op, namespace, key string, old, new []byte) error {
			if namespace != "jobs" {
				return nil
			}
			switch {
			case op == "cas" && key == jobStateKey("boom"):
				return sentinelBoom
			case op == "put" && key == jobStateKey("keep"):
				return sentinelPut
			}
			return nil
		})
		m := NewManager(WithClock(func() time.Time { return now }), WithState(fault),
			WithOwnership(newDurableOwnership("node-a", 1, true)))
		err := m.ReplaceDeclarative([]string{"keep"}, []Spec{
			{ID: "keep", Schedule: "*/5 * * * *"},
			{ID: "boom", Schedule: "@hourly"},
		}, fn)
		if !errors.Is(err, sentinelBoom) || !errors.Is(err, sentinelPut) || !strings.Contains(err.Error(), "rollback incomplete") {
			t.Fatalf("restore put fault err = %v, want boom+put+rollback incomplete", err)
		}
	})

	t.Run("owner_deleted_restore_put_fault", func(t *testing.T) {
		base := state.NewMemory()
		rawA := job703Raw(t, job703Persisted("drop_a", "@hourly", "node-a", 1, 1, now))
		rawB := job703Raw(t, job703Persisted("drop_b", "@hourly", "node-a", 1, 1, now))
		if err := base.Put(context.Background(), "jobs", jobStateKey("drop_a"), rawA); err != nil {
			t.Fatal(err)
		}
		if err := base.Put(context.Background(), "jobs", jobStateKey("drop_b"), rawB); err != nil {
			t.Fatal(err)
		}
		sentinelDelete := errors.New("job703 injected second old delete failure")
		sentinelPut := errors.New("job703 injected deleted restore put failure")
		fault := &job703FaultStore{Store: base}
		var mu sync.Mutex
		oldDeletes := 0
		fault.setHook(func(op, namespace, key string, old, new []byte) error {
			if namespace != "jobs" {
				return nil
			}
			if op == "delete" && (key == jobStateKey("drop_a") || key == jobStateKey("drop_b")) {
				mu.Lock()
				oldDeletes++
				n := oldDeletes
				mu.Unlock()
				if n == 2 {
					return sentinelDelete
				}
			}
			if op == "put" && key == jobStateKey("drop_a") {
				return sentinelPut
			}
			return nil
		})
		m := NewManager(WithClock(func() time.Time { return now }), WithState(fault),
			WithOwnership(newDurableOwnership("node-a", 1, true)))
		err := m.ReplaceDeclarative([]string{"drop_a", "drop_b"}, []Spec{
			{ID: "new", Schedule: "@daily"},
		}, fn)
		if !errors.Is(err, sentinelDelete) || !errors.Is(err, sentinelPut) || !strings.Contains(err.Error(), "rollback incomplete") {
			t.Fatalf("deleted restore put fault err = %v, want delete+put+rollback incomplete", err)
		}
		job703AssertRecord(t, "undeleted old record", base, "drop_b", rawB)
		if _, err := base.Get(context.Background(), "jobs", jobStateKey("new")); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("new after rollback err = %v, want ErrNotFound", err)
		}
	})
}
