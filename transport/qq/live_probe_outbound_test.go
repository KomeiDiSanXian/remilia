//go:build live

package qq

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type liveOutboundOptions struct {
	Chat      string   `json:"chat,omitempty"` // c2c | group | both（默认两者）
	Only      []string `json:"only,omitempty"` // 只跑指定用例名（忽略 chat 前缀）
	SkipHeavy bool     `json:"skip_heavy,omitempty"`
}

type liveSendRequest struct {
	Chat           string           `json:"chat,omitempty"` // c2c | group
	Kind           string           `json:"kind,omitempty"` // text | markdown | card | ark | split
	Text           string           `json:"text,omitempty"`
	Passive        bool             `json:"passive,omitempty"`
	Buttons        []effect.Button  `json:"buttons,omitempty"`
	Segments       []event.Segment  `json:"segments,omitempty"`
	Card           *effect.LinkCard `json:"card,omitempty"`
	Markdown       string           `json:"markdown,omitempty"`
	URL            string           `json:"url,omitempty"`
	FilePath       string           `json:"file_path,omitempty"`
	Name           string           `json:"name,omitempty"`
	MIME           string           `json:"mime,omitempty"`
	SuggestPrompts []string         `json:"suggest_prompts,omitempty"`
	Wakeup         bool             `json:"wakeup,omitempty"`
	StreamID       string           `json:"stream_id,omitempty"`
	StreamSeq      int              `json:"stream_seq,omitempty"`
	StreamFinal    bool             `json:"stream_final,omitempty"`
}

func liveRunSendRequest(ctx context.Context, a *Adapter, st *liveState, req liveSendRequest) liveResult {
	kind := strings.ToLower(strings.TrimSpace(req.Chat))
	if kind != "c2c" && kind != "group" {
		return liveResult{Name: "send", Status: "fail", Error: "chat must be c2c or group", OK: false, At: time.Now().UTC()}
	}
	var msg *liveMessage
	replyTo := ""
	if req.Passive {
		msg = st.AllocatePassive(kind)
	} else {
		msg = st.LatestMessage(kind)
	}
	if msg == nil {
		return liveResult{Name: "send", Target: kind, Status: "blocked", Error: "no inbound message for chat (or passive quota exhausted); send a message from QQ first", OK: false, At: time.Now().UTC()}
	}
	if req.Passive {
		replyTo = msg.Receipt
	}
	chat := liveChatFor(kind, msg)
	msgOut := effect.Message{
		Markdown:       req.Markdown,
		Buttons:        req.Buttons,
		SuggestPrompts: req.SuggestPrompts,
		Wakeup:         req.Wakeup,
		Card:           req.Card,
	}
	if req.Text != "" {
		msgOut.Segments = append(msgOut.Segments, event.Segment{Type: event.SegmentText, Text: req.Text})
	}
	for _, seg := range req.Segments {
		if seg.URL == "" && req.URL != "" {
			seg.URL = req.URL
		}
		if req.FilePath != "" && seg.Type != event.SegmentText && seg.Type != event.SegmentReply && seg.Type != event.SegmentMention {
			seg.Extra = map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(mustLiveJSONString(req.FilePath))}
		}
		if seg.Name == "" {
			seg.Name = req.Name
		}
		if seg.MIME == "" {
			seg.MIME = req.MIME
		}
		msgOut.Segments = append(msgOut.Segments, seg)
	}
	if req.StreamID != "" {
		msgOut.Stream = &effect.StreamSpec{ID: req.StreamID, Seq: req.StreamSeq, Final: req.StreamFinal}
	}
	if len(msgOut.Segments) == 0 && msgOut.Markdown == "" && msgOut.Card == nil && msgOut.Stream == nil {
		msgOut.Segments = []event.Segment{{Type: event.SegmentText, Text: req.Text}}
	}
	e := effect.Effect{
		ID:       fmt.Sprintf("live-send-%d", time.Now().UnixNano()),
		DedupKey: fmt.Sprintf("live-send-%d", time.Now().UnixNano()),
		ShardKey: "live",
		Action:   effect.ActionSend,
		ReplyTo:  replyTo,
		Chat:     chat,
		Message:  msgOut,
	}
	start := time.Now()
	receipt, summary, err := liveSendEffect(ctx, a, e)
	res := liveResult{
		Name:       "send",
		Category:   "outbound",
		Target:     kind,
		Expected:   "either",
		DurationMS: time.Since(start).Milliseconds(),
		At:         time.Now().UTC(),
		Data:       summary,
	}
	if err != nil {
		res.Status = "error"
		res.Error = liveErrorString(err)
		return res
	}
	res.OK = true
	res.Status = "sent"
	res.Detail = "receipt=" + string(receipt)
	return res
}

func liveChatFor(kind string, msg *liveMessage) event.Chat {
	return event.Chat{
		ID:       msg.ChatID,
		ParentID: msg.ChatParentID,
		UnionID:  msg.ChatUnionID,
		IsDM:     kind == "c2c",
		IsGroup:  kind == "group",
	}
}

func liveSendEffect(ctx context.Context, a *Adapter, e effect.Effect) (transport.Receipt, map[string]any, error) {
	cmd, summary, err := liveEncodeEffect(a, e)
	if err != nil {
		return "", summary, err
	}
	sendCtx, cancel := context.WithTimeout(ctx, liveCallTimeout())
	defer cancel()
	receipt, err := a.Send(sendCtx, cmd)
	return receipt, summary, err
}

