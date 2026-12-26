package state_test

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

type testFence731 struct {
	mu    sync.Mutex
	owned bool
	epoch uint64
}

func (f *testFence731) Owned() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.owned
}

func (f *testFence731) Epoch() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.epoch
}

func (f *testFence731) set(owned bool, epoch uint64) {
	f.mu.Lock()
	f.owned = owned
	f.epoch = epoch
	f.mu.Unlock()
}

type minimalStore731 struct {
	inner state.Store
}

func (m minimalStore731) Get(ctx context.Context, ns, key string) ([]byte, error) {
	return m.inner.Get(ctx, ns, key)
}
func (m minimalStore731) Put(ctx context.Context, ns, key string, value []byte, opts ...state.Opt) error {
	return m.inner.Put(ctx, ns, key, value, opts...)
}
func (m minimalStore731) CAS(ctx context.Context, ns, key string, old, new []byte) (bool, error) {
	return m.inner.CAS(ctx, ns, key, old, new)
}
func (m minimalStore731) Delete(ctx context.Context, ns, key string) error {
	return m.inner.Delete(ctx, ns, key)
}
func (m minimalStore731) List(ctx context.Context, ns, prefix string, limit int) ([]state.KV, error) {
	return m.inner.List(ctx, ns, prefix, limit)
}

func fencedBackends731(t *testing.T) []struct {
	name string
	open func(t *testing.T) state.Store
} {
	t.Helper()
	return []struct {
		name string
		open func(t *testing.T) state.Store
	}{
		{"memory", func(*testing.T) state.Store { return state.NewMemory() }},
		{"file", func(t *testing.T) state.Store {
			s, err := filestore.Open(filestore.Config{Dir: filepath.Join(t.TempDir(), "state")})
			if err != nil {
				t.Fatalf("filestore.Open: %v", err)
			}
			return s
		}},
		{"sqlite", func(t *testing.T) state.Store {
			s, err := sqlitestore.Open(sqlitestore.Config{Path: filepath.Join(t.TempDir(), "state.db")})
			if err != nil {
				t.Fatalf("sqlitestore.Open: %v", err)
			}
			t.Cleanup(func() { _ = s.Close() })
			return s
		}},
	}
}

// 回归 #731：fence 未持有时所有写操作必须拒绝且不修改底层字节。
func TestFenced731RejectsUnownedWritesAcrossBackends(t *testing.T) {
	ctx := context.Background()
	for _, tc := range fencedBackends731(t) {
		t.Run(tc.name, func(t *testing.T) {
			base := tc.open(t)
			if err := base.Put(ctx, "ns", "seed", []byte("old")); err != nil {
				t.Fatalf("seed Put: %v", err)
			}
			fence := &testFence731{owned: false, epoch: 1}
			fenced := state.Fenced(base, fence)

			// 读操作不检查 ownership，便于旧 handler 完成只读诊断。
			if got, err := fenced.Get(ctx, "ns", "seed"); err != nil || string(got) != "old" {
				t.Fatalf("Get under unowned fence = %q, %v; want old/nil", got, err)
			}

			if err := fenced.Put(ctx, "ns", "seed", []byte("new")); !errors.Is(err, state.ErrNotOwned) {
				t.Fatalf("Put = %v, want ErrNotOwned", err)
			}
			if ok, err := fenced.CAS(ctx, "ns", "seed", []byte("old"), []byte("new")); !errors.Is(err, state.ErrNotOwned) || ok {
				t.Fatalf("CAS = %v/%v, want false/ErrNotOwned", ok, err)
			}
			if ok, err := fenced.CAS(ctx, "ns", "created", nil, []byte("new")); !errors.Is(err, state.ErrNotOwned) || ok {
				t.Fatalf("CAS create = %v/%v, want false/ErrNotOwned", ok, err)
			}
			if err := fenced.Delete(ctx, "ns", "seed"); !errors.Is(err, state.ErrNotOwned) {
				t.Fatalf("Delete = %v, want ErrNotOwned", err)
			}
			if ok, err := state.CASWithTTL(ctx, fenced, "ns", "seed", []byte("old"), []byte("new"), time.Minute); !errors.Is(err, state.ErrNotOwned) || ok {
				t.Fatalf("CASWithTTL = %v/%v, want false/ErrNotOwned", ok, err)
			}
			if ok, err := state.DeleteIf(ctx, fenced, "ns", "seed", []byte("old")); !errors.Is(err, state.ErrNotOwned) || ok {
				t.Fatalf("DeleteIf = %v/%v, want false/ErrNotOwned", ok, err)
			}

			if got, err := base.Get(ctx, "ns", "seed"); err != nil || string(got) != "old" {
				t.Fatalf("backend changed after rejected writes: %q, %v", got, err)
			}
			if _, err := base.Get(ctx, "ns", "created"); !errors.Is(err, state.ErrNotFound) {
				t.Fatalf("rejected create left backend key: %v", err)
			}
		})
	}
}

