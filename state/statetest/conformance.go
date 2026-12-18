// Package statetest 提供 state.Store 各后端的共享一致性测试。
//
// 修复 #276：memory/file/sqlite/redis 曾对 nil/空值、List 顺序与 limit、
// ctx 取消给出不同结果。这里的用例是所有后端都必须通过的契约，各后端在
// 自己的 *_test.go 中通过 Run/RunSuite 接入；Redis 用例在未设置 REDIS_URL
// 时由调用方跳过。
//
// TTL 相关契约需要可控时钟以避免真实 sleep：支持时钟注入的后端通过
// Suite.NewClocked 提供 Store，其余后端在自己的 *_test.go 中用确定性数据
// （例如 PEXPIREAT/PEXPIRE）覆盖等价语义。
package statetest

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// Factory 返回一个隔离的 Store 实例；每次调用都必须使用独立的 namespace/prefix。
type Factory func(t *testing.T) state.Store

// ClockedFactory 返回使用指定时钟的 Store 实例，用于确定性 TTL 测试。
type ClockedFactory func(t *testing.T, now func() time.Time) state.Store

// Suite 描述一个后端的共享契约能力。
type Suite struct {
	New Factory
	// NewClocked 可选；实现后启用基于注入时钟的确定性 TTL 契约。
	NewClocked ClockedFactory
	// TTLFallback 可选：后端无法注入时钟时（例如 Redis 服务端过期），
	// 为 TTLCAS/TTLPreservation/ExpiredValueCAS/CASWithTTLNonPositive 提供
	// 后端特定的确定性等价验证，避免以 t.Skip 跳过服务测试。
	TTLFallback func(t *testing.T, name string)
}

// Run 执行全部后端一致性用例（无时钟注入）。
func Run(t *testing.T, newStore Factory) {
	t.Helper()
	RunSuite(t, Suite{New: newStore})
}

// RunSuite 执行后端一致性用例。
func RunSuite(t *testing.T, suite Suite) {
	t.Helper()
	if suite.New == nil {
		t.Fatal("statetest: Suite.New is required")
	}
	t.Run("NilValueParity", func(t *testing.T) { NilValueParity(t, suite.New) })
	t.Run("ListOrderParity", func(t *testing.T) { ListOrderParity(t, suite.New) })
	t.Run("ContextCancellation", func(t *testing.T) { ContextCancellation(t, suite.New) })
	t.Run("DeleteIfConformance", func(t *testing.T) { DeleteIfConformance(t, suite.New) })
	t.Run("CASLinearizability", func(t *testing.T) { CASLinearizability(t, suite.New) })
	t.Run("ValueImmutability", func(t *testing.T) { ValueImmutability(t, suite.New) })
	t.Run("ValidationParity", func(t *testing.T) { ValidationParity(t, suite.New) })
	t.Run("TTLCAS", func(t *testing.T) { ttlOrSkip(t, suite, "TTLCAS", TTLCAS) })
	t.Run("TTLPreservation", func(t *testing.T) { ttlOrSkip(t, suite, "TTLPreservation", TTLPreservation) })
	t.Run("ExpiredValueCAS", func(t *testing.T) { ttlOrSkip(t, suite, "ExpiredValueCAS", ExpiredValueCAS) })
	t.Run("CASWithTTLNonPositive", func(t *testing.T) { ttlOrSkip(t, suite, "CASWithTTLNonPositive", CASWithTTLNonPositive) })
}

