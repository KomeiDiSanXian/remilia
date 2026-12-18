package runtime_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// healthSource 模拟暴露 LastError/LastErrorAt 的适配器（如 Telegram/QQ/WeChat）
// 以及尚未启用真实适配器的回归场景（#267）。
type healthSource struct {
	ref identity.AccountRef

	mu  sync.Mutex
	err error
	at  time.Time
}

func (s *healthSource) Identity() identity.AccountRef { return s.ref }
func (s *healthSource) Connect(context.Context) error { return nil }
func (s *healthSource) Ack(context.Context, transport.Receipt) error {
	return nil
}
func (s *healthSource) Nack(context.Context, transport.Receipt, error) error {
	return nil
}
func (s *healthSource) Shard() (int, int, bool)     { return 0, 1, false }
func (s *healthSource) Close(context.Context) error { return nil }

func (s *healthSource) Recv(ctx context.Context) ([]transport.Delivery, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (s *healthSource) setError(err error, at time.Time) {
	s.mu.Lock()
	s.err = err
	s.at = at
	s.mu.Unlock()
}

func (s *healthSource) LastError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (s *healthSource) LastErrorAt() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.at
}

type healthCodec struct{}

func (healthCodec) Decode(transport.Delivery) (event.Event, error) { return event.Event{}, nil }
func (healthCodec) Encode(effect.Effect) (transport.RawCommand, error) {
	return transport.RawCommand{}, nil
}

func httpGet(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", url, err)
	}
	return resp.StatusCode, string(body)
}

// TestRuntimeReflectsSourceLastError 覆盖 #267：source 通过
// LastError/LastErrorAt 暴露入口故障时，Runtime.Ready()/Health() 与
// /readyz 必须变为不可用并带原因/错误；成功拉取清空错误后恢复 Ready，
// /readyz 回到 200。断言可抓住“runtime 忽略适配器健康信号”或“恢复后
// 仍缓存旧错误”的错误实现。
func TestRuntimeReflectsSourceLastError(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "1"}
	src := &healthSource{ref: account}
	rt, err := runtime.New(runtime.Config{
		Account: account,
		Sources: []transport.Source{src},
		Codec:   healthCodec{},
		Spool:   spool.NewMemory(),
		Handler: runtime.HandlerFunc(func(context.Context, event.Event) error { return nil }),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt.Stop(ctx)
	})
	if !rt.Ready() {
		t.Fatalf("runtime not ready before source error: %+v", rt.Health())
	}

	admin, err := control.New(control.Config{
		Node: "node-a",
		Addr: "127.0.0.1:0",
		Ready: func(context.Context) error {
			if rt.Ready() {
				return nil
			}
			h := rt.Health()
			detail := strings.TrimSpace(h.Reason)
			if h.LastError != "" {
				if detail != "" {
					detail += ": "
				}
				detail += h.LastError
			}
			if detail == "" {
				detail = "runtime not ready"
			}
			return fmt.Errorf("account %s owned but not ready: %s", account.Key(), detail)
		},
	})
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	if err := admin.Start(); err != nil {
		t.Fatalf("admin.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = admin.Stop(ctx)
	})
	base := "http://" + admin.Addr()

	if status, body := httpGet(t, base+"/readyz"); status != http.StatusOK {
		t.Fatalf("readyz before source error = %d %s", status, body)
	}

	failure := errors.New("telegram: api error 401: Unauthorized")
	failedAt := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	src.setError(failure, failedAt)
	if rt.Ready() {
		t.Fatal("runtime Ready = true after source LastError")
	}
	health := rt.Health()
	if health.Ready || health.Reason == "" || !strings.Contains(health.LastError, "401") {
		t.Fatalf("health after source LastError = %+v, want unready with error", health)
	}
	if !health.LastErrorAt.Equal(failedAt) {
		t.Fatalf("health LastErrorAt = %s, want %s", health.LastErrorAt, failedAt)
	}
	status, body := httpGet(t, base+"/readyz")
	if status != http.StatusServiceUnavailable || !strings.Contains(body, "401") ||
		!strings.Contains(body, "not_ready") {
		t.Fatalf("readyz after source error = %d %s, want 503 with error detail", status, body)
	}
	if status, body := httpGet(t, base+"/healthz"); status != http.StatusOK {
		t.Fatalf("healthz after source error = %d %s, want 200 liveness", status, body)
	}

	// 模拟下一次 poll 成功：适配器清空 LastError/LastErrorAt，runtime 必须恢复。
	src.setError(nil, time.Time{})
	if !rt.Ready() {
		t.Fatalf("runtime Ready = false after source recovered: %+v", rt.Health())
	}
	health = rt.Health()
	if !health.Ready || health.Reason != "" || health.LastError != "" || !health.LastErrorAt.IsZero() {
		t.Fatalf("health after source recovery = %+v, want ready and cleared", health)
	}
	if status, body := httpGet(t, base+"/readyz"); status != http.StatusOK {
		t.Fatalf("readyz after source recovery = %d %s, want 200", status, body)
	}
}
