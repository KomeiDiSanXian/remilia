package qq

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// decodeEnvelope 走 webhook 的真实路径：parseDelivery 只保留内层 d，
// 外层 t/id 通过 Delivery headers 传递，再由 Decode 还原事件。
func decodeEnvelope(t *testing.T, a *Adapter, env envelope) (transport.Delivery, event.Event) {
	t.Helper()
	d, err := a.parseDelivery(env)
	if err != nil {
		t.Fatalf("parseDelivery: %v", err)
	}
	ev, err := a.Decode(d)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	return d, ev
}

// #194：header-stripped Delivery 必须把外层 envelope id 带进 Decode，
// 两条不同消息不能都退化成 "qq:"。
func TestDecodeHeaderStrippedKeepsDistinctEventIDs(t *testing.T) {
	a := parityQQAdapter()
	var ids []string
	for i, eventID := range []string{"evt-1", "evt-2"} {
		payload := fmt.Sprintf(`{"id":"msg-%d","content":"<@!bot> hi","timestamp":"2023-11-15T06:13:20Z","group_openid":"g1","author":{"member_openid":"u1","member_nickname":"alice"}}`, i+1)
		d, ev := decodeEnvelope(t, a, envelope{
			Op: 0,
			ID: eventID,
			T:  "GROUP_AT_MESSAGE_CREATE",
			D:  jsonx.RawMessage(payload),
		})
		if got := d.Raw.Headers["id"]; got != eventID {
			t.Fatalf("delivery header id = %q, want %q", got, eventID)
		}
		ids = append(ids, ev.ID)
	}
	if ids[0] != "qq:evt-1" || ids[1] != "qq:evt-2" {
		t.Fatalf("event ids = %q, want [qq:evt-1 qq:evt-2]", ids)
	}
	if ids[0] == ids[1] || ids[0] == "qq:" || ids[1] == "qq:" {
		t.Fatalf("event ids are not distinct: %q", ids)
	}

	// 没有外层 id 时回退内层 d.id，再回退 Delivery receipt。
	d, ev := decodeEnvelope(t, a, envelope{
		Op: 0,
		T:  "GROUP_AT_MESSAGE_CREATE",
		D:  jsonx.RawMessage(`{"id":"msg-9","content":"hi","timestamp":"2023-11-15T06:13:20Z","group_openid":"g1"}`),
	})
	if ev.ID != "qq:msg-9" {
		t.Fatalf("event id without outer id = %q, want qq:msg-9", ev.ID)
	}
	ev, err := a.Decode(transport.Delivery{
		Receipt: "receipt-9",
		Raw:     transport.RawEvent{Payload: []byte(`{"id":"","content":"hi","group_openid":"g1"}`), Headers: map[string]string{"t": "GROUP_AT_MESSAGE_CREATE"}},
	})
	if err != nil {
		t.Fatalf("Decode receipt fallback: %v", err)
	}
	if ev.ID != "qq:receipt-9" {
		t.Fatalf("event id receipt fallback = %q, want qq:receipt-9 (delivery %q)", ev.ID, d.Receipt)
	}
}

// #202：msg_elements 同时包含当前消息与引用消息时，只合并当前元素的
// 附件/文本；无法定位 msg_idx 时回退第一个元素，绝不能合并全部。
func TestDecodeMsgElementsSelectsCurrentElement(t *testing.T) {
	const author = `"author":{"member_openid":"u1","member_nickname":"alice","member_role":"member"}`
	cases := []struct {
		name      string
		scene     string
		wantText  string
		wantImage string
	}{
		{
			name:      "QuotedRefAfterCurrent",
			scene:     `"message_scene":{"source":"default","ext":["ref_msg_idx=REF","msg_idx=CUR"]}`,
			wantText:  "当前消息",
			wantImage: "https://current",
		},
		{
			name:      "NoSceneFallsBackToFirst",
			scene:     `"message_scene":{"source":"default"}`,
			wantText:  "引用消息",
			wantImage: "https://quoted",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			raw := `{"id":"msg-quoted","content":"","timestamp":"2026-11-19T15:46:45+08:00",` + author + `,"group_openid":"g1",` + c.scene + `,"message_type":103,"msg_elements":[` +
				`{"msg_idx":"REF","message_type":103,"content":"引用消息","attachments":[{"url":"https://quoted","filename":"ref.png","content_type":"image/png"}]},` +
				`{"msg_idx":"CUR","message_type":103,"content":"当前消息","attachments":[{"url":"https://current","filename":"cur.png","content_type":"image/png"}]}]}`
			_, ev := decodeEnvelope(t, parityQQAdapter(), envelope{
				Op: 0,
				ID: "evt-quoted",
				T:  "GROUP_AT_MESSAGE_CREATE",
				D:  jsonx.RawMessage(raw),
			})
			var text string
			var images []string
			for _, seg := range ev.Segments {
				switch seg.Type {
				case event.SegmentText:
					text += seg.Text
				case event.SegmentImage:
					images = append(images, seg.URL)
				}
			}
			if text != c.wantText {
				t.Fatalf("text = %q, want %q (segments=%+v)", text, c.wantText, ev.Segments)
			}
			if len(images) != 1 || images[0] != c.wantImage {
				t.Fatalf("images = %v, want only %q (segments=%+v)", images, c.wantImage, ev.Segments)
			}
		})
	}
}

