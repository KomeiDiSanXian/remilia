package satori

// 本文件是 #901 的确定性回归测试：
//   - Satori WS 的 lastSN 只能在连续已确认的 SN 前缀上推进；
//   - Nack 的 SN 不会被后续 Ack/CommitCursor 或 reconnect identify 跳过；
//   - Nack 触发 WS 重连并从最后连续已确认的 SN 重放；
//   - 覆盖乱序/非连续 SN、重复提交、并发 Ack/CommitCursor、no-SN hash 边界。

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func issue901SatoriPayload(sn int64) []byte {
	raw, err := jsonx.Marshal(map[string]any{
		"sn":        sn,
		"type":      "message-created",
		"timestamp": 1700000000,
		"message": map[string]any{
			"id":      fmt.Sprintf("m-%d", sn),
			"content": "hello",
			"channel": map[string]any{"id": "c1", "type": 0},
			"user":    map[string]any{"id": "u1", "name": "alice"},
		},
	})
	if err != nil {
		panic(err)
	}
	return raw
}

func issue901SatoriWriteEvent(conn *websocket.Conn, body []byte) bool {
	frame, err := jsonx.Marshal(map[string]any{"op": 0, "body": jsonx.RawMessage(body)})
	if err != nil {
		return false
	}
	return conn.WriteMessage(websocket.TextMessage, frame) == nil
}

func issue901SatoriRecv(t *testing.T, a *Adapter) transport.Delivery {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	items, err := a.Recv(ctx)
	if err != nil {
		t.Fatalf("Recv: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("Recv = %d deliveries, want 1", len(items))
	}
	return items[0]
}

func issue901SatoriLastSN(a *Adapter) int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lastSN
}

func issue901SatoriWaitIdentify(t *testing.T, ch <-chan map[string]any) map[string]any {
	t.Helper()
	select {
	case body := <-ch:
		return body
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for reconnect identify (deadlock guard)")
		return nil
	}
}

func issue901SatoriDrainLoop(conn *websocket.Conn) {
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
	}
}

