package event

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func testEvent() Event {
	received := time.Unix(1700000000, 0).UTC()
	return Event{
		Schema:     SchemaVersion,
		ID:         "01J00000000000000000000000",
		DedupKey:   MakeDedupKey("default", "onebot", "10001", "20002", "msg-1"),
		NativeID:   "msg-1",
		TraceID:    "trace-1",
		Tenant:     "default",
		Platform:   "onebot",
		Account:    "10001",
		Kind:       KindGroupMessage,
		OccurredAt: received,
		ReceivedAt: received,
		Seq:        1,
		Chat:       Chat{ID: "20002", IsGroup: true},
		Sender:     User{ID: "30003", DisplayName: "alice"},
		Segments: []Segment{
			{Type: SegmentText, Text: "hello"},
			{Type: SegmentImage, URL: "https://example.com/a.png"},
		},
		Caps: Caps{Mentions: []User{{ID: "10001", IsSelf: true}}},
		Refs: Refs{"onebot": jsonx.RawMessage(`{"message_type":"group"}`)},
	}
}

func TestMarshalUnmarshalRoundTrip(t *testing.T) {
	e := testEvent()
	data, err := Marshal(e)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	got, err := Unmarshal(data)
	if err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if got.ID != e.ID || got.DedupKey != e.DedupKey || got.Chat.ID != e.Chat.ID {
		t.Fatalf("round trip mismatch: %+v", got)
	}
	if len(got.Segments) != 2 || got.Segments[0].Text != "hello" {
		t.Fatalf("segments mismatch: %+v", got.Segments)
	}
	if string(got.Refs["onebot"]) != `{"message_type":"group"}` {
		t.Fatalf("refs mismatch: %s", got.Refs["onebot"])
	}
}

func TestUnmarshalIgnoresUnknownMembers(t *testing.T) {
	e := testEvent()
	data, err := Marshal(e)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	data = bytes.TrimSuffix(data, []byte("}"))
	data = append(data, []byte(`,"future_field":{"x":1}}`)...)
	if _, err := Unmarshal(data); err != nil {
		t.Fatalf("unknown member rejected: %v", err)
	}
}

func TestUnmarshalRejectsFutureSchema(t *testing.T) {
	e := testEvent()
	data, err := Marshal(e)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	data = bytes.Replace(data, []byte(`"schema":1`), []byte(`"schema":2`), 1)
	if _, err := Unmarshal(data); !errors.Is(err, ErrUnsupportedSchema) {
		t.Fatalf("expected ErrUnsupportedSchema, got %v", err)
	}
}

func TestUnmarshalRejectsMissingSchema(t *testing.T) {
	e := testEvent()
	data, err := Marshal(e)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	data = bytes.Replace(data, []byte(`"schema":1,`), nil, 1)
	if _, err := Unmarshal(data); !errors.Is(err, ErrMissingSchema) {
		t.Fatalf("expected ErrMissingSchema, got %v", err)
	}
}

func TestValidate(t *testing.T) {
	e := testEvent()
	if err := e.Validate(); err != nil {
		t.Fatalf("valid event rejected: %v", err)
	}
	cases := []struct {
		name string
		mod  func(*Event)
	}{
		{"id", func(e *Event) { e.ID = "" }},
		{"dedup", func(e *Event) { e.DedupKey = "" }},
		{"tenant", func(e *Event) { e.Tenant = "" }},
		{"platform", func(e *Event) { e.Platform = "" }},
		{"account", func(e *Event) { e.Account = "" }},
		{"kind", func(e *Event) { e.Kind = "" }},
		{"chat", func(e *Event) { e.Chat.ID = "" }},
		{"occurred", func(e *Event) { e.OccurredAt = time.Time{} }},
		{"received", func(e *Event) { e.ReceivedAt = time.Time{} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bad := testEvent()
			tc.mod(&bad)
			if err := bad.Validate(); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestMakeDedupKey(t *testing.T) {
	a := MakeDedupKey("t", "p", "a", "c", "n")
	b := MakeDedupKey("t", "p", "a", "c", "n")
	if a != b {
		t.Fatalf("dedup key is not deterministic: %q != %q", a, b)
	}
	if c := MakeDedupKey("t", "p", "a", "c", "n2"); c == a {
		t.Fatal("different native ids produced the same key")
	}
	if got := MakeDedupKey("t", "p", "a", "c", ""); got != "" {
		t.Fatalf("empty native id should produce empty key, got %q", got)
	}
}

func legacyDedupKey(fields ...string) string {
	h := sha256.New()
	for _, value := range fields {
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(value)))
		_, _ = h.Write(length[:])
		_, _ = h.Write([]byte(value))
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

func TestMakeDedupKeyFormatCompatible(t *testing.T) {
	got := MakeDedupKey("t", "p", "a", "c", "n")
	want := legacyDedupKey("t", "p", "a", "c", "n")
	if got != want {
		t.Fatalf("dedup key changed: got %q want %q", got, want)
	}
	at := time.Unix(1700000000, 0).UTC()
	got = MakeFallbackDedupKey("t", "p", "a", "c", []byte("payload"), at)
	want = legacyDedupKey("t", "p", "a", "c", at.Truncate(time.Minute).Format(time.RFC3339), "payload")
	if got != want {
		t.Fatalf("fallback dedup key changed: got %q want %q", got, want)
	}
}

func TestMakeFallbackDedupKey(t *testing.T) {
	at := time.Unix(1700000000, 0).UTC()
	a := MakeFallbackDedupKey("t", "p", "a", "c", []byte("payload"), at)
	b := MakeFallbackDedupKey("t", "p", "a", "c", []byte("payload"), at.Add(30*time.Second))
	if a != b {
		t.Fatal("fallback key should be stable within the same minute window")
	}
	if c := MakeFallbackDedupKey("t", "p", "a", "c", []byte("payload"), at.Add(2*time.Minute)); c == a {
		t.Fatal("fallback key should change across minute windows")
	}
}

func TestCommandStripsSlashPrefix(t *testing.T) {
	ev := Event{Segments: []Segment{{Type: SegmentText, Text: "/ping alice"}}}
	if got := Command(ev); got != "ping" {
		t.Fatalf("Command = %q, want ping", got)
	}
	ev.Segments[0].Text = "ping"
	if got := Command(ev); got != "ping" {
		t.Fatalf("Command without prefix = %q, want ping", got)
	}
}
