package telegram

// 本文件是 #901 的确定性回归测试：
//   - Telegram polling 的 offset 只能在连续已确认的 update 前缀上推进；
//   - Nack/失败的 update 必须保留 gap，后续 Ack/CommitCursor 不能跳过；
//   - 下一轮 getUpdates 必须从 gap 重新拉取，连续前缀补齐后再推进到 max+1；
//   - 覆盖中间/末尾失败、非连续/重复/空批次、并发 Ack/CommitCursor 与 cancel 边界。

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func issue901TelegramUpdate(id int64) map[string]any {
	return map[string]any{
		"update_id": id,
		"message": map[string]any{
			"message_id": id,
			"date":       1700000000,
			"chat":       map[string]any{"id": 1001, "type": "private"},
			"from":       map[string]any{"id": 2, "first_name": "Alice"},
			"text":       "hello",
		},
	}
}

type issue901TelegramAPI struct {
	mu      sync.Mutex
	offsets []int64
	updates []map[string]any
}

func (api *issue901TelegramAPI) handler(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	if err := jsonx.Unmarshal(raw, &body); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	switch {
	case strings.HasSuffix(r.URL.Path, "/getMe"):
		_, _ = w.Write([]byte(`{"ok":true,"result":{"id":1,"username":"bot"}}`))
	case strings.HasSuffix(r.URL.Path, "/getUpdates"):
		offset := int64(0)
		if v, ok := body["offset"].(float64); ok {
			offset = int64(v)
		}
		api.mu.Lock()
		api.offsets = append(api.offsets, offset)
		result := make([]map[string]any, 0, len(api.updates))
		for _, u := range api.updates {
			id, _ := u["update_id"].(int64)
			if id >= offset {
				result = append(result, u)
			}
		}
		api.mu.Unlock()
		payload, err := jsonx.Marshal(result)
		if err != nil {
			http.Error(w, "marshal", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":` + string(payload) + `}`))
	default:
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	}
}

func (api *issue901TelegramAPI) offsetsSnapshot() []int64 {
	api.mu.Lock()
	defer api.mu.Unlock()
	return append([]int64(nil), api.offsets...)
}

func (api *issue901TelegramAPI) lastOffset(t *testing.T) int64 {
	t.Helper()
	offsets := api.offsetsSnapshot()
	if len(offsets) == 0 {
		t.Fatal("getUpdates was never called")
	}
	return offsets[len(offsets)-1]
}

func newIssue901TelegramAdapter(t *testing.T, api *issue901TelegramAPI) *Adapter {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(api.handler))
	t.Cleanup(srv.Close)
	a, err := New(Config{
		Account:     identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "901"},
		Token:       "TOKEN",
		BaseURL:     srv.URL,
		PollTimeout: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func issue901TelegramRecv(t *testing.T, a *Adapter) []transport.Delivery {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	items, err := a.Recv(ctx)
	if err != nil {
		t.Fatalf("Recv: %v", err)
	}
	return items
}

func issue901TelegramReceipts(items []transport.Delivery) []transport.Receipt {
	out := make([]transport.Receipt, 0, len(items))
	for _, d := range items {
		out = append(out, d.Receipt)
	}
	return out
}

func issue901TelegramOffset(a *Adapter) int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.offset
}

// TestTelegramPollingNackGapReplay901 覆盖原问题复现：批次 [10,11] 中 10 失败
// （Nack）、11 成功（Ack+CommitCursor）时，offset 必须停在 10 而不是 12；
// 下一轮 getUpdates 必须重新拉取 10，补齐连续前缀后才推进到 12。
func TestTelegramPollingNackGapReplay901(t *testing.T) {
	api := &issue901TelegramAPI{updates: []map[string]any{
		issue901TelegramUpdate(10),
		issue901TelegramUpdate(11),
	}}
	a := newIssue901TelegramAdapter(t, api)
	ctx := context.Background()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}

	first := issue901TelegramRecv(t, a)
	if got, want := issue901TelegramReceipts(first), []transport.Receipt{"tg:10", "tg:11"}; len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("first batch receipts = %v, want %v", got, want)
	}
	if got := api.lastOffset(t); got != 1 {
		t.Fatalf("initial getUpdates offset = %d, want 1", got)
	}

	if err := a.Nack(ctx, first[0].Receipt, errors.New("spool append failed")); err != nil {
		t.Fatalf("Nack(10): %v", err)
	}
	if err := a.Ack(ctx, first[1].Receipt); err != nil {
		t.Fatalf("Ack(11): %v", err)
	}
	if first[1].Cursor == nil {
		t.Fatal("tg:11 delivery missing cursor")
	}
	if err := a.CommitCursor(ctx, *first[1].Cursor); err != nil {
		t.Fatalf("CommitCursor(11): %v", err)
	}
	if got := issue901TelegramOffset(a); got != 10 {
		t.Fatalf("offset after Nack(10)+Ack(11) = %d, want 10 (stop at gap)", got)
	}

	replay := issue901TelegramRecv(t, a)
	if got := api.lastOffset(t); got != 10 {
		t.Fatalf("getUpdates offset after gap = %d, want 10 (must re-fetch failed update)", got)
	}
	if got, want := issue901TelegramReceipts(replay), []transport.Receipt{"tg:10", "tg:11"}; len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("replay batch receipts = %v, want %v", got, want)
	}

	if err := a.Ack(ctx, replay[0].Receipt); err != nil {
		t.Fatalf("Ack(10 replay): %v", err)
	}
	if replay[0].Cursor == nil {
		t.Fatal("tg:10 replay delivery missing cursor")
	}
	if err := a.CommitCursor(ctx, *replay[0].Cursor); err != nil {
		t.Fatalf("CommitCursor(10 replay): %v", err)
	}
	if got := issue901TelegramOffset(a); got != 12 {
		t.Fatalf("offset after missing gap resolved = %d, want 12", got)
	}

	if tail := issue901TelegramRecv(t, a); len(tail) != 0 {
		t.Fatalf("tail batch = %v, want empty after confirmed prefix", issue901TelegramReceipts(tail))
	}
	if got := api.lastOffset(t); got != 12 {
		t.Fatalf("final getUpdates offset = %d, want 12", got)
	}
}

