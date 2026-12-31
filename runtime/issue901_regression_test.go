package runtime

// 本文件是 #901 的 runtime source loop 集成回归测试：
//   - Telegram 批次中首个 update spool append 失败、后续 update 成功时，
//     runtime Nack-and-continue 后下一轮 getUpdates 必须从 gap 重新拉取并最终处理；
//   - Satori WS 首个事件 append 失败时 Nack 触发重连并从已提交前缀重放，
//     最终两个事件都进入 handler 且游标不回退/不跳过；
//   - 使用真实适配器与可控 webhook/WS 服务器，不依赖 time.Sleep 或耗时断言。

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/satori"
	"github.com/KomeiDiSanXian/remilia/v2/transport/telegram"
)

type issue901FlakySpool struct {
	*spool.Memory
	mu          sync.Mutex
	failReceipt transport.Receipt
	failOnce    bool
	attempts    map[transport.Receipt]int
}

func newIssue901FlakySpool(failReceipt transport.Receipt) *issue901FlakySpool {
	return &issue901FlakySpool{
		Memory:      spool.NewMemory(),
		failReceipt: failReceipt,
		failOnce:    true,
		attempts:    make(map[transport.Receipt]int),
	}
}

func (s *issue901FlakySpool) Append(ctx context.Context, d transport.Delivery) (spool.Stored, error) {
	s.mu.Lock()
	s.attempts[d.Receipt]++
	shouldFail := s.failOnce && d.Receipt == s.failReceipt
	if shouldFail {
		s.failOnce = false
	}
	s.mu.Unlock()
	if shouldFail {
		return spool.Stored{}, errors.New("spool: transient append failure")
	}
	return s.Memory.Append(ctx, d)
}

func (s *issue901FlakySpool) attemptsFor(receipt transport.Receipt) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attempts[receipt]
}

func issue901RecvInt64(t *testing.T, ch <-chan int64) int64 {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for getUpdates offset (deadlock guard)")
		return 0
	}
}

func issue901RecvString(t *testing.T, ch <-chan string) string {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for handled event (deadlock guard)")
		return ""
	}
}

func issue901RecvIdentify(t *testing.T, ch <-chan map[string]any) map[string]any {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for WS identify (deadlock guard)")
		return nil
	}
}

func issue901TelegramPayload() []byte {
	raw, err := jsonx.Marshal([]map[string]any{
		{
			"update_id": 10,
			"message": map[string]any{
				"message_id": 10, "date": 1700000000,
				"chat": map[string]any{"id": 1, "type": "private"},
				"from": map[string]any{"id": 2, "first_name": "Alice"},
				"text": "first",
			},
		},
		{
			"update_id": 11,
			"message": map[string]any{
				"message_id": 11, "date": 1700000000,
				"chat": map[string]any{"id": 1, "type": "private"},
				"from": map[string]any{"id": 2, "first_name": "Alice"},
				"text": "second",
			},
		},
	})
	if err != nil {
		panic(err)
	}
	return raw
}

