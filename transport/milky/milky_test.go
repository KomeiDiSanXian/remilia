package milky

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const messageEnvelope = `{
  "event_type":"message_receive",
  "time":1700000000,
  "data":{
    "message_scene":"group",
    "peer_id":20002,
    "message_seq":42,
    "sender_id":30003,
    "time":1700000000,
    "segments":[
      {"type":"text","data":{"text":"hello "}},
      {"type":"mention","data":{"user_id":10001}},
      {"type":"image","data":{"resource_id":"img-1"}}
    ],
    "group":{"group_name":"g"},
    "group_member":{"nickname":"alice","card":"alice-card","role":"admin"}
  }
}`

func TestMilkyDecodeAndSend(t *testing.T) {
	gotMethod := make(chan string, 1)
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/event", func(w http.ResponseWriter, r *http.Request) {
		up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.WriteMessage(websocket.TextMessage, []byte(messageEnvelope))
		<-r.Context().Done()
	})
	mux.HandleFunc("/api/get_login_info", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"user_id":10001}}`))
	})
	mux.HandleFunc("/api/send_group_message", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = jsonx.Unmarshal(raw, &body)
		gotMethod <- "send_group_message"
		_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"message_seq":55}}`))
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()

	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "milky", Account: "10001"},
		BaseURL: srv.URL,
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
	ev, err := a.Decode(items[0])
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if ev.Kind != event.KindGroupMessage || ev.Chat.ID != "20002" || ev.Sender.ID != "30003" {
		t.Fatalf("event = %+v", ev)
	}
	if len(ev.Segments) != 3 || ev.Segments[2].Type != event.SegmentImage {
		t.Fatalf("segments = %+v", ev.Segments)
	}

	raw, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		Chat:    event.Chat{ID: "20002", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}}},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	receipt, err := a.Send(ctx, raw)
	if err != nil || receipt != "55" {
		t.Fatalf("Send = %q %v", receipt, err)
	}
	select {
	case method := <-gotMethod:
		if method != "send_group_message" {
			t.Fatalf("method = %q", method)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server did not receive send")
	}
}

func TestMilkyURLDerivation(t *testing.T) {
	a, err := New(Config{Account: identity.AccountRef{Tenant: "t", Platform: "milky", Account: "1"}, BaseURL: "https://example.com/", AccessToken: "tok"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := a.wsURL(); got != "wss://example.com/event?access_token=tok" {
		t.Fatalf("wsURL = %q", got)
	}
	if !strings.HasPrefix(a.wsURL(), "wss://") {
		t.Fatal("expected wss")
	}
}

// TestMilkyMessageIDsUniqueWithinSameSecond 回归 #201：同一秒内不同 message_seq 的
// message_receive 必须得到不同的事件 ID，旧实现仅用 event_type+time 会碰撞。
func TestMilkyMessageIDsUniqueWithinSameSecond(t *testing.T) {
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "milky", Account: "1"},
		BaseURL: "http://127.0.0.1:1",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	payloads := []string{
		`{"event_type":"message_receive","time":1700000000,"data":{"message_scene":"group","peer_id":20002,"message_seq":42,"sender_id":30003,"segments":[{"type":"text","data":{"text":"first"}}]}}`,
		`{"event_type":"message_receive","time":1700000000,"data":{"message_scene":"group","peer_id":20002,"message_seq":43,"sender_id":30003,"segments":[{"type":"text","data":{"text":"second"}}]}}`,
	}
	wantSeq := []string{"42", "43"}
	seen := make(map[string]string, len(payloads))
	for i, payload := range payloads {
		d, err := a.parseDelivery([]byte(payload))
		if err != nil {
			t.Fatalf("parseDelivery[%d]: %v", i, err)
		}
		ev, err := a.Decode(d)
		if err != nil {
			t.Fatalf("Decode[%d]: %v", i, err)
		}
		if ev.NativeID != wantSeq[i] {
			t.Fatalf("NativeID[%d] = %q, want %q", i, ev.NativeID, wantSeq[i])
		}
		if prev, ok := seen[ev.ID]; ok {
			t.Fatalf("event IDs collide for different message_seq: %q (seq %s and %s)", ev.ID, prev, ev.NativeID)
		}
		seen[ev.ID] = ev.NativeID
	}
	if len(seen) != len(payloads) {
		t.Fatalf("distinct event IDs = %d, want %d", len(seen), len(payloads))
	}
}

func TestMilkyMentionAllFaceAndMedia(t *testing.T) {
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "milky", Account: "1"},
		BaseURL: "http://127.0.0.1:1",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	payload := []byte(`{"event_type":"message_receive","time":1700000000,"data":{"message_scene":"group","peer_id":20002,"message_seq":43,"sender_id":30003,"segments":[{"type":"mention_all","data":{}},{"type":"face","data":{"face_id":"178"}},{"type":"record","data":{"resource_id":"r1"}},{"type":"video","data":{"resource_id":"v1"}}]}}`)
	ev, err := a.Decode(transport.Delivery{Receipt: "r", Raw: transport.RawEvent{Payload: payload}})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if len(ev.Segments) != 4 || ev.Segments[0].Type != event.SegmentMentionAll ||
		ev.Segments[1].Type != event.SegmentFace || ev.Segments[1].FaceID != "178" ||
		ev.Segments[2].Type != event.SegmentAudio || ev.Segments[3].Type != event.SegmentVideo {
		t.Fatalf("segments = %+v", ev.Segments)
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
		t.Fatalf("decode: %v", err)
	}
	if len(call.Params.Message) != 4 || call.Params.Message[0]["type"] != "mention_all" ||
		call.Params.Message[1]["type"] != "face" || call.Params.Message[2]["type"] != "record" || call.Params.Message[3]["type"] != "video" {
		t.Fatalf("message = %+v", call.Params.Message)
	}
}

