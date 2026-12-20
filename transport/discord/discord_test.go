package discord

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/ttlmap"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newAdapter(t *testing.T) *Adapter {
	t.Helper()
	a, err := New(Config{Account: identity.AccountRef{Tenant: "t", Platform: "discord", Account: "1"}, Token: "tok"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func TestDecodeMessageCreate(t *testing.T) {
	a := newAdapter(t)
	w := wireEvent{
		Type: "message_create",
		Message: &discordgo.Message{
			ID:        "m1",
			ChannelID: "c1",
			GuildID:   "g1",
			Content:   "hello",
			Author:    &discordgo.User{ID: "u1", Username: "alice"},
			Attachments: []*discordgo.MessageAttachment{
				{ID: "a1", URL: "https://example.com/a.png", Filename: "a.png", ContentType: "image/png"},
			},
		},
		ChannelID:  "c1",
		GuildID:    "g1",
		OccurredAt: time.Unix(1700000000, 0),
	}
	raw, err := jsonx.Marshal(w)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	ev, err := a.Decode(transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: raw}})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if ev.Kind != event.KindGroupMessage || ev.Chat.ID != "c1" || ev.Chat.ParentID != "g1" || ev.Sender.ID != "u1" {
		t.Fatalf("event = %+v", ev)
	}
	if len(ev.Segments) != 2 || ev.Segments[0].Text != "hello" || ev.Segments[1].Type != event.SegmentImage {
		t.Fatalf("segments = %+v", ev.Segments)
	}
}

func TestDecodeDeleteAndGuild(t *testing.T) {
	a := newAdapter(t)
	for _, tc := range []struct {
		w    wireEvent
		kind event.Kind
	}{
		{wireEvent{Type: "message_delete", MessageID: "m1", ChannelID: "c1", GuildID: "g1"}, event.KindMessageDelete},
		{wireEvent{Type: "guild_create", Guild: &discordgo.Guild{ID: "g1", Name: "G"}}, event.KindBotAdded},
		{wireEvent{Type: "member_add", GuildID: "g1", UserID: "u2"}, event.KindMemberJoin},
	} {
		raw, _ := jsonx.Marshal(tc.w)
		ev, err := a.Decode(transport.Delivery{Receipt: "r", Raw: transport.RawEvent{Payload: raw}})
		if err != nil {
			t.Fatalf("Decode %s: %v", tc.w.Type, err)
		}
		if ev.Kind != tc.kind {
			t.Fatalf("%s kind = %s", tc.w.Type, ev.Kind)
		}
	}
}

func TestEncodeActions(t *testing.T) {
	a := newAdapter(t)
	cases := []struct {
		eff    effect.Effect
		method string
	}{
		{effect.Effect{Action: effect.ActionSend, Chat: event.Chat{ID: "c1"}, Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}}}}, "send"},
		{effect.Effect{Action: effect.ActionEdit, Chat: event.Chat{ID: "c1"}, Message: effect.Message{MessageID: "m1", Segments: []event.Segment{{Type: event.SegmentText, Text: "new"}}}}, "edit"},
		{effect.Effect{Action: effect.ActionDelete, Chat: event.Chat{ID: "c1"}, Message: effect.Message{MessageID: "m1"}}, "delete"},
		{effect.Effect{Action: effect.ActionReact, Chat: event.Chat{ID: "c1"}, Message: effect.Message{MessageID: "m1", Segments: []event.Segment{{Type: event.SegmentText, Text: "👍"}}}}, "react"},
	}
	for _, tc := range cases {
		raw, err := a.Encode(tc.eff)
		if err != nil {
			t.Fatalf("Encode %s: %v", tc.eff.Action, err)
		}
		var call struct {
			Method string `json:"method"`
		}
		if err := jsonx.Unmarshal(raw.Payload, &call); err != nil || call.Method != tc.method {
			t.Fatalf("method = %q %v", call.Method, err)
		}
	}
}