// #215：非消息事件使用 Unix 整数 timestamp（秒/毫秒），不能因为
// Timestamp 是字符串而整体 Decode 失败。
func TestDecodeNonMessageEventTimestamps(t *testing.T) {
	cases := []struct {
		name     string
		eventT   string
		payload  string
		wantKind event.Kind
		wantChat string
		wantUnix int64
	}{
		{
			name:     "GroupMemberAddSeconds",
			eventT:   "GROUP_MEMBER_ADD",
			payload:  `{"group_openid":"g1","op_member_openid":"u1","timestamp":1700000000}`,
			wantKind: event.KindMemberJoin,
			wantChat: "g1",
			wantUnix: 1700000000,
		},
		{
			name:     "FriendAddMillis",
			eventT:   "FRIEND_ADD",
			payload:  `{"openid":"u2","timestamp":1700000000123}`,
			wantKind: event.KindFriendAdded,
			wantUnix: 1700000000,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, ev := decodeEnvelope(t, parityQQAdapter(), envelope{
				Op: 0,
				ID: "evt-" + c.name,
				T:  c.eventT,
				D:  jsonx.RawMessage(c.payload),
			})
			if ev.Kind != c.wantKind {
				t.Fatalf("kind = %s, want %s", ev.Kind, c.wantKind)
			}
			if c.wantChat != "" && ev.Chat.ID != c.wantChat {
				t.Fatalf("chat = %q, want %q", ev.Chat.ID, c.wantChat)
			}
			if ev.OccurredAt.Unix() != c.wantUnix {
				t.Fatalf("occurred at = %s, want unix %d", ev.OccurredAt, c.wantUnix)
			}
		})
	}
}

// #215：时间字段同时接受 RFC3339 字符串与 Unix 秒/毫秒（含字符串形式）。
func TestParseQQTimestampFormats(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		ok   bool
		unix int64
	}{
		{"UnixSeconds", `1700000000`, true, 1700000000},
		{"UnixMillis", `1700000000123`, true, 1700000000},
		{"UnixSecondsString", `"1700000000"`, true, 1700000000},
		{"RFC3339", `"2023-11-14T22:13:20Z"`, true, 1700000000},
		{"RFC3339Nano", `"2023-11-14T22:13:20.123456789Z"`, true, 1700000000},
		{"Null", `null`, false, 0},
		{"Empty", `""`, false, 0},
		{"Garbage", `"not-a-time"`, false, 0},
		{"Object", `{}`, false, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ts, ok := parseQQTimestamp(jsonx.RawMessage(c.raw))
			if ok != c.ok {
				t.Fatalf("ok = %v, want %v", ok, c.ok)
			}
			if ok && ts.Unix() != c.unix {
				t.Fatalf("unix = %d, want %d", ts.Unix(), c.unix)
			}
		})
	}
}