func TestMilkyFileUploadAndReaction(t *testing.T) {
	var uploaded map[string]any
	var sent map[string]any
	var order []string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/upload_group_file", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = jsonx.Unmarshal(raw, &uploaded)
		order = append(order, "upload")
		_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{}}`))
	})
	mux.HandleFunc("/api/send_group_message", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = jsonx.Unmarshal(raw, &sent)
		order = append(order, "send")
		_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"message_seq":56}}`))
	})
	mux.HandleFunc("/api/send_group_message_reaction", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = jsonx.Unmarshal(raw, &sent)
		order = append(order, "react")
		_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "milky", Account: "1"},
		BaseURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	path := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(path, []byte("hello"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	raw, err := a.Encode(effect.Effect{
		Action: effect.ActionSend,
		Chat:   event.Chat{ID: "20002", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{
			{Type: event.SegmentText, Text: "hi"},
			{Type: event.SegmentFile, Name: "a.txt", Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(strconv.Quote(path))}},
		}},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if _, err := a.Send(context.Background(), raw); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if len(order) != 2 || order[0] != "upload" || order[1] != "send" {
		t.Fatalf("order = %+v", order)
	}
	if uploaded["file_name"] != "a.txt" || !strings.HasPrefix(uploaded["file_uri"].(string), "base64://") {
		t.Fatalf("uploaded = %+v", uploaded)
	}
	if sent["message"] == nil {
		t.Fatalf("sent = %+v", sent)
	}
	raw, err = a.Encode(effect.Effect{
		Action:  effect.ActionReact,
		Chat:    event.Chat{ID: "20002", IsGroup: true},
		Message: effect.Message{MessageID: "56", Segments: []event.Segment{{Type: event.SegmentText, Text: "👍"}}},
	})
	if err != nil {
		t.Fatalf("Encode react: %v", err)
	}
	if _, err := a.Send(context.Background(), raw); err != nil {
		t.Fatalf("Send react: %v", err)
	}
	if sent["reaction"] != "👍" || sent["reaction_type"] != "emoji" || sent["is_add"] != true {
		t.Fatalf("reaction = %+v", sent)
	}
}

func TestMilkyManagement(t *testing.T) {
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.Path)
		switch r.URL.Path {
		case "/api/get_group_info":
			_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"group_id":1,"group_name":"G","member_count":2}}`))
		case "/api/get_group_member_list":
			_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":[{"user_id":2,"nickname":"bob","role":"admin","join_time":1700000000}]}`))
		case "/api/get_user_profile":
			_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"nickname":"alice"}}`))
		case "/api/get_history_messages":
			_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"messages":[{"message_scene":"group","peer_id":1,"message_seq":9,"sender_id":2,"time":1700000000,"segments":[{"type":"text","data":{"text":"hi"}}]}]}}`))
		default:
			_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{}}`))
		}
	}))
	defer srv.Close()
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "milky", Account: "1"},
		BaseURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	gi, err := a.GetGroupInfo(ctx, "1")
	if err != nil || gi.Name != "G" || gi.MemberCount != 2 {
		t.Fatalf("group = %+v %v", gi, err)
	}
	members, err := a.GetGroupMemberList(ctx, "1")
	if err != nil || len(members) != 1 || members[0].Role != event.GroupRoleAdmin {
		t.Fatalf("members = %+v %v", members, err)
	}
	up, err := a.GetUserInfo(ctx, "2")
	if err != nil || up.DisplayName != "alice" {
		t.Fatalf("user = %+v %v", up, err)
	}
	history, err := a.GetHistory(ctx, "1", "", 10)
	if err != nil || len(history) != 1 || history[0].Segments[0].Text != "hi" {
		t.Fatalf("history = %+v %v", history, err)
	}
	if err := a.KickMember(ctx, "1", "2", true); err != nil {
		t.Fatalf("kick: %v", err)
	}
	if len(calls) < 5 {
		t.Fatalf("calls = %+v", calls)
	}
}

// TestNoticeReceiptsDistinguishOccurrences 回归 #273：同一秒内两次撤回（message_seq
// 不同）或不同成员变动必须得到不同 receipt；相同载荷重投仍得到相同 receipt。
func TestNoticeReceiptsDistinguishOccurrences(t *testing.T) {
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "milky", Account: "1"},
		BaseURL: "http://127.0.0.1:1",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	receipt := func(raw string) string {
		t.Helper()
		d, err := a.parseDelivery([]byte(raw))
		if err != nil {
			t.Fatalf("parseDelivery: %v", err)
		}
		return string(d.Receipt)
	}
	recall111 := `{"event_type":"message_recall","time":1700000000,"data":{"message_scene":"group","peer_id":20002,"message_seq":111}}`
	recall222 := `{"event_type":"message_recall","time":1700000000,"data":{"message_scene":"group","peer_id":20002,"message_seq":222}}`
	joinA := `{"event_type":"group_member_increase","time":1700000000,"data":{"group_id":20002,"user_id":30003,"operator_id":90001}}`
	joinB := `{"event_type":"group_member_increase","time":1700000000,"data":{"group_id":20002,"user_id":30004,"operator_id":90001}}`

	r1, r2 := receipt(recall111), receipt(recall222)
	if r1 == r2 {
		t.Fatalf("different recalls share receipt %q", r1)
	}
	if again := receipt(recall111); again != r1 {
		t.Fatalf("redelivered recall receipt = %q, want %q", again, r1)
	}
	if j1, j2 := receipt(joinA), receipt(joinB); j1 == j2 {
		t.Fatalf("different members share receipt %q", j1)
	}

	// 撤回事件本身也要有稳定的原生 ID，且不同 message_seq 不共用事件 ID。
	d, err := a.parseDelivery([]byte(recall111))
	if err != nil {
		t.Fatalf("parseDelivery: %v", err)
	}
	ev, err := a.Decode(d)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if ev.Kind != event.KindMessageDelete || ev.NativeID == "" {
		t.Fatalf("recall event = %+v", ev)
	}
	d2, err := a.parseDelivery([]byte(recall222))
	if err != nil {
		t.Fatalf("parseDelivery: %v", err)
	}
	ev2, err := a.Decode(d2)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if ev.ID == ev2.ID {
		t.Fatalf("different recalls share event ID %q", ev.ID)
	}
}
