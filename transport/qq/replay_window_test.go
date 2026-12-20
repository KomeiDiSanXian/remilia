package qq

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
)

const qqFixedNow = int64(1700000000)

func newQQReplayAdapter(t *testing.T, sp spool.Spool, window time.Duration, now func() time.Time) *Adapter {
	t.Helper()
	if now == nil {
		now = func() time.Time { return time.Unix(qqFixedNow, 0) }
	}
	a, err := New(Config{
		Account:      identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:        "app",
		AppSecret:    "secret",
		Mode:         "webhook",
		ListenAddr:   "127.0.0.1:0",
		ReplayWindow: window,
		Now:          now,
		Spool:        sp,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func qqSignedRequestAt(body []byte, ts string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/qq/webhook", bytes.NewReader(body))
	if ts != "" {
		req.Header.Set(headerTimestamp, ts)
	}
	sig := ed25519.Sign(testKey("secret"), append([]byte(ts), body...))
	req.Header.Set(headerSignature, hex.EncodeToString(sig))
	return req
}

func qqDispatchBody(eventID, msgID string) []byte {
	return []byte(fmt.Sprintf(
		`{"op":0,"t":"GROUP_AT_MESSAGE_CREATE","id":%q,"d":{"id":%q,"content":"hi","timestamp":"2026-12-20T00:00:00Z","group_openid":"g1","author":{"member_openid":"u1"}}}`,
		eventID, msgID,
	))
}

// TestQQWebhookTimestampFreshness682 回归 #682：QQ webhook 必须拒绝缺失、畸形、
// 过旧或未来签名时间戳（含 dispatch/validation/heartbeat），且拒绝发生在解析、
// spool append 与入队之前；新鲜请求保持 op=12 ACK/append 语义。
func TestQQWebhookTimestampFreshness682(t *testing.T) {
	t.Run("FreshDispatchAcceptedAndSpooled", func(t *testing.T) {
		sp := spool.NewMemory()
		a := newQQReplayAdapter(t, sp, 0, nil)
		if a.cfg.ReplayWindow != 5*time.Minute {
			t.Fatalf("default ReplayWindow = %v, want 5m", a.cfg.ReplayWindow)
		}
		rec := httptest.NewRecorder()
		a.handleWebhook(rec, qqSignedRequestAt(qqDispatchBody("evt-fresh", "msg-fresh"), "1700000000"))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"op":12`) {
			t.Fatalf("fresh dispatch = %d %q, want 200 op=12", rec.Code, rec.Body.String())
		}
		if got := sp.Stats().Appended; got != 1 {
			t.Fatalf("spool appended = %d, want 1", got)
		}
		if got := len(a.events); got != 1 {
			t.Fatalf("enqueued events = %d, want 1", got)
		}
	})

	t.Run("FreshValidationAndHeartbeatAccepted", func(t *testing.T) {
		a := newQQReplayAdapter(t, spool.NewMemory(), 0, nil)
		validation := []byte(`{"op":13,"d":{"plain_token":"plain","event_ts":"1700000000"}}`)
		rec := httptest.NewRecorder()
		a.handleWebhook(rec, qqSignedRequestAt(validation, "1700000000"))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"plain_token":"plain"`) {
			t.Fatalf("fresh validation = %d %q, want 200 signed response", rec.Code, rec.Body.String())
		}
		heartbeat := []byte(`{"op":1,"s":7}`)
		rec = httptest.NewRecorder()
		a.handleWebhook(rec, qqSignedRequestAt(heartbeat, "1700000000"))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"op":11`) {
			t.Fatalf("fresh heartbeat = %d %q, want 200 op=11", rec.Code, rec.Body.String())
		}
	})

	t.Run("RejectionsBeforeParseAppendOrEnqueue", func(t *testing.T) {
		now := time.Unix(qqFixedNow, 0)
		window := 5 * time.Minute
		cases := []struct {
			name string
			ts   string
			body []byte
		}{
			{"old outside window", fmt.Sprintf("%d", now.Add(-window-time.Second).Unix()), qqDispatchBody("evt-old", "msg-old")},
			{"future outside window", fmt.Sprintf("%d", now.Add(window+time.Second).Unix()), qqDispatchBody("evt-future", "msg-future")},
			{"missing timestamp", "", qqDispatchBody("evt-missing", "msg-missing")},
			{"malformed text", "not-a-timestamp", qqDispatchBody("evt-bad", "msg-bad")},
			{"malformed sign", "+1700000000", qqDispatchBody("evt-sign", "msg-sign")},
			{"malformed space", " 1700000000", qqDispatchBody("evt-space", "msg-space")},
			{"overflow", "9223372036854775808", qqDispatchBody("evt-overflow", "msg-overflow")},
			{"zero", "0", qqDispatchBody("evt-zero", "msg-zero")},
			{"milliseconds future", "1700000000000", qqDispatchBody("evt-ms", "msg-ms")},
			{"stale validation callback", fmt.Sprintf("%d", now.Add(-window-time.Second).Unix()), []byte(`{"op":13,"d":{"plain_token":"plain","event_ts":"1700000000"}}`)},
			{"stale malformed JSON", fmt.Sprintf("%d", now.Add(-window-time.Second).Unix()), []byte("{")},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				sp := spool.NewMemory()
				a := newQQReplayAdapter(t, sp, 0, nil)
				rec := httptest.NewRecorder()
				a.handleWebhook(rec, qqSignedRequestAt(tc.body, tc.ts))
				if rec.Code != http.StatusUnauthorized {
					t.Fatalf("status = %d (%q), want 401", rec.Code, rec.Body.String())
				}
				if got := sp.Stats().Appended; got != 0 {
					t.Fatalf("spool appended = %d, want 0", got)
				}
				if got := len(a.events); got != 0 {
					t.Fatalf("enqueued events = %d, want 0", got)
				}
			})
		}
	})
}

// TestQQWebhookReplayWindowBoundariesAndClock682 验证边界（恰好在窗口内接受、超一秒
// 拒绝）、自定义窗口、负窗口拒绝、时钟前移后同一捕获请求永久拒绝且不重复处理。
func TestQQWebhookReplayWindowBoundariesAndClock682(t *testing.T) {
	now := time.Unix(qqFixedNow, 0)
	window := 5 * time.Minute

	for _, tc := range []struct {
		name     string
		offset   time.Duration
		expected int
	}{
		{"past exactly at limit", -window, http.StatusOK},
		{"future exactly at limit", window, http.StatusOK},
		{"past one second outside", -window - time.Second, http.StatusUnauthorized},
		{"future one second outside", window + time.Second, http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newQQReplayAdapter(t, spool.NewMemory(), 0, nil)
			rec := httptest.NewRecorder()
			a.handleWebhook(rec, qqSignedRequestAt(qqDispatchBody("evt-boundary", "msg-boundary"), fmt.Sprintf("%d", now.Add(tc.offset).Unix())))
			if rec.Code != tc.expected {
				t.Fatalf("status = %d (%q), want %d", rec.Code, rec.Body.String(), tc.expected)
			}
		})
	}

	t.Run("CustomReplayWindow", func(t *testing.T) {
		sp := spool.NewMemory()
		a := newQQReplayAdapter(t, sp, 30*time.Second, nil)
		rec := httptest.NewRecorder()
		a.handleWebhook(rec, qqSignedRequestAt(qqDispatchBody("evt-custom-old", "msg-custom-old"), fmt.Sprintf("%d", now.Add(-31*time.Second).Unix())))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("outside custom window status = %d, want 401", rec.Code)
		}
		rec = httptest.NewRecorder()
		a.handleWebhook(rec, qqSignedRequestAt(qqDispatchBody("evt-custom-edge", "msg-custom-edge"), fmt.Sprintf("%d", now.Add(-30*time.Second).Unix())))
		if rec.Code != http.StatusOK {
			t.Fatalf("at custom window limit status = %d, want 200", rec.Code)
		}
		if sp.Stats().Appended != 1 {
			t.Fatalf("spool appended = %d, want 1", sp.Stats().Appended)
		}
	})

	t.Run("NegativeReplayWindowRejected", func(t *testing.T) {
		if _, err := New(Config{
			Account:      identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
			AppID:        "app",
			AppSecret:    "secret",
			Mode:         "webhook",
			ListenAddr:   "127.0.0.1:0",
			ReplayWindow: -time.Second,
		}); err == nil {
			t.Fatal("negative ReplayWindow should be rejected")
		}
	})

	t.Run("ClockAdvanceRejectsCapturedReplayWithoutDuplicate", func(t *testing.T) {
		var clock atomic.Int64
		clock.Store(qqFixedNow)
		sp := spool.NewMemory()
		a := newQQReplayAdapter(t, sp, 0, func() time.Time { return time.Unix(clock.Load(), 0) })
		capturedBody := qqDispatchBody("evt-replay", "msg-replay")
		const capturedTS = "1700000000"
		first := httptest.NewRecorder()
		a.handleWebhook(first, qqSignedRequestAt(capturedBody, capturedTS))
		if first.Code != http.StatusOK {
			t.Fatalf("initial fresh request status = %d, want 200", first.Code)
		}
		if sp.Stats().Appended != 1 || len(a.events) != 1 {
			t.Fatalf("after fresh request appended=%d events=%d, want 1/1", sp.Stats().Appended, len(a.events))
		}
		clock.Store(qqFixedNow + int64(window/time.Second) + 1)
		replay := httptest.NewRecorder()
		a.handleWebhook(replay, qqSignedRequestAt(capturedBody, capturedTS))
		if replay.Code != http.StatusUnauthorized {
			t.Fatalf("stale replay status = %d, want 401", replay.Code)
		}
		if sp.Stats().Appended != 1 || len(a.events) != 1 {
			t.Fatalf("stale replay appended=%d events=%d, want 1/1", sp.Stats().Appended, len(a.events))
		}
		// 时钟继续前进后新时间戳请求仍可接受。
		clock.Store(qqFixedNow + int64(window/time.Second) + 10)
		fresh := httptest.NewRecorder()
		a.handleWebhook(fresh, qqSignedRequestAt(qqDispatchBody("evt-after", "msg-after"), fmt.Sprintf("%d", clock.Load())))
		if fresh.Code != http.StatusOK {
			t.Fatalf("fresh request after clock advance status = %d, want 200", fresh.Code)
		}
		if sp.Stats().Appended != 2 || len(a.events) != 2 {
			t.Fatalf("after recovered request appended=%d events=%d, want 2/2", sp.Stats().Appended, len(a.events))
		}
	})
}

// TestQQWebhookTimestampConcurrent682 验证并发新鲜/过期请求无数据竞争且只处理
// 新鲜请求。
func TestQQWebhookTimestampConcurrent682(t *testing.T) {
	sp := spool.NewMemory()
	a := newQQReplayAdapter(t, sp, 0, nil)
	const n = 16
	now := time.Unix(qqFixedNow, 0)
	oldTS := fmt.Sprintf("%d", now.Add(-5*time.Minute-time.Second).Unix())
	freshTS := fmt.Sprintf("%d", now.Unix())

	codes := make(chan int, n*2)
	var wg sync.WaitGroup
	for i := range n {
		body := qqDispatchBody(fmt.Sprintf("evt-concurrent-%d", i), fmt.Sprintf("msg-concurrent-%d", i))
		for _, stale := range []bool{false, true} {
			ts := freshTS
			if stale {
				ts = oldTS
			}
			req := qqSignedRequestAt(body, ts)
			wg.Go(func() {
				rec := httptest.NewRecorder()
				a.handleWebhook(rec, req)
				codes <- rec.Code
			})
		}
	}
	wg.Wait()
	close(codes)
	fresh, stale := 0, 0
	for code := range codes {
		switch code {
		case http.StatusOK:
			fresh++
		case http.StatusUnauthorized:
			stale++
		default:
			t.Fatalf("unexpected status %d", code)
		}
	}
	if fresh != n || stale != n {
		t.Fatalf("statuses fresh=%d stale=%d, want %d/%d", fresh, stale, n, n)
	}
	if got := sp.Stats().Appended; got != n {
		t.Fatalf("spool appended = %d, want %d", got, n)
	}
	if got := len(a.events); got != n {
		t.Fatalf("enqueued events = %d, want %d", got, n)
	}
}
