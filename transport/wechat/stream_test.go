package wechat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func wechatStreamEffect(replyTo string, chat event.Chat, seq int, final bool, text string) effect.Effect {
	return effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: replyTo,
		Chat:    chat,
		Message: effect.Message{
			Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
			Stream:   &effect.StreamSpec{ID: "answer", Seq: seq, Final: final},
		},
	}
}

// TestWechatStreamCapability 对应 #184：只有长连接声明流式能力；webhook 只能
// 走 Final-only 降级。
func TestWechatStreamCapability(t *testing.T) {
	if !newWSAdapter(t).Capabilities().Stream {
		t.Fatal("ws mode must advertise Stream")
	}
	_, aesKey := testCrypt(t)
	if newAdapter(t, aesKey).Capabilities().Stream {
		t.Fatal("webhook mode must not advertise Stream")
	}
}

// TestEncodeStreamFrames 锁定企业微信流式 wire：msgtype=stream、id 复用、
// content 是全量快照、Final 映射 finish=true。
func TestEncodeStreamFrames(t *testing.T) {
	a := newWSAdapter(t)
	a.putWSTicket("r", "req-1")
	chat := event.Chat{ID: "g1", IsGroup: true}

	first, err := a.Encode(wechatStreamEffect("r", chat, 0, false, "Hel"))
	if err != nil {
		t.Fatalf("Encode first: %v", err)
	}
	if first.Headers["reply_req_id"] != "req-1" || first.Headers[headerStreamID] == "" {
		t.Fatalf("headers = %+v", first.Headers)
	}
	firstBody := decodeStreamBody(t, first.Payload)
	if firstBody.MsgType != "stream" || firstBody.Stream.Finish || firstBody.Stream.Content != "Hel" {
		t.Fatalf("first body = %+v", firstBody)
	}

	second, err := a.Encode(wechatStreamEffect("r", chat, 1, true, "Hello"))
	if err != nil {
		t.Fatalf("Encode second: %v", err)
	}
	secondBody := decodeStreamBody(t, second.Payload)
	if secondBody.Stream.ID != firstBody.Stream.ID {
		t.Fatalf("stream id changed: %q != %q", secondBody.Stream.ID, firstBody.Stream.ID)
	}
	if !secondBody.Stream.Finish || secondBody.Stream.Content != "Hello" {
		t.Fatalf("second body = %+v", secondBody)
	}

	other, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: "r",
		Chat:    chat,
		Message: effect.Message{
			Segments: []event.Segment{{Type: event.SegmentText, Text: "x"}},
			Stream:   &effect.StreamSpec{ID: "other", Seq: 0},
		},
	})
	if err != nil {
		t.Fatalf("Encode other: %v", err)
	}
	if decodeStreamBody(t, other.Payload).Stream.ID == firstBody.Stream.ID {
		t.Fatal("different logical streams must use different platform stream ids")
	}

	if _, err := a.Encode(wechatStreamEffect("r", chat, 0, false, "")); err == nil {
		t.Fatal("empty stream content should be rejected")
	}
	noTicket := wechatStreamEffect("missing", chat, 0, false, "x")
	if _, err := a.Encode(noTicket); err != effect.ErrReplyWindowExpired {
		t.Fatalf("missing ticket err = %v", err)
	}
}

type streamTestBody struct {
	MsgType string `json:"msgtype"`
	Stream  struct {
		ID      string `json:"id"`
		Finish  bool   `json:"finish"`
		Content string `json:"content"`
	} `json:"stream"`
}

func decodeStreamBody(t *testing.T, payload []byte) streamTestBody {
	t.Helper()
	var body streamTestBody
	if err := jsonx.Unmarshal(payload, &body); err != nil {
		t.Fatalf("decode stream body: %v", err)
	}
	return body
}

// TestWebhookStreamFinalOnly 对应 #184：webhook 模式丢弃非 Final 分片，Final
// 作为普通 markdown 消息发送完整快照。
func TestWebhookStreamFinalOnly(t *testing.T) {
	_, aesKey := testCrypt(t)
	a := newAdapter(t, aesKey)
	a.putTicket("r", "http://example.invalid/hook")
	chat := event.Chat{ID: "g1", IsGroup: true}

	nonFinal, err := a.Encode(wechatStreamEffect("r", chat, 0, false, "Hel"))
	if err != nil {
		t.Fatalf("Encode non-final: %v", err)
	}
	if nonFinal.Headers[headerStreamDrop] != "1" {
		t.Fatalf("non-final headers = %+v", nonFinal.Headers)
	}
	if _, err := a.Send(context.Background(), nonFinal); err != nil {
		t.Fatalf("Send non-final: %v", err)
	}

	final, err := a.Encode(wechatStreamEffect("r", chat, 1, true, "Hello"))
	if err != nil {
		t.Fatalf("Encode final: %v", err)
	}
	if final.Headers[headerStreamID] != "" {
		t.Fatalf("final fallback must not be a stream frame: %+v", final.Headers)
	}
	var body struct {
		MsgType  string `json:"msgtype"`
		Markdown struct {
			Content string `json:"content"`
		} `json:"markdown"`
	}
	if err := jsonx.Unmarshal(final.Payload, &body); err != nil {
		t.Fatalf("decode final: %v", err)
	}
	if body.MsgType != "markdown" || body.Markdown.Content != "Hello" {
		t.Fatalf("final body = %+v", body)
	}
}

