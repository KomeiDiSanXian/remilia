package interaction

import (
	"context"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// benchRegistry 返回带固定时钟、内存 state.Store 的 Registry，以及一笔
// 已注册的多击 token 记录。
func benchRegistry(b *testing.B) (*Registry, Record) {
	b.Helper()
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	reg := NewRegistry(state.NewMemory()).SetClock(func() time.Time { return now })
	rec, err := reg.Register(context.Background(), Record{
		Token:    "bench-token",
		Tenant:   "default",
		Platform: "onebot",
		Account:  "10001",
		Chat:     "chat-1",
		User:     "user-1",
		Expires:  now.Add(time.Hour),
	})
	if err != nil {
		b.Fatal(err)
	}
	return reg, rec
}

// BenchmarkRegistryRegister 测量交互 token 注册：单个 goroutine，写入
// state.Memory 并序列化包含 chat/user 绑定的记录，测量 JSON 编码 + Put 延迟与分配。
func BenchmarkRegistryRegister(b *testing.B) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	reg := NewRegistry(state.NewMemory()).SetClock(func() time.Time { return now })
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, err := reg.Register(ctx, Record{
			Token:    "token-" + time.Duration(i).String(),
			Tenant:   "default",
			Platform: "onebot",
			Account:  "10001",
			Chat:     "chat-1",
			User:     "user-1",
			Expires:  now.Add(time.Hour),
		})
		if err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkRegistryConsume 测量单次点击 token 的校验与消费：单个 goroutine，
// 每次迭代 Consume 预注册的多击 token（非 single-use 快速路径），测量读取、
// 反序列化与绑定对象/会话校验成本。
func BenchmarkRegistryConsume(b *testing.B) {
	reg, rec := benchRegistry(b)
	ctx := context.Background()
	claim := Claim{Chat: "chat-1", User: "user-1"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := reg.Consume(ctx, rec.Token, claim); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkRegistryConsumeSingleUse 测量 single-use token 的并发安全消费路径：
// 单个 goroutine，每轮先重置记录再执行 Get + CAS，测量 JSON 编解码与 CAS 更新成本。
func BenchmarkRegistryConsumeSingleUse(b *testing.B) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	store := state.NewMemory()
	reg := NewRegistry(store).SetClock(func() time.Time { return now })
	raw := []byte(`{"token":"single","chat":"chat-1","user":"user-1","expires":"2026-12-01T01:00:00Z","single_use":true}`)
	claim := Claim{Chat: "chat-1", User: "user-1"}
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := store.Put(ctx, Namespace, Key("single"), raw); err != nil {
			b.Fatal(err)
		}
		if _, err := reg.Consume(ctx, "single", claim); err != nil {
			b.Fatal(err)
		}
	}
}
