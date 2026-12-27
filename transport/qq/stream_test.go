package qq

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newQQStreamAdapter829(t *testing.T, now *time.Time, handler func(w http.ResponseWriter, r *http.Request)) *Adapter {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/getAppAccessToken") {
			_, _ = w.Write([]byte(`{"access_token":"tok-829","expires_in":"7200"}`))
			return
		}
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:      "app",
		AppSecret:  "secret-829",
		BaseURL:    srv.URL,
		TokenURL:   srv.URL + "/app/getAppAccessToken",
		ListenAddr: "127.0.0.1:0",
		Now:        func() time.Time { return *now },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func seedQQStreamTicket829(t *testing.T, a *Adapter) {
	t.Helper()
	a.putTicket("r-stream", "msg-stream", "", 4*time.Hour)
}

func qqStreamEffect829(streamID string, seq int, final bool, markdown string) effect.Effect {
	return effect.Effect{
		ID:       fmt.Sprintf("eff-%s-%d", streamID, seq),
		DedupKey: fmt.Sprintf("effect:%s:%d", streamID, seq),
		ShardKey: "shard:u1",
		Action:   effect.ActionSend,
		ReplyTo:  "r-stream",
		Chat:     event.Chat{ID: "u1", IsDM: true},
		Message: effect.Message{
			Markdown: markdown,
			Stream:   &effect.StreamSpec{ID: streamID, Seq: seq, Final: final},
		},
	}
}

