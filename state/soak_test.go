package state

import (
	"context"
	"strconv"
	"sync"
	"testing"
)

// TestStateMemoryCASSoakConcurrentUpdatesPreserved 覆盖高并发 CAS 争用：
// 32 个 goroutine 各执行 100 次读-CAS 自增，使用显式 barrier 同时开始。
// 不变量：不丢更新（最终值 = 3200）、无错误、namespace 只保留 1 个 key
// （无额外分配/泄漏）。删除 CAS 比较或改用非原子 Put 会使最终值或成功次数失败。
func TestStateMemoryCASSoakConcurrentUpdatesPreserved(t *testing.T) {
	ctx := context.Background()
	const (
		workers = 32
		perWork = 100
	)
	store := NewMemory()
	if err := store.Put(ctx, "soak", "counter", []byte("0")); err != nil {
		t.Fatalf("seed Put: %v", err)
	}
	start := make(chan struct{})
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			<-start
			for range perWork {
				for {
					old, err := store.Get(ctx, "soak", "counter")
					if err != nil {
						errCh <- err
						return
					}
					n, err := strconv.Atoi(string(old))
					if err != nil {
						errCh <- err
						return
					}
					next := []byte(strconv.Itoa(n + 1))
					ok, err := store.CAS(ctx, "soak", "counter", old, next)
					if err != nil {
						errCh <- err
						return
					}
					if ok {
						break
					}
				}
			}
		})
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("CAS worker: %v", err)
		}
	}
	final, err := store.Get(ctx, "soak", "counter")
	if err != nil {
		t.Fatalf("final Get: %v", err)
	}
	if got := string(final); got != strconv.Itoa(workers*perWork) {
		t.Fatalf("counter = %s, want %d", got, workers*perWork)
	}
	items, err := store.List(ctx, "soak", "", 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(items) != 1 || items[0].Key != "counter" {
		t.Fatalf("namespace keys = %+v, want only counter", items)
	}
}
