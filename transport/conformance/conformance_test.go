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
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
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
	"telegram/webhook": {"mute", "kick"},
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

// TestActionPrerequisitesRejectMissingFields 验证每个动作缺少必要输入时必须失败，
// 不能编码出缺少 message_id / target / group / emoji 或空正文的请求。
func TestActionPrerequisitesRejectMissingFields(t *testing.T) {
	cases := []struct {
		name   string
		action string
		mutate func(*effect.Effect)
	}{
		{"send/empty", "send", func(e *effect.Effect) { e.Message = effect.Message{} }},
		{"edit/missing-message-id", "edit", func(e *effect.Effect) { e.Message.MessageID = "" }},
		{"delete/missing-message-id", "delete", func(e *effect.Effect) { e.Message.MessageID = "" }},
		{"react/missing-message-id", "react", func(e *effect.Effect) { e.Message.MessageID = "" }},
		{"react/missing-emoji", "react", func(e *effect.Effect) { e.Message.Segments = nil }},
		{"mute/missing-target", "mute", func(e *effect.Effect) { e.Target = "" }},
		{"mute/without-group", "mute", func(e *effect.Effect) {
			e.Chat = event.Chat{ID: "conformance-chat"}
		}},
		{"kick/missing-target", "kick", func(e *effect.Effect) { e.Target = "" }},
		{"kick/without-group", "kick", func(e *effect.Effect) {
			e.Chat = event.Chat{ID: "conformance-chat"}
		}},
	}
	for _, a := range Adapters() {
		t.Run(a.Name+"/"+a.Mode, func(t *testing.T) {
			h, ticket := prepare(t, a)
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					e, err := actionEffect(tc.action)
					if err != nil {
						t.Fatalf("actionEffect(%s): %v", tc.action, err)
					}
					if ticket != "" {
						e.ReplyTo = ticket
					}
					tc.mutate(&e)
					if _, err := h.Encode(e); err == nil {
						t.Fatalf("缺少前置条件的 %s 被成功编码", tc.name)
					}
				})
			}
		})
	}
}

// TestUnsupportedActionsReturnTypedError 要求未支持的动作必须能用
// errors.Is(err, transport.ErrNotSupported) 识别，而不是普通 error。
func TestUnsupportedActionsReturnTypedError(t *testing.T) {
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
				if encErr == nil {
					continue
				}
				if !encodeDropsUnsupported(encErr) {
					t.Errorf("动作 %s 失败但不是 typed ErrNotSupported（declared=%v）: %v",
						spec.name, caps.Actions.Supports(spec.mask), encErr)
				}
			}
			unknown := effect.Effect{
				ID:       "conformance-unknown",
				DedupKey: "conformance-unknown",
				ShardKey: "conformance-shard",
				Action:   effect.Action("conformance-unknown"),
				Chat:     event.Chat{ID: "conformance-chat", IsGroup: true},
				Message:  effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "x"}}},
			}
			if ticket != "" {
				unknown.ReplyTo = ticket
			}
			if _, err := h.Encode(unknown); err == nil || !encodeDropsUnsupported(err) {
				t.Errorf("未知动作 err = %v，want errors.Is(err, transport.ErrNotSupported)", err)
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
	check    func(t *testing.T, a Adapter, h Handle, ticket string)
}

// decodeCommandPayload 断言编码结果是合法 JSON 并解出结构化字段。
func decodeCommandPayload(t *testing.T, cmd transport.RawCommand, out any) {
	t.Helper()
	if len(cmd.Payload) == 0 {
		t.Fatalf("编码 payload 为空")
	}
	if err := jsonx.Unmarshal(cmd.Payload, out); err != nil {
		t.Fatalf("编码 payload 不是 JSON: %v (%s)", err, cmd.Payload)
	}
}

