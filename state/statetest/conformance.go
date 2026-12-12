// Package statetest 提供 state.Store 各后端的共享一致性测试。
//
// 修复 #276：memory/file/sqlite/redis 曾对 nil/空值、List 顺序与 limit、
// ctx 取消给出不同结果。这里的用例是所有后端都必须通过的契约，各后端在
// 自己的 *_test.go 中通过 Run 或具体函数接入；Redis 用例在未设置 REDIS_URL
// 时由调用方跳过。
package statetest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// Factory 返回一个隔离的 Store 实例；每次调用都必须使用独立的 namespace/prefix。
type Factory func(t *testing.T) state.Store

// Run 执行全部后端一致性用例。
func Run(t *testing.T, newStore Factory) {
	t.Helper()
	t.Run("NilValueParity", func(t *testing.T) { NilValueParity(t, newStore) })
	t.Run("ListOrderParity", func(t *testing.T) { ListOrderParity(t, newStore) })
	t.Run("ContextCancellation", func(t *testing.T) { ContextCancellation(t, newStore) })
	t.Run("TTLCAS", func(t *testing.T) { TTLCAS(t, newStore) })
}

// NilValueParity 校验 Put(nil)/Put([]byte{}) 在所有后端产生相同的可观察结果：
// key 存在且 Get/List 返回非 nil 空切片，只有缺失时才返回 ErrNotFound。
func NilValueParity(t *testing.T, newStore Factory) {
	t.Helper()
	ctx := context.Background()
	s := newStore(t)

	if err := s.Put(ctx, "parity", "nil", nil); err != nil {
		t.Fatalf("Put(nil): %v", err)
	}
	got, err := s.Get(ctx, "parity", "nil")
	if err != nil {
		t.Fatalf("Get(nil): %v", err)
	}
	if got == nil {
		t.Fatal("Get(Put(nil)) = nil, want non-nil empty slice")
	}
	if len(got) != 0 {
		t.Fatalf("Get(Put(nil)) = %q, want empty", got)
	}

	if err := s.Put(ctx, "parity", "empty", []byte{}); err != nil {
		t.Fatalf("Put(empty): %v", err)
	}
	got, err = s.Get(ctx, "parity", "empty")
	if err != nil {
		t.Fatalf("Get(empty): %v", err)
	}
	if got == nil || len(got) != 0 {
		t.Fatalf("Get(Put(empty)) = %#v, want non-nil empty slice", got)
	}

	items, err := s.List(ctx, "parity", "", 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("List = %+v, want 2 items", items)
	}
	for _, item := range items {
		if item.Value == nil {
			t.Fatalf("List item %q has nil value, want non-nil empty slice", item.Key)
		}
	}

	if _, err := s.Get(ctx, "parity", "missing"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("Get(missing) = %v, want ErrNotFound", err)
	}
}

