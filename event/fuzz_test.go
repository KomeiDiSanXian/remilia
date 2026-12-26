package event

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
)

const fuzzValidEventJSON = `{
  "schema": 1,
  "id": "onebot:20002:42",
  "dedup_key": "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
  "native_id": "42",
  "tenant": "t",
  "platform": "onebot",
  "account": "10001",
  "kind": "group_message",
  "occurred_at": "2026-01-02T03:04:05Z",
  "received_at": "2026-01-02T03:04:06Z",
  "seq": 7,
  "chat": {"id": "20002", "is_group": true},
  "sender": {"id": "30003", "display_name": "alice", "group_role": "admin"},
  "segments": [
    {"type": "text", "text": "hello "},
    {"type": "mention", "user_id": "10001"},
    {"type": "image", "url": "https://example.com/a.png"}
  ],
  "caps": {"mention_aware": true, "directed_at_bot": true, "mentions": [{"id": "10001", "is_self": true}], "can_edit": true},
  "refs": {"onebot:raw": {"k": 1}}
}`

func FuzzEventWireUnmarshal(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte(fuzzValidEventJSON),
		[]byte(strings.Replace(fuzzValidEventJSON, `"schema": 1`, `"schema": 0`, 1)),
		[]byte(strings.Replace(fuzzValidEventJSON, `"schema": 1`, `"schema": 2`, 1)),
		[]byte(strings.Replace(fuzzValidEventJSON, `"dedup_key":`, `"unused":`, 1)),
		[]byte(strings.Replace(fuzzValidEventJSON, `"schema": 1,`, `"schema": 1, "schema": 1,`, 1)),
		[]byte(`{`),
		[]byte(`{"schema":1,"schema":2}`),
		[]byte(`{"schema":1,"id":"x","dedup_key":"k","tenant":"t","platform":"p","account":"a","kind":"notice","occurred_at":"2026-01-02T03:04:05Z","received_at":"2026-01-02T03:04:05Z","chat":{"id":"c"},"sender":{"id":"u"},"segments":[{"type":"text","text":"é\u0000\ud800"}]}`),
	} {
		f.Add(seed)
	}
	// 回归 #723：显式空数组/空对象解码出的非 nil 空集合在 omitempty 往返后变 nil。
	f.Add([]byte(`{"schema":1,"id":"empty-arrays","dedup_key":"k","tenant":"t","platform":"p","account":"a","kind":"notice","occurred_at":"2026-01-02T03:04:05Z","received_at":"2026-01-02T03:04:05Z","chat":{"id":"c"},"sender":{"id":"u"},"segments":[],"caps":{"mentions":[]},"refs":{}}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		ev, err := Unmarshal(data)
		if err != nil {
			if !ev.IsZero() {
				t.Fatalf("Unmarshal returned non-zero event on error %v: %+v", err, ev)
			}
			return
		}
		if err := ev.Validate(); err != nil {
			t.Fatalf("Unmarshal accepted invalid event: %v", err)
		}
		if ev.Schema != SchemaVersion {
			t.Fatalf("schema = %d, want %d", ev.Schema, SchemaVersion)
		}
		encoded, err := Marshal(ev)
		if err != nil {
			t.Fatalf("Marshal(valid event): %v", err)
		}
		encoded2, err := Marshal(ev)
		if err != nil {
			t.Fatalf("Marshal second time: %v", err)
		}
		if !bytes.Equal(encoded, encoded2) {
			t.Fatalf("Marshal is not deterministic:\n%s\n%s", encoded, encoded2)
		}
		round, err := Unmarshal(encoded)
		if err != nil {
			t.Fatalf("round-trip Unmarshal: %v\n%s", err, encoded)
		}
		got := canonicalEventForRoundTrip(round)
		want := canonicalEventForRoundTrip(ev)
		if got.Schema != want.Schema ||
			got.ID != want.ID ||
			got.DedupKey != want.DedupKey ||
			got.NativeID != want.NativeID ||
			got.Tenant != want.Tenant ||
			got.Platform != want.Platform ||
			got.Account != want.Account ||
			got.Kind != want.Kind ||
			got.Seq != want.Seq ||
			!got.OccurredAt.Equal(want.OccurredAt) ||
			!got.ReceivedAt.Equal(want.ReceivedAt) ||
			!reflect.DeepEqual(got.Chat, want.Chat) ||
			!reflect.DeepEqual(got.Sender, want.Sender) ||
			!reflect.DeepEqual(got.Segments, want.Segments) ||
			!reflect.DeepEqual(got.Caps, want.Caps) {
			t.Fatalf("wire round-trip mismatch:\n got=%+v\nwant=%+v", got, want)
		}
	})
}

// canonicalEventForRoundTrip 把空切片/空 map 归一化为 nil（回归 #723）。
// JSON 无法区分缺省与 []/{}，Marshal 的 omitempty 会省略空集合；往返比较应忽略这种表示差异。
func canonicalEventForRoundTrip(e Event) Event {
	if len(e.Segments) == 0 {
		e.Segments = nil
	} else {
		segments := append([]Segment(nil), e.Segments...)
		for i := range segments {
			if len(segments[i].Extra) == 0 {
				segments[i].Extra = nil
			}
		}
		e.Segments = segments
	}
	if len(e.Caps.Mentions) == 0 {
		e.Caps.Mentions = nil
	}
	if len(e.Refs) == 0 {
		e.Refs = nil
	}
	return e
}

func FuzzEventContentAndIdentity(f *testing.F) {
	for _, seed := range []string{
		"",
		"hello",
		"  hello  ",
		"/ping arg1 arg2",
		"  /mute\t@user 5m",
		"//double",
		"中文\u3000命令",
		"line1\nline2 detail",
		"\xff\xfe",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		if len(raw) > 64<<10 {
			return
		}
		trimmed := strings.TrimSpace(raw)
		single := Event{Segments: []Segment{{Type: SegmentText, Text: raw}}}
		if got := Content(single); got != trimmed {
			t.Fatalf("Content(single text) = %q, want TrimSpace %q", got, trimmed)
		}
		multi := Event{Segments: []Segment{
			{Type: SegmentText, Text: raw},
			{Type: SegmentImage, URL: "ignored"},
			{Type: SegmentText, Text: ""},
		}}
		if got := Content(multi); got != trimmed {
			t.Fatalf("Content(multi text) = %q, want TrimSpace %q", got, trimmed)
		}
		if got := Command(single); got != CommandFromContent(trimmed) {
			t.Fatalf("Command = %q, CommandFromContent(trimmed) = %q", got, CommandFromContent(trimmed))
		}
		if got1, got2 := CommandFromContent(raw), CommandFromContent(raw); got1 != got2 {
			t.Fatalf("CommandFromContent not deterministic: %q vs %q", got1, got2)
		}

		dedup := MakeDedupKey("tenant", "platform", "account", "chat", raw)
		if raw == "" {
			if dedup != "" {
				t.Fatalf("MakeDedupKey(empty native) = %q, want empty", dedup)
			}
		} else if len(dedup) != len("sha256:")+64 || !strings.HasPrefix(dedup, "sha256:") {
			t.Fatalf("MakeDedupKey = %q, want sha256:<64 hex>", dedup)
		}
		if again := MakeDedupKey("tenant", "platform", "account", "chat", raw); again != dedup {
			t.Fatalf("MakeDedupKey not deterministic: %q vs %q", dedup, again)
		}
	})
}
