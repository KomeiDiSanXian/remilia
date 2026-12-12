package discord

import (
	"strconv"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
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
