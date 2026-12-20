package wechat

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
)

const wechatFixedNow = int64(1700000000)

type wechatSignedPost struct {
	query url.Values
	body  []byte
}

func newWechatSignedPost(t *testing.T, crypt *wxCrypt, payload, ts string) wechatSignedPost {
	t.Helper()
	enc, err := crypt.Encrypt(payload)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	body, err := jsonx.Marshal(map[string]string{"encrypt": enc})
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	q := url.Values{}
	q.Set("msg_signature", crypt.Signature(ts, "nonce", enc))
	if ts != "" {
		q.Set("timestamp", ts)
	}
	q.Set("nonce", "nonce")
	return wechatSignedPost{query: q, body: body}
}

func (r wechatSignedPost) request() *http.Request {
	return httptest.NewRequest(http.MethodPost, "/wechat/webhook?"+r.query.Encode(), bytes.NewReader(r.body))
}

func wechatCallbackPayload(msgID string) string {
	return fmt.Sprintf(`{"msgid":%q,"create_time":1700000000,"chatid":"g1","chattype":"group","from":{"userid":"u1"},"msgtype":"text","text":{"content":"/ping"}}`, msgID)
}

func newWechatReplayAdapter(t *testing.T, sp spool.Spool, crypt *wxCrypt, aesKey string, window time.Duration, now func() time.Time) *Adapter {
	t.Helper()
	if now == nil {
		now = func() time.Time { return time.Unix(wechatFixedNow, 0) }
	}
	a, err := New(Config{
		Account:        identity.AccountRef{Tenant: "t", Platform: "wechat", Account: "1"},
		BotID:          "bot",
		Mode:           ModeWebhook,
		Token:          "token",
		EncodingAESKey: aesKey,
		ListenAddr:     "127.0.0.1:0",
		ReplayWindow:   window,
		Now:            now,
		Spool:          sp,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if a.crypt == nil {
		a.crypt = crypt
	}
	return a
}

// TestWeChatWebhookTimestampFreshness682 回归 #682：WeChat POST webhook 必须在解析、
// 解密、spool append 与入队前拒绝缺失、畸形、过旧或未来 query timestamp；GET URL
// 校验保持签名校验但不要求新鲜度（无持久化副作用，已文档化豁免）。
func TestWeChatWebhookTimestampFreshness682(t *testing.T) {
	crypt, aesKey := testCrypt(t)

	t.Run("FreshPostAcceptedAndSpooled", func(t *testing.T) {
		sp := spool.NewMemory()
		a := newWechatReplayAdapter(t, sp, crypt, aesKey, 0, nil)
		if a.cfg.ReplayWindow != 5*time.Minute {
			t.Fatalf("default ReplayWindow = %v, want 5m", a.cfg.ReplayWindow)
		}
		rec := httptest.NewRecorder()
		a.handleWebhook(rec, newWechatSignedPost(t, crypt, wechatCallbackPayload("m-fresh"), "1700000000").request())
		if rec.Code != http.StatusOK {
			t.Fatalf("fresh POST status = %d (%q), want 200", rec.Code, rec.Body.String())
		}
		if got := sp.Stats().Appended; got != 1 {
			t.Fatalf("spool appended = %d, want 1", got)
		}
		if got := len(a.events); got != 1 {
			t.Fatalf("enqueued events = %d, want 1", got)
		}
	})

	t.Run("GetURLVerifyStaleTimestampExempt", func(t *testing.T) {
		sp := spool.NewMemory()
		a := newWechatReplayAdapter(t, sp, crypt, aesKey, 0, nil)
		echo, err := crypt.Encrypt("hello")
		if err != nil {
			t.Fatalf("Encrypt: %v", err)
		}
		staleTS := "1600000000"
		q := url.Values{}
		q.Set("msg_signature", crypt.Signature(staleTS, "nonce", echo))
		q.Set("timestamp", staleTS)
		q.Set("nonce", "nonce")
		q.Set("echostr", echo)
		rec := httptest.NewRecorder()
		a.handleWebhook(rec, httptest.NewRequest(http.MethodGet, "/wechat/webhook?"+q.Encode(), nil))
		if rec.Code != http.StatusOK || rec.Body.String() != "hello" {
			t.Fatalf("stale GET verify = %d %q, want 200 hello", rec.Code, rec.Body.String())
		}
		if got := sp.Stats().Appended; got != 0 {
			t.Fatalf("GET verify appended spool entries = %d, want 0", got)
		}
		// 同一旧时间戳用于 POST 必须被新鲜度校验拒绝。
		rec = httptest.NewRecorder()
		a.handleWebhook(rec, newWechatSignedPost(t, crypt, wechatCallbackPayload("m-stale-get"), staleTS).request())
		if rec.Code != http.StatusForbidden {
			t.Fatalf("stale POST status = %d, want 403", rec.Code)
		}
		if got := sp.Stats().Appended; got != 0 {
			t.Fatalf("stale POST appended spool entries = %d, want 0", got)
		}
	})

	t.Run("RejectionsBeforeParseDecryptAppendOrEnqueue", func(t *testing.T) {
		now := time.Unix(wechatFixedNow, 0)
		window := 5 * time.Minute
		cases := []struct {
			name string
			ts   string
		}{
			{"old outside window", fmt.Sprintf("%d", now.Add(-window-time.Second).Unix())},
			{"future outside window", fmt.Sprintf("%d", now.Add(window+time.Second).Unix())},
			{"missing timestamp", ""},
			{"malformed text", "not-a-timestamp"},
			{"malformed sign", "+1700000000"},
			{"malformed space", " 1700000000"},
			{"overflow", "9223372036854775808"},
			{"zero", "0"},
			{"milliseconds future", "1700000000000"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				sp := spool.NewMemory()
				a := newWechatReplayAdapter(t, sp, crypt, aesKey, 0, nil)
				rec := httptest.NewRecorder()
				a.handleWebhook(rec, newWechatSignedPost(t, crypt, wechatCallbackPayload("m-reject"), tc.ts).request())
				if rec.Code != http.StatusForbidden {
					t.Fatalf("status = %d (%q), want 403", rec.Code, rec.Body.String())
				}
				if got := sp.Stats().Appended; got != 0 {
					t.Fatalf("spool appended = %d, want 0", got)
				}
				if got := len(a.events); got != 0 {
					t.Fatalf("enqueued events = %d, want 0", got)
				}
			})
		}

		t.Run("stale malformed body", func(t *testing.T) {
			sp := spool.NewMemory()
			a := newWechatReplayAdapter(t, sp, crypt, aesKey, 0, nil)
			stale := fmt.Sprintf("%d", now.Add(-window-time.Second).Unix())
			q := url.Values{"timestamp": {stale}, "msg_signature": {"bad"}, "nonce": {"nonce"}}
			rec := httptest.NewRecorder()
			a.handleWebhook(rec, httptest.NewRequest(http.MethodPost, "/wechat/webhook?"+q.Encode(), bytes.NewReader([]byte("{"))))
			if rec.Code != http.StatusForbidden {
				t.Fatalf("stale malformed body status = %d (%q), want 403 (freshness before parse)", rec.Code, rec.Body.String())
			}
		})
	})

	t.Run("FreshMalformedBodyStillBadRequest", func(t *testing.T) {
		sp := spool.NewMemory()
		a := newWechatReplayAdapter(t, sp, crypt, aesKey, 0, nil)
		q := url.Values{"timestamp": {"1700000000"}, "msg_signature": {"bad"}, "nonce": {"nonce"}}
		rec := httptest.NewRecorder()
		a.handleWebhook(rec, httptest.NewRequest(http.MethodPost, "/wechat/webhook?"+q.Encode(), bytes.NewReader([]byte("{"))))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("fresh malformed body status = %d, want 400", rec.Code)
		}
	})
}

