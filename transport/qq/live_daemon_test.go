//go:build live

package qq

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const liveDaemonAddr = "127.0.0.1:17890"

type liveDaemon struct {
	a      *Adapter
	st     *liveState
	dir    string
	cancel context.CancelFunc

	mu     sync.Mutex
	server *http.Server
}

// TestLiveQQDaemon 启动真机 WS 监听与本地控制接口（仅 live build tag）。
//
// 它完成两件事：
//  1. 连接 QQ 官方 WS gateway，持久化解码后的入站事件与最新会话/消息状态；
//  2. 在 127.0.0.1:17890 提供控制接口，用同一适配器实例（保留 Decode 写入的
//     被动回复 ticket）执行出站/管理/媒体探针。
//
// 凭证来自 QQ_LIVE_APP_ID/QQ_LIVE_APP_SECRET 或 QQ_LIVE_CREDS_FILE（默认仓库根部
// test 文件）。日志和响应不会输出 AppSecret/access token。
func TestLiveQQDaemon(t *testing.T) {
	creds := liveLoadCreds(t)
	dir := liveLogDir(t)
	intents := liveIntents(t)
	mode := strings.ToLower(strings.TrimSpace(os.Getenv("QQ_LIVE_TRANSPORT")))
	if mode == "" {
		mode = "ws"
	}
	if mode != "ws" && mode != "webhook" {
		t.Fatalf("live: QQ_LIVE_TRANSPORT must be ws or webhook, got %q", mode)
	}
	a := liveNewAdapterForMode(t, creds, intents, mode)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	start := time.Now()
	if mode == "webhook" {
		if err := startLiveWebhookEndpoint(ctx, a, dir); err != nil {
			t.Fatalf("live: webhook listen failed: %v", err)
		}
	} else if err := a.Connect(ctx); err != nil {
		t.Fatalf("live: %s connect failed: %v", mode, err)
	}
	t.Logf("live: %s connected (connect took %s, intents=%d)", mode, time.Since(start).Round(time.Millisecond), intents)
	t.Logf("live: capabilities=%+v", a.Capabilities())

	st := newLiveState(dir)
	d := &liveDaemon{a: a, st: st, dir: dir, cancel: cancel}
	if err := d.serve(); err != nil {
		t.Fatalf("live: control server: %v", err)
	}
	defer d.stopServer()
	t.Logf("live: control server listening on http://%s", liveDaemonAddr)
	fmt.Printf("LIVE_READY http://%s\n", liveDaemonAddr)

	defer func() {
		_ = a.Close(context.Background())
		stop()
	}()

	for {
		ds, err := a.Recv(ctx)
		if err != nil {
			if ctx.Err() != nil {
				t.Logf("live: daemon stopping: %v", ctx.Err())
				return
			}
			t.Logf("live: Recv error: %v", err)
			st.mu.Lock()
			st.LastError = "recv: " + err.Error()
			st.persistLocked()
			st.mu.Unlock()
			continue
		}
		for _, delivery := range ds {
			d.handleDelivery(ctx, delivery)
		}
	}
}

func (d *liveDaemon) handleDelivery(ctx context.Context, delivery transport.Delivery) {
	now := time.Now().UTC()
	eventType := liveEnvelopeType(delivery.Raw.Payload)
	if eventType == "" {
		// webhook 路径的 Raw.Payload 是内层 d，事件类型由 parseDelivery 放在 Headers["t"]。
		eventType = delivery.Raw.Headers["t"]
	}
	rec := liveEventLog{
		Time:      now,
		Receipt:   string(delivery.Receipt),
		EventType: eventType,
		Raw:       jsonx.RawMessage(append([]byte(nil), delivery.Raw.Payload...)),
	}
	ev, err := d.a.Decode(delivery)
	if err != nil {
		rec.DecodeErr = err.Error()
		d.st.Record(rec)
		fmt.Printf("[event] type=%s decode_error=%v\n", eventType, err)
		return
	}
	rec.Event = &ev
	ackCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	rec.AckErr = liveErrorString(d.a.Ack(ackCtx, delivery.Receipt))
	cancel()
	if ev.Kind == event.KindInteraction {
		ackCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		rec.InteractionAckErr = liveErrorString(d.a.AckInteraction(ackCtx, ev))
		cancel()
	}
	d.st.Record(rec)
	fmt.Printf("[event] type=%s kind=%s chat=%s sender=%s native=%s segs=%s directed=%v mentions=%d interaction_ack=%q ack=%q\n",
		eventType, ev.Kind, ev.Chat.ID, ev.Sender.ID, ev.NativeID,
		liveSegmentSummary(ev.Segments), ev.Caps.DirectedAtBot, len(ev.Caps.Mentions),
		rec.InteractionAckErr, rec.AckErr)
}

