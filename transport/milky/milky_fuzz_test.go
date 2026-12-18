package milky

import (
	"bytes"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func FuzzMilkyDecodeWire(f *testing.F) {
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "milky", Account: "bot"},
	})
	if err != nil {
		f.Fatalf("New: %v", err)
	}
	for _, seed := range [][]byte{
		[]byte(`{"event_type":"message_receive","time":1700000000,"self_id":10001,"data":{"message_scene":"group","peer_id":20002,"message_seq":42,"sender_id":30003,"time":1700000000,"segments":[{"type":"text","data":{"text":"hello "}},{"type":"mention","data":{"user_id":10001,"name":"bot"}},{"type":"mention_all","data":{}},{"type":"image","data":{"temp_url":"https://e/a.png"}},{"type":"reply","data":{"message_seq":41}},{"type":"face","data":{"face_id":"123"}},{"type":"file","data":{"file_name":"a.txt","file_size":10,"resource_id":"r1"}}],"group":{"group_name":"G"},"group_member":{"nickname":"alice","card":"card","role":"admin"}}}`),
		[]byte(`{"event_type":"message_receive","time":1700000000,"self_id":10001,"data":{"message_scene":"friend","peer_id":30003,"message_seq":7,"sender_id":30003,"segments":[{"type":"text","data":{"text":"hi"}}]}}`),
		[]byte(`{"event_type":"message_recall","time":1700000000,"data":{"peer_id":20002,"message_seq":42,"operator_id":30003}}`),
		[]byte(`{"event_type":"group_member_increase","time":1700000000,"data":{"group_id":20002,"user_id":30003}}`),
		[]byte(`{"event_type":"group_mute","time":1700000000,"data":{"group_id":20002,"operator_id":40004}}`),
		[]byte(`{"event_type":"friend_request","time":1700000000,"data":{"peer_id":30003,"request_id":"req1","flag":"f"}}`),
		[]byte(`{"event_type":"bot_offline","time":0,"data":{}}`),
		[]byte(`{"event_type":"unknown","time":0,"data":null}`),
		[]byte(`{"event_type":"message_receive","time":1700000000,"data":{"segments":"not-array"}}`),
		[]byte(`{"event_type":"message_receive","time":1700000000,"data":{}}`),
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
		if ev.Schema != event.SchemaVersion || ev.Platform != "milky" || ev.DedupKey != "fuzz-receipt" || ev.NativeID == "" {
			t.Fatalf("unexpected event identity: %+v", ev)
		}
		if d, err := a.parseDelivery(data); err == nil {
			if d.Receipt == "" {
				t.Fatalf("parseDelivery returned empty receipt for %s", data)
			}
			if !bytes.Equal(d.Raw.Payload, data) {
				t.Fatalf("parseDelivery mutated payload: got %q want %q", d.Raw.Payload, data)
			}
		}
	})
}