// #829：单聊流式分片编码/发送：首片不带 stream_msg_id，后续分片复用服务端
// 返回的 stream_msg_id；逻辑流/会话隔离；重试复用 msg_seq。
func TestQQStreamEncodeSend829(t *testing.T) {
	now := time.Unix(1700000000, 0)
	var (
		mu       sync.Mutex
		bodies   []map[string]any
		nextID   int
		requests int
	)
	a := newQQStreamAdapter829(t, &now, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/users/u1/stream_messages" && r.URL.Path != "/v2/users/u2/stream_messages" {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = jsonx.Unmarshal(raw, &body)
		mu.Lock()
		bodies = append(bodies, body)
		requests++
		id, _ := body["stream_msg_id"].(string)
		if id == "" {
			nextID++
			id = "stream-srv-" + strconv.Itoa(nextID)
		}
		mu.Unlock()
		_, _ = w.Write([]byte(`{"id":"` + id + `"}`))
	})
	if !a.Capabilities().Stream {
		t.Fatal("Capabilities.Stream = false, want true")
	}
	seedQQStreamTicket829(t, a)

	// 首片
	first := qqStreamEffect829("answer", 0, false, "# hi")
	firstCmd, err := a.Encode(first)
	if err != nil {
		t.Fatalf("Encode first: %v", err)
	}
	call := decodeQQCommand(t, firstCmd)
	if call.Method != "send_stream" || call.Path != "/v2/users/u1/stream_messages" {
		t.Fatalf("first call = %s %s", call.Method, call.Path)
	}
	if call.Params["input_mode"] != "replace" || call.Params["input_state"] != float64(1) ||
		call.Params["index"] != float64(0) || call.Params["content_type"] != "markdown" ||
		call.Params["content_raw"] != "# hi" || call.Params["msg_id"] != "msg-stream" ||
		call.Params["msg_seq"] != float64(1) {
		t.Fatalf("first params = %+v", call.Params)
	}
	receipt, err := a.Send(context.Background(), firstCmd)
	if err != nil || receipt != "stream-srv-1" {
		t.Fatalf("Send first = %q %v", receipt, err)
	}

	// 重试同一分片：payload 与 msg_seq 稳定。
	retryCmd, err := a.Encode(first)
	if err != nil {
		t.Fatalf("Encode retry: %v", err)
	}
	if string(retryCmd.Payload) != string(firstCmd.Payload) {
		t.Fatalf("retry payload changed:\n%s\n%s", firstCmd.Payload, retryCmd.Payload)
	}

	// 续片（结束片）
	second := qqStreamEffect829("answer", 1, true, "# hi\n## done")
	secondCmd, err := a.Encode(second)
	if err != nil {
		t.Fatalf("Encode second: %v", err)
	}
	secondCall := decodeQQCommand(t, secondCmd)
	if secondCall.Params["input_state"] != float64(10) || secondCall.Params["index"] != float64(1) ||
		secondCall.Params["msg_seq"] != float64(2) || secondCall.Params["content_raw"] != "# hi\n## done" {
		t.Fatalf("second params = %+v", secondCall.Params)
	}
	if receipt, err := a.Send(context.Background(), secondCmd); err != nil || receipt != "stream-srv-1" {
		t.Fatalf("Send second = %q %v", receipt, err)
	}

	// 不同逻辑流首片不复用 stream_msg_id。
	other := qqStreamEffect829("other", 0, true, "other")
	otherCmd, err := a.Encode(other)
	if err != nil {
		t.Fatalf("Encode other: %v", err)
	}
	if receipt, err := a.Send(context.Background(), otherCmd); err != nil || receipt != "stream-srv-2" {
		t.Fatalf("Send other = %q %v", receipt, err)
	}
	otherNext := qqStreamEffect829("other", 1, true, "other2")
	otherNextCmd, err := a.Encode(otherNext)
	if err != nil {
		t.Fatalf("Encode other next: %v", err)
	}
	if _, err := a.Send(context.Background(), otherNextCmd); err != nil {
		t.Fatalf("Send other next: %v", err)
	}

	mu.Lock()
	gotBodies := append([]map[string]any(nil), bodies...)
	mu.Unlock()
	if len(gotBodies) != 4 {
		t.Fatalf("requests = %d, want 4", len(gotBodies))
	}
	if _, ok := gotBodies[0]["_stream_id"]; ok {
		t.Fatalf("first body leaked internal field: %+v", gotBodies[0])
	}
	if _, ok := gotBodies[0]["stream_msg_id"]; ok {
		t.Fatalf("first chunk must not carry stream_msg_id: %+v", gotBodies[0])
	}
	if gotBodies[1]["stream_msg_id"] != "stream-srv-1" {
		t.Fatalf("second chunk stream_msg_id = %v, want stream-srv-1", gotBodies[1]["stream_msg_id"])
	}
	if _, ok := gotBodies[2]["stream_msg_id"]; ok {
		t.Fatalf("other logical stream reused stream_msg_id: %+v", gotBodies[2])
	}
	if gotBodies[3]["stream_msg_id"] != "stream-srv-2" {
		t.Fatalf("other next stream_msg_id = %v, want stream-srv-2", gotBodies[3]["stream_msg_id"])
	}
}