// TestSatoriWSNackGapNotSkippedByAckOrReconnect901 复现原问题：sn=10 Nack、
// sn=11 Ack/CommitCursor 后 lastSN 不能变为 11；重连 identify 不能带 sn=11；
// 重放 sn=10 补齐前缀后，之前已确认的 sn=11 必须一起纳入连续前缀。
func TestSatoriWSNackGapNotSkippedByAckOrReconnect901(t *testing.T) {
	identifies := make(chan map[string]any, 4)
	srv := satoriWSServer(t, func(conn *websocket.Conn, n int32) {
		body := readIdentify(t, conn)
		identifies <- body
		if n == 1 || n == 2 {
			if !issue901SatoriWriteEvent(conn, issue901SatoriPayload(10)) ||
				!issue901SatoriWriteEvent(conn, issue901SatoriPayload(11)) {
				return
			}
		}
		issue901SatoriDrainLoop(conn)
	})
	a := newSatoriWSAdapter(t, srv.URL, nil)
	ctx := context.Background()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	firstIdentify := issue901SatoriWaitIdentify(t, identifies)
	if _, ok := firstIdentify["sn"]; ok {
		t.Fatalf("initial identify unexpectedly carried sn: %+v", firstIdentify)
	}

	d10 := issue901SatoriRecv(t, a)
	d11 := issue901SatoriRecv(t, a)
	if d10.Receipt != "satori:10" || d11.Receipt != "satori:11" {
		t.Fatalf("receipts = %q/%q, want satori:10/satori:11", d10.Receipt, d11.Receipt)
	}
	if d10.Cursor == nil || *d10.Cursor != "satori:10" || d11.Cursor == nil || *d11.Cursor != "satori:11" {
		t.Fatalf("cursors = %v/%v, want satori:10/satori:11", d10.Cursor, d11.Cursor)
	}

	if err := a.Nack(ctx, d10.Receipt, errors.New("spool append failed")); err != nil {
		t.Fatalf("Nack(10): %v", err)
	}
	if err := a.Ack(ctx, d11.Receipt); err != nil {
		t.Fatalf("Ack(11): %v", err)
	}
	if err := a.CommitCursor(ctx, *d11.Cursor); err != nil {
		t.Fatalf("CommitCursor(11): %v", err)
	}
	if got := issue901SatoriLastSN(a); got != 0 {
		t.Fatalf("lastSN after Nack(10)+Ack/CommitCursor(11) = %d, want 0 (stop before gap)", got)
	}

	// Nack 必须触发 WS 重连，并从最后连续已确认的 SN 重新开始（不能带 11）。
	reconnectIdentify := issue901SatoriWaitIdentify(t, identifies)
	if sn, ok := reconnectIdentify["sn"]; ok {
		t.Fatalf("reconnect identify carried sn=%v, want omitted (lower cursor than 11)", sn)
	}

	// 重连重放 10/11；补齐 10 后，此前已确认的 11 必须使前缀直接推进到 11。
	replay10 := issue901SatoriRecv(t, a)
	replay11 := issue901SatoriRecv(t, a)
	if replay10.Receipt != "satori:10" || replay11.Receipt != "satori:11" {
		t.Fatalf("replay receipts = %q/%q, want satori:10/satori:11", replay10.Receipt, replay11.Receipt)
	}
	if err := a.Ack(ctx, replay10.Receipt); err != nil {
		t.Fatalf("Ack(10 replay): %v", err)
	}
	if replay10.Cursor == nil {
		t.Fatal("replay satori:10 missing cursor")
	}
	if err := a.CommitCursor(ctx, *replay10.Cursor); err != nil {
		t.Fatalf("CommitCursor(10 replay): %v", err)
	}
	if got := issue901SatoriLastSN(a); got != 11 {
		t.Fatalf("lastSN after gap resolved = %d, want 11 (contiguous prefix includes prior acked 11)", got)
	}
	if err := a.Ack(ctx, replay11.Receipt); err != nil {
		t.Fatalf("duplicate Ack(11): %v", err)
	}
	if err := a.CommitCursor(ctx, *replay11.Cursor); err != nil {
		t.Fatalf("duplicate CommitCursor(11): %v", err)
	}
	if got := issue901SatoriLastSN(a); got != 11 {
		t.Fatalf("lastSN after duplicate ack = %d, want 11", got)
	}
}

