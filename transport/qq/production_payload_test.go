package qq

import (
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// Payload shapes come from a production QQ official group log
// (logs/remilia.log): GROUP_AT_MESSAGE_CREATE with parallel_message /
// msg_elements / image attachments / ARK card.
func TestDecodeProductionShapedPayloads(t *testing.T) {
	a := parityQQAdapter()
	cases := []struct {
		name       string
		raw        string
		wantKind   event.Kind
		wantChat   string
		wantText   string
		wantImages int
	}{
		{
			name:     "GroupText",
			raw:      `{"id":"ev-1","op":0,"t":"GROUP_AT_MESSAGE_CREATE","d":{"id":"msg-1","content":" \u003c@123\u003e /ping","timestamp":"2026-11-19T15:46:43+08:00","author":{"id":"u1","user_openid":"u1","member_openid":"u1","username":"user","member_nickname":"nick","member_role":"member","bot":false},"group_id":"g1","group_openid":"g1","message_type":0}}`,
			wantKind: event.KindGroupMessage,
			wantChat: "g1",
			wantText: "/ping",
		},
		{
			name:       "GroupImageRef",
			raw:        `{"id":"ev-2","op":0,"t":"GROUP_AT_MESSAGE_CREATE","d":{"id":"msg-2","content":" \u003c@123\u003e 看图","timestamp":"2026-11-19T15:46:45+08:00","author":{"id":"u1","user_openid":"u1","member_openid":"u1","username":"user","member_nickname":"nick","member_role":"member","bot":false},"group_id":"g1","group_openid":"g1","message_scene":{"source":"default","ext":["ref_msg_idx=REFIDX_aaaa","msg_idx=REFIDX_bbbb"]},"message_type":103,"parallel_message":{"msg_nodes":[{"message_type":0,"content":"@bot [图片]看看这个"}]},"msg_elements":[{"msg_idx":"REFIDX_bbbb","message_type":103,"content":" 看图","attachments":[{"url":"https://multimedia.nt.qq.com.cn/download?fileid=abc","filename":"image.png","content_type":"image/png","content":""}]}],"union_group_openid":"g1"}}`,
			wantKind:   event.KindGroupMessage,
			wantChat:   "g1",
			wantText:   "看图",
			wantImages: 1,
		},
		{
			name:     "GroupArkCard",
			raw:      `{"id":"ev-3","op":0,"t":"GROUP_AT_MESSAGE_CREATE","d":{"id":"msg-3","content":"[卡片消息] 小程序\n摘要: [QQ小程序]战地小剧场","timestamp":"2026-11-19T15:46:45+08:00","author":{"id":"u1","user_openid":"u1","member_openid":"u1","username":"user","member_nickname":"nick","member_role":"member","bot":false},"group_id":"g1","group_openid":"g1","message_type":3,"ark_data":{"prompt":"[QQ小程序]战地小剧场","ark_type":"miniapp","ark_name":"小程序"}}}`,
			wantKind: event.KindGroupMessage,
			wantChat: "g1",
			wantText: "[卡片消息] 小程序\n摘要: [QQ小程序]战地小剧场",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ev, err := a.Decode(transport.Delivery{
				Receipt: transport.Receipt("r-" + c.name),
				Raw:     transport.RawEvent{Payload: []byte(c.raw)},
			})
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			if ev.Kind != c.wantKind || ev.Chat.ID != c.wantChat {
				t.Fatalf("kind/chat = %s/%s, want %s/%s", ev.Kind, ev.Chat.ID, c.wantKind, c.wantChat)
			}
			var text string
			images := 0
			for _, seg := range ev.Segments {
				if seg.Type == event.SegmentText {
					text += seg.Text
				}
				if seg.Type == event.SegmentImage {
					images++
				}
			}
			if text != c.wantText {
				t.Fatalf("text = %q, want %q (segments=%+v)", text, c.wantText, ev.Segments)
			}
			if images != c.wantImages {
				t.Fatalf("images = %d, want %d (segments=%+v)", images, c.wantImages, ev.Segments)
			}
		})
	}
}
