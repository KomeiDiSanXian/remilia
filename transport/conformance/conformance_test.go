package conformance

// conformance_test.go 是 #240 的一致性套件本体。
//
// 设计原则：
//   - 声明的能力必须有可执行路径（Encode 或可选接口），否则失败；
//   - 未声明但可编码的动作只记录、不失败：能力位用于命令门控，少声明是保守的，
//     但必须被快照测试锁定，避免静默漂移；
//   - 平台“不支持”的判定必须能用 errors.Is(err, transport.ErrNotSupported) 识别；
//   - 入站/出站都只用本地 mock 与固定样本，不访问任何真实平台。

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/milky"
	"github.com/KomeiDiSanXian/remilia/v2/transport/onebot"
	"github.com/KomeiDiSanXian/remilia/v2/transport/satori"
)

// liveAdapter 是 mock 入站需要的生命周期接口。
type liveAdapter interface {
	Handle
	Connect(context.Context) error
	Recv(context.Context) ([]transport.Delivery, error)
	Addr() string
	Close(context.Context) error
}

// sharder 是平台分片声明对应的行为接口。
type sharder interface {
	Shard() (id, total int, ok bool)
}

// knownUndeclared 是“Encode 能完成但 Capabilities 未声明”的显式快照。
//
// 出现差异时二选一：修正 Capabilities()/Encode，或在这里登记并说明原因。
// 目前只有 Telegram 的使能路径晚于能力声明（#240 报告），属于待修正的保守声明。
var knownUndeclared = map[string][]string{
	"telegram/polling": {"mute", "kick"},
}

func mustNew(t *testing.T, a Adapter) Handle {
	t.Helper()
	return mustNewEnv(t, a, Env{})
}

func mustNewEnv(t *testing.T, a Adapter, env Env) Handle {
	t.Helper()
	h, err := a.New(env)
	if err != nil {
		t.Fatalf("%s/%s: New: %v", a.Name, a.Mode, err)
	}
	return h
}

func fixtureDelivery(a Adapter, f Fixture) transport.Delivery {
	return transport.Delivery{
		Receipt: transport.Receipt("conformance-" + a.Name + "-" + a.Mode),
		Raw:     transport.RawEvent{Payload: []byte(f.Payload)},
	}
}

// prepare 构造一行适配器，并返回可用的被动回复凭据（没有则为空）。
//
// QQ 的 Decode 会按 receipt 记录被动回复 ticket；企业微信的 ticket 只能由真实
// 入站帧（WS 回调 / 加密 webhook）产生，因此这两行使用本地 mock 服务端。
func prepare(t *testing.T, a Adapter) (Handle, string) {
	t.Helper()
	switch {
	case a.Name == "wechat" && a.Mode == "ws":
		endpoint := newWeChatWSMock(t, a.Decode[0].Payload)
		h := mustNewEnv(t, a, Env{URL: endpoint})
		return h, liveReceipt(t, h)
	case a.Name == "wechat" && a.Mode == "webhook":
		h := mustNew(t, a)
		return h, weChatWebhookReceipt(t, h)
	default:
		h := mustNew(t, a)
		if len(a.Decode) == 0 {
			return h, ""
		}
		d := fixtureDelivery(a, a.Decode[0])
		if _, err := h.Decode(d); err != nil {
			t.Fatalf("%s/%s: Decode: %v", a.Name, a.Mode, err)
		}
		return h, string(d.Receipt)
	}
}

// liveReceipt 驱动一次真实入站（mock 服务端），返回投递凭据。
func liveReceipt(t *testing.T, h Handle) string {
	t.Helper()
	live, ok := h.(liveAdapter)
	if !ok {
		t.Fatalf("适配器没有实现 Connect/Recv/Addr/Close，无法做入站一致性检查: %T", h)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	if err := live.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		_ = live.Close(closeCtx)
	})
	items, err := live.Recv(ctx)
	if err != nil {
		t.Fatalf("Recv: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("Recv = %d 条，want 1", len(items))
	}
	return string(items[0].Receipt)
}

// probeEffect 返回“发送一条群聊文本”的基础效果。
func probeEffect() effect.Effect {
	e, err := actionEffect("send")
	if err != nil {
		panic(err)
	}
	e.Chat = event.Chat{ID: "conformance-chat", IsGroup: true}
	return e
}

func containsRaw(cmd transport.RawCommand, needle string) bool {
	if needle == "" {
		return true
	}
	if strings.Contains(string(cmd.Payload), needle) {
		return true
	}
	for _, v := range cmd.Headers {
		if strings.Contains(v, needle) {
			return true
		}
	}
	return false
}

// TestDeclaredActionsHaveWorkingPath 锁定“声明的动作必须能编码”。
//
// 反向（能编码但未声明）不在这里失败，由 TestUndeclaredActionsSnapshot 与矩阵
// 显式记录；声明的动作返回 ErrNotSupported 视为自相矛盾，必须失败。
func TestDeclaredActionsHaveWorkingPath(t *testing.T) {
	for _, a := range Adapters() {
		t.Run(a.Name+"/"+a.Mode, func(t *testing.T) {
			h, ticket := prepare(t, a)
			caps := h.Capabilities()
			for _, spec := range actionSpecs {
				e, err := actionEffect(spec.name)
				if err != nil {
					t.Fatalf("actionEffect(%s): %v", spec.name, err)
				}
				if ticket != "" {
					e.ReplyTo = ticket
				}
				_, encErr := h.Encode(e)
				declared := caps.Actions.Supports(spec.mask)
				switch {
				case declared && encErr != nil && encodeDropsUnsupported(encErr):
					t.Errorf("动作 %s 已声明，但 Encode 返回 ErrNotSupported: %v", spec.name, encErr)
				case declared && encErr != nil:
					t.Errorf("动作 %s 已声明，但 Encode 失败: %v", spec.name, encErr)
				case !declared && encErr == nil:
					t.Logf("动作 %s 未声明但可编码（见“未声明但可编码”快照）", spec.name)
				}
			}
		})
	}
}

