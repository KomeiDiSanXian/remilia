package satori

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newSatoriHistoryAdapter(t *testing.T, handler http.HandlerFunc) *Adapter {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	a, err := New(Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "satori", Account: "1"},
		ServerURL: srv.URL,
		Token:     "tok",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

// TestSatoriHistoryIDsAndTimestamps545 回归 #545：GetHistory 的历史事件必须
// 使用平台消息 ID 派生唯一稳定 ID、保留平台消息时间，且 DedupKey 稳定唯一。
func TestSatoriHistoryIDsAndTimestamps545(t *testing.T) {
	var calls int
	a := newSatoriHistoryAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch r.URL.Path {
		case "/v1/message.list":
			_, _ = w.Write([]byte(`{"data":[
				{"id":"m1","content":"first","created_at":1700000000,"channel":{"id":"c1","type":0,"name":"general"},"user":{"id":"u1","name":"alice"}},
				{"id":"m2","content":"second","created_at":1700000100,"updated_at":1700000200,"channel":{"id":"c1","type":0},"user":{"id":"u2","name":"bob"}}
			]}`))
		case "/v1/message.get":
			_, _ = w.Write([]byte(`{"id":"m1","content":"single","created_at":1700000000000,"channel":{"id":"c1","type":0},"user":{"id":"u1","name":"alice"}}`))
		default:
			http.NotFound(w, r)
		}
	})
	ctx := context.Background()

	history, err := a.GetHistory(ctx, "c1", "", 10)
	if err != nil {
		t.Fatalf("GetHistory: %v", err)
	}
	if len(history) != 2 {
		t.Fatalf("history len = %d, want 2", len(history))
	}
	if history[0].ID != "satori:history:m1" || history[1].ID != "satori:history:m2" {
		t.Fatalf("history IDs = %q, %q", history[0].ID, history[1].ID)
	}
	if history[0].DedupKey != "satori:history:m1" || history[1].DedupKey != "satori:history:m2" {
		t.Fatalf("history DedupKeys = %q, %q", history[0].DedupKey, history[1].DedupKey)
	}
	if !history[0].OccurredAt.Equal(time.Unix(1700000000, 0)) {
		t.Fatalf("history[0].OccurredAt = %v, want platform created_at", history[0].OccurredAt)
	}
	if !history[1].OccurredAt.Equal(time.Unix(1700000100, 0)) {
		t.Fatalf("history[1].OccurredAt = %v, want created_at not updated_at", history[1].OccurredAt)
	}
	if history[0].NativeID != "m1" || history[1].NativeID != "m2" {
		t.Fatalf("NativeIDs = %q, %q", history[0].NativeID, history[1].NativeID)
	}

	// 重复查询必须返回相同 ID/DedupKey/OccurredAt（幂等）。
	again, err := a.GetHistory(ctx, "c1", "", 10)
	if err != nil {
		t.Fatalf("GetHistory again: %v", err)
	}
	if len(again) != 2 || again[0].ID != history[0].ID || again[1].ID != history[1].ID ||
		again[0].DedupKey != history[0].DedupKey || again[1].DedupKey != history[1].DedupKey ||
		!again[0].OccurredAt.Equal(history[0].OccurredAt) || !again[1].OccurredAt.Equal(history[1].OccurredAt) {
		t.Fatalf("repeated history changed: %+v vs %+v", again, history)
	}

	single, err := a.GetMessage(ctx, "c1", "m1")
	if err != nil {
		t.Fatalf("GetMessage: %v", err)
	}
	if single.ID != "satori:history:m1" || single.DedupKey != history[0].DedupKey {
		t.Fatalf("GetMessage identity = %q/%q, want same as history", single.ID, single.DedupKey)
	}
	// created_at 兼容毫秒量级并保留毫秒精度。
	if want := time.UnixMilli(1700000000000); !single.OccurredAt.Equal(want) {
		t.Fatalf("GetMessage OccurredAt = %v, want %v", single.OccurredAt, want)
	}
	if calls < 3 {
		t.Fatalf("API calls = %d, want >= 3", calls)
	}
}

