package runtime

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/spool/redisstream"
	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

// quotaGateSpool 模拟 spool 配额耗尽：blocked 期间 Append 返回指定的配额错误，
// 恢复后委托真实 spool 持久化（#351 回归测试用）。
type quotaGateSpool struct {
	inner   spool.Spool
	err     error
	blocked atomic.Bool
	calls   atomic.Int64
}

func (s *quotaGateSpool) Append(ctx context.Context, d transport.Delivery) (spool.Stored, error) {
	s.calls.Add(1)
	if s.blocked.Load() {
		return spool.Stored{}, s.err
	}
	return s.inner.Append(ctx, d)
}

func (s *quotaGateSpool) Read(ctx context.Context, from transport.Pos) ([]transport.Delivery, error) {
	return s.inner.Read(ctx, from)
}

func (s *quotaGateSpool) Commit(ctx context.Context, receipt transport.Receipt) error {
	return s.inner.Commit(ctx, receipt)
}

func (s *quotaGateSpool) Replay(ctx context.Context) (<-chan transport.Delivery, error) {
	return s.inner.Replay(ctx)
}

func (s *quotaGateSpool) Stats() spool.Stats { return s.inner.Stats() }

func stopRuntime(t *testing.T, rt *Runtime) {
	t.Helper()
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rt.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

// TestRuntimeSpoolQuotaAppliesBackpressure 覆盖 #351：spool 配额耗尽时不能
// Nack-and-continue 丢弃推送型入口的事件；应阻塞重试、Ready=false，配额恢复
// 后继续处理并恢复健康。分别覆盖 WAL 与 Redis Stream 的配额错误路径。
func TestRuntimeSpoolQuotaAppliesBackpressure(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "wal-quota", err: wal.ErrQuotaExceeded},
		{name: "redis-stream-quota", err: redisstream.ErrQuotaExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// #729：内存 spool 路径迁移到 synctest；time.After 成为虚拟时钟保护。
			synctest.Test(t, func(t *testing.T) {
				account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "quota"}
				src := mock.NewSource(account)
				gate := &quotaGateSpool{inner: spool.NewMemory(), err: tc.err}
				gate.blocked.Store(true)
				quotaErrCh := make(chan error, 1)
				handledCh := make(chan struct{}, 1)
				rt, err := New(Config{
					Account: account,
					Sources: []transport.Source{src},
					Codec:   testCodec{},
					Spool:   gate,
					Handler: HandlerFunc(func(context.Context, event.Event) error {
						handledCh <- struct{}{}
						return nil
					}),
					OnError: func(err error) {
						select {
						case quotaErrCh <- err:
						default:
						}
					},
				})
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				t.Cleanup(func() {
					stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					_ = rt.Stop(stopCtx)
				})
				if err := rt.Start(context.Background()); err != nil {
					t.Fatalf("Start: %v", err)
				}
				if !src.Push(transport.Delivery{
					Receipt: "r1",
					Raw:     transport.RawEvent{Payload: []byte("chat-1")},
				}) {
					t.Fatal("Push failed")
				}

				select {
				case <-quotaErrCh:
				case <-time.After(4 * time.Second):
					t.Fatal("timed out waiting for spool quota backpressure report")
				}
				health := rt.Health()
				if health.Ready || health.Reason == "" {
					t.Fatalf("health while blocked = %+v, want not ready with reason", health)
				}
				if health.LastError == "" || !strings.Contains(health.LastError, "quota") {
					t.Fatalf("health last error = %q, want quota error", health.LastError)
				}
				if got := rt.Stats(); got.Ingested != 0 || got.Handled != 0 {
					t.Fatalf("stats while blocked = %+v, want no ingest/handled", got)
				}
				if len(src.Acked()) != 0 || len(src.Nacked()) != 0 {
					t.Fatalf("acked=%v nacked=%v while blocked, want none", src.Acked(), src.Nacked())
				}

				// 配额恢复：等待中的 delivery 必须被持久化、处理、ACK，且没有 Nack 丢弃。
				gate.blocked.Store(false)
				select {
				case <-handledCh:
				case <-time.After(4 * time.Second):
					t.Fatal("timed out waiting for delivery after quota recovery")
				}
				if len(src.Nacked()) != 0 {
					t.Fatalf("nacked = %v, want no Nack-and-drop on quota error", src.Nacked())
				}
				if acked := src.Acked(); len(acked) != 1 || acked[0] != "r1" {
					t.Fatalf("acked = %v, want [r1]", acked)
				}
				if health := rt.Health(); !health.Ready || health.Reason != "" {
					t.Fatalf("health after recovery = %+v, want ready with no reason", health)
				}
				if got := rt.Stats(); got.Ingested != 1 {
					t.Fatalf("ingested after recovery = %d, want 1", got.Ingested)
				}
				if gate.calls.Load() < 2 {
					// 第一次调用失败，必须至少经过一次重试才成功。
					t.Fatalf("append calls = %d, want at least one retry after quota recovery", gate.calls.Load())
				}
				// Stop 等待 chat 队列排空，确保 handler 后的 spool.Commit 完成。
				stopRuntime(t, rt)
				if got := rt.Stats(); got.Handled != 1 {
					t.Fatalf("handled after recovery = %d, want 1", got.Handled)
				}
				if stats := gate.inner.Stats(); stats.Committed != 1 || stats.Pending != 0 {
					t.Fatalf("inner spool stats = %+v, want committed=1 pending=0", stats)
				}
			})
		})
	}

	t.Run("context-cancel-unblocks", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "quota-cancel"}
			src := mock.NewSource(account)
			gate := &quotaGateSpool{inner: spool.NewMemory(), err: wal.ErrQuotaExceeded}
			gate.blocked.Store(true)
			quotaErrCh := make(chan error, 1)
			rt, err := New(Config{
				Account: account,
				Sources: []transport.Source{src},
				Codec:   testCodec{},
				Spool:   gate,
				Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
				OnError: func(err error) {
					select {
					case quotaErrCh <- err:
					default:
					}
				},
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			startCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			defer func() {
				stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer stopCancel()
				_ = rt.Stop(stopCtx)
			}()
			if err := rt.Start(startCtx); err != nil {
				t.Fatalf("Start: %v", err)
			}
			if !src.Push(transport.Delivery{
				Receipt: "r-cancel",
				Raw:     transport.RawEvent{Payload: []byte("chat-1")},
			}) {
				t.Fatal("Push failed")
			}
			select {
			case <-quotaErrCh:
			case <-time.After(4 * time.Second):
				t.Fatal("timed out waiting for quota backpressure")
			}
			cancel()
			stopRuntime(t, rt)
			if len(src.Nacked()) != 0 || len(src.Acked()) != 0 {
				t.Fatalf("acked=%v nacked=%v, want neither after cancellation", src.Acked(), src.Nacked())
			}
			if rt.Stats().Ingested != 0 {
				t.Fatalf("ingested = %d, want 0", rt.Stats().Ingested)
			}
		})
	})

	t.Run("redis-stream-maxlen", func(t *testing.T) {
		rawURL := os.Getenv("REDIS_URL")
		if rawURL == "" {
			t.Skip("REDIS_URL not set; Redis Stream MaxLen quota integration test skipped")
		}
		parsed, err := redis.ParseURL(rawURL)
		if err != nil {
			t.Fatalf("ParseURL: %v", err)
		}
		client := redis.NewClient(parsed)
		t.Cleanup(func() { _ = client.Close() })
		ctx := context.Background()
		if err := client.Ping(ctx).Err(); err != nil {
			t.Fatalf("Ping: %v", err)
		}
		account := identity.AccountRef{
			Tenant: "t", Platform: "p",
			Account: testutil.UniqueName(t, "quota-"),
		}
		pattern := "{a:" + account.Key() + "}:*"
		t.Cleanup(func() {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			keys, _ := client.Keys(cleanupCtx, pattern).Result()
			if len(keys) > 0 {
				_ = client.Del(cleanupCtx, keys...).Err()
			}
		})
		rs, err := redisstream.Open(ctx, redisstream.Config{
			Account:     account,
			Client:      client,
			MaxLen:      1,
			AuditWindow: -1,
		})
		if err != nil {
			t.Fatalf("redisstream.Open: %v", err)
		}
		// 未提交记录占满 MaxLen=1，后续 Append 将返回 ErrQuotaExceeded。
		if _, err := rs.Append(ctx, transport.Delivery{
			Receipt: "seed",
			Raw:     transport.RawEvent{Payload: []byte("seed")},
		}); err != nil {
			t.Fatalf("seed Append: %v", err)
		}
		src := mock.NewSource(account)
		handledCh := make(chan struct{}, 1)
		quotaErrCh := make(chan error, 1)
		replayOff := false
		rt, err := New(Config{
			Account: account,
			Sources: []transport.Source{src},
			Codec:   testCodec{},
			Spool:   rs,
			Handler: HandlerFunc(func(context.Context, event.Event) error {
				handledCh <- struct{}{}
				return nil
			}),
			ReplayOnStart: &replayOff,
			OnError: func(err error) {
				select {
				case quotaErrCh <- err:
				default:
				}
			},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := rt.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = rt.Stop(stopCtx)
		})
		if !src.Push(transport.Delivery{
			Receipt: "r1",
			Raw:     transport.RawEvent{Payload: []byte("chat-1")},
		}) {
			t.Fatal("Push failed")
		}
		select {
		case <-quotaErrCh:
		case <-time.After(4 * time.Second):
			t.Fatal("timed out waiting for redis stream quota backpressure")
		}
		if rt.Ready() {
			t.Fatal("ready must be false while redis stream quota is exhausted")
		}
		if len(src.Nacked()) != 0 || len(src.Acked()) != 0 {
			t.Fatalf("acked=%v nacked=%v while quota blocked, want none", src.Acked(), src.Nacked())
		}
		// 提交 seed 后 AuditWindow=-1 会裁剪已提交项，配额释放。
		if err := rs.Commit(ctx, "seed"); err != nil {
			t.Fatalf("Commit seed: %v", err)
		}
		select {
		case <-handledCh:
		case <-time.After(4 * time.Second):
			t.Fatal("timed out waiting for delivery after redis stream quota recovery")
		}
		if len(src.Nacked()) != 0 {
			t.Fatalf("nacked = %v, want no Nack-and-drop on redis quota error", src.Nacked())
		}
		if acked := src.Acked(); len(acked) != 1 || acked[0] != "r1" {
			t.Fatalf("acked = %v, want [r1]", acked)
		}
		if !rt.Ready() {
			t.Fatal("ready must be true after redis stream quota recovery")
		}
	})
}