// TestSatoriWSReconnectResumesLastCommittedPrefix901 覆盖已有已提交前缀（9）
// 时后续 Nack(10)+Ack(11) 不推进 lastSN；重连 identify 必须带 sn=9 而不是 11。
func TestSatoriWSReconnectResumesLastCommittedPrefix901(t *testing.T) {
	identifies := make(chan map[string]any, 4)
	srv := satoriWSServer(t, func(conn *websocket.Conn, n int32) {
		body := readIdentify(t, conn)
		identifies <- body
		switch n {
		case 1:
			if !issue901SatoriWriteEvent(conn, issue901SatoriPayload(9)) ||
				!issue901SatoriWriteEvent(conn, issue901SatoriPayload(10)) ||
				!issue901SatoriWriteEvent(conn, issue901SatoriPayload(11)) {
				return
			}
		case 2:
			if !issue901SatoriWriteEvent(conn, issue901SatoriPayload(10)) {
				return
			}
		}
		issue901SatoriDrainLoop(conn)
	})
	a := newSatoriWSAdapter(t, srv.URL, nil)
	ctx := context.Background()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	_ = issue901SatoriWaitIdentify(t, identifies)

	d9 := issue901SatoriRecv(t, a)
	d10 := issue901SatoriRecv(t, a)
	d11 := issue901SatoriRecv(t, a)
	if d9.Receipt != "satori:9" || d10.Receipt != "satori:10" || d11.Receipt != "satori:11" {
		t.Fatalf("receipts = %q/%q/%q, want satori:9/10/11", d9.Receipt, d10.Receipt, d11.Receipt)
	}
	if err := a.Ack(ctx, d9.Receipt); err != nil {
		t.Fatalf("Ack(9): %v", err)
	}
	if err := a.CommitCursor(ctx, *d9.Cursor); err != nil {
		t.Fatalf("CommitCursor(9): %v", err)
	}
	if got := issue901SatoriLastSN(a); got != 9 {
		t.Fatalf("lastSN after Ack(9) = %d, want 9", got)
	}

	if err := a.Nack(ctx, d10.Receipt, errors.New("spool append failed")); err != nil {
		t.Fatalf("Nack(10): %v", err)
	}
	if err := a.Ack(ctx, d11.Receipt); err != nil {
		t.Fatalf("Ack(11): %v", err)
	}
	if err := a.CommitCursor(ctx, *d11.Cursor); err != nil {
		t.Fatalf("CommitCursor(11): %v", err)
	}
	if got := issue901SatoriLastSN(a); got != 9 {
		t.Fatalf("lastSN after Nack(10)+Ack(11) = %d, want 9", got)
	}

	reconnectIdentify := issue901SatoriWaitIdentify(t, identifies)
	if sn, ok := reconnectIdentify["sn"]; !ok || sn != float64(9) {
		t.Fatalf("reconnect identify sn = %v (present=%v), want 9", sn, ok)
	}

	replay10 := issue901SatoriRecv(t, a)
	if replay10.Receipt != "satori:10" {
		t.Fatalf("replay receipt = %q, want satori:10", replay10.Receipt)
	}
	if err := a.Ack(ctx, replay10.Receipt); err != nil {
		t.Fatalf("Ack(10 replay): %v", err)
	}
	if got := issue901SatoriLastSN(a); got != 11 {
		t.Fatalf("lastSN after replaying gap 10 with 11 already acked = %d, want 11", got)
	}
}