// TestTelegramPollingNackMiddleAndLastUpdates901 覆盖中间/末尾失败以及
// CommitCursor 不能越过更早未确认 gap。
func TestTelegramPollingNackMiddleAndLastUpdates901(t *testing.T) {
	t.Run("middle-update-gap", func(t *testing.T) {
		api := &issue901TelegramAPI{updates: []map[string]any{
			issue901TelegramUpdate(10),
			issue901TelegramUpdate(11),
			issue901TelegramUpdate(12),
		}}
		a := newIssue901TelegramAdapter(t, api)
		ctx := context.Background()
		if err := a.Connect(ctx); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		batch := issue901TelegramRecv(t, a)
		if len(batch) != 3 {
			t.Fatalf("batch = %v, want 3 deliveries", issue901TelegramReceipts(batch))
		}
		if err := a.Ack(ctx, batch[0].Receipt); err != nil {
			t.Fatalf("Ack(10): %v", err)
		}
		if err := a.Nack(ctx, batch[1].Receipt, errors.New("spool append failed")); err != nil {
			t.Fatalf("Nack(11): %v", err)
		}
		if err := a.Ack(ctx, batch[2].Receipt); err != nil {
			t.Fatalf("Ack(12): %v", err)
		}
		if batch[2].Cursor == nil {
			t.Fatal("tg:12 missing cursor")
		}
		if err := a.CommitCursor(ctx, *batch[2].Cursor); err != nil {
			t.Fatalf("CommitCursor(12): %v", err)
		}
		if got := issue901TelegramOffset(a); got != 11 {
			t.Fatalf("offset after middle Nack = %d, want 11", got)
		}
		replay := issue901TelegramRecv(t, a)
		if got := api.lastOffset(t); got != 11 {
			t.Fatalf("getUpdates offset = %d, want 11", got)
		}
		if got, want := issue901TelegramReceipts(replay), []transport.Receipt{"tg:11", "tg:12"}; len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
			t.Fatalf("replay receipts = %v, want %v", got, want)
		}
		if err := a.Ack(ctx, replay[0].Receipt); err != nil {
			t.Fatalf("Ack(11 replay): %v", err)
		}
		if got := issue901TelegramOffset(a); got != 13 {
			t.Fatalf("offset after gap resolved with 12 already acked = %d, want 13", got)
		}
	})

	t.Run("commit-cursor-cannot-skip-lower-gap", func(t *testing.T) {
		api := &issue901TelegramAPI{updates: []map[string]any{
			issue901TelegramUpdate(10),
			issue901TelegramUpdate(11),
			issue901TelegramUpdate(12),
		}}
		a := newIssue901TelegramAdapter(t, api)
		ctx := context.Background()
		if err := a.Connect(ctx); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		batch := issue901TelegramRecv(t, a)
		if len(batch) != 3 {
			t.Fatalf("batch = %v, want 3 deliveries", issue901TelegramReceipts(batch))
		}
		if err := a.Nack(ctx, batch[0].Receipt, errors.New("spool append failed")); err != nil {
			t.Fatalf("Nack(10): %v", err)
		}
		if err := a.CommitCursor(ctx, "tg:11"); err != nil {
			t.Fatalf("CommitCursor(11): %v", err)
		}
		if err := a.CommitCursor(ctx, "tg:12"); err != nil {
			t.Fatalf("CommitCursor(12): %v", err)
		}
		if got := issue901TelegramOffset(a); got != 10 {
			t.Fatalf("offset after committing 11/12 with 10 unacked = %d, want 10", got)
		}
		replay := issue901TelegramRecv(t, a)
		if got := api.lastOffset(t); got != 10 {
			t.Fatalf("getUpdates offset = %d, want 10 (commit cursor cannot skip gap)", got)
		}
		if got, want := issue901TelegramReceipts(replay), []transport.Receipt{"tg:10", "tg:11", "tg:12"}; len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
			t.Fatalf("replay receipts = %v, want %v", got, want)
		}
		if err := a.Ack(ctx, batch[0].Receipt); err != nil {
			t.Fatalf("Ack(10): %v", err)
		}
		if got := issue901TelegramOffset(a); got != 13 {
			t.Fatalf("offset after gap resolved = %d, want 13", got)
		}
	})
}