// assertStructuredMedia 按平台校验媒体 URL 落在正确的结构化字段/头里。
func assertStructuredMedia(t *testing.T, platform, chatName string, cmd transport.RawCommand, mediaURL string, chat event.Chat) {
	t.Helper()
	switch platform {
	case "onebot":
		var call struct {
			Action string `json:"action"`
			Params struct {
				Message []struct {
					Type string            `json:"type"`
					Data map[string]string `json:"data"`
				} `json:"message"`
			} `json:"params"`
		}
		decodeCommandPayload(t, cmd, &call)
		if call.Action != "send_group_msg" || len(call.Params.Message) != 1 ||
			call.Params.Message[0].Type != "image" || call.Params.Message[0].Data["file"] != mediaURL {
			t.Fatalf("%s 媒体编码结构不对: %s", chatName, cmd.Payload)
		}
	case "telegram":
		var call struct {
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		decodeCommandPayload(t, cmd, &call)
		if call.Method != "sendPhoto" || call.Params["photo"] != mediaURL {
			t.Fatalf("%s 媒体编码结构不对: %s", chatName, cmd.Payload)
		}
	case "discord":
		var call struct {
			Method string `json:"method"`
			Params struct {
				Content string `json:"content"`
			} `json:"params"`
		}
		decodeCommandPayload(t, cmd, &call)
		if (call.Method != "send" && call.Method != "followup") || strings.TrimSpace(call.Params.Content) != mediaURL {
			t.Fatalf("%s 媒体编码结构不对: %s", chatName, cmd.Payload)
		}
	case "milky":
		var call struct {
			Method string `json:"method"`
			Params struct {
				Message []struct {
					Type string `json:"type"`
					Data struct {
						URI        string `json:"uri"`
						ResourceID string `json:"resource_id"`
					} `json:"data"`
				} `json:"message"`
			} `json:"params"`
		}
		decodeCommandPayload(t, cmd, &call)
		if call.Method != "send_group_message" || len(call.Params.Message) != 1 ||
			call.Params.Message[0].Type != "image" || call.Params.Message[0].Data.URI != mediaURL ||
			call.Params.Message[0].Data.ResourceID != "" {
			t.Fatalf("%s 媒体编码结构不对: %s", chatName, cmd.Payload)
		}
	case "satori":
		var call struct {
			Method string `json:"method"`
			Params struct {
				Content string `json:"content"`
			} `json:"params"`
		}
		decodeCommandPayload(t, cmd, &call)
		want := `<img src="` + mediaURL + `"/>`
		if call.Method != "message.create" || call.Params.Content != want {
			t.Fatalf("%s 媒体编码结构不对: %s", chatName, cmd.Payload)
		}
	case "qq":
		var call struct {
			Method string `json:"method"`
			Path   string `json:"path"`
			Params struct {
				MsgType  int    `json:"msg_type"`
				MediaURL string `json:"media_url"`
				Image    string `json:"image"`
			} `json:"params"`
		}
		decodeCommandPayload(t, cmd, &call)
		if chat.ParentID != "" {
			if call.Method != "POST" || call.Path != "/channels/"+chat.ID+"/messages" ||
				call.Params.Image != mediaURL || call.Params.MsgType != 0 {
				t.Fatalf("%s 频道媒体编码结构不对: %s", chatName, cmd.Payload)
			}
		} else if call.Method != "send_media" || call.Path != "/v2/groups/"+chat.ID+"/messages" ||
			call.Params.MediaURL != mediaURL {
			t.Fatalf("%s 群媒体编码结构不对: %s", chatName, cmd.Payload)
		}
	case "wechat":
		if cmd.Headers["media_url"] != mediaURL || cmd.Headers["media_type"] != "image" {
			t.Fatalf("%s 媒体编码头不对: %v", chatName, cmd.Headers)
		}
	default:
		t.Fatalf("未覆盖的平台媒体结构化断言: %s", platform)
	}
}

var capabilityChecks = []capCheck{
	{
		name:     "media_upload",
		declared: func(c transport.Capabilities) bool { return c.MediaUpload },
		check: func(t *testing.T, a Adapter, h Handle, ticket string) {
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
					t.Fatalf("%s 媒体发送编码失败: %v", tc.name, err)
				}
				assertStructuredMedia(t, a.Name, tc.name, cmd, mediaURL, tc.chat)
			}
		},
	},
	{
		name:     "media_download",
		declared: func(c transport.Capabilities) bool { return c.MediaDownload },
		check: func(t *testing.T, a Adapter, h Handle, _ string) {
			if _, ok := h.(transport.MediaDownloader); !ok {
				t.Fatalf("声明 MediaDownload 但未实现 transport.MediaDownloader")
			}
			if len(a.MediaFixtures) == 0 {
				t.Fatalf("声明 MediaDownload 但 descriptor 没有登记 MediaFixtures")
			}
		},
	},
	{
		name:     "multi_media",
		declared: func(c transport.Capabilities) bool { return c.MultiMedia },
		check: func(t *testing.T, a Adapter, h Handle, ticket string) {
			const first, second = "https://conformance.example/a.png", "https://conformance.example/b.png"
			type mediaCall struct {
				Method string `json:"method"`
				Params struct {
					Content   string   `json:"content"`
					FilePath  string   `json:"file_path"`
					FilePaths []string `json:"file_paths"`
				} `json:"params"`
			}
			decode := func(cmd transport.RawCommand) mediaCall {
				t.Helper()
				if a.Name != "discord" {
					t.Fatalf("未覆盖的平台多媒结构化断言: %s", a.Name)
				}
				var call mediaCall
				decodeCommandPayload(t, cmd, &call)
				return call
			}

			e := probeEffect()
			e.ReplyTo = ticket
			e.Message.Segments = []event.Segment{
				{Type: event.SegmentImage, URL: first},
				{Type: event.SegmentImage, URL: second},
			}
			cmd, err := h.Encode(e)
			if err != nil {
				t.Fatalf("多媒 URL 编码失败: %v", err)
			}
			call := decode(cmd)
			if call.Method != "send" && call.Method != "followup" {
				t.Fatalf("多媒 URL 方法 = %q，want send/followup", call.Method)
			}
			lines := strings.Split(strings.TrimSpace(call.Params.Content), "\n")
			if len(lines) != 2 || lines[0] != first || lines[1] != second {
				t.Fatalf("多媒编码结果 = %q，want 两行 URL", call.Params.Content)
			}

			// #543：本地多附件必须全部保留；与文本/URL 混合时 URL 进入 content，
			// 本地 file_path 按顺序进入 file_paths，不能在第一个文件后静默截断。
			const localA, localB = "/tmp/conformance-a.png", "/tmp/conformance-b.bin"
			e = probeEffect()
			e.ReplyTo = ticket
			e.Message.Segments = []event.Segment{
				{Type: event.SegmentText, Text: "caption"},
				{Type: event.SegmentImage, URL: first},
				{Type: event.SegmentImage, Name: "a.png", Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(strconv.Quote(localA))}},
				{Type: event.SegmentFile, URL: second},
				{Type: event.SegmentFile, Name: "b.bin", Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(strconv.Quote(localB))}},
			}
			cmd, err = h.Encode(e)
			if err != nil {
				t.Fatalf("多媒本地附件编码失败: %v", err)
			}
			call = decode(cmd)
			if call.Method != "send_file" && call.Method != "followup" {
				t.Fatalf("多媒本地附件方法 = %q，want send_file/followup", call.Method)
			}
			wantContent := "caption\n" + first + "\n" + second
			if call.Params.Content != wantContent {
				t.Fatalf("多媒混合 content = %q，want %q", call.Params.Content, wantContent)
			}
			wantPaths := []string{localA, localB}
			if !reflect.DeepEqual(call.Params.FilePaths, wantPaths) || call.Params.FilePath != localA {
				t.Fatalf("多媒本地附件 = file_paths:%#v file_path:%q，want %#v / %q",
					call.Params.FilePaths, call.Params.FilePath, wantPaths, localA)
			}
		},
	},
	{
		name:     "buttons",
		declared: func(c transport.Capabilities) bool { return c.Buttons },
		check: func(t *testing.T, a Adapter, h Handle, ticket string) {
			e := probeEffect()
			e.ReplyTo = ticket
			e.Message.Buttons = []effect.Button{{ID: "conformance-button", Label: "ConformanceButton"}}
			cmd, err := h.Encode(e)
			if err != nil {
				t.Fatalf("按钮编码失败: %v", err)
			}
			switch a.Name {
			case "discord":
				var call struct {
					Method  string         `json:"method"`
					Message effect.Message `json:"message"`
				}
				decodeCommandPayload(t, cmd, &call)
				if (call.Method != "send" && call.Method != "followup") ||
					len(call.Message.Buttons) != 1 ||
					call.Message.Buttons[0].ID != "conformance-button" ||
					call.Message.Buttons[0].Label != "ConformanceButton" {
					t.Fatalf("discord 按钮编码结构不对: %s", cmd.Payload)
				}
			case "telegram":
				var call struct {
					Method string `json:"method"`
					Params struct {
						ReplyMarkup struct {
							InlineKeyboard [][]struct {
								Text         string `json:"text"`
								CallbackData string `json:"callback_data"`
							} `json:"inline_keyboard"`
						} `json:"reply_markup"`
					} `json:"params"`
				}
				decodeCommandPayload(t, cmd, &call)
				if call.Method != "sendMessage" || len(call.Params.ReplyMarkup.InlineKeyboard) != 1 ||
					len(call.Params.ReplyMarkup.InlineKeyboard[0]) != 1 ||
					call.Params.ReplyMarkup.InlineKeyboard[0][0].Text != "ConformanceButton" ||
					call.Params.ReplyMarkup.InlineKeyboard[0][0].CallbackData != "conformance-button" {
					t.Fatalf("telegram 按钮编码结构不对: %s", cmd.Payload)
				}
			case "qq":
				var call struct {
					Method string `json:"method"`
					Path   string `json:"path"`
					Params struct {
						MsgType  int `json:"msg_type"`
						Markdown struct {
							Content string `json:"content"`
						} `json:"markdown"`
						Keyboard struct {
							Content struct {
								Rows []struct {
									Buttons []struct {
										ID         string `json:"id"`
										RenderData struct {
											Label string `json:"label"`
										} `json:"render_data"`
										Action struct {
											Data string `json:"data"`
										} `json:"action"`
									} `json:"buttons"`
								} `json:"rows"`
							} `json:"content"`
						} `json:"keyboard"`
					} `json:"params"`
				}
				decodeCommandPayload(t, cmd, &call)
				// #876：QQ 按钮只在 Markdown 消息上渲染；按钮能力路径必须产生
				// msg_type=2 + markdown.content + keyboard，不能是 msg_type=0。
				if call.Method != "POST" || call.Path != "/v2/groups/conformance-chat/messages" ||
					call.Params.MsgType != 2 || call.Params.Markdown.Content == "" ||
					len(call.Params.Keyboard.Content.Rows) != 1 ||
					len(call.Params.Keyboard.Content.Rows[0].Buttons) != 1 {
					t.Fatalf("qq 按钮编码结构不对: %s", cmd.Payload)
				}
				btn := call.Params.Keyboard.Content.Rows[0].Buttons[0]
				if btn.ID != "conformance-button" || btn.RenderData.Label != "ConformanceButton" ||
					btn.Action.Data != "conformance-button" {
					t.Fatalf("qq 按钮字段不对: %+v", btn)
				}
			case "satori":
				var call struct {
					Method string `json:"method"`
					Params struct {
						Content string `json:"content"`
					} `json:"params"`
				}
				decodeCommandPayload(t, cmd, &call)
				want := `<button type="action" id="conformance-button">ConformanceButton</button>`
				if call.Method != "message.create" || !strings.Contains(call.Params.Content, want) {
					t.Fatalf("satori 按钮编码结构不对: %s", cmd.Payload)
				}
			case "wechat":
				var body struct {
					MsgType      string `json:"msgtype"`
					TemplateCard struct {
						ButtonList []struct {
							Text string `json:"text"`
							Key  string `json:"key"`
						} `json:"button_list"`
					} `json:"template_card"`
				}
				decodeCommandPayload(t, cmd, &body)
				if body.MsgType != "template_card" || len(body.TemplateCard.ButtonList) != 1 ||
					body.TemplateCard.ButtonList[0].Text != "ConformanceButton" ||
					body.TemplateCard.ButtonList[0].Key != "conformance-button" {
					t.Fatalf("wechat 按钮编码结构不对: %s", cmd.Payload)
				}
			default:
				t.Fatalf("未覆盖的平台按钮结构化断言: %s", a.Name)
			}
		},
	},
	{
		name:     "embeds",
		declared: func(c transport.Capabilities) bool { return c.Embeds },
		check: func(t *testing.T, a Adapter, h Handle, ticket string) {
			e := probeEffect()
			e.ReplyTo = ticket
			e.Message.Embeds = []effect.Embed{{
				Title:       "ConformanceEmbed",
				Description: "body",
				Fields:      []effect.EmbedField{{Name: "field", Value: "value"}},
			}}
			cmd, err := h.Encode(e)
			if err != nil {
				t.Fatalf("Embeds 编码失败: %v", err)
			}
			if a.Name != "discord" {
				t.Fatalf("未覆盖的平台 Embeds 结构化断言: %s", a.Name)
			}
			var call struct {
				Method  string         `json:"method"`
				Message effect.Message `json:"message"`
			}
			decodeCommandPayload(t, cmd, &call)
			if (call.Method != "send" && call.Method != "followup") ||
				len(call.Message.Embeds) != 1 ||
				call.Message.Embeds[0].Title != "ConformanceEmbed" ||
				call.Message.Embeds[0].Description != "body" ||
				len(call.Message.Embeds[0].Fields) != 1 ||
				call.Message.Embeds[0].Fields[0].Name != "field" ||
				call.Message.Embeds[0].Fields[0].Value != "value" {
				t.Fatalf("discord Embed 编码结构不对: %s", cmd.Payload)
			}
		},
	},
	{
		name:     "ephemeral",
		declared: func(c transport.Capabilities) bool { return c.Ephemeral },
		check: func(t *testing.T, a Adapter, h Handle, ticket string) {
			e := probeEffect()
			e.ReplyTo = ticket
			e.Message.Ephemeral = true
			cmd, err := h.Encode(e)
			if err != nil {
				t.Fatalf("Ephemeral 编码失败: %v", err)
			}
			var call struct {
				Method  string         `json:"method"`
				Message effect.Message `json:"message"`
			}
			decodeCommandPayload(t, cmd, &call)
			if !call.Message.Ephemeral || (call.Method != "send" && call.Method != "followup") {
				t.Fatalf("Ephemeral 编码结构不对: %s", cmd.Payload)
			}
			if a.Mode == "interactions" && call.Method != "followup" {
				t.Fatalf("interactions 回复 method = %q，want followup", call.Method)
			}
		},
	},
	{
		name:     "markdown",
		declared: func(c transport.Capabilities) bool { return c.Markdown },
		check: func(t *testing.T, a Adapter, h Handle, ticket string) {
			e := probeEffect()
			e.ReplyTo = ticket
			e.Message.Segments = nil
			e.Message.Markdown = "**conformance-markdown**"
			cmd, err := h.Encode(e)
			if err != nil {
				t.Fatalf("Markdown 编码失败: %v", err)
			}
			if a.Name != "qq" {
				t.Fatalf("未覆盖的平台 Markdown 结构化断言: %s", a.Name)
			}
			var call struct {
				Method string `json:"method"`
				Params struct {
					MsgType  int `json:"msg_type"`
					Markdown struct {
						Content string `json:"content"`
					} `json:"markdown"`
				} `json:"params"`
			}
			decodeCommandPayload(t, cmd, &call)
			if call.Method != "POST" || call.Params.MsgType != 2 ||
				call.Params.Markdown.Content != "**conformance-markdown**" {
				t.Fatalf("qq Markdown 编码结构不对: %s", cmd.Payload)
			}
		},
	},
	{
		name:     "ark",
		declared: func(c transport.Capabilities) bool { return c.ARK },
		check: func(t *testing.T, a Adapter, h Handle, ticket string) {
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
			if a.Name != "qq" {
				t.Fatalf("未覆盖的平台 ARK 结构化断言: %s", a.Name)
			}
			var call struct {
				Method string `json:"method"`
				Params struct {
					MsgType int `json:"msg_type"`
					ARK     struct {
						TemplateID int `json:"template_id"`
						KV         []struct {
							Key   string `json:"key"`
							Value string `json:"value"`
						} `json:"kv"`
					} `json:"ark"`
				} `json:"params"`
			}
			decodeCommandPayload(t, cmd, &call)
			if call.Method != "POST" || call.Params.MsgType != 3 ||
				call.Params.ARK.TemplateID != 23 || len(call.Params.ARK.KV) != 1 ||
				call.Params.ARK.KV[0].Key != "title" || call.Params.ARK.KV[0].Value != "conformance-ark" {
				t.Fatalf("qq ARK 编码结构不对: %s", cmd.Payload)
			}
		},
	},
	{
		name:     "materials",
		declared: func(c transport.Capabilities) bool { return c.Materials },
		check: func(t *testing.T, a Adapter, h Handle, _ string) {
			if _, ok := h.(transport.MaterialManager); !ok {
				t.Fatalf("声明 Materials 但未实现 transport.MaterialManager")
			}
		},
	},
	{
		name:     "channel_reactions",
		declared: func(c transport.Capabilities) bool { return c.ChannelReactions },
		check: func(t *testing.T, a Adapter, h Handle, ticket string) {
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
		check: func(t *testing.T, a Adapter, h Handle, _ string) {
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
		check: func(t *testing.T, a Adapter, h Handle, ticket string) {
			e := probeEffect()
			e.ReplyTo = ticket
			e.Message.Forward = []effect.ForwardNode{{
				Name:     "conformance-node",
				Segments: []event.Segment{{Type: event.SegmentText, Text: "conformance-forward-body"}},
			}}
			cmd, err := h.Encode(e)
			if err != nil {
				t.Fatalf("合并转发编码失败（声明 Forward 就必须能编码）: %v", err)
			}
			switch a.Name {
			case "onebot":
				var call struct {
					Action string `json:"action"`
					Params struct {
						Messages []struct {
							Type string `json:"type"`
							Data struct {
								Nickname string `json:"nickname"`
								Content  []struct {
									Type string            `json:"type"`
									Data map[string]string `json:"data"`
								} `json:"content"`
							} `json:"data"`
						} `json:"messages"`
					} `json:"params"`
				}
				decodeCommandPayload(t, cmd, &call)
				if call.Action != "send_group_forward_msg" || len(call.Params.Messages) != 1 ||
					call.Params.Messages[0].Type != "node" ||
					call.Params.Messages[0].Data.Nickname != "conformance-node" ||
					len(call.Params.Messages[0].Data.Content) != 1 ||
					call.Params.Messages[0].Data.Content[0].Type != "text" ||
					call.Params.Messages[0].Data.Content[0].Data["text"] != "conformance-forward-body" {
					t.Fatalf("onebot 合并转发结构不对: %s", cmd.Payload)
				}
			case "milky":
				var call struct {
					Method string `json:"method"`
					Params struct {
						Message []struct {
							Type string `json:"type"`
							Data struct {
								Messages []struct {
									SenderName string `json:"sender_name"`
									Segments   []struct {
										Type string            `json:"type"`
										Data map[string]string `json:"data"`
									} `json:"segments"`
								} `json:"messages"`
							} `json:"data"`
						} `json:"message"`
					} `json:"params"`
				}
				decodeCommandPayload(t, cmd, &call)
				if call.Method != "send_group_message" || len(call.Params.Message) != 1 ||
					call.Params.Message[0].Type != "forward" ||
					len(call.Params.Message[0].Data.Messages) != 1 ||
					call.Params.Message[0].Data.Messages[0].SenderName != "conformance-node" ||
					len(call.Params.Message[0].Data.Messages[0].Segments) != 1 ||
					call.Params.Message[0].Data.Messages[0].Segments[0].Type != "text" ||
					call.Params.Message[0].Data.Messages[0].Segments[0].Data["text"] != "conformance-forward-body" {
					t.Fatalf("milky 合并转发结构不对: %s", cmd.Payload)
				}
			default:
				t.Fatalf("未覆盖的平台合并转发结构化断言: %s", a.Name)
			}
		},
	},
	{
		name:     "stream",
		declared: func(c transport.Capabilities) bool { return c.Stream },
		check: func(t *testing.T, a Adapter, h Handle, ticket string) {
			supported := (a.Name == "wechat" && a.Mode == "ws") || a.Name == "qq"
			if !supported {
				t.Fatalf("未覆盖的平台流式结构化断言: %s/%s", a.Name, a.Mode)
			}
			if a.Name == "qq" {
				for i, final := range []bool{false, true} {
					e := probeEffect()
					e.ReplyTo = ticket
					e.Chat = event.Chat{ID: "conformance-user", IsDM: true}
					e.Message.Stream = &effect.StreamSpec{ID: "conformance-stream", Seq: i, Final: final}
					e.Message.Segments = []event.Segment{{Type: event.SegmentText, Text: "conformance-body"}}
					cmd, err := h.Encode(e)
					if err != nil {
						t.Fatalf("QQ 流式分片 %d 编码失败: %v", i, err)
					}
					var call struct {
						Method string         `json:"method"`
						Path   string         `json:"path"`
						Params map[string]any `json:"params"`
					}
					decodeCommandPayload(t, cmd, &call)
					if call.Method != "send_stream" || call.Path != "/v2/users/conformance-user/stream_messages" {
						t.Fatalf("QQ 流式命令结构错误: %s", cmd.Payload)
					}
					wantState := float64(1)
					if final {
						wantState = 10
					}
					if call.Params["input_mode"] != "replace" ||
						call.Params["input_state"] != wantState ||
						call.Params["index"] != float64(i) ||
						call.Params["content_type"] != "text" ||
						call.Params["content_raw"] != "conformance-body" ||
						call.Params["msg_id"] == nil {
						t.Fatalf("QQ 流式 params 错误: %s", cmd.Payload)
					}
				}
				return
			}
			var firstID string
			for i, final := range []bool{false, true} {
				e := probeEffect()
				e.ReplyTo = ticket
				e.Message.Stream = &effect.StreamSpec{ID: "conformance-stream", Seq: i, Final: final}
				e.Message.Segments = []event.Segment{{Type: event.SegmentText, Text: "conformance-body"}}
				cmd, err := h.Encode(e)
				if err != nil {
					t.Fatalf("流式分片 %d 编码失败: %v", i, err)
				}
				// 平台原生流式消息必须承载在 "stream" 对象里（企业微信 msgtype=stream），
				// 只出现正文不算：那可能只是把流式当普通消息发送。
				var body struct {
					MsgType string `json:"msgtype"`
					Stream  struct {
						ID      string `json:"id"`
						Finish  bool   `json:"finish"`
						Content string `json:"content"`
					} `json:"stream"`
				}
				decodeCommandPayload(t, cmd, &body)
				if body.MsgType != "stream" || !strings.HasPrefix(body.Stream.ID, "stream-") {
					t.Fatalf("流式 payload 结构不对: %s", cmd.Payload)
				}
				if i == 0 {
					firstID = body.Stream.ID
				} else if body.Stream.ID != firstID {
					t.Fatalf("同一流的 stream.id 不一致: %q != %q", body.Stream.ID, firstID)
				}
				if body.Stream.Finish != final {
					t.Fatalf("Seq=%d final=%v 但 stream.finish=%v", i, final, body.Stream.Finish)
				}
				if body.Stream.Content != "conformance-body" {
					t.Fatalf("流式 payload 缺少累计快照正文: %s", cmd.Payload)
				}
				if cmd.Headers["stream_id"] != body.Stream.ID ||
					cmd.Headers["stream_seq"] != strconv.Itoa(i) ||
					cmd.Headers["reply_req_id"] == "" {
					t.Fatalf("流式 headers 不一致: %v", cmd.Headers)
				}
			}
		},
	},
	{
		name:     "quote_enrich",
		declared: func(c transport.Capabilities) bool { return c.QuoteEnrich },
		check: func(t *testing.T, a Adapter, h Handle, _ string) {
			t.Fatalf("QuoteEnrich 依赖平台 get_msg 回查，必须在 descriptor.Unverified 中说明原因")
		},
	},
	{
		name:     "group_files",
		declared: func(c transport.Capabilities) bool { return c.GroupFiles },
		check: func(t *testing.T, a Adapter, h Handle, _ string) {
			if _, ok := h.(transport.GroupFileManager); !ok {
				t.Fatalf("声明 GroupFiles 但未实现 transport.GroupFileManager")
			}
		},
	},
	{
		name:     "group_folders",
		declared: func(c transport.Capabilities) bool { return c.GroupFolders },
		check: func(t *testing.T, a Adapter, h Handle, _ string) {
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
		check: func(t *testing.T, a Adapter, h Handle, _ string) {
			if _, ok := h.(transport.RoleManager); !ok {
				t.Fatalf("声明 GuildRoles 但未实现 transport.RoleManager")
			}
		},
	},
	{
		name:     "proxy_fetch",
		declared: func(c transport.Capabilities) bool { return c.ProxyFetch },
		check: func(t *testing.T, a Adapter, h Handle, _ string) {
			if _, ok := h.(transport.ProxyFetcher); !ok {
				t.Fatalf("声明 ProxyFetch 但未实现 transport.ProxyFetcher")
			}
		},
	},
	{
		name:     "meta_api",
		declared: func(c transport.Capabilities) bool { return c.MetaAPI },
		check: func(t *testing.T, a Adapter, h Handle, _ string) {
			if _, ok := h.(transport.MetaProvider); !ok {
				t.Fatalf("声明 MetaAPI 但未实现 transport.MetaProvider")
			}
		},
	},
	{
		name:     "internal_api",
		declared: func(c transport.Capabilities) bool { return c.InternalAPI },
		check: func(t *testing.T, a Adapter, h Handle, _ string) {
			if _, ok := h.(transport.InternalCaller); !ok {
				t.Fatalf("声明 InternalAPI 但未实现 transport.InternalCaller")
			}
		},
	},
	{
		name:     "ocr",
		declared: func(c transport.Capabilities) bool { return c.OCR },
		check: func(t *testing.T, a Adapter, h Handle, _ string) {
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
					check.check(t, a, h, ticket)
				})
			}
		})
	}
}

