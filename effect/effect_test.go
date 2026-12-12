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