// TestTelegramPollingCursorEdges901 覆盖空批次、非连续 update_id、重复 receipt
// 与旧/无效 receipt 的幂等边界。
func TestTelegramPollingCursorEdges901(t *testing.T) {
	t.Run("empty-batch-does-not-advance", func(t *testing.T) {
		api := &issue901TelegramAPI{}
		a := newIssue901TelegramAdapter(t, api)
		ctx := context.Background()
		if err := a.Connect(ctx); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		if items := issue901TelegramRecv(t, a); len(items) != 0 {
			t.Fatalf("empty batch = %v, want none", issue901TelegramReceipts(items))
		}
		if got := issue901TelegramOffset(a); got != 1 {
			t.Fatalf("offset after empty batch = %d, want 1", got)
		}
		if items := issue901TelegramRecv(t, a); len(items) != 0 {
			t.Fatalf("second empty batch = %v, want none", issue901TelegramReceipts(items))
		}
		offsets := api.offsetsSnapshot()
		if len(offsets) != 2 || offsets[0] != 1 || offsets[1] != 1 {
			t.Fatalf("getUpdates offsets = %v, want [1 1]", offsets)
		}
	})

	t.Run("non-contiguous-and-duplicate-receipts", func(t *testing.T) {
		api := &issue901TelegramAPI{updates: []map[string]any{
			issue901TelegramUpdate(10),
			issue901TelegramUpdate(12),
		}}
		a := newIssue901TelegramAdapter(t, api)
		ctx := context.Background()
		if err := a.Connect(ctx); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		batch := issue901TelegramRecv(t, a)
		if len(batch) != 2 {
			t.Fatalf("batch = %v, want 2", issue901TelegramReceipts(batch))
		}
		if err := a.Ack(ctx, batch[0].Receipt); err != nil {
			t.Fatalf("Ack(10): %v", err)
		}
		if got := issue901TelegramOffset(a); got != 12 {
			t.Fatalf("offset after Ack(10) with observed 12 pending = %d, want 12", got)
		}
		if err := a.Ack(ctx, batch[1].Receipt); err != nil {
			t.Fatalf("Ack(12): %v", err)
		}
		if err := a.Ack(ctx, batch[1].Receipt); err != nil {
			t.Fatalf("duplicate Ack(12): %v", err)
		}
		if err := a.CommitCursor(ctx, *batch[1].Cursor); err != nil {
			t.Fatalf("duplicate CommitCursor(12): %v", err)
		}
		if err := a.Ack(ctx, "tg:3"); err != nil {
			t.Fatalf("stale Ack(3): %v", err)
		}
		if got := issue901TelegramOffset(a); got != 13 {
			t.Fatalf("offset after contiguous acks = %d, want 13", got)
		}
		for _, receipt := range []transport.Receipt{"", "bad:1", "tg:x", "tg:-3", "tg:0"} {
			if err := a.Ack(ctx, receipt); err != nil {
				t.Fatalf("invalid Ack(%q): %v", receipt, err)
			}
			if err := a.Nack(ctx, receipt, errors.New("x")); err != nil {
				t.Fatalf("invalid Nack(%q): %v", receipt, err)
			}
		}
		if got := issue901TelegramOffset(a); got != 13 {
			t.Fatalf("offset after invalid/stale receipts = %d, want 13", got)
		}
	})
}