// TestMultiMediaCapabilityMatchesLocalFileEncoding543 验证 MultiMedia 能力位
// 与本地多附件编码能力一致：声称为 true 不得丢第二个文件；能保留全部本地文件
// 却声明 false 同样视为能力声明不实（#543）。
func TestMultiMediaCapabilityMatchesLocalFileEncoding543(t *testing.T) {
	for _, a := range Adapters() {
		t.Run(a.Name+"/"+a.Mode, func(t *testing.T) {
			if a.Name != "discord" {
				return
			}
			h, ticket := prepare(t, a)
			const localA, localB = "/tmp/conformance-a.png", "/tmp/conformance-b.bin"
			e := probeEffect()
			e.ReplyTo = ticket
			e.Message.Segments = []event.Segment{
				{Type: event.SegmentImage, Name: "a.png", Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(strconv.Quote(localA))}},
				{Type: event.SegmentFile, Name: "b.bin", Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(strconv.Quote(localB))}},
			}
			cmd, encErr := h.Encode(e)
			caps := h.Capabilities()
			if encErr != nil {
				if caps.MultiMedia {
					t.Fatalf("声明 MultiMedia 但本地多附件编码失败: %v", encErr)
				}
				return
			}
			var call struct {
				Method string `json:"method"`
				Params struct {
					FilePath  string   `json:"file_path"`
					FilePaths []string `json:"file_paths"`
				} `json:"params"`
			}
			decodeCommandPayload(t, cmd, &call)
			supports := reflect.DeepEqual(call.Params.FilePaths, []string{localA, localB}) &&
				call.Params.FilePath == localA
			if !supports {
				t.Fatalf("本地多附件被静默丢弃: %s", cmd.Payload)
			}
			if !caps.MultiMedia {
				t.Fatalf("Encode 保留全部本地附件但 Capabilities().MultiMedia = false（能力声明不实）")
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
					d := fixtureDelivery(a, f)
					ev, err := h.Decode(d)
					if err != nil {
						t.Fatalf("Decode: %v", err)
					}
					if ev.Schema != event.SchemaVersion {
						t.Errorf("Schema = %d，want %d", ev.Schema, event.SchemaVersion)
					}
					if err := ev.Validate(); err != nil {
						t.Errorf("event Validate: %v（%+v）", err, ev)
					}
					if ev.ID == "" {
						t.Errorf("ID 为空")
					}
					if ev.Tenant != "conformance" || ev.Account != "1" {
						t.Errorf("Tenant/Account = %q/%q，want conformance/1", ev.Tenant, ev.Account)
					}
					if ev.Platform != a.Name {
						t.Errorf("Platform = %q，want %q", ev.Platform, a.Name)
					}
					if ev.Kind != f.Kind {
						t.Errorf("Kind = %q，want %q", ev.Kind, f.Kind)
					}
					if ev.NativeID != f.NativeID {
						t.Errorf("NativeID = %q，want %q", ev.NativeID, f.NativeID)
					}
					if ev.DedupKey == "" || ev.DedupKey != string(d.Receipt) {
						t.Errorf("DedupKey = %q，want delivery receipt %q", ev.DedupKey, d.Receipt)
					}
					if ev.OccurredAt.IsZero() {
						t.Errorf("OccurredAt 为零")
					} else if !f.OccurredAt.IsZero() && !ev.OccurredAt.Equal(f.OccurredAt) {
						t.Errorf("OccurredAt = %s，want %s", ev.OccurredAt.Format(time.RFC3339), f.OccurredAt.Format(time.RFC3339))
					}
					if ev.ReceivedAt.IsZero() {
						t.Errorf("ReceivedAt 为零")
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
					if ev.Sender.GroupRole != f.SenderRole {
						t.Errorf("Sender.GroupRole = %q，want %q", ev.Sender.GroupRole, f.SenderRole)
					}
					if ev.Caps.MentionAware != f.MentionAware {
						t.Errorf("Caps.MentionAware = %v，want %v", ev.Caps.MentionAware, f.MentionAware)
					}
					if ev.Caps.DirectedAtBot != f.DirectedAtBot {
						t.Errorf("Caps.DirectedAtBot = %v，want %v", ev.Caps.DirectedAtBot, f.DirectedAtBot)
					}
					if len(ev.Caps.Mentions) != len(f.Mentions) {
						t.Errorf("Caps.Mentions = %+v，want %+v", ev.Caps.Mentions, f.Mentions)
					} else {
						for i, want := range f.Mentions {
							got := ev.Caps.Mentions[i]
							if got.ID != want.ID || got.DisplayName != want.DisplayName || got.IsSelf != want.IsSelf {
								t.Errorf("Caps.Mentions[%d] = %+v，want %+v", i, got, want)
							}
						}
					}
					if f.SegmentCount > 0 && len(ev.Segments) != f.SegmentCount {
						t.Errorf("len(Segments) = %d，want %d（%+v）", len(ev.Segments), f.SegmentCount, ev.Segments)
					}
					if f.FirstSegment != "" {
						if len(ev.Segments) == 0 || ev.Segments[0].Type != f.FirstSegment {
							t.Errorf("Segments[0].Type = %v，want %v", ev.Segments, f.FirstSegment)
						}
					}
					if len(f.Segments) > 0 {
						if len(ev.Segments) != len(f.Segments) {
							t.Fatalf("len(Segments) = %d，want %d（%+v）", len(ev.Segments), len(f.Segments), ev.Segments)
						}
						for i, want := range f.Segments {
							got := ev.Segments[i]
							if got.Type != want.Type {
								t.Errorf("Segments[%d].Type = %q，want %q", i, got.Type, want.Type)
							}
							if want.Text != "" && got.Text != want.Text {
								t.Errorf("Segments[%d].Text = %q，want %q", i, got.Text, want.Text)
							}
							if want.URL != "" && got.URL != want.URL {
								t.Errorf("Segments[%d].URL = %q，want %q", i, got.URL, want.URL)
							}
							if want.Name != "" && got.Name != want.Name {
								t.Errorf("Segments[%d].Name = %q，want %q", i, got.Name, want.Name)
							}
							if want.ReplyToID != "" && got.ReplyToID != want.ReplyToID {
								t.Errorf("Segments[%d].ReplyToID = %q，want %q", i, got.ReplyToID, want.ReplyToID)
							}
							if want.UserID != "" && got.UserID != want.UserID {
								t.Errorf("Segments[%d].UserID = %q，want %q", i, got.UserID, want.UserID)
							}
							if want.FaceID != "" && got.FaceID != want.FaceID {
								t.Errorf("Segments[%d].FaceID = %q，want %q", i, got.FaceID, want.FaceID)
							}
							for key, wantValue := range want.Extra {
								raw, ok := got.Extra[key]
								if !ok {
									t.Errorf("Segments[%d].Extra[%q] 缺失（got=%v）", i, key, got.Extra)
									continue
								}
								var gotValue string
								if err := jsonx.Unmarshal(raw, &gotValue); err != nil {
									t.Errorf("Segments[%d].Extra[%q] 不是字符串: %s", i, key, raw)
									continue
								}
								if gotValue != wantValue {
									t.Errorf("Segments[%d].Extra[%q] = %q，want %q", i, key, gotValue, wantValue)
								}
							}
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

// TestMilkyLocalImageEncoding593 回归 #593：conformance 覆盖 Milky 本地图片
// file_path 编码为官方 uri base64:// 数据（不再输出空 resource_id），缺失/
// 畸形路径在 Encode 阶段返回错误且不产生 payload。
func TestMilkyLocalImageEncoding593(t *testing.T) {
	h := mustNew(t, milkyAdapter())
	dir := t.TempDir()
	path := filepath.Join(dir, "local image.png")
	payload := []byte("\x89PNG\r\n\x1a\nconformance-local-image-593")
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatalf("write local image: %v", err)
	}
	rawPath, err := jsonx.Marshal(path)
	if err != nil {
		t.Fatalf("marshal path: %v", err)
	}
	wantURI := "base64://" + base64.StdEncoding.EncodeToString(payload)
	for _, chat := range []event.Chat{
		{ID: "conformance-chat", IsGroup: true},
		{ID: "conformance-chat", IsGroup: true, ParentID: "conformance-guild"},
	} {
		e := probeEffect()
		e.Chat = chat
		e.Message.Segments = []event.Segment{{
			Type:  event.SegmentImage,
			Name:  "local image.png",
			Extra: map[string]jsonx.RawMessage{"file_path": rawPath},
		}}
		cmd, err := h.Encode(e)
		if err != nil {
			t.Fatalf("Milky 本地图片 Encode 失败: %v", err)
		}
		var call struct {
			Method string `json:"method"`
			Params struct {
				Message []struct {
					Type string `json:"type"`
					Data struct {
						URI        string `json:"uri"`
						ResourceID string `json:"resource_id"`
					} `json:"data"`
				} `json:"message"`
			} `json:"params"`
		}
		decodeCommandPayload(t, cmd, &call)
		if call.Method != "send_group_message" || len(call.Params.Message) != 1 ||
			call.Params.Message[0].Type != "image" || call.Params.Message[0].Data.URI != wantURI ||
			call.Params.Message[0].Data.ResourceID != "" {
			t.Fatalf("Milky 本地图片编码结构不对: %s", cmd.Payload)
		}
	}

	missing := probeEffect()
	missing.Message.Segments = []event.Segment{{
		Type: event.SegmentImage,
		Extra: map[string]jsonx.RawMessage{
			"file_path": jsonx.RawMessage(strconv.Quote(filepath.Join(dir, "missing.png"))),
		},
	}}
	if cmd, err := h.Encode(missing); err == nil {
		t.Fatalf("Milky 缺失本地图片被静默编码: %s", cmd.Payload)
	} else if len(cmd.Payload) != 0 {
		t.Fatalf("Milky 缺失本地图片失败仍产生 payload: %s", cmd.Payload)
	}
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
	uploader, ok := hookHandle.(transport.MediaUploader)
	if !ok {
		t.Fatalf("wechat 应实现 MediaUploader（webhook 模式返回 typed ErrNotSupported）")
	}
	if _, err := uploader.UploadMedia(context.Background(), transport.Media{Data: []byte("x"), Name: "a.png"}); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("webhook UploadMedia err = %v，want ErrNotSupported", err)
	}
	if _, ok := wsHandle.(transport.MediaUploader); !ok {
		t.Fatalf("wechat ws 应实现 MediaUploader")
	}
}

// TestWeChatCombinedMediaTextRejectedSingleReply 回归 #542：企业微信每条被动
// 回复 ticket 只允许一帧普通 aibot_respond_msg，组合媒体+文本/按钮无法编码
// 为单条消息，必须在编码阶段返回 typed ErrNotSupported 且不产生命令；单独
// 媒体或文本+按钮仍编码为单帧载荷。Passive.MaxReplies 与实际 Send 语义一致。
func TestWeChatCombinedMediaTextRejectedSingleReply(t *testing.T) {
	for _, row := range []Adapter{wechatWSAdapter(), wechatWebhookAdapter()} {
		t.Run(row.Mode, func(t *testing.T) {
			h, ticket := prepare(t, row)
			caps := h.Capabilities()
			if caps.Passive.MaxReplies != 1 {
				t.Fatalf("wechat/%s Passive.MaxReplies = %d，want 1（单 ticket 单被动回复帧）",
					row.Mode, caps.Passive.MaxReplies)
			}
			if ticket == "" {
				t.Fatal("wechat 被动回复 ticket 为空")
			}
			combined := []struct {
				name    string
				text    string
				buttons []effect.Button
			}{
				{"media-text", "conformance-caption", nil},
				{"media-buttons", "", []effect.Button{{ID: "conformance-button", Label: "ConformanceButton"}}},
				{"media-text-buttons", "标题\n正文", []effect.Button{{ID: "conformance-button", Label: "ConformanceButton"}}},
			}
			for _, tc := range combined {
				t.Run(tc.name, func(t *testing.T) {
					e := probeEffect()
					e.ReplyTo = ticket
					e.Message.Segments = []event.Segment{
						{Type: event.SegmentImage, URL: "https://conformance.example/combined.png"},
					}
					if tc.text != "" {
						e.Message.Segments = append(e.Message.Segments, event.Segment{
							Type: event.SegmentText, Text: tc.text,
						})
					}
					e.Message.Buttons = tc.buttons
					cmd, err := h.Encode(e)
					if err == nil {
						t.Fatalf("组合媒体+文本/按钮被成功编码（会产生两帧同一 ticket 回复）: headers=%v payload=%s",
							cmd.Headers, cmd.Payload)
					}
					if !errors.Is(err, transport.ErrNotSupported) {
						t.Fatalf("组合媒体+文本/按钮 err = %v，want errors.Is(err, transport.ErrNotSupported)", err)
					}
					if len(cmd.Headers) != 0 || len(cmd.Payload) != 0 {
						t.Fatalf("被拒绝的组合编码返回了非空命令: headers=%v payload=%s", cmd.Headers, cmd.Payload)
					}
				})
			}

			textOnly := probeEffect()
			textOnly.ReplyTo = ticket
			cmd, err := h.Encode(textOnly)
			if err != nil {
				t.Fatalf("纯文本被动回复编码失败: %v", err)
			}
			if len(cmd.Payload) == 0 || cmd.Headers["media_type"] != "" {
				t.Fatalf("纯文本被动回复应只有单帧载荷: headers=%v payload=%s", cmd.Headers, cmd.Payload)
			}

			textButtons := probeEffect()
			textButtons.ReplyTo = ticket
			textButtons.Message.Buttons = []effect.Button{{ID: "conformance-button", Label: "ConformanceButton"}}
			cmd, err = h.Encode(textButtons)
			if err != nil {
				t.Fatalf("文本+按钮被动回复编码失败: %v", err)
			}
			if len(cmd.Payload) == 0 || cmd.Headers["media_type"] != "" {
				t.Fatalf("文本+按钮应编码为模板卡片单帧: headers=%v payload=%s", cmd.Headers, cmd.Payload)
			}

			if row.Mode == "ws" {
				mediaOnly := probeEffect()
				mediaOnly.ReplyTo = ticket
				mediaOnly.Message.Segments = []event.Segment{
					{Type: event.SegmentImage, URL: "https://conformance.example/single.png"},
				}
				cmd, err := h.Encode(mediaOnly)
				if err != nil {
					t.Fatalf("纯媒体被动回复编码失败: %v", err)
				}
				if cmd.Headers["media_type"] != "image" || len(cmd.Payload) != 0 {
					t.Fatalf("纯媒体被动回复应只有单帧媒体头: headers=%v payload=%s", cmd.Headers, cmd.Payload)
				}
			}
		})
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

// TestMediaDownloadConformance 锁定入站媒体下载/解密的组件契约（#433）：
//   - 声明 MediaDownload 的适配器必须实现接口，并在本地 mock 下通过字节、
//     hash/MIME/filename/size 与 MediaFixtures 描述符校验；
//   - 未声明的适配器必须返回 typed ErrNotSupported，不能静默回退或成功；
//   - 能力位与 MediaFixtures 一一对应，避免声明漂移。
func TestMediaDownloadConformance(t *testing.T) {
	baseCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, a := range Adapters() {
		t.Run(a.Name+"/"+a.Mode, func(t *testing.T) {
			probe := mustNew(t, a)
			caps := probe.Capabilities()
			if !caps.MediaDownload {
				if len(a.MediaFixtures) != 0 {
					t.Fatalf("未声明 MediaDownload 却登记了 MediaFixtures")
				}
				downloader, ok := probe.(transport.MediaDownloader)
				if !ok {
					t.Fatalf("适配器 %T 必须实现 transport.MediaDownloader 并在不支持时返回 ErrNotSupported", probe)
				}
				_, err := downloader.DownloadInboundMedia(baseCtx, transport.MediaDownloadRequest{
					MediaID: "conformance-unsupported",
					URL:     "https://conformance.example/unsupported.png",
				})
				if err == nil || !errors.Is(err, transport.ErrNotSupported) {
					t.Fatalf("未声明 MediaDownload 的适配器调用 err = %v, want errors.Is(err, transport.ErrNotSupported)", err)
				}
				return
			}
			if len(a.MediaFixtures) == 0 {
				t.Fatalf("声明 MediaDownload 但未登记 MediaFixtures")
			}
			for _, f := range a.MediaFixtures {
				t.Run(f.Name, func(t *testing.T) {
					var serverURL string
					if f.Serve != nil {
						srv := httptest.NewServer(f.Serve)
						t.Cleanup(srv.Close)
						serverURL = srv.URL
					}
					h, err := a.New(Env{URL: serverURL})
					if err != nil {
						t.Fatalf("New: %v", err)
					}
					downloader, ok := h.(transport.MediaDownloader)
					if !ok {
						t.Fatalf("%T 未实现 transport.MediaDownloader", h)
					}
					ctx, cancel := context.WithTimeout(baseCtx, 5*time.Second)
					defer cancel()
					if f.Context != nil {
						var cleanup func()
						ctx, cleanup = f.Context(ctx)
						if cleanup != nil {
							defer cleanup()
						}
					}
					result, err := downloader.DownloadInboundMedia(ctx, f.Request(serverURL))
					if f.WantErr != nil {
						if err == nil {
							t.Fatalf("DownloadInboundMedia succeeded, want errors.Is(err, %v)", f.WantErr)
						}
						if !errors.Is(err, f.WantErr) {
							t.Fatalf("DownloadInboundMedia err = %v, want errors.Is(err, %v)", err, f.WantErr)
						}
						for _, secret := range f.Forbid {
							if secret != "" && strings.Contains(err.Error(), secret) {
								t.Fatalf("DownloadInboundMedia error leaked sensitive text %q: %v", secret, err)
							}
						}
						return
					}
					if err != nil {
						t.Fatalf("DownloadInboundMedia: %v", err)
					}
					body, err := result.Reader(ctx)
					if err != nil {
						t.Fatalf("Reader: %v", err)
					}
					got, readErr := io.ReadAll(body)
					closeErr := body.Close()
					if readErr != nil || closeErr != nil {
						t.Fatalf("ReadAll/Close: %v / %v", readErr, closeErr)
					}
					if !bytes.Equal(got, f.WantBytes) {
						t.Fatalf("downloaded bytes = %q, want %q", got, f.WantBytes)
					}
					if result.Size != int64(len(f.WantBytes)) {
						t.Fatalf("Size = %d, want %d", result.Size, len(f.WantBytes))
					}
					if want := mediaFixtureHash(f.WantBytes); result.Hash != want {
						t.Fatalf("Hash = %q, want %q", result.Hash, want)
					}
					if f.WantMIME != "" && result.MIME != f.WantMIME {
						t.Fatalf("MIME = %q, want %q", result.MIME, f.WantMIME)
					}
					if f.WantName != "" && result.Filename != f.WantName {
						t.Fatalf("Filename = %q, want %q", result.Filename, f.WantName)
					}
					if result.Data != nil && !bytes.Equal(result.Data, f.WantBytes) {
						t.Fatalf("Data 与 Reader 字节不一致")
					}
				})
			}
		})
	}
}

// TestCapabilityLimitBoundaries 校验声明的文本/媒体上限一致，且边界正文可编码。
func TestCapabilityLimitBoundaries(t *testing.T) {
	for _, a := range Adapters() {
		t.Run(a.Name+"/"+a.Mode, func(t *testing.T) {
			h, ticket := prepare(t, a)
			caps := h.Capabilities()
			if caps.MaxTextBytes < 0 || caps.MaxMediaBytes < 0 {
				t.Fatalf("上限为负: text=%d media=%d", caps.MaxTextBytes, caps.MaxMediaBytes)
			}
			if caps.MaxMediaBytes > 0 && !caps.MediaUpload {
				t.Fatalf("声明 MaxMediaBytes=%d 但未声明 MediaUpload", caps.MaxMediaBytes)
			}
			if caps.MaxTextBytes > 0 && caps.Actions.Supports(transport.CapSend) {
				atLimit := strings.Repeat("a", caps.MaxTextBytes)
				for name, text := range map[string]string{
					"at-limit": atLimit,
					"over":     atLimit + "b",
				} {
					e := probeEffect()
					e.ReplyTo = ticket
					e.Message.Segments = []event.Segment{{Type: event.SegmentText, Text: text}}
					cmd, err := h.Encode(e)
					if name == "at-limit" {
						if err != nil {
							t.Fatalf("正文恰好 %d 字节被拒绝: %v", caps.MaxTextBytes, err)
						}
						if len(cmd.Payload) == 0 && len(cmd.Headers) == 0 {
							t.Fatalf("正文恰好 %d 字节编码结果为空", caps.MaxTextBytes)
						}
					} else if err == nil && len(cmd.Payload) == 0 && len(cmd.Headers) == 0 {
						t.Fatalf("超限正文既未报错也未产生命令")
					}
				}
			}
			if caps.MaxMediaBytes > 0 && caps.MediaUpload {
				const mediaURL = "https://conformance.example/limit.png"
				e := probeEffect()
				e.ReplyTo = ticket
				e.Message.Segments = []event.Segment{{Type: event.SegmentImage, URL: mediaURL}}
				cmd, err := h.Encode(e)
				if err != nil {
					t.Fatalf("声明 MaxMediaBytes=%d 但媒体编码失败: %v", caps.MaxMediaBytes, err)
				}
				assertStructuredMedia(t, a.Name, "limit", cmd, mediaURL, e.Chat)
			}
		})
	}
}

// TestShardContract 校验 Shard() 在未连接状态下的取值约定：未声明可分片不得报告已分片，
// 声明可分片的适配器在 Connect 前也不得声称已完成分片。
func TestShardContract(t *testing.T) {
	for _, a := range Adapters() {
		t.Run(a.Name+"/"+a.Mode, func(t *testing.T) {
			h := mustNew(t, a)
			caps := h.Capabilities()
			s, ok := h.(sharder)
			if !ok {
				if caps.Shardable {
					t.Fatalf("声明 Shardable 但未实现 Shard()")
				}
				return
			}
			id, total, sharded := s.Shard()
			if total < 1 {
				t.Fatalf("Shard() total = %d，want >= 1", total)
			}
			if id < 0 || id >= total {
				t.Fatalf("Shard() = %d/%d，id 越界", id, total)
			}
			if sharded && total < 2 {
				t.Fatalf("Shard() 报告分片但 total = %d", total)
			}
			if !caps.Shardable && sharded {
				t.Fatalf("未声明 Shardable 却报告 sharded=true (%d/%d)", id, total)
			}
			if caps.Shardable && sharded {
				t.Fatalf("未连接时不应报告 sharded=true (%d/%d)", id, total)
			}
		})
	}
}

// TestPassiveAndAckDeadlineContract 校验被动窗口与交互 ACK 的契约：
// 必须凭 ticket 回复（或明确走主动推送），没有 ticket 时返回 ErrReplyWindowExpired；
// 声明 AckDeadline 的适配器必须实现幂等的 InteractionAcker。
func TestPassiveAndAckDeadlineContract(t *testing.T) {
	for _, a := range Adapters() {
		t.Run(a.Name+"/"+a.Mode, func(t *testing.T) {
			h, ticket := prepare(t, a)
			caps := h.Capabilities()
			if caps.Passive.MaxAge > 0 {
				e := probeEffect()
				cmd, err := h.Encode(e)
				// 官方支持无 ticket 主动消息的适配器：企业微信 ws 长连接、
				// QQ 官方群聊/单聊（文档支持主动消息与 is_wakeup）。
				activePush := (a.Name == "wechat" && a.Mode == "ws") || a.Name == "qq"
				if activePush {
					if err != nil {
						t.Fatalf("支持主动推送的适配器无 ticket 编码失败: %v", err)
					}
					if a.Name == "wechat" && cmd.Headers["active"] != "1" {
						t.Fatalf("主动推送缺少 active=1 头: %v", cmd.Headers)
					}
					if len(cmd.Payload) == 0 {
						t.Fatal("主动推送编码结果缺少 payload")
					}
				} else if !errors.Is(err, effect.ErrReplyWindowExpired) {
					t.Fatalf("无 ticket 编码 err = %v，want ErrReplyWindowExpired", err)
				}
				if ticket == "" {
					t.Fatalf("声明被动窗口但 prepare 未产生 ticket")
				}
				reply := probeEffect()
				reply.ReplyTo = ticket
				if _, err := h.Encode(reply); err != nil {
					t.Fatalf("ticket=%q 编码失败: %v", ticket, err)
				}
			}
			if caps.AckDeadline > 0 {
				acker, ok := h.(transport.InteractionAcker)
				if !ok {
					t.Fatalf("声明 AckDeadline=%s 但未实现 transport.InteractionAcker", caps.AckDeadline)
				}
				for i := range 2 {
					if err := acker.AckInteraction(context.Background(), event.Event{}); err != nil {
						t.Fatalf("AckInteraction[%d] = %v，want nil（幂等）", i, err)
					}
				}
			}
		})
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
	rowKeys := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		platforms[row.Adapter] = struct{}{}
		rowKeys[row.Adapter+"/"+row.Mode] = struct{}{}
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
	for _, want := range []string{
		"onebot/reverse", "onebot/forward", "onebot/http_post",
		"telegram/polling", "telegram/webhook",
	} {
		if _, ok := rowKeys[want]; !ok {
			t.Errorf("矩阵缺少模式 %s", want)
		}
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
