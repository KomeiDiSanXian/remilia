package milky

// #908 回归：Milky 未支持的消息段必须返回 typed transport.ErrNotSupported，
// 不能静默丢弃已编码文本/文件；会话路由学习缓存必须有界且安全回落。

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func TestMilkyEncodeUnsupportedSegmentReturnsErrNotSupported908(t *testing.T) {
	a := newLocalMediaAdapter(t, "http://127.0.0.1:1")
	filePath := writeMediaFile(t, "a.txt", []byte("hello"))
	fileSeg := segmentWithPath(event.SegmentFile, filePath)
	textSeg := event.Segment{Type: event.SegmentText, Text: "hi"}
	forwardSeg := event.Segment{Type: event.SegmentForward}
	unknownSeg := event.Segment{Type: event.SegmentType("custom908")}

	cases := []struct {
		name     string
		segments []event.Segment
		wantType string
	}{
		{"unsupported-only", []event.Segment{forwardSeg}, "forward"},
		{"text-then-unsupported", []event.Segment{textSeg, forwardSeg}, "forward"},
		{"unsupported-then-text", []event.Segment{forwardSeg, textSeg}, "forward"},
		{"text-unsupported-file", []event.Segment{textSeg, forwardSeg, fileSeg}, "forward"},
		{"file-then-unknown", []event.Segment{fileSeg, unknownSeg}, "custom908"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, err := a.Encode(effect.Effect{
				Action:  effect.ActionSend,
				Chat:    event.Chat{ID: "20002", IsGroup: true},
				Message: effect.Message{Segments: tc.segments},
			})
			if !errors.Is(err, transport.ErrNotSupported) {
				t.Fatalf("Encode err = %v, want errors.Is(ErrNotSupported)", err)
			}
			if !strings.Contains(err.Error(), "unsupported segment") || !strings.Contains(err.Error(), tc.wantType) {
				t.Fatalf("Encode err = %q, want unsupported segment type %q", err, tc.wantType)
			}
			if strings.Contains(err.Error(), "empty message") {
				t.Fatalf("Encode err = %q, must not degrade to opaque empty message", err)
			}
			if len(cmd.Payload) != 0 || cmd.ChatID != "" || len(cmd.Headers) != 0 {
				t.Fatalf("failed Encode returned partial command: %+v", cmd)
			}
		})
	}

	// 合并转发节点中的未支持段同样必须在发出前显式失败。
	if _, err := a.Encode(effect.Effect{
		Action: effect.ActionSend,
		Chat:   event.Chat{ID: "20002", IsGroup: true},
		Message: effect.Message{Forward: []effect.ForwardNode{{
			Name:     "node",
			Segments: []event.Segment{textSeg, forwardSeg},
		}}},
	}); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("forward node unsupported segment err = %v, want ErrNotSupported", err)
	}
}