// TestUndeclaredActionsSnapshot 锁定未声明却可编码的动作集合。
func TestUndeclaredActionsSnapshot(t *testing.T) {
	for _, a := range Adapters() {
		t.Run(a.Name+"/"+a.Mode, func(t *testing.T) {
			h := mustNew(t, a)
			got, err := undeclaredActions(h, h.Capabilities())
			if err != nil {
				t.Fatalf("undeclaredActions: %v", err)
			}
			gotNames := make([]string, 0, len(got))
			for _, u := range got {
				gotNames = append(gotNames, u.Action)
			}
			want := append([]string(nil), knownUndeclared[a.Name+"/"+a.Mode]...)
			sort.Strings(gotNames)
			sort.Strings(want)
			if len(gotNames) != len(want) || (len(want) > 0 && !reflect.DeepEqual(gotNames, want)) {
				t.Fatalf("未声明但可编码 = %v，want %v；请修正 Capabilities()/Encode 或更新 knownUndeclared", gotNames, want)
			}
		})
	}
}

// capCheck 是“能力位 ↔ 可执行路径”的一条检查。
type capCheck struct {
	name     string
	declared func(transport.Capabilities) bool
	check    func(t *testing.T, h Handle, ticket string)
}

var capabilityChecks = []capCheck{
	{
		name:     "media_upload",
		declared: func(c transport.Capabilities) bool { return c.MediaUpload },
		check: func(t *testing.T, h Handle, ticket string) {
			const mediaURL = "https://conformance.example/media.png"
			// #371：媒体探针同时覆盖普通群聊与频道（ParentID 非空）两种会话，
			// 防止适配器只在群聊路径保留媒体、频道路径静默丢图。
			chats := []struct {
				name string
				chat event.Chat
			}{
				{"group", event.Chat{ID: "conformance-chat", IsGroup: true}},
				{"guild", event.Chat{ID: "conformance-chat", IsGroup: true, ParentID: "conformance-guild"}},
			}
			for _, tc := range chats {
				e := probeEffect()
				e.Chat = tc.chat
				e.ReplyTo = ticket
				e.Message.Segments = []event.Segment{{Type: event.SegmentImage, URL: mediaURL}}
				cmd, err := h.Encode(e)
				if err != nil {
					// 平台明确不支持该会话形态时允许返回 typed ErrNotSupported，
					// 但不能静默返回不带媒体的成功结果。
					if errors.Is(err, transport.ErrNotSupported) {
						continue
					}
					t.Fatalf("%s 媒体发送编码失败: %v", tc.name, err)
				}
				if !containsRaw(cmd, mediaURL) {
					t.Fatalf("%s 媒体 URL 没有出现在编码结果中: payload=%s headers=%v", tc.name, cmd.Payload, cmd.Headers)
				}
			}
		},
	},
	{
		name:     "multi_media",
		declared: func(c transport.Capabilities) bool { return c.MultiMedia },
		check: func(t *testing.T, h Handle, ticket string) {
			const first, second = "https://conformance.example/a.png", "https://conformance.example/b.png"
			e := probeEffect()
			e.ReplyTo = ticket
			e.Message.Segments = []event.Segment{
				{Type: event.SegmentImage, URL: first},
				{Type: event.SegmentImage, URL: second},
			}
			cmd, err := h.Encode(e)
			if err != nil {
				t.Fatalf("多媒编码失败: %v", err)
			}
			if !containsRaw(cmd, first) || !containsRaw(cmd, second) {
				t.Fatalf("多媒 URL 没有全部出现在编码结果中: payload=%s", cmd.Payload)
			}
		},
	},
	{
		name:     "buttons",
		declared: func(c transport.Capabilities) bool { return c.Buttons },
		check: func(t *testing.T, h Handle, ticket string) {
			e := probeEffect()
			e.ReplyTo = ticket
			e.Message.Buttons = []effect.Button{{ID: "conformance-button", Label: "ConformanceButton"}}
			cmd, err := h.Encode(e)
			if err != nil {
				t.Fatalf("按钮编码失败: %v", err)
			}
			if !containsRaw(cmd, "ConformanceButton") {
				t.Fatalf("按钮标签没有出现在编码结果中: payload=%s", cmd.Payload)
			}
		},
	},
	{
		name:     "embeds",
		declared: func(c transport.Capabilities) bool { return c.Embeds },
		check: func(t *testing.T, h Handle, ticket string) {
			e := probeEffect()
			e.ReplyTo = ticket
			e.Message.Embeds = []effect.Embed{{Title: "ConformanceEmbed", Description: "body"}}
			cmd, err := h.Encode(e)
			if err != nil {
				t.Fatalf("Embeds 编码失败: %v", err)
			}
			if !containsRaw(cmd, "ConformanceEmbed") {
				t.Fatalf("Embed 标题没有出现在编码结果中: payload=%s", cmd.Payload)
			}
		},
	},
	{
		name:     "ephemeral",
		declared: func(c transport.Capabilities) bool { return c.Ephemeral },
		check: func(t *testing.T, h Handle, ticket string) {
			e := probeEffect()
			e.ReplyTo = ticket
			e.Message.Ephemeral = true
			cmd, err := h.Encode(e)
			if err != nil {
				t.Fatalf("Ephemeral 编码失败: %v", err)
			}
			if !containsRaw(cmd, `"ephemeral":true`) {
				t.Fatalf("Ephemeral 标志没有进入编码结果: payload=%s", cmd.Payload)
			}
		},
	},
	{
		name:     "markdown",
		declared: func(c transport.Capabilities) bool { return c.Markdown },
		check: func(t *testing.T, h Handle, ticket string) {
			e := probeEffect()
			e.ReplyTo = ticket
			e.Message.Segments = nil
			e.Message.Markdown = "**conformance-markdown**"
			cmd, err := h.Encode(e)
			if err != nil {
				t.Fatalf("Markdown 编码失败: %v", err)
			}
			if !containsRaw(cmd, "conformance-markdown") {
				t.Fatalf("Markdown 正文没有出现在编码结果中: payload=%s", cmd.Payload)
			}
		},
	},
	{
		name:     "ark",
		declared: func(c transport.Capabilities) bool { return c.ARK },
		check: func(t *testing.T, h Handle, ticket string) {
			e := probeEffect()
			e.ReplyTo = ticket
			e.Message.Segments = nil
			e.Message.ARK = &effect.ARKCard{
				TemplateID: 23,
				Fields:     []effect.ARKField{{Key: "title", Value: "conformance-ark"}},
			}
			cmd, err := h.Encode(e)
			if err != nil {
				t.Fatalf("ARK 编码失败: %v", err)
			}
			if !containsRaw(cmd, "conformance-ark") {
				t.Fatalf("ARK 字段没有出现在编码结果中: payload=%s", cmd.Payload)
			}
		},
	},
	{
		name:     "materials",
		declared: func(c transport.Capabilities) bool { return c.Materials },
		check: func(t *testing.T, h Handle, _ string) {
			if _, ok := h.(transport.MaterialManager); !ok {
				t.Fatalf("声明 Materials 但未实现 transport.MaterialManager")
			}
		},
	},
	{
		name:     "channel_reactions",
		declared: func(c transport.Capabilities) bool { return c.ChannelReactions },
		check: func(t *testing.T, h Handle, ticket string) {
			e, err := actionEffect("react")
			if err != nil {
				t.Fatalf("ActionEffect: %v", err)
			}
			e.ReplyTo = ticket
			if _, err := h.Encode(e); err != nil {
				t.Fatalf("频道消息回应编码失败: %v", err)
			}
			// 普通群聊没有回应接口，必须让调用方能用 errors.Is 降级。
			group := e
			group.Chat = event.Chat{ID: "conformance-chat", IsGroup: true}
			if _, err := h.Encode(group); !errors.Is(err, transport.ErrNotSupported) {
				t.Fatalf("普通群聊回应 err = %v，want ErrNotSupported", err)
			}
		},
	},
	{
		name:     "shardable",
		declared: func(c transport.Capabilities) bool { return c.Shardable },
		check: func(t *testing.T, h Handle, _ string) {
			s, ok := h.(sharder)
			if !ok {
				t.Fatalf("声明 Shardable 但未实现 Shard()")
			}
			// Shardable 表示“支持分片”，不代表当前已经完成分片：Discord 只有连上
			// gateway 后才拿到真实 shard id/count，未连接时必须返回 0/1/false。
			id, total, sharded := s.Shard()
			if total < 1 {
				t.Fatalf("Shard() total = %d，want >= 1", total)
			}
			if id < 0 || id >= total {
				t.Fatalf("Shard() id = %d，total = %d，want 0 <= id < total", id, total)
			}
			if sharded && total < 2 {
				t.Fatalf("Shard() 报告分片但 total = %d，want >= 2", total)
			}
			if sharded {
				t.Logf("Shard() = %d/%d", id, total)
			}
		},
	},
	{
		name:     "forward",
		declared: func(c transport.Capabilities) bool { return c.Forward },
		check: func(t *testing.T, h Handle, ticket string) {
			resolver, hasResolver := h.(transport.ForwardResolver)
			e := probeEffect()
			e.ReplyTo = ticket
			e.Message.Forward = []effect.ForwardNode{{
				Name:     "conformance-node",
				Segments: []event.Segment{{Type: event.SegmentText, Text: "conformance-forward-body"}},
			}}
			cmd, err := h.Encode(e)
			if err != nil {
				// 规范允许“只有展开（ResolveForward）、没有出站合并转发”的适配器。
				if hasResolver && resolver != nil {
					t.Logf("仅实现 ResolveForward，出站合并转发不可用: %v", err)
					return
				}
				t.Fatalf("合并转发编码失败: %v", err)
			}
			if !containsRaw(cmd, "conformance-forward-body") {
				t.Fatalf("合并转发正文没有出现在编码结果中: payload=%s", cmd.Payload)
			}
		},
	},
	{
		name:     "stream",
		declared: func(c transport.Capabilities) bool { return c.Stream },
		check: func(t *testing.T, h Handle, ticket string) {
			e := probeEffect()
			e.ReplyTo = ticket
			e.Message.Stream = &effect.StreamSpec{ID: "conformance-stream", Seq: 0, Final: true}
			e.Message.Segments = []event.Segment{{Type: event.SegmentText, Text: "conformance-body"}}
			cmd, err := h.Encode(e)
			if err != nil {
				t.Fatalf("流式编码失败: %v", err)
			}
			// 平台原生流式消息必须承载在 "stream" 对象里（企业微信 msgtype=stream），
			// 只出现正文不算：那可能只是把流式当普通消息发送。
			var body map[string]any
			if err := jsonx.Unmarshal(cmd.Payload, &body); err != nil {
				t.Fatalf("流式 payload 不是 JSON: %v (%s)", err, cmd.Payload)
			}
			stream, ok := body["stream"].(map[string]any)
			if !ok {
				t.Fatalf("流式 payload 缺少 stream 对象: %s", cmd.Payload)
			}
			if stream["id"] == nil || stream["id"] == "" {
				t.Fatalf("流式 payload 缺少 stream.id: %s", cmd.Payload)
			}
			content, _ := stream["content"].(string)
			if !strings.Contains(content, "conformance-body") {
				t.Fatalf("流式 payload 缺少累计快照正文: %s", cmd.Payload)
			}
			if !containsRaw(cmd, "stream") {
				t.Fatalf("流式标记没有出现在 headers 中: %v", cmd.Headers)
			}
		},
	},
	{
		name:     "quote_enrich",
		declared: func(c transport.Capabilities) bool { return c.QuoteEnrich },
		check: func(t *testing.T, h Handle, _ string) {
			t.Fatalf("QuoteEnrich 依赖平台 get_msg 回查，必须在 descriptor.Unverified 中说明原因")
		},
	},
	{
		name:     "group_files",
		declared: func(c transport.Capabilities) bool { return c.GroupFiles },
		check: func(t *testing.T, h Handle, _ string) {
			if _, ok := h.(transport.GroupFileManager); !ok {
				t.Fatalf("声明 GroupFiles 但未实现 transport.GroupFileManager")
			}
		},
	},
	{
		name:     "group_folders",
		declared: func(c transport.Capabilities) bool { return c.GroupFolders },
		check: func(t *testing.T, h Handle, _ string) {
			if _, ok := h.(transport.GroupFolderManager); !ok {
				t.Fatalf("声明 GroupFolders 但未实现 transport.GroupFolderManager")
			}
			if _, ok := h.(transport.GroupFileMover); !ok {
				t.Fatalf("声明 GroupFolders 但未实现 transport.GroupFileMover")
			}
		},
	},
	{
		name:     "guild_roles",
		declared: func(c transport.Capabilities) bool { return c.GuildRoles },
		check: func(t *testing.T, h Handle, _ string) {
			if _, ok := h.(transport.RoleManager); !ok {
				t.Fatalf("声明 GuildRoles 但未实现 transport.RoleManager")
			}
		},
	},
	{
		name:     "proxy_fetch",
		declared: func(c transport.Capabilities) bool { return c.ProxyFetch },
		check: func(t *testing.T, h Handle, _ string) {
			if _, ok := h.(transport.ProxyFetcher); !ok {
				t.Fatalf("声明 ProxyFetch 但未实现 transport.ProxyFetcher")
			}
		},
	},
	{
		name:     "meta_api",
		declared: func(c transport.Capabilities) bool { return c.MetaAPI },
		check: func(t *testing.T, h Handle, _ string) {
			if _, ok := h.(transport.MetaProvider); !ok {
				t.Fatalf("声明 MetaAPI 但未实现 transport.MetaProvider")
			}
		},
	},
	{
		name:     "internal_api",
		declared: func(c transport.Capabilities) bool { return c.InternalAPI },
		check: func(t *testing.T, h Handle, _ string) {
			if _, ok := h.(transport.InternalCaller); !ok {
				t.Fatalf("声明 InternalAPI 但未实现 transport.InternalCaller")
			}
		},
	},
	{
		name:     "ocr",
		declared: func(c transport.Capabilities) bool { return c.OCR },
		check: func(t *testing.T, h Handle, _ string) {
			if _, ok := h.(transport.OCRService); !ok {
				t.Fatalf("声明 OCR 但未实现 transport.OCRService")
			}
		},
	},
}

