package conformance_test

import (
	"errors"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/discord"
	"github.com/KomeiDiSanXian/remilia/v2/transport/milky"
	"github.com/KomeiDiSanXian/remilia/v2/transport/qq"
	"github.com/KomeiDiSanXian/remilia/v2/transport/satori"
	"github.com/KomeiDiSanXian/remilia/v2/transport/telegram"
)

type reactionCodec interface {
	Decode(transport.Delivery) (event.Event, error)
	Encode(effect.Effect) (transport.RawCommand, error)
	Capabilities() transport.Capabilities
}

func reactionAccount(platform string) identity.AccountRef {
	return identity.AccountRef{Tenant: "t", Platform: platform, Account: "1"}
}

func decodeReaction(t *testing.T, codec reactionCodec, platform, receipt string, payload []byte) event.Event {
	t.Helper()
	ev, err := codec.Decode(transport.Delivery{
		Receipt: transport.Receipt(receipt),
		Raw:     transport.RawEvent{Payload: payload},
	})
	if err != nil {
		t.Fatalf("%s Decode: %v", platform, err)
	}
	return ev
}

// TestReactionRemoveDecodesWithDiscriminator 回归 #369：Discord/Satori/QQ 的
// 添加与取消回应在相同消息/用户/表情下必须仅凭显式方向字段即可区分，
// 不能再得到除了 id/dedup_key 之外完全一致的事件。
func TestReactionRemoveDecodesWithDiscriminator(t *testing.T) {
	discordAdapter, err := discord.New(discord.Config{
		Account: reactionAccount("discord"), Token: "tok", Mode: "gateway",
	})
	if err != nil {
		t.Fatalf("discord.New: %v", err)
	}
	satoriAdapter, err := satori.New(satori.Config{
		Account: reactionAccount("satori"), ServerURL: "http://127.0.0.1:1", Token: "tok",
	})
	if err != nil {
		t.Fatalf("satori.New: %v", err)
	}
	qqAdapter, err := qq.New(qq.Config{
		Account: reactionAccount("qq"), AppID: "app", AppSecret: "secret", Mode: "ws",
	})
	if err != nil {
		t.Fatalf("qq.New: %v", err)
	}

	cases := []struct {
		name        string
		codec       reactionCodec
		add, remove []byte
	}{
		{
			name:   "discord",
			codec:  discordAdapter,
			add:    []byte(`{"type":"reaction_add","message_id":"m1","channel_id":"c1","guild_id":"g1","user_id":"u1","emoji":{"id":"e1","name":"👍"},"occurred_at":"2023-11-14T22:13:20Z"}`),
			remove: []byte(`{"type":"reaction_remove","message_id":"m1","channel_id":"c1","guild_id":"g1","user_id":"u1","emoji":{"id":"e1","name":"👍"},"occurred_at":"2023-11-14T22:13:20Z"}`),
		},
		{
			name:   "satori",
			codec:  satoriAdapter,
			add:    []byte(`{"sn":1,"type":"reaction-added","timestamp":1700000000,"channel":{"id":"c1","type":0},"user":{"id":"u1","name":"alice"},"message":{"id":"m1","content":"","channel":{"id":"c1","type":0}},"emoji":{"id":"e1","name":"👍"}}`),
			remove: []byte(`{"sn":1,"type":"reaction-removed","timestamp":1700000000,"channel":{"id":"c1","type":0},"user":{"id":"u1","name":"alice"},"message":{"id":"m1","content":"","channel":{"id":"c1","type":0}},"emoji":{"id":"e1","name":"👍"}}`),
		},
		{
			name:   "qq",
			codec:  qqAdapter,
			add:    []byte(`{"op":0,"id":"evt-1","t":"MESSAGE_REACTION_ADD","d":{"timestamp":1700000000,"user_id":"u1","channel_id":"c1","guild_id":"g1","message_id":"m1","emoji_id":"e1","emoji_name":"👍","type":2}}`),
			remove: []byte(`{"op":0,"id":"evt-1","t":"MESSAGE_REACTION_REMOVE","d":{"timestamp":1700000000,"user_id":"u1","channel_id":"c1","guild_id":"g1","message_id":"m1","emoji_id":"e1","emoji_name":"👍","type":2}}`),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			added := decodeReaction(t, tc.codec, tc.name, "add-receipt", tc.add)
			removed := decodeReaction(t, tc.codec, tc.name, "remove-receipt", tc.remove)
			if added.Kind != event.KindReaction || removed.Kind != event.KindReaction {
				t.Fatalf("kinds = %q/%q, want reaction", added.Kind, removed.Kind)
			}
			if added.ReactionRemove {
				t.Fatalf("add event unexpectedly marked removed: %+v", added)
			}
			if !removed.ReactionRemove {
				t.Fatalf("remove event missing removal discriminator: %+v", removed)
			}
			if added.Chat.ID != removed.Chat.ID || added.Sender.ID != removed.Sender.ID || added.NativeID != removed.NativeID {
				t.Fatalf("identity differs beyond discriminator: add=%+v remove=%+v", added, removed)
			}
			normalize := func(ev event.Event) event.Event {
				ev.ID = ""
				ev.DedupKey = ""
				ev.ReceivedAt = time.Time{}
				ev.ReactionRemove = false
				return ev
			}
			if !reflect.DeepEqual(normalize(added), normalize(removed)) {
				t.Fatalf("events differ beyond reaction discriminator:\nadd=%+v\nremove=%+v", added, removed)
			}
			// 取消回应必须能通过 wire JSON 表达方向，且添加回应不携带该标志。
			jsonAdd, err := jsonx.Marshal(added)
			if err != nil {
				t.Fatalf("marshal add: %v", err)
			}
			jsonRemove, err := jsonx.Marshal(removed)
			if err != nil {
				t.Fatalf("marshal remove: %v", err)
			}
			if strings.Contains(string(jsonAdd), `"reaction_remove":true`) {
				t.Fatalf("add wire unexpectedly contains removal flag: %s", jsonAdd)
			}
			if !strings.Contains(string(jsonRemove), `"reaction_remove":true`) {
				t.Fatalf("remove wire missing removal flag: %s", jsonRemove)
			}
		})
	}
}