// streamCapture 记录长连接下发的流式帧。
type streamCapture struct {
	mu     sync.Mutex
	frames []streamTestBody
}

func (c *streamCapture) add(body streamTestBody) {
	c.mu.Lock()
	c.frames = append(c.frames, body)
	c.mu.Unlock()
}

func (c *streamCapture) snapshot() []streamTestBody {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]streamTestBody(nil), c.frames...)
}

// newStreamAdapter 启动一个只处理订阅与流式回执的测试长连接。
func newStreamAdapter(t *testing.T) (*Adapter, *streamCapture) {
	t.Helper()
	capture := &streamCapture{}
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		write := func(frame Frame) {
			data, _ := jsonx.Marshal(frame)
			_ = conn.WriteMessage(websocket.TextMessage, data)
		}
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var frame Frame
			if err := jsonx.Unmarshal(data, &frame); err != nil {
				continue
			}
			switch frame.Cmd {
			case cmdSubscribe:
				write(Frame{Headers: FrameHeaders{ReqID: frame.Headers.ReqID}})
			case cmdRespondMsg:
				var body streamTestBody
				_ = jsonx.Unmarshal(frame.Body, &body)
				capture.add(body)
				write(Frame{Headers: FrameHeaders{ReqID: frame.Headers.ReqID}})
			}
		}
	}))
	t.Cleanup(srv.Close)

	a, err := New(Config{
		Account:  identity.AccountRef{Tenant: "t", Platform: "wechat", Account: "1"},
		BotID:    "bot",
		Mode:     ModeWS,
		Secret:   "secret",
		Endpoint: "ws" + strings.TrimPrefix(srv.URL, "http"),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	a.putWSTicket("r", "req-1")
	return a, capture
}

func sendStreamChunk(t *testing.T, a *Adapter, seq int, final bool, text string) {
	t.Helper()
	cmd, err := a.Encode(wechatStreamEffect("r", event.Chat{ID: "g1", IsGroup: true}, seq, final, text))
	if err != nil {
		t.Fatalf("Encode(%d): %v", seq, err)
	}
	if _, err := a.Send(context.Background(), cmd); err != nil {
		t.Fatalf("Send(%d): %v", seq, err)
	}
}

// TestWechatStreamOutOfOrderAndDedup 对应 #184：乱序分片按 seq 补齐后发送，
// 重复 seq 被忽略，Final 只结束一次。
func TestWechatStreamOutOfOrderAndDedup(t *testing.T) {
	a, capture := newStreamAdapter(t)
	sendStreamChunk(t, a, 0, false, "A")
	sendStreamChunk(t, a, 2, false, "ABC") // 缺口 1，先缓存
	sendStreamChunk(t, a, 0, false, "A")   // 重复，忽略
	sendStreamChunk(t, a, 1, false, "AB")  // 补齐，0/1/2 连续发出
	sendStreamChunk(t, a, 3, true, "ABCD") // Final
	sendStreamChunk(t, a, 3, true, "ABCD") // Final 后重复，忽略

	frames := capture.snapshot()
	want := []string{"A", "AB", "ABC", "ABCD"}
	if len(frames) != len(want) {
		t.Fatalf("frames = %+v, want %v", frames, want)
	}
	streamID := frames[0].Stream.ID
	for i, body := range frames {
		if body.MsgType != "stream" || body.Stream.ID != streamID {
			t.Fatalf("frame %d = %+v", i, body)
		}
		if body.Stream.Content != want[i] {
			t.Fatalf("frame %d content = %q, want %q", i, body.Stream.Content, want[i])
		}
		wantFinal := i == len(want)-1
		if body.Stream.Finish != wantFinal {
			t.Fatalf("frame %d finish = %v, want %v", i, body.Stream.Finish, wantFinal)
		}
	}
}

// TestWechatStreamFinalFlushesGap 对应 #184：Final 不会无限等待缺失的中间分片。
func TestWechatStreamFinalFlushesGap(t *testing.T) {
	a, capture := newStreamAdapter(t)
	sendStreamChunk(t, a, 0, false, "A")
	sendStreamChunk(t, a, 2, true, "ABC") // 缺口 1 永远不到

	frames := capture.snapshot()
	if len(frames) != 2 || frames[0].Stream.Content != "A" || frames[1].Stream.Content != "ABC" {
		t.Fatalf("frames = %+v", frames)
	}
	if frames[0].Stream.Finish || !frames[1].Stream.Finish {
		t.Fatalf("finish flags = %v/%v", frames[0].Stream.Finish, frames[1].Stream.Finish)
	}
	// 流已结束：迟到的缺口分片不能再创建气泡。
	sendStreamChunk(t, a, 1, false, "AB")
	if got := len(capture.snapshot()); got != 2 {
		t.Fatalf("frames after late chunk = %d, want 2", got)
	}
}

func TestClampStreamContent(t *testing.T) {
	long := strings.Repeat("a", maxStreamBytes+100) + "尾部"
	got := clampStreamContent(long, maxStreamBytes)
	if len(got) > maxStreamBytes {
		t.Fatalf("len = %d, want <= %d", len(got), maxStreamBytes)
	}
	if !strings.HasSuffix(got, "尾部") || !utf8.ValidString(got) {
		t.Fatalf("tail was not preserved as valid UTF-8: %q", got)
	}
	if short := clampStreamContent("hi", maxStreamBytes); short != "hi" {
		t.Fatalf("short content changed: %q", short)
	}
}
