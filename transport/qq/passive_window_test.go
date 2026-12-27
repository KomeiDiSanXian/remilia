package qq

import (
	"errors"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func decodeQQEvent824(t *testing.T, a *Adapter, receipt, eventType string, payload []byte) event.Event {
	t.Helper()
	ev, err := a.Decode(transport.Delivery{
		Receipt: transport.Receipt(receipt),
		Raw: transport.RawEvent{
			Payload: payload,
			Headers: map[string]string{"t": eventType, "id": "evt-" + receipt},
		},
	})
	if err != nil {
		t.Fatalf("Decode(%s): %v", eventType, err)
	}
	return ev
}

func qqReplyEffect824(replyTo, id string, chat event.Chat, text string) effect.Effect {
	return effect.Effect{
		ID:       "eff-" + id,
		DedupKey: "effect:" + id,
		ShardKey: "shard:" + chat.ID,
		Action:   effect.ActionSend,
		ReplyTo:  replyTo,
		Chat:     chat,
		Message:  effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: text}}},
	}
}

// #824：单聊/群聊被动窗口为 60 分钟（文档 20261117），msg_seq 缓存也必须在
// 整个窗口内保持稳定，过期后清理。
func TestQQPassiveWindowGroupAndC2C824(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	now := time.Unix(1700000000, 0)
	a.now = func() time.Time { return now }

	if got := a.Capabilities().Passive.MaxAge; got != groupC2CPassiveTTL {
		t.Fatalf("Capabilities Passive.MaxAge = %s, want %s", got, groupC2CPassiveTTL)
	}

	groupEv := decodeQQEvent824(t, a, "r-group", "GROUP_AT_MESSAGE_CREATE", []byte(`{
		"id":"msg-group","content":"<@!bot> hi","timestamp":"2026-12-19T00:00:00Z",
		"group_openid":"g1","author":{"member_openid":"u1"}}`))
	if groupEv.Kind != event.KindGroupMessage {
		t.Fatalf("group kind = %s", groupEv.Kind)
	}
	c2cEv := decodeQQEvent824(t, a, "r-c2c", "C2C_MESSAGE_CREATE", []byte(`{
		"id":"msg-c2c","content":"hi","timestamp":"2026-12-19T00:00:00Z",
		"author":{"user_openid":"u-c2c"}}`))
	if c2cEv.Kind != event.KindPrivateMessage || c2cEv.Chat.ID != "u-c2c" {
		t.Fatalf("c2c event = %+v", c2cEv)
	}

	groupChat := event.Chat{ID: "g1", IsGroup: true}
	c2cChat := event.Chat{ID: "u-c2c", IsDM: true}
	groupEff := qqReplyEffect824("r-group", "group-one", groupChat, "pong")
	c2cEff := qqReplyEffect824("r-c2c", "c2c-one", c2cChat, "pong")

	first, err := a.Encode(groupEff)
	if err != nil {
		t.Fatalf("Encode group at t0: %v", err)
	}
	_, seq := parseQQPassiveReplySeq(t, first)
	if seq != 1 {
		t.Fatalf("group first msg_seq = %d, want 1", seq)
	}

	// 10 分钟时同一 Effect 仍处于被动窗口且序号缓存未过期（旧实现 5 分钟已失效）。
	now = now.Add(10 * time.Minute)
	retry, err := a.Encode(groupEff)
	if err != nil {
		t.Fatalf("Encode group retry at 10m: %v", err)
	}
	_, retrySeq := parseQQPassiveReplySeq(t, retry)
	if retrySeq != seq {
		t.Fatalf("group retry msg_seq = %d, want %d", retrySeq, seq)
	}

	// 59 分钟边界仍可编码；C2C 同样有效。
	now = now.Add(49 * time.Minute)
	boundary, err := a.Encode(qqReplyEffect824("r-group", "group-two", groupChat, "pong"))
	if err != nil {
		t.Fatalf("Encode group at 59m: %v", err)
	}
	_, boundarySeq := parseQQPassiveReplySeq(t, boundary)
	if boundarySeq != 2 {
		t.Fatalf("group second effect msg_seq = %d, want 2", boundarySeq)
	}
	if _, err := a.Encode(c2cEff); err != nil {
		t.Fatalf("Encode c2c at 59m: %v", err)
	}
	if tk, ok := a.getTicket("r-group"); !ok || tk.ttl != groupC2CPassiveTTL {
		t.Fatalf("group ticket = %+v ok=%v, want ttl %s", tk, ok, groupC2CPassiveTTL)
	}
	if tk, ok := a.getTicket("r-c2c"); !ok || tk.ttl != groupC2CPassiveTTL {
		t.Fatalf("c2c ticket = %+v ok=%v, want ttl %s", tk, ok, groupC2CPassiveTTL)
	}

	// 超过 60 分钟后过期，ticket 与 seq 缓存清理。
	now = now.Add(time.Minute + time.Second)
	if _, err := a.Encode(groupEff); !errors.Is(err, effect.ErrReplyWindowExpired) {
		t.Fatalf("group expired err = %v, want ErrReplyWindowExpired", err)
	}
	if _, err := a.Encode(c2cEff); !errors.Is(err, effect.ErrReplyWindowExpired) {
		t.Fatalf("c2c expired err = %v, want ErrReplyWindowExpired", err)
	}
	if got := a.SeqCacheSize(); got != 0 {
		t.Fatalf("SeqCacheSize after expiry = %d, want 0", got)
	}
	if _, ok := a.getTicket("r-group"); ok {
		t.Fatal("expired group ticket still present")
	}
}

