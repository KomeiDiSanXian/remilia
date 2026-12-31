package qq

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

type qqWS853Gateway struct {
	srv         *httptest.Server
	auths       chan wsAuthFrame
	conns       atomic.Int32
	gatewayHits atomic.Int32
	botHits     atomic.Int32
	botMissing  bool
	handler     func(conn *websocket.Conn, n int32) bool
}

func newQQWS853Gateway(t *testing.T, handler func(conn *websocket.Conn, n int32) bool) *qqWS853Gateway {
	t.Helper()
	g := &qqWS853Gateway{
		auths:   make(chan wsAuthFrame, 8),
		handler: handler,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/app/getAppAccessToken", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"tok-853","expires_in":"7200"}`))
	})
	mux.HandleFunc("/gateway", func(w http.ResponseWriter, _ *http.Request) {
		g.gatewayHits.Add(1)
		_, _ = w.Write([]byte(`{"url":"ws` + g.srv.URL[len("http"):] + `/ws"}`))
	})
	mux.HandleFunc("/gateway/bot", func(w http.ResponseWriter, _ *http.Request) {
		g.botHits.Add(1)
		if g.botMissing {
			_, _ = w.Write([]byte(`{"shards":4}`))
			return
		}
		_, _ = w.Write([]byte(`{"url":"ws` + g.srv.URL[len("http"):] + `/ws","shards":4,"session_start_limit":{"total":1000,"remaining":999,"reset_after":14400000,"max_concurrency":1}}`))
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if !writeWSFrame(conn, map[string]any{"op": 10, "d": map[string]any{"heartbeat_interval": 60000}}) {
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
		g.auths <- auth
		if g.handler != nil && !g.handler(conn, g.conns.Add(1)) {
			return
		}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	g.srv = httptest.NewServer(mux)
	t.Cleanup(g.srv.Close)
	return g
}

func newQQWS853Adapter(t *testing.T, srv *httptest.Server, configure func(*Config)) *Adapter {
	t.Helper()
	cfg := Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:     "app",
		AppSecret: "secret",
		Mode:      "ws",
		BaseURL:   srv.URL,
		TokenURL:  srv.URL + "/app/getAppAccessToken",
	}
	if configure != nil {
		configure(&cfg)
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	return a
}

// #853：分片配置校验、Identify/Resume 帧与 Shard()/Capabilities。
func TestQQShardConfig853(t *testing.T) {
	base := Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:      "app",
		AppSecret:  "secret",
		ListenAddr: "127.0.0.1:0",
	}
	// webhook 默认单分片。
	a, err := New(base)
	if err != nil {
		t.Fatalf("New webhook: %v", err)
	}
	if a.cfg.ShardCount != 1 || a.Capabilities().Shardable {
		t.Fatalf("webhook shard=%d shardable=%v", a.cfg.ShardCount, a.Capabilities().Shardable)
	}
	if id, total, ok := a.Shard(); id != 0 || total != 1 || ok {
		t.Fatalf("webhook Shard = %d/%d/%v", id, total, ok)
	}

	// 非法配置。
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{"negative-count", func() Config { c := base; c.ShardCount = -1; return c }()},
		{"negative-id", func() Config { c := base; c.ShardID = -1; c.ShardCount = 2; return c }()},
		{"id-equals-count", func() Config { c := base; c.ShardID = 2; c.ShardCount = 2; return c }()},
		{"webhook-sharded", func() Config { c := base; c.ShardID = 1; c.ShardCount = 2; return c }()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := New(tc.cfg); err == nil {
				t.Fatalf("config %s should fail", tc.name)
			}
		})
	}

	// ws 分片配置在连接前 Shard 仍返回 0/1/false，帧携带配置分片。
	wsBase := base
	wsBase.Mode = "ws"
	wsBase.ListenAddr = ""
	wsBase.ShardID = 2
	wsBase.ShardCount = 4
	ws, err := New(wsBase)
	if err != nil {
		t.Fatalf("New ws sharded: %v", err)
	}
	if !ws.Capabilities().Shardable {
		t.Fatal("ws adapter should declare Shardable")
	}
	if id, total, ok := ws.Shard(); id != 0 || total != 1 || ok {
		t.Fatalf("unconnected Shard = %d/%d/%v, want 0/1/false", id, total, ok)
	}
	frame := identifyFrameWithShard("tok", defaultIntents, 2, 4)
	if frame.Op != 2 || len(frame.D.Shard) != 2 || frame.D.Shard[0] != 2 || frame.D.Shard[1] != 4 {
		t.Fatalf("identify shard frame = %+v", frame.D.Shard)
	}
	if def := identifyFrame("tok", defaultIntents); len(def.D.Shard) != 2 || def.D.Shard[0] != 0 || def.D.Shard[1] != 1 {
		t.Fatalf("default identify shard = %v, want [0 1]", def.D.Shard)
	}
	session := &wsSession{}
	fresh := authFrameWithShard("tok", defaultIntents, session, 2, 4)
	if fresh.Op != 2 || fresh.D.Shard[0] != 2 || fresh.D.Shard[1] != 4 {
		t.Fatalf("fresh auth = %+v", fresh)
	}
	session.begin("sess-shard", 7)
	resume := authFrameWithShard("tok", defaultIntents, session, 2, 4)
	if resume.Op != 6 || resume.D.SessionID != "sess-shard" || resume.D.Seq != 7 ||
		resume.D.Shard != nil || resume.D.Intents != 0 {
		t.Fatalf("resume auth = %+v", resume)
	}
}

