package qq

import (
	"reflect"
	"strings"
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
		// #879：内联 QQ 系统表情标记（合法与畸形）。
		[]byte(`{"op":0,"id":"evt12","t":"GROUP_AT_MESSAGE_CREATE","d":{"id":"m-face","group_openid":"g1","content":"<faceType=1,faceId=\"178\",ext=\"eyJ0ZXh0Ijoi5pac55y856yRIn0=\">😴<faceType=1,faceId=\"9\",ext=\"%%%\">","author":{"member_openid":"u1"}}}`),
		// #882：102 直发合并转发与 103 引用合并转发。
		[]byte(`{"op":0,"id":"evt13","t":"GROUP_MESSAGE_CREATE","d":{"id":"m-102","group_openid":"g1","message_type":102,"content":"[群聊的聊天记录]\n=== 消息 1 ===\n[消息内容] /cmd\n[发送者] A\n[附件1] 类型:图片 文件名:a.png 尺寸:10x20 大小:1KB URL:https://e/a.png","author":{"member_openid":"u1"}}}`),
		[]byte(`{"op":0,"id":"evt14","t":"C2C_MESSAGE_CREATE","d":{"id":"m-103","message_type":103,"content":"看","message_scene":{"ext":["ref_msg_idx=REF"]},"msg_elements":[{"content":"[记录]\n=== 消息 1 ===\n[消息内容] hi\n[发送者] A"}],"parallel_message":{"msg_nodes":[{"message_type":0,"content":"[聊天记录]"}]},"author":{"user_openid":"u1"}}}`),
		[]byte(`{"op":0,"id":"evt15","t":"C2C_MESSAGE_CREATE","d":{"id":"m-file-video","message_type":0,"content":"","attachments":[{"content_type":"file","filename":"clip.mp4","url":"https://e/v.mp4","size":10}],"author":{"user_openid":"u1"}}}`),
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
		// #879：内联 face 标记（合法、空 ext、畸形/未闭合、超深嵌套）。
		`<faceType=1,faceId="178",ext="eyJ0ZXh0Ijoi5pac55y856yRIn0=">😴`,
		`a <faceType=1,faceId="9",ext=""> b <faceType=2,faceId="",ext="%%%"> c`,
		`<faceType=1,faceId="9",ext="bnVsbA==">`,
		`<faceType=1,faceId="9",ext="`,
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

// FuzzQQForwardRecord882 针对合并转发扁平文本解析（#882）：确定性、无 panic、
// 嵌套深度有界；任意文本解析失败时调用方走普通文本兜底。
func FuzzQQForwardRecord882(f *testing.F) {
	for _, seed := range []string{
		"",
		"plain text",
		"=== 消息 1 ===",
		"[标题]\n=== 消息 1 ===\n[消息内容] hi\n[发送者] A\n",
		"[标题]\n=== 消息 1 ===\n[发送者] A\n[附件1] 类型:图片 文件名:a.png 尺寸:600x503 大小:30.8KB URL:https://e/a.png",
		"=== 消息 1 ===\n[消息内容] [标题]\n[消息类型] 引用消息\n[关联消息]\n--- 第1条 ---\n    [消息内容] hi\n    [发送者] A",
		"=== 消息 1 ===\n[关联消息]\n--- 第1条 ---\n    [关联消息]\n    --- 第1条 ---\n        [消息内容] deep\n",
		"[标题]\r\n=== 消息 1 ===\r\n[消息内容] crlf\r\n[发送者] A",
		strings.Repeat("    ", 200) + "--- 第1条 ---",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, content string) {
		if len(content) > 64<<10 {
			return
		}
		rec1, ok1 := parseForwardRecord(content)
		rec2, ok2 := parseForwardRecord(content)
		if ok1 != ok2 || (ok1 && !reflect.DeepEqual(rec1, rec2)) {
			t.Fatalf("parseForwardRecord not deterministic for %q: %+v/%v vs %+v/%v", content, rec1, ok1, rec2, ok2)
		}
		if !ok1 {
			return
		}
		var walk func(nodes []event.ForwardNode, depth int)
		walk = func(nodes []event.ForwardNode, depth int) {
			if depth > maxForwardRecordDepth+1 {
				t.Fatalf("forward record nesting unbounded: depth=%d content=%q", depth, content)
			}
			for _, n := range nodes {
				walk(n.Related, depth+1)
			}
		}
		walk(rec1.Nodes, 0)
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