// TestCapabilityPaths 逐能力位验证“声明 ⇒ 有可执行路径”。
func TestCapabilityPaths(t *testing.T) {
	for _, a := range Adapters() {
		t.Run(a.Name+"/"+a.Mode, func(t *testing.T) {
			h, ticket := prepare(t, a)
			caps := h.Capabilities()
			for _, check := range capabilityChecks {
				if !check.declared(caps) {
					continue
				}
				if reason, ok := unverifiedReason(a, check.name); ok {
					t.Logf("能力 %s 未验证：%s", check.name, reason)
					continue
				}
				check := check
				t.Run(check.name, func(t *testing.T) {
					check.check(t, h, ticket)
				})
			}
		})
	}
}

// TestCapabilityCoverage 保证新增能力位不会悄悄绕过套件。
func TestCapabilityCoverage(t *testing.T) {
	checked := make(map[string]bool, len(capabilityChecks))
	for _, check := range capabilityChecks {
		checked[check.name] = true
	}

	for _, a := range Adapters() {
		t.Run(a.Name+"/"+a.Mode, func(t *testing.T) {
			h := mustNew(t, a)
			caps := h.Capabilities()
			// ActionMask 只允许已知位；新增位必须先在这里登记检查方式。
			known := transport.CapTyping
			for _, spec := range actionSpecs {
				known |= spec.mask
			}
			if unknown := caps.Actions &^ known; unknown != 0 {
				t.Errorf("未登记的 ActionMask 位 0x%x：请补 actionSpecs/检查后再声明", uint32(unknown))
			}
			// CapTyping 没有 effect.Action，由 TypingNotifier 承担。
			if caps.Actions.Supports(transport.CapTyping) {
				if _, ok := h.(transport.TypingNotifier); !ok {
					t.Errorf("声明 CapTyping 但未实现 transport.TypingNotifier")
				}
			}
			for _, spec := range flagSpecs {
				if !spec.get(caps) {
					continue
				}
				if !checked[spec.name] {
					t.Errorf("能力位 %s 已声明但没有一致性检查：请在 capabilityChecks 里补路径（确实无法用 mock 验证时，再由 descriptor.Unverified 说明原因）", spec.name)
				}
			}
			// Passive/AckDeadline 是数值声明，mock 只能验证“有 ticket”，
			// 是否在平台侧过期只能靠文档，所以必须显式登记。
			if caps.Passive.MaxAge > 0 || caps.Passive.MaxReplies > 0 {
				if _, ok := unverifiedReason(a, "passive_window"); !ok {
					t.Errorf("声明了被动窗口，但没有在 Unverified 中说明无法用 mock 验证的原因")
				}
			}
			if caps.AckDeadline > 0 {
				if _, ok := unverifiedReason(a, "ack_deadline"); !ok {
					t.Errorf("声明了 AckDeadline，但没有在 Unverified 中说明验证方式")
				}
			}
		})
	}
}