func ttlOrSkip(t *testing.T, suite Suite, name string, fn func(*testing.T, ClockedFactory)) {
	t.Helper()
	if suite.NewClocked != nil {
		fn(t, suite.NewClocked)
		return
	}
	if suite.TTLFallback != nil {
		suite.TTLFallback(t, name)
		return
	}
	t.Skip("store has no injectable clock; provide NewClocked or TTLFallback instead of skipping service tests")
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

	keys := []string{"b", "a", "d", "c", "ab", "a*b", "axb", "a?b", "a[b]", `a\b`}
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
	want := []string{"a", "a*b", "a?b", "a[b]", `a\b`, "ab", "axb", "b", "c", "d"}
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
	if _, err := state.CASWithTTL(canceled, s, "ctx", "k", []byte("v"), []byte("v2"), time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("CASWithTTL(canceled) = %v, want context.Canceled", err)
	}
	if err := s.Delete(canceled, "ctx", "k"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Delete(canceled) = %v, want context.Canceled", err)
	}
	if _, err := state.DeleteIf(canceled, s, "ctx", "k", []byte("v")); !errors.Is(err, context.Canceled) {
		t.Fatalf("DeleteIf(canceled) = %v, want context.Canceled", err)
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

// DeleteIfConformance 校验条件删除只删除值匹配的 key，不匹配/不存在/重复删除返回 false。
func DeleteIfConformance(t *testing.T, newStore Factory) {
	t.Helper()
	ctx := context.Background()
	s := newStore(t)
	const ns = "deleteif"

	if err := s.Put(ctx, ns, "k", []byte("v1")); err != nil {
		t.Fatalf("Put k: %v", err)
	}
	if err := s.Put(ctx, ns, "empty", nil); err != nil {
		t.Fatalf("Put empty: %v", err)
	}
	if err := s.Put(ctx, ns, "other", []byte("keep")); err != nil {
		t.Fatalf("Put other: %v", err)
	}

	ok, err := state.DeleteIf(ctx, s, ns, "k", []byte("wrong"))
	if err != nil || ok {
		t.Fatalf("DeleteIf(mismatch) = %v, %v; want false, nil", ok, err)
	}
	if got, err := s.Get(ctx, ns, "k"); err != nil || string(got) != "v1" {
		t.Fatalf("Get after mismatch = %q, %v; want v1 intact", got, err)
	}

	ok, err = state.DeleteIf(ctx, s, ns, "k", []byte("v1"))
	if err != nil || !ok {
		t.Fatalf("DeleteIf(match) = %v, %v; want true, nil", ok, err)
	}
	if _, err := s.Get(ctx, ns, "k"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("Get after delete = %v, want ErrNotFound", err)
	}
	if ok, err := state.DeleteIf(ctx, s, ns, "k", []byte("v1")); err != nil || ok {
		t.Fatalf("DeleteIf(repeat) = %v, %v; want false, nil", ok, err)
	}
	if ok, err := state.DeleteIf(ctx, s, ns, "missing", []byte("v1")); err != nil || ok {
		t.Fatalf("DeleteIf(missing) = %v, %v; want false, nil", ok, err)
	}

	// nil/空值规范化后可用空切片/ nil 匹配删除。
	if ok, err := state.DeleteIf(ctx, s, ns, "empty", nil); err != nil || !ok {
		t.Fatalf("DeleteIf(empty, nil) = %v, %v; want true, nil", ok, err)
	}
	if got, err := s.Get(ctx, ns, "other"); err != nil || string(got) != "keep" {
		t.Fatalf("unrelated key changed: %q, %v", got, err)
	}
}

// CASLinearizability 校验并发 CAS 的线性一致性：同一旧值只能有一个赢家，
// 乐观递增循环不会丢失更新（能抓住删除比较逻辑或非原子读改写）。
func CASLinearizability(t *testing.T, newStore Factory) {
	t.Helper()
	ctx := context.Background()
	s := newStore(t)
	const n = 32

	t.Run("CreateOnlyOneWinner", func(t *testing.T) {
		start := make(chan struct{})
		type res struct {
			i   int
			ok  bool
			err error
		}
		results := make(chan res, n)
		var wg sync.WaitGroup
		wg.Add(n)
		for i := range n {
			go func(i int) {
				defer wg.Done()
				<-start
				ok, err := s.CAS(ctx, "cas", "create", nil, []byte(fmt.Sprintf("w%d", i)))
				results <- res{i: i, ok: ok, err: err}
			}(i)
		}
		close(start)
		wg.Wait()
		close(results)
		winners := 0
		var winner int
		for r := range results {
			if r.err != nil {
				t.Fatalf("CAS error: %v", r.err)
			}
			if r.ok {
				winners++
				winner = r.i
			}
		}
		if winners != 1 {
			t.Fatalf("create CAS winners = %d, want exactly 1", winners)
		}
		got, err := s.Get(ctx, "cas", "create")
		if err != nil || string(got) != fmt.Sprintf("w%d", winner) {
			t.Fatalf("winner value = %q (winner %d), err=%v", got, winner, err)
		}
	})

	t.Run("SameOldOnlyOneWinner", func(t *testing.T) {
		const key = "swap"
		if err := s.Put(ctx, "cas", key, []byte("old")); err != nil {
			t.Fatalf("Put: %v", err)
		}
		ready := make(chan struct{}, n)
		start := make(chan struct{})
		var wg sync.WaitGroup
		var winners atomic.Int32
		for i := range n {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				ready <- struct{}{}
				<-start
				ok, err := s.CAS(ctx, "cas", key, []byte("old"), []byte(fmt.Sprintf("new%d", i)))
				if err != nil {
					t.Errorf("CAS: %v", err)
					return
				}
				if ok {
					winners.Add(1)
				}
			}(i)
		}
		for range n {
			<-ready
		}
		close(start)
		wg.Wait()
		if got := winners.Load(); got != 1 {
			t.Fatalf("same-old CAS winners = %d, want exactly 1", got)
		}
		got, err := s.Get(ctx, "cas", key)
		if err != nil || len(got) < 3 || string(got[:3]) != "new" {
			t.Fatalf("value after CAS race = %q, err=%v", got, err)
		}
	})

	t.Run("IncrementLoopNoLostUpdate", func(t *testing.T) {
		const key = "counter"
		if ok, err := s.CAS(ctx, "cas", key, nil, []byte("0")); err != nil || !ok {
			t.Fatalf("create counter = %v, %v", ok, err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		for range n {
			wg.Go(func() {
				<-start
				for {
					cur, err := s.Get(ctx, "cas", key)
					if err != nil {
						t.Errorf("Get counter: %v", err)
						return
					}
					v, err := strconv.Atoi(string(cur))
					if err != nil {
						t.Errorf("parse counter %q: %v", cur, err)
						return
					}
					ok, err := s.CAS(ctx, "cas", key, cur, []byte(strconv.Itoa(v+1)))
					if err != nil {
						t.Errorf("CAS counter: %v", err)
						return
					}
					if ok {
						return
					}
				}
			})
		}
		close(start)
		wg.Wait()
		got, err := s.Get(ctx, "cas", key)
		if err != nil || string(got) != strconv.Itoa(n) {
			t.Fatalf("counter after %d CAS increments = %q, err=%v; lost update detected", n, got, err)
		}
	})
}

// ValueImmutability 校验输入/输出切片不与后端内部存储共享底层数组。
func ValueImmutability(t *testing.T, newStore Factory) {
	t.Helper()
	ctx := context.Background()
	s := newStore(t)
	const ns = "immutable"

	in := []byte("v1")
	if err := s.Put(ctx, ns, "put", in); err != nil {
		t.Fatalf("Put: %v", err)
	}
	in[0] = 'X'
	got, err := s.Get(ctx, ns, "put")
	if err != nil || string(got) != "v1" {
		t.Fatalf("Get after input mutation = %q, %v; want v1", got, err)
	}
	got[0] = 'Y'
	got2, err := s.Get(ctx, ns, "put")
	if err != nil || string(got2) != "v1" {
		t.Fatalf("Get after output mutation = %q, %v; want v1", got2, err)
	}

	newVal := []byte("v2")
	if ok, err := s.CAS(ctx, ns, "put", []byte("v1"), newVal); err != nil || !ok {
		t.Fatalf("CAS = %v, %v", ok, err)
	}
	newVal[0] = 'Z'
	got, err = s.Get(ctx, ns, "put")
	if err != nil || string(got) != "v2" {
		t.Fatalf("Get after CAS new mutation = %q, %v; want v2", got, err)
	}

	if err := s.Put(ctx, ns, "b", []byte("bb")); err != nil {
		t.Fatalf("Put b: %v", err)
	}
	items, err := s.List(ctx, ns, "", 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for i := range items {
		if len(items[i].Value) > 0 {
			items[i].Value[0] = 'Q'
		}
	}
	items2, err := s.List(ctx, ns, "", 0)
	if err != nil {
		t.Fatalf("List 2: %v", err)
	}
	for _, item := range items2 {
		if item.Key == "put" && string(item.Value) != "v2" {
			t.Fatalf("stored value mutated via List output: %q", item.Value)
		}
		if item.Key == "b" && string(item.Value) != "bb" {
			t.Fatalf("stored value mutated via List output: %q", item.Value)
		}
	}
}

// ValidationParity 校验所有后端对空 namespace/key 的输入校验一致。
func ValidationParity(t *testing.T, newStore Factory) {
	t.Helper()
	ctx := context.Background()
	s := newStore(t)

	cases := []struct {
		name string
		ns   string
		key  string
		want error
	}{
		{name: "empty-namespace", ns: "", key: "k", want: state.ErrEmptyNamespace},
		{name: "empty-key", ns: "ns", key: "", want: state.ErrEmptyKey},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := s.Get(ctx, tc.ns, tc.key); !errors.Is(err, tc.want) {
				t.Fatalf("Get = %v, want %v", err, tc.want)
			}
			if err := s.Put(ctx, tc.ns, tc.key, []byte("v")); !errors.Is(err, tc.want) {
				t.Fatalf("Put = %v, want %v", err, tc.want)
			}
			if _, err := s.CAS(ctx, tc.ns, tc.key, nil, []byte("v")); !errors.Is(err, tc.want) {
				t.Fatalf("CAS = %v, want %v", err, tc.want)
			}
			if _, err := state.CASWithTTL(ctx, s, tc.ns, tc.key, nil, []byte("v"), time.Minute); !errors.Is(err, tc.want) {
				t.Fatalf("CASWithTTL = %v, want %v", err, tc.want)
			}
			if err := s.Delete(ctx, tc.ns, tc.key); !errors.Is(err, tc.want) {
				t.Fatalf("Delete = %v, want %v", err, tc.want)
			}
			if _, err := state.DeleteIf(ctx, s, tc.ns, tc.key, []byte("v")); !errors.Is(err, tc.want) {
				t.Fatalf("DeleteIf = %v, want %v", err, tc.want)
			}
		})
	}
	if _, err := s.List(ctx, "", "", 0); !errors.Is(err, state.ErrEmptyNamespace) {
		t.Fatalf("List(empty namespace) = %v, want ErrEmptyNamespace", err)
	}
	// 空 prefix 是合法的列表查询。
	if _, err := s.List(ctx, "valid", "", 0); err != nil {
		t.Fatalf("List(empty prefix) = %v, want nil", err)
	}
}

// TTLCAS 校验 state.TTLCAS 扩展：写入时设置 TTL，更新时刷新 TTL 而不是保留旧值。
func TTLCAS(t *testing.T, newClocked ClockedFactory) {
	t.Helper()
	ctx := context.Background()
	base := time.Unix(1_700_000_000, 0).UTC()
	now := base
	s := newClocked(t, func() time.Time { return now })
	if _, ok := s.(state.TTLCAS); !ok {
		t.Skip("store does not implement state.TTLCAS")
	}

	if ok, err := state.CASWithTTL(ctx, s, "ttl", "k", nil, []byte("v1"), time.Hour); err != nil || !ok {
		t.Fatalf("create = %v, %v", ok, err)
	}
	now = base.Add(time.Hour + time.Nanosecond)
	if _, err := s.Get(ctx, "ttl", "k"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("Get after create TTL = %v, want ErrNotFound", err)
	}

	t1 := now
	if ok, err := state.CASWithTTL(ctx, s, "ttl", "k", nil, []byte("v1"), time.Hour); err != nil || !ok {
		t.Fatalf("recreate = %v, %v", ok, err)
	}
	now = t1.Add(30 * time.Minute)
	if ok, err := state.CASWithTTL(ctx, s, "ttl", "k", []byte("v1"), []byte("v2"), 2*time.Hour); err != nil || !ok {
		t.Fatalf("refresh = %v, %v", ok, err)
	}
	// 超过旧 TTL（t1+1h）但未到刷新后的 2h：刷新必须生效。
	now = t1.Add(time.Hour + time.Nanosecond)
	got, err := s.Get(ctx, "ttl", "k")
	if err != nil || string(got) != "v2" {
		t.Fatalf("Get after TTL refresh = %q, %v; want v2 alive", got, err)
	}
	// 刷新后的 2h 到期后必须过期。
	now = t1.Add(30*time.Minute + 2*time.Hour + time.Nanosecond)
	if _, err := s.Get(ctx, "ttl", "k"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("Get after refreshed TTL = %v, want ErrNotFound", err)
	}
}

// TTLPreservation 校验普通 CAS / 失败的 CAS / 失败的 DeleteIf 保留原 TTL，
// CASWithTTL(ttl<=0) 也不清除也不延长当前 TTL。
func TTLPreservation(t *testing.T, newClocked ClockedFactory) {
	t.Helper()
	ctx := context.Background()
	base := time.Unix(1_700_100_000, 0).UTC()
	now := base
	s := newClocked(t, func() time.Time { return now })

	keys := []string{"cas", "cas-mismatch", "deleteif-mismatch", "ttl-zero", "ttl-negative"}
	for _, key := range keys {
		if err := s.Put(ctx, "ttlkeep", key, []byte("v1"), state.WithTTL(time.Hour)); err != nil {
			t.Fatalf("Put(%s): %v", key, err)
		}
	}
	now = base.Add(30 * time.Minute)
	if ok, err := s.CAS(ctx, "ttlkeep", "cas", []byte("v1"), []byte("v2")); err != nil || !ok {
		t.Fatalf("CAS cas = %v, %v", ok, err)
	}
	if ok, err := s.CAS(ctx, "ttlkeep", "cas-mismatch", []byte("wrong"), []byte("v2")); err != nil || ok {
		t.Fatalf("CAS mismatch = %v, %v; want false, nil", ok, err)
	}
	if ok, err := state.DeleteIf(ctx, s, "ttlkeep", "deleteif-mismatch", []byte("wrong")); err != nil || ok {
		t.Fatalf("DeleteIf mismatch = %v, %v; want false, nil", ok, err)
	}
	if ok, err := state.CASWithTTL(ctx, s, "ttlkeep", "ttl-zero", []byte("v1"), []byte("v2"), 0); err != nil || !ok {
		t.Fatalf("CASWithTTL(0) = %v, %v", ok, err)
	}
	if ok, err := state.CASWithTTL(ctx, s, "ttlkeep", "ttl-negative", []byte("v1"), []byte("v2"), -time.Minute); err != nil || !ok {
		t.Fatalf("CASWithTTL(negative) = %v, %v", ok, err)
	}
	now = base.Add(31 * time.Minute)
	for _, key := range []string{"cas", "ttl-zero", "ttl-negative"} {
		got, err := s.Get(ctx, "ttlkeep", key)
		if err != nil || string(got) != "v2" {
			t.Fatalf("Get(%s) before expiry = %q, %v; want v2", key, got, err)
		}
	}

	// 到原 TTL 边界后全部必须过期：CAS/DeleteIf/CASWithTTL<=0 均不得清除 TTL。
	now = base.Add(time.Hour)
	for _, key := range keys {
		if _, err := s.Get(ctx, "ttlkeep", key); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("Get(%s) at original TTL = %v, want ErrNotFound (TTL was cleared/extended)", key, err)
		}
	}
}

// ExpiredValueCAS 校验过期值不能通过 CAS(old!=nil) 复活；CAS(nil,...) 可重新创建。
func ExpiredValueCAS(t *testing.T, newClocked ClockedFactory) {
	t.Helper()
	ctx := context.Background()
	base := time.Unix(1_700_200_000, 0).UTC()
	now := base
	s := newClocked(t, func() time.Time { return now })

	if err := s.Put(ctx, "expired", "k", []byte("v1"), state.WithTTL(time.Hour)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	now = base.Add(2 * time.Hour)
	if ok, err := s.CAS(ctx, "expired", "k", []byte("v1"), []byte("v2")); err != nil || ok {
		t.Fatalf("CAS(expired old) = %v, %v; want false, nil", ok, err)
	}
	if _, err := s.Get(ctx, "expired", "k"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("Get after expired CAS = %v, want ErrNotFound", err)
	}
	if ok, err := state.DeleteIf(ctx, s, "expired", "k", []byte("v1")); err != nil || ok {
		t.Fatalf("DeleteIf(expired) = %v, %v; want false, nil", ok, err)
	}
	if ok, err := s.CAS(ctx, "expired", "k", nil, []byte("v3")); err != nil || !ok {
		t.Fatalf("CAS(create after expiry) = %v, %v; want true, nil", ok, err)
	}
	if got, err := s.Get(ctx, "expired", "k"); err != nil || string(got) != "v3" {
		t.Fatalf("Get after recreate = %q, %v; want v3", got, err)
	}

	// 存储里仍有过期条目时，CAS(nil) 也必须视作 key 不存在。
	if err := s.Put(ctx, "expired", "k2", []byte("old"), state.WithTTL(time.Hour)); err != nil {
		t.Fatalf("Put k2: %v", err)
	}
	now = now.Add(2 * time.Hour)
	if ok, err := state.CASWithTTL(ctx, s, "expired", "k2", nil, []byte("new"), time.Minute); err != nil || !ok {
		t.Fatalf("CASWithTTL(create over expired) = %v, %v; want true, nil", ok, err)
	}
	if got, err := s.Get(ctx, "expired", "k2"); err != nil || string(got) != "new" {
		t.Fatalf("Get k2 = %q, %v; want new", got, err)
	}
}

// CASWithTTLNonPositive 校验 CASWithTTL(ttl<=0) 不设置、不清除也不延长 TTL；
// Put(WithTTL(<=0)) 表示永不过期。
func CASWithTTLNonPositive(t *testing.T, newClocked ClockedFactory) {
	t.Helper()
	ctx := context.Background()
	base := time.Unix(1_700_300_000, 0).UTC()
	now := base
	s := newClocked(t, func() time.Time { return now })

	for _, tc := range []struct {
		key string
		ttl time.Duration
	}{
		{"create-zero", 0},
		{"create-negative", -time.Hour},
	} {
		ok, err := state.CASWithTTL(ctx, s, "ttlzero", tc.key, nil, []byte("v"), tc.ttl)
		if err != nil || !ok {
			t.Fatalf("CASWithTTL create %s = %v, %v", tc.key, ok, err)
		}
	}
	if err := s.Put(ctx, "ttlzero", "put-zero", []byte("v"), state.WithTTL(0)); err != nil {
		t.Fatalf("Put ttl 0: %v", err)
	}
	if err := s.Put(ctx, "ttlzero", "put-negative", []byte("v"), state.WithTTL(-time.Hour)); err != nil {
		t.Fatalf("Put ttl negative: %v", err)
	}
	for _, key := range []string{"keep-zero", "keep-negative"} {
		if err := s.Put(ctx, "ttlzero", key, []byte("v1"), state.WithTTL(time.Hour)); err != nil {
			t.Fatalf("Put(%s): %v", key, err)
		}
	}
	if err := s.Put(ctx, "ttlzero", "no-ttl", []byte("v1")); err != nil {
		t.Fatalf("Put no-ttl: %v", err)
	}

	now = base.Add(30 * time.Minute)
	if ok, err := state.CASWithTTL(ctx, s, "ttlzero", "keep-zero", []byte("v1"), []byte("v2"), 0); err != nil || !ok {
		t.Fatalf("CASWithTTL keep-zero = %v, %v", ok, err)
	}
	if ok, err := state.CASWithTTL(ctx, s, "ttlzero", "keep-negative", []byte("v1"), []byte("v2"), -time.Minute); err != nil || !ok {
		t.Fatalf("CASWithTTL keep-negative = %v, %v", ok, err)
	}
	if ok, err := state.CASWithTTL(ctx, s, "ttlzero", "no-ttl", []byte("v1"), []byte("v2"), -time.Minute); err != nil || !ok {
		t.Fatalf("CASWithTTL no-ttl = %v, %v", ok, err)
	}

	now = base.Add(time.Hour)
	for _, key := range []string{"keep-zero", "keep-negative"} {
		if _, err := s.Get(ctx, "ttlzero", key); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("Get(%s) at original TTL = %v, want ErrNotFound", key, err)
		}
	}
	for _, key := range []string{"create-zero", "create-negative", "put-zero", "put-negative", "no-ttl"} {
		if _, err := s.Get(ctx, "ttlzero", key); err != nil {
			t.Fatalf("Get(%s) with no TTL = %v, want alive without expiry", key, err)
		}
	}
	now = base.Add(10 * 365 * 24 * time.Hour)
	for _, key := range []string{"create-zero", "create-negative", "put-zero", "put-negative", "no-ttl"} {
		if _, err := s.Get(ctx, "ttlzero", key); err != nil {
			t.Fatalf("Get(%s) after long time = %v, want alive without expiry", key, err)
		}
	}
}

func kvKeys(items []state.KV) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, item.Key)
	}
	return out
}
