package qq

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// #845：出站引用回复 message_reference 在群/单聊/频道/富媒体消息中透传，
// 空 ReplyToID 忽略、取首个有效段，流式消息拒绝引用段。
func TestQQReferenceReplyEncode845(t *testing.T) {
	now := time.Unix(1700000000, 0)
	var (
		mu       sync.Mutex
		messages []map[string]any
	)
	a := newQQStreamAdapter829(t, &now, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		switch {
		case strings.HasSuffix(r.URL.Path, "/files"):
			_, _ = w.Write([]byte(`{"file_info":"FI-845"}`))
		case strings.HasSuffix(r.URL.Path, "/messages"):
			var body map[string]any
			_ = jsonx.Unmarshal(raw, &body)
			mu.Lock()
			messages = append(messages, body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"id":"sent-845"}`))
		default:
			http.NotFound(w, r)
		}
	})
	a.putTicketForChat("r-group", "msg-g", "", "g1", false, groupC2CPassiveTTL)
	a.putTicketForChat("r-c2c", "msg-c", "", "u1", true, groupC2CPassiveTTL)
	a.putTicketForChat("r-chan", "", "evt-1", "c1", false, passiveTTL)
	reply := []event.Segment{
		{Type: event.SegmentReply, ReplyToID: "   "},
		{Type: event.SegmentReply, ReplyToID: "REFIDX_1"},
		{Type: event.SegmentText, Text: "hi"},
	}

	cases := []struct {
		name string
		eff  effect.Effect
	}{
		{
			name: "group-text",
			eff: effect.Effect{
				Action: effect.ActionSend, ReplyTo: "r-group",
				Chat:    event.Chat{ID: "g1", IsGroup: true},
				Message: effect.Message{Segments: reply},
			},
		},
		{
			name: "c2c-markdown",
			eff: effect.Effect{
				Action: effect.ActionSend, ReplyTo: "r-c2c",
				Chat:    event.Chat{ID: "u1", IsDM: true},
				Message: effect.Message{Markdown: "# hi", Segments: reply},
			},
		},
		{
			name: "channel-passive",
			eff: effect.Effect{
				Action: effect.ActionSend, ReplyTo: "r-chan",
				Chat:    event.Chat{ID: "c1", ParentID: "g1"},
				Message: effect.Message{Segments: reply},
			},
		},
		{
			name: "channel-image",
			eff: effect.Effect{
				Action: effect.ActionSend,
				Chat:   event.Chat{ID: "c1", ParentID: "g1"},
				Message: effect.Message{Segments: []event.Segment{
					{Type: event.SegmentReply, ReplyToID: "REFIDX_2"},
					{Type: event.SegmentImage, URL: "https://example.com/a.png"},
				}},
			},
		},
		{
			name: "channel-dm",
			eff: effect.Effect{
				Action: effect.ActionSend,
				Chat:   event.Chat{ID: "d1", ParentID: "g1", IsDM: true},
				Message: effect.Message{Segments: []event.Segment{
					{Type: event.SegmentReply, ReplyToID: "REFIDX_3"},
					{Type: event.SegmentText, Text: "dm"},
				}},
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cmd, err := a.Encode(c.eff)
			if err != nil {
				t.Fatalf("Encode: %v", err)
			}
			call := decodeQQCommand(t, cmd)
			ref, ok := call.Params["message_reference"].(map[string]any)
			if !ok {
				t.Fatalf("message_reference missing: %+v", call.Params)
			}
			want := "REFIDX_1"
			switch c.name {
			case "channel-image":
				want = "REFIDX_2"
			case "channel-dm":
				want = "REFIDX_3"
			}
			if ref["message_id"] != want {
				t.Fatalf("message_reference = %+v, want message_id=%s", ref, want)
			}
			if c.name == "channel-passive" && call.Params["event_id"] != "evt-1" {
				t.Fatalf("channel passive params = %+v", call.Params)
			}
		})
	}

	// 空 ReplyToID 不产生 message_reference。
	noRef := effect.Effect{
		Action: effect.ActionSend,
		Chat:   event.Chat{ID: "c1", ParentID: "g1"},
		Message: effect.Message{Segments: []event.Segment{
			{Type: event.SegmentReply, ReplyToID: ""},
			{Type: event.SegmentText, Text: "plain"},
		}},
	}
	cmd, err := a.Encode(noRef)
	if err != nil {
		t.Fatalf("Encode no ref: %v", err)
	}
	call := decodeQQCommand(t, cmd)
	if _, ok := call.Params["message_reference"]; ok {
		t.Fatalf("empty reply id should be ignored: %+v", call.Params)
	}

	// 富媒体：params 携带 message_reference，Send 时进入 msg_type=7 消息体。
	media := effect.Effect{
		Action: effect.ActionSend, ReplyTo: "r-group",
		Chat: event.Chat{ID: "g1", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{
			{Type: event.SegmentReply, ReplyToID: "REFIDX_MEDIA"},
			{Type: event.SegmentImage, URL: "https://example.com/a.png"},
		}},
	}
	mediaCmd, err := a.Encode(media)
	if err != nil {
		t.Fatalf("Encode media: %v", err)
	}
	if _, err := a.Send(context.Background(), mediaCmd); err != nil {
		t.Fatalf("Send media: %v", err)
	}
	mu.Lock()
	gotMessages := append([]map[string]any(nil), messages...)
	mu.Unlock()
	if len(gotMessages) != 1 {
		t.Fatalf("media messages = %d, want 1", len(gotMessages))
	}
	mediaRef, _ := gotMessages[0]["message_reference"].(map[string]any)
	if gotMessages[0]["msg_type"] != float64(7) || mediaRef["message_id"] != "REFIDX_MEDIA" {
		t.Fatalf("media body = %+v", gotMessages[0])
	}

	// 流式消息不支持引用段，编码阶段返回 typed ErrNotSupported。
	stream := qqStreamEffect829("stream-ref", 0, false, "# hi")
	stream.Message.Segments = []event.Segment{{Type: event.SegmentReply, ReplyToID: "REFIDX_S"}}
	if _, err := a.Encode(stream); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("stream with reply err = %v, want ErrNotSupported", err)
	}
}

// #845：入站 message_scene.ext 的 ref_msg_idx 生成 reply 段，且不污染正文/附件。
func TestQQReferenceReplyDecode845(t *testing.T) {
	now := time.Unix(1700000000, 0)
	a := newQQStreamAdapter829(t, &now, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	})
	payload := `{
		"id":"msg-cur",
		"author":{"user_openid":"u1","username":"alice"},
		"content":"",
		"message_type":103,
		"msg_elements":[
			{"msg_idx":"REF1","content":"quoted","attachments":[]},
			{"msg_idx":"CUR1","content":"current","attachments":[{"url":"https://e/cur.png","content_type":"image/png","filename":"cur.png"}]}
		],
		"message_scene":{"source":"default","ext":["ref_msg_idx=REF1","msg_idx=CUR1"]}
	}`
	ev, err := a.Decode(transport.Delivery{
		Receipt: "r-decode",
		Raw: transport.RawEvent{
			Payload: []byte(payload),
			Headers: map[string]string{"t": "C2C_MESSAGE_CREATE"},
		},
	})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if len(ev.Segments) == 0 || ev.Segments[0].Type != event.SegmentReply || ev.Segments[0].ReplyToID != "REF1" {
		t.Fatalf("first segment = %+v, want reply REF1", ev.Segments)
	}
	var text string
	var images int
	for _, seg := range ev.Segments {
		switch seg.Type {
		case event.SegmentText:
			text += seg.Text
		case event.SegmentImage:
			if seg.URL != "https://e/cur.png" {
				t.Fatalf("unexpected image %+v", seg)
			}
			images++
		}
	}
	if text != "current" || images != 1 {
		t.Fatalf("decoded text=%q images=%d segments=%+v", text, images, ev.Segments)
	}

	noRef, err := a.Decode(transport.Delivery{
		Receipt: "r-decode-plain",
		Raw: transport.RawEvent{
			Payload: []byte(`{"id":"m2","author":{"user_openid":"u1"},"content":"hi","message_scene":{"source":"default","ext":["msg_idx=CUR2"]}}`),
			Headers: map[string]string{"t": "C2C_MESSAGE_CREATE"},
		},
	})
	if err != nil {
		t.Fatalf("Decode plain: %v", err)
	}
	for _, seg := range noRef.Segments {
		if seg.Type == event.SegmentReply {
			t.Fatalf("unexpected reply segment: %+v", noRef.Segments)
		}
	}
}

func seedQQTypingC2C845(t *testing.T, a *Adapter) {
	t.Helper()
	ev, err := a.Decode(transport.Delivery{
		Receipt: "r-c2c-845",
		Raw: transport.RawEvent{
			Payload: []byte(`{"id":"msg-c2c-845","author":{"user_openid":"u1"},"content":"hi","timestamp":"2026-08-05T15:30:16+08:00"}`),
			Headers: map[string]string{"t": "C2C_MESSAGE_CREATE"},
		},
	})
	if err != nil {
		t.Fatalf("Decode C2C: %v", err)
	}
	if ev.Chat.ID != "u1" {
		t.Fatalf("chat id = %q, want u1", ev.Chat.ID)
	}
}

// #845：C2C SendTyping 使用最新有效被动 ticket、递增 msg_seq，并校验能力声明。
func TestQQTypingSend845(t *testing.T) {
	now := time.Unix(1700000000, 0)
	var (
		mu      sync.Mutex
		bodies  []map[string]any
		paths   []string
		msgReqs atomic.Int32
	)
	a := newQQStreamAdapter829(t, &now, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/users/u1/messages" {
			msgReqs.Add(1)
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = jsonx.Unmarshal(raw, &body)
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.Path)
		bodies = append(bodies, body)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"id":"typing-ok"}`))
	})
	if !a.Capabilities().Actions.Supports(transport.CapTyping) {
		t.Fatalf("CapTyping not declared: %+v", a.Capabilities().Actions)
	}
	if _, ok := any(a).(transport.TypingNotifier); !ok {
		t.Fatal("adapter does not implement transport.TypingNotifier")
	}
	seedQQTypingC2C845(t, a)

	for i := 0; i < 2; i++ {
		if err := a.SendTyping(context.Background(), "u1"); err != nil {
			t.Fatalf("SendTyping #%d: %v", i, err)
		}
	}
	mu.Lock()
	gotPaths := append([]string(nil), paths...)
	gotBodies := append([]map[string]any(nil), bodies...)
	mu.Unlock()
	if len(gotBodies) != 2 || gotPaths[0] != "POST /v2/users/u1/messages" {
		t.Fatalf("typing requests = %v bodies=%+v", gotPaths, gotBodies)
	}
	for i, body := range gotBodies {
		notify, _ := body["input_notify"].(map[string]any)
		if body["msg_type"] != float64(6) || body["msg_id"] != "msg-c2c-845" ||
			body["msg_seq"] != float64(i+1) || notify["input_type"] != float64(1) ||
			notify["input_second"] != float64(60) {
			t.Fatalf("typing body[%d] = %+v", i, body)
		}
	}

	// 无 ticket 的陌生会话返回 ErrReplyWindowExpired 且不发请求。
	if err := a.SendTyping(context.Background(), "u-unknown"); !errors.Is(err, effect.ErrReplyWindowExpired) {
		t.Fatalf("unknown chat err = %v, want ErrReplyWindowExpired", err)
	}
	// 空会话 ID 明确失败。
	if err := a.SendTyping(context.Background(), " "); err == nil {
		t.Fatal("empty chat id should fail")
	}
	// 群聊会话返回 typed ErrNotSupported 且不发请求。
	ev, err := a.Decode(transport.Delivery{
		Receipt: "r-group-845",
		Raw: transport.RawEvent{
			Payload: []byte(`{"id":"msg-g-845","group_openid":"g1","author":{"member_openid":"u2"},"content":"hi","timestamp":"2026-08-05T15:30:16+08:00"}`),
			Headers: map[string]string{"t": "GROUP_AT_MESSAGE_CREATE"},
		},
	})
	if err != nil || ev.Chat.ID != "g1" {
		t.Fatalf("Decode group = %+v %v", ev, err)
	}
	before := msgReqs.Load()
	if err := a.SendTyping(context.Background(), "g1"); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("group typing err = %v, want ErrNotSupported", err)
	}
	// 过期 C2C ticket 返回 ErrReplyWindowExpired 且不发新请求。
	now = now.Add(groupC2CPassiveTTL + time.Second)
	if err := a.SendTyping(context.Background(), "u1"); !errors.Is(err, effect.ErrReplyWindowExpired) {
		t.Fatalf("expired typing err = %v, want ErrReplyWindowExpired", err)
	}
	if msgReqs.Load() != before {
		t.Fatalf("rejected typing sent requests: %d -> %d", before, msgReqs.Load())
	}
}