// #824：频道消息、频道私信与互动事件保持 5 分钟被动窗口。
func TestQQPassiveWindowChannelAndEvent824(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	now := time.Unix(1700000000, 0)
	a.now = func() time.Time { return now }

	decodeQQEvent824(t, a, "r-channel", "AT_MESSAGE_CREATE", []byte(`{
		"id":"msg-channel","content":"hi","timestamp":"2026-12-19T00:00:00Z",
		"channel_id":"c1","guild_id":"g1","author":{"id":"u1"}}`))
	dmEv := decodeQQEvent824(t, a, "r-dm", "DIRECT_MESSAGE_CREATE", []byte(`{
		"id":"msg-dm","content":"hi","timestamp":"2026-12-19T00:00:00Z",
		"channel_id":"c2","guild_id":"g2","author":{"id":"u1"}}`))
	if !dmEv.Chat.IsDM || dmEv.Chat.ParentID != "g2" {
		t.Fatalf("dm event chat = %+v", dmEv.Chat)
	}
	decodeQQEvent824(t, a, "r-interaction", "INTERACTION_CREATE", []byte(`{
		"id":"int-1","type":11,"scene":"c2c","user_openid":"u1","timestamp":"2026-12-19T00:00:00Z",
		"data":{"type":11,"resolved":{"button_data":"ok"}}}`))

	for _, receipt := range []string{"r-channel", "r-dm"} {
		tk, ok := a.getTicket(receipt)
		if !ok || tk.ttl != passiveTTL || tk.msgID == "" {
			t.Fatalf("ticket %q = %+v ok=%v, want 5m (%s) msg ticket", receipt, tk, ok, passiveTTL)
		}
		if tk.expires.Sub(now) != passiveTTL {
			t.Fatalf("ticket %q expires in %s, want %s", receipt, tk.expires.Sub(now), passiveTTL)
		}
	}
	itk, ok := a.getTicket("r-interaction")
	if !ok || itk.ttl != passiveTTL || itk.eventID != "evt-r-interaction" {
		t.Fatalf("interaction ticket = %+v ok=%v", itk, ok)
	}

	now = now.Add(4 * time.Minute)
	for _, receipt := range []string{"r-channel", "r-dm", "r-interaction"} {
		if _, ok := a.getTicket(receipt); !ok {
			t.Fatalf("ticket %q should still be valid at 4m", receipt)
		}
	}
	now = now.Add(time.Minute + time.Second)
	for _, receipt := range []string{"r-channel", "r-dm", "r-interaction"} {
		if _, ok := a.getTicket(receipt); ok {
			t.Fatalf("ticket %q should expire after 5m", receipt)
		}
	}
}
