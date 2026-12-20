package discord

import (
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

const discordFixedNow = int64(1700000000)

func signedInteractionAt(priv ed25519.PrivateKey, body, ts string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/discord/interactions", strings.NewReader(body))
	if ts != "" {
		req.Header.Set("X-Signature-Timestamp", ts)
	}
	req.Header.Set("X-Signature-Ed25519", hex.EncodeToString(ed25519.Sign(priv, []byte(ts+body))))
	return req
}

// TestDiscordInteractionTimestampFreshness682 回归 #682：Discord interactions 必须
// 在解析/入队/durable append 之前拒绝缺失、畸形、过旧或未来时间戳（包括 PING），
// 新鲜有效请求保持原 ACK/spool 语义。
func TestDiscordInteractionTimestampFreshness682(t *testing.T) {
	freshBody := `{"id":"i-fresh","type":2,"token":"itok","channel_id":"c1","guild_id":"g1","member":{"user":{"id":"u1","username":"alice"}},"data":{"id":"cmd","name":"ping","type":1}}`
	pingBody := `{"id":"i-ping","type":1}`

	t.Run("FreshInteractionAccepted", func(t *testing.T) {
		sp := spool.NewMemory()
		a, priv := newInteractionTestAdapter(t, Config{EventBufferSize: 4, Spool: sp})
		if a.cfg.ReplayWindow != 5*time.Minute {
			t.Fatalf("default ReplayWindow = %v, want 5m", a.cfg.ReplayWindow)
		}
		rec := httptest.NewRecorder()
		a.handleInteraction(rec, signedInteractionAt(priv, freshBody, "1700000000"))
		if rec.Code != http.StatusOK || rec.Body.String() != `{"type":5}` {
			t.Fatalf("fresh interaction = %d %q, want 200 deferred ACK", rec.Code, rec.Body.String())
		}
		if got := sp.Stats().Appended; got != 1 {
			t.Fatalf("spool appended = %d, want 1", got)
		}
		if got := len(a.events); got != 1 {
			t.Fatalf("enqueued events = %d, want 1", got)
		}
	})

	t.Run("FreshPingAccepted", func(t *testing.T) {
		sp := spool.NewMemory()
		a, priv := newInteractionTestAdapter(t, Config{EventBufferSize: 4, Spool: sp})
		rec := httptest.NewRecorder()
		a.handleInteraction(rec, signedInteractionAt(priv, pingBody, "1700000000"))
		if rec.Code != http.StatusOK || rec.Body.String() != `{"type":1}` {
			t.Fatalf("fresh ping = %d %q, want 200 PONG", rec.Code, rec.Body.String())
		}
		if got := sp.Stats().Appended; got != 0 {
			t.Fatalf("ping appended spool entries = %d, want 0", got)
		}
	})

	t.Run("StalePingRejected", func(t *testing.T) {
		sp := spool.NewMemory()
		a, priv := newInteractionTestAdapter(t, Config{EventBufferSize: 4, Spool: sp})
		stale := fmt.Sprintf("%d", discordFixedNow-int64((5*time.Minute)/time.Second)-1)
		rec := httptest.NewRecorder()
		a.handleInteraction(rec, signedInteractionAt(priv, pingBody, stale))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("stale ping status = %d, want 401", rec.Code)
		}
		if strings.Contains(rec.Body.String(), `"type":1`) {
			t.Fatalf("stale ping returned PONG body: %q", rec.Body.String())
		}
		if got := sp.Stats().Appended; got != 0 {
			t.Fatalf("stale ping spool appended = %d, want 0", got)
		}
	})

	t.Run("RejectionsBeforeParseAppendOrEnqueue", func(t *testing.T) {
		now := time.Unix(discordFixedNow, 0)
		window := 5 * time.Minute
		cases := []struct {
			name string
			ts   string
			body string
		}{
			{"old outside window", fmt.Sprintf("%d", now.Add(-window-time.Second).Unix()), freshBody},
			{"future outside window", fmt.Sprintf("%d", now.Add(window+time.Second).Unix()), freshBody},
			{"missing timestamp", "", freshBody},
			{"malformed text", "not-a-timestamp", freshBody},
			{"malformed sign", "+1700000000", freshBody},
			{"malformed space", " 1700000000", freshBody},
			{"overflow", "9223372036854775808", freshBody},
			{"zero", "0", freshBody},
			{"milliseconds future", "1700000000000", freshBody},
			{"stale malformed JSON", fmt.Sprintf("%d", now.Add(-window-time.Second).Unix()), "{"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				sp := spool.NewMemory()
				a, priv := newInteractionTestAdapter(t, Config{EventBufferSize: 4, Spool: sp})
				rec := httptest.NewRecorder()
				a.handleInteraction(rec, signedInteractionAt(priv, tc.body, tc.ts))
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

// TestDiscordInteractionReplayWindowBoundariesAndClock682 验证默认/自定义窗口边界
// （恰好在边界接受、超一秒拒绝）、时钟前移后同一捕获请求永久拒绝、不重复 append/enqueue。
func TestDiscordInteractionReplayWindowBoundariesAndClock682(t *testing.T) {
	now := time.Unix(discordFixedNow, 0)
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
			a, priv := newInteractionTestAdapter(t, Config{EventBufferSize: 4})
			body := `{"id":"i-boundary","type":2,"token":"itok","channel_id":"c1","data":{"id":"cmd","name":"ping","type":1}}`
			rec := httptest.NewRecorder()
			a.handleInteraction(rec, signedInteractionAt(priv, body, fmt.Sprintf("%d", now.Add(tc.offset).Unix())))
			if rec.Code != tc.expected {
				t.Fatalf("status = %d (%q), want %d", rec.Code, rec.Body.String(), tc.expected)
			}
		})
	}

	t.Run("CustomReplayWindow", func(t *testing.T) {
		a, priv := newInteractionTestAdapter(t, Config{EventBufferSize: 4, ReplayWindow: 30 * time.Second})
		body := `{"id":"i-custom","type":2,"token":"itok","channel_id":"c1","data":{"id":"cmd","name":"ping","type":1}}`
		rec := httptest.NewRecorder()
		a.handleInteraction(rec, signedInteractionAt(priv, body, fmt.Sprintf("%d", now.Add(-31*time.Second).Unix())))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("outside custom window status = %d, want 401", rec.Code)
		}
		rec = httptest.NewRecorder()
		a.handleInteraction(rec, signedInteractionAt(priv, body, fmt.Sprintf("%d", now.Add(-30*time.Second).Unix())))
		if rec.Code != http.StatusOK {
			t.Fatalf("at custom window limit status = %d, want 200", rec.Code)
		}
	})

	t.Run("NegativeReplayWindowRejected", func(t *testing.T) {
		pub, _, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatalf("GenerateKey: %v", err)
		}
		if _, err := New(Config{
			Account:      identity.AccountRef{Tenant: "t", Platform: "discord", Account: "1"},
			Token:        "tok",
			Mode:         "interactions",
			ListenAddr:   "127.0.0.1:0",
			PublicKey:    hex.EncodeToString(pub),
			ReplayWindow: -time.Second,
		}); err == nil {
			t.Fatal("negative ReplayWindow should be rejected")
		}
	})

	t.Run("ClockAdvanceRejectsCapturedReplayWithoutDuplicateEnqueue", func(t *testing.T) {
		var clock atomic.Int64
		clock.Store(discordFixedNow)
		sp := spool.NewMemory()
		a, priv := newInteractionTestAdapter(t, Config{
			EventBufferSize: 4,
			Spool:           sp,
			Now:             func() time.Time { return time.Unix(clock.Load(), 0) },
		})
		body := `{"id":"i-replay","type":2,"token":"itok","channel_id":"c1","data":{"id":"cmd","name":"ping","type":1}}`
		const capturedTS = "1700000000"
		first := httptest.NewRecorder()
		a.handleInteraction(first, signedInteractionAt(priv, body, capturedTS))
		if first.Code != http.StatusOK {
			t.Fatalf("initial fresh request status = %d, want 200", first.Code)
		}
		if sp.Stats().Appended != 1 || len(a.events) != 1 {
			t.Fatalf("after fresh request appended=%d events=%d, want 1/1", sp.Stats().Appended, len(a.events))
		}
		// 时钟前移超过窗口后重放同一捕获请求必须拒绝，且不再 append/enqueue。
		clock.Store(discordFixedNow + int64(window/time.Second) + 1)
		replay := httptest.NewRecorder()
		a.handleInteraction(replay, signedInteractionAt(priv, body, capturedTS))
		if replay.Code != http.StatusUnauthorized {
			t.Fatalf("stale replay status = %d, want 401", replay.Code)
		}
		if got := sp.Stats().Appended; got != 1 {
			t.Fatalf("spool appended after stale replay = %d, want 1", got)
		}
		if got := len(a.events); got != 1 {
			t.Fatalf("enqueued events after stale replay = %d, want 1", got)
		}
		// 新时间戳请求仍可接受（恢复）。
		clock.Store(discordFixedNow + int64(window/time.Second) + 10)
		fresh := signedInteractionAt(priv, `{"id":"i-after-clock","type":2,"token":"itok","channel_id":"c1","data":{"id":"cmd","name":"ping","type":1}}`, fmt.Sprintf("%d", clock.Load()))
		rec := httptest.NewRecorder()
		a.handleInteraction(rec, fresh)
		if rec.Code != http.StatusOK {
			t.Fatalf("fresh request after clock advance status = %d, want 200", rec.Code)
		}
	})
}