// #216：互动事件的身份在顶层，且被动 event_id 必须使用外层 envelope id。
func TestDecodeInteractionIdentityAndEventTicket(t *testing.T) {
	cases := []struct {
		name       string
		outerID    string
		payload    string
		wantChat   string
		wantSender string
		wantGroup  bool
		wantDM     bool
		wantPath   string
	}{
		{
			name:       "C2C",
			outerID:    "evt-c2c",
			payload:    `{"id":"inner-c2c","timestamp":1700000000,"user_openid":"user-1","data":{"type":11}}`,
			wantChat:   "user-1",
			wantSender: "user-1",
			wantDM:     true,
			wantPath:   "/v2/users/user-1/messages",
		},
		{
			name:       "Group",
			outerID:    "evt-group",
			payload:    `{"id":"inner-group","timestamp":1700000000,"group_openid":"g1","group_member_openid":"member-1","data":{"type":11}}`,
			wantChat:   "g1",
			wantSender: "member-1",
			wantGroup:  true,
			wantPath:   "/v2/groups/g1/messages",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := parityQQAdapter()
			d, ev := decodeEnvelope(t, a, envelope{
				Op: 0,
				ID: c.outerID,
				T:  "INTERACTION_CREATE",
				D:  jsonx.RawMessage(c.payload),
			})
			if ev.Kind != event.KindInteraction {
				t.Fatalf("kind = %s, want interaction", ev.Kind)
			}
			if ev.ID != "qq:"+c.outerID {
				t.Fatalf("event id = %q, want qq:%s", ev.ID, c.outerID)
			}
			if ev.Chat.ID != c.wantChat || ev.Sender.ID != c.wantSender {
				t.Fatalf("chat/sender = %q/%q, want %q/%q", ev.Chat.ID, ev.Sender.ID, c.wantChat, c.wantSender)
			}
			if ev.Chat.IsGroup != c.wantGroup || ev.Chat.IsDM != c.wantDM {
				t.Fatalf("chat flags = group:%v dm:%v, want group:%v dm:%v", ev.Chat.IsGroup, ev.Chat.IsDM, c.wantGroup, c.wantDM)
			}
			tk, ok := a.getTicket(string(d.Receipt))
			if !ok || tk.eventID != c.outerID {
				t.Fatalf("ticket = %+v, want event_id %q", tk, c.outerID)
			}
			cmd, err := a.Encode(effect.Effect{
				Action:  effect.ActionSend,
				ReplyTo: string(d.Receipt),
				Chat:    ev.Chat,
				Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "ok"}}},
			})
			if err != nil {
				t.Fatalf("Encode: %v", err)
			}
			var call struct {
				Path   string         `json:"path"`
				Params map[string]any `json:"params"`
			}
			if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
				t.Fatalf("decode command: %v", err)
			}
			if call.Path != c.wantPath {
				t.Fatalf("path = %q, want %q", call.Path, c.wantPath)
			}
			if call.Params["event_id"] != c.outerID {
				t.Fatalf("event_id = %v, want %q", call.Params["event_id"], c.outerID)
			}
		})
	}
}

// #219/#877：默认 intent 避开剩余特权位但包含 INTERACTION（按钮回调依赖）；
// 显式配置时原样使用。
func TestWSIntentsConfig(t *testing.T) {
	a := parityQQAdapter()
	if got := a.effectiveIntents(); got != defaultIntents {
		t.Fatalf("default intents = %#x, want %#x", got, defaultIntents)
	}
	if defaultIntents&privilegedIntents != 0 {
		t.Fatalf("default intents include privileged bits: %#x", defaultIntents&privilegedIntents)
	}
	if defaultIntents&(1<<25) == 0 || defaultIntents&(1<<30) == 0 || defaultIntents&interactionIntent == 0 {
		t.Fatalf("default intents missing group/C2C, public messages or interaction: %#x", defaultIntents)
	}

	explicit := 1<<25 | 1<<26 | 1<<30
	a.cfg.Intents = explicit
	if got := a.effectiveIntents(); got != explicit {
		t.Fatalf("explicit intents = %#x, want %#x", got, explicit)
	}
	frame := identifyFrame("tok", a.effectiveIntents())
	if frame.Op != 2 || frame.D.Token != "QQBot tok" || frame.D.Intents != explicit {
		t.Fatalf("identify frame = %+v", frame)
	}
	if len(frame.D.Shard) != 2 || frame.D.Shard[0] != 0 || frame.D.Shard[1] != 1 {
		t.Fatalf("shard = %v", frame.D.Shard)
	}
	raw, err := jsonx.Marshal(frame)
	if err != nil {
		t.Fatalf("marshal identify: %v", err)
	}
	want := fmt.Sprintf(`"intents":%d`, explicit)
	if !strings.Contains(string(raw), want) {
		t.Fatalf("identify payload = %s, want %s", raw, want)
	}
}

// #219：保留 session_id + seq 时发送 op6 Resume；op9/READY 后清空状态，
// 下次重连回退 op2 Identify。
func TestWSAuthFrameResume(t *testing.T) {
	session := &wsSession{}
	fresh := authFrame("tok", defaultIntents, session)
	if fresh.Op != 2 || fresh.D.Intents != defaultIntents {
		t.Fatalf("fresh auth = %+v", fresh)
	}
	if raw, _ := jsonx.Marshal(fresh); !strings.Contains(string(raw), `"op":2`) {
		t.Fatalf("fresh payload = %s", raw)
	}

	session.begin("sess-1", 42)
	resume := authFrame("tok", defaultIntents, session)
	if resume.Op != 6 || resume.D.SessionID != "sess-1" || resume.D.Seq != 42 {
		t.Fatalf("resume auth = %+v", resume)
	}
	if resume.D.Intents != 0 || resume.D.Shard != nil || resume.D.Properties != nil {
		t.Fatalf("resume auth carries identify fields: %+v", resume.D)
	}
	raw, err := jsonx.Marshal(resume)
	if err != nil {
		t.Fatalf("marshal resume: %v", err)
	}
	for _, want := range []string{`"op":6`, `"session_id":"sess-1"`, `"seq":42`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("resume payload = %s, want %s", raw, want)
		}
	}
	if strings.Contains(string(raw), `"intents"`) {
		t.Fatalf("resume payload should not include intents: %s", raw)
	}

	// READY 重建会话：旧 seq 清零，采用新的 session_id。
	session.begin("sess-2", 1)
	if session.id() != "sess-2" || session.lastSeq() != 1 {
		t.Fatalf("session after READY = %q/%d", session.id(), session.lastSeq())
	}
	if got := authFrame("tok", defaultIntents, session); got.Op != 6 || got.D.SessionID != "sess-2" || got.D.Seq != 1 {
		t.Fatalf("auth after READY = %+v", got)
	}

	// op9 无效会话：清空 session/seq，回退 Identify。
	session.reset()
	if session.id() != "" || session.lastSeq() != 0 {
		t.Fatalf("session after reset = %q/%d", session.id(), session.lastSeq())
	}
	if got := authFrame("tok", defaultIntents, session); got.Op != 2 {
		t.Fatalf("auth after op9 = %+v", got)
	}
}