// #845：并发 SendTyping 共享同一 ticket 时 msg_seq 唯一递增；ctx 取消及时返回。
func TestQQTypingConcurrentAndCancel845(t *testing.T) {
	now := time.Unix(1700000000, 0)
	var (
		mu   sync.Mutex
		seqs []uint64
	)
	a := newQQStreamAdapter829(t, &now, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = jsonx.Unmarshal(raw, &body)
		mu.Lock()
		seqs = append(seqs, uint64(body["msg_seq"].(float64)))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"id":"ok"}`))
	})
	seedQQTypingC2C845(t, a)

	const workers = 8
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errCh <- a.SendTyping(context.Background(), "u1")
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("concurrent SendTyping: %v", err)
		}
	}
	seen := make(map[uint64]bool, workers)
	mu.Lock()
	for _, seq := range seqs {
		if seq == 0 || seen[seq] {
			t.Fatalf("duplicate/invalid msg_seq: %v", seqs)
		}
		seen[seq] = true
	}
	mu.Unlock()
	if len(seen) != workers {
		t.Fatalf("unique seqs = %d, want %d (%v)", len(seen), workers, seqs)
	}

	// context 取消后返回 context.Canceled 且不发送成功请求。
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := a.SendTyping(ctx, "u1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled SendTyping err = %v, want context.Canceled", err)
	}
}