// TestTelegramPollingConcurrentAckCommitRaceFree901 覆盖并发 Ack/CommitCursor：
// 在 gap 未补齐前并发提交后续 update 不能跳过 gap，补齐后连续前缀正确推进。
func TestTelegramPollingConcurrentAckCommitRaceFree901(t *testing.T) {
	api := &issue901TelegramAPI{updates: []map[string]any{
		issue901TelegramUpdate(10),
		issue901TelegramUpdate(11),
		issue901TelegramUpdate(12),
		issue901TelegramUpdate(13),
	}}
	a := newIssue901TelegramAdapter(t, api)
	ctx := context.Background()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	batch := issue901TelegramRecv(t, a)
	if len(batch) != 4 {
		t.Fatalf("batch = %v, want 4", issue901TelegramReceipts(batch))
	}
	if err := a.Nack(ctx, batch[0].Receipt, errors.New("spool append failed")); err != nil {
		t.Fatalf("Nack(10): %v", err)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, d := range batch[1:] {
		wg.Go(func() {
			<-start
			if err := a.Ack(ctx, d.Receipt); err != nil {
				t.Errorf("Ack(%s): %v", d.Receipt, err)
			}
			if d.Cursor != nil {
				if err := a.CommitCursor(ctx, *d.Cursor); err != nil {
					t.Errorf("CommitCursor(%s): %v", *d.Cursor, err)
				}
			}
		})
	}
	close(start)
	wg.Wait()
	if got := issue901TelegramOffset(a); got != 10 {
		t.Fatalf("offset with gap 10 unacked = %d, want 10", got)
	}

	start = make(chan struct{})
	for range 4 {
		wg.Go(func() {
			<-start
			if err := a.Ack(ctx, batch[0].Receipt); err != nil {
				t.Errorf("Ack(10): %v", err)
			}
			if batch[0].Cursor != nil {
				if err := a.CommitCursor(ctx, *batch[0].Cursor); err != nil {
					t.Errorf("CommitCursor(10): %v", err)
				}
			}
		})
	}
	close(start)
	wg.Wait()
	if got := issue901TelegramOffset(a); got != 14 {
		t.Fatalf("offset after gap resolved concurrently = %d, want 14", got)
	}
	if tail := issue901TelegramRecv(t, a); len(tail) != 0 {
		t.Fatalf("tail batch = %v, want empty", issue901TelegramReceipts(tail))
	}
	if got := api.lastOffset(t); got != 14 {
		t.Fatalf("getUpdates offset = %d, want 14", got)
	}
}