// #853：分片 ws 走 /gateway/bot 并发送配置 shard，READY 后 Shard() 报告分片。
func TestQQWSShardedConnect853(t *testing.T) {
	gateway := newQQWS853Gateway(t, func(conn *websocket.Conn, _ int32) bool {
		return writeWSFrame(conn, map[string]any{
			"op": 0, "s": 1, "t": "READY",
			"d": map[string]any{"session_id": "sess-sharded", "shard": []int{2, 4}},
		})
	})
	a := newQQWS853Adapter(t, gateway.srv, func(c *Config) {
		c.ShardID = 2
		c.ShardCount = 4
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect sharded: %v", err)
	}
	if gateway.botHits.Load() != 1 || gateway.gatewayHits.Load() != 0 {
		t.Fatalf("gateway hits = bot:%d regular:%d, want 1/0", gateway.botHits.Load(), gateway.gatewayHits.Load())
	}
	select {
	case auth := <-gateway.auths:
		if auth.Op != 2 || auth.D.Token != "QQBot tok-853" || len(auth.D.Shard) != 2 ||
			auth.D.Shard[0] != 2 || auth.D.Shard[1] != 4 {
			t.Fatalf("sharded auth = %+v", auth)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for sharded auth frame")
	}
	if id, total, ok := a.Shard(); id != 2 || total != 4 || !ok {
		t.Fatalf("Shard after READY = %d/%d/%v, want 2/4/true", id, total, ok)
	}
	if err := a.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// 非分片 ws 继续使用 /gateway，shard=[0,1]，Shard 仍为单分片。
	gateway2 := newQQWS853Gateway(t, func(conn *websocket.Conn, _ int32) bool {
		return writeWSFrame(conn, map[string]any{
			"op": 0, "s": 1, "t": "READY",
			"d": map[string]any{"session_id": "sess-single"},
		})
	})
	a2 := newQQWS853Adapter(t, gateway2.srv, nil)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	if err := a2.Connect(ctx2); err != nil {
		t.Fatalf("Connect single: %v", err)
	}
	if gateway2.gatewayHits.Load() != 1 || gateway2.botHits.Load() != 0 {
		t.Fatalf("single gateway hits = regular:%d bot:%d, want 1/0", gateway2.gatewayHits.Load(), gateway2.botHits.Load())
	}
	select {
	case auth := <-gateway2.auths:
		if auth.Op != 2 || len(auth.D.Shard) != 2 || auth.D.Shard[0] != 0 || auth.D.Shard[1] != 1 {
			t.Fatalf("single auth = %+v", auth)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for single auth frame")
	}
	if id, total, ok := a2.Shard(); id != 0 || total != 1 || ok {
		t.Fatalf("single Shard after READY = %d/%d/%v, want 0/1/false", id, total, ok)
	}

	// /gateway/bot 缺 url 明确报错。
	missing := newQQWS853Gateway(t, nil)
	missing.botMissing = true
	a3 := newQQWS853Adapter(t, missing.srv, func(c *Config) {
		c.ShardID = 0
		c.ShardCount = 2
	})
	if _, err := a3.gatewayURL(context.Background()); err == nil {
		t.Fatal("gateway/bot missing url should fail")
	}
}

func writeWSClose853(conn *websocket.Conn, code int) bool {
	_ = conn.WriteControl(
		websocket.CloseMessage,
		websocket.FormatCloseMessage(code, "test close"),
		time.Now().Add(time.Second),
	)
	return true
}

// #853：close code 分类与会话重置/保留，永久码停止重连。
func TestQQWSCloseCodeHandling853(t *testing.T) {
	cases := []struct {
		code       int
		keepResume bool
		fatal      bool
	}{
		{code: 4006},
		{code: 4007},
		{code: 4008, keepResume: true},
		{code: 4009, keepResume: true},
		{code: 4001, fatal: true},
		{code: 4014, fatal: true},
		{code: 4914, fatal: true},
		{code: 4915, fatal: true},
		{code: 4900},
		{code: 4913},
	}
	for _, tc := range cases {
		t.Run("close-"+strconv.Itoa(tc.code), func(t *testing.T) {
			gateway := newQQWS853Gateway(t, func(conn *websocket.Conn, _ int32) bool {
				return writeWSClose853(conn, tc.code)
			})
			a := newQQWS853Adapter(t, gateway.srv, nil)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			session := &wsSession{}
			session.begin("sess-cls", 9)
			err := a.connectWS(ctx, session, nil)
			if err == nil {
				t.Fatal("connectWS should return close error")
			}
			if code, ok := qqWSCloseCode(err); !ok || code != tc.code {
				t.Fatalf("close code = %d ok=%v err=%v, want %d", code, ok, err, tc.code)
			}
			if got := isQQWSFatal(err); got != tc.fatal {
				t.Fatalf("fatal = %v, want %v", got, tc.fatal)
			}
			if tc.keepResume {
				if session.id() != "sess-cls" || session.lastSeq() != 9 {
					t.Fatalf("session after %d = %q/%d, want retained sess-cls/9", tc.code, session.id(), session.lastSeq())
				}
			} else if session.id() != "" || session.lastSeq() != 0 {
				t.Fatalf("session after %d = %q/%d, want reset", tc.code, session.id(), session.lastSeq())
			}
		})
	}

	t.Run("RunWSStopsOnFatalClose", func(t *testing.T) {
		var attempts atomic.Int32
		gateway := newQQWS853Gateway(t, func(conn *websocket.Conn, _ int32) bool {
			attempts.Add(1)
			return writeWSClose853(conn, 4914)
		})
		a := newQQWS853Adapter(t, gateway.srv, nil)
		ctx := t.Context()
		done := make(chan struct{})
		ready := make(chan error, 1)
		go a.runWS(ctx, done, ready)
		select {
		case err := <-ready:
			if err == nil || !strings.Contains(err.Error(), "4914") {
				t.Fatalf("ready err = %v, want close 4914", err)
			}
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("runWS did not stop after fatal close code")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for fatal close error")
		}
		if attempts.Load() != 1 {
			t.Fatalf("fatal reconnect attempts = %d, want 1", attempts.Load())
		}
	})

	t.Run("ResumeRetryableHelpers", func(t *testing.T) {
		if !qqWSResumeRetryableClose(4008) || !qqWSResumeRetryableClose(4009) {
			t.Fatal("4008/4009 should allow resume")
		}
		for _, code := range []int{4006, 4007, 4001, 4014, 4900, 4914} {
			if qqWSResumeRetryableClose(code) {
				t.Fatalf("code %d should not allow resume", code)
			}
		}
		for _, code := range []int{4001, 4002, 4010, 4011, 4012, 4013, 4014, 4914, 4915} {
			if !isQQWSFatal(&qqWSCloseError{op: "read", code: code}) {
				t.Fatalf("code %d should be fatal", code)
			}
		}
		for _, code := range []int{4006, 4007, 4008, 4009, 4900, 4913} {
			if isQQWSFatal(&qqWSCloseError{op: "read", code: code}) {
				t.Fatalf("code %d should not be fatal", code)
			}
		}
	})
}

// #853：服务端 op1 心跳立即回发 op1，d 为当前最新 durable seq（无 seq 为 null）。
func TestQQWSServerHeartbeat853(t *testing.T) {
	t.Run("WithSeq", func(t *testing.T) {
		heartbeats := make(chan wsPayload, 1)
		gateway := newQQWS853Gateway(t, func(conn *websocket.Conn, _ int32) bool {
			if !writeWSFrame(conn, map[string]any{
				"op": 0, "s": 1, "t": "READY",
				"d": map[string]any{"session_id": "sess-hb"},
			}) {
				return false
			}
			if !writeWSFrame(conn, map[string]any{"op": 1}) {
				return false
			}
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return false
			}
			var frame wsPayload
			if jsonx.Unmarshal(raw, &frame) != nil {
				return false
			}
			heartbeats <- frame
			return true
		})
		a := newQQWS853Adapter(t, gateway.srv, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := a.Connect(ctx); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		select {
		case frame := <-heartbeats:
			if frame.Op != 1 || string(frame.D) != "1" {
				t.Fatalf("heartbeat response = op:%d d:%s, want op:1 d:1", frame.Op, frame.D)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for heartbeat response")
		}
		if err := a.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})

	t.Run("BeforeReadyNullSeq", func(t *testing.T) {
		heartbeats := make(chan wsPayload, 1)
		gateway := newQQWS853Gateway(t, func(conn *websocket.Conn, _ int32) bool {
			if !writeWSFrame(conn, map[string]any{"op": 1}) {
				return false
			}
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return false
			}
			var frame wsPayload
			if jsonx.Unmarshal(raw, &frame) != nil {
				return false
			}
			heartbeats <- frame
			if !writeWSFrame(conn, map[string]any{
				"op": 0, "s": 1, "t": "READY",
				"d": map[string]any{"session_id": "sess-hb2"},
			}) {
				return false
			}
			return writeWSFrame(conn, map[string]any{"op": 7})
		})
		a := newQQWS853Adapter(t, gateway.srv, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		session := &wsSession{}
		err := a.connectWS(ctx, session, nil)
		if err == nil {
			t.Fatal("connectWS should end with op7 error")
		}
		select {
		case frame := <-heartbeats:
			if frame.Op != 1 || strings.TrimSpace(string(frame.D)) != "null" {
				t.Fatalf("pre-ready heartbeat = op:%d d:%q, want op:1 d:null", frame.Op, frame.D)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for pre-ready heartbeat response")
		}
	})
}

// #853/#877：默认 intents 移除废弃位 1<<18/1<<19，默认包含 INTERACTION 1<<26；
// 显式配置保持不变（可用于缺少 INTERACTION 权限的账号去掉该位）。
func TestQQWSIntents853(t *testing.T) {
	if defaultIntents&(1<<18) != 0 || defaultIntents&(1<<19) != 0 {
		t.Fatalf("default intents still include removed bits: %#x", defaultIntents)
	}
	for _, bit := range []int{0, 1, 24, 25, 26, 30} {
		if defaultIntents&(1<<bit) == 0 {
			t.Fatalf("default intents missing bit %d: %#x", bit, defaultIntents)
		}
	}
	if defaultIntents&privilegedIntents != 0 {
		t.Fatalf("default intents include privileged bits: %#x", defaultIntents)
	}
	a, err := New(Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:     "app",
		AppSecret: "secret",
		Mode:      "ws",
		Intents:   1<<25 | 1<<26 | 1<<30,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := a.effectiveIntents(); got != 1<<25|1<<26|1<<30 {
		t.Fatalf("explicit intents = %#x", got)
	}
	// 非 CloseError 读错误不应被错误分类为 close/fatal。
	plain := errors.New("network reset")
	wrapped := wrapQQWSReadError("read", plain)
	if _, ok := qqWSCloseCode(wrapped); ok || isQQWSFatal(wrapped) {
		t.Fatalf("plain error classified as close: %v", wrapped)
	}
}
