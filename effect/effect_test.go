package effect

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func legacyEffectKey(eventKey, handlerID string, ordinal int) string {
	h := sha256.New()
	for _, value := range []string{eventKey, handlerID} {
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(value)))
		_, _ = h.Write(length[:])
		_, _ = h.Write([]byte(value))
	}
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(ordinal))
	_, _ = h.Write(buf[:])
	return "effect:" + hex.EncodeToString(h.Sum(nil))
}

func TestMakeDedupKeyFormatCompatible(t *testing.T) {
	if got, want := MakeDedupKey("event-key", "plugin/matcher", 3), legacyEffectKey("event-key", "plugin/matcher", 3); got != want {
		t.Fatalf("effect key changed: got %q want %q", got, want)
	}
}

func TestMakeDedupKey(t *testing.T) {
	a := MakeDedupKey("event-key", "plugin/matcher", 0)
	b := MakeDedupKey("event-key", "plugin/matcher", 0)
	if a != b {
		t.Fatalf("dedup key is not deterministic: %q != %q", a, b)
	}
	if c := MakeDedupKey("event-key", "plugin/matcher", 1); c == a {
		t.Fatal("ordinal should change the dedup key")
	}
	if c := MakeDedupKey("event-key", "plugin/other", 0); c == a {
		t.Fatal("handler id should change the dedup key")
	}
}

func TestMakeShardKey(t *testing.T) {
	ref := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	got := MakeShardKey(ref, "chat/with space")
	want := "t/p/a/chat/chat%2Fwith%20space"
	if got != want {
		t.Fatalf("MakeShardKey = %q, want %q", got, want)
	}
}

func TestValidate(t *testing.T) {
	e := Effect{
		ID:       "01J00000000000000000000000",
		DedupKey: MakeDedupKey("event-key", "handler", 0),
		ShardKey: MakeShardKey(identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}, "c"),
		Action:   ActionSend,
		Chat:     event.Chat{ID: "c"},
	}
	if err := e.Validate(); err != nil {
		t.Fatalf("valid effect rejected: %v", err)
	}
	e.DedupKey = ""
	if err := e.Validate(); err == nil {
		t.Fatal("expected validation error")
	}
}

// TestMessageForwardJSON 锁定合并转发的出站 wire：forward 字段存在且节点
// 的会话/发送者/正文可往返。
func TestMessageForwardJSON(t *testing.T) {
	msg := Message{Forward: []ForwardNode{{
		ChatID: "c1",
		UserID: "u1",
		Name:   "alice",
		Segments: []event.Segment{
			{Type: event.SegmentText, Text: "hello"},
			{Type: event.SegmentImage, URL: "https://example.com/a.png"},
		},
	}}}
	raw, err := jsonx.Marshal(msg)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"forward"`) {
		t.Fatalf("payload = %s", raw)
	}
	var got Message
	if err := jsonx.Unmarshal(raw, &got); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if len(got.Forward) != 1 || got.Forward[0].ChatID != "c1" || got.Forward[0].UserID != "u1" ||
		got.Forward[0].Name != "alice" || len(got.Forward[0].Segments) != 2 ||
		got.Forward[0].Segments[0].Text != "hello" ||
		got.Forward[0].Segments[1].URL != "https://example.com/a.png" {
		t.Fatalf("round trip = %+v", got.Forward)
	}
	if raw, err := jsonx.Marshal(Message{}); err != nil || strings.Contains(string(raw), `"forward"`) {
		t.Fatalf("empty forward should be omitted: %s %v", raw, err)
	}
}

// TestMessageStreamJSON 锁定流式分片的出站 wire：#184。
func TestMessageStreamJSON(t *testing.T) {
	msg := Message{
		Segments: []event.Segment{{Type: event.SegmentText, Text: "hello"}},
		Stream:   &StreamSpec{ID: "answer", Seq: 2, Final: true},
	}
	raw, err := jsonx.Marshal(msg)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	for _, want := range []string{`"stream"`, `"id":"answer"`, `"seq":2`, `"final":true`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("payload = %s, want %s", raw, want)
		}
	}
	var got Message
	if err := jsonx.Unmarshal(raw, &got); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if got.Stream == nil || *got.Stream != *msg.Stream {
		t.Fatalf("round trip = %+v", got.Stream)
	}
	nonFinal, err := jsonx.Marshal(Message{Stream: &StreamSpec{ID: "answer", Seq: 0}})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if strings.Contains(string(nonFinal), `"final"`) {
		t.Fatalf("false final should be omitted: %s", nonFinal)
	}
	empty, err := jsonx.Marshal(Message{})
	if err != nil || strings.Contains(string(empty), `"stream"`) {
		t.Fatalf("empty stream should be omitted: %s %v", empty, err)
	}
}

func TestValidateStreamSpec(t *testing.T) {
	base := Effect{
		ID:       "01J00000000000000000000000",
		DedupKey: MakeDedupKey("event-key", "handler", 0),
		ShardKey: MakeShardKey(identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}, "c"),
		Action:   ActionSend,
		Chat:     event.Chat{ID: "c"},
		Message:  Message{Stream: &StreamSpec{ID: "s", Seq: 1}},
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("valid stream effect rejected: %v", err)
	}
	missingID := base
	missingID.Message.Stream = &StreamSpec{Seq: 0}
	if err := missingID.Validate(); err == nil {
		t.Fatal("empty stream id should be rejected")
	}
	negativeSeq := base
	negativeSeq.Message.Stream = &StreamSpec{ID: "s", Seq: -1}
	if err := negativeSeq.Validate(); err == nil {
		t.Fatal("negative stream seq should be rejected")
	}
}

func TestMakeStreamDedupKey(t *testing.T) {
	a := MakeStreamDedupKey("event-key", "plugin/matcher", "answer", 0)
	if a != MakeStreamDedupKey("event-key", "plugin/matcher", "answer", 0) {
		t.Fatal("stream dedup key is not deterministic")
	}
	if MakeStreamDedupKey("event-key", "plugin/matcher", "answer", 1) == a {
		t.Fatal("seq should change the stream dedup key")
	}
	if MakeStreamDedupKey("event-key", "plugin/matcher", "other", 0) == a {
		t.Fatal("stream id should change the stream dedup key")
	}
	if MakeStreamDedupKey("event-key", "plugin/other", "answer", 0) == a {
		t.Fatal("handler id should change the stream dedup key")
	}
	if MakeDedupKey("event-key", "plugin/matcher", 0) == a {
		t.Fatal("stream keys must not collide with ordinary effect keys")
	}
	if !strings.HasPrefix(a, "effect:stream:") {
		t.Fatalf("stream key prefix = %q", a)
	}
	if got, want := (StreamSpec{ID: "s", Seq: 3}).Key(), "s/3"; got != want {
		t.Fatalf("StreamSpec.Key = %q, want %q", got, want)
	}
}