// TestReactionRemoveEncodesRemovalOnAllAdapters 回归 #369：所有声明 CapReact 的
// 适配器在 ReactionRemove=true 时必须编码真实移除（或返回 ErrNotSupported），
// 绝不能退化为添加回应的请求。
func TestReactionRemoveEncodesRemovalOnAllAdapters(t *testing.T) {
	discordAdapter, err := discord.New(discord.Config{
		Account: reactionAccount("discord"), Token: "tok", Mode: "gateway",
	})
	if err != nil {
		t.Fatalf("discord.New: %v", err)
	}
	satoriAdapter, err := satori.New(satori.Config{
		Account: reactionAccount("satori"), ServerURL: "http://127.0.0.1:1", Token: "tok",
	})
	if err != nil {
		t.Fatalf("satori.New: %v", err)
	}
	milkyAdapter, err := milky.New(milky.Config{
		Account: reactionAccount("milky"), BaseURL: "http://127.0.0.1:1",
	})
	if err != nil {
		t.Fatalf("milky.New: %v", err)
	}
	telegramAdapter, err := telegram.New(telegram.Config{
		Account: reactionAccount("telegram"), Token: "tok", BaseURL: "http://127.0.0.1:1",
	})
	if err != nil {
		t.Fatalf("telegram.New: %v", err)
	}
	qqAdapter, err := qq.New(qq.Config{
		Account: reactionAccount("qq"), AppID: "app", AppSecret: "secret", Mode: "ws",
	})
	if err != nil {
		t.Fatalf("qq.New: %v", err)
	}

	baseEffect := func(chat event.Chat) effect.Effect {
		return effect.Effect{
			Action: effect.ActionReact,
			Chat:   chat,
			Message: effect.Message{
				MessageID:      "m1",
				ReactionRemove: true,
				Segments:       []event.Segment{{Type: event.SegmentText, Text: "👍"}},
			},
		}
	}

	cases := []struct {
		name    string
		adapter reactionCodec
		eff     effect.Effect
		verify  func(t *testing.T, cmd transport.RawCommand)
	}{
		{
			name:    "discord",
			adapter: discordAdapter,
			eff:     baseEffect(event.Chat{ID: "c1"}),
			verify: func(t *testing.T, cmd transport.RawCommand) {
				var call struct {
					Method string         `json:"method"`
					Params map[string]any `json:"params"`
				}
				if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
					t.Fatalf("decode discord payload: %v", err)
				}
				if call.Method == "react" || call.Method != "unreact" {
					t.Fatalf("discord removal method = %q, want unreact (not react)", call.Method)
				}
				if call.Params["remove"] != true || call.Params["message_id"] != "m1" || call.Params["emoji"] != "👍" {
					t.Fatalf("discord removal params = %+v", call.Params)
				}
			},
		},
		{
			name:    "satori",
			adapter: satoriAdapter,
			eff:     baseEffect(event.Chat{ID: "c1"}),
			verify: func(t *testing.T, cmd transport.RawCommand) {
				var call struct {
					Method string         `json:"method"`
					Params map[string]any `json:"params"`
				}
				if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
					t.Fatalf("decode satori payload: %v", err)
				}
				if call.Method != "reaction.delete" || call.Method == "reaction.create" {
					t.Fatalf("satori removal method = %q, want reaction.delete", call.Method)
				}
				if call.Params["message_id"] != "m1" {
					t.Fatalf("satori removal params = %+v", call.Params)
				}
			},
		},
		{
			name:    "milky",
			adapter: milkyAdapter,
			eff:     baseEffect(event.Chat{ID: "g1", IsGroup: true}),
			verify: func(t *testing.T, cmd transport.RawCommand) {
				var call struct {
					Method string `json:"method"`
					Params struct {
						GroupID  string `json:"group_id"`
						Message  string `json:"message_seq"`
						Reaction string `json:"reaction"`
						IsAdd    *bool  `json:"is_add"`
					} `json:"params"`
				}
				if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
					t.Fatalf("decode milky payload: %v", err)
				}
				if call.Method != "send_group_message_reaction" || call.Params.GroupID != "g1" || call.Params.Message != "m1" || call.Params.Reaction != "👍" {
					t.Fatalf("milky removal payload = %+v", call)
				}
				if call.Params.IsAdd == nil || *call.Params.IsAdd {
					t.Fatalf("milky is_add = %v, want explicit false", call.Params.IsAdd)
				}
			},
		},
		{
			name:    "telegram",
			adapter: telegramAdapter,
			eff:     baseEffect(event.Chat{ID: "c1"}),
			verify: func(t *testing.T, cmd transport.RawCommand) {
				var call struct {
					Method string `json:"method"`
					Params struct {
						MessageID string `json:"message_id"`
						Reaction  []any  `json:"reaction"`
					} `json:"params"`
				}
				if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
					t.Fatalf("decode telegram payload: %v", err)
				}
				if call.Method != "setMessageReaction" || call.Params.MessageID != "m1" {
					t.Fatalf("telegram removal payload = %+v", call)
				}
				if call.Params.Reaction == nil || len(call.Params.Reaction) != 0 {
					t.Fatalf("telegram reaction = %+v, want empty array", call.Params.Reaction)
				}
				if strings.Contains(string(cmd.Payload), "👍") {
					t.Fatalf("telegram removal payload still carries emoji: %s", cmd.Payload)
				}
			},
		},
		{
			name:    "qq",
			adapter: qqAdapter,
			eff:     baseEffect(event.Chat{ID: "c1", ParentID: "g1"}),
			verify: func(t *testing.T, cmd transport.RawCommand) {
				var call struct {
					Method string `json:"method"`
					Path   string `json:"path"`
				}
				if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
					t.Fatalf("decode qq payload: %v", err)
				}
				decodedPath, err := url.PathUnescape(call.Path)
				if err != nil {
					t.Fatalf("unescape qq path: %v", err)
				}
				if call.Method != "DELETE" || !strings.HasPrefix(decodedPath, "/channels/c1/messages/m1/reactions/2/") {
					t.Fatalf("qq removal = %s %s", call.Method, decodedPath)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.adapter.Capabilities().Actions.Supports(transport.CapReact) {
				t.Fatalf("%s must declare CapReact for removal support", tc.name)
			}
			cmd, err := tc.adapter.Encode(tc.eff)
			if err != nil {
				if errors.Is(err, transport.ErrNotSupported) {
					// 若适配器选择不支持移除，则不能声明 CapReact。
					t.Fatalf("%s returned ErrNotSupported while declaring CapReact", tc.name)
				}
				t.Fatalf("%s Encode removal: %v", tc.name, err)
			}
			tc.verify(t, cmd)
		})
	}

	// 现有添加路径保持原语义，避免修复移除时反转添加。
	addCases := []struct {
		name    string
		adapter reactionCodec
		eff     effect.Effect
		check   func(t *testing.T, cmd transport.RawCommand)
	}{
		{
			name:    "discord",
			adapter: discordAdapter,
			eff:     baseEffect(event.Chat{ID: "c1"}),
			check: func(t *testing.T, cmd transport.RawCommand) {
				if !strings.Contains(string(cmd.Payload), `"method":"react"`) {
					t.Fatalf("discord add lost react method: %s", cmd.Payload)
				}
			},
		},
		{
			name:    "satori",
			adapter: satoriAdapter,
			eff:     baseEffect(event.Chat{ID: "c1"}),
			check: func(t *testing.T, cmd transport.RawCommand) {
				if !strings.Contains(string(cmd.Payload), `"method":"reaction.create"`) {
					t.Fatalf("satori add lost reaction.create: %s", cmd.Payload)
				}
			},
		},
		{
			name:    "milky",
			adapter: milkyAdapter,
			eff:     baseEffect(event.Chat{ID: "g1", IsGroup: true}),
			check: func(t *testing.T, cmd transport.RawCommand) {
				if !strings.Contains(string(cmd.Payload), `"is_add":true`) {
					t.Fatalf("milky add lost is_add=true: %s", cmd.Payload)
				}
			},
		},
		{
			name:    "telegram",
			adapter: telegramAdapter,
			eff:     baseEffect(event.Chat{ID: "c1"}),
			check: func(t *testing.T, cmd transport.RawCommand) {
				if !strings.Contains(string(cmd.Payload), `"emoji":"👍"`) {
					t.Fatalf("telegram add lost emoji reaction: %s", cmd.Payload)
				}
			},
		},
		{
			name:    "qq",
			adapter: qqAdapter,
			eff:     baseEffect(event.Chat{ID: "c1", ParentID: "g1"}),
			check: func(t *testing.T, cmd transport.RawCommand) {
				var call struct {
					Method string `json:"method"`
				}
				if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil || call.Method != "PUT" {
					t.Fatalf("qq add = %+v %v, want PUT", call, err)
				}
			},
		},
	}
	for _, tc := range addCases {
		t.Run(tc.name+"/add", func(t *testing.T) {
			tc.eff.Message.ReactionRemove = false
			cmd, err := tc.adapter.Encode(tc.eff)
			if err != nil {
				t.Fatalf("%s add Encode: %v", tc.name, err)
			}
			tc.check(t, cmd)
		})
	}
}