func unverifiedReason(a Adapter, capability string) (string, bool) {
	for _, u := range a.Unverified {
		if u.Capability == capability {
			return u.Reason, true
		}
	}
	return "", false
}

// TestDecodeFixtures 校验每个模式都能把真实 wire 样本解成期望事件。
func TestDecodeFixtures(t *testing.T) {
	for _, a := range Adapters() {
		t.Run(a.Name+"/"+a.Mode, func(t *testing.T) {
			if len(a.Decode) == 0 {
				t.Fatalf("没有登记入站样本：新 wire 形状必须补 fixture")
			}
			h := mustNew(t, a)
			for _, f := range a.Decode {
				t.Run(f.Name, func(t *testing.T) {
					ev, err := h.Decode(fixtureDelivery(a, f))
					if err != nil {
						t.Fatalf("Decode: %v", err)
					}
					if ev.Platform != a.Name {
						t.Errorf("Platform = %q，want %q", ev.Platform, a.Name)
					}
					if ev.Kind != f.Kind {
						t.Errorf("Kind = %q，want %q", ev.Kind, f.Kind)
					}
					if ev.Chat.ID != f.ChatID {
						t.Errorf("Chat.ID = %q，want %q", ev.Chat.ID, f.ChatID)
					}
					if ev.Chat.IsGroup != f.ChatIsGroup {
						t.Errorf("Chat.IsGroup = %v，want %v", ev.Chat.IsGroup, f.ChatIsGroup)
					}
					if f.ParentID != "" && ev.Chat.ParentID != f.ParentID {
						t.Errorf("Chat.ParentID = %q，want %q", ev.Chat.ParentID, f.ParentID)
					}
					if ev.Sender.ID != f.SenderID {
						t.Errorf("Sender.ID = %q，want %q", ev.Sender.ID, f.SenderID)
					}
					if f.SenderName != "" && ev.Sender.DisplayName != f.SenderName {
						t.Errorf("Sender.DisplayName = %q，want %q", ev.Sender.DisplayName, f.SenderName)
					}
					if f.SegmentCount > 0 && len(ev.Segments) != f.SegmentCount {
						t.Errorf("len(Segments) = %d，want %d（%+v）", len(ev.Segments), f.SegmentCount, ev.Segments)
					}
					if f.FirstSegment != "" {
						if len(ev.Segments) == 0 || ev.Segments[0].Type != f.FirstSegment {
							t.Errorf("Segments[0].Type = %v，want %v", ev.Segments, f.FirstSegment)
						}
					}
				})
			}
		})
	}
}

