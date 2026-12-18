package satori

import (
	"reflect"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newFuzzSatoriAdapter(t *testing.T) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "satori", Account: "1"},
		ServerURL: "http://127.0.0.1:5140",
		Mode:      "ws",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func FuzzSatoriDecodeWire(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte(`{"sn":11,"type":"message-created","timestamp":1700000000,"message":{"id":"m1","content":"<at id=\"10001\"/> hello <img src=\"https://example.com/a.png\"/>","channel":{"id":"c1","type":0,"name":"general"},"guild":{"id":"g1","name":"G"},"user":{"id":"u1","name":"alice"}}}`),
		[]byte(`{"sn":12,"type":"message-created","timestamp":1700000000,"message":{"id":"m2","content":"<at id=\"all\"/><at type=\"all\"/><quote id=\"m1\"/><a href=\"https://e\">link text</a>","channel":{"id":"c2","type":1},"user":{"id":"u1","nick":"alice"}}}`),
		[]byte(`{"sn":13,"type":"message-updated","timestamp":0,"message":{"id":"m2","content":"<b>edited</b> <br/> <sharp name=\"x\"/> <emoji id=\"1\"/>","channel":{"id":"c2","type":0}}}`),
		[]byte(`{"sn":14,"type":"interaction/button","timestamp":1700000000,"button":{"id":"btn1"},"message":{"id":"m3","content":"<at id=\"10001\"/>","channel":{"id":"c1","type":0},"user":{"id":"u1"}}}`),
		[]byte(`{"sn":15,"type":"reaction-removed","timestamp":1700000000,"user":{"id":"u1"},"emoji":{"id":"e1","name":"smile"},"message":{"id":"m1"},"login":{"user":{"id":"10001"}}}`),
		[]byte(`{"sn":16,"type":"guild-member-updated","timestamp":1700000000,"guild":{"id":"g1"},"member":{"user":{"id":"u2"}},"operator":{"id":"u1"},"referrer":{"x":1}}`),
		[]byte(`{"sn":0,"type":"unknown","timestamp":0}`),
		[]byte(`{"sn":17,"type":"message-created","message":{"id":"m4","content":"<a href=\"x\">nested <a href=\"y\">deep</a> tail</a>"}}`),
		[]byte(`{"sn":18,"type":"message-created","message":{"id":"m5","content":"unclosed <a href=\"x\">text <at id=\"1"}}`),
		[]byte(`{}`),
		[]byte(`null`),
		[]byte(`{`),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		a := newFuzzSatoriAdapter(t)
		ev, err := a.Decode(transport.Delivery{
			Receipt: "fuzz-receipt",
			Raw:     transport.RawEvent{Payload: data},
		})
		if err != nil {
			return
		}
		if err := ev.Validate(); err != nil {
			t.Fatalf("Decode accepted payload but produced invalid event: %v\npayload=%s", err, data)
		}
		if ev.Schema != event.SchemaVersion || ev.Platform != "satori" || ev.DedupKey != "fuzz-receipt" {
			t.Fatalf("unexpected event identity: %+v", ev)
		}
	})
}

func FuzzSatoriContentParser(f *testing.F) {
	for _, seed := range []string{
		"",
		"plain text",
		`<at id="10001"/> hello`,
		`<at id="all"/> <at type="all"/>`,
		`<quote id="m1"/> reply <img src="https://e/a.png" alt="x"/>`,
		`<audio src="a"/><video src="v"/><file src="f" name="a.txt"/>`,
		`<emoji id="1"/><face name="smile"/>`,
		`<b>bold</b> <i>italic</i> <code>c</code> <p>p</p>`,
		`<a href="https://e/x">link &amp; text</a>`,
		`<a href="https://e/x"/>`,
		`<a href="x">outer <a href="y">inner</a> tail</a> after`,
		`<sharp name="hash"/> <br/> line2`,
		`<a href="x">unterminated <at id="1`,
		`<at id="1" name="a&quot;b" type="all"/>`,
		`<unknown attr="v">text</unknown>`,
		`<a href="x"><a href="y"></a></a>`,
		"\x00\xff<b>\u202e</b>",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, content string) {
		if len(content) > 64<<10 {
			return
		}
		first := parseContent(content)
		second := parseContent(content)
		if !reflect.DeepEqual(first, second) {
			t.Fatalf("parseContent not deterministic for %q: %+v vs %+v", content, first, second)
		}
		for _, seg := range first {
			if seg.Type == event.SegmentText && seg.Text == "" {
				t.Fatalf("parseContent produced empty text segment for %q: %+v", content, first)
			}
		}
	})
}
