package onebot

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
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

const groupEvent = `{
  "post_type":"message",
  "message_type":"group",
  "sub_type":"normal",
  "time":1700000000,
  "self_id":10001,
  "message_id":42,
  "group_id":20002,
  "user_id":30003,
  "raw_message":"hello",
  "message":[
    {"type":"text","data":{"text":"hello "}},
    {"type":"at","data":{"qq":"10001"}},
    {"type":"image","data":{"url":"https://example.com/a.png"}},
    {"type":"reply","data":{"id":"41"}}
  ],
  "sender":{"user_id":30003,"nickname":"alice","card":"alice-card","role":"admin"}
}`

func testAdapter(t *testing.T) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "10001"},
		ListenAddr: "127.0.0.1:0",
		APITimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func TestDecodeGroupMessage(t *testing.T) {
	a := testAdapter(t)
	d := transport.Delivery{
		Receipt: "receipt-1",
		Raw:     transport.RawEvent{Payload: []byte(groupEvent)},
	}
	e, err := a.Decode(d)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if e.Kind != event.KindGroupMessage || e.Chat.ID != "20002" || !e.Chat.IsGroup {
		t.Fatalf("unexpected chat: %+v", e)
	}
	if e.NativeID != "42" || e.DedupKey != "receipt-1" {
		t.Fatalf("unexpected identity: %+v", e)
	}
	if e.Sender.ID != "30003" || e.Sender.DisplayName != "alice-card" || e.Sender.GroupRole != event.GroupRoleAdmin {
		t.Fatalf("unexpected sender: %+v", e.Sender)
	}
	if len(e.Segments) != 4 || e.Segments[0].Text != "hello " || e.Segments[1].UserID != "10001" {
		t.Fatalf("unexpected segments: %+v", e.Segments)
	}
	if !e.Caps.MentionAware || !e.Caps.DirectedAtBot || len(e.Caps.Mentions) != 1 || !e.Caps.Mentions[0].IsSelf {
		t.Fatalf("unexpected caps: %+v", e.Caps)
	}
}

// TestDecodeStringFormatCQMessage 回归 #211：OneBot 字符串格式的 message 是 CQ 码，
// 必须解析出 at 段、mention、DirectedAtBot，并保留 @ 之后的命令文本。
func TestDecodeStringFormatCQMessage(t *testing.T) {
	a := testAdapter(t)
	payload := []byte(`{
	  "post_type":"message","message_type":"group","sub_type":"normal",
	  "time":1700000000,"self_id":10001,"message_id":44,"group_id":20002,"user_id":30003,
	  "raw_message":"[CQ:at,qq=10001] /ping",
	  "message":"[CQ:at,qq=10001] /ping",
	  "sender":{"user_id":30003,"nickname":"alice","role":"member"}
	}`)
	e, err := a.Decode(transport.Delivery{Receipt: "r", Raw: transport.RawEvent{Payload: payload}})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if len(e.Segments) != 2 ||
		e.Segments[0].Type != event.SegmentMention || e.Segments[0].UserID != "10001" ||
		e.Segments[1].Type != event.SegmentText || e.Segments[1].Text != " /ping" {
		t.Fatalf("segments = %+v", e.Segments)
	}
	if !e.Caps.MentionAware || !e.Caps.DirectedAtBot {
		t.Fatalf("caps = %+v", e.Caps)
	}
	if len(e.Caps.Mentions) != 1 || e.Caps.Mentions[0].ID != "10001" || !e.Caps.Mentions[0].IsSelf {
		t.Fatalf("mentions = %+v", e.Caps.Mentions)
	}
	if got := event.Content(e); got != "/ping" {
		t.Fatalf("content = %q, want %q", got, "/ping")
	}
}