// TestWeChatWebhookReplayWindowBoundariesAndClock682 验证边界、自定义窗口、负窗口
// 拒绝、时钟前移后捕获请求永久拒绝且不重复 append/enqueue。
func TestWeChatWebhookReplayWindowBoundariesAndClock682(t *testing.T) {
	crypt, aesKey := testCrypt(t)
	now := time.Unix(wechatFixedNow, 0)
	window := 5 * time.Minute

	for _, tc := range []struct {
		name     string
		offset   time.Duration
		expected int
	}{
		{"past exactly at limit", -window, http.StatusOK},
		{"future exactly at limit", window, http.StatusOK},
		{"past one second outside", -window - time.Second, http.StatusForbidden},
		{"future one second outside", window + time.Second, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newWechatReplayAdapter(t, spool.NewMemory(), crypt, aesKey, 0, nil)
			ts := fmt.Sprintf("%d", now.Add(tc.offset).Unix())
			rec := httptest.NewRecorder()
			a.handleWebhook(rec, newWechatSignedPost(t, crypt, wechatCallbackPayload("m-boundary"), ts).request())
			if rec.Code != tc.expected {
				t.Fatalf("status = %d (%q), want %d", rec.Code, rec.Body.String(), tc.expected)
			}
		})
	}

	t.Run("CustomReplayWindow", func(t *testing.T) {
		sp := spool.NewMemory()
		a := newWechatReplayAdapter(t, sp, crypt, aesKey, 30*time.Second, nil)
		rec := httptest.NewRecorder()
		a.handleWebhook(rec, newWechatSignedPost(t, crypt, wechatCallbackPayload("m-custom-old"), fmt.Sprintf("%d", now.Add(-31*time.Second).Unix())).request())
		if rec.Code != http.StatusForbidden {
			t.Fatalf("outside custom window status = %d, want 403", rec.Code)
		}
		rec = httptest.NewRecorder()
		a.handleWebhook(rec, newWechatSignedPost(t, crypt, wechatCallbackPayload("m-custom-edge"), fmt.Sprintf("%d", now.Add(-30*time.Second).Unix())).request())
		if rec.Code != http.StatusOK {
			t.Fatalf("at custom window limit status = %d, want 200", rec.Code)
		}
		if got := sp.Stats().Appended; got != 1 {
			t.Fatalf("spool appended = %d, want 1", got)
		}
	})

	t.Run("NegativeReplayWindowRejected", func(t *testing.T) {
		if _, err := New(Config{
			Account:        identity.AccountRef{Tenant: "t", Platform: "wechat", Account: "1"},
			BotID:          "bot",
			Mode:           ModeWebhook,
			Token:          "token",
			EncodingAESKey: aesKey,
			ListenAddr:     "127.0.0.1:0",
			ReplayWindow:   -time.Second,
		}); err == nil {
			t.Fatal("negative ReplayWindow should be rejected")
		}
	})

	t.Run("ClockAdvanceRejectsCapturedReplayWithoutDuplicate", func(t *testing.T) {
		var clock atomic.Int64
		clock.Store(wechatFixedNow)
		sp := spool.NewMemory()
		a := newWechatReplayAdapter(t, sp, crypt, aesKey, 0, func() time.Time { return time.Unix(clock.Load(), 0) })
		captured := newWechatSignedPost(t, crypt, wechatCallbackPayload("m-replay"), "1700000000")
		first := httptest.NewRecorder()
		a.handleWebhook(first, captured.request())
		if first.Code != http.StatusOK {
			t.Fatalf("initial fresh request status = %d, want 200", first.Code)
		}
		if sp.Stats().Appended != 1 || len(a.events) != 1 {
			t.Fatalf("after fresh request appended=%d events=%d, want 1/1", sp.Stats().Appended, len(a.events))
		}
		clock.Store(wechatFixedNow + int64(window/time.Second) + 1)
		replay := httptest.NewRecorder()
		a.handleWebhook(replay, captured.request())
		if replay.Code != http.StatusForbidden {
			t.Fatalf("stale replay status = %d, want 403", replay.Code)
		}
		if sp.Stats().Appended != 1 || len(a.events) != 1 {
			t.Fatalf("stale replay appended=%d events=%d, want 1/1", sp.Stats().Appended, len(a.events))
		}
		clock.Store(wechatFixedNow + int64(window/time.Second) + 10)
		fresh := httptest.NewRecorder()
		a.handleWebhook(fresh, newWechatSignedPost(t, crypt, wechatCallbackPayload("m-after"), fmt.Sprintf("%d", clock.Load())).request())
		if fresh.Code != http.StatusOK {
			t.Fatalf("fresh request after clock advance status = %d, want 200", fresh.Code)
		}
		if sp.Stats().Appended != 2 || len(a.events) != 2 {
			t.Fatalf("after recovered request appended=%d events=%d, want 2/2", sp.Stats().Appended, len(a.events))
		}
	})
}

// TestWeChatWebhookTimestampConcurrent682 验证并发新鲜/过期请求无竞态且只处理
// 新鲜请求。
func TestWeChatWebhookTimestampConcurrent682(t *testing.T) {
	crypt, aesKey := testCrypt(t)
	sp := spool.NewMemory()
	a := newWechatReplayAdapter(t, sp, crypt, aesKey, 0, nil)
	const n = 16
	now := time.Unix(wechatFixedNow, 0)
	oldTS := fmt.Sprintf("%d", now.Add(-5*time.Minute-time.Second).Unix())
	freshTS := fmt.Sprintf("%d", now.Unix())

	codes := make(chan int, n*2)
	var wg sync.WaitGroup
	for i := range n {
		payload := wechatCallbackPayload(fmt.Sprintf("m-concurrent-%d", i))
		freshReq := newWechatSignedPost(t, crypt, payload, freshTS).request()
		staleReq := newWechatSignedPost(t, crypt, payload, oldTS).request()
		for _, req := range []*http.Request{freshReq, staleReq} {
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
		case http.StatusForbidden:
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