// TestDecodeEncodeReplyRoundTrip 锁定“入站样本 → 被动回复编码”的闭环。
//
// Decode 得到的 receipt 是适配器自己的被动回复凭据（QQ msg_id、Discord
// interaction token、WeChat req_id/response_url 等）；用它编码一次发送必须成功，
// 否则被动回复链路在声明层面就是断的。
func TestDecodeEncodeReplyRoundTrip(t *testing.T) {
	for _, a := range Adapters() {
		t.Run(a.Name+"/"+a.Mode, func(t *testing.T) {
			h, ticket := prepare(t, a)
			if ticket == "" {
				t.Skip("适配器没有被动回复凭据")
			}
			e := probeEffect()
			e.ReplyTo = ticket
			if _, err := h.Encode(e); err != nil {
				t.Fatalf("被动回复编码失败: %v", err)
			}
		})
	}
}

// unsupportedCase 是“平台明确不支持”的调用。
type unsupportedCase struct {
	name  string
	build func(t *testing.T) Handle
	call  func(context.Context, Handle) error
}

// TestTypedUnsupportedManagement 验证不支持的管理调用返回 ErrNotSupported。
func TestTypedUnsupportedManagement(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cases := []unsupportedCase{
		{
			name:  "onebot/offline-group-info",
			build: func(t *testing.T) Handle { return newOneBotHandle(t) },
			call: func(ctx context.Context, h Handle) error {
				p, ok := h.(transport.GroupInfoProvider)
				if !ok {
					return errors.New("未实现 GroupInfoProvider")
				}
				_, err := p.GetGroupInfo(ctx, "g1")
				return err
			},
		},
		{
			name:  "onebot/offline-forward-resolve",
			build: func(t *testing.T) Handle { return newOneBotHandle(t) },
			call: func(ctx context.Context, h Handle) error {
				r, ok := h.(transport.ForwardResolver)
				if !ok {
					return errors.New("未实现 ForwardResolver")
				}
				_, err := r.ResolveForward(ctx, "fwd-1")
				return err
			},
		},
		{
			name:  "onebot/offline-ocr",
			build: func(t *testing.T) Handle { return newOneBotHandle(t) },
			call: func(ctx context.Context, h Handle) error {
				o, ok := h.(transport.OCRService)
				if !ok {
					return errors.New("未实现 OCRService")
				}
				_, err := o.OCRImage(ctx, "a.png")
				return err
			},
		},
		{
			name:  "discord/set-admin",
			build: func(t *testing.T) Handle { return mustNew(t, discordGatewayAdapter()) },
			call: func(ctx context.Context, h Handle) error {
				g, ok := h.(transport.GroupManager)
				if !ok {
					return errors.New("未实现 GroupManager")
				}
				return g.SetAdmin(ctx, "g1", "u1", true)
			},
		},
		{
			name:  "discord/mute-all",
			build: func(t *testing.T) Handle { return mustNew(t, discordGatewayAdapter()) },
			call: func(ctx context.Context, h Handle) error {
				m, ok := h.(transport.AutoModerator)
				if !ok {
					return errors.New("未实现 AutoModerator")
				}
				return m.MuteAll(ctx, "g1", true)
			},
		},
		{
			name:  "satori/set-admin",
			build: func(t *testing.T) Handle { return mustNew(t, satoriWSAdapter()) },
			call: func(ctx context.Context, h Handle) error {
				g, ok := h.(transport.GroupManager)
				if !ok {
					return errors.New("未实现 GroupManager")
				}
				return g.SetAdmin(ctx, "g1", "u1", true)
			},
		},
		{
			name:  "satori/mute-all",
			build: func(t *testing.T) Handle { return mustNew(t, satoriWSAdapter()) },
			call: func(ctx context.Context, h Handle) error {
				m, ok := h.(transport.AutoModerator)
				if !ok {
					return errors.New("未实现 AutoModerator")
				}
				return m.MuteAll(ctx, "g1", true)
			},
		},
		{
			name:  "satori/empty-role-patch",
			build: func(t *testing.T) Handle { return mustNew(t, satoriWSAdapter()) },
			call: func(ctx context.Context, h Handle) error {
				r, ok := h.(transport.RoleManager)
				if !ok {
					return errors.New("未实现 RoleManager")
				}
				return r.UpdateGuildRole(ctx, "g1", "r1", transport.RolePatch{})
			},
		},
		{
			name:  "satori/404-meta",
			build: func(t *testing.T) Handle { return newSatori404Handle(t) },
			call: func(ctx context.Context, h Handle) error {
				m, ok := h.(transport.MetaProvider)
				if !ok {
					return errors.New("未实现 MetaProvider")
				}
				_, err := m.Meta(ctx)
				return err
			},
		},
		{
			name:  "satori/404-internal-call",
			build: func(t *testing.T) Handle { return newSatori404Handle(t) },
			call: func(ctx context.Context, h Handle) error {
				c, ok := h.(transport.InternalCaller)
				if !ok {
					return errors.New("未实现 InternalCaller")
				}
				_, err := c.InternalCall(ctx, "channels/1", nil)
				return err
			},
		},
		{
			name:  "qq/set-admin",
			build: func(t *testing.T) Handle { return mustNew(t, qqWebhookAdapter()) },
			call: func(ctx context.Context, h Handle) error {
				g, ok := h.(transport.GroupManager)
				if !ok {
					return errors.New("未实现 GroupManager")
				}
				return g.SetAdmin(ctx, "g1", "u1", true)
			},
		},
		{
			name:  "qq/mute-all",
			build: func(t *testing.T) Handle { return mustNew(t, qqWebhookAdapter()) },
			call: func(ctx context.Context, h Handle) error {
				m, ok := h.(transport.AutoModerator)
				if !ok {
					return errors.New("未实现 AutoModerator")
				}
				return m.MuteAll(ctx, "g1", true)
			},
		},
		{
			name:  "qq/joined-groups",
			build: func(t *testing.T) Handle { return mustNew(t, qqWebhookAdapter()) },
			call: func(ctx context.Context, h Handle) error {
				p, ok := h.(transport.GroupInfoProvider)
				if !ok {
					return errors.New("未实现 GroupInfoProvider")
				}
				_, err := p.GetJoinedGroups(ctx)
				return err
			},
		},
		{
			name:  "milky/404-group-files",
			build: func(t *testing.T) Handle { return newMilky404Handle(t) },
			call: func(ctx context.Context, h Handle) error {
				f, ok := h.(transport.GroupFileManager)
				if !ok {
					return errors.New("未实现 GroupFileManager")
				}
				_, err := f.ListGroupFiles(ctx, "20002", "")
				return err
			},
		},
		{
			name:  "milky/404-resolve-forward",
			build: func(t *testing.T) Handle { return newMilky404Handle(t) },
			call: func(ctx context.Context, h Handle) error {
				r, ok := h.(transport.ForwardResolver)
				if !ok {
					return errors.New("未实现 ForwardResolver")
				}
				_, err := r.ResolveForward(ctx, "fwd-1")
				return err
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := tc.build(t)
			err := tc.call(ctx, h)
			if err == nil {
				t.Fatalf("调用成功，want ErrNotSupported")
			}
			if !errors.Is(err, transport.ErrNotSupported) {
				t.Fatalf("err = %v，want errors.Is(err, transport.ErrNotSupported)", err)
			}
		})
	}
}

