package qq

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func qqHTTPGet(t *testing.T, url string) (int, string) {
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

func startQQReadyControl(t *testing.T, rt *runtime.Runtime, account identity.AccountRef) string {
	t.Helper()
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
		t.Fatalf("control.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = admin.Stop(ctx)
	})
	return "http://" + admin.Addr()
}

func waitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// TestWSGatewayPostConnectFailure 覆盖 #267：READY 建立后的 socket 断开/
// gateway 500 必须暴露到 LastGatewayError/LastGatewayErrorAt 与
// GatewayHealthy=false，并让 runtime Ready()/Health() 与 /readyz 失败；
// 后台重连收到新的 RESUMED 后健康信号与 /readyz 必须恢复。
func TestWSGatewayPostConnectFailure(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"}
	gateway2 := make(chan struct{}, 1)
	gateway3 := make(chan struct{}, 1)
	release500Ch := make(chan struct{})
	allowRecoveryCh := make(chan struct{})
	resumeAuthCh := make(chan wsAuthFrame, 1)
	handledCh := make(chan event.Event, 1)
	dropFirst := make(chan struct{})
	var dropOnce, release500Once, allowRecoveryOnce sync.Once
	dropFirstConn := func() { dropOnce.Do(func() { close(dropFirst) }) }
	closeRelease500 := func() { release500Once.Do(func() { close(release500Ch) }) }
	closeAllowRecovery := func() { allowRecoveryOnce.Do(func() { close(allowRecoveryCh) }) }
	releaseGates := func() {
		dropFirstConn()
		closeRelease500()
		closeAllowRecovery()
	}

	var gatewayCalls atomic.Int32
	var connCalls atomic.Int32
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/app/getAppAccessToken", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"7200"}`))
	})
	mux.HandleFunc("/gateway", func(w http.ResponseWriter, _ *http.Request) {
		switch gatewayCalls.Add(1) {
		case 1:
			_, _ = w.Write([]byte(`{"url":"ws` + srv.URL[len("http"):] + `/ws"}`))
		case 2:
			gateway2 <- struct{}{}
			<-release500Ch
			http.Error(w, "gateway down", http.StatusInternalServerError)
		default:
			gateway3 <- struct{}{}
			<-allowRecoveryCh
			_, _ = w.Write([]byte(`{"url":"ws` + srv.URL[len("http"):] + `/ws"}`))
		}
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		write := func(v any) bool {
			raw, err := jsonx.Marshal(v)
			if err != nil {
				return false
			}
			return conn.WriteMessage(websocket.TextMessage, raw) == nil
		}
		if !write(map[string]any{"op": 10, "d": map[string]any{"heartbeat_interval": 60000}}) {
			return
		}
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var auth wsAuthFrame
		if err := jsonx.Unmarshal(raw, &auth); err != nil {
			return
		}
		switch connCalls.Add(1) {
		case 1:
			if !write(map[string]any{"op": 0, "s": 1, "t": "READY", "d": map[string]any{"session_id": "sess-1"}}) {
				return
			}
			<-dropFirst
			return
		default:
			select {
			case resumeAuthCh <- auth:
			default:
			}
			if !write(map[string]any{"op": 0, "s": 2, "t": "RESUMED", "d": map[string]any{}}) {
				return
			}
			if !write(map[string]any{"op": 0, "s": 3, "t": "GROUP_AT_MESSAGE_CREATE", "d": map[string]any{
				"id": "msg-recovered", "content": "after reconnect", "timestamp": "2023-11-15T06:13:20Z",
				"group_openid": "g1", "author": map[string]any{"member_openid": "u1"},
			}}) {
				return
			}
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(func() {
		releaseGates()
		srv.Close()
	})

	a, err := New(Config{
		Account:   account,
		AppID:     "app",
		AppSecret: "secret",
		Mode:      "ws",
		BaseURL:   srv.URL,
		TokenURL:  srv.URL + "/app/getAppAccessToken",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	rt, err := runtime.New(runtime.Config{
		Account: account,
		Sources: []transport.Source{a},
		Codec:   a,
		Spool:   spool.NewMemory(),
		Handler: runtime.HandlerFunc(func(_ context.Context, e event.Event) error {
			select {
			case handledCh <- e:
			default:
			}
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	startCtx, startCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer startCancel()
	if err := rt.Start(startCtx); err != nil {
		t.Fatalf("runtime.Start: %v", err)
	}
	// 运行期入口不由 Start 调用方 ctx 控制（#267）；取消后 gateway 仍须继续工作。
	startCancel()
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = rt.Stop(stopCtx)
	})
	if !rt.Ready() || !a.GatewayHealthy() || a.LastGatewayError() != nil {
		t.Fatalf("initial state: ready=%v gatewayHealthy=%v lastGatewayErr=%v", rt.Ready(), a.GatewayHealthy(), a.LastGatewayError())
	}
	base := startQQReadyControl(t, rt, account)
	if status, body := qqHTTPGet(t, base+"/readyz"); status != http.StatusOK {
		t.Fatalf("initial readyz = %d %s, want 200", status, body)
	}

	// 1) READY 后主动断开 socket：后台循环必须记录故障并使 readyz 失败。
	dropFirstConn()
	waitSignal(t, gateway2, "second gateway attempt after socket drop")
	if a.GatewayHealthy() {
		t.Fatal("GatewayHealthy = true after post-connect socket drop")
	}
	last := a.LastGatewayError()
	if last == nil {
		t.Fatal("LastGatewayError = nil after post-connect socket drop")
	}
	if lastAt := a.LastGatewayErrorAt(); lastAt.IsZero() {
		t.Fatal("LastGatewayErrorAt is zero after post-connect socket drop")
	}
	if rt.Ready() {
		t.Fatalf("runtime Ready = true after post-connect gateway failure: %+v", rt.Health())
	}
	health := rt.Health()
	if health.Ready || health.Reason == "" || health.LastError == "" || health.LastErrorAt.IsZero() {
		t.Fatalf("runtime health after post-connect failure = %+v, want unready with gateway error", health)
	}
	if status, body := qqHTTPGet(t, base+"/readyz"); status != http.StatusServiceUnavailable ||
		!strings.Contains(body, "not_ready") || !strings.Contains(body, "gateway") {
		t.Fatalf("readyz after post-connect failure = %d %s, want 503 with gateway detail", status, body)
	}
	if status, body := qqHTTPGet(t, base+"/healthz"); status != http.StatusOK {
		t.Fatalf("healthz after post-connect failure = %d %s, want 200 liveness", status, body)
	}

	// 2) 重连时 /gateway 返回 500：错误必须更新并可观察。
	closeRelease500()
	waitSignal(t, gateway3, "third gateway attempt after gateway 500")
	last = a.LastGatewayError()
	if last == nil || !strings.Contains(last.Error(), "500") {
		t.Fatalf("LastGatewayError = %v, want gateway status 500", last)
	}
	if a.GatewayHealthy() || rt.Ready() {
		t.Fatalf("still healthy after gateway 500: gateway=%v runtime=%v", a.GatewayHealthy(), rt.Ready())
	}

	// 3) 放行恢复连接：服务端返回 RESUMED 并投递一条事件证明握手已处理。
	closeAllowRecovery()
	select {
	case e := <-handledCh:
		if e.ID != "qq:msg-recovered" || e.Chat.ID != "g1" {
			t.Fatalf("handled event after RESUMED = %+v", e)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for event after RESUMED recovery")
	}
	select {
	case auth := <-resumeAuthCh:
		if auth.Op != 6 || auth.D.SessionID != "sess-1" || auth.D.Seq != 1 {
			t.Fatalf("resume auth = %+v, want op6 sess-1 seq 1", auth)
		}
	default:
		t.Fatal("server did not receive Resume auth frame")
	}
	if !a.GatewayHealthy() {
		t.Fatal("GatewayHealthy = false after RESUMED recovery")
	}
	if err := a.LastGatewayError(); err != nil {
		t.Fatalf("LastGatewayError after RESUMED recovery = %v, want nil", err)
	}
	if at := a.LastGatewayErrorAt(); !at.IsZero() {
		t.Fatalf("LastGatewayErrorAt after RESUMED recovery = %s, want zero", at)
	}
	if !rt.Ready() {
		t.Fatalf("runtime Ready = false after gateway recovery: %+v", rt.Health())
	}
	health = rt.Health()
	if !health.Ready || health.Reason != "" || health.LastError != "" {
		t.Fatalf("runtime health after gateway recovery = %+v, want ready", health)
	}
	if status, body := qqHTTPGet(t, base+"/readyz"); status != http.StatusOK {
		t.Fatalf("readyz after gateway recovery = %d %s, want 200", status, body)
	}
}
