package permission

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// gateStore 在 Put 前阻塞，用于构造“旧快照晚于撤销写入”的竞态（#265）。
type gateStore struct {
	state.Store
	gate    chan struct{}
	entered chan struct{}
	once    sync.Once
}

func (s *gateStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	if s.gate != nil {
		s.once.Do(func() { close(s.entered) })
		select {
		case <-s.gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return s.Store.Put(ctx, namespace, key, value, opts...)
}

// failStore 模拟 Put/Delete 失败，用于验证内存回滚（#265）。
type failStore struct {
	state.Store
	failPut    bool
	failDelete bool
}

func (s *failStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	if s.failPut {
		return errors.New("boom put")
	}
	return s.Store.Put(ctx, namespace, key, value, opts...)
}

func (s *failStore) Delete(ctx context.Context, namespace, key string) error {
	if s.failDelete {
		return errors.New("boom delete")
	}
	return s.Store.Delete(ctx, namespace, key)
}

func newPersistencePlugin(store state.Store) *Plugin {
	return &Plugin{store: store, grants: make(map[string]map[string]bool)}
}

func TestConcurrentGrantKeepsAllPermissions(t *testing.T) {
	ctx := context.Background()
	store := state.NewMemory()
	p := newPersistencePlugin(store)
	const n = 16
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := p.Grant(ctx, "u1", fmt.Sprintf("perm:%d", i)); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("Grant: %v", err)
	}
	for i := range n {
		if !p.Has("u1", fmt.Sprintf("perm:%d", i)) {
			t.Fatalf("grant perm:%d lost in memory", i)
		}
	}
	reloaded := newPersistencePlugin(store)
	if err := reloaded.load(ctx); err != nil {
		t.Fatalf("load: %v", err)
	}
	for i := range n {
		if !reloaded.Has("u1", fmt.Sprintf("perm:%d", i)) {
			t.Fatalf("grant perm:%d lost after reload", i)
		}
	}
}

func TestGrantRevokePersistenceRaceDoesNotResurrect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		base := state.NewMemory()
		gate := &gateStore{
			Store:   base,
			gate:    make(chan struct{}),
			entered: make(chan struct{}),
		}
		p := newPersistencePlugin(gate)
		p.persistGate = make(chan struct{}, 1)

		grantDone := make(chan error, 1)
		go func() { grantDone <- p.Grant(ctx, "u1", "admin") }()
		select {
		case <-gate.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("grant did not reach store.Put")
		}

		revokeDone := make(chan error, 1)
		go func() { revokeDone <- p.Revoke(ctx, "u1", "admin") }()
		// synctest.Wait 保证 Grant 阻塞在 store gate、Revoke 持久阻塞在
		// persistGate 信号量上，再断言 Revoke 未完成（无需 sleep/负向等待）。
		synctest.Wait()
		select {
		case err := <-revokeDone:
			close(gate.gate)
			<-grantDone
			t.Fatalf("revoke completed before grant persisted: %v", err)
		default:
		}
		close(gate.gate)
		if err := <-grantDone; err != nil {
			t.Fatalf("grant: %v", err)
		}
		if err := <-revokeDone; err != nil {
			t.Fatalf("revoke: %v", err)
		}
		if p.Has("u1", "admin") {
			t.Fatal("revoked grant still in memory")
		}
		reloaded := newPersistencePlugin(base)
		if err := reloaded.load(ctx); err != nil {
			t.Fatalf("load: %v", err)
		}
		if reloaded.Has("u1", "admin") {
			t.Fatal("revoked grant resurrected after reload")
		}
	})
}

func TestGrantStoreFailureRollsBack(t *testing.T) {
	ctx := context.Background()
	store := &failStore{Store: state.NewMemory(), failPut: true}
	p := newPersistencePlugin(store)
	if err := p.Grant(ctx, "u1", "admin"); err == nil {
		t.Fatal("expected store failure")
	}
	if p.Has("u1", "admin") {
		t.Fatal("failed grant must not stay in memory")
	}
}

func TestRevokeStoreFailureRollsBack(t *testing.T) {
	ctx := context.Background()
	base := state.NewMemory()
	p := newPersistencePlugin(base)
	if err := p.Grant(ctx, "u1", "admin"); err != nil {
		t.Fatalf("grant: %v", err)
	}
	store := &failStore{Store: base, failDelete: true}
	p.store = store
	if err := p.Revoke(ctx, "u1", "admin"); err == nil {
		t.Fatal("expected delete failure")
	}
	if !p.Has("u1", "admin") {
		t.Fatal("failed revoke must restore in-memory grant")
	}

	// 还有其它授权时走 Put 路径，也要回滚。
	store.failDelete = false
	if err := p.Grant(ctx, "u1", "trusted"); err != nil {
		t.Fatalf("grant trusted: %v", err)
	}
	store.failPut = true
	if err := p.Revoke(ctx, "u1", "admin"); err == nil {
		t.Fatal("expected put failure")
	}
	if !p.Has("u1", "admin") {
		t.Fatal("failed revoke must restore admin")
	}
	if !p.Has("u1", "trusted") {
		t.Fatal("failed revoke must keep other grants")
	}
}
