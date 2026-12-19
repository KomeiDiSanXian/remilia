package control

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/logbuf"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
)

type sseFrame struct {
	ID      string
	Event   string
	Data    string
	Comment string
}

func readSSEFrame(reader *bufio.Reader) (sseFrame, error) {
	var frame sseFrame
	var dataLines []string
	seen := false
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return frame, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if !seen {
				continue
			}
			frame.Data = strings.Join(dataLines, "\n")
			return frame, nil
		}
		seen = true
		if after, ok := strings.CutPrefix(line, ":"); ok {
			frame.Comment = strings.TrimSpace(after)
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		value = strings.TrimPrefix(value, " ")
		switch key {
		case "id":
			frame.ID = value
		case "event":
			frame.Event = value
		case "data":
			dataLines = append(dataLines, value)
		}
	}
}

func waitForCondition(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal(msg)
}

func sseTestConfig(logs *logbuf.Buffer) Config {
	cfg := Config{
		Node: "node-a", Addr: "127.0.0.1:0", Now: func() time.Time { return fixedReadNow },
		Tokens: []TokenRule{
			{Name: "viewer", Token: "viewer-sse-token", Role: RoleViewer},
			{Name: "operator", Token: "operator-sse-token", Role: RoleOperator},
			{Name: "owner", Token: "owner-sse-token", Role: RoleOwner},
		},
		Secrets:      []string{readTestSecret},
		Accounts:     func() []runtime.AccountStatus { return nil },
		Audit:        func(AuditEvent) {},
		SSEHeartbeat: time.Hour,
		Plugins: func(_ context.Context, account identity.AccountRef, _ PluginAction, name string) (PluginState, error) {
			if name == "fail" {
				return PluginState{}, NotFoundf("plugin failed with %s", readTestSecret)
			}
			if account.Key() != "t/p/a" {
				return PluginState{}, NotFoundf("account not running")
			}
			return PluginState{Name: name, Scope: "account", Enabled: true, Loaded: true}, nil
		},
	}
	if logs != nil {
		cfg.LogSource = logs
	}
	return cfg
}

func TestSSEBrokerBoundedBufferDropsWithoutBlocking(t *testing.T) {
	broker := newSSEBroker(1, 1)
	sub, err := broker.subscribe(map[string]bool{"control": true, "log": true})
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if _, err := broker.subscribe(map[string]bool{"control": true}); !errors.Is(err, errSSECapacity) {
		t.Fatalf("second subscribe err = %v, want capacity", err)
	}
	for range 5 {
		broker.publish("control", []byte(`{"n":1}`))
	}
	// 不读取 sub.ch；buffer=1，发布 5 条必须立即返回并丢弃 4 条。
	if got := len(sub.ch); got != 1 {
		t.Fatalf("buffered events = %d, want 1", got)
	}
	stats := broker.stats()
	if stats.Subscribers != 1 || stats.Published != 5 || stats.Dropped != 4 {
		t.Fatalf("broker stats = %+v", stats)
	}
	// 类型过滤：只订阅 control 时不接收 log 事件。
	broker.unsubscribe(sub.id)
	onlyControl, err := broker.subscribe(map[string]bool{"control": true})
	if err != nil {
		t.Fatalf("resubscribe: %v", err)
	}
	broker.publish("log", []byte(`{"line":"x"}`))
	broker.publish("control", []byte(`{"action":"x"}`))
	if got := len(onlyControl.ch); got != 1 {
		t.Fatalf("filtered events = %d, want 1", got)
	}
	ev := <-onlyControl.ch
	if ev.Type != "control" {
		t.Fatalf("event type = %q, want control", ev.Type)
	}
	broker.close()
	broker.publish("control", []byte(`{}`)) // 关闭后发布必须是安全空操作
}