func TestMilkyEncodeSupportedSegmentsUnchanged908(t *testing.T) {
	a := newLocalMediaAdapter(t, "http://127.0.0.1:1")
	filePath := writeMediaFile(t, "b.txt", []byte("file-bytes"))
	fileSeg := segmentWithPath(event.SegmentFile, filePath)
	segments := []event.Segment{
		{Type: event.SegmentText, Text: "hello"},
		{Type: event.SegmentMention, UserID: "10001"},
		{Type: event.SegmentFace, FaceID: "178"},
		{Type: event.SegmentReply, ReplyToID: "42"},
		{Type: event.SegmentImage, URL: "https://example.com/a.png"},
		fileSeg,
	}

	cmd, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		Chat:    event.Chat{ID: "20002", IsGroup: true},
		Message: effect.Message{Segments: segments},
	})
	if err != nil {
		t.Fatalf("Encode supported segments: %v", err)
	}
	var call struct {
		Method string `json:"method"`
		Params struct {
			Message []map[string]any `json:"message"`
			Files   []map[string]any `json:"files"`
		} `json:"params"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
		t.Fatalf("decode command: %v", err)
	}
	if call.Method != "send_group_message" || len(call.Params.Message) != 5 || len(call.Params.Files) != 1 {
		t.Fatalf("command = %+v (method=%s), want send_group_message with 5 segments + 1 file", call, call.Method)
	}
	if call.Params.Message[0]["type"] != "text" || call.Params.Message[4]["type"] != "image" {
		t.Fatalf("segments = %+v", call.Params.Message)
	}

	// 仅文件仍走 send_files；空消息仍保持原来的明确错误。
	fileOnly, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		Chat:    event.Chat{ID: "20002", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{fileSeg}},
	})
	if err != nil {
		t.Fatalf("Encode file-only: %v", err)
	}
	var fileCall struct {
		Method string `json:"method"`
	}
	if err := jsonx.Unmarshal(fileOnly.Payload, &fileCall); err != nil || fileCall.Method != "send_files" {
		t.Fatalf("file-only method = %q err=%v, want send_files", fileCall.Method, err)
	}
	if _, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		Chat:    event.Chat{ID: "20002", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{}},
	}); err == nil || !strings.Contains(err.Error(), "empty message") {
		t.Fatalf("empty message err = %v, want empty message", err)
	}
}

func TestMilkyEncodeUnsupportedSegmentConcurrent908(t *testing.T) {
	a := newLocalMediaAdapter(t, "http://127.0.0.1:1")
	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers*2)
	for i := range workers {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, err := a.Encode(effect.Effect{
				Action: effect.ActionSend,
				Chat:   event.Chat{ID: "20002", IsGroup: true},
				Message: effect.Message{Segments: []event.Segment{
					{Type: event.SegmentText, Text: "hi"},
					{Type: event.SegmentForward},
				}},
			})
			if !errors.Is(err, transport.ErrNotSupported) {
				errs <- fmt.Errorf("worker %d unsupported err = %v, want ErrNotSupported", i, err)
			}
		}()
		go func() {
			defer wg.Done()
			cmd, err := a.Encode(effect.Effect{
				Action:  effect.ActionSend,
				Chat:    event.Chat{ID: "20002", IsGroup: true},
				Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "ok"}}},
			})
			if err != nil || len(cmd.Payload) == 0 {
				errs <- fmt.Errorf("worker %d supported Encode = %+v err=%v", i, cmd, err)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestMilkyChatSceneCacheBoundedAndEvictsSafely908(t *testing.T) {
	a, calls := newMilkyFixture(t, map[string]string{
		"get_history_messages": okData(`{"messages":[]}`),
	})
	now := time.Unix(1700000000, 0)
	a.now = func() time.Time { return now }

	// 通过 Decode 学习私聊会话，GetHistory 必须继续按 friend 路由。
	payload := `{"event_type":"message_receive","time":1700000000,"data":{"message_scene":"friend","peer_id":30003,"message_seq":9,"sender_id":30003,"segments":[{"type":"text","data":{"text":"dm"}}]}}`
	if _, err := a.Decode(transport.Delivery{Receipt: "r", Raw: transport.RawEvent{Payload: []byte(payload)}}); err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if _, err := a.GetHistory(context.Background(), "30003", "", 10); err != nil {
		t.Fatalf("GetHistory known private: %v", err)
	}
	scene, peerID := decodeHistoryParams(t, calls.last(t, "get_history_messages"))
	if scene != "friend" || peerID != 30003 {
		t.Fatalf("known private params = %s/%d, want friend/30003", scene, peerID)
	}

	// 写入超过容量的大量不同 chat ID，缓存条目数必须保持在 cap 内并淘汰最旧项。
	for i := range maxChatScenes + 64 {
		now = now.Add(time.Second)
		a.rememberChatScene(strconv.Itoa(500000+i), false, "friend")
	}
	if got := a.chatScenes.Len(); got != maxChatScenes {
		t.Fatalf("chatScenes len = %d, want cap %d", got, maxChatScenes)
	}
	newest := strconv.Itoa(500000 + maxChatScenes + 63)
	if got := a.knownChatScene(newest); got != "friend" {
		t.Fatalf("newest chat scene = %q, want friend", got)
	}
	if got := a.knownChatScene("30003"); got != "" {
		t.Fatalf("evicted chat scene still present: %q", got)
	}

	// 被淘汰的裸 ID 安全回落默认 group；显式 private: 前缀仍精确路由。
	if _, err := a.GetHistory(context.Background(), "30003", "", 10); err != nil {
		t.Fatalf("GetHistory evicted bare: %v", err)
	}
	scene, peerID = decodeHistoryParams(t, calls.last(t, "get_history_messages"))
	if scene != "group" || peerID != 30003 {
		t.Fatalf("evicted bare params = %s/%d, want fallback group/30003", scene, peerID)
	}
	if _, err := a.GetHistory(context.Background(), "private:30003", "", 10); err != nil {
		t.Fatalf("GetHistory explicit private: %v", err)
	}
	scene, peerID = decodeHistoryParams(t, calls.last(t, "get_history_messages"))
	if scene != "friend" || peerID != 30003 {
		t.Fatalf("explicit private params = %s/%d, want friend/30003", scene, peerID)
	}
	if _, err := a.GetHistory(context.Background(), newest, "", 10); err != nil {
		t.Fatalf("GetHistory retained newest: %v", err)
	}
	scene, _ = decodeHistoryParams(t, calls.last(t, "get_history_messages"))
	if scene != "friend" {
		t.Fatalf("retained newest scene = %q, want friend", scene)
	}
}

func TestMilkyChatSceneCacheTTLExpiryBoundary908(t *testing.T) {
	a, calls := newMilkyFixture(t, map[string]string{
		"get_history_messages": okData(`{"messages":[]}`),
	})
	now := time.Unix(1700000000, 0)
	a.now = func() time.Time { return now }
	a.rememberChatScene("40004", false, "friend")

	now = now.Add(chatSceneTTL - time.Second)
	if _, err := a.GetHistory(context.Background(), "40004", "", 0); err != nil {
		t.Fatalf("GetHistory before expiry: %v", err)
	}
	if scene, peerID := decodeHistoryParams(t, calls.last(t, "get_history_messages")); scene != "friend" || peerID != 40004 {
		t.Fatalf("before expiry params = %s/%d, want friend/40004", scene, peerID)
	}

	now = now.Add(time.Second) // 恰好到达过期边界。
	if _, err := a.GetHistory(context.Background(), "40004", "", 0); err != nil {
		t.Fatalf("GetHistory at expiry: %v", err)
	}
	if scene, peerID := decodeHistoryParams(t, calls.last(t, "get_history_messages")); scene != "group" || peerID != 40004 {
		t.Fatalf("at expiry params = %s/%d, want fallback group/40004", scene, peerID)
	}
	if got := a.chatScenes.Len(); got != 0 {
		t.Fatalf("chatScenes len after expiry = %d, want 0", got)
	}
}

func TestMilkyChatSceneCacheConcurrent908(t *testing.T) {
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "milky", Account: "10001"},
		BaseURL: "http://127.0.0.1:1",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	now := time.Unix(1700000000, 0)
	a.now = func() time.Time { return now }
	const workers = 8
	const perWorker = 300
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := range perWorker {
				id := strconv.Itoa(w*perWorker + i + 1)
				scene := "friend"
				if i%2 == 0 {
					scene = "group"
				}
				a.rememberChatScene(id, scene == "group", scene)
				_ = a.knownChatScene(id)
			}
		}(w)
	}
	wg.Wait()
	if got := a.chatScenes.Len(); got > maxChatScenes {
		t.Fatalf("chatScenes len = %d, want <= %d", got, maxChatScenes)
	}
}