// TestSatoriHistoryMissingIDsMalformedTimestampsAndCancellation545 覆盖缺失
// 消息 ID/时间戳的回退、非法输入与取消，保证确定性且不生成 satori:0 碰撞。
func TestSatoriHistoryMissingIDsMalformedTimestampsAndCancellation545(t *testing.T) {
	var messageListCalls int
	a := newSatoriHistoryAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/message.list":
			messageListCalls++
			if messageListCalls <= 2 {
				_, _ = w.Write([]byte(`{"data":[
					{"content":"alpha","created_at":0,"updated_at":-5,"channel":{"id":"c1","type":0}},
					{"content":"beta","created_at":0,"updated_at":-5,"channel":{"id":"c1","type":0}}
				]}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":[]}`))
		case "/v1/message.get":
			_, _ = w.Write([]byte(`{"id":"m1","content":"only-updated","updated_at":1700000200,"channel":{"id":"c1","type":0}}`))
		default:
			http.NotFound(w, r)
		}
	})
	ctx := context.Background()

	history, err := a.GetHistory(ctx, "c1", "", 10)
	if err != nil {
		t.Fatalf("GetHistory: %v", err)
	}
	if len(history) != 2 {
		t.Fatalf("history len = %d, want 2", len(history))
	}
	if history[0].ID == "" || history[1].ID == "" || history[0].ID == "satori:0" || history[1].ID == "satori:0" ||
		history[0].ID == history[1].ID {
		t.Fatalf("fallback IDs collide or empty: %q / %q", history[0].ID, history[1].ID)
	}
	if history[0].DedupKey == "" || history[0].DedupKey == history[1].DedupKey {
		t.Fatalf("fallback DedupKeys = %q / %q", history[0].DedupKey, history[1].DedupKey)
	}
	if history[0].OccurredAt.IsZero() || history[1].OccurredAt.IsZero() {
		t.Fatalf("malformed/missing timestamps produced zero OccurredAt: %+v / %+v", history[0].OccurredAt, history[1].OccurredAt)
	}
	// 无消息 ID 的重复查询仍保持相同回退 ID（重复查询确定性）。
	repeat, err := a.GetHistory(ctx, "c1", "", 10)
	if err != nil {
		t.Fatalf("second GetHistory: %v", err)
	}
	if len(repeat) != len(history) || repeat[0].ID != history[0].ID || repeat[1].ID != history[1].ID ||
		repeat[0].DedupKey != history[0].DedupKey || repeat[1].DedupKey != history[1].DedupKey {
		t.Fatalf("fallback history not stable: %+v vs %+v", repeat, history)
	}
	empty, err := a.GetHistory(ctx, "c1", "", 10)
	if err != nil {
		t.Fatalf("empty GetHistory: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("empty history = %+v", empty)
	}
	single, err := a.GetMessage(ctx, "c1", "m1")
	if err != nil {
		t.Fatalf("GetMessage: %v", err)
	}
	if single.ID != "satori:history:m1" || !single.OccurredAt.Equal(time.Unix(1700000200, 0)) {
		t.Fatalf("updated_at fallback = %q %v", single.ID, single.OccurredAt)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := a.GetHistory(canceled, "c1", "", 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled GetHistory err = %v, want context.Canceled", err)
	}
	if _, err := a.GetMessage(canceled, "c1", "m1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled GetMessage err = %v, want context.Canceled", err)
	}
}

// TestSatoriLiveEventDecodeUnchanged545 锁定 live 事件 ID/时间语义不因
// 历史事件修复而改变。
func TestSatoriLiveEventDecodeUnchanged545(t *testing.T) {
	a := newSatoriHistoryAdapter(t, func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	payload := `{"sn":11,"type":"message-created","timestamp":1700000000,"message":{"id":"m1","content":"hi","channel":{"id":"c1","type":0}},"login":{"user":{"id":"bot"}}}`
	ev, err := a.Decode(transport.Delivery{Receipt: "satori:11", Raw: transport.RawEvent{Payload: []byte(payload)}})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if ev.ID != "satori:11" || !ev.OccurredAt.Equal(time.Unix(1700000000, 0)) ||
		ev.NativeID != "m1" || ev.Kind != event.KindGroupMessage {
		t.Fatalf("live event changed: %+v", ev)
	}
}

// TestSatoriHistoryConcurrentCalls545 验证共享适配器并发 GetHistory/GetMessage
// 在 -race 下安全且结果稳定。
func TestSatoriHistoryConcurrentCalls545(t *testing.T) {
	a := newSatoriHistoryAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/message.list":
			_, _ = w.Write([]byte(`{"data":[{"id":"m1","content":"hi","created_at":1700000000,"channel":{"id":"c1","type":0}}]}`))
		case "/v1/message.get":
			_, _ = w.Write([]byte(`{"id":"m1","content":"hi","created_at":1700000000,"channel":{"id":"c1","type":0}}`))
		default:
			http.NotFound(w, r)
		}
	})
	const workers = 10
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				history, err := a.GetHistory(context.Background(), "c1", "", 10)
				if err != nil {
					errs <- err
					return
				}
				if len(history) != 1 || history[0].ID != "satori:history:m1" ||
					!history[0].OccurredAt.Equal(time.Unix(1700000000, 0)) {
					errs <- errors.New("unstable satori history event")
				}
				return
			}
			single, err := a.GetMessage(context.Background(), "c1", "m1")
			if err != nil {
				errs <- err
				return
			}
			if single.ID != "satori:history:m1" || single.DedupKey != "satori:history:m1" {
				errs <- errors.New("unstable satori GetMessage event")
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Satori history error: %v", err)
		}
	}
}