// TestEncodeKickBan 对应 #169：--ban 编码为 ban 方法，普通 kick 保持 kick。
func TestEncodeKickBan(t *testing.T) {
	a := newAdapter(t)
	cases := []struct {
		name   string
		ban    bool
		method string
	}{
		{name: "kick", method: "kick"},
		{name: "ban", ban: true, method: "ban"},
	}
	for _, tc := range cases {
		raw, err := a.Encode(effect.Effect{
			Action:  effect.ActionKick,
			Chat:    event.Chat{ID: "c1", ParentID: "g1"},
			Target:  "u1",
			Message: effect.Message{Ban: tc.ban},
		})
		if err != nil {
			t.Fatalf("%s: Encode: %v", tc.name, err)
		}
		var call struct {
			Method string `json:"method"`
			Params struct {
				GuildID string `json:"guild_id"`
				UserID  string `json:"user_id"`
			} `json:"params"`
		}
		if err := jsonx.Unmarshal(raw.Payload, &call); err != nil {
			t.Fatalf("%s: decode: %v", tc.name, err)
		}
		if call.Method != tc.method || call.Params.GuildID != "g1" || call.Params.UserID != "u1" {
			t.Fatalf("%s: call = %+v", tc.name, call)
		}
	}
}

func TestEncodeLocalFile(t *testing.T) {
	a := newAdapter(t)
	raw, err := a.Encode(effect.Effect{
		Action: effect.ActionSend,
		Chat:   event.Chat{ID: "c1"},
		Message: effect.Message{Segments: []event.Segment{{
			Type:  event.SegmentImage,
			Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(strconv.Quote("/tmp/a.png"))},
		}}},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var call struct {
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	if err := jsonx.Unmarshal(raw.Payload, &call); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if call.Method != "send_file" || call.Params["file_path"] != "/tmp/a.png" {
		t.Fatalf("call = %+v", call)
	}
}

func TestDecodeAudioAndEncodeLocalMedia(t *testing.T) {
	a := newAdapter(t)
	w := wireEvent{
		Type: "message_create",
		Message: &discordgo.Message{
			ID: "m2", ChannelID: "c1", GuildID: "g1", Content: "clip", MentionEveryone: true,
			Author: &discordgo.User{ID: "u1", Username: "alice"},
			Attachments: []*discordgo.MessageAttachment{
				{ID: "a1", URL: "https://example.com/a.mp3", Filename: "a.mp3", ContentType: "audio/mpeg", Size: 10},
			},
		},
		ChannelID: "c1", GuildID: "g1",
	}
	ev, err := a.Decode(transport.Delivery{Raw: transport.RawEvent{Payload: mustJSON(t, w)}})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if len(ev.Segments) != 3 || ev.Segments[1].Type != event.SegmentAudio || ev.Segments[1].MIME != "audio/mpeg" || ev.Segments[2].Type != event.SegmentMentionAll {
		t.Fatalf("segments = %+v", ev.Segments)
	}
	path := filepath.Join(t.TempDir(), "a.mp3")
	if err := os.WriteFile(path, []byte("audio"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	cmd, err := a.Encode(effect.Effect{
		Action: effect.ActionSend,
		Chat:   event.Chat{ID: "c1", ParentID: "g1", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{
			{Type: event.SegmentMentionAll},
			{Type: event.SegmentAudio, Name: "a.mp3", Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(strconv.Quote(path))}},
		}},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var call struct {
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if call.Method != "send_file" || call.Params["file_path"] != path {
		t.Fatalf("call = %+v", call)
	}
	if call.Params["content"] != "@everyone" {
		t.Fatalf("content = %v", call.Params["content"])
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := jsonx.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return raw
}

func TestInteractionsMode(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("key: %v", err)
	}
	a, err := New(Config{
		Account:      identity.AccountRef{Tenant: "t", Platform: "discord", Account: "1"},
		Token:        "tok",
		Mode:         "interactions",
		ListenAddr:   "127.0.0.1:0",
		PublicKey:    hex.EncodeToString(pub),
		ReplayWindow: 5 * time.Minute,
		Now:          func() time.Time { return time.Unix(1700000000, 0) },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := t.Context()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer a.Close(context.Background())
	url := "http://" + a.Addr() + a.cfg.Path
	sign := func(body string, ts string) (string, string) {
		return hex.EncodeToString(ed25519.Sign(priv, []byte(ts+body))), ts
	}
	ping := `{"id":"i0","type":1}`
	sig, ts := sign(ping, "1700000000")
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(ping))
	req.Header.Set("X-Signature-Ed25519", sig)
	req.Header.Set("X-Signature-Timestamp", ts)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("ping: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(raw) != `{"type":1}` {
		t.Fatalf("ping response = %s", raw)
	}

	body := `{"id":"i1","type":2,"token":"itok","channel_id":"c1","guild_id":"g1","member":{"user":{"id":"u1","username":"alice"}},"data":{"id":"cmd","name":"ping","type":1,"options":[{"name":"x","type":3,"value":"y"}]}}`
	sig, ts = sign(body, "1700000001")
	req, _ = http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	req.Header.Set("X-Signature-Ed25519", sig)
	req.Header.Set("X-Signature-Timestamp", ts)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("interaction: %v", err)
	}
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(raw) != `{"type":5}` {
		t.Fatalf("interaction response = %s", raw)
	}
	items, err := a.Recv(ctx)
	if err != nil || len(items) != 1 {
		t.Fatalf("Recv = %d %v", len(items), err)
	}
	ev, err := a.Decode(items[0])
	if err != nil || ev.Kind != event.KindInteraction || ev.Chat.ID != "c1" || ev.Sender.ID != "u1" {
		t.Fatalf("event = %+v %v", ev, err)
	}
	if len(ev.Segments) != 1 || ev.Segments[0].Text != "/ping x=y" {
		t.Fatalf("segments = %+v", ev.Segments)
	}
	cmd, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: string(items[0].Receipt),
		Chat:    ev.Chat,
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "pong"}}},
	})
	if err != nil {
		t.Fatalf("Encode followup: %v", err)
	}
	var call struct {
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
		t.Fatalf("decode call: %v", err)
	}
	if call.Method != "followup" || call.Params["token"] != "itok" {
		t.Fatalf("call = %+v", call)
	}
}

func TestEncodeEmbedsButtonsAndEphemeral(t *testing.T) {
	a := newAdapter(t)
	cmd, err := a.Encode(effect.Effect{
		Action: effect.ActionSend,
		Chat:   event.Chat{ID: "c1", ParentID: "g1", IsGroup: true},
		Message: effect.Message{
			Segments:  []event.Segment{{Type: event.SegmentText, Text: "hello"}},
			Ephemeral: true,
			Embeds: []effect.Embed{{
				Title: "t", Description: "d", Color: 0x5865F2,
				Fields: []effect.EmbedField{{Name: "a", Value: "b"}},
			}},
			Buttons: []effect.Button{
				{ID: "b1", Label: "one", Style: effect.ButtonPrimary},
				{ID: "b2", Label: "two", Style: effect.ButtonDanger, Row: 1},
				{Label: "link", URL: "https://example.com", Style: effect.ButtonLink, Row: 1},
			},
		},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var call struct {
		Message effect.Message `json:"message"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !call.Message.Ephemeral || len(call.Message.Embeds) != 1 || len(call.Message.Buttons) != 3 {
		t.Fatalf("message = %+v", call.Message)
	}
	embeds := discordEmbeds(call.Message.Embeds)
	if len(embeds) != 1 || embeds[0].Title != "t" || embeds[0].Color != 0x5865F2 || len(embeds[0].Fields) != 1 {
		t.Fatalf("embeds = %+v", embeds)
	}
	components := discordComponents(call.Message.Buttons)
	if len(components) != 2 {
		t.Fatalf("components = %+v", components)
	}
	row, ok := components[0].(discordgo.ActionsRow)
	if !ok || len(row.Components) != 1 {
		t.Fatalf("row = %+v", components[0])
	}
	if _, ok := components[1].(discordgo.ActionsRow); !ok {
		t.Fatalf("second row = %+v", components[1])
	}
}

func nextReceipt(t *testing.T, a *Adapter) string {
	t.Helper()
	select {
	case d := <-a.events:
		return string(d.Receipt)
	case <-time.After(time.Second):
		t.Fatal("no delivery emitted")
		return ""
	}
}

// TestMessageUpdateReceiptsIncludeEditedTimestamp 对应 #221：同一条消息的两次
// 编辑必须产生不同 receipt，而同一编辑的重投必须保持 receipt 稳定。
func TestMessageUpdateReceiptsIncludeEditedTimestamp(t *testing.T) {
	a := newAdapter(t)
	edit := func(ts time.Time) string {
		a.onMessageUpdate(nil, &discordgo.MessageUpdate{Message: &discordgo.Message{
			ID:              "m1",
			ChannelID:       "c1",
			GuildID:         "g1",
			Content:         "edited",
			EditedTimestamp: &ts,
		}})
		return nextReceipt(t, a)
	}
	ts1 := time.Unix(1700000001, 0)
	ts2 := time.Unix(1700000002, 0)
	r1 := edit(ts1)
	r2 := edit(ts2)
	if r1 == r2 {
		t.Fatalf("two edits share receipt %q", r1)
	}
	if again := edit(ts2); again != r2 {
		t.Fatalf("redelivered edit receipt = %q, want %q", again, r2)
	}
}

// TestReactionReceiptsIncludeUserAndEmoji 对应 #221：同一消息上不同用户/表情的
// 回应必须产生不同 receipt，同一回应的重投保持稳定。
func TestReactionReceiptsIncludeUserAndEmoji(t *testing.T) {
	a := newAdapter(t)
	react := func(userID, emojiID, emojiName string) string {
		a.onReactionAdd(nil, &discordgo.MessageReactionAdd{MessageReaction: &discordgo.MessageReaction{
			UserID:    userID,
			MessageID: "m1",
			ChannelID: "c1",
			GuildID:   "g1",
			Emoji:     discordgo.Emoji{ID: emojiID, Name: emojiName},
		}})
		return nextReceipt(t, a)
	}
	r1 := react("u1", "", "👍")
	r2 := react("u2", "", "👍")
	r3 := react("u1", "", "🎉")
	if r1 == r2 || r1 == r3 || r2 == r3 {
		t.Fatalf("reaction receipts collide: %q %q %q", r1, r2, r3)
	}
	if again := react("u2", "", "👍"); again != r2 {
		t.Fatalf("redelivered reaction receipt = %q, want %q", again, r2)
	}
}

// TestMemberReceiptsUseStableUserID 对应 #221：成员事件不能用 time.Now 作为
// 去重键，否则 gateway 重投会重复处理；add/remove 与不同用户必须可区分。
func TestMemberReceiptsUseStableUserID(t *testing.T) {
	a := newAdapter(t)
	member := func(guildID, userID string) *discordgo.Member {
		return &discordgo.Member{GuildID: guildID, User: &discordgo.User{ID: userID}}
	}
	added := func(guildID, userID string) string {
		a.onMemberAdd(nil, &discordgo.GuildMemberAdd{Member: member(guildID, userID)})
		return nextReceipt(t, a)
	}
	removed := func(guildID, userID string) string {
		a.onMemberRemove(nil, &discordgo.GuildMemberRemove{Member: member(guildID, userID)})
		return nextReceipt(t, a)
	}
	add1 := added("g1", "u1")
	if redelivered := added("g1", "u1"); redelivered != add1 {
		t.Fatalf("redelivered member add receipt = %q, want %q", redelivered, add1)
	}
	if remove1 := removed("g1", "u1"); remove1 == add1 {
		t.Fatalf("member add/remove share receipt %q", add1)
	}
	if add2 := added("g1", "u2"); add2 == add1 {
		t.Fatalf("different members share receipt %q", add1)
	}
}

func nextDelivery(t *testing.T, a *Adapter) transport.Delivery {
	t.Helper()
	select {
	case d := <-a.events:
		return d
	case <-time.After(time.Second):
		t.Fatal("no delivery emitted")
		return transport.Delivery{}
	}
}

// TestDiscordGatewayInteractionDelivery 回归 #277：gateway 模式的 InteractionCreate
// 处理器必须把组件交互交给 Decode，并解出 KindInteraction 与交互文本。
func TestDiscordGatewayInteractionDelivery(t *testing.T) {
	a := newAdapter(t)
	a.onInteractionCreate(nil, &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID:        "i1",
		Type:      discordgo.InteractionMessageComponent,
		Token:     "itok",
		ChannelID: "c1",
		GuildID:   "g1",
		Member:    &discordgo.Member{User: &discordgo.User{ID: "u1", Username: "alice"}},
		Data:      discordgo.MessageComponentInteractionData{CustomID: "b1", Values: []string{"v1"}},
	}})
	d := nextDelivery(t, a)
	ev, err := a.Decode(d)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if ev.Kind != event.KindInteraction || ev.NativeID != "i1" || ev.Sender.ID != "u1" || ev.Chat.ID != "c1" {
		t.Fatalf("event = %+v", ev)
	}
	if len(ev.Segments) != 1 || ev.Segments[0].Text != "b1 v1" {
		t.Fatalf("segments = %+v", ev.Segments)
	}
	if got := a.ticket(string(d.Receipt)); got != "itok" {
		t.Fatalf("ticket = %q, want itok", got)
	}
}

// TestReactionRemoveDecodesAsReaction 回归 #277：取消回应必须解码为 KindReaction，
// 保留表情与用户；它不能和添加回应共用 receipt。
func TestReactionRemoveDecodesAsReaction(t *testing.T) {
	a := newAdapter(t)
	remove := &discordgo.MessageReactionRemove{MessageReaction: &discordgo.MessageReaction{
		UserID: "u1", MessageID: "m1", ChannelID: "c1", GuildID: "g1",
		Emoji: discordgo.Emoji{ID: "", Name: "👍"},
	}}
	a.onReactionRemove(nil, remove)
	removed := nextDelivery(t, a)
	ev, err := a.Decode(removed)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if ev.Kind != event.KindReaction || ev.Sender.ID != "u1" || ev.NativeID != "m1" {
		t.Fatalf("event = %+v", ev)
	}
	if len(ev.Segments) != 1 || ev.Segments[0].Text != "👍" {
		t.Fatalf("segments = %+v", ev.Segments)
	}

	a.onReactionAdd(nil, &discordgo.MessageReactionAdd{MessageReaction: remove.MessageReaction})
	added := nextDelivery(t, a)
	if added.Receipt == removed.Receipt {
		t.Fatalf("add and remove share receipt %q", added.Receipt)
	}
}

// TestDiscordCapabilitiesMatchMode 回归 #277/#278：能力必须与实际模式一致。
// gateway 注册 InteractionCreate 且支持分片；interactions 走 webhook、没有 shard；
// 两种模式都能收到交互，因此都声明 Buttons/Ephemeral。
func TestDiscordCapabilitiesMatchMode(t *testing.T) {
	gateway := newAdapter(t)
	gcaps := gateway.Capabilities()
	if !gcaps.Shardable || !gcaps.Buttons || !gcaps.Ephemeral {
		t.Fatalf("gateway caps = %+v", gcaps)
	}
	if !gateway.inboundInteractions() {
		t.Fatal("gateway mode must have an inbound interaction producer")
	}
	if _, total, _ := gateway.Shard(); total < 1 {
		t.Fatalf("gateway Shard total = %d, want >= 1", total)
	}

	webhook, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "discord", Account: "1"},
		Token:      "tok",
		Mode:       "interactions",
		ListenAddr: "127.0.0.1:0",
		PublicKey:  hex.EncodeToString(make([]byte, ed25519.PublicKeySize)),
	})
	if err != nil {
		t.Fatalf("New interactions: %v", err)
	}
	wcaps := webhook.Capabilities()
	if wcaps.Shardable {
		t.Fatal("interactions mode must not advertise sharding")
	}
	if !wcaps.Buttons || !wcaps.Ephemeral {
		t.Fatalf("interactions caps = %+v", wcaps)
	}
	if !webhook.inboundInteractions() {
		t.Fatal("interactions mode must have a webhook interaction producer")
	}
	if _, total, sharded := webhook.Shard(); total < 1 || sharded {
		t.Fatalf("interactions Shard = total %d sharded %v, want valid single shard", total, sharded)
	}
}

// TestCallbackTicketsArePruned 回归 #275：interaction token 必须有 TTL 与容量上限，
// 否则按钮/Modal 长期使用会让 tickets map 无界增长。用假时钟验证过期与淘汰。
func TestCallbackTicketsArePruned(t *testing.T) {
	a := newAdapter(t)
	now := time.Unix(1700000000, 0)
	a.tickets = ttlmap.New(time.Minute, 8, func() time.Time { return now })

	for i := range 5 {
		a.putTicket(fmt.Sprintf("dc:%d", i), fmt.Sprintf("tok%d", i))
	}
	if got := a.ticket("dc:3"); got != "tok3" {
		t.Fatalf("ticket(dc:3) = %q, want tok3", got)
	}
	if got := a.tickets.Len(); got != 5 {
		t.Fatalf("tickets = %d, want 5", got)
	}

	now = now.Add(2 * time.Minute)
	if got := a.ticket("dc:3"); got != "" {
		t.Fatalf("expired ticket = %q, want empty", got)
	}

	for i := range 32 {
		a.putTicket(fmt.Sprintf("dc:bulk:%d", i), "tok")
	}
	if got := a.tickets.Len(); got > 8 {
		t.Fatalf("tickets = %d, want <= 8", got)
	}
}
