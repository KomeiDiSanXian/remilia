package satori

import (
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// TestSatoriMentionCaps 回归 #268：<at> 段必须回填 Caps.Mentions/MentionAware，
// 并用事件 login 里的机器人 ID 判定 DirectedAtBot；login 缺失时退回配置账号。
// moderation 的 `/mute @user 15m` 依赖 Caps.Mentions 解析目标。
func TestSatoriMentionCaps(t *testing.T) {
	a, err := New(Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "satori", Account: "1"},
		ServerURL: "http://127.0.0.1:1",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	decode := func(payload string) event.Event {
		t.Helper()
		ev, err := a.Decode(transport.Delivery{Raw: transport.RawEvent{Payload: []byte(payload)}})
		if err != nil {
			t.Fatalf("Decode: %v", err)
		}
		return ev
	}

	// login 指明机器人是 10001：@10001 定向，@u2 只是普通 mention。
	self := decode(`{"sn":1,"type":"message-created","login":{"user":{"id":"10001","name":"Remilia"}},"message":{"id":"m1","content":"/mute <at id=\"u2\" name=\"Bob\"/> 15m <at id=\"10001\" name=\"Remilia\"/>","channel":{"id":"c1","type":0},"user":{"id":"u1","name":"alice"}}}`)
	if !self.Caps.MentionAware || !self.Caps.DirectedAtBot {
		t.Fatalf("caps = %+v, want mention-aware and directed", self.Caps)
	}
	if len(self.Caps.Mentions) != 2 ||
		self.Caps.Mentions[0].ID != "u2" || self.Caps.Mentions[0].DisplayName != "Bob" || self.Caps.Mentions[0].IsSelf ||
		self.Caps.Mentions[1].ID != "10001" || !self.Caps.Mentions[1].IsSelf {
		t.Fatalf("mentions = %+v", self.Caps.Mentions)
	}

	// 没有 login 时退回配置账号 "1"。
	fallback := decode(`{"sn":2,"type":"message-created","message":{"id":"m2","content":"<at id=\"1\"/> hi","channel":{"id":"c1","type":0},"user":{"id":"u1","name":"alice"}}}`)
	if !fallback.Caps.DirectedAtBot || len(fallback.Caps.Mentions) != 1 || !fallback.Caps.Mentions[0].IsSelf {
		t.Fatalf("fallback caps = %+v", fallback.Caps)
	}

	// 只 @ 别人：mentions 有值，但不对机器人定向。
	other := decode(`{"sn":3,"type":"message-created","login":{"user":{"id":"10001"}},"message":{"id":"m3","content":"<at id=\"u2\"/> hi","channel":{"id":"c1","type":0},"user":{"id":"u1","name":"alice"}}}`)
	if !other.Caps.MentionAware || other.Caps.DirectedAtBot {
		t.Fatalf("other caps = %+v", other.Caps)
	}
	if len(other.Caps.Mentions) != 1 || other.Caps.Mentions[0].ID != "u2" || other.Caps.Mentions[0].IsSelf {
		t.Fatalf("other mentions = %+v", other.Caps.Mentions)
	}

	// @全体不是对机器人的定向 mention，也不进入 Mentions。
	all := decode(`{"sn":4,"type":"message-created","login":{"user":{"id":"10001"}},"message":{"id":"m4","content":"<at type=\"all\"/> hi","channel":{"id":"c1","type":0},"user":{"id":"u1","name":"alice"}}}`)
	if all.Caps.DirectedAtBot || len(all.Caps.Mentions) != 0 {
		t.Fatalf("mention_all caps = %+v", all.Caps)
	}
}