// TestRuntimeTelegramPollingFailedBatchUpdateReplayed901 验证 runtime 与
// Telegram 适配器的 source loop 集成：tg:10 append 失败 Nack、tg:11 成功 Ack，
// 下一轮 getUpdates offset 必须停在 10 并重投，最终两个事件都进入 handler。
func TestRuntimeTelegramPollingFailedBatchUpdateReplayed901(t *testing.T) {
	offsets := make(chan int64, 16)
	updatesJSON := issue901TelegramPayload()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = jsonx.Unmarshal(raw, &body)
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":1,"username":"bot"}}`))
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			offset := int64(0)
			if v, ok := body["offset"].(float64); ok {
				offset = int64(v)
			}
			offsets <- offset
			if offset >= 12 {
				// 模拟长轮询：等待 source context 取消，避免测试退出前空转。
				<-r.Context().Done()
				return
			}
			// 批次中包含 update 10 和 11；offset=10 时会重新返回未确认的 10。
			_, _ = w.Write([]byte(`{"ok":true,"result":` + string(updatesJSON) + `}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		}
	}))
	t.Cleanup(srv.Close)

	account := identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "901"}
	a, err := telegram.New(telegram.Config{
		Account:     account,
		Token:       "TOKEN",
		BaseURL:     srv.URL,
		PollTimeout: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("telegram.New: %v", err)
	}
	sp := newIssue901FlakySpool("tg:10")
	handled := make(chan string, 16)
	rt, err := New(Config{
		Account: account,
		Sources: []transport.Source{a},
		Codec:   a,
		Spool:   sp,
		Handler: HandlerFunc(func(_ context.Context, ev event.Event) error {
			handled <- ev.DedupKey
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	ctx := t.Context()
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("runtime.Start: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = rt.Stop(stopCtx)
	})

	if got := issue901RecvInt64(t, offsets); got != 1 {
		t.Fatalf("initial getUpdates offset = %d, want 1", got)
	}
	if got := issue901RecvInt64(t, offsets); got != 10 {
		t.Fatalf("getUpdates offset after Nack(10) = %d, want 10 (must re-fetch failed update)", got)
	}
	if got := issue901RecvInt64(t, offsets); got != 12 {
		t.Fatalf("getUpdates offset after replay gap resolved = %d, want 12", got)
	}

	seen := make(map[string]int)
	for len(seen) < 2 {
		key := issue901RecvString(t, handled)
		seen[key]++
	}
	if seen["tg:10"] == 0 || seen["tg:11"] == 0 {
		t.Fatalf("handled receipts = %v, want tg:10 and tg:11", seen)
	}
	if got := sp.attemptsFor("tg:10"); got != 2 {
		t.Fatalf("tg:10 append attempts = %d, want 2 (failed + replayed success)", got)
	}
	if got := sp.Stats().Appended; got != 2 {
		t.Fatalf("spool appended = %d, want 2", got)
	}
}

func issue901SatoriEventJSON(sn int64) []byte {
	raw, err := jsonx.Marshal(map[string]any{
		"sn":        sn,
		"type":      "message-created",
		"timestamp": 1700000000,
		"message": map[string]any{
			"id":      "m-" + string(rune('0'+sn%10)),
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

// TestRuntimeSatoriWSFailedSNNackReconnectReplay901 验证 Satori WS 与 runtime
// source loop 集成：satori:10 append 失败 Nack 断开连接，11 成功 Ack 不能越过
// 10；重连 identify 不带 sn=11，平台重放 10/11 后两者都进入 handler。
func TestRuntimeSatoriWSFailedSNNackReconnectReplay901(t *testing.T) {
	identifies := make(chan map[string]any, 8)
	var conns atomic.Int32
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		n := conns.Add(1)
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var frame struct {
			Op   int            `json:"op"`
			Body map[string]any `json:"body"`
		}
		if err := jsonx.Unmarshal(data, &frame); err != nil || frame.Op != 3 {
			return
		}
		identifies <- frame.Body
		if n <= 2 {
			for _, sn := range []int64{10, 11} {
				body, _ := jsonx.Marshal(map[string]any{"op": 0, "body": jsonx.RawMessage(issue901SatoriEventJSON(sn))})
				if err := conn.WriteMessage(websocket.TextMessage, body); err != nil {
					return
				}
			}
		}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)

	account := identity.AccountRef{Tenant: "t", Platform: "satori", Account: "901"}
	a, err := satori.New(satori.Config{
		Account:      account,
		ServerURL:    srv.URL,
		Token:        "tok",
		ReconnectMin: 2 * time.Millisecond,
		ReconnectMax: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("satori.New: %v", err)
	}
	sp := newIssue901FlakySpool("satori:10")
	handled := make(chan string, 16)
	rt, err := New(Config{
		Account: account,
		Sources: []transport.Source{a},
		Codec:   a,
		Spool:   sp,
		Handler: HandlerFunc(func(_ context.Context, ev event.Event) error {
			handled <- ev.DedupKey
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	ctx := t.Context()
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("runtime.Start: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = rt.Stop(stopCtx)
	})

	initialIdentify := issue901RecvIdentify(t, identifies)
	if _, ok := initialIdentify["sn"]; ok {
		t.Fatalf("initial identify carried sn: %+v", initialIdentify)
	}
	reconnectIdentify := issue901RecvIdentify(t, identifies)
	if sn, ok := reconnectIdentify["sn"]; ok {
		t.Fatalf("reconnect identify carried sn=%v, want omitted instead of skipping failed sn=10", sn)
	}

	seen := make(map[string]int)
	for len(seen) < 2 {
		key := issue901RecvString(t, handled)
		seen[key]++
	}
	if seen["satori:10"] == 0 || seen["satori:11"] == 0 {
		t.Fatalf("handled receipts = %v, want satori:10 and satori:11", seen)
	}
	if got := sp.attemptsFor("satori:10"); got != 2 {
		t.Fatalf("satori:10 append attempts = %d, want 2 (failed + replayed success)", got)
	}
	if got := sp.Stats().Appended; got != 2 {
		t.Fatalf("spool appended = %d, want 2", got)
	}
}