// #219/#537：重连必须保留 READY 下发的 session_id 与已 durable 提交的
// 最后序号，第二次连接发送 op6 Resume，而不是重新 Identify；op7 只重连、
// 不清会话。未提交 dispatch 不推进 Resume 序号。
func TestWSReconnectResumesSession(t *testing.T) {
	var srv *httptest.Server
	var dials atomic.Int32
	identifyCh := make(chan wsAuthFrame, 1)
	resumeCh := make(chan wsAuthFrame, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/app/getAppAccessToken", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"7200"}`))
	})
	mux.HandleFunc("/gateway", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"url":"ws` + srv.URL[len("http"):] + `/ws"}`))
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		write := func(v any) {
			raw, _ := jsonx.Marshal(v)
			_ = conn.WriteMessage(websocket.TextMessage, raw)
		}
		write(map[string]any{"op": 10, "d": map[string]any{"heartbeat_interval": 30000}})
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var auth wsAuthFrame
		if err := jsonx.Unmarshal(raw, &auth); err != nil {
			return
		}
		switch dials.Add(1) {
		case 1:
			identifyCh <- auth
			write(map[string]any{"op": 0, "s": 1, "t": "READY", "d": map[string]any{"session_id": "sess-1"}})
			write(map[string]any{"op": 0, "s": 5, "t": "GROUP_AT_MESSAGE_CREATE", "d": map[string]any{
				"id": "msg-1", "content": "hi", "timestamp": "2023-11-15T06:13:20Z", "group_openid": "g1",
			}})
			// op7 要求重连：connectWS 返回错误，但 session 必须保留。
			write(map[string]any{"op": 7})
		case 2:
			resumeCh <- auth
			write(map[string]any{"op": 0, "s": 6, "t": "RESUMED", "d": map[string]any{}})
			write(map[string]any{"op": 7})
		}
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()
	a, err := New(Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:     "app",
		AppSecret: "secret",
		Mode:      "ws",
		BaseURL:   srv.URL,
		TokenURL:  srv.URL + "/app/getAppAccessToken",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	session := &wsSession{}
	if err := a.connectWS(ctx, session, nil); err == nil {
		t.Fatal("first connectWS should end with op7 reconnect error")
	}
	first := <-identifyCh
	if first.Op != 2 || first.D.Token != "QQBot tok" || first.D.Intents != defaultIntents {
		t.Fatalf("first auth = %+v, want Identify with default intents", first)
	}
	// #537：dispatch s=5 尚未经过 spool durable Ack/CommitCursor，不能提前
	// 推进 Resume 序号。
	if session.id() != "sess-1" || session.lastSeq() != 1 {
		t.Fatalf("session before durable commit = %q/%d, want sess-1/1", session.id(), session.lastSeq())
	}
	items, err := a.Recv(ctx)
	if err != nil || len(items) != 1 || items[0].Cursor == nil {
		t.Fatalf("Recv = %+v %v, want cursor delivery", items, err)
	}
	// 模拟 runtime 完成 spool durable append 后提交游标。
	if err := a.CommitCursor(ctx, *items[0].Cursor); err != nil {
		t.Fatalf("CommitCursor: %v", err)
	}
	if session.id() != "sess-1" || session.lastSeq() != 5 {
		t.Fatalf("session after durable commit = %q/%d, want sess-1/5", session.id(), session.lastSeq())
	}

	if err := a.connectWS(ctx, session, nil); err == nil {
		t.Fatal("second connectWS should end with op7 reconnect error")
	}
	second := <-resumeCh
	if second.Op != 6 || second.D.SessionID != "sess-1" || second.D.Seq != 5 {
		t.Fatalf("second auth = %+v, want Resume sess-1/5", second)
	}
	if session.id() != "sess-1" {
		t.Fatalf("session cleared after RESUMED: %q", session.id())
	}
}
