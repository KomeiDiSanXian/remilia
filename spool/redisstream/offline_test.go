package redisstream

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func TestParseAppendResultAndDedupID(t *testing.T) {
	dup, seq, pos, err := parseAppendResult([]any{int64(0), "7", "123-0"})
	if err != nil || dup || seq != 7 || pos != "123-0" {
		t.Fatalf("parseAppendResult(new) = %v %d %q %v", dup, seq, pos, err)
	}
	dup, seq, pos, err = parseAppendResult([]any{int64(1), int64(9), "456-1"})
	if err != nil || !dup || seq != 9 || pos != "456-1" {
		t.Fatalf("parseAppendResult(dup) = %v %d %q %v", dup, seq, pos, err)
	}
	if _, _, _, err := parseAppendResult([]any{int64(1), "1"}); err == nil {
		t.Fatal("parseAppendResult with short result should fail")
	}
	if dup, seq, _, err := parseAppendResult([]any{int64(0), "not-a-number", "1-0"}); err != nil || dup || seq != 0 {
		t.Fatalf("parseAppendResult bad seq = %v %d %v; want 0/0/nil (best effort)", dup, seq, err)
	}

	id, err := parseDedupID("123-0|42")
	if err != nil || id != "123-0" {
		t.Fatalf("parseDedupID valid = %q, %v", id, err)
	}
	for _, raw := range []string{"", "no-pipe", "|42"} {
		if _, err := parseDedupID(raw); err == nil {
			t.Fatalf("parseDedupID(%q) should fail", raw)
		}
	}
}

func TestDecodeMessageFallbackAndMalformedPayload(t *testing.T) {
	msg := redis.XMessage{
		ID: "1700000000000-0",
		Values: map[string]any{
			"payload": `{"receipt":"json","seq":5}`,
			"receipt": "field",
			"seq":     "9",
		},
	}
	d, err := decodeMessage(msg)
	if err != nil {
		t.Fatalf("decodeMessage: %v", err)
	}
	if d.Receipt != "field" || d.Seq != 9 || d.Pos != "1700000000000-0" {
		t.Fatalf("decodeMessage fields = %+v", d)
	}
	want := time.UnixMilli(1700000000000).UTC()
	if !d.ReceivedAt.Equal(want) {
		t.Fatalf("ReceivedAt fallback = %v, want %v", d.ReceivedAt, want)
	}

	// 缺 payload / 非字符串 payload / 非法 JSON 都必须报错。
	if _, err := decodeMessage(redis.XMessage{ID: "1-0", Values: map[string]any{"receipt": "r"}}); err == nil || !strings.Contains(err.Error(), "missing payload") {
		t.Fatalf("missing payload error = %v", err)
	}
	if _, err := decodeMessage(redis.XMessage{ID: "1-0", Values: map[string]any{"payload": 123}}); err == nil || !strings.Contains(err.Error(), "payload is") {
		t.Fatalf("non-string payload error = %v", err)
	}
	if _, err := decodeMessage(redis.XMessage{ID: "1-0", Values: map[string]any{"payload": "{bad"}}); err == nil {
		t.Fatal("malformed JSON payload should fail")
	}
	// 非法 Stream ID 时无法推导 ReceivedAt，但不应静默写错时间。
	d, err = decodeMessage(redis.XMessage{ID: "bad-id", Values: map[string]any{"payload": `{"receipt":"r"}`}})
	if err != nil {
		t.Fatalf("decodeMessage bad id: %v", err)
	}
	if !d.ReceivedAt.IsZero() {
		t.Fatalf("ReceivedAt with invalid ID = %v, want zero", d.ReceivedAt)
	}
}

func TestStreamHelpers(t *testing.T) {
	if got := streamIDMillisValue(t, "1700000000123-7"); got != 1700000000123 {
		t.Fatalf("streamIDMillis = %d", got)
	}
	if _, err := streamIDMillis("invalid"); err == nil {
		t.Fatal("streamIDMillis invalid should fail")
	}
	if toInt(int64(5)) != 5 || toInt(int(4)) != 4 || toInt("3") != 3 || toInt("bad") != 0 || toInt(nil) != 0 {
		t.Fatal("toInt conversion mismatch")
	}
}

func streamIDMillisValue(t *testing.T, id string) int64 {
	t.Helper()
	ms, err := streamIDMillis(id)
	if err != nil {
		t.Fatalf("streamIDMillis(%q): %v", id, err)
	}
	return ms
}

func TestOpenRejectsInvalidAccount(t *testing.T) {
	if _, err := Open(context.Background(), Config{}); err == nil {
		t.Fatal("Open with empty account should fail")
	}
}