func TestSSEStreamFramingRBACAndRedaction(t *testing.T) {
	logs := logbuf.New(100)
	if _, err := logs.Write([]byte("tail line with " + readTestSecret + "\n")); err != nil {
		t.Fatalf("write tail log: %v", err)
	}
	cfg := sseTestConfig(logs)
	srv, base := startServer(t, cfg)
	viewer := "viewer-sse-token"
	operator := "operator-sse-token"

	// RBAC/参数校验。
	if got := do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/events"}); got.Status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated SSE = %d", got.Status)
	}
	if got := do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/events", Token: "wrong"}); got.Status != http.StatusUnauthorized {
		t.Fatalf("unknown token SSE = %d", got.Status)
	}
	for _, path := range []string{
		"/api/v1/events?types=bad",
		"/api/v1/events?tail=101",
		"/api/v1/events?unknown=1",
	} {
		got := do(t, requestSpec{Method: http.MethodGet, URL: base + path, Token: viewer})
		if got.Status != http.StatusBadRequest {
			t.Fatalf("%s = %d, want 400: %s", path, got.Status, got.Body)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		base+"/api/v1/events?types=control,log&tail=1", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+viewer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("SSE connect: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("SSE status = %d %s", resp.StatusCode, raw)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("SSE content-type = %q", ct)
	}
	reader := bufio.NewReader(resp.Body)
	connected, err := readSSEFrame(reader)
	if err != nil || connected.Comment != "connected" {
		t.Fatalf("SSE connected frame = %+v err=%v", connected, err)
	}

	// tail=1 回放历史日志并脱敏。
	tail, err := readSSEFrame(reader)
	if err != nil {
		t.Fatalf("read tail frame: %v", err)
	}
	if tail.Event != "log" || tail.ID == "" {
		t.Fatalf("tail frame = %+v", tail)
	}
	if strings.Contains(tail.Data, readTestSecret) || !strings.Contains(tail.Data, "redacted") {
		t.Fatalf("tail log not redacted: %s", tail.Data)
	}
	var tailPayload struct {
		Line string `json:"line"`
	}
	if err := jsonx.Unmarshal([]byte(tail.Data), &tailPayload); err != nil || strings.Contains(tailPayload.Line, readTestSecret) {
		t.Fatalf("tail payload = %+v err=%v", tailPayload, err)
	}

	// 实时日志行流：写入包含秘密的日志，通过 SSE 读取并验证脱敏。
	if _, err := logs.Write([]byte("live line with " + readTestSecret + "\n")); err != nil {
		t.Fatalf("write live log: %v", err)
	}

	// 触发一次成功的控制写审计事件与一次带秘密错误信息的事件。
	reload := do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/plugins/ping/reload?account=t/p/a", Token: operator,
	})
	if reload.Status != http.StatusOK {
		t.Fatalf("plugin reload = %d %s", reload.Status, reload.Body)
	}
	failed := do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/plugins/fail/reload?account=t/p/a", Token: operator,
	})
	if failed.Status != http.StatusNotFound {
		t.Fatalf("plugin fail = %d %s", failed.Status, failed.Body)
	}

	var sawLog, sawControl, sawFailed bool
	for i := 0; i < 20 && (!sawLog || !sawControl || !sawFailed); i++ {
		frame, err := readSSEFrame(reader)
		if err != nil {
			t.Fatalf("read SSE frame: %v", err)
		}
		if frame.Comment != "" {
			continue
		}
		if frame.Event != "log" && frame.ID == "" {
			t.Fatalf("frame missing id: %+v", frame)
		}
		raw := frame.Data + frame.Comment
		for _, forbidden := range []string{readTestSecret, viewer, operator, "owner-sse-token"} {
			if strings.Contains(raw, forbidden) {
				t.Fatalf("SSE frame leaked %q: %+v", forbidden, frame)
			}
		}
		switch frame.Event {
		case "log":
			var payload struct {
				Line string `json:"line"`
			}
			if err := jsonx.Unmarshal([]byte(frame.Data), &payload); err != nil {
				t.Fatalf("decode log SSE: %v", err)
			}
			if strings.Contains(payload.Line, "live line") {
				sawLog = true
			}
		case "control":
			var event AuditEvent
			if err := jsonx.Unmarshal([]byte(frame.Data), &event); err != nil {
				t.Fatalf("decode control SSE: %v", err)
			}
			if event.Action == "plugin.reload" && event.Result == AuditResultSuccess && event.Actor == "operator" {
				sawControl = true
			}
			if event.Action == "plugin.reload" && event.Result == AuditResultFailure {
				if strings.Contains(event.Error, readTestSecret) {
					t.Fatalf("control event leaked secret: %+v", event)
				}
				sawFailed = true
			}
		}
	}
	if !sawLog || !sawControl || !sawFailed {
		t.Fatalf("SSE missing events: log=%t control=%t failed=%t", sawLog, sawControl, sawFailed)
	}
	cancel()
	_ = resp.Body.Close()
	waitForCondition(t, 5*time.Second, func() bool { return srv.events.subscriberCount() == 0 },
		"SSE subscriber not cleaned up after cancel")

	// RBAC 矩阵：operator/owner 同样可读（viewer 已在上方验证）。
	for _, token := range []string{operator, "owner-sse-token"} {
		roleCtx, roleCancel := context.WithTimeout(context.Background(), 5*time.Second)
		roleReq, err := http.NewRequestWithContext(roleCtx, http.MethodGet, base+"/api/v1/events?types=control", nil)
		if err != nil {
			roleCancel()
			t.Fatalf("NewRequest role SSE: %v", err)
		}
		roleReq.Header.Set("Authorization", "Bearer "+token)
		roleResp, err := http.DefaultClient.Do(roleReq)
		if err != nil {
			roleCancel()
			t.Fatalf("role SSE connect: %v", err)
		}
		if roleResp.StatusCode != http.StatusOK {
			raw, _ := io.ReadAll(roleResp.Body)
			_ = roleResp.Body.Close()
			roleCancel()
			t.Fatalf("role SSE status = %d %s", roleResp.StatusCode, raw)
		}
		frame, err := readSSEFrame(bufio.NewReader(roleResp.Body))
		if err != nil || frame.Comment != "connected" {
			_ = roleResp.Body.Close()
			roleCancel()
			t.Fatalf("role SSE connected = %+v err=%v", frame, err)
		}
		roleCancel()
		_ = roleResp.Body.Close()
		waitForCondition(t, 5*time.Second, func() bool { return srv.events.subscriberCount() == 0 },
			"role SSE subscriber not cleaned after cancel")
	}
}

