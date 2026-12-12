package effect

import (
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func TestMessageMarkdownARKRoundTrip(t *testing.T) {
	msg := Message{
		Markdown: "# 标题\n**正文**",
		ARK: &ARKCard{
			TemplateID: 23,
			Fields: []ARKField{
				{Key: "title", Value: "T"},
				{Key: "list", Objects: []ARKObject{{Fields: []ARKField{{Key: "text", Value: "a"}}}}},
			},
		},
		ReactionRemove: true,
	}
	raw, err := jsonx.Marshal(msg)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	for _, want := range []string{`"markdown"`, `"ark"`, `"template_id":23`, `"reaction_remove":true`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("payload = %s, want %s", raw, want)
		}
	}
	var out Message
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if out.Markdown != msg.Markdown || out.ARK == nil || out.ARK.TemplateID != 23 ||
		len(out.ARK.Fields) != 2 || len(out.ARK.Fields[1].Objects) != 1 ||
		out.ARK.Fields[1].Objects[0].Fields[0].Value != "a" || !out.ReactionRemove {
		t.Fatalf("round trip = %+v", out)
	}
	if raw, err := jsonx.Marshal(Message{}); err != nil || strings.Contains(string(raw), `"markdown"`) || strings.Contains(string(raw), `"ark"`) {
		t.Fatalf("empty rich fields should be omitted: %s %v", raw, err)
	}
}

func TestPlainTextFromMarkdown(t *testing.T) {
	cases := map[string]string{
		"# 标题\n正文":                          "标题\n正文",
		"**bold** *em* `code` ~~del~~":      "bold em code del",
		"[文档](https://example.com/a/b)":     "文档 (https://example.com/a/b)",
		"![图 #10px #10px](https://e/x.png)": "图 #10px #10px (https://e/x.png)",
		"> 引用\n\n普通":                        "引用\n\n普通",
		"路径 a_b_c 保持不变":                     "路径 a_b_c 保持不变",
	}
	for input, want := range cases {
		if got := PlainTextFromMarkdown(input); got != want {
			t.Errorf("PlainTextFromMarkdown(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestMessageWithTextFallback(t *testing.T) {
	msg := Message{Markdown: "# 标题\n**正文**"}
	got := msg.WithTextFallback()
	if len(msg.Segments) != 0 {
		t.Fatal("WithTextFallback mutated the original message")
	}
	if len(got.Segments) != 1 || got.Segments[0].Type != event.SegmentText || got.Segments[0].Text != "标题\n正文" {
		t.Fatalf("fallback segments = %+v", got.Segments)
	}
	// 已有文本段时不再追加，避免正文重复。
	explicit := Message{Markdown: "# 标题", Segments: []event.Segment{{Type: event.SegmentText, Text: "调用方正文"}}}
	if out := explicit.WithTextFallback(); len(out.Segments) != 1 || out.Segments[0].Text != "调用方正文" {
		t.Fatalf("explicit segments = %+v", out.Segments)
	}
	// 只有 ARK 时也要给不支持 ARK 的平台留下可读文本。
	arkOnly := Message{ARK: &ARKCard{Fields: []ARKField{{Key: "title", Value: "标题"}}}}
	if out := arkOnly.WithTextFallback(); len(out.Segments) != 1 || out.Segments[0].Text != "title: 标题" {
		t.Fatalf("ark fallback segments = %+v", out.Segments)
	}
}

func TestMessageAdvancedContentRoundTrip(t *testing.T) {
	msg := Message{
		Buttons: []Button{
			{ID: "b1", Label: "one", Style: ButtonPrimary},
			{Label: "link", URL: "https://example.com", Style: ButtonLink, Row: 1},
		},
		Embeds: []Embed{{
			Title: "t", Description: "d", Color: 0x5865F2,
			Fields:    []EmbedField{{Name: "a", Value: "b", Inline: true}},
			Timestamp: time.Unix(1700000000, 0).UTC(),
		}},
		Ephemeral: true,
	}
	raw, err := jsonx.Marshal(msg)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var out Message
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if !out.Ephemeral || len(out.Buttons) != 2 || out.Buttons[1].URL != "https://example.com" || len(out.Embeds) != 1 || out.Embeds[0].Color != 0x5865F2 {
		t.Fatalf("out = %+v", out)
	}
}