func (d *liveDaemon) serve() error {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", d.handleHealth)
	mux.HandleFunc("/state", d.handleState)
	mux.HandleFunc("/shutdown", d.handleShutdown)
	mux.HandleFunc("/probe/outbound", d.handleOutboundProbe)
	mux.HandleFunc("/probe/management", d.handleManagementProbe)
	mux.HandleFunc("/probe/media", d.handleMediaProbe)
	mux.HandleFunc("/send", d.handleSend)
	ln, err := net.Listen("tcp", liveDaemonAddr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	d.mu.Lock()
	d.server = srv
	d.mu.Unlock()
	go func() { _ = srv.Serve(ln) }()
	return nil
}

func (d *liveDaemon) stopServer() {
	d.mu.Lock()
	srv := d.server
	d.mu.Unlock()
	if srv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}

func (d *liveDaemon) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeLiveJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"gateway_ok":   d.a.GatewayHealthy(),
		"last_error":   liveErrorString(d.a.LastError()),
		"event_count":  d.st.Snapshot().EventCount,
		"capabilities": d.a.Capabilities(),
		"time":         time.Now().UTC(),
	})
}

func (d *liveDaemon) handleState(w http.ResponseWriter, r *http.Request) {
	writeLiveJSON(w, http.StatusOK, d.st.Snapshot())
}

func (d *liveDaemon) handleShutdown(w http.ResponseWriter, r *http.Request) {
	writeLiveJSON(w, http.StatusOK, map[string]any{"ok": true})
	go func() {
		time.Sleep(100 * time.Millisecond)
		d.cancel()
	}()
}

func (d *liveDaemon) handleOutboundProbe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var opts liveOutboundOptions
	if err := decodeLiveBody(r, &opts); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	results := liveRunOutboundProbe(r.Context(), d.a, d.st, d.dir, opts)
	writeLiveJSON(w, http.StatusOK, map[string]any{"ok": true, "results": results})
}

func (d *liveDaemon) handleManagementProbe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var opts liveManagementOptions
	if err := decodeLiveBody(r, &opts); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	results := liveRunManagementProbe(r.Context(), d.a, d.st, d.dir, opts)
	writeLiveJSON(w, http.StatusOK, map[string]any{"ok": true, "results": results})
}

func (d *liveDaemon) handleMediaProbe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var opts liveMediaOptions
	if err := decodeLiveBody(r, &opts); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	results := liveRunMediaProbe(r.Context(), d.a, d.st, d.dir, opts)
	writeLiveJSON(w, http.StatusOK, map[string]any{"ok": true, "results": results})
}

func (d *liveDaemon) handleSend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var req liveSendRequest
	if err := decodeLiveBody(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	res := liveRunSendRequest(r.Context(), d.a, d.st, req)
	writeLiveJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res})
}

// startLiveWebhookEndpoint 在 webhook 模式启动带访问日志的 HTTP 端点（仍调用
// 适配器自身的 handleWebhook 完成验签、op=13 校验、op=12 ACK 与投递）。
// 访问日志写入日志目录的 http.log，便于排查平台是否请求以及返回状态。
func startLiveWebhookEndpoint(ctx context.Context, a *Adapter, dir string) error {
	ln, err := net.Listen("tcp", a.cfg.ListenAddr)
	if err != nil {
		return err
	}
	logPath := filepath.Join(dir, "http.log")
	var mu sync.Mutex
	logf := func(format string, args ...any) {
		line := fmt.Sprintf(format, args...)
		mu.Lock()
		defer mu.Unlock()
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err == nil {
			_, _ = fmt.Fprintln(f, line)
			_ = f.Close()
		}
		fmt.Println(line)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			sw := &liveStatusWriter{ResponseWriter: w, status: 200}
			a.handleWebhook(sw, r)
			logf("[http] %s %s from=%s status=%d sig=%v ts=%v bytes=%d dur=%s",
				r.Method, r.URL.RequestURI(), r.RemoteAddr, sw.status,
				r.Header.Get("X-Signature-Ed25519") != "",
				r.Header.Get("X-Signature-Timestamp") != "",
				r.ContentLength, time.Since(start).Round(time.Millisecond))
		}),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() { _ = srv.Serve(ln) }()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	return nil
}

type liveStatusWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (w *liveStatusWriter) WriteHeader(code int) {
	if !w.wrote {
		w.status = code
		w.wrote = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *liveStatusWriter) Write(p []byte) (int, error) {
	if !w.wrote {
		w.wrote = true
	}
	return w.ResponseWriter.Write(p)
}

func decodeLiveBody(r *http.Request, out any) error {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	if err := jsonx.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}

func writeLiveJSON(w http.ResponseWriter, status int, v any) {
	raw, err := jsonx.MarshalIndent(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

var _ = event.KindUnknown