// TestSatoriWSContiguousPrefixAndCommitCursor901 覆盖乱序 Ack/CommitCursor、
// 非连续 SN、重复提交与无效/哈希 receipt 边界。
func TestSatoriWSContiguousPrefixAndCommitCursor901(t *testing.T) {
	t.Run("out-of-order-and-non-contiguous", func(t *testing.T) {
		srv := satoriWSServer(t, func(conn *websocket.Conn, _ int32) {
			_ = readIdentify(t, conn)
			if !issue901SatoriWriteEvent(conn, issue901SatoriPayload(10)) ||
				!issue901SatoriWriteEvent(conn, issue901SatoriPayload(12)) {
				return
			}
			issue901SatoriDrainLoop(conn)
		})
		a := newSatoriWSAdapter(t, srv.URL, nil)
		ctx := context.Background()
		if err := a.Connect(ctx); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		d10 := issue901SatoriRecv(t, a)
		d12 := issue901SatoriRecv(t, a)

		if err := a.Ack(ctx, d12.Receipt); err != nil {
			t.Fatalf("Ack(12): %v", err)
		}
		if err := a.CommitCursor(ctx, *d12.Cursor); err != nil {
			t.Fatalf("CommitCursor(12): %v", err)
		}
		if got := issue901SatoriLastSN(a); got != 0 {
			t.Fatalf("lastSN with 10 unacked = %d, want 0", got)
		}
		if err := a.CommitCursor(ctx, "satori:20"); err != nil {
			t.Fatalf("CommitCursor(20 while gap 10): %v", err)
		}
		if got := issue901SatoriLastSN(a); got != 0 {
			t.Fatalf("lastSN after CommitCursor(20) with lower gap = %d, want 0", got)
		}
		if err := a.Ack(ctx, d10.Receipt); err != nil {
			t.Fatalf("Ack(10): %v", err)
		}
		if got := issue901SatoriLastSN(a); got != 12 {
			t.Fatalf("lastSN after resolving 10 with acked 12 = %d, want 12", got)
		}
		for _, receipt := range []transport.Receipt{"", "satori:0", "satori:-7", "satori:x", "satori:hash:deadbeef", "other:12"} {
			if err := a.Ack(ctx, receipt); err != nil {
				t.Fatalf("invalid Ack(%q): %v", receipt, err)
			}
			if err := a.Nack(ctx, receipt, errors.New("x")); err != nil {
				t.Fatalf("invalid Nack(%q): %v", receipt, err)
			}
			if err := a.CommitCursor(ctx, transport.Cursor(receipt)); err != nil {
				t.Fatalf("invalid CommitCursor(%q): %v", receipt, err)
			}
		}
		if got := issue901SatoriLastSN(a); got != 12 {
			t.Fatalf("lastSN after invalid receipts = %d, want 12", got)
		}
	})

	t.Run("out-of-order-contiguous-batch", func(t *testing.T) {
		srv := satoriWSServer(t, func(conn *websocket.Conn, _ int32) {
			_ = readIdentify(t, conn)
			for _, sn := range []int64{10, 11, 12} {
				if !issue901SatoriWriteEvent(conn, issue901SatoriPayload(sn)) {
					return
				}
			}
			issue901SatoriDrainLoop(conn)
		})
		a := newSatoriWSAdapter(t, srv.URL, nil)
		ctx := context.Background()
		if err := a.Connect(ctx); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		deliveries := make([]transport.Delivery, 3)
		for i := range deliveries {
			deliveries[i] = issue901SatoriRecv(t, a)
		}
		for _, i := range []int{2, 1} {
			if err := a.Ack(ctx, deliveries[i].Receipt); err != nil {
				t.Fatalf("Ack(%s): %v", deliveries[i].Receipt, err)
			}
			if err := a.CommitCursor(ctx, *deliveries[i].Cursor); err != nil {
				t.Fatalf("CommitCursor(%s): %v", deliveries[i].Receipt, err)
			}
			if got := issue901SatoriLastSN(a); got != 0 {
				t.Fatalf("lastSN after acking sn=%d before gap 10 = %d, want 0", 10+i, got)
			}
		}
		if err := a.Ack(ctx, deliveries[0].Receipt); err != nil {
			t.Fatalf("Ack(10): %v", err)
		}
		if got := issue901SatoriLastSN(a); got != 12 {
			t.Fatalf("lastSN after contiguous prefix resolved = %d, want 12", got)
		}
		for range 2 {
			if err := a.Ack(ctx, deliveries[0].Receipt); err != nil {
				t.Fatalf("duplicate Ack(10): %v", err)
			}
			if err := a.CommitCursor(ctx, *deliveries[2].Cursor); err != nil {
				t.Fatalf("duplicate CommitCursor(12): %v", err)
			}
		}
		if got := issue901SatoriLastSN(a); got != 12 {
			t.Fatalf("lastSN after duplicate commits = %d, want 12", got)
		}
	})
}