// TestDiscordInteractionTimestampConcurrent682 验证并发新鲜/过期请求下无共享状态
// 竞争，只有新鲜请求被 append/enqueue。
func TestDiscordInteractionTimestampConcurrent682(t *testing.T) {
	sp := spool.NewMemory()
	a, priv := newInteractionTestAdapter(t, Config{EventBufferSize: 64, Spool: sp})
	const n = 16
	now := time.Unix(discordFixedNow, 0)
	oldTS := fmt.Sprintf("%d", now.Add(-5*time.Minute-time.Second).Unix())
	freshTS := fmt.Sprintf("%d", now.Unix())

	type result struct {
		code int
		err  error
	}
	results := make(chan result, n*2)
	var wg sync.WaitGroup
	for i := range n {
		body := fmt.Sprintf(`{"id":"i-concurrent-%d","type":2,"token":"itok","channel_id":"c1","data":{"id":"cmd","name":"ping","type":1}}`, i)
		for _, stale := range []bool{false, true} {
			ts := freshTS
			if stale {
				ts = oldTS
			}
			req := signedInteractionAt(priv, body, ts)
			wg.Go(func() {
				rec := httptest.NewRecorder()
				a.handleInteraction(rec, req)
				results <- result{code: rec.Code}
			})
		}
	}
	wg.Wait()
	close(results)
	fresh, stale := 0, 0
	for res := range results {
		if res.err != nil {
			t.Fatalf("unexpected error: %v", res.err)
		}
		switch res.code {
		case http.StatusOK:
			fresh++
		case http.StatusUnauthorized:
			stale++
		default:
			t.Fatalf("unexpected status %d", res.code)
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