func newOneBotHandle(t *testing.T) Handle {
	t.Helper()
	a, err := onebot.New(onebot.Config{
		Account:    account("onebot"),
		ListenAddr: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatalf("onebot.New: %v", err)
	}
	return a
}

func newMilky404Handle(t *testing.T) Handle {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	a, err := milky.New(milky.Config{Account: account("milky"), BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("milky.New: %v", err)
	}
	return a
}

func newSatori404Handle(t *testing.T) Handle {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	a, err := satori.New(satori.Config{
		Account:   account("satori"),
		ServerURL: srv.URL,
		Token:     "conformance-token",
	})
	if err != nil {
		t.Fatalf("satori.New: %v", err)
	}
	return a
}

// TestWeChatModeDependence 逐模式验证 WeChat 的能力差异。
func TestWeChatModeDependence(t *testing.T) {
	wsRow := wechatWSAdapter()
	hookRow := wechatWebhookAdapter()

	wsHandle, wsTicket := prepare(t, wsRow)
	hookHandle, hookTicket := prepare(t, hookRow)
	wsCaps, hookCaps := wsHandle.Capabilities(), hookHandle.Capabilities()

	if !wsCaps.MediaUpload || !wsCaps.Stream || wsCaps.MaxMediaBytes <= 0 {
		t.Fatalf("wechat ws 必须声明媒体上传/流式: %+v", wsCaps)
	}
	if hookCaps.MediaUpload || hookCaps.Stream || hookCaps.MaxMediaBytes != 0 {
		t.Fatalf("wechat webhook 不应声明媒体上传/流式: %+v", hookCaps)
	}
	if wsTicket == "" || hookTicket == "" {
		t.Fatalf("wechat ticket 为空：ws=%q webhook=%q", wsTicket, hookTicket)
	}

	// ws：流式帧必须带 stream 标记，且媒体走 media_url 头。
	e := probeEffect()
	e.ReplyTo = wsTicket
	e.Message.Stream = &effect.StreamSpec{ID: "conformance", Seq: 0, Final: true}
	cmd, err := wsHandle.Encode(e)
	if err != nil {
		t.Fatalf("ws 流式编码: %v", err)
	}
	var streamBody struct {
		MsgType string `json:"msgtype"`
		Stream  struct {
			ID     string `json:"id"`
			Finish bool   `json:"finish"`
		} `json:"stream"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &streamBody); err != nil {
		t.Fatalf("ws 流式 payload 不是 JSON: %v (%s)", err, cmd.Payload)
	}
	if streamBody.MsgType != "stream" || streamBody.Stream.ID == "" || !streamBody.Stream.Finish {
		t.Fatalf("ws 流式 payload = %s，want msgtype=stream 且带 id/finish", cmd.Payload)
	}
	e = probeEffect()
	e.ReplyTo = wsTicket
	e.Message.Segments = []event.Segment{{Type: event.SegmentImage, URL: "https://conformance.example/m.png"}}
	cmd, err = wsHandle.Encode(e)
	if err != nil {
		t.Fatalf("ws 媒体编码: %v", err)
	}
	if cmd.Headers["media_url"] != "https://conformance.example/m.png" {
		t.Fatalf("ws 媒体头 = %v，want media_url", cmd.Headers)
	}

	// webhook：没有 ticket 必须报被动窗口过期；有 ticket 走 response_url；
	// 媒体在 webhook 模式不支持。
	e = probeEffect()
	if _, err := hookHandle.Encode(e); !errors.Is(err, effect.ErrReplyWindowExpired) {
		t.Fatalf("webhook 无 ticket err = %v，want ErrReplyWindowExpired", err)
	}
	e.ReplyTo = hookTicket
	cmd, err = hookHandle.Encode(e)
	if err != nil {
		t.Fatalf("webhook 被动回复编码: %v", err)
	}
	if cmd.Headers["response_url"] == "" {
		t.Fatalf("webhook 被动回复缺少 response_url 头: %v", cmd.Headers)
	}
	e.Message.Segments = []event.Segment{{Type: event.SegmentImage, URL: "https://conformance.example/m.png"}}
	if _, err := hookHandle.Encode(e); err == nil {
		t.Fatalf("webhook 模式媒体编码应当失败")
	}
}

// TestDiscordInteractionRoundTrip 验证 interactions 模式解码交互后能编码 followup。
func TestDiscordInteractionRoundTrip(t *testing.T) {
	a := discordInteractionsAdapter()
	h := mustNew(t, a)
	d := fixtureDelivery(a, a.Decode[0])
	if _, err := h.Decode(d); err != nil {
		t.Fatalf("Decode: %v", err)
	}
	e := probeEffect()
	e.ReplyTo = string(d.Receipt)
	e.Message.Ephemeral = true
	cmd, err := h.Encode(e)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var call struct {
		Method  string         `json:"method"`
		Message effect.Message `json:"message"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
		t.Fatalf("payload 不是 JSON: %v (%s)", err, cmd.Payload)
	}
	if call.Method != "followup" {
		t.Fatalf("interaction 回复 method = %q，want followup", call.Method)
	}
	if !call.Message.Ephemeral {
		t.Fatalf("interaction 回复丢失 Ephemeral: %s", cmd.Payload)
	}
}

// TestMatrixRows 校验矩阵覆盖全部平台且稳定。
func TestMatrixRows(t *testing.T) {
	rows, err := Matrix()
	if err != nil {
		t.Fatalf("Matrix: %v", err)
	}
	if len(rows) != len(Adapters()) {
		t.Fatalf("矩阵 %d 行，want %d", len(rows), len(Adapters()))
	}
	platforms := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		platforms[row.Adapter] = struct{}{}
		if row.Mode == "" {
			t.Errorf("%s 缺少模式", row.Adapter)
		}
		if !reflect.DeepEqual(row.Actions, actions(row.Caps)) {
			t.Errorf("%s/%s Actions 与 Caps 不一致", row.Adapter, row.Mode)
		}
		if !reflect.DeepEqual(row.Flags, flags(row.Caps)) {
			t.Errorf("%s/%s Flags 与 Caps 不一致", row.Adapter, row.Mode)
		}
	}
	for _, platform := range []string{"onebot", "telegram", "discord", "milky", "satori", "qq", "wechat", "terminal"} {
		if _, ok := platforms[platform]; !ok {
			t.Errorf("矩阵缺少平台 %s", platform)
		}
	}
	if len(platforms) != 8 {
		t.Errorf("矩阵平台数 = %d，want 8: %v", len(platforms), platforms)
	}

	again, err := Matrix()
	if err != nil {
		t.Fatalf("Matrix: %v", err)
	}
	if !reflect.DeepEqual(rows, again) {
		t.Fatalf("Matrix 不稳定")
	}
}

// newWeChatWSMock 启动最小 WeCom 长连接服务端：回执订阅帧，再推送一条回调。
func newWeChatWSMock(t *testing.T, payload string) string {
	t.Helper()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var frame struct {
				Cmd     string `json:"cmd"`
				Headers struct {
					ReqID string `json:"req_id"`
				} `json:"headers"`
			}
			if err := jsonx.Unmarshal(data, &frame); err != nil {
				continue
			}
			if frame.Cmd != "aibot_subscribe" {
				continue
			}
			receipt, err := jsonx.Marshal(map[string]any{
				"headers": map[string]string{"req_id": frame.Headers.ReqID},
			})
			if err != nil {
				return
			}
			if err := conn.WriteMessage(websocket.TextMessage, receipt); err != nil {
				return
			}
			break
		}
		callback, err := jsonx.Marshal(map[string]any{
			"cmd": "aibot_msg_callback",
			"headers": map[string]string{
				"req_id": "conformance-req",
				"msg_id": "m1",
			},
			"body": jsonx.RawMessage(payload),
		})
		if err != nil {
			return
		}
		if err := conn.WriteMessage(websocket.TextMessage, callback); err != nil {
			return
		}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http") + "/"
}