// ListOrderParity 校验所有后端都按 key 升序返回，limit > 0 时返回排序后的前缀范围。
func ListOrderParity(t *testing.T, newStore Factory) {
	t.Helper()
	ctx := context.Background()
	s := newStore(t)

	keys := []string{"b", "a", "d", "c", "ab", "a*b", "axb"}
	for _, key := range keys {
		if err := s.Put(ctx, "list", key, []byte(key)); err != nil {
			t.Fatalf("Put(%q): %v", key, err)
		}
	}
	// 其它 namespace 不应出现在结果中。
	if err := s.Put(ctx, "other", "a", []byte("x")); err != nil {
		t.Fatalf("Put(other): %v", err)
	}

	items, err := s.List(ctx, "list", "", 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	want := []string{"a", "a*b", "ab", "axb", "b", "c", "d"}
	if len(items) != len(want) {
		t.Fatalf("List keys = %v, want %v", kvKeys(items), want)
	}
	for i := range want {
		if items[i].Key != want[i] {
			t.Fatalf("List keys = %v, want %v", kvKeys(items), want)
		}
	}

	items, err = s.List(ctx, "list", "a", 2)
	if err != nil {
		t.Fatalf("List limit: %v", err)
	}
	if want := []string{"a", "a*b"}; len(items) != 2 || items[0].Key != want[0] || items[1].Key != want[1] {
		t.Fatalf("List(prefix=a, limit=2) = %v, want %v", kvKeys(items), want)
	}

	// 前缀是字面前缀，不能被 Redis glob 当成通配符。
	items, err = s.List(ctx, "list", "a*", 0)
	if err != nil {
		t.Fatalf("List glob prefix: %v", err)
	}
	if want := []string{"a*b"}; len(items) != 1 || items[0].Key != want[0] {
		t.Fatalf("List(prefix=a*) = %v, want %v", kvKeys(items), want)
	}
}

// ContextCancellation 校验所有方法都响应 ctx 取消。
func ContextCancellation(t *testing.T, newStore Factory) {
	t.Helper()
	s := newStore(t)
	ctx := context.Background()
	if err := s.Put(ctx, "ctx", "k", []byte("v")); err != nil {
		t.Fatalf("Put: %v", err)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()

	if _, err := s.Get(canceled, "ctx", "k"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Get(canceled) = %v, want context.Canceled", err)
	}
	if err := s.Put(canceled, "ctx", "k2", []byte("v")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Put(canceled) = %v, want context.Canceled", err)
	}
	if _, err := s.CAS(canceled, "ctx", "k", []byte("v"), []byte("v2")); !errors.Is(err, context.Canceled) {
		t.Fatalf("CAS(canceled) = %v, want context.Canceled", err)
	}
	if err := s.Delete(canceled, "ctx", "k"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Delete(canceled) = %v, want context.Canceled", err)
	}
	if _, err := s.List(canceled, "ctx", "", 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("List(canceled) = %v, want context.Canceled", err)
	}

	// 取消不应影响已有数据。
	got, err := s.Get(ctx, "ctx", "k")
	if err != nil || string(got) != "v" {
		t.Fatalf("Get after canceled ops = %q, %v", got, err)
	}
}

// TTLCAS 校验 state.TTLCAS 扩展：写入时设置 TTL，更新时刷新 TTL 而不是保留旧值。
func TTLCAS(t *testing.T, newStore Factory) {
	t.Helper()
	s := newStore(t)
	if _, ok := s.(state.TTLCAS); !ok {
		t.Skip("store does not implement state.TTLCAS")
	}
	ctx := context.Background()

	if ok, err := state.CASWithTTL(ctx, s, "ttl", "k", nil, []byte("v1"), 40*time.Millisecond); err != nil || !ok {
		t.Fatalf("create = %v, %v", ok, err)
	}
	time.Sleep(80 * time.Millisecond)
	if _, err := s.Get(ctx, "ttl", "k"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("Get after create TTL = %v, want ErrNotFound", err)
	}

	// 给 recreate 留出足够窗口：CI 的 -race/并行构建可能让两步之间超过 150ms，
	// 导致 CAS 因 TTL 已过期而失败（假阴性）。刷新后等待超过旧 TTL 以证明 TTL
	// 确实被刷新，而不是保留了旧值。
	if ok, err := state.CASWithTTL(ctx, s, "ttl", "k", nil, []byte("v1"), 2*time.Second); err != nil || !ok {
		t.Fatalf("recreate = %v, %v", ok, err)
	}
	if ok, err := state.CASWithTTL(ctx, s, "ttl", "k", []byte("v1"), []byte("v2"), time.Hour); err != nil || !ok {
		t.Fatalf("refresh = %v, %v", ok, err)
	}
	time.Sleep(2200 * time.Millisecond)
	got, err := s.Get(ctx, "ttl", "k")
	if err != nil || string(got) != "v2" {
		t.Fatalf("Get after TTL refresh = %q, %v; want v2 alive", got, err)
	}
}

func kvKeys(items []state.KV) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, item.Key)
	}
	return out
}