// TestParseCQCodeStringSegments 回归 #211：字符串格式需覆盖 at/reply/image/face/
// record/video/file/forward，message 缺失时回退 raw_message，CQ 实体需要反转义。
func TestParseCQCodeStringSegments(t *testing.T) {
	a := testAdapter(t)
	cq := `[CQ:reply,id=41][CQ:at,qq=10002] [CQ:image,file=a.jpg]` +
		`[CQ:face,id=178][CQ:record,file=a.amr][CQ:video,file=a.mp4]` +
		`[CQ:file,file=a.txt,name=a.txt][CQ:forward,id=fwd-1][CQ:text,text=a&#44;b]`
	payload := []byte(`{
	  "post_type":"message","message_type":"group","sub_type":"normal",
	  "time":1700000000,"self_id":10001,"message_id":45,"group_id":20002,"user_id":30003,
	  "message":"` + cq + `",
	  "sender":{"user_id":30003,"nickname":"alice","role":"member"}
	}`)
	e, err := a.Decode(transport.Delivery{Receipt: "r", Raw: transport.RawEvent{Payload: payload}})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	want := []event.SegmentType{
		event.SegmentReply, event.SegmentMention, event.SegmentText,
		event.SegmentImage, event.SegmentFace, event.SegmentAudio,
		event.SegmentVideo, event.SegmentFile, event.SegmentForward,
		event.SegmentText,
	}
	if len(e.Segments) != len(want) {
		t.Fatalf("segments = %+v", e.Segments)
	}
	for i, typ := range want {
		if e.Segments[i].Type != typ {
			t.Fatalf("segments[%d] = %+v, want type %s", i, e.Segments[i], typ)
		}
	}
	if e.Segments[0].ReplyToID != "41" || e.Segments[1].UserID != "10002" ||
		e.Segments[3].URL != "a.jpg" || e.Segments[4].FaceID != "178" ||
		e.Segments[5].URL != "a.amr" || e.Segments[6].URL != "a.mp4" ||
		e.Segments[7].Name != "a.txt" || e.Segments[9].Text != "a,b" {
		t.Fatalf("segments = %+v", e.Segments)
	}
	if len(e.Caps.Mentions) != 1 || e.Caps.Mentions[0].IsSelf || e.Caps.DirectedAtBot {
		t.Fatalf("caps = %+v", e.Caps)
	}

	// message 缺失时按 raw_message 中的 CQ 码回退，而不是把整段 CQ 文本当正文。
	fallback := []byte(`{
	  "post_type":"message","message_type":"group","sub_type":"normal",
	  "time":1700000000,"self_id":10001,"message_id":46,"group_id":20002,"user_id":30003,
	  "raw_message":"[CQ:at,qq=10001] /ping",
	  "sender":{"user_id":30003,"nickname":"alice","role":"member"}
	}`)
	e, err = a.Decode(transport.Delivery{Receipt: "r2", Raw: transport.RawEvent{Payload: fallback}})
	if err != nil {
		t.Fatalf("Decode fallback: %v", err)
	}
	if !e.Caps.DirectedAtBot || len(e.Caps.Mentions) != 1 || !e.Caps.Mentions[0].IsSelf {
		t.Fatalf("fallback caps = %+v", e.Caps)
	}
	if got := event.Content(e); got != "/ping" {
		t.Fatalf("fallback content = %q, want %q", got, "/ping")
	}
}

