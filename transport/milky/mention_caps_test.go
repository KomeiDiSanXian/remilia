package milky

import (
	"fmt"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// TestMilkyMentionSelfIDSetsDirectedAtBot 回归 #268：机器人 ID 必须取自事件的
// self_id。旧实现用 peer_id（群号）或昵称 "bot" 判断，群号相同或昵称为 bot
// 的普通用户会被误判成机器人；同时 mention 段必须回填 Caps.Mentions。
func TestMilkyMentionSelfIDSetsDirectedAtBot(t *testing.T) {
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "milky", Account: "10001"},
		BaseURL: "http://127.0.0.1:1",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	decode := func(selfID int64, segments string) event.Event {
		t.Helper()
		payload := fmt.Sprintf(`{"event_type":"message_receive","time":1700000000,"self_id":%d,"data":{"message_scene":"group","peer_id":20002,"message_seq":43,"sender_id":30003,"segments":[%s]}}`, selfID, segments)
		ev, err := a.Decode(transport.Delivery{Receipt: "r", Raw: transport.RawEvent{Payload: []byte(payload)}})
		if err != nil {
			t.Fatalf("Decode: %v", err)
		}
		return ev
	}

	// @ 机器人：directed 为真，mention 带 IsSelf。
	selfMention := `{"type":"text","data":{"text":"/mute "}},{"type":"mention","data":{"user_id":10001,"name":"Remilia"}}`
	ev := decode(10001, selfMention)
	if !ev.Caps.MentionAware || !ev.Caps.DirectedAtBot {
		t.Fatalf("caps = %+v, want mention-aware and directed", ev.Caps)
	}
	if len(ev.Caps.Mentions) != 1 {
		t.Fatalf("mentions = %+v", ev.Caps.Mentions)
	}
	got := ev.Caps.Mentions[0]
	if got.ID != "10001" || got.DisplayName != "Remilia" || !got.IsSelf {
		t.Fatalf("mention = %+v, want 10001/Remilia/IsSelf", got)
	}

	// user_id 恰好等于群号且昵称为 bot 的普通用户不能被当成机器人。
	notSelf := decode(99999, `{"type":"mention","data":{"user_id":20002,"name":"bot"}}`)
	if !notSelf.Caps.MentionAware || notSelf.Caps.DirectedAtBot {
		t.Fatalf("caps = %+v, want mention-aware but not directed", notSelf.Caps)
	}
	if len(notSelf.Caps.Mentions) != 1 || notSelf.Caps.Mentions[0].IsSelf {
		t.Fatalf("mentions = %+v", notSelf.Caps.Mentions)
	}

	// @全体不是对机器人的定向 mention，也不应进入 Mentions。
	all := decode(10001, `{"type":"mention_all","data":{}}`)
	if all.Caps.DirectedAtBot || len(all.Caps.Mentions) != 0 {
		t.Fatalf("mention_all caps = %+v", all.Caps)
	}
}
