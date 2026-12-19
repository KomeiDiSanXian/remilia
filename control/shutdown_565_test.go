package control

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/doctor"
)

func waitShutdownSignal(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s (deadlock guard)", what)
	}
}

// TestControlShutdownForceClosesActiveHandler565 回归 #565：Shutdown 宽限 ctx
// 过期/取消时必须强制关闭活动连接并取消 handler 请求上下文，而不是留下阻塞的
// admin handler 让后续 shutdown 阶段收到已过期 context。
func TestControlShutdownForceClosesActiveHandler565(t *testing.T) {
	started := make(chan struct{})
	handlerDone := make(chan struct{})
	reqCtx, cancelReq := context.WithCancel(context.Background())
	t.Cleanup(cancelReq)

	srv, err := New(Config{
		Node: "node-a",
		Addr: "127.0.0.1:0",
		Doctor: func(ctx context.Context) doctor.Report {
			close(started)
			<-ctx.Done()
			close(handlerDone)
			return doctor.Report{}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Stop(ctx)
	})

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://"+srv.Addr()+"/api/v1/doctor", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	clientDone := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		clientDone <- err
	}()
	waitShutdownSignal(t, "admin handler start", started)

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := srv.Stop(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stop with canceled ctx = %v, want context.Canceled", err)
	}
	waitShutdownSignal(t, "admin handler canceled by force close", handlerDone)
	select {
	case <-clientDone:
	case <-time.After(5 * time.Second):
		t.Fatal("admin client request did not finish after force close")
	}
}

// TestPProfShutdownForceClosesActiveProfileRequest565 回归 #565：独立 pprof
// server 的 30s profile 请求在 Stop ctx 到期/取消后必须被强制关闭并取消请求
// 上下文，Stop 本身有界返回。
func TestPProfShutdownForceClosesActiveProfileRequest565(t *testing.T) {
	srv, err := NewPProf(PProfConfig{Addr: "127.0.0.1:0"})
	if err != nil {
		t.Fatalf("NewPProf: %v", err)
	}
	orig := srv.http.Handler
	started := make(chan struct{})
	handlerDone := make(chan struct{})
	srv.http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		orig.ServeHTTP(w, r)
		close(handlerDone)
	})
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	reqCtx, cancelReq := context.WithCancel(context.Background())
	t.Cleanup(cancelReq)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Stop(ctx)
	})

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet,
		"http://"+srv.Addr()+"/debug/pprof/profile?seconds=30", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	clientDone := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		clientDone <- err
	}()
	waitShutdownSignal(t, "pprof profile start", started)

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := srv.Stop(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("pprof Stop with canceled ctx = %v, want context.Canceled", err)
	}
	waitShutdownSignal(t, "pprof profile canceled by force close", handlerDone)
	select {
	case <-clientDone:
	case <-time.After(5 * time.Second):
		t.Fatal("pprof client request did not finish after force close")
	}
}
