package qq

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// TestQQWSReidentifyDoesNotDedupNewEvents 回归 #370/#537：gateway 重新
// Identify 后序号从 1 重新开始。receipt 必须包含 session_id，否则两个会话里
// 相同序号的新消息会得到同一个 receipt，被 spool 去重当成重复投递静默吞掉；
// 同时 WS 序号必须等 durable append 后的 Ack/CommitCursor 才推进。
//
// 覆盖路径：READY 建立 sess-1 → dispatch s=2(msg-1) → op9 无效会话重置 →
// 重新 Identify 建立 sess-2 → dispatch s=2(msg-2) → op7 重连保留 sess-2 →
// 未提交前 Resume 只带 READY 基线 seq=1；durable append/CommitCursor 后
// 第三次连接发送 op6 Resume(sess-2, seq=2) → op9 失败 Resume 再次重置。
func TestQQWSReidentifyDoesNotDedupNewEvents(t *testing.T) {
	var srv *httptest.Server
	var dials atomic.Int32
	authCh := make(chan wsAuthFrame, 3)
	mux := http.NewServeMux()
	mux.HandleFunc("/app/getAppAccessToken", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"7200"}`))
	})
	mux.HandleFunc("/gateway", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"url":"ws` + srv.URL[len("http"):] + `/ws"}`))
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		write := func(v any) {
			raw, _ := jsonx.Marshal(v)
			_ = conn.WriteMessage(websocket.TextMessage, raw)
		}
		write(map[string]any{"op": 10, "d": map[string]any{"heartbeat_interval": 60000}})
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var auth wsAuthFrame
		if err := jsonx.Unmarshal(raw, &auth); err != nil {
			return
		}
		authCh <- auth
		switch dials.Add(1) {
		case 1:
			// 首次 Identify：READY sess-1，随后发 s=2 的新消息，再用 op9 使会话失效。
			write(map[string]any{"op": 0, "s": 1, "t": "READY", "d": map[string]any{"session_id": "sess-1"}})
			write(map[string]any{"op": 0, "s": 2, "t": "GROUP_AT_MESSAGE_CREATE", "d": map[string]any{
				"id": "msg-1", "content": "first", "timestamp": "2023-11-15T06:13:20Z", "group_openid": "g1",
			}})
			write(map[string]any{"op": 9})
		case 2:
			// op9 后回退 Identify：READY sess-2，序号同样从 2 开始发新消息，op7 要求重连。
			write(map[string]any{"op": 0, "s": 1, "t": "READY", "d": map[string]any{"session_id": "sess-2"}})
			write(map[string]any{"op": 0, "s": 2, "t": "GROUP_AT_MESSAGE_CREATE", "d": map[string]any{
				"id": "msg-2", "content": "second", "timestamp": "2023-11-15T06:13:20Z", "group_openid": "g1",
			}})
			write(map[string]any{"op": 7})
		case 3:
			// op7 重连保留会话：必须收到 op6 Resume(sess-2, seq=2)；
			// 服务端回 op9 模拟 Resume 失败，connectWS 清空会话结束。
			write(map[string]any{"op": 9})
		}
		// 保持连接直到客户端读完上述帧并主动关闭，避免服务端先关闭造成竞态。
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()

	a, err := New(Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:     "app",
		AppSecret: "secret",
		Mode:      "ws",
		BaseURL:   srv.URL,
		TokenURL:  srv.URL + "/app/getAppAccessToken",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	session := &wsSession{}
	if err := a.connectWS(ctx, session, nil); err == nil {
		t.Fatal("first connectWS should end with op9 invalid session")
	}
	firstAuth := <-authCh
	if firstAuth.Op != 2 {
		t.Fatalf("first auth op = %d, want Identify(2)", firstAuth.Op)
	}
	if session.id() != "" || session.lastSeq() != 0 {
		t.Fatalf("session after op9 = %q/%d, want empty/0", session.id(), session.lastSeq())
	}

	if err := a.connectWS(ctx, session, nil); err == nil {
		t.Fatal("second connectWS should end with op7 reconnect error")
	}
	secondAuth := <-authCh
	if secondAuth.Op != 2 {
		t.Fatalf("second auth op = %d, want Identify(2) after op9 reset", secondAuth.Op)
	}
	if session.id() != "sess-2" || session.lastSeq() != 1 {
		t.Fatalf("session after op7 before durable commit = %q/%d, want sess-2/1", session.id(), session.lastSeq())
	}

	deliveries := make([]transport.Delivery, 0, 2)
	for range 2 {
		items, err := a.Recv(ctx)
		if err != nil || len(items) != 1 {
			t.Fatalf("Recv = %d %v", len(items), err)
		}
		deliveries = append(deliveries, items[0])
	}
	if string(deliveries[0].Receipt) == string(deliveries[1].Receipt) {
		t.Fatalf("receipts collide across Identify sessions: %q", deliveries[0].Receipt)
	}
	wantReceipts := []string{
		"qq:ws:sess-1:2:GROUP_AT_MESSAGE_CREATE",
		"qq:ws:sess-2:2:GROUP_AT_MESSAGE_CREATE",
	}
	for i, want := range wantReceipts {
		if got := string(deliveries[i].Receipt); got != want {
			t.Fatalf("delivery[%d] receipt = %q, want %q", i, got, want)
		}
	}
	if deliveries[1].Cursor == nil {
		t.Fatal("sess-2 dispatch delivery missing cursor")
	}

	sp := spool.NewMemory()
	for _, d := range deliveries {
		if _, err := sp.Append(ctx, d); err != nil {
			t.Fatalf("Spool.Append(%s): %v", d.Receipt, err)
		}
	}
	stats := sp.Stats()
	if stats.Appended != 2 || stats.Deduped != 0 {
		t.Fatalf("spool stats = %+v, want appended=2 deduped=0", stats)
	}

	// 旧 sess-1 的迟到 Ack 不能污染 sess-2 的序号（#537）。
	if err := a.Ack(ctx, deliveries[0].Receipt); err != nil {
		t.Fatalf("stale Ack: %v", err)
	}
	if session.lastSeq() != 1 {
		t.Fatalf("stale sess-1 Ack advanced sess-2 seq to %d, want 1", session.lastSeq())
	}
	// runtime 在 spool durable append 之后调用 Ack 与 CommitCursor（#537）。
	if err := a.Ack(ctx, deliveries[1].Receipt); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	if err := a.CommitCursor(ctx, *deliveries[1].Cursor); err != nil {
		t.Fatalf("CommitCursor: %v", err)
	}
	if session.lastSeq() != 2 {
		t.Fatalf("session seq after durable commit = %d, want 2", session.lastSeq())
	}

	if err := a.connectWS(ctx, session, nil); err == nil {
		t.Fatal("third connectWS should end with op9 invalid session")
	}
	thirdAuth := <-authCh
	if thirdAuth.Op != 6 || thirdAuth.D.SessionID != "sess-2" || thirdAuth.D.Seq != 2 {
		t.Fatalf("third auth = %+v, want Resume sess-2/seq 2", thirdAuth)
	}

	wantIDs := []string{"msg-1", "msg-2"}
	for i, d := range deliveries {
		ev, err := a.Decode(d)
		if err != nil {
			t.Fatalf("Decode delivery[%d]: %v", i, err)
		}
		if ev.NativeID != wantIDs[i] || ev.Kind != event.KindGroupMessage || ev.Chat.ID != "g1" {
			t.Fatalf("decoded delivery[%d] = %+v, want id=%s group=g1", i, ev, wantIDs[i])
		}
		if ev.DedupKey != string(d.Receipt) {
			t.Fatalf("decoded dedup key = %q, want %q", ev.DedupKey, d.Receipt)
		}
	}
}
