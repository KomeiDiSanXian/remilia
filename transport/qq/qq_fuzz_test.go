package qq

import (
	"reflect"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newFuzzQQAdapter(t *testing.T) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "qq", Account: "app"},
		AppID:     "10001",
		AppSecret: "fuzz-secret",
		Mode:      "ws",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func FuzzQQDecodeWire(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte(`{"op":0,"id":"evt1","t":"GROUP_AT_MESSAGE_CREATE","d":{"id":"m1","group_openid":"g1","content":"<@!bot> /help","timestamp":"2026-01-02T03:04:05Z","author":{"member_openid":"u1","username":"alice","member_role":"admin"}}}`),
		[]byte(`{"op":0,"id":"evt2","t":"C2C_MESSAGE_CREATE","d":{"id":"m2","content":"hello","timestamp":1700000000,"author":{"user_openid":"u1","username":"alice"}}}`),
		[]byte(`{"op":0,"id":"evt3","t":"GROUP_MESSAGE_CREATE","d":{"id":"m3","group_openid":"g1","content":"hi","timestamp":"2026-01-02T03:04:05+08:00","msg_elements":[{"msg_idx":"1","content":"current","attachments":[{"content_type":"image/png","url":"https://e/a.png","filename":"a.png"}]},{"msg_idx":"2","content":"quoted","attachments":[{"content_type":"image/png","url":"https://e/b.png","filename":"b.png"}]}],"message_scene":{"ext":["msg_idx=1","ref_msg_idx=2"]}}}`),
		[]byte(`{"op":0,"id":"evt4","t":"INTERACTION_CREATE","d":{"id":"i1","channel_id":"c1","group_openid":"g1","type":11,"data":{"type":11,"resolved":{"button_data":"/btn","button_id":"b1","message_id":"m1","user_id":"u1"}}}}`),
		[]byte(`{"op":0,"id":"evt5","t":"MESSAGE_REACTION_ADD","d":{"id":"m1","channel_id":"c1","user_id":"u1","emoji_id":"123","emoji_name":"smile","type":1}}`),
		[]byte(`{"op":0,"id":"evt6","t":"GROUP_MEMBER_ADD","d":{"group_openid":"g1","member_openid":"u2","timestamp":1700000000123}}`),
		[]byte(`{"op":0,"id":"evt7","t":"FRIEND_ADD","d":{"openid":"u1","timestamp":"invalid"}}`),
		[]byte(`{"op":0,"id":"evt8","t":"C2C_MSG_REJECT","d":{"openid":"u1"}}`),
		[]byte(`{"op":0,"id":"evt9","t":"UNKNOWN","d":{}}`),
		[]byte(`{"op":0,"t":"GROUP_AT_MESSAGE_CREATE","d":{"content":"no ids"}}`),
		[]byte(`{"op":0,"id":"evt10","t":"GROUP_AT_MESSAGE_CREATE","d":{"content":"<@!","timestamp":null}}`),
		[]byte(`{"op":0,"id":"evt11","t":"GROUP_AT_MESSAGE_CREATE","d":{"content":"<@!> <@u2>","author":{"member_role":"owner"}}}`),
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
		a := newFuzzQQAdapter(t)
		for _, d := range []transport.Delivery{
			{Receipt: "fuzz-receipt", Raw: transport.RawEvent{Payload: data}},
			{Receipt: "fuzz-receipt", Raw: transport.RawEvent{Payload: data, Headers: map[string]string{"t": "C2C_MESSAGE_CREATE", "id": "outer-event"}}},
		} {
			ev, err := a.Decode(d)
			if err != nil {
				continue
			}
			if err := ev.Validate(); err != nil {
				t.Fatalf("Decode accepted payload but produced invalid event: %v\npayload=%s headers=%v", err, data, d.Raw.Headers)
			}
			if ev.Schema != event.SchemaVersion || ev.Platform != "qq" || ev.DedupKey != "fuzz-receipt" {
				t.Fatalf("unexpected event identity: %+v", ev)
			}
		}
		if parsed, err := a.parseDelivery(envelope{Op: 0, T: "C2C_MESSAGE_CREATE", ID: "outer", D: jsonx.RawMessage(data)}); err != nil {
			if parsed.Receipt != "" {
				t.Fatalf("parseDelivery returned receipt with error %v: %+v", err, parsed)
			}
		}
	})
}

func FuzzQQMentionsAndContent(f *testing.F) {
	for _, seed := range []string{
		"",
		"plain text",
		"<@!u1> /help",
		"hello <@u2> and <@!u3>!",
		"<@!> <@u1><@u1>",
		"<@u1",
		"<@!",
		"<@>",
		"<@u1>   <@u2>   ",
		"prefix\n<@u1>\tmulti space",
		"\x00<@\xff>",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, content string) {
		if len(content) > 64<<10 {
			return
		}
		mentions := parseQQMentions(content)
		if again := parseQQMentions(content); !reflect.DeepEqual(mentions, again) {
			t.Fatalf("parseQQMentions not deterministic for %q: %+v vs %+v", content, mentions, again)
		}
		lastEnd := 0
		for i, m := range mentions {
			if m.userID == "" {
				t.Fatalf("mention[%d] has empty user id: %+v", i, m)
			}
			if m.start < lastEnd || m.end <= m.start || m.end > len(content) {
				t.Fatalf("mention[%d] has invalid bounds [%d,%d) in %q", i, m.start, m.end, content)
			}
			lastEnd = m.end
		}
		segs := qqContentSegments(content, mentions)
		if again := qqContentSegments(content, mentions); !reflect.DeepEqual(segs, again) {
			t.Fatalf("qqContentSegments not deterministic for %q: %+v vs %+v", content, segs, again)
		}
		mentionSegs := 0
		for _, seg := range segs {
			if seg.Type == event.SegmentText && seg.Text == "" {
				t.Fatalf("qqContentSegments produced empty text segment: %+v", segs)
			}
			if seg.Type == event.SegmentMention {
				mentionSegs++
			}
		}
		if mentionSegs != len(mentions) {
			t.Fatalf("mention segments = %d, want %d (segments=%+v)", mentionSegs, len(mentions), segs)
		}
	})
}

func FuzzQQTimestampParsing(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte(`1700000000`),
		[]byte(`1700000000123`),
		[]byte(`"2026-01-02T03:04:05Z"`),
		[]byte(`"2026-01-02T03:04:05+08:00"`),
		[]byte(`"1700000000"`),
		[]byte(`1.5`),
		[]byte(`0`),
		[]byte(`-1`),
		[]byte(`null`),
		[]byte(`""`),
		[]byte(`"invalid"`),
		[]byte(`{"a":1}`),
		[]byte(`[1]`),
		[]byte(`{`),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		raw := jsonx.RawMessage(data)
		ts, ok := parseQQTimestamp(raw)
		ts2, ok2 := parseQQTimestamp(raw)
		if ok != ok2 || (ok && !ts.Equal(ts2)) {
			t.Fatalf("parseQQTimestamp not deterministic for %s: %v/%v vs %v/%v", data, ts, ok, ts2, ok2)
		}
		if ok && ts.IsZero() {
			t.Fatalf("parseQQTimestamp accepted %s but produced zero time", data)
		}
		sec1 := parseSeconds(raw)
		sec2 := parseSeconds(raw)
		if sec1 != sec2 {
			t.Fatalf("parseSeconds not deterministic: %d vs %d", sec1, sec2)
		}
	})
}
