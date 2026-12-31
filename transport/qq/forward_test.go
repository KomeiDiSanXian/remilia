package qq

// forward_test.go 回归 #882：QQ 入站合并转发（102 直发 / 103 引用 102）
// 结构化解析、嵌套引用/记录、附件归一化与普通文本兜底。

import (
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const fwdFlatRecord882 = `[月莫法师和蕾米莉亚的聊天记录]
=== 消息 1 ===
[消息内容] /update now
[发送者] 月莫法师

=== 消息 2 ===
[消息内容] 🎉 更新完成，机器人即将重启（约 30 秒）...
[发送者] 蕾米莉亚

=== 消息 3 ===
[发送者] 蕾米莉亚
[附件1] 类型:图片 文件名:AA822D02B16BB0D5A4991A98D591D069.png 尺寸:600x503 大小:30.8KB URL:https://multimedia.nt.qq.com.cn/download?appid=1406&fileid=EhTTrSez3zCNzYQ&rkey=CAMSOLgthq-6lGU&spec=0

=== 消息 4 ===
[消息内容] /mc 103.91.208.156:25565
[发送者] 月莫法师
`

const fwdLive102Shape882 = `[群聊的聊天记录]
=== 消息 1 ===
[消息内容]  123
[发送者] 月莫法师
=== 消息 2 ===
[消息内容]
[发送者] 月莫法师
[附件1] 类型:图片 文件名:live-102.png 尺寸:1352x1603 大小:556.3KB URL:https://multimedia.nt.qq.com.cn/download?fileid=live102
`

const quotedRecordNested882 = `=== 消息 1 ===
[消息内容] [月莫法师和蕾米莉亚的聊天记录]
[消息类型] 引用消息
[关联消息]
--- 第1条 ---
    [消息内容] /mc 106.53.117.73:25565
    [发送者] 月莫法师
--- 第2条 ---
    [发送者] 蕾米莉亚
    [附件1] 类型:图片 文件名:299B86AD474E9ACB7B503B855710B831.png 尺寸:600x503 大小:28.1KB URL:https://multimedia.nt.qq.com.cn/download?fileid=img2&spec=0
--- 第3条 ---
    [消息内容] [嵌套记录标题]
    [发送者] 月莫法师
    [消息类型] 合并转发消息
    [关联消息]
    --- 第1条 ---
        [消息内容] /update now
        [发送者] 月莫法师
    --- 第2条 ---
        [消息内容] <faceType=1,faceId="178",ext="eyJ0ZXh0Ijoi5pac55y856yRIn0=">表情行
        [发送者] 蕾米莉亚
        [附件1] 类型:视频 文件名:clip.mp4 尺寸:1280x720 大小:1.5MB URL:https://e/clip.mp4
        [附件2] 类型:文件 文件名:game.zip 大小:2MB URL:https://e/game.zip
    --- 第3条 ---
        [消息内容] 引用
        [发送者] 蕾米莉亚
        [消息类型] 引用消息
        [关联消息]
        --- 第1条 ---
            [消息内容] [聊天记录]
            [消息类型] 引用消息
--- 第2条 ---
    [消息内容] 多行第一行
    多行第二行
    [发送者] 月莫法师
`

func decodeQQForward882(t *testing.T, a *Adapter, eventType string, data map[string]any) event.Event {
	t.Helper()
	payload, err := jsonx.Marshal(map[string]any{
		"op": 0, "id": "evt-882", "t": eventType, "d": data,
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	ev, err := a.Decode(transport.Delivery{
		Receipt: "r-882",
		Raw:     transport.RawEvent{Payload: payload},
	})
	if err != nil {
		t.Fatalf("Decode(%s): %v", eventType, err)
	}
	return ev
}

func forwardRecordFromSegment882(t *testing.T, seg event.Segment) event.ForwardRecord {
	t.Helper()
	raw, ok := seg.Extra[event.SegmentExtraForwardNodes]
	if !ok {
		t.Fatalf("segment missing %s extra: %+v", event.SegmentExtraForwardNodes, seg)
	}
	var rec event.ForwardRecord
	if err := jsonx.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("unmarshal forward record %s: %v", raw, err)
	}
	return rec
}

func quotedForwardFromReply882(t *testing.T, ev event.Event) event.ForwardRecord {
	t.Helper()
	for _, seg := range ev.Segments {
		if seg.Type != event.SegmentReply {
			continue
		}
		raw, ok := seg.Extra[event.SegmentExtraQuotedForward]
		if !ok {
			return event.ForwardRecord{}
		}
		var rec event.ForwardRecord
		if err := jsonx.Unmarshal(raw, &rec); err != nil {
			t.Fatalf("unmarshal quote_forward %s: %v", raw, err)
		}
		return rec
	}
	t.Fatalf("no reply segment in %+v", ev.Segments)
	return event.ForwardRecord{}
}

// TestQQForward102DirectC2CAndGroup882 覆盖直发 102 的完整结构：结构化节点、
// 发送者/正文/图片附件尺寸大小 URL、标题摘要，以及 Content 为空防命令误触发。
func TestQQForward102DirectC2CAndGroup882(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	for _, tc := range []struct {
		name      string
		eventType string
		data      map[string]any
	}{
		{
			name: "c2c", eventType: "C2C_MESSAGE_CREATE",
			data: map[string]any{
				"id": "msg-fwd-c2c", "content": fwdFlatRecord882, "message_type": 102,
				"timestamp": "2026-12-31T00:00:00Z",
				"author":    map[string]any{"user_openid": "u1"},
			},
		},
		{
			name: "group", eventType: "GROUP_MESSAGE_CREATE",
			data: map[string]any{
				"id": "msg-fwd-group", "content": fwdFlatRecord882, "message_type": 102,
				"group_openid": "g1", "timestamp": "2026-12-31T00:00:00Z",
				"author": map[string]any{"member_openid": "u1", "username": "月莫法师"},
			},
		},
		{
			name: "group-at", eventType: "GROUP_AT_MESSAGE_CREATE",
			data: map[string]any{
				"id": "msg-fwd-group-at", "content": fwdFlatRecord882, "message_type": 102,
				"group_openid": "g1", "timestamp": "2026-12-31T00:00:00Z",
				"author": map[string]any{"member_openid": "u1", "username": "月莫法师"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev := decodeQQForward882(t, a, tc.eventType, tc.data)
			if len(ev.Segments) != 1 || ev.Segments[0].Type != event.SegmentForward {
				t.Fatalf("segments = %+v, want one SegmentForward", ev.Segments)
			}
			seg := ev.Segments[0]
			rec := forwardRecordFromSegment882(t, seg)
			if rec.Title != "月莫法师和蕾米莉亚的聊天记录" || len(rec.Nodes) != 4 {
				t.Fatalf("record = %+v", rec)
			}
			if rec.Nodes[0].Sender.DisplayName != "月莫法师" ||
				len(rec.Nodes[0].Segments) != 1 || rec.Nodes[0].Segments[0].Text != "/update now" {
				t.Fatalf("node 1 = %+v", rec.Nodes[0])
			}
			if got := rec.Nodes[1].Segments[0].Text; got != "🎉 更新完成，机器人即将重启（约 30 秒）..." {
				t.Fatalf("node 2 text = %q", got)
			}
			img := rec.Nodes[2].Segments
			if len(img) != 1 || img[0].Type != event.SegmentImage ||
				img[0].Name != "AA822D02B16BB0D5A4991A98D591D069.png" || img[0].Size != 31539 ||
				!strings.Contains(img[0].URL, "appid=1406&fileid=EhTTrSez3zCNzYQ&rkey=CAMSOLgthq-6lGU&spec=0") ||
				string(img[0].Extra["width"]) != "600" || string(img[0].Extra["height"]) != "503" {
				t.Fatalf("node 3 image = %+v", img)
			}
			if rec.Nodes[3].Segments[0].Text != "/mc 103.91.208.156:25565" {
				t.Fatalf("node 4 = %+v", rec.Nodes[3])
			}
			var title, summary string
			_ = jsonx.Unmarshal(seg.Extra[event.SegmentExtraTitle], &title)
			_ = jsonx.Unmarshal(seg.Extra[event.SegmentExtraSummary], &summary)
			if title != rec.Title || !strings.Contains(summary, "月莫法师: /update now") ||
				!strings.Contains(summary, "共 4 条消息") {
				t.Fatalf("title=%q summary=%q", title, summary)
			}
			if event.Content(ev) != "" {
				t.Fatalf("record content leaked as text: %q", event.Content(ev))
			}
		})
	}
}

// TestQQForwardLive102Shape882 覆盖 2026-12-31 现场直发 102 形态。
func TestQQForwardLive102Shape882(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	ev := decodeQQForward882(t, a, "GROUP_MESSAGE_CREATE", map[string]any{
		"id": "msg-live-102", "content": fwdLive102Shape882, "message_type": 102,
		"group_openid": "g1", "timestamp": "2026-12-31T00:00:00Z",
		"author": map[string]any{"member_openid": "u1"},
	})
	if len(ev.Segments) != 1 || ev.Segments[0].Type != event.SegmentForward {
		t.Fatalf("segments = %+v", ev.Segments)
	}
	rec := forwardRecordFromSegment882(t, ev.Segments[0])
	if rec.Title != "群聊的聊天记录" || len(rec.Nodes) != 2 {
		t.Fatalf("record = %+v", rec)
	}
	if got := rec.Nodes[0].Segments[0].Text; got != "123" {
		t.Fatalf("node1 text = %q", got)
	}
	if len(rec.Nodes[1].Segments) != 1 || rec.Nodes[1].Segments[0].Type != event.SegmentImage {
		t.Fatalf("node2 = %+v", rec.Nodes[1])
	}
	img := rec.Nodes[1].Segments[0]
	if img.Name != "live-102.png" || img.Size != 569651 ||
		string(img.Extra["width"]) != "1352" || string(img.Extra["height"]) != "1603" {
		t.Fatalf("live image = %+v", img)
	}
	if event.Content(ev) != "" {
		t.Fatalf("content = %q, want empty", event.Content(ev))
	}
}

// TestQQForward102PlainTextFallback882 覆盖不可解析 102 内容时无数据丢失兜底。
func TestQQForward102PlainTextFallback882(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	cases := []string{
		"这不是聊天记录，只是普通文本",
		"=== 消息 1 ===\n[消息内容]\n[发送者]",
	}
	for _, content := range cases {
		ev := decodeQQForward882(t, a, "C2C_MESSAGE_CREATE", map[string]any{
			"id": "msg-fwd-plain", "content": content, "message_type": 102,
			"timestamp": "2026-12-31T00:00:00Z",
			"author":    map[string]any{"user_openid": "u1"},
		})
		if len(ev.Segments) != 1 || ev.Segments[0].Type != event.SegmentText ||
			ev.Segments[0].Text != strings.TrimSpace(content) {
			t.Fatalf("fallback segments = %+v, want original content %q", ev.Segments, content)
		}
		if event.Content(ev) != strings.TrimSpace(content) {
			t.Fatalf("fallback content = %q", event.Content(ev))
		}
	}
}

// TestQQForward103QuoteNested882 覆盖 103 引用 102 的现场形态：msg_elements[0]
// 无 message_type，嵌套引用/嵌套记录/多行正文/内联表情/图片视频文件附件。
func TestQQForward103QuoteNested882(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	for _, tc := range []struct {
		name      string
		eventType string
		author    map[string]any
		extra     map[string]any
	}{
		{
			name: "c2c", eventType: "C2C_MESSAGE_CREATE",
			author: map[string]any{"user_openid": "u1"},
		},
		{
			name: "group", eventType: "GROUP_MESSAGE_CREATE",
			author: map[string]any{"member_openid": "u1", "username": "Alice"},
			extra:  map[string]any{"group_openid": "g1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := map[string]any{
				"id": "msg-quote-fwd", "content": "能看到这个聊天记录吗？", "message_type": 103,
				"timestamp": "2026-12-31T00:00:00Z", "author": tc.author,
				"message_scene": map[string]any{"source": "default", "ext": []string{
					"msg_idx=REFIDX_current", "ref_msg_idx=TMP_93b5da4d-84f7-4c6c-823e-83430c0d2c99",
				}},
				"parallel_message": map[string]any{"msg_nodes": []any{
					map[string]any{"message_type": 0, "content": "[聊天记录]"},
				}},
				"msg_elements": []any{
					map[string]any{"content": quotedRecordNested882},
				},
			}
			for k, v := range tc.extra {
				data[k] = v
			}
			ev := decodeQQForward882(t, a, tc.eventType, data)
			if len(ev.Segments) != 2 || ev.Segments[0].Type != event.SegmentReply ||
				ev.Segments[0].ReplyToID != "TMP_93b5da4d-84f7-4c6c-823e-83430c0d2c99" ||
				ev.Segments[1].Type != event.SegmentText || ev.Segments[1].Text != "能看到这个聊天记录吗？" {
				t.Fatalf("segments = %+v", ev.Segments)
			}
			rec := quotedForwardFromReply882(t, ev)
			if rec.Title != "月莫法师和蕾米莉亚的聊天记录" || len(rec.Nodes) != 4 {
				t.Fatalf("record title=%q nodes=%d: %+v", rec.Title, len(rec.Nodes), rec)
			}
			if rec.Nodes[0].Segments[0].Text != "/mc 106.53.117.73:25565" {
				t.Fatalf("node1 = %+v", rec.Nodes[0])
			}
			img := rec.Nodes[1].Segments[0]
			if img.Type != event.SegmentImage || img.Name != "299B86AD474E9ACB7B503B855710B831.png" ||
				img.Size != 28774 || !strings.Contains(img.URL, "fileid=img2&spec=0") ||
				string(img.Extra["width"]) != "600" || string(img.Extra["height"]) != "503" {
				t.Fatalf("node2 image = %+v", img)
			}
			nested := rec.Nodes[2]
			if nested.Kind != event.ForwardKindRecord || len(nested.Related) != 3 ||
				nested.Segments[0].Text != "[嵌套记录标题]" {
				t.Fatalf("nested record = %+v", nested)
			}
			// 嵌套记录第 2 条：内联 face + 视频/文件附件。
			second := nested.Related[1]
			if len(second.Segments) != 4 {
				t.Fatalf("nested second segments = %+v, want face+text+video+file", second.Segments)
			}
			if second.Segments[0].Type != event.SegmentFace || second.Segments[0].FaceID != "178" ||
				second.Segments[0].Text != "斜眼笑" ||
				second.Segments[1].Type != event.SegmentText || second.Segments[1].Text != "表情行" {
				t.Fatalf("nested face/text = %+v", second.Segments[:2])
			}
			video := second.Segments[2]
			if video.Type != event.SegmentVideo || video.Name != "clip.mp4" ||
				video.URL != "https://e/clip.mp4" || video.Size != int64(1.5*1024*1024) ||
				string(video.Extra["width"]) != "1280" || string(video.Extra["height"]) != "720" {
				t.Fatalf("nested video = %+v", video)
			}
			file := second.Segments[3]
			if file.Type != event.SegmentFile || file.Name != "game.zip" ||
				file.URL != "https://e/game.zip" || file.Size != 2*1024*1024 {
				t.Fatalf("nested file = %+v", file)
			}
			quote := nested.Related[2]
			if quote.Kind != event.ForwardKindQuote || len(quote.Related) != 1 ||
				quote.Related[0].Segments[0].Text != "[聊天记录]" ||
				quote.Related[0].Kind != event.ForwardKindQuote {
				t.Fatalf("nested quote = %+v", quote)
			}
			multi := rec.Nodes[3].Segments[0].Text
			if !strings.Contains(multi, "多行第一行") || !strings.Contains(multi, "多行第二行") {
				t.Fatalf("multi-line node = %q", multi)
			}
			if event.Content(ev) != "能看到这个聊天记录吗？" {
				t.Fatalf("content = %q", event.Content(ev))
			}
			if _, ok := ev.Refs[RefMsgElements]; !ok {
				t.Fatalf("raw msg_elements ref missing: %+v", ev.Refs)
			}
		})
	}
}

// TestQQForward103ParallelAndUnmarked882 覆盖 103 引用记录的 parallel_message
// 兜底与无 message_type 元素；普通文本不被误判为转发记录。
func TestQQForward103ParallelAndUnmarked882(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	baseData := func() map[string]any {
		return map[string]any{
			"id": "msg-quote", "content": "回复", "message_type": 103,
			"timestamp": "2026-12-31T00:00:00Z",
			"author":    map[string]any{"member_openid": "u1"},
			"message_scene": map[string]any{"source": "default", "ext": []string{
				"ref_msg_idx=REFIDX_fwdrec",
			}},
		}
	}

	t.Run("unmarked-element", func(t *testing.T) {
		data := baseData()
		data["msg_elements"] = []any{map[string]any{"content": fwdFlatRecord882}}
		ev := decodeQQForward882(t, a, "GROUP_MESSAGE_CREATE", data)
		rec := quotedForwardFromReply882(t, ev)
		if rec.Title != "月莫法师和蕾米莉亚的聊天记录" || len(rec.Nodes) != 4 {
			t.Fatalf("unmarked record = %+v", rec)
		}
	})

	t.Run("parallel-fallback", func(t *testing.T) {
		data := baseData()
		data["msg_elements"] = []any{map[string]any{"content": ""}}
		data["parallel_message"] = map[string]any{"msg_nodes": []any{
			map[string]any{"message_type": 102, "content": fwdFlatRecord882},
		}}
		ev := decodeQQForward882(t, a, "GROUP_MESSAGE_CREATE", data)
		rec := quotedForwardFromReply882(t, ev)
		if rec.Title != "月莫法师和蕾米莉亚的聊天记录" || len(rec.Nodes) != 4 {
			t.Fatalf("parallel record = %+v", rec)
		}
	})

	t.Run("unrelated-text-not-misclassified", func(t *testing.T) {
		data := baseData()
		data["msg_elements"] = []any{map[string]any{
			"content": "=== 消息 1 ===\n[消息内容] 普通文本\n[发送者] 某人",
		}}
		ev := decodeQQForward882(t, a, "GROUP_MESSAGE_CREATE", data)
		for _, seg := range ev.Segments {
			if seg.Type != event.SegmentReply {
				continue
			}
			if _, ok := seg.Extra[event.SegmentExtraQuotedForward]; ok {
				t.Fatalf("unrelated text misclassified as forward record: %+v", seg)
			}
		}
		if event.Content(ev) != "回复" {
			t.Fatalf("content = %q, want reply body", event.Content(ev))
		}
	})
}

// TestQQForwardCRLFDeepNestingAndQuoteInsideBlock882 覆盖 CRLF、同缩进块内引用
// 与深度嵌套上限（无 panic/栈溢出）。
func TestQQForwardCRLFDeepNestingAndQuoteInsideBlock882(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	t.Run("crlf", func(t *testing.T) {
		crlf := strings.ReplaceAll(fwdFlatRecord882, "\n", "\r\n")
		rec, ok := parseForwardRecord(crlf)
		if !ok || rec.Title != "月莫法师和蕾米莉亚的聊天记录" || len(rec.Nodes) != 4 {
			t.Fatalf("crlf record = %+v ok=%v", rec, ok)
		}
	})

	t.Run("quote-inside-block", func(t *testing.T) {
		content := `[记录标题]
=== 消息 1 ===
[消息内容] hello
[发送者] A

=== 消息 2 ===
[消息类型] 引用消息
[关联消息]
--- 第1条 ---
    [消息内容] 被引用内容
    [发送者] B

=== 消息 3 ===
[消息内容] world
[发送者] C
`
		ev := decodeQQForward882(t, a, "GROUP_MESSAGE_CREATE", map[string]any{
			"id": "msg-fwd-inside", "content": content, "message_type": 102,
			"group_openid": "g1", "timestamp": "2026-12-31T00:00:00Z",
			"author": map[string]any{"member_openid": "u1"},
		})
		rec := forwardRecordFromSegment882(t, ev.Segments[0])
		if len(rec.Nodes) != 3 || rec.Nodes[1].Kind != event.ForwardKindQuote ||
			len(rec.Nodes[1].Related) != 1 ||
			rec.Nodes[1].Related[0].Segments[0].Text != "被引用内容" ||
			rec.Nodes[2].Segments[0].Text != "world" {
			t.Fatalf("quote inside block record = %+v", rec)
		}
	})

	t.Run("deep-nesting-bounded", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("=== 消息 1 ===\n")
		for level := 0; level < 80; level++ {
			indent := strings.Repeat(" ", level*4)
			b.WriteString(indent + "[关联消息]\n")
			b.WriteString(indent + "--- 第1条 ---\n")
		}
		b.WriteString(strings.Repeat(" ", 80*4) + "[消息内容] deep\n")
		rec, ok := parseForwardRecord(b.String())
		if !ok {
			t.Fatal("deeply nested record should still parse a bounded prefix")
		}
		// 深度上限：根 node -> at most maxForwardRecordDepth 层 Related。
		depth, node := 0, rec.Nodes[0]
		for len(node.Related) > 0 {
			depth++
			node = node.Related[0]
			if depth > maxForwardRecordDepth+1 {
				t.Fatalf("nesting depth = %d, want <= %d", depth, maxForwardRecordDepth+1)
			}
		}
		if depth == 0 {
			t.Fatal("deep nesting parsed to no related nodes")
		}
	})
}