// weChatWebhookReceipt 通过加密回调换取 response_url 的被动回复凭据。
func weChatWebhookReceipt(t *testing.T, h Handle) string {
	t.Helper()
	live, ok := h.(liveAdapter)
	if !ok {
		t.Fatalf("wechat webhook 没有实现 Connect/Recv/Addr/Close: %T", h)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	if err := live.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		_ = live.Close(closeCtx)
	})

	payload := `{"msgid":"m1","create_time":1700000000,"chatid":"g1","chattype":"group",` +
		`"from":{"userid":"u1"},"response_url":"https://conformance.example/response",` +
		`"msgtype":"text","text":{"content":"/ping"}}`
	encrypted, signature, since, nonce := encryptWeChatPayload(t, payload)
	body, err := jsonx.Marshal(map[string]string{"encrypt": encrypted})
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	query := url.Values{}
	query.Set("msg_signature", signature)
	query.Set("timestamp", since)
	query.Set("nonce", nonce)
	resp, err := http.Post(
		"http://"+live.Addr()+"/wechat/webhook?"+query.Encode(),
		"application/json",
		bytes.NewReader(body),
	)
	if err != nil {
		t.Fatalf("POST webhook: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("webhook status = %d，want 200", resp.StatusCode)
	}
	items, err := live.Recv(ctx)
	if err != nil {
		t.Fatalf("Recv: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("Recv = %d 条，want 1", len(items))
	}
	return string(items[0].Receipt)
}

func encryptWeChatPayload(t *testing.T, plain string) (encrypted, signature, since, nonce string) {
	t.Helper()
	key, err := base64.StdEncoding.DecodeString(wechatConformanceAESKey)
	if err != nil || len(key) != 32 {
		t.Fatalf("encoding aes key 非法: %v", err)
	}
	// 企业微信结构：16 字节随机前缀 + 4 字节大端正文长度 + 正文，再按 32 字节补位。
	body := make([]byte, 0, 16+4+len(plain)+32)
	body = append(body, bytes.Repeat([]byte{0x42}, 16)...)
	var length [4]byte
	binary.BigEndian.PutUint32(length[:], uint32(len(plain)))
	body = append(body, length[:]...)
	body = append(body, plain...)
	if pad := 32 - len(body)%32; pad != 0 {
		body = append(body, bytes.Repeat([]byte{byte(pad)}, pad)...)
	} else {
		body = append(body, bytes.Repeat([]byte{32}, 32)...)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("aes: %v", err)
	}
	out := make([]byte, len(body))
	cipher.NewCBCEncrypter(block, key[:aes.BlockSize]).CryptBlocks(out, body)
	encrypted = base64.StdEncoding.EncodeToString(out)

	since, nonce = "1700000001", "conformance-nonce"
	parts := []string{wechatConformanceToken, since, nonce, encrypted}
	sort.Strings(parts)
	sum := sha1.Sum([]byte(strings.Join(parts, "")))
	return encrypted, hex.EncodeToString(sum[:]), since, nonce
}