// 回归 #731：fence 持有且 epoch 匹配时写操作成功；旧 epoch 与取消上下文被拒绝。
func TestFenced731EpochBindingAndCancellation(t *testing.T) {
	ctx := context.Background()
	base := state.NewMemory()
	fence := &testFence731{owned: true, epoch: 2}
	fenced := state.Fenced(base, fence)

	if err := fenced.Put(ctx, "ns", "k", []byte("v0")); err != nil {
		t.Fatalf("Put without epoch under owned fence: %v", err)
	}
	if err := fenced.Put(state.WithEpoch(ctx, 2), "ns", "k", []byte("v2")); err != nil {
		t.Fatalf("Put with current epoch: %v", err)
	}
	if err := fenced.Put(state.WithEpoch(ctx, 1), "ns", "k", []byte("stale")); !errors.Is(err, state.ErrNotOwned) {
		t.Fatalf("Put with stale epoch = %v, want ErrNotOwned", err)
	}
	if got, _ := base.Get(ctx, "ns", "k"); string(got) != "v2" {
		t.Fatalf("backend = %q after stale epoch write, want v2", got)
	}

	// 同一节点重新获得更高 epoch 后，旧 dispatch epoch 仍不能写入。
	fence.set(true, 3)
	if err := fenced.Put(state.WithEpoch(ctx, 2), "ns", "k", []byte("old-dispatch")); !errors.Is(err, state.ErrNotOwned) {
		t.Fatalf("Put with previous epoch after reacquire = %v, want ErrNotOwned", err)
	}
	if err := fenced.Put(state.WithEpoch(ctx, 3), "ns", "k", []byte("v3")); err != nil {
		t.Fatalf("Put with new epoch: %v", err)
	}

	// 上下文取消保留 context 错误，而不是伪装成 ErrNotOwned。
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := fenced.Put(canceled, "ns", "k", []byte("canceled")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Put with canceled ctx = %v, want context.Canceled", err)
	}
	// 未持有所有权时上下文取消仍优先返回取消错误，保持底层契约。
	fence.set(false, 3)
	if err := fenced.Put(canceled, "ns", "k", []byte("canceled")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Put canceled+unowned = %v, want context.Canceled", err)
	}
	if err := fenced.Put(ctx, "ns", "k", []byte("unowned")); !errors.Is(err, state.ErrNotOwned) {
		t.Fatalf("Put unowned = %v, want ErrNotOwned", err)
	}
}

// 回归 #731：包装器只暴露底层实际支持的可选扩展，避免伪装原子能力。
func TestFenced731PreservesOptionalExtensionCapability(t *testing.T) {
	fence := &testFence731{owned: true, epoch: 0}
	full := state.Fenced(state.NewMemory(), fence)
	if _, ok := full.(state.TTLCAS); !ok {
		t.Fatal("fenced memory store must expose TTLCAS")
	}
	if _, ok := full.(state.CondDelete); !ok {
		t.Fatal("fenced memory store must expose CondDelete")
	}
	minimal := state.Fenced(minimalStore731{inner: state.NewMemory()}, fence)
	if _, ok := minimal.(state.TTLCAS); ok {
		t.Fatal("fenced minimal store must not expose unsupported TTLCAS")
	}
	if _, ok := minimal.(state.CondDelete); ok {
		t.Fatal("fenced minimal store must not expose unsupported CondDelete")
	}
	// 能力缺失时回退帮助函数仍应在 fence 拒绝时返回 ErrNotOwned 且不写入。
	if ok, err := state.CASWithTTL(context.Background(), minimal, "ns", "k", nil, []byte("v"), time.Minute); err != nil || !ok {
		t.Fatalf("minimal CASWithTTL under owned fence = %v/%v, want true/nil", ok, err)
	}
	fence.set(false, 0)
	if ok, err := state.CASWithTTL(context.Background(), minimal, "ns", "k2", nil, []byte("v"), time.Minute); !errors.Is(err, state.ErrNotOwned) || ok {
		t.Fatalf("minimal CASWithTTL under unowned fence = %v/%v, want false/ErrNotOwned", ok, err)
	}
	if _, err := state.DeleteIf(context.Background(), minimal, "ns", "k", []byte("v")); !errors.Is(err, state.ErrNotOwned) {
		t.Fatalf("minimal DeleteIf under unowned fence = %v, want ErrNotOwned", err)
	}
	if got, err := minimal.Get(context.Background(), "ns", "k"); err != nil || string(got) != "v" {
		t.Fatalf("minimal DeleteIf changed backend = %q/%v, want v/nil", got, err)
	}
	if got := state.Fenced(nil, fence); got != nil {
		t.Fatal("Fenced(nil, fence) must return nil")
	}
	if got := state.Fenced(state.NewMemory(), nil); got == nil {
		t.Fatal("Fenced(store, nil) must return store")
	}
}