func TestSSESubscriberBoundsBackpressureAndCleanup(t *testing.T) {
	cfg := sseTestConfig(nil)
	cfg.SSEMaxSubscribers = 1
	cfg.SSESubscriberBuffer = 1
	srv, base := startServer(t, cfg)
	viewer := "viewer-sse-token"

	ctx1, cancel1 := context.WithCancel(context.Background())
	req1, err := http.NewRequestWithContext(ctx1, http.MethodGet, base+"/api/v1/events?types=control", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req1.Header.Set("Authorization", "Bearer "+viewer)
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatalf("first SSE connect: %v", err)
	}
	reader1 := bufio.NewReader(resp1.Body)
	if frame, err := readSSEFrame(reader1); err != nil || frame.Comment != "connected" {
		t.Fatalf("first SSE connected = %+v err=%v", frame, err)
	}
	if got := srv.events.subscriberCount(); got != 1 {
		t.Fatalf("subscribers = %d, want 1", got)
	}

	// 第二个订阅者超过上限必须立即 503，不阻塞。
	second := do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/events", Token: viewer})
	if second.Status != http.StatusServiceUnavailable {
		t.Fatalf("second SSE = %d %s", second.Status, second.Body)
	}
	if code := decodeError(t, second.Body).Code; code != "subscriber_limit" {
		t.Fatalf("second SSE code = %q", code)
	}

	// 慢订阅者不读取时，发布者仍不能阻塞；超出缓冲的事件被丢弃并计数。
	for range 20 {
		raw, _ := jsonx.Marshal(AuditEvent{Action: "test", Result: AuditResultSuccess, At: fixedReadNow})
		srv.events.publish("control", raw)
	}
	stats := srv.events.stats()
	if stats.Subscribers != 1 || stats.Published < 20 {
		t.Fatalf("broker stats = %+v", stats)
	}

	// 客户端断开后订阅自动释放，容量恢复。
	cancel1()
	_ = resp1.Body.Close()
	waitForCondition(t, 5*time.Second, func() bool { return srv.events.subscriberCount() == 0 },
		"SSE subscriber not cleaned after client disconnect")

	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	req2, _ := http.NewRequestWithContext(ctx2, http.MethodGet, base+"/api/v1/events", nil)
	req2.Header.Set("Authorization", "Bearer "+viewer)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("SSE reconnect: %v", err)
	}
	defer resp2.Body.Close()
	reader2 := bufio.NewReader(resp2.Body)
	if frame, err := readSSEFrame(reader2); err != nil || frame.Comment != "connected" {
		t.Fatalf("reconnect connected = %+v err=%v", frame, err)
	}
	if got := srv.events.subscriberCount(); got != 1 {
		t.Fatalf("reconnect subscribers = %d, want 1", got)
	}
	cancel2()
	_ = resp2.Body.Close()
	waitForCondition(t, 5*time.Second, func() bool { return srv.events.subscriberCount() == 0 },
		"reconnect SSE subscriber not cleaned")
}