// TestSatoriWSNoSNHashReceiptNackIsNoop901 覆盖 no-SN hash receipt 边界：
// Nack hash receipt 不改变 lastSN、不触发重连，连接仍可接收后续 SN 事件。
func TestSatoriWSNoSNHashReceiptNackIsNoop901(t *testing.T) {
	sendNext := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(sendNext) }) }
	defer release()
	srv := satoriWSServer(t, func(conn *websocket.Conn, _ int32) {
		_ = readIdentify(t, conn)
		// 缺少 sn 的事件：receipt 为 SHA-256 hash，Cursor 为 nil（#899）。
		if !issue901SatoriWriteEvent(conn, []byte(`{"type":"message-created","timestamp":1700000000,"message":{"id":"m-hash","content":"x","channel":{"id":"c1","type":0},"user":{"id":"u1","name":"alice"}}}`)) {
			return
		}
		select {
		case <-sendNext:
		case <-time.After(5 * time.Second):
			t.Error("timed out waiting to send follow-up event (deadlock guard)")
			return
		}
		if !issue901SatoriWriteEvent(conn, issue901SatoriPayload(5)) {
			return
		}
		issue901SatoriDrainLoop(conn)
	})
	a := newSatoriWSAdapter(t, srv.URL, func(cfg *Config) {
		// 若 Nack(hash) 错误断开当前连接，重连不会在测试窗口内发生。
		cfg.ReconnectMin = time.Hour
		cfg.ReconnectMax = time.Hour
	})
	ctx := context.Background()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	hashDelivery := issue901SatoriRecv(t, a)
	if hashDelivery.Cursor != nil {
		t.Fatalf("no-SN cursor = %q, want nil", *hashDelivery.Cursor)
	}
	if err := a.Nack(ctx, hashDelivery.Receipt, errors.New("spool append failed")); err != nil {
		t.Fatalf("Nack(hash): %v", err)
	}
	if got := issue901SatoriLastSN(a); got != 0 {
		t.Fatalf("lastSN after Nack(hash) = %d, want 0", got)
	}
	release()
	d5 := issue901SatoriRecv(t, a)
	if d5.Receipt != "satori:5" || d5.Cursor == nil || *d5.Cursor != "satori:5" {
		t.Fatalf("follow-up delivery = %q cursor=%v, want satori:5", d5.Receipt, d5.Cursor)
	}
	if err := a.Ack(ctx, d5.Receipt); err != nil {
		t.Fatalf("Ack(5): %v", err)
	}
	if got := issue901SatoriLastSN(a); got != 5 {
		t.Fatalf("lastSN after Ack(5) = %d, want 5", got)
	}
}

// TestSatoriWSConcurrentAckCommitRaceFree901 覆盖并发 Ack/CommitCursor：
// gap 未补齐时并发提交后续 SN 不能推进 lastSN，补齐后连续前缀一次性推进。
func TestSatoriWSConcurrentAckCommitRaceFree901(t *testing.T) {
	srv := satoriWSServer(t, func(conn *websocket.Conn, _ int32) {
		_ = readIdentify(t, conn)
		for sn := int64(10); sn <= 17; sn++ {
			if !issue901SatoriWriteEvent(conn, issue901SatoriPayload(sn)) {
				return
			}
		}
		issue901SatoriDrainLoop(conn)
	})
	a := newSatoriWSAdapter(t, srv.URL, nil)
	ctx := context.Background()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	deliveries := make([]transport.Delivery, 8)
	for i := range deliveries {
		deliveries[i] = issue901SatoriRecv(t, a)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, d := range deliveries[1:] {
		wg.Go(func() {
			<-start
			if err := a.Ack(ctx, d.Receipt); err != nil {
				t.Errorf("Ack(%s): %v", d.Receipt, err)
			}
			if err := a.CommitCursor(ctx, *d.Cursor); err != nil {
				t.Errorf("CommitCursor(%s): %v", *d.Cursor, err)
			}
		})
	}
	close(start)
	wg.Wait()
	if got := issue901SatoriLastSN(a); got != 0 {
		t.Fatalf("lastSN with sn=10 unacked = %d, want 0", got)
	}

	start = make(chan struct{})
	for range 4 {
		wg.Go(func() {
			<-start
			if err := a.Ack(ctx, deliveries[0].Receipt); err != nil {
				t.Errorf("Ack(10): %v", err)
			}
			if err := a.CommitCursor(ctx, *deliveries[0].Cursor); err != nil {
				t.Errorf("CommitCursor(10): %v", err)
			}
		})
	}
	close(start)
	wg.Wait()
	if got := issue901SatoriLastSN(a); got != 17 {
		t.Fatalf("lastSN after concurrent gap resolution = %d, want 17", got)
	}
}
