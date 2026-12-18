package effect

import (
	"bytes"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

const fuzzValidEffectJSON = `{
  "id": "e1",
  "dedup_key": "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
  "shard_key": "t/onebot/1/chat/20002",
  "seq": 9,
  "epoch": 3,
  "reply_to": "sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210",
  "target": "30003",
  "action": "send",
  "chat": {"id": "20002", "is_group": true},
  "message": {
    "kind": "rich",
    "segments": [
      {"type": "text", "text": "**hello**"},
      {"type": "image", "url": "https://example.com/a.png"},
      {"type": "file", "url": "https://example.com/a.txt", "name": "a.txt"}
    ],
    "markdown": "# title\n**body**",
    "ark": {"template_id": 23, "fields": [{"key": "title", "value": "T"}, {"key": "list", "objects": [{"fields": [{"key": "name", "value": "v"}]}]}]},
    "buttons": [{"id": "b1", "label": "one", "style": "primary", "row": 1}],
    "embeds": [{"title": "t", "description": "d", "timestamp": "2026-01-02T03:04:05Z"}],
    "stream": {"id": "s1", "seq": 2, "final": true},
    "message_id": "m1",
    "reaction_remove": true
  }
}`

func FuzzEffectWireJSON(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte(fuzzValidEffectJSON),
		[]byte(strings.Replace(fuzzValidEffectJSON, `"action": "send"`, `"action": ""`, 1)),
		[]byte(strings.Replace(fuzzValidEffectJSON, `"stream": {"id": "s1", "seq": 2, "final": true}`, `"stream": {"id": "s1", "seq": -1, "final": true}`, 1)),
		[]byte(`{"id":"x","dedup_key":"k","shard_key":"s","action":"send","chat":{"id":"c"},"message":{"segments":[{"type":"text","text":"\u0000\u202e"}]}}`),
		[]byte(`{"id":"x","dedup_key":"k","shard_key":"s","action":"react","chat":{"id":"c"},"message":{"reaction_remove":true}}`),
		[]byte(`{`),
		[]byte(`{"action":"send","action":"delete"}`),
		[]byte(`null`),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		var e Effect
		if err := jsonx.Unmarshal(data, &e); err != nil {
			return
		}
		if err := e.Validate(); err != nil {
			return
		}
		raw1, err := jsonx.Marshal(e)
		if err != nil {
			t.Fatalf("Marshal(valid effect): %v", err)
		}
		raw2, err := jsonx.Marshal(e)
		if err != nil {
			t.Fatalf("Marshal second time: %v", err)
		}
		if !bytes.Equal(raw1, raw2) {
			t.Fatalf("effect JSON encoding is not deterministic:\n%s\n%s", raw1, raw2)
		}
		var round Effect
		if err := jsonx.Unmarshal(raw1, &round); err != nil {
			t.Fatalf("round-trip Unmarshal: %v\n%s", err, raw1)
		}
		if err := round.Validate(); err != nil {
			t.Fatalf("round-tripped effect is invalid: %v", err)
		}
		if round.ID != e.ID || round.DedupKey != e.DedupKey || round.ShardKey != e.ShardKey ||
			round.Action != e.Action || round.Chat.ID != e.Chat.ID || round.Target != e.Target ||
			round.Message.MessageID != e.Message.MessageID ||
			round.Message.ReactionRemove != e.Message.ReactionRemove {
			t.Fatalf("effect wire round-trip mismatch:\n got=%+v\nwant=%+v", round, e)
		}
	})
}

func FuzzMessagePlainTextAndFallback(f *testing.F) {
	for _, seed := range []string{
		"",
		"plain text",
		"# 标题\n**正文** *em* `code` ~~del~~",
		"[文档](https://example.com/a/b)",
		"![图 #10px #10px](https://e/x.png)",
		"> 引用\n\n普通 a_b_c",
		"**unclosed *nested [link](url \"title\")",
		"<script>alert(1)</script>",
		"中文\u3000全角空格\r\n行尾",
		"\xff\xfe",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, md string) {
		if len(md) > 64<<10 {
			return
		}
		first := PlainTextFromMarkdown(md)
		second := PlainTextFromMarkdown(md)
		if first != second {
			t.Fatalf("PlainTextFromMarkdown not deterministic: %q vs %q", first, second)
		}
		original := Message{Markdown: md}
		got := original.WithTextFallback()
		if len(original.Segments) != 0 {
			t.Fatal("WithTextFallback mutated the original message")
		}
		if first == "" {
			if len(got.Segments) != 0 {
				t.Fatalf("empty fallback should not add segments: %+v", got.Segments)
			}
			return
		}
		if len(got.Segments) == 0 {
			t.Fatalf("WithTextFallback lost fallback text %q", first)
		}
		last := got.Segments[len(got.Segments)-1]
		if last.Type != event.SegmentText || last.Text != first {
			t.Fatalf("fallback segment = %+v, want text %q", last, first)
		}
	})
}