// #829：非单聊/媒体/按钮/空内容/无 ticket 拒绝；缺首片流 ID 时明确失败。
func TestQQStreamValidation829(t *testing.T) {
	now := time.Unix(1700000000, 0)
	var calls atomic.Int32
	a := newQQStreamAdapter829(t, &now, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"id":"stream-unexpected"}`))
	})
	seedQQStreamTicket829(t, a)

	group := qqStreamEffect829("s", 0, false, "hi")
	group.Chat = event.Chat{ID: "g1", IsGroup: true}
	if _, err := a.Encode(group); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("group stream err = %v, want ErrNotSupported", err)
	}
	guild := qqStreamEffect829("s", 0, false, "hi")
	guild.Chat = event.Chat{ID: "c1", ParentID: "g1"}
	if _, err := a.Encode(guild); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("guild stream err = %v, want ErrNotSupported", err)
	}
	buttons := qqStreamEffect829("s", 0, false, "hi")
	buttons.Message.Buttons = []effect.Button{{ID: "b", Label: "btn"}}
	if _, err := a.Encode(buttons); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("button stream err = %v, want ErrNotSupported", err)
	}
	media := qqStreamEffect829("s", 0, false, "hi")
	media.Message.Segments = []event.Segment{{Type: event.SegmentImage, URL: "https://img"}}
	if _, err := a.Encode(media); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("media stream err = %v, want ErrNotSupported", err)
	}
	empty := qqStreamEffect829("s", 0, false, "")
	empty.Message.Segments = nil
	if _, err := a.Encode(empty); err == nil {
		t.Fatal("empty stream content should fail")
	}
	noTicket := qqStreamEffect829("s", 0, false, "hi")
	noTicket.ReplyTo = "missing"
	if _, err := a.Encode(noTicket); !errors.Is(err, effect.ErrReplyWindowExpired) {
		t.Fatalf("missing ticket err = %v, want ErrReplyWindowExpired", err)
	}

	// 没有首片 stream_msg_id 的续片在发请求前失败。
	missingFirst := qqStreamEffect829("new-stream", 1, false, "later")
	cmd, err := a.Encode(missingFirst)
	if err != nil {
		t.Fatalf("Encode missing first: %v", err)
	}
	if _, err := a.Send(context.Background(), cmd); err == nil || !strings.Contains(err.Error(), "stream_msg_id") {
		t.Fatalf("Send missing first err = %v, want stream_msg_id error", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("unexpected stream requests = %d, want 0", calls.Load())
	}
}

// #829：绑定缓存 TTL 过期后需要重新发送首片；缓存达到上限时淘汰旧条目。
func TestQQStreamBindingCache829(t *testing.T) {
	now := time.Unix(1700000000, 0)
	var calls atomic.Int32
	a := newQQStreamAdapter829(t, &now, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"id":"stream-ttl"}`))
	})
	seedQQStreamTicket829(t, a)

	firstCmd, err := a.Encode(qqStreamEffect829("ttl", 0, false, "hi"))
	if err != nil {
		t.Fatalf("Encode first: %v", err)
	}
	if _, err := a.Send(context.Background(), firstCmd); err != nil {
		t.Fatalf("Send first: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}
	// 窗口内续片使用缓存。
	now = now.Add(30 * time.Minute)
	nextCmd, err := a.Encode(qqStreamEffect829("ttl", 1, false, "hi2"))
	if err != nil {
		t.Fatalf("Encode next: %v", err)
	}
	if _, err := a.Send(context.Background(), nextCmd); err != nil {
		t.Fatalf("Send next: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2", calls.Load())
	}
	// 超过 TTL 后续片失败（要求重新发首片）。
	now = now.Add(streamBindingTTL + time.Second)
	laterCmd, err := a.Encode(qqStreamEffect829("ttl", 2, false, "hi3"))
	if err != nil {
		t.Fatalf("Encode later: %v", err)
	}
	if _, err := a.Send(context.Background(), laterCmd); err == nil || !strings.Contains(err.Error(), "stream_msg_id") {
		t.Fatalf("expired binding err = %v, want stream_msg_id error", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls after expiry = %d, want 2", calls.Load())
	}

	// 上限淘汰：预先填满绑定缓存，再发送新流首片后保持有界。
	a.streams = make(map[string]streamBinding, maxStreamBindings)
	for i := range maxStreamBindings {
		a.streams[fmt.Sprintf("old-%d", i)] = streamBinding{id: "s", expires: now.Add(time.Hour + time.Duration(i))}
	}
	fresh, err := a.Encode(qqStreamEffect829("fresh", 0, true, "fresh"))
	if err != nil {
		t.Fatalf("Encode fresh: %v", err)
	}
	if _, err := a.Send(context.Background(), fresh); err != nil {
		t.Fatalf("Send fresh: %v", err)
	}
	a.streamMu.Lock()
	got := len(a.streams)
	_, oldExists := a.streams["old-0"]
	a.streamMu.Unlock()
	if got > maxStreamBindings {
		t.Fatalf("stream cache size = %d, want <= %d", got, maxStreamBindings)
	}
	if oldExists {
		t.Fatal("oldest stream binding was not evicted at capacity")
	}
}
