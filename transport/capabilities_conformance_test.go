package transport_test

import (
	"encoding/hex"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/discord"
	"github.com/KomeiDiSanXian/remilia/v2/transport/onebot"
	"github.com/KomeiDiSanXian/remilia/v2/transport/qq"
)

// conformanceAdapter 是一致性表需要的适配器能力集合。
type conformanceAdapter interface {
	transport.CapabilityReporter
	Encode(effect.Effect) (transport.RawCommand, error)
	Shard() (int, int, bool)
}

// conformanceAction 是 Encode 能接受的动作与能力位的对应关系。
// CapTyping 没有对应的 effect.Action（由 TypingNotifier 管理），不在此表。
var conformanceActions = []struct {
	name string
	bit  transport.ActionMask
}{
	{"send", transport.CapSend},
	{"edit", transport.CapEdit},
	{"delete", transport.CapDelete},
	{"react", transport.CapReact},
	{"mute", transport.CapMute},
	{"kick", transport.CapKick},
}

// conformanceEffect 构造每个动作都合法的最小 effect：群聊 + 目标用户 + 消息 ID。
// 各适配器按自身前置条件（群聊/父频道/目标）都能通过，从而只检验“是否实现”。
func conformanceEffect(bit transport.ActionMask) effect.Effect {
	e := effect.Effect{
		Chat:   event.Chat{ID: "1", IsGroup: true, ParentID: "g1"},
		Target: "2",
		Message: effect.Message{
			MessageID: "m1",
			Duration:  time.Minute,
			Segments:  []event.Segment{{Type: event.SegmentText, Text: "hi"}},
		},
	}
	switch bit {
	case transport.CapSend:
		e.Action = effect.ActionSend
	case transport.CapEdit:
		e.Action = effect.ActionEdit
	case transport.CapDelete:
		e.Action = effect.ActionDelete
	case transport.CapReact:
		e.Action = effect.ActionReact
	case transport.CapMute:
		e.Action = effect.ActionMute
	case transport.CapKick:
		e.Action = effect.ActionKick
	}
	return e
}

// TestCapabilitiesMatchEncodeAndShard 对应 #278：能力声明必须与 Encode/Shard/
// 入站生产者一致——声明的动作必须能编码，未声明的动作必须被拒绝，Shardable
// 必须与 Shard() 的结果自洽，Buttons 必须有真实的交互入站路径。
//
// 入站生产者的行为由各适配器自己的回归测试覆盖（QQ INTERACTION_CREATE、
// Discord gateway InteractionCreate / webhook），这里锁定声明与实现的对应关系，
// 供 #240 的一致性矩阵使用。
func TestCapabilitiesMatchEncodeAndShard(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "conformance", Account: "1"}

	qqWebhook, err := qq.New(qq.Config{
		Account: account, AppID: "app", AppSecret: "secret",
		Mode: "webhook", ListenAddr: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatalf("qq webhook: %v", err)
	}
	qqGateway, err := qq.New(qq.Config{Account: account, AppID: "app", AppSecret: "secret", Mode: "ws"})
	if err != nil {
		t.Fatalf("qq ws: %v", err)
	}
	onebotAdapter, err := onebot.New(onebot.Config{Account: account})
	if err != nil {
		t.Fatalf("onebot: %v", err)
	}
	discordGateway, err := discord.New(discord.Config{Account: account, Token: "tok", Mode: "gateway"})
	if err != nil {
		t.Fatalf("discord gateway: %v", err)
	}
	discordWebhook, err := discord.New(discord.Config{
		Account: account, Token: "tok", Mode: "interactions",
		ListenAddr: "127.0.0.1:0",
		PublicKey:  hex.EncodeToString(make([]byte, 32)),
	})
	if err != nil {
		t.Fatalf("discord interactions: %v", err)
	}

	rows := []struct {
		name    string
		adapter conformanceAdapter
		buttons bool
	}{
		{"qq-webhook", qqWebhook, true},
		{"qq-ws", qqGateway, true},
		{"onebot", onebotAdapter, false},
		{"discord-gateway", discordGateway, true},
		{"discord-interactions", discordWebhook, true},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			caps := row.adapter.Capabilities()
			for _, action := range conformanceActions {
				_, err := row.adapter.Encode(conformanceEffect(action.bit))
				declared := caps.Actions.Supports(action.bit)
				if declared && err != nil {
					t.Errorf("%s declared but Encode failed: %v", action.name, err)
				}
				if !declared && err == nil {
					t.Errorf("%s is encoded but not declared", action.name)
				}
			}
			if caps.Buttons != row.buttons {
				t.Errorf("Buttons = %v, want %v for existing inbound producers", caps.Buttons, row.buttons)
			}
			if caps.Ephemeral && !caps.Buttons {
				t.Errorf("Ephemeral = true requires Buttons/interaction support")
			}

			shardID, total, sharded := row.adapter.Shard()
			if total < 1 {
				t.Errorf("Shard total = %d, want >= 1", total)
			}
			if sharded && (total < 2 || shardID < 0 || shardID >= total) {
				t.Errorf("Shard = %d/%d, want 0 <= id < total and total >= 2 when sharded", shardID, total)
			}
			if sharded && !caps.Shardable {
				t.Errorf("Shard reports active sharding but Shardable = false")
			}
		})
	}
}