type noFlushWriter struct {
	header http.Header
	status int
	body   strings.Builder
}

func (w *noFlushWriter) Header() http.Header         { return w.header }
func (w *noFlushWriter) WriteHeader(status int)      { w.status = status }
func (w *noFlushWriter) Write(p []byte) (int, error) { return w.body.Write(p) }

func TestSSEUnsupportedFlushWriter(t *testing.T) {
	cfg := sseTestConfig(nil)
	srv, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	rec := &noFlushWriter{header: make(http.Header)}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
	req.Header.Set("Authorization", "Bearer viewer-sse-token")
	srv.http.Handler.ServeHTTP(rec, req)
	if rec.status != http.StatusInternalServerError {
		t.Fatalf("no-flush status = %d, want 500 body=%s", rec.status, rec.body.String())
	}
	if !strings.Contains(rec.body.String(), "sse_unsupported") {
		t.Fatalf("no-flush body = %s", rec.body.String())
	}
	if got := srv.events.subscriberCount(); got != 0 {
		t.Fatalf("no-flush leaked subscribers: %d", got)
	}
}

func TestSSEServerStopClosesActiveConnection(t *testing.T) {
	cfg := sseTestConfig(nil)
	srv, base := startServer(t, cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/events", nil)
	req.Header.Set("Authorization", "Bearer viewer-sse-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("SSE connect: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("SSE stop test status = %d body=%s", resp.StatusCode, raw)
	}
	reader := bufio.NewReader(resp.Body)
	if frame, err := readSSEFrame(reader); err != nil || frame.Comment != "connected" {
		t.Fatalf("connected frame = %+v err=%v", frame, err)
	}
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer stopCancel()
	if err := srv.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	readErrCh := make(chan error, 1)
	go func() {
		_, err := reader.ReadString('\n')
		readErrCh <- err
	}()
	select {
	case err := <-readErrCh:
		if err == nil {
			t.Fatal("expected SSE connection to close after server Stop")
		}
		if !errors.Is(err, io.EOF) && !strings.Contains(err.Error(), "closed") && !strings.Contains(err.Error(), "reset") {
			t.Fatalf("unexpected close error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("SSE connection did not close after server Stop")
	}
	if got := srv.events.subscriberCount(); got != 0 {
		t.Fatalf("subscribers after Stop = %d", got)
	}
}
