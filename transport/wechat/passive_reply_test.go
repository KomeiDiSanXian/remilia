package wechat

// passive_reply_test.go 锁定 #542：一个被动回复 ticket 的一次发送最多产生一帧
// aibot_respond_msg；媒体与文本/按钮无法合入单条消息时必须发送前返回 typed
// ErrNotSupported，重试/outbox 重投不得重复部分已接受的回复帧。

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const passiveReplyTestReqID = "passive-req-1"

// passiveReplyWS 模拟企业微信长连接：订阅后推送一条文本回调以获得真实 ticket，
// 并记录每个 ticket 收到的 aibot_respond_msg 帧与素材上传次数。
type passiveReplyWS struct {
	srv *httptest.Server

	mu          sync.Mutex
	replies     map[string][]map[string]any
	uploadInits int
}

func newPassiveReplyWS(t *testing.T) *passiveReplyWS {
	t.Helper()
	f := &passiveReplyWS{replies: make(map[string][]map[string]any)}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		write := func(frame Frame) bool {
			data, err := jsonx.Marshal(frame)
			if err != nil {
				return false
			}
			return conn.WriteMessage(websocket.TextMessage, data) == nil
		}
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var frame Frame
			if jsonx.Unmarshal(data, &frame) != nil {
				continue
			}
			switch frame.Cmd {
			case cmdSubscribe:
				if !write(Frame{Headers: FrameHeaders{ReqID: frame.Headers.ReqID}}) {
					return
				}
				callback, err := jsonx.Marshal(Frame{
					Cmd:     cmdCallback,
					Headers: FrameHeaders{ReqID: passiveReplyTestReqID},
					Body: jsonx.RawMessage(`{"msgid":"m1","create_time":1700000000,"chatid":"g1",` +
						`"chattype":"group","from":{"userid":"u1"},"msgtype":"text","text":{"content":"hi"}}`),
				})
				if err != nil || conn.WriteMessage(websocket.TextMessage, callback) != nil {
					return
				}
			case cmdUploadInit:
				f.mu.Lock()
				f.uploadInits++
				f.mu.Unlock()
				if !write(Frame{Headers: FrameHeaders{ReqID: frame.Headers.ReqID}, Body: jsonx.RawMessage(`{"upload_id":"up-1"}`)}) {
					return
				}
			case cmdUploadChunk:
				if !write(Frame{Headers: FrameHeaders{ReqID: frame.Headers.ReqID}}) {
					return
				}
			case cmdUploadFinish:
				if !write(Frame{Headers: FrameHeaders{ReqID: frame.Headers.ReqID}, Body: jsonx.RawMessage(`{"media_id":"med-1"}`)}) {
					return
				}
			case cmdRespondMsg:
				var body map[string]any
				_ = jsonx.Unmarshal(frame.Body, &body)
				f.mu.Lock()
				f.replies[frame.Headers.ReqID] = append(f.replies[frame.Headers.ReqID], body)
				f.mu.Unlock()
				if !write(Frame{Headers: FrameHeaders{ReqID: frame.Headers.ReqID}}) {
					return
				}
			}
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *passiveReplyWS) replyBodies(reqID string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.replies[reqID]...)
}

func (f *passiveReplyWS) uploadCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.uploadInits
}

func newPassiveReplyAdapter(t *testing.T) (*Adapter, *passiveReplyWS, string) {
	t.Helper()
	fake := newPassiveReplyWS(t)
	a, err := New(Config{
		Account:        identity.AccountRef{Tenant: "t", Platform: "wechat", Account: "1"},
		BotID:          "bot",
		Mode:           ModeWS,
		Secret:         "secret",
		Endpoint:       "ws" + strings.TrimPrefix(fake.srv.URL, "http") + "/ws",
		ReconnectDelay: time.Hour,
		DialTimeout:    2 * time.Second,
		RequestTimeout: 2 * time.Second,
		PingInterval:   time.Hour,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	items, err := a.Recv(ctx)
	if err != nil || len(items) != 1 {
		t.Fatalf("Recv = %d, err = %v", len(items), err)
	}
	return a, fake, string(items[0].Receipt)
}

func writePassiveMediaFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "image.png")
	if err := os.WriteFile(path, []byte("\x89PNG\r\n\x1a\npassive-media"), 0o600); err != nil {
		t.Fatalf("write media: %v", err)
	}
	return path
}