func liveEncodeEffect(a *Adapter, e effect.Effect) (transport.RawCommand, map[string]any, error) {
	cmd, err := a.Encode(e)
	if err != nil {
		return cmd, nil, err
	}
	var call struct {
		Method string         `json:"method"`
		Path   string         `json:"path"`
		Params map[string]any `json:"params"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
		return cmd, map[string]any{"raw_payload": string(cmd.Payload)}, nil
	}
	summary := map[string]any{
		"method": call.Method,
		"path":   call.Path,
		"params": liveRedactParams(call.Params),
	}
	return cmd, summary, nil
}

// liveRedactParams 去掉可能很长的正文，避免把整段测试正文写入日志；保留协议关键字段。
func liveRedactParams(params map[string]any) map[string]any {
	out := make(map[string]any, len(params))
	for k, v := range params {
		switch k {
		case "content", "markdown", "content_raw":
			switch x := v.(type) {
			case string:
				if len(x) > 120 {
					out[k] = x[:120] + fmt.Sprintf("...(%d bytes)", len(x))
				} else {
					out[k] = x
				}
			case map[string]any:
				cp := make(map[string]any, len(x))
				for kk, vv := range x {
					if s, ok := vv.(string); ok && len(s) > 120 {
						cp[kk] = s[:120] + fmt.Sprintf("...(%d bytes)", len(s))
					} else {
						cp[kk] = vv
					}
				}
				out[k] = cp
			default:
				out[k] = v
			}
		case "file_data":
			if s, ok := v.(string); ok {
				out[k] = fmt.Sprintf("<base64 %d chars>", len(s))
			} else {
				out[k] = v
			}
		case "file_info":
			if s, ok := v.(string); ok && len(s) > 80 {
				out[k] = s[:80] + "..."
			} else {
				out[k] = v
			}
		default:
			out[k] = v
		}
	}
	return out
}

func liveCallTimeout() time.Duration {
	return liveContextTimeout()
}

func liveRunOutboundProbe(ctx context.Context, a *Adapter, st *liveState, dir string, opts liveOutboundOptions) []liveResult {
	chatOpt := strings.ToLower(strings.TrimSpace(opts.Chat))
	var kinds []string
	switch chatOpt {
	case "", "both":
		if st.LatestMessage("c2c") != nil {
			kinds = append(kinds, "c2c")
		}
		if st.LatestMessage("group") != nil {
			kinds = append(kinds, "group")
		}
	case "c2c", "group":
		kinds = []string{chatOpt}
	default:
		return []liveResult{{Name: "outbound", Status: "fail", Error: "chat must be c2c, group or both", At: time.Now().UTC()}}
	}
	if len(kinds) == 0 {
		return []liveResult{{Name: "outbound", Status: "blocked", Error: "no inbound messages yet; send a private and a group message to the bot first", At: time.Now().UTC()}}
	}
	assets, assetNotes := liveEnsureAssets(dir)
	var results []liveResult
	for _, kind := range kinds {
		if st.LatestMessage(kind) == nil {
			results = append(results, liveResult{
				Name: "outbound/" + kind, Target: kind, Status: "blocked",
				Error: "no inbound message for chat " + kind, OK: false, At: time.Now().UTC(),
			})
			continue
		}
		results = append(results, liveRunOutboundForChat(ctx, a, st, kind, opts, assets, assetNotes)...)
	}
	liveRecordResult(dir, "outbound", results)
	return results
}

func liveRunOutboundForChat(ctx context.Context, a *Adapter, st *liveState, kind string, opts liveOutboundOptions, assets map[string]string, assetNotes map[string]string) []liveResult {
	var out []liveResult
	only := func(name string) bool {
		if len(opts.Only) == 0 {
			return true
		}
		for _, v := range opts.Only {
			if v == name || v == kind+"/"+name {
				return true
			}
		}
		return false
	}
	add := func(r liveResult) {
		if r.Name != "" && !strings.HasPrefix(r.Name, kind+"/") {
			r.Name = kind + "/" + r.Name
		}
		r.Target = kind
		if r.At.IsZero() {
			r.At = time.Now().UTC()
		}
		out = append(out, r)
	}

	simpleSend := func(name, expect string, passive bool, build func(msg *liveMessage, chat event.Chat, replyTo string) effect.Effect) {
		if !only(name) {
			return
		}
		start := time.Now()
		res := liveResult{Name: name, Category: "outbound", Target: kind, Expected: expect, At: time.Now().UTC()}
		var msg *liveMessage
		replyTo := ""
		if passive {
			msg = st.AllocatePassive(kind)
			if msg == nil {
				res.Status = "blocked"
				res.Error = "no passive reply quota: send a fresh message in QQ " + kind + " chat first"
				res.DurationMS = time.Since(start).Milliseconds()
				add(res)
				return
			}
			replyTo = msg.Receipt
		} else {
			msg = st.LatestMessage(kind)
			if msg == nil {
				res.Status = "blocked"
				res.Error = "no inbound message for chat " + kind
				add(res)
				return
			}
		}
		chat := liveChatFor(kind, msg)
		e := build(msg, chat, replyTo)
		e.ID = fmt.Sprintf("live-%s-%s-%d", kind, name, time.Now().UnixNano())
		if e.DedupKey == "" {
			e.DedupKey = e.ID
		}
		if e.ShardKey == "" {
			e.ShardKey = "live"
		}
		receipt, summary, err := liveSendEffect(ctx, a, e)
		res.Data = summary
		res.DurationMS = time.Since(start).Milliseconds()
		liveApplyExpectation(&res, expect, err, receipt)
		add(res)
	}

	// 1) 文本 / 被动回复 / 重试幂等 / 序号递增
	if only("text_passive") {
		simpleSend("text_passive", "success", true, func(_ *liveMessage, chat event.Chat, replyTo string) effect.Effect {
			return effect.Effect{Action: effect.ActionSend, ReplyTo: replyTo, Chat: chat, Message: effect.Message{
				Segments: []event.Segment{{Type: event.SegmentText, Text: "【T01】被动文本回复 text_passive"}},
			}}
		})
	}
	if only("text_passive_retry_idempotent") {
		res := liveResult{Name: "text_passive_retry_idempotent", Category: "outbound", Target: kind, Expected: "same payload and msg_seq for same effect", At: time.Now().UTC()}
		msg := st.AllocatePassive(kind)
		if msg == nil {
			res.Status = "blocked"
			res.Error = "no passive reply quota: send a fresh message in QQ " + kind + " chat first"
			add(res)
		} else {
			start := time.Now()
			chat := liveChatFor(kind, msg)
			e := effect.Effect{
				ID: "live-retry-" + kind, DedupKey: "live-retry-" + kind, ShardKey: "live",
				Action: effect.ActionSend, ReplyTo: msg.Receipt, Chat: chat,
				Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "【T02】同一 Effect 重试应复用 msg_seq"}}},
			}
			cmd1, sum1, err1 := liveEncodeEffect(a, e)
			cmd2, sum2, err2 := liveEncodeEffect(a, e)
			// 同一 msg_id 下不同 Effect 必须拿到递增的新序号（仅本地编码验证，不额外发送）。
			eOther := e
			eOther.ID += "-other"
			eOther.DedupKey += "-other"
			eOther.Message.Segments = []event.Segment{{Type: event.SegmentText, Text: "【T02】不同 Effect 序号递增"}}
			_, sumOther, errOther := liveEncodeEffect(a, eOther)
			res.Data = map[string]any{"first": sum1, "second": sum2, "other": sumOther}
			res.DurationMS = time.Since(start).Milliseconds()
			switch {
			case err1 != nil || err2 != nil || errOther != nil:
				res.Status, res.Error, res.OK = "fail", fmt.Sprintf("encode errors: %v / %v / %v", err1, err2, errOther), false
			case !bytes.Equal(cmd1.Payload, cmd2.Payload):
				res.Status, res.Error, res.OK = "fail", "same effect encoded to different payloads", false
			default:
				seq1 := liveParamInt(sum1, "msg_seq")
				seqOther := liveParamInt(sumOther, "msg_seq")
				// 发送两次同一命令，验证平台重试/幂等行为（记录两次响应）。
				sendCtx, cancel := context.WithTimeout(ctx, liveCallTimeout())
				r1, errS1 := a.Send(sendCtx, cmd1)
				r2, errS2 := a.Send(sendCtx, cmd2)
				cancel()
				res.Data["send_first_receipt"] = string(r1)
				res.Data["send_second_receipt"] = string(r2)
				res.Data["send_first_error"] = liveErrorString(errS1)
				res.Data["send_second_error"] = liveErrorString(errS2)
				if seq1 <= 0 || seqOther != seq1+1 {
					res.Status, res.Error, res.OK = "fail", fmt.Sprintf("msg_seq did not increment: seq1=%d other=%d", seq1, seqOther), false
				} else if errS1 != nil && errS2 != nil {
					res.Status, res.Error, res.OK = "observed-error", liveErrorString(errS1), true
				} else {
					res.Status, res.OK = "pass", true
					res.Detail = fmt.Sprintf("seq1=%d other=%d receipts=%s/%s", seq1, seqOther, r1, r2)
				}
			}
			add(res)
		}
	}
	if only("text_passive_second") {
		simpleSend("text_passive_second", "success", true, func(_ *liveMessage, chat event.Chat, replyTo string) effect.Effect {
			return effect.Effect{Action: effect.ActionSend, ReplyTo: replyTo, Chat: chat, Message: effect.Message{
				Segments: []event.Segment{{Type: event.SegmentText, Text: "【T03】第二条被动文本回复 text_passive_second"}},
			}}
		})
	}

	// 2) Markdown
	if only("markdown_passive") {
		simpleSend("markdown_passive", "either", true, func(_ *liveMessage, chat event.Chat, replyTo string) effect.Effect {
			return effect.Effect{Action: effect.ActionSend, ReplyTo: replyTo, Chat: chat, Message: effect.Message{
				Markdown: "# QQ Live Markdown\n**加粗** 与 `行内代码`\n> 引用块\n[链接](https://example.com)",
				Segments: []event.Segment{{Type: event.SegmentText, Text: "QQ Live Markdown fallback"}},
			}}
		})
	}
	if only("markdown_active") {
		simpleSend("markdown_active", "either", false, func(_ *liveMessage, chat event.Chat, _ string) effect.Effect {
			return effect.Effect{Action: effect.ActionSend, Chat: chat, Message: effect.Message{
				Markdown: "# QQ Live 主动 Markdown\n**粗体**",
				Segments: []event.Segment{{Type: event.SegmentText, Text: "QQ Live active Markdown fallback"}},
			}}
		})
	}
	if only("markdown_long_fallback_local") {
		res := liveResult{Name: "markdown_long_fallback_local", Category: "outbound", Target: kind, Expected: "markdown >4000 bytes falls back to msg_type=0 and <=4000 bytes", At: time.Now().UTC()}
		msg := st.LatestMessage(kind)
		if msg == nil {
			res.Status, res.Error = "blocked", "no inbound message"
			add(res)
		} else {
			long := "# " + strings.Repeat("长", 1500) // >4000 bytes UTF-8
			e := effect.Effect{
				ID: "live-md-long-" + kind, DedupKey: "live-md-long-" + kind, ShardKey: "live",
				Action: effect.ActionSend, Chat: liveChatFor(kind, msg),
				Message: effect.Message{Markdown: long},
			}
			cmd, summary, err := liveEncodeEffect(a, e)
			res.Data = summary
			if err != nil {
				res.Status, res.Error = "fail", liveErrorString(err)
			} else {
				var call struct {
					Params map[string]any `json:"params"`
				}
				_ = jsonx.Unmarshal(cmd.Payload, &call)
				msgType := liveAnyInt(call.Params["msg_type"])
				content, _ := call.Params["content"].(string)
				if msgType == 0 && len(content) > 0 && len(content) <= maxMarkdownBytes {
					res.OK, res.Status = true, "pass"
					res.Detail = fmt.Sprintf("msg_type=%d content_bytes=%d", msgType, len(content))
				} else {
					res.Status, res.Error = "fail", fmt.Sprintf("msg_type=%d content_bytes=%d (want type=0, 1..%d)", msgType, len(content), maxMarkdownBytes)
				}
			}
			add(res)
		}
	}
	if only("markdown_template_invalid") {
		simpleSend("markdown_template_invalid", "either", true, func(_ *liveMessage, chat event.Chat, replyTo string) effect.Effect {
			return effect.Effect{Action: effect.ActionSend, ReplyTo: replyTo, Chat: chat, Message: effect.Message{
				MarkdownTemplate: &effect.MarkdownTemplate{ID: "live-invalid-template-id", Params: []effect.MarkdownParam{{Key: "title", Values: []string{"live"}}}},
			}}
		})
	}
	if only("markdown_force_verify") {
		simpleSend("markdown_force_verify", "either", true, func(_ *liveMessage, chat event.Chat, replyTo string) effect.Effect {
			return effect.Effect{Action: effect.ActionSend, ReplyTo: replyTo, Chat: chat, Message: effect.Message{
				Markdown:                 "# QQ Live Verify\n![img](https://avatars.githubusercontent.com/u/9919?v=4)",
				ForceVerifyImageResource: true,
			}}
		})
	}

	// 3) ARK / 图文卡片 / 按钮 / 互动
	if only("ark_template") {
		simpleSend("ark_template", "either", true, func(_ *liveMessage, chat event.Chat, replyTo string) effect.Effect {
			return effect.Effect{Action: effect.ActionSend, ReplyTo: replyTo, Chat: chat, Message: effect.Message{
				ARK: &effect.ARKCard{TemplateID: 23, Fields: []effect.ARKField{
					{Key: "#DESC#", Value: "QQ Live ARK 测试"},
					{Key: "#PROMPT#", Value: "ARK 模板 23"},
				}},
			}}
		})
	}
	if only("card_tuwen") {
		simpleSend("card_tuwen", "either", true, func(_ *liveMessage, chat event.Chat, replyTo string) effect.Effect {
			return effect.Effect{Action: effect.ActionSend, ReplyTo: replyTo, Chat: chat, Message: effect.Message{
				Card: &effect.LinkCard{
					Title:       "QQ Live 图文卡片",
					Description: "tuwen card msg_type=8 真机测试",
					URL:         "https://example.com",
					ImageURL:    "https://avatars.githubusercontent.com/u/9919?v=4",
				},
			}}
		})
	}
	if only("buttons_passive") {
		simpleSend("buttons_passive", "either", true, func(_ *liveMessage, chat event.Chat, replyTo string) effect.Effect {
			return effect.Effect{Action: effect.ActionSend, ReplyTo: replyTo, Chat: chat, Message: effect.Message{
				Segments: []event.Segment{{Type: event.SegmentText, Text: "【T04】请点击回调按钮（live_cb_1）或链接按钮"}},
				Buttons: []effect.Button{
					{ID: "live_cb_1", Label: "点击回调", Style: effect.ButtonPrimary, Row: 1},
					{ID: "live_link_1", Label: "打开链接", Style: effect.ButtonLink, URL: "https://example.com", Row: 1},
				},
			}}
		})
	}
	if only("button_command") {
		simpleSend("button_command", "either", true, func(_ *liveMessage, chat event.Chat, replyTo string) effect.Effect {
			return effect.Effect{Action: effect.ActionSend, ReplyTo: replyTo, Chat: chat, Message: effect.Message{
				Segments: []event.Segment{{Type: event.SegmentText, Text: "【T05】指令按钮测试（点击应发送 /live_ping）"}},
				Buttons: []effect.Button{
					{ID: "live_cmd_1", Label: "指令按钮", Style: effect.ButtonPrimary, Command: "/live_ping", Row: 1},
				},
			}}
		})
	}
	if only("button_modal") {
		simpleSend("button_modal", "either", true, func(_ *liveMessage, chat event.Chat, replyTo string) effect.Effect {
			return effect.Effect{Action: effect.ActionSend, ReplyTo: replyTo, Chat: chat, Message: effect.Message{
				Segments: []event.Segment{{Type: event.SegmentText, Text: "【T06】二次确认弹窗按钮"}},
				Buttons: []effect.Button{
					{ID: "live_modal_1", Label: "弹窗确认", Style: effect.ButtonPrimary, Row: 1,
						Modal: &effect.ButtonModal{Content: "确认执行 live 测试？", ConfirmText: "确认", CancelText: "取消"}},
				},
			}}
		})
	}

	// 4) 主动消息观察
	if only("text_active") {
		simpleSend("text_active", "either", false, func(_ *liveMessage, chat event.Chat, _ string) effect.Effect {
			return effect.Effect{Action: effect.ActionSend, Chat: chat, Message: effect.Message{
				Segments: []event.Segment{{Type: event.SegmentText, Text: "【A01】主动文本消息 text_active"}},
			}}
		})
	}
	if only("active_media_image") {
		if path := assets["image_png"]; path != "" {
			simpleSend("active_media_image", "either", false, func(_ *liveMessage, chat event.Chat, _ string) effect.Effect {
				return effect.Effect{Action: effect.ActionSend, Chat: chat, Message: effect.Message{
					Segments: []event.Segment{{Type: event.SegmentImage, Name: "live-active.png", MIME: "image/png",
						Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(mustLiveJSONString(path))}}},
				}}
			})
		}
	}

	// 5) 媒体富消息（被动，覆盖图片/视频/音频/文件/分片上传）
	if only("media_image_local") {
		if path := assets["image_png"]; path != "" {
			simpleSend("media_image_local", "either", true, func(_ *liveMessage, chat event.Chat, replyTo string) effect.Effect {
				return effect.Effect{Action: effect.ActionSend, ReplyTo: replyTo, Chat: chat, Message: effect.Message{
					Segments: []event.Segment{
						{Type: event.SegmentText, Text: "【M01】本地 PNG 图片"},
						{Type: event.SegmentImage, Name: "live-image.png", MIME: "image/png",
							Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(mustLiveJSONString(path))}},
					},
				}}
			})
		}
	}
	if only("media_image_url") {
		simpleSend("media_image_url", "either", true, func(_ *liveMessage, chat event.Chat, replyTo string) effect.Effect {
			return effect.Effect{Action: effect.ActionSend, ReplyTo: replyTo, Chat: chat, Message: effect.Message{
				Segments: []event.Segment{
					{Type: event.SegmentText, Text: "【M02】URL 图片"},
					{Type: event.SegmentImage, URL: "https://avatars.githubusercontent.com/u/9919?v=4", Name: "url-image.png"},
				},
			}}
		})
	}
	if only("media_audio_local") {
		path := assets["audio"]
		if path != "" {
			name := filepath.Base(path)
			mime := "audio/wav"
			if strings.HasSuffix(strings.ToLower(name), ".mp3") {
				mime = "audio/mpeg"
			}
			simpleSend("media_audio_local", "either", true, func(_ *liveMessage, chat event.Chat, replyTo string) effect.Effect {
				return effect.Effect{Action: effect.ActionSend, ReplyTo: replyTo, Chat: chat, Message: effect.Message{
					Segments: []event.Segment{
						{Type: event.SegmentText, Text: "【M03】本地音频"},
						{Type: event.SegmentAudio, Name: name, MIME: mime,
							Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(mustLiveJSONString(path))}},
					},
				}}
			})
		}
	}
	if only("media_video_local") {
		if path := assets["video_mp4"]; path != "" {
			simpleSend("media_video_local", "either", true, func(_ *liveMessage, chat event.Chat, replyTo string) effect.Effect {
				return effect.Effect{Action: effect.ActionSend, ReplyTo: replyTo, Chat: chat, Message: effect.Message{
					Segments: []event.Segment{
						{Type: event.SegmentText, Text: "【M04】本地视频"},
						{Type: event.SegmentVideo, Name: "live-video.mp4", MIME: "video/mp4",
							Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(mustLiveJSONString(path))}},
					},
				}}
			})
		} else if only("media_video_local") {
			add(liveResult{Name: "media_video_local", Category: "outbound", Target: kind, Status: "skip", Detail: assetNotes["video_mp4"], OK: true, At: time.Now().UTC()})
		}
	}
	if only("media_file_local") {
		if path := assets["file_txt"]; path != "" {
			simpleSend("media_file_local", "either", true, func(_ *liveMessage, chat event.Chat, replyTo string) effect.Effect {
				return effect.Effect{Action: effect.ActionSend, ReplyTo: replyTo, Chat: chat, Message: effect.Message{
					Segments: []event.Segment{
						{Type: event.SegmentText, Text: "【M05】本地文本文件"},
						{Type: event.SegmentFile, Name: "live-note.txt", MIME: "text/plain",
							Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(mustLiveJSONString(path))}},
					},
				}}
			})
		}
	}
	if only("media_file_chunked") && !opts.SkipHeavy {
		if path := assets["file_big"]; path != "" {
			simpleSend("media_file_chunked", "either", true, func(_ *liveMessage, chat event.Chat, replyTo string) effect.Effect {
				return effect.Effect{Action: effect.ActionSend, ReplyTo: replyTo, Chat: chat, Message: effect.Message{
					Segments: []event.Segment{
						{Type: event.SegmentText, Text: "【M06】>5MiB 分片上传文件"},
						{Type: event.SegmentFile, Name: "live-big.bin", MIME: "application/octet-stream",
							Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(mustLiveJSONString(path))}},
					},
				}}
			})
		}
	}

	// 6) 引用回复
	if only("reply_reference") {
		simpleSend("reply_reference", "either", true, func(msg *liveMessage, chat event.Chat, replyTo string) effect.Effect {
			return effect.Effect{Action: effect.ActionSend, ReplyTo: replyTo, Chat: chat, Message: effect.Message{
				Segments: []event.Segment{
					{Type: event.SegmentReply, ReplyToID: msg.NativeID},
					{Type: event.SegmentText, Text: "【R01】引用回复测试"},
				},
			}}
		})
	}

	// 7) C2C 专属：typing / suggest_prompt / wakeup / stream
	if only("typing") {
		res := liveResult{Name: "typing", Category: "outbound", Target: kind, At: time.Now().UTC()}
		msg := st.LatestMessage(kind)
		if msg == nil {
			res.Status, res.Error = "blocked", "no inbound message"
			add(res)
		} else {
			start := time.Now()
			callCtx, cancel := context.WithTimeout(ctx, liveCallTimeout())
			var err error
			if kind == "c2c" {
				res.Expected = "success"
				err = a.SendTyping(callCtx, msg.ChatID)
			} else {
				res.Expected = "ErrNotSupported"
				err = a.SendTyping(callCtx, msg.ChatID)
			}
			cancel()
			res.DurationMS = time.Since(start).Milliseconds()
			if kind == "c2c" {
				liveApplyExpectation(&res, "either", err, "")
			} else if errors.Is(err, transport.ErrNotSupported) {
				res.OK, res.Status, res.Detail = true, "pass", "group typing -> ErrNotSupported"
			} else if err != nil {
				// 群聊没有 C2C ticket；只要不是 C2C 静默发送就算符合当前实现预期。
				res.OK, res.Status, res.Detail = true, "observed-error", "group typing err="+err.Error()
			} else {
				res.Status, res.Error = "fail", "group typing unexpectedly succeeded"
			}
			add(res)
		}
	}
	if only("suggest_prompts") {
		if kind == "c2c" {
			simpleSend("suggest_prompts", "either", true, func(_ *liveMessage, chat event.Chat, replyTo string) effect.Effect {
				return effect.Effect{Action: effect.ActionSend, ReplyTo: replyTo, Chat: chat, Message: effect.Message{
					Segments:       []event.Segment{{Type: event.SegmentText, Text: "【C01】suggest_prompt 测试"}},
					SuggestPrompts: []string{"继续", "再来一个"},
				}}
			})
		} else {
			res := liveResult{Name: "suggest_prompts", Category: "outbound", Target: kind, Expected: "ErrNotSupported in group", At: time.Now().UTC()}
			msg := st.LatestMessage(kind)
			if msg == nil {
				res.Status, res.Error = "blocked", "no inbound message"
				add(res)
			} else {
				e := effect.Effect{ID: "live-suggest-group", DedupKey: "live-suggest-group", ShardKey: "live", Action: effect.ActionSend, Chat: liveChatFor(kind, msg),
					Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "x"}}, SuggestPrompts: []string{"x"}}}
				_, summary, err := liveEncodeEffect(a, e)
				res.Data = summary
				if errors.Is(err, transport.ErrNotSupported) {
					res.OK, res.Status, res.Detail = true, "pass", "group suggest_prompt -> ErrNotSupported"
				} else {
					res.Status, res.Error = "fail", fmt.Sprintf("want ErrNotSupported, got %v", err)
				}
				add(res)
			}
		}
	}
	if only("wakeup") {
		if kind == "c2c" {
			simpleSend("wakeup", "either", false, func(_ *liveMessage, chat event.Chat, _ string) effect.Effect {
				return effect.Effect{Action: effect.ActionSend, Chat: chat, Message: effect.Message{
					Segments: []event.Segment{{Type: event.SegmentText, Text: "【C02】is_wakeup 互动召回消息"}},
					Wakeup:   true,
				}}
			})
		} else {
			res := liveResult{Name: "wakeup", Category: "outbound", Target: kind, Expected: "ErrNotSupported in group", At: time.Now().UTC()}
			msg := st.LatestMessage(kind)
			if msg == nil {
				res.Status, res.Error = "blocked", "no inbound message"
				add(res)
			} else {
				e := effect.Effect{ID: "live-wakeup-group", DedupKey: "live-wakeup-group", ShardKey: "live", Action: effect.ActionSend, Chat: liveChatFor(kind, msg),
					Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "x"}}, Wakeup: true}}
				_, summary, err := liveEncodeEffect(a, e)
				res.Data = summary
				if errors.Is(err, transport.ErrNotSupported) {
					res.OK, res.Status, res.Detail = true, "pass", "group wakeup -> ErrNotSupported"
				} else {
					res.Status, res.Error = "fail", fmt.Sprintf("want ErrNotSupported, got %v", err)
				}
				add(res)
			}
		}
	}
	if only("stream") {
		if kind == "c2c" {
			res := liveResult{Name: "stream", Category: "outbound", Target: kind, Expected: "send seq0 then final seq1", At: time.Now().UTC()}
			msg := st.AllocatePassive(kind)
			if msg == nil {
				res.Status, res.Error = "blocked", "no passive reply quota: send a fresh message in QQ c2c chat first"
				add(res)
			} else {
				start := time.Now()
				chat := liveChatFor(kind, msg)
				streamID := fmt.Sprintf("live-stream-%d", time.Now().UnixNano())
				base := effect.Effect{ShardKey: "live", Action: effect.ActionSend, ReplyTo: msg.Receipt, Chat: chat}
				e0 := base
				e0.ID, e0.DedupKey = streamID+"-0", streamID+"-0"
				e0.Message = effect.Message{
					Segments: []event.Segment{{Type: event.SegmentText, Text: "流式消息 第一片"}},
					Stream:   &effect.StreamSpec{ID: streamID, Seq: 0},
				}
				e1 := base
				e1.ID, e1.DedupKey = streamID+"-1", streamID+"-1"
				e1.Message = effect.Message{
					Segments: []event.Segment{{Type: event.SegmentText, Text: "流式消息 第一片 + 第二片（Final）"}},
					Stream:   &effect.StreamSpec{ID: streamID, Seq: 1, Final: true},
				}
				r0, sum0, err0 := liveSendEffect(ctx, a, e0)
				r1, sum1, err1 := liveSendEffect(ctx, a, e1)
				res.Data = map[string]any{"seq0": sum0, "seq1": sum1, "receipt0": string(r0), "receipt1": string(r1)}
				res.DurationMS = time.Since(start).Milliseconds()
				switch {
				case err0 == nil && err1 == nil && r0 != "" && r1 != "":
					res.OK, res.Status, res.Detail = true, "pass", fmt.Sprintf("receipts=%s/%s", r0, r1)
				case err0 != nil || err1 != nil:
					res.Status, res.Error, res.OK = "observed-error", fmt.Sprintf("seq0 err=%v; seq1 err=%v", err0, err1), true
				default:
					res.Status, res.Error = "fail", "missing receipts"
				}
				add(res)
			}
		} else {
			res := liveResult{Name: "stream", Category: "outbound", Target: kind, Expected: "ErrNotSupported in group", At: time.Now().UTC()}
			msg := st.LatestMessage(kind)
			if msg == nil {
				res.Status, res.Error = "blocked", "no inbound message"
				add(res)
			} else {
				e := effect.Effect{ID: "live-stream-group", DedupKey: "live-stream-group", ShardKey: "live", Action: effect.ActionSend, Chat: liveChatFor(kind, msg),
					Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "x"}}, Stream: &effect.StreamSpec{ID: "x", Seq: 0}}}
				_, summary, err := liveEncodeEffect(a, e)
				res.Data = summary
				if errors.Is(err, transport.ErrNotSupported) {
					res.OK, res.Status, res.Detail = true, "pass", "group stream -> ErrNotSupported"
				} else {
					res.Status, res.Error = "fail", fmt.Sprintf("want ErrNotSupported, got %v", err)
				}
				add(res)
			}
		}
	}

	// 8) 消息撤回 / 反应不支持（本地契约）
	if only("delete_own_message") {
		res := liveResult{Name: "delete_own_message", Category: "outbound", Target: kind, Expected: "send + delete own message", At: time.Now().UTC()}
		msg := st.AllocatePassive(kind)
		if msg == nil {
			res.Status, res.Error = "blocked", "no passive reply quota: send a fresh message first"
			add(res)
		} else {
			start := time.Now()
			chat := liveChatFor(kind, msg)
			eSend := effect.Effect{ID: fmt.Sprintf("live-del-send-%d", time.Now().UnixNano()), ShardKey: "live", Action: effect.ActionSend, ReplyTo: msg.Receipt, Chat: chat,
				Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "【D01】这条消息将被机器人撤回"}}}}
			eSend.DedupKey = eSend.ID
			receipt, sumSend, err := liveSendEffect(ctx, a, eSend)
			res.Data = map[string]any{"send": sumSend}
			if err != nil {
				res.Status, res.Error, res.DurationMS = "observed-error", liveErrorString(err), time.Since(start).Milliseconds()
				add(res)
				return out
			}
			if receipt == "" || receipt == "qq:ok" {
				res.Status, res.Error = "fail", fmt.Sprintf("send returned no message id receipt=%q", receipt)
				add(res)
				return out
			}
			eDel := effect.Effect{ID: eSend.ID + "-del", DedupKey: eSend.ID + "-del", ShardKey: "live", Action: effect.ActionDelete, Chat: chat,
				Message: effect.Message{MessageID: string(receipt)}}
			_, sumDel, errDel := liveSendEffect(ctx, a, eDel)
			res.Data["delete"] = sumDel
			res.DurationMS = time.Since(start).Milliseconds()
			if errDel != nil {
				// 平台可能限制撤回；记录为观察结果，后续人工核对。
				res.Status, res.Error, res.OK = "observed-error", liveErrorString(errDel), true
			} else {
				res.OK, res.Status, res.Detail = true, "pass", "deleted message "+string(receipt)
			}
			add(res)
		}
	}
	if only("reaction_local_unsupported") {
		res := liveResult{Name: "reaction_local_unsupported", Category: "outbound", Target: kind, Expected: "ErrNotSupported for group/c2c reaction", At: time.Now().UTC()}
		msg := st.LatestMessage(kind)
		if msg == nil {
			res.Status, res.Error = "blocked", "no inbound message"
			add(res)
		} else {
			e := effect.Effect{ID: "live-react", DedupKey: "live-react", ShardKey: "live", Action: effect.ActionReact, Chat: liveChatFor(kind, msg),
				Message: effect.Message{MessageID: "x", Segments: []event.Segment{{Type: event.SegmentFace, FaceID: "1"}}}}
			_, summary, err := liveEncodeEffect(a, e)
			res.Data = summary
			if errors.Is(err, transport.ErrNotSupported) {
				res.OK, res.Status, res.Detail = true, "pass", "reaction -> ErrNotSupported"
			} else {
				res.Status, res.Error = "fail", fmt.Sprintf("want ErrNotSupported, got %v", err)
			}
			add(res)
		}
	}

	// 9) 能力核对
	if only("capabilities") {
		caps := a.Capabilities()
		res := liveResult{Name: "capabilities", Category: "contract", Target: kind, Expected: "capability snapshot", OK: true, Status: "info", At: time.Now().UTC()}
		res.Data = map[string]any{
			"actions": caps.Actions, "max_text_bytes": caps.MaxTextBytes, "max_media_bytes": caps.MaxMediaBytes,
			"media_upload": caps.MediaUpload, "media_download": caps.MediaDownload, "markdown": caps.Markdown,
			"ark": caps.ARK, "materials": caps.Materials, "buttons": caps.Buttons, "stream": caps.Stream,
			"channel_reactions": caps.ChannelReactions, "passive_max_age": caps.Passive.MaxAge.String(),
			"ack_deadline": caps.AckDeadline.String(), "shardable": caps.Shardable,
		}
		add(res)
	}
	return out
}

func liveApplyExpectation(res *liveResult, expect string, err error, receipt transport.Receipt) {
	if err == nil {
		switch expect {
		case "success", "either":
			res.OK, res.Status = true, "pass"
			if receipt != "" {
				res.Detail = "receipt=" + string(receipt)
			}
		case "reject":
			res.OK, res.Status, res.Error = true, "unexpected-success", "expected rejection but succeeded receipt="+string(receipt)
		case "unsupported":
			res.Status, res.Error = "fail", "expected ErrNotSupported but succeeded"
		default:
			res.OK, res.Status = true, "pass"
		}
		return
	}
	res.Error = liveErrorString(err)
	switch expect {
	case "success":
		res.Status = "fail"
		res.OK = false
	case "either":
		res.Status = "observed-error"
		res.OK = true
	case "reject":
		res.OK, res.Status = true, "pass-rejected"
	case "unsupported":
		if errors.Is(err, transport.ErrNotSupported) {
			res.OK, res.Status = true, "pass"
		} else {
			res.Status = "fail"
		}
	default:
		res.Status = "observed-error"
		res.OK = true
	}
}

func liveParamInt(summary map[string]any, key string) int {
	if summary == nil {
		return 0
	}
	params, _ := summary["params"].(map[string]any)
	return liveAnyInt(params[key])
}

func liveAnyInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case string:
		var i int
		_, _ = fmt.Sscanf(n, "%d", &i)
		return i
	default:
		return 0
	}
}

func mustLiveJSONString(s string) string {
	raw, _ := jsonx.Marshal(s)
	return string(raw)
}

// liveEnsureAssets 在 logs/qq-live/assets 生成本地媒体样本；视频/音频优先用 ffmpeg，
// 失败时通过 notes 说明并跳过对应媒体用例。
func liveEnsureAssets(dir string) (map[string]string, map[string]string) {
	assetDir := filepath.Join(dir, "assets")
	_ = os.MkdirAll(assetDir, 0o755)
	assets := map[string]string{}
	notes := map[string]string{}

	pngPath := filepath.Join(assetDir, "live-image.png")
	if !liveFileSizeOK(pngPath, 100) {
		if err := writeLivePNG(pngPath); err != nil {
			notes["image_png"] = err.Error()
		}
	}
	if liveFileSizeOK(pngPath, 100) {
		assets["image_png"] = pngPath
	}

	txtPath := filepath.Join(assetDir, "live-note.txt")
	if !liveFileSizeOK(txtPath, 10) {
		_ = os.WriteFile(txtPath, []byte("remilia qq live probe text file\n"), 0o600)
	}
	assets["file_txt"] = txtPath

	bigPath := filepath.Join(assetDir, "live-big.bin")
	const bigSize = 5<<20 + 1
	if info, err := os.Stat(bigPath); err != nil || info.Size() != bigSize {
		buf := bytes.Repeat([]byte("remilia-live-big-file-0123456789\n"), bigSize/(len("remilia-live-big-file-0123456789\n"))+1)
		_ = os.WriteFile(bigPath, buf[:bigSize], 0o600)
	}
	if liveFileSizeOK(bigPath, bigSize) {
		assets["file_big"] = bigPath
	}

	wavPath := filepath.Join(assetDir, "live-audio.wav")
	if !liveFileSizeOK(wavPath, 100) {
		if err := writeLiveWAV(wavPath); err != nil {
			notes["audio"] = err.Error()
		}
	}
	if liveFileSizeOK(wavPath, 100) {
		assets["audio"] = wavPath
	}
	// 优先尝试 mp3（QQ 文档音频更常见 mp3/silk）。
	mp3Path := filepath.Join(assetDir, "live-audio.mp3")
	if !liveFileSizeOK(mp3Path, 100) {
		if err := liveFFmpeg("-f", "lavfi", "-i", "sine=frequency=440:duration=0.6", "-c:a", "libmp3lame", "-b:a", "64k", "-y", mp3Path); err == nil && liveFileSizeOK(mp3Path, 100) {
			assets["audio"] = mp3Path
		}
	} else {
		assets["audio"] = mp3Path
	}

	mp4Path := filepath.Join(assetDir, "live-video.mp4")
	if liveFileSizeOK(mp4Path, 1000) {
		assets["video_mp4"] = mp4Path
	} else {
		err := liveFFmpeg("-f", "lavfi", "-i", "testsrc=size=160x120:rate=10:duration=1",
			"-c:v", "libx264", "-pix_fmt", "yuv420p", "-movflags", "+faststart", "-y", mp4Path)
		if err != nil || !liveFileSizeOK(mp4Path, 1000) {
			err = liveFFmpeg("-f", "lavfi", "-i", "testsrc=size=160x120:rate=10:duration=1",
				"-c:v", "mpeg4", "-q:v", "5", "-y", mp4Path)
		}
		if err == nil && liveFileSizeOK(mp4Path, 1000) {
			assets["video_mp4"] = mp4Path
		} else if err != nil {
			notes["video_mp4"] = err.Error()
		} else {
			notes["video_mp4"] = "ffmpeg produced empty video"
		}
	}
	return assets, notes
}

func liveFileSizeOK(path string, min int64) bool {
	info, err := os.Stat(path)
	return err == nil && info.Size() >= min
}

func writeLivePNG(path string) error {
	img := image.NewRGBA(image.Rect(0, 0, 96, 96))
	for y := 0; y < 96; y++ {
		for x := 0; x < 96; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x * 2), G: uint8(y * 2), B: 180, A: 255})
		}
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return png.Encode(f, img)
}

func writeLiveWAV(path string) error {
	const (
		sampleRate = 8000
		seconds    = 0.5
		samples    = int(sampleRate * seconds)
	)
	var data bytes.Buffer
	for i := 0; i < samples; i++ {
		v := int16(8000 * math.Sin(2*math.Pi*440*float64(i)/sampleRate))
		_ = binary.Write(&data, binary.LittleEndian, v)
	}
	pcm := data.Bytes()
	var out bytes.Buffer
	out.WriteString("RIFF")
	_ = binary.Write(&out, binary.LittleEndian, uint32(36+len(pcm)))
	out.WriteString("WAVEfmt ")
	_ = binary.Write(&out, binary.LittleEndian, uint32(16))
	_ = binary.Write(&out, binary.LittleEndian, uint16(1))
	_ = binary.Write(&out, binary.LittleEndian, uint16(1))
	_ = binary.Write(&out, binary.LittleEndian, uint32(sampleRate))
	_ = binary.Write(&out, binary.LittleEndian, uint32(sampleRate*2))
	_ = binary.Write(&out, binary.LittleEndian, uint16(2))
	_ = binary.Write(&out, binary.LittleEndian, uint16(16))
	out.WriteString("data")
	_ = binary.Write(&out, binary.LittleEndian, uint32(len(pcm)))
	out.Write(pcm)
	return os.WriteFile(path, out.Bytes(), 0o600)
}

func liveFFmpeg(args ...string) error {
	path, err := exec.LookPath("ffmpeg")
	if err != nil {
		return err
	}
	cmd := exec.Command(path, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("ffmpeg: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
