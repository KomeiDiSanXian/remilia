package onebot

import (
	"reflect"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const fuzzOneBotGroupEvent = `{
  "post_type":"message",
  "message_type":"group",
  "sub_type":"normal",
  "time":1700000000,
  "self_id":10001,
  "message_id":42,
  "group_id":20002,
  "user_id":30003,
  "raw_message":"hello [CQ:at,qq=10001]",
  "message":[
    {"type":"text","data":{"text":"hello "}},
    {"type":"at","data":{"qq":"10001"}},
    {"type":"image","data":{"url":"https://example.com/a.png"}},
    {"type":"reply","data":{"id":"41"}}
  ],
  "sender":{"user_id":30003,"nickname":"alice","card":"alice-card","role":"admin"}
}`

func FuzzOneBotDecodeWire(f *testing.F) {
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "10001"},
		Mode:       "reverse",
		ListenAddr: "127.0.0.1:0",
		Path:       "/",
	})
	if err != nil {
		f.Fatalf("New: %v", err)
	}
	for _, seed := range [][]byte{
		[]byte(fuzzOneBotGroupEvent),
		[]byte(`{
		  "post_type":"message","message_type":"group","sub_type":"normal",
		  "time":1700000000,"self_id":10001,"message_id":44,"group_id":20002,"user_id":30003,
		  "raw_message":"[CQ:at,qq=10001] /ping","message":"[CQ:at,qq=10001] /ping",
		  "sender":{"user_id":30003,"nickname":"alice","role":"member"}
		}`),
		[]byte(`{"post_type":"message","message_type":"private","time":1700000000,"message_id":2,"user_id":3,"message":[{"type":"text","data":{"text":"hi"}}],"sender":{"user_id":3,"nickname":"bob"}}`),
		[]byte(`{"post_type":"notice","notice_type":"group_recall","sub_type":"","time":1700000000,"group_id":20002,"user_id":30003,"message_id":42,"operator_id":40004}`),
		[]byte(`{"post_type":"request","request_type":"friend","sub_type":"add","time":1700000000,"user_id":30003,"flag":"flag-1"}`),
		[]byte(`{"post_type":"message","message_type":"group","message_id":0}`),
		[]byte(`{"post_type":"message","message_type":"group","message_id":1,"group_id":0}`),
		[]byte(`{"post_type":"notice","notice_type":"unknown","time":0,"group_id":0,"user_id":0}`),
		[]byte(`{"post_type":"meta_event"}`),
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
		d := transport.Delivery{
			Receipt: "fuzz-receipt",
			Raw:     transport.RawEvent{Payload: data},
		}
		ev, err := a.Decode(d)
		if err != nil {
			return
		}
		if err := ev.Validate(); err != nil {
			t.Fatalf("Decode accepted payload but produced invalid event: %v\npayload=%s", err, data)
		}
		if ev.Schema != event.SchemaVersion || ev.Platform != "onebot" || ev.DedupKey != "fuzz-receipt" {
			t.Fatalf("unexpected event identity: %+v", ev)
		}
	})
}

func FuzzOneBotCQCodeParser(f *testing.F) {
	for _, seed := range []string{
		"",
		"plain text",
		"hello [CQ:at,qq=10001] world",
		"[CQ:at,qq=all] hi",
		"[CQ:reply,id=41][CQ:image,file=a.png,url=https://example.com/a.png]",
		"[CQ:face,id=123][CQ:record,url=https://e/a.amr][CQ:video,file=v.mp4][CQ:file,name=a.txt,file=url]",
		"[CQ:forward,id=fw1,name=chat]",
		"[CQ:text,text=hello&#91;&#93;&#44;&amp;]",
		"[CQ:unknown,key=value]",
		"[CQ:at,qq=10001",
		"[[CQ:at,qq=10001]]",
		"[CQ:,=]",
		"[CQ:at,qq=1,qq=2]",
		"\x00\xff[CQ:at,qq=\xff]",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, text string) {
		if len(text) > 64<<10 {
			return
		}
		first := parseCQCode(text)
		second := parseCQCode(text)
		if !reflect.DeepEqual(first, second) {
			t.Fatalf("parseCQCode not deterministic for %q: %+v vs %+v", text, first, second)
		}
	})
}

func FuzzOneBotForwardDecode(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte(`{"message":[{"type":"node","data":{"user_id":10001,"nickname":"alice","content":[{"type":"text","data":{"text":"hi"}}]}}]}`),
		[]byte(`{"messages":[{"type":"node","data":{"user_id":"10001","name":"alice","content":[{"type":"text","data":{"text":"hi"}}]}}]}`),
		[]byte(`[{"type":"node","data":{"user_id":10001,"nickname":"alice","content":[{"type":"text","data":{"text":"hi"}}]}}]`),
		[]byte(`[{"content":[{"type":"text","data":{"text":"hi"}}],"sender":{"user_id":10001,"nickname":"alice"},"time":1700000000}]`),
		[]byte(`[{"type":"node","data":{"user_id":10001,"nickname":"alice","content":"[CQ:at,qq=10001] hello"}}]`),
		[]byte(`[{"type":"node","data":{"user_id":10001,"nickname":"alice","content":{"type":"text","data":{"text":"single"}}}}]`),
		[]byte(`[]`),
		[]byte(`null`),
		[]byte(`{"message":[]}`),
		[]byte(`{`),
		[]byte(`[{"type":"node","data":{"content":[{"type":"unknown","data":{}}]}}]`),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		nodes, err := decodeForwardNodes(jsonx.RawMessage(data))
		if err != nil {
			return
		}
		for i, node := range nodes {
			if len(node.Segments) == 0 {
				t.Fatalf("forward node[%d] accepted with no segments: %+v", i, node)
			}
		}
		again, err2 := decodeForwardNodes(jsonx.RawMessage(data))
		if (err == nil) != (err2 == nil) || !reflect.DeepEqual(nodes, again) {
			t.Fatalf("decodeForwardNodes not deterministic: %+v/%v vs %+v/%v", nodes, err, again, err2)
		}
	})
}
