package effect

import (
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// #867：MarkdownTemplate/MarkdownParam 模型 JSON 往返与字段序保留。
func TestEffectMarkdownTemplate867(t *testing.T) {
	msg := Message{
		MarkdownTemplate: &MarkdownTemplate{
			ID: "tpl-867",
			Params: []MarkdownParam{
				{Key: "title", Values: []string{"标题"}},
				{Key: "items", Values: []string{"a", "b"}},
			},
		},
	}
	raw, err := jsonx.Marshal(msg)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"markdown_template"`) || strings.Contains(string(raw), `"markdown"`) {
		t.Fatalf("message JSON = %s", raw)
	}
	var got Message
	if err := jsonx.Unmarshal(raw, &got); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if got.MarkdownTemplate == nil || got.MarkdownTemplate.ID != "tpl-867" ||
		len(got.MarkdownTemplate.Params) != 2 {
		t.Fatalf("roundtrip template = %+v", got.MarkdownTemplate)
	}
	if got.MarkdownTemplate.Params[0].Key != "title" || len(got.MarkdownTemplate.Params[0].Values) != 1 ||
		got.MarkdownTemplate.Params[0].Values[0] != "标题" {
		t.Fatalf("roundtrip param[0] = %+v", got.MarkdownTemplate.Params[0])
	}
	if got.MarkdownTemplate.Params[1].Key != "items" || len(got.MarkdownTemplate.Params[1].Values) != 2 {
		t.Fatalf("roundtrip param[1] = %+v", got.MarkdownTemplate.Params[1])
	}

	empty, err := jsonx.Marshal(Message{MarkdownTemplate: &MarkdownTemplate{ID: "tpl-empty"}})
	if err != nil {
		t.Fatalf("Marshal empty params: %v", err)
	}
	if strings.Contains(string(empty), `"params"`) {
		t.Fatalf("empty params should be omitted: %s", empty)
	}
}