func TestSourceRecvAndSinkSend(t *testing.T) {
	a := testAdapter(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer a.Close(context.Background())

	dialer := websocket.DefaultDialer
	conn, _, err := dialer.Dial("ws://"+a.Addr()+"/", nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()

	if err := conn.WriteMessage(websocket.TextMessage, []byte(groupEvent)); err != nil {
		t.Fatalf("Write event: %v", err)
	}
	items, err := a.Recv(ctx)
	if err != nil {
		t.Fatalf("Recv: %v", err)
	}
	if len(items) != 1 || items[0].Receipt == "" {
		t.Fatalf("unexpected delivery: %+v", items)
	}
	e, err := a.Decode(items[0])
	if err != nil || e.Chat.ID != "20002" {
		t.Fatalf("Decode: %+v %v", e, err)
	}

	cmd, err := a.Encode(effect.Effect{
		Action: effect.ActionSend,
		Chat:   event.Chat{ID: "20002", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{
			{Type: event.SegmentText, Text: "pong"},
		}},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	sendDone := make(chan error, 1)
	go func() {
		_, err := a.Send(ctx, cmd)
		sendDone <- err
	}()
	_, action, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("Read action: %v", err)
	}
	var obj map[string]jsonx.RawMessage
	if err := jsonx.Unmarshal(action, &obj); err != nil {
		t.Fatalf("action json: %v", err)
	}
	echo := obj["echo"]
	if len(echo) == 0 {
		t.Fatal("action missing echo")
	}
	resp := []byte(`{"status":"ok","retcode":0,"echo":` + string(echo) + `}`)
	if err := conn.WriteMessage(websocket.TextMessage, resp); err != nil {
		t.Fatalf("Write response: %v", err)
	}
	select {
	case err := <-sendDone:
		if err != nil {
			t.Fatalf("Send: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Send timed out")
	}
}

func TestEncodeGroupMessage(t *testing.T) {
	a := testAdapter(t)
	cmd, err := a.Encode(effect.Effect{
		Action: effect.ActionSend,
		Chat:   event.Chat{ID: "20002", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{
			{Type: event.SegmentReply, ReplyToID: "41"},
			{Type: event.SegmentText, Text: "hi"},
			{Type: event.SegmentMention, UserID: "30003"},
		}},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var obj struct {
		Action string `json:"action"`
		Params struct {
			GroupID string `json:"group_id"`
		} `json:"params"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &obj); err != nil {
		t.Fatalf("decode command: %v", err)
	}
	if obj.Action != "send_group_msg" || obj.Params.GroupID != "20002" {
		t.Fatalf("unexpected command: %+v", obj)
	}
}

func TestAccessTokenRejected(t *testing.T) {
	a, err := New(Config{
		Account:     identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "10001"},
		ListenAddr:  "127.0.0.1:0",
		AccessToken: "secret",
		APITimeout:  time.Second,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer a.Close(context.Background())
	_, resp, err := websocket.DefaultDialer.Dial("ws://"+a.Addr()+"/", nil)
	if err == nil {
		t.Fatal("expected unauthorized dial to fail")
	}
	if resp == nil || resp.StatusCode != 401 {
		t.Fatalf("status = %v, want 401", resp)
	}
}

func TestDecodeNoticeAndRequest(t *testing.T) {
	a := testAdapter(t)
	cases := []struct {
		name string
		raw  string
		kind event.Kind
		chat string
	}{
		{"recall", `{"post_type":"notice","notice_type":"group_recall","time":1700000001,"self_id":10001,"group_id":20002,"user_id":30003,"operator_id":30003,"message_id":42}`, event.KindMessageDelete, "20002"},
		{"join", `{"post_type":"notice","notice_type":"group_increase","sub_type":"approve","time":1700000002,"self_id":10001,"group_id":20002,"user_id":30004}`, event.KindMemberJoin, "20002"},
		{"friend", `{"post_type":"notice","notice_type":"friend_add","time":1700000003,"self_id":10001,"user_id":30005}`, event.KindFriendAdded, "30005"},
		{"poke", `{"post_type":"notice","notice_type":"notify","sub_type":"poke","time":1700000004,"self_id":10001,"group_id":20002,"user_id":30003,"target_id":10001}`, event.KindNotice, "20002"},
		{"request", `{"post_type":"request","request_type":"group","sub_type":"add","time":1700000005,"self_id":10001,"group_id":20002,"user_id":30006,"comment":"let me in","flag":"abc"}`, event.KindRequest, "20002"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, err := a.parseDelivery([]byte(tc.raw))
			if err != nil {
				t.Fatalf("parseDelivery: %v", err)
			}
			if d.Receipt == "" {
				t.Fatal("missing receipt")
			}
			e, err := a.Decode(d)
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			if e.Kind != tc.kind || e.Chat.ID != tc.chat {
				t.Fatalf("event = %+v", e)
			}
			if e.NativeID == "" || e.DedupKey == "" {
				t.Fatalf("missing ids: %+v", e)
			}
		})
	}
}

func TestEncodeDelete(t *testing.T) {
	a := testAdapter(t)
	raw, err := a.Encode(effect.Effect{
		Action: effect.ActionDelete,
		Chat:   event.Chat{ID: "20002", IsGroup: true},
		Message: effect.Message{
			MessageID: "42",
		},
	})
	if err != nil {
		t.Fatalf("Encode delete: %v", err)
	}
	var obj struct {
		Action string         `json:"action"`
		Params map[string]any `json:"params"`
	}
	if err := jsonx.Unmarshal(raw.Payload, &obj); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if obj.Action != "delete_msg" || obj.Params["message_id"] != "42" {
		t.Fatalf("command = %+v", obj)
	}
	if _, err := a.Encode(effect.Effect{Action: effect.ActionEdit, Chat: event.Chat{ID: "1"}}); err == nil {
		t.Fatal("unsupported action should fail")
	}
}

func TestForwardWSConnectRecvSend(t *testing.T) {
	gotAction := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.WriteMessage(websocket.TextMessage, []byte(groupEvent))
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var env struct {
				Action string           `json:"action"`
				Echo   jsonx.RawMessage `json:"echo"`
			}
			_ = jsonx.Unmarshal(data, &env)
			gotAction <- env.Action
			resp, _ := jsonx.Marshal(map[string]any{"status": "ok", "retcode": 0, "echo": env.Echo})
			_ = conn.WriteMessage(websocket.TextMessage, resp)
		}
	}))
	defer srv.Close()

	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "10001"},
		Mode:       "forward",
		WSURL:      "ws" + strings.TrimPrefix(srv.URL, "http"),
		APITimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer a.Close(context.Background())
	items, err := a.Recv(ctx)
	if err != nil || len(items) != 1 {
		t.Fatalf("Recv = %d %v", len(items), err)
	}
	payload, _ := jsonx.Marshal(map[string]any{"action": "send_group_msg", "params": map[string]any{"group_id": "1", "message": []any{}}})
	if _, err := a.Send(ctx, transport.RawCommand{Payload: payload}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	select {
	case action := <-gotAction:
		if action != "send_group_msg" {
			t.Fatalf("action = %q", action)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server did not receive command")
	}
}

func TestHTTPPostMode(t *testing.T) {
	var gotAction atomic.Value
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var env struct {
			Action string `json:"action"`
		}
		_ = jsonx.Unmarshal(raw, &env)
		gotAction.Store(env.Action)
		_, _ = w.Write([]byte(`{"status":"ok","retcode":0}`))
	}))
	defer apiSrv.Close()

	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "10001"},
		Mode:       "http_post",
		ListenAddr: "127.0.0.1:0",
		APIURL:     apiSrv.URL,
		Secret:     "s3cret",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer a.Close(context.Background())

	body := []byte(groupEvent)
	mac := hmac.New(sha1.New, []byte("s3cret"))
	mac.Write(body)
	sig := hex.EncodeToString(mac.Sum(nil))

	req, _ := http.NewRequest(http.MethodPost, "http://"+a.Addr()+"/", bytes.NewReader(body))
	req.Header.Set("X-Signature", "sha1="+sig)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	items, err := a.Recv(ctx)
	if err != nil || len(items) != 1 {
		t.Fatalf("Recv = %d %v", len(items), err)
	}

	bad, _ := http.NewRequest(http.MethodPost, "http://"+a.Addr()+"/", bytes.NewReader(body))
	bad.Header.Set("X-Signature", "sha1=deadbeef")
	resp, err = http.DefaultClient.Do(bad)
	if err != nil {
		t.Fatalf("bad post: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad status = %d", resp.StatusCode)
	}

	raw, _ := jsonx.Marshal(map[string]any{"action": "send_group_msg", "params": map[string]any{"group_id": "1", "message": []any{}}})
	if _, err := a.Send(ctx, transport.RawCommand{Payload: raw}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if got, _ := gotAction.Load().(string); got != "send_group_msg" {
		t.Fatalf("action = %q", got)
	}
}

func TestEncodeLocalImagePath(t *testing.T) {
	a := testAdapter(t)
	raw, err := a.Encode(effect.Effect{
		Action: effect.ActionSend,
		Chat:   event.Chat{ID: "20002", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{{
			Type:  event.SegmentImage,
			Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(strconv.Quote("C:/tmp/a.png"))},
		}}},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if !strings.Contains(string(raw.Payload), "C:/tmp/a.png") {
		t.Fatalf("payload = %s", raw.Payload)
	}
}

func TestDecodeMentionAllFaceAndOutgoingMedia(t *testing.T) {
	a := testAdapter(t)
	payload := []byte(`{
	  "post_type":"message","message_type":"group","time":1700000000,"self_id":10001,
	  "message_id":43,"group_id":20002,"user_id":30003,
	  "message":[
	    {"type":"at","data":{"qq":"all"}},
	    {"type":"face","data":{"id":"178"}},
	    {"type":"record","data":{"url":"https://example.com/a.amr"}},
	    {"type":"video","data":{"url":"https://example.com/a.mp4"}}
	  ],
	  "sender":{"user_id":30003,"nickname":"alice"}
	}`)
	e, err := a.Decode(transport.Delivery{Receipt: "r", Raw: transport.RawEvent{Payload: payload}})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if len(e.Segments) != 4 ||
		e.Segments[0].Type != event.SegmentMentionAll ||
		e.Segments[1].Type != event.SegmentFace || e.Segments[1].FaceID != "178" ||
		e.Segments[2].Type != event.SegmentAudio ||
		e.Segments[3].Type != event.SegmentVideo {
		t.Fatalf("segments = %+v", e.Segments)
	}
	cmd, err := a.Encode(effect.Effect{
		Action: effect.ActionSend,
		Chat:   event.Chat{ID: "20002", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{
			{Type: event.SegmentMentionAll},
			{Type: event.SegmentFace, FaceID: "178"},
			{Type: event.SegmentAudio, URL: "https://example.com/a.amr"},
			{Type: event.SegmentVideo, URL: "https://example.com/a.mp4"},
		}},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var call struct {
		Params struct {
			Message []map[string]any `json:"message"`
		} `json:"params"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
		t.Fatalf("decode command: %v", err)
	}
	want := []string{"at", "face", "record", "video"}
	if len(call.Params.Message) != len(want) {
		t.Fatalf("message = %+v", call.Params.Message)
	}
	for i, typ := range want {
		if call.Params.Message[i]["type"] != typ {
			t.Fatalf("message[%d] = %+v", i, call.Params.Message[i])
		}
	}
}

func TestManagementAPIs(t *testing.T) {
	var actions []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Action string         `json:"action"`
			Params map[string]any `json:"params"`
		}
		_ = jsonx.Unmarshal(raw, &req)
		actions = append(actions, req.Action)
		switch req.Action {
		case "get_group_info":
			_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"group_id":20002,"group_name":"g","member_count":3}}`))
		case "get_group_member_list":
			_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":[{"user_id":1,"nickname":"a"},{"user_id":2,"nickname":"b","role":"admin"}]}`))
		case "get_stranger_info":
			_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"user_id":1,"nickname":"a"}}`))
		case "get_msg":
			_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"message_id":9,"time":1700000000,"group_id":20002,"user_id":1,"message":[{"type":"text","data":{"text":"hi"}}],"sender":{"user_id":1,"nickname":"a"}}}`))
		default:
			_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{}}`))
		}
	}))
	defer srv.Close()
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "1"},
		Mode:    "http_post", ListenAddr: "127.0.0.1:0", APIURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	if err := a.KickMember(ctx, "20002", "1", true); err != nil {
		t.Fatalf("KickMember: %v", err)
	}
	if err := a.BanMember(ctx, "20002", "1", time.Minute); err != nil {
		t.Fatalf("BanMember: %v", err)
	}
	if err := a.SetAdmin(ctx, "20002", "1", true); err != nil {
		t.Fatalf("SetAdmin: %v", err)
	}
	if err := a.MuteAll(ctx, "20002", true); err != nil {
		t.Fatalf("MuteAll: %v", err)
	}
	info, err := a.GetGroupInfo(ctx, "20002")
	if err != nil || info.Name != "g" || info.MemberCount != 3 {
		t.Fatalf("GetGroupInfo = %+v %v", info, err)
	}
	members, err := a.GetGroupMemberList(ctx, "20002")
	if err != nil || len(members) != 2 || members[1].Role != event.GroupRoleAdmin {
		t.Fatalf("members = %+v %v", members, err)
	}
	user, err := a.GetUserInfo(ctx, "1")
	if err != nil || user.DisplayName != "a" || user.AvatarURL == "" {
		t.Fatalf("user = %+v %v", user, err)
	}
	msg, err := a.GetMessage(ctx, "20002", "9")
	if err != nil || msg.Chat.ID != "20002" || msg.Segments[0].Text != "hi" {
		t.Fatalf("msg = %+v %v", msg, err)
	}
	if len(actions) < 7 {
		t.Fatalf("actions = %+v", actions)
	}
}

// TestNoticeReceiptsDistinguishOccurrences 回归 #273：同一秒内两次撤回/戳一戳/
// 加群请求必须得到不同 receipt，否则 WAL/outbox 去重会静默丢掉后续通知；
// 同一载荷重投仍必须得到相同 receipt。
func TestNoticeReceiptsDistinguishOccurrences(t *testing.T) {
	a := testAdapter(t)
	receipt := func(raw string) string {
		t.Helper()
		d, err := a.parseDelivery([]byte(raw))
		if err != nil {
			t.Fatalf("parseDelivery: %v", err)
		}
		return string(d.Receipt)
	}
	recall111 := `{"post_type":"notice","notice_type":"group_recall","time":1700000000,"self_id":10001,"group_id":20002,"user_id":30003,"operator_id":30004,"message_id":111}`
	recall222 := `{"post_type":"notice","notice_type":"group_recall","time":1700000000,"self_id":10001,"group_id":20002,"user_id":30003,"operator_id":30004,"message_id":222}`
	pokeTarget10001 := `{"post_type":"notice","notice_type":"notify","sub_type":"poke","time":1700000000,"self_id":10001,"group_id":20002,"user_id":30003,"target_id":10001}`
	pokeTarget30005 := `{"post_type":"notice","notice_type":"notify","sub_type":"poke","time":1700000000,"self_id":10001,"group_id":20002,"user_id":30003,"target_id":30005}`
	requestA := `{"post_type":"request","request_type":"group","sub_type":"add","time":1700000000,"self_id":10001,"group_id":20002,"user_id":30006,"comment":"a","flag":"flag-a"}`
	requestB := `{"post_type":"request","request_type":"group","sub_type":"add","time":1700000000,"self_id":10001,"group_id":20002,"user_id":30006,"comment":"b","flag":"flag-b"}`

	recallA, recallB := receipt(recall111), receipt(recall222)
	if recallA == recallB {
		t.Fatalf("different recalls share receipt %q", recallA)
	}
	if again := receipt(recall111); again != recallA {
		t.Fatalf("redelivered recall receipt = %q, want %q", again, recallA)
	}
	if p1, p2 := receipt(pokeTarget10001), receipt(pokeTarget30005); p1 == p2 {
		t.Fatalf("different poke targets share receipt %q", p1)
	}
	if r1, r2 := receipt(requestA), receipt(requestB); r1 == r2 {
		t.Fatalf("different requests share receipt %q", r1)
	}
	// 同类型不同 operator 的管理动作也必须区分。
	banByAdminA := `{"post_type":"notice","notice_type":"group_ban","sub_type":"ban","time":1700000000,"self_id":10001,"group_id":20002,"user_id":30003,"operator_id":90001,"duration":600}`
	banByAdminB := `{"post_type":"notice","notice_type":"group_ban","sub_type":"ban","time":1700000000,"self_id":10001,"group_id":20002,"user_id":30003,"operator_id":90002,"duration":600}`
	if b1, b2 := receipt(banByAdminA), receipt(banByAdminB); b1 == b2 {
		t.Fatalf("different operators share receipt %q", b1)
	}
}

// TestNoticeSenderPrefersOperator 回归 #273：撤回通知的 Sender 必须是操作者
// （operator_id），而不是被撤回消息的作者（user_id）。
func TestNoticeSenderPrefersOperator(t *testing.T) {
	a := testAdapter(t)
	raw := `{"post_type":"notice","notice_type":"group_recall","time":1700000000,"self_id":10001,"group_id":20002,"user_id":30003,"operator_id":90001,"message_id":111}`
	d, err := a.parseDelivery([]byte(raw))
	if err != nil {
		t.Fatalf("parseDelivery: %v", err)
	}
	ev, err := a.Decode(d)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if ev.Sender.ID != "90001" {
		t.Fatalf("Sender.ID = %q, want operator 90001", ev.Sender.ID)
	}
	if ev.Kind != event.KindMessageDelete {
		t.Fatalf("Kind = %s, want message delete", ev.Kind)
	}
}