func localImageSegment(path string) event.Segment {
	return event.Segment{
		Type:  event.SegmentImage,
		Name:  "image.png",
		Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(strconv.Quote(path))},
	}
}

func sendEffectCommand(t *testing.T, a *Adapter, e effect.Effect) transport.RawCommand {
	t.Helper()
	cmd, err := a.Encode(e)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	return cmd
}

// TestWeChatPassiveReplyCombinedMediaRejectedBeforeSending 回归 #542：媒体与
// 文本/按钮组合不能在单条企业微信消息中表达，Encode 必须返回 typed
// ErrNotSupported；旧实现会编码并 Send 两帧同一 reply_req_id 的消息。
func TestWeChatPassiveReplyCombinedMediaRejectedBeforeSending(t *testing.T) {
	cases := []struct {
		name    string
		text    string
		buttons []effect.Button
	}{
		{"media-text", "caption", nil},
		{"media-buttons", "", []effect.Button{{ID: "b1", Label: "按钮"}}},
		{"media-text-buttons", "标题\n正文", []effect.Button{{ID: "b1", Label: "按钮"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, fake, ticket := newPassiveReplyAdapter(t)
			path := writePassiveMediaFile(t)
			segments := []event.Segment{localImageSegment(path)}
			if tc.text != "" {
				segments = append(segments, event.Segment{Type: event.SegmentText, Text: tc.text})
			}
			e := effect.Effect{
				Action:  effect.ActionSend,
				ReplyTo: ticket,
				Chat:    event.Chat{ID: "g1", IsGroup: true},
				Message: effect.Message{Segments: segments, Buttons: tc.buttons},
			}
			cmd, encErr := a.Encode(e)
			if encErr == nil {
				// 旧实现会进入 Send 并发出两帧；显式驱动一次以让 regression
				// 断言直接抓到“同一 ticket 两帧”的原始故障。
				_, _ = a.Send(t.Context(), cmd)
			}
			frames := fake.replyBodies(passiveReplyTestReqID)
			if len(frames) > 1 {
				t.Fatalf("被动 ticket %q 收到 %d 帧 aibot_respond_msg，want <= 1: %+v",
					passiveReplyTestReqID, len(frames), frames)
			}
			if encErr == nil {
				t.Fatalf("组合媒体+文本/按钮编码 err = nil，want 发送前返回 typed ErrNotSupported")
			}
			if !errors.Is(encErr, transport.ErrNotSupported) {
				t.Fatalf("组合编码 err = %v，want errors.Is(err, transport.ErrNotSupported)", encErr)
			}
			if len(frames) != 0 {
				t.Fatalf("被拒绝的组合效果发送了 %d 帧，want 0: %+v", len(frames), frames)
			}
			if got := fake.uploadCount(); got != 0 {
				t.Fatalf("被拒绝的组合效果执行了 %d 次素材上传，want 0", got)
			}
		})
	}
}

// TestWeChatPassiveReplyForgedCombinedCommandRejectedAndRetrySafe 验证绕过
// Encode 直接送入 Send 的媒体+载荷 RawCommand 也在上传/发帧前被拒绝，重复
// 重投（模拟 outbox redelivery）不会产生任何部分已接受帧。
func TestWeChatPassiveReplyForgedCombinedCommandRejectedAndRetrySafe(t *testing.T) {
	a, fake, _ := newPassiveReplyAdapter(t)
	path := writePassiveMediaFile(t)
	raw := transport.RawCommand{
		Account: a.Identity(),
		ChatID:  "g1",
		Payload: []byte(`{"msgtype":"markdown","markdown":{"content":"caption"}}`),
		Headers: map[string]string{
			"reply_req_id": passiveReplyTestReqID,
			"media_type":   "image",
			"media_name":   "image.png",
			"media_path":   path,
		},
	}
	var sendErrs []error
	for range 2 {
		_, err := a.Send(t.Context(), raw)
		sendErrs = append(sendErrs, err)
	}
	frames := fake.replyBodies(passiveReplyTestReqID)
	if len(frames) > 1 {
		t.Fatalf("重投后 ticket %q 收到 %d 帧 aibot_respond_msg，want <= 1: %+v",
			passiveReplyTestReqID, len(frames), frames)
	}
	for i, err := range sendErrs {
		if !errors.Is(err, transport.ErrNotSupported) {
			t.Fatalf("第 %d 次 Send err = %v，want errors.Is(err, transport.ErrNotSupported)", i+1, err)
		}
	}
	if len(frames) != 0 {
		t.Fatalf("重投的伪造组合命令发送了 %d 帧，want 0: %+v", len(frames), frames)
	}
	if got := fake.uploadCount(); got != 0 {
		t.Fatalf("重投的伪造组合命令执行了 %d 次素材上传，want 0", got)
	}
}

// TestWeChatPassiveReplyOutboxRetryDoesNotDuplicatePartialFrame 通过真实
// MemoryOutbox 重试链路验证：组合效果每次都在 Encode 前于发送前失败，重试
// 与死信路径均不会向 fake WS 发出任何部分回复帧。
func TestWeChatPassiveReplyOutboxRetryDoesNotDuplicatePartialFrame(t *testing.T) {
	a, fake, ticket := newPassiveReplyAdapter(t)
	path := writePassiveMediaFile(t)
	e := effect.Effect{
		ID:       "effect-542",
		DedupKey: "dedup-542",
		ShardKey: "chat-g1",
		Action:   effect.ActionSend,
		ReplyTo:  ticket,
		Chat:     event.Chat{ID: "g1", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{
			localImageSegment(path),
			{Type: event.SegmentText, Text: "caption"},
		}},
	}
	var (
		errMu    sync.Mutex
		attempts []error
	)
	ctx := t.Context()
	outbox, err := effect.NewMemoryOutbox(ctx, effect.OutboxConfig{
		Workers:     1,
		QueueSize:   4,
		MaxAttempts: 3,
		RetryDelay:  0,
		ReplyPolicy: effect.ReplyPolicyFail,
		Send: func(sendCtx context.Context, eff effect.Effect) error {
			cmd, err := a.Encode(eff)
			if err != nil {
				return err
			}
			_, err = a.Send(sendCtx, cmd)
			return err
		},
		OnError: func(_ effect.Effect, err error) {
			errMu.Lock()
			attempts = append(attempts, err)
			errMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewMemoryOutbox: %v", err)
	}
	t.Cleanup(func() { _ = outbox.Close(context.Background()) })
	if err := outbox.Enqueue(ctx, e); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := outbox.WaitIdle(waitCtx); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}
	errMu.Lock()
	gotAttempts := append([]error(nil), attempts...)
	errMu.Unlock()
	if len(gotAttempts) != 3 {
		t.Fatalf("outbox 重试错误次数 = %d，want 3（MaxAttempts）", len(gotAttempts))
	}
	for i, err := range gotAttempts {
		if !errors.Is(err, transport.ErrNotSupported) {
			t.Fatalf("outbox 第 %d 次失败 err = %v，want ErrNotSupported", i+1, err)
		}
	}
	frames := fake.replyBodies(passiveReplyTestReqID)
	if len(frames) != 0 {
		t.Fatalf("outbox 重试后 ticket %q 收到 %d 帧，want 0: %+v", passiveReplyTestReqID, len(frames), frames)
	}
	if got := fake.uploadCount(); got != 0 {
		t.Fatalf("outbox 重试执行了 %d 次素材上传，want 0", got)
	}
}

// TestWeChatPassiveReplySupportedMessagesStaySingleFrame 验证修复保留既有
// 文本、模板卡片按钮、纯媒体与多媒体的单帧行为（正常路径每个 Send 恰好一帧）。
func TestWeChatPassiveReplySupportedMessagesStaySingleFrame(t *testing.T) {
	cases := []struct {
		name      string
		build     func(t *testing.T) effect.Message
		wantType  string
		wantMedia bool
	}{
		{
			name: "text-only",
			build: func(*testing.T) effect.Message {
				return effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "hello"}}}
			},
			wantType: "markdown",
		},
		{
			name: "text-buttons",
			build: func(*testing.T) effect.Message {
				return effect.Message{
					Segments: []event.Segment{{Type: event.SegmentText, Text: "标题\n正文"}},
					Buttons:  []effect.Button{{ID: "b1", Label: "按钮"}},
				}
			},
			wantType: "template_card",
		},
		{
			name: "buttons-only",
			build: func(*testing.T) effect.Message {
				return effect.Message{Buttons: []effect.Button{{ID: "b1", Label: "按钮"}}}
			},
			wantType: "template_card",
		},
		{
			name: "media-only",
			build: func(t *testing.T) effect.Message {
				return effect.Message{Segments: []event.Segment{localImageSegment(writePassiveMediaFile(t))}}
			},
			wantType:  "image",
			wantMedia: true,
		},
		{
			name: "multi-media-single-frame",
			build: func(t *testing.T) effect.Message {
				return effect.Message{Segments: []event.Segment{
					localImageSegment(writePassiveMediaFile(t)),
					{Type: event.SegmentImage, URL: "https://example.invalid/second.png"},
				}}
			},
			wantType:  "image",
			wantMedia: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, fake, ticket := newPassiveReplyAdapter(t)
			cmd := sendEffectCommand(t, a, effect.Effect{
				Action:  effect.ActionSend,
				ReplyTo: ticket,
				Chat:    event.Chat{ID: "g1", IsGroup: true},
				Message: tc.build(t),
			})
			if tc.wantMedia {
				if cmd.Headers["media_type"] != "image" || len(cmd.Payload) != 0 {
					t.Fatalf("媒体命令 headers=%v payload=%s，want 仅媒体帧", cmd.Headers, cmd.Payload)
				}
			} else if cmd.Headers["media_type"] != "" || len(cmd.Payload) == 0 {
				t.Fatalf("非媒体命令 headers=%v payload=%s，want 仅载荷帧", cmd.Headers, cmd.Payload)
			}
			if _, err := a.Send(t.Context(), cmd); err != nil {
				t.Fatalf("Send: %v", err)
			}
			frames := fake.replyBodies(passiveReplyTestReqID)
			if len(frames) != 1 {
				t.Fatalf("ticket 收到 %d 帧，want 1: %+v", len(frames), frames)
			}
			if frames[0]["msgtype"] != tc.wantType {
				t.Fatalf("帧 msgtype = %v，want %q: %+v", frames[0]["msgtype"], tc.wantType, frames[0])
			}
			wantUploads := 0
			if tc.wantMedia {
				wantUploads = 1
			}
			if got := fake.uploadCount(); got != wantUploads {
				t.Fatalf("素材上传次数 = %d，want %d", got, wantUploads)
			}
		})
	}
}

// TestWeChatActivePushMediaRemainsUnsupported 验证主动推送仍不支持媒体，且
// 组合媒体效果在发送前返回 typed ErrNotSupported。
func TestWeChatActivePushMediaRemainsUnsupported(t *testing.T) {
	a := newWSAdapter(t)
	for _, tc := range []struct {
		name     string
		segments []event.Segment
	}{
		{"media-only", []event.Segment{{Type: event.SegmentImage, URL: "https://example.invalid/a.png"}}},
		{"media-text", []event.Segment{
			{Type: event.SegmentImage, URL: "https://example.invalid/a.png"},
			{Type: event.SegmentText, Text: "caption"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := a.Encode(effect.Effect{
				Action:  effect.ActionSend,
				Chat:    event.Chat{ID: "g1", IsGroup: true},
				Message: effect.Message{Segments: tc.segments},
			})
			if !errors.Is(err, transport.ErrNotSupported) {
				t.Fatalf("主动推送媒体 err = %v，want ErrNotSupported", err)
			}
		})
	}
}
