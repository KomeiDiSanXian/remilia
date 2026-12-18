package milky

import (
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

// TestMilkyGroupNoticeChatAndSenderIdentity 回归 #374：群成员/管理/禁言/撤回
// 通知必须携带真实 group_id 或 peer_id、IsGroup=true，并填入可用的成员/操作者；
// 不能退回合成的 milky/<event_type> 会话或空 sender。
func TestMilkyGroupNoticeChatAndSenderIdentity(t *testing.T) {
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "milky", Account: "1"},
		BaseURL: "http://127.0.0.1:1",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	cases := []struct {
		name     string
		payload  string
		wantKind event.Kind
		wantChat string
		wantFrom string
	}{
		{
			name:     "group_member_increase",
			payload:  `{"event_type":"group_member_increase","time":1700000000,"data":{"group_id":20002,"user_id":30003,"operator_id":90001}}`,
			wantKind: event.KindMemberJoin,
			wantChat: "20002",
			wantFrom: "30003",
		},
		{
			name:     "group_admin_change",
			payload:  `{"event_type":"group_admin_change","time":1700000000,"data":{"group_id":20002,"user_id":30003,"operator_id":90001}}`,
			wantKind: event.KindMemberUpdate,
			wantChat: "20002",
			wantFrom: "30003",
		},
		{
			name:     "group_mute",
			payload:  `{"event_type":"group_mute","time":1700000000,"data":{"group_id":20002,"user_id":30003,"operator_id":90001}}`,
			wantKind: event.KindMemberUpdate,
			wantChat: "20002",
			wantFrom: "30003",
		},
		{
			name:     "group_mute_operator_only",
			payload:  `{"event_type":"group_mute","time":1700000000,"data":{"group_id":20002,"operator_id":90001}}`,
			wantKind: event.KindMemberUpdate,
			wantChat: "20002",
			wantFrom: "90001",
		},
		{
			name:     "message_recall",
			payload:  `{"event_type":"message_recall","time":1700000000,"data":{"message_scene":"group","peer_id":20002,"message_seq":111,"sender_id":30003,"operator_id":90001}}`,
			wantKind: event.KindMessageDelete,
			wantChat: "20002",
			wantFrom: "30003",
		},
		{
			name:     "message_recall_group_id",
			payload:  `{"event_type":"message_recall","time":1700000000,"data":{"group_id":20002,"message_seq":222,"sender_id":30003}}`,
			wantKind: event.KindMessageDelete,
			wantChat: "20002",
			wantFrom: "30003",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, err := a.parseDelivery([]byte(tc.payload))
			if err != nil {
				t.Fatalf("parseDelivery: %v", err)
			}
			ev, err := a.Decode(d)
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			if ev.Kind != tc.wantKind {
				t.Fatalf("kind = %q, want %q", ev.Kind, tc.wantKind)
			}
			if ev.Chat.ID != tc.wantChat || ev.Chat.ID == "milky/"+string(ev.Kind) {
				t.Fatalf("chat = %+v, want real group %q", ev.Chat, tc.wantChat)
			}
			if !ev.Chat.IsGroup || ev.Chat.IsDM {
				t.Fatalf("chat flags = %+v, want IsGroup=true IsDM=false", ev.Chat)
			}
			if ev.Sender.ID != tc.wantFrom {
				t.Fatalf("sender.ID = %q, want %q", ev.Sender.ID, tc.wantFrom)
			}
		})
	}

	// 相同载荷重投仍得到同一 receipt/native ID，避免 #273 去重语义回退。
	payload := []byte(`{"event_type":"group_member_increase","time":1700000000,"data":{"group_id":20002,"user_id":30003,"operator_id":90001}}`)
	d1, err := a.parseDelivery(payload)
	if err != nil {
		t.Fatalf("parseDelivery 1: %v", err)
	}
	d2, err := a.parseDelivery(payload)
	if err != nil {
		t.Fatalf("parseDelivery 2: %v", err)
	}
	ev1, err := a.Decode(d1)
	if err != nil {
		t.Fatalf("Decode 1: %v", err)
	}
	if d1.Receipt != d2.Receipt || ev1.NativeID == "" {
		t.Fatalf("receipt/native changed: %q %q native=%q", d1.Receipt, d2.Receipt, ev1.NativeID)
	}
}
