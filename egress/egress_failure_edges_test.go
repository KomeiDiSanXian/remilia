package egress

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// TestRedactEventAndEffectEdges 覆盖 #401：事件/效果的 Refs、Extra、头像与
// forward 嵌套段、畸形 URL 中的凭据都必须被剥离，且不得改动原始快照。
func TestRedactEventAndEffectEdges(t *testing.T) {
	const secret = "EGRESS-SECRET-SENTINEL"
	ev := event.Event{
		Schema: event.SchemaVersion,
		ID:     "e-redact", DedupKey: "d-redact",
		Tenant: "t", Platform: "p", Account: "a",
		Kind: event.KindGroupMessage,
		Chat: event.Chat{ID: "chat"},
		Sender: event.User{
			ID:        "u1",
			AvatarURL: "https://user:" + secret + "@cdn.example/avatar.png",
		},
		Refs: event.Refs{"raw": jsonx.RawMessage(`{"token":"` + secret + `"}`)},
		Segments: []event.Segment{
			{
				Type: event.SegmentText,
				Text: "hello",
				Extra: map[string]jsonx.RawMessage{
					"secret": jsonx.RawMessage(`"` + secret + `"`),
				},
			},
			{
				Type: event.SegmentImage,
				URL:  "https://user:" + secret + "@cdn.example/a.png?sig=ok",
				Extra: map[string]jsonx.RawMessage{
					"file_path": jsonx.RawMessage(`"/local/` + secret + `"`),
				},
			},
		},
		Caps: event.Caps{Mentions: []event.User{
			{ID: "u2", AvatarURL: "https://user:" + secret + "@cdn.example/u2.png"},
		}},
	}
	redacted := RedactEvent(ev)
	if redacted.Refs != nil {
		t.Fatal("Refs not stripped")
	}
	if len(redacted.Segments) != 2 {
		t.Fatalf("segments = %d, want 2", len(redacted.Segments))
	}
	for i, seg := range redacted.Segments {
		if seg.Extra != nil {
			t.Fatalf("segment %d Extra not stripped: %+v", i, seg.Extra)
		}
		if strings.Contains(seg.URL, secret) || strings.Contains(seg.URL, "user:") {
			t.Fatalf("segment %d URL leaked credentials: %q", i, seg.URL)
		}
	}
	if strings.Contains(redacted.Sender.AvatarURL, secret) || strings.Contains(redacted.Sender.AvatarURL, "user:") {
		t.Fatalf("sender avatar leaked credentials: %q", redacted.Sender.AvatarURL)
	}
	if len(redacted.Caps.Mentions) != 1 || strings.Contains(redacted.Caps.Mentions[0].AvatarURL, secret) ||
		strings.Contains(redacted.Caps.Mentions[0].AvatarURL, "user:") {
		t.Fatalf("mention avatar leaked credentials: %+v", redacted.Caps.Mentions)
	}
	if len(ev.Refs) == 0 || ev.Segments[0].Extra == nil {
		t.Fatal("RedactEvent mutated original event value")
	}

	eff := testEffect()
	eff.Message.Segments[0].URL = "https://user:" + secret + "@cdn.example/f.png?sig=ok"
	eff.Message.Forward = []effect.ForwardNode{
		{Name: "fwd", Segments: []event.Segment{{
			Type:  event.SegmentText,
			Text:  "forward",
			Extra: map[string]jsonx.RawMessage{"k": jsonx.RawMessage(`"` + secret + `"`)},
		}}},
	}
	redactedEff := RedactEffect(eff)
	if redactedEff.Message.Segments[0].Extra != nil {
		t.Fatal("effect segment Extra not stripped")
	}
	if strings.Contains(redactedEff.Message.Segments[0].URL, secret) {
		t.Fatalf("effect URL leaked secret: %q", redactedEff.Message.Segments[0].URL)
	}
	if len(redactedEff.Message.Forward) != 1 || redactedEff.Message.Forward[0].Segments[0].Extra != nil {
		t.Fatalf("forward segments not redacted: %+v", redactedEff.Message.Forward)
	}
	if eff.Message.Forward[0].Segments[0].Extra == nil {
		t.Fatal("RedactEffect mutated original forward segment")
	}

	env := EnvelopeForEvent(ev)
	raw, err := jsonx.Marshal(env)
	if err != nil {
		t.Fatalf("Marshal redacted envelope: %v", err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("redacted envelope leaked sentinel: %s", raw)
	}
}

// TestRedactURLEdgesAndMalformedCredentials 覆盖 #401：畸形 URL 解析失败时
// 仍必须去除 userinfo，同时普通无法解析字符串保持原样。
func TestRedactURLEdgesAndMalformedCredentials(t *testing.T) {
	const secret = "URL-SECRET-123"
	cases := map[string]string{
		"":                  "",
		"not a url":         "not a url",
		"https://host/path": "https://host/path",
		"https://user:" + secret + "@host/path?token=keep": "https://host/path?token=keep",
		"https://user:" + secret + "@host/%zz":             "https://host/%zz",
		"//user:" + secret + "@host/%zz":                   "//host/%zz",
		"https://host/%zz":                                 "https://host/%zz",
	}
	for raw, want := range cases {
		got := RedactURL(raw)
		if got != want {
			t.Fatalf("RedactURL(%q) = %q, want %q", raw, got, want)
		}
		if strings.Contains(got, secret) {
			t.Fatalf("RedactURL(%q) leaked secret: %q", raw, got)
		}
	}
	if got := RedactSegments(nil); got != nil {
		t.Fatalf("RedactSegments(nil) = %v, want nil", got)
	}
	if got := RedactEffect(effect.Effect{}); got.Message.Segments != nil || got.Message.Forward != nil {
		t.Fatalf("RedactEffect(zero) = %+v", got)
	}
}

// TestDLQAppendAndOperationsAfterCloseRejected 覆盖 #401：Close 后写入/查询
// 必须明确失败且不得创建新文件；重复 Close 与 nil 接收者仍安全。
func TestDLQAppendAndOperationsAfterCloseRejected(t *testing.T) {
	store, err := OpenDLQ(t.TempDir())
	if err != nil {
		t.Fatalf("OpenDLQ: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	ctx := context.Background()
	if err := store.Append(DLQRecord{
		Subscription: "sub", DeliveryID: "e1", Body: jsonx.RawMessage(`{}`),
	}); err == nil || !strings.Contains(err.Error(), "dlq is closed") {
		t.Fatalf("Append after Close = %v, want closed error", err)
	}
	if _, err := os.Stat(filepath.Join(store.Dir(), "sub.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("Append after Close created file: %v", err)
	}
	if _, err := store.List(ctx, "sub"); err == nil || !strings.Contains(err.Error(), "dlq is closed") {
		t.Fatalf("List after Close = %v, want closed error", err)
	}
	if _, err := store.Requeue(ctx, "sub", "e1"); err == nil || !strings.Contains(err.Error(), "dlq is closed") {
		t.Fatalf("Requeue after Close = %v, want closed error", err)
	}
	if _, err := store.Requeued("sub"); err == nil || !strings.Contains(err.Error(), "dlq is closed") {
		t.Fatalf("Requeued after Close = %v, want closed error", err)
	}
	if err := store.ReplaceRequeued("sub", nil); err == nil || !strings.Contains(err.Error(), "dlq is closed") {
		t.Fatalf("ReplaceRequeued after Close = %v, want closed error", err)
	}
	if err := store.ClearRequeued("sub"); err == nil || !strings.Contains(err.Error(), "dlq is closed") {
		t.Fatalf("ClearRequeued after Close = %v, want closed error", err)
	}
}

type staticErrorDoer struct{ err error }

func (d staticErrorDoer) Do(*http.Request) (*http.Response, error) { return nil, d.err }

// TestHTTPNetworkErrorRedactionAndRetryBoundaries 覆盖 #401：HTTP 网络错误不得
// 泄漏 URL query/userinfo；Retry-After 与状态码/退避边界确定。
func TestHTTPNetworkErrorRedactionAndRetryBoundaries(t *testing.T) {
	const secret = "HTTP-SECRET-TOKEN"
	rawURL := "http://127.0.0.1:1/hook?token=" + secret
	if _, err := NewHTTP(HTTPConfig{
		URL:    "http://user:" + secret + "@127.0.0.1:1/hook",
		Secret: "signing-secret",
	}); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("NewHTTP userinfo rejection = %v, want error without secret", err)
	}
	sink, err := NewHTTP(HTTPConfig{
		URL:    rawURL,
		Secret: "signing-secret",
		Client: staticErrorDoer{err: &url.Error{
			Op:  "Post",
			URL: rawURL,
			Err: errors.New("dial failed"),
		}},
	})
	if err != nil {
		t.Fatalf("NewHTTP: %v", err)
	}
	item := Delivery{Envelope: EnvelopeForEvent(testEvent("e1")), Body: []byte(`{}`)}
	deliverErr := sink.Deliver(context.Background(), item)
	if deliverErr == nil || !strings.Contains(deliverErr.Error(), "dial failed") || !IsRetryable(deliverErr) {
		t.Fatalf("Deliver err = %v, want retryable dial failed", deliverErr)
	}
	if strings.Contains(deliverErr.Error(), secret) {
		t.Fatalf("Deliver error leaked secret: %v", deliverErr)
	}

	now := time.Date(2026, 12, 19, 3, 0, 0, 0, time.UTC)
	cases := []struct {
		value string
		want  time.Duration
	}{
		{"", 0},
		{"0", 0},
		{"-5", 0},
		{"not-a-date", 0},
		{"3", 3 * time.Second},
		{now.Add(2 * time.Second).Format(http.TimeFormat), 2 * time.Second},
		{now.Add(-2 * time.Second).Format(http.TimeFormat), 0},
	}
	for _, tc := range cases {
		if got := parseRetryAfter(tc.value, now); got != tc.want {
			t.Fatalf("parseRetryAfter(%q) = %v, want %v", tc.value, got, tc.want)
		}
	}
	retryable := map[int]bool{
		http.StatusTooManyRequests:     true,
		http.StatusInternalServerError: true,
		http.StatusNotImplemented:      true,
		http.StatusBadRequest:          false,
		http.StatusForbidden:           false,
		http.StatusNotFound:            false,
	}
	for code, want := range retryable {
		if got := (&StatusError{Code: code}).Retryable(); got != want {
			t.Fatalf("StatusError(%d).Retryable() = %v, want %v", code, got, want)
		}
	}
	if got := (&StatusError{Code: 429, RetryAfterDelay: 7 * time.Second}).RetryAfter(); got != 7*time.Second {
		t.Fatalf("StatusError.RetryAfter = %v, want 7s", got)
	}
	policy := RetryPolicy{Max: 10, Backoff: 10 * time.Millisecond, MaxBackoff: 35 * time.Millisecond}
	for _, tc := range []struct {
		attempt int
		min     time.Duration
		max     time.Duration
	}{
		{1, 8 * time.Millisecond, 12 * time.Millisecond},
		{2, 16 * time.Millisecond, 24 * time.Millisecond},
		{3, 28 * time.Millisecond, 35 * time.Millisecond},
		{9, 28 * time.Millisecond, 35 * time.Millisecond},
	} {
		for range 20 {
			got := retryDelay(policy, tc.attempt)
			if got < tc.min || got > tc.max {
				t.Fatalf("retryDelay(attempt=%d) = %v, want within [%v,%v]", tc.attempt, got, tc.min, tc.max)
			}
		}
	}
	if IsRetryable(&PermanentError{}) || !IsRetryable(&RetryableError{}) || IsRetryable(nil) {
		t.Fatal("IsRetryable classification mismatch")
	}
}
