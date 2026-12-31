package qq

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// TestDecodeNonMessageEventSenderIdentity 覆盖 #266：非消息事件的身份只存在于
// 官方顶层字段 member_openid/openid/op_member_openid，必须落到 sender/chat，
// 不能退化成空 sender 或 qq/<type> 合成会话。
func TestDecodeNonMessageEventSenderIdentity(t *testing.T) {
	cases := []struct {
		name       string
		eventType  string
		payload    string
		wantKind   event.Kind
		wantSender string
		wantChat   string
		wantGroup  bool
		wantDM     bool
	}{
		{
			name:       "GroupMemberAdd",
			eventType:  "GROUP_MEMBER_ADD",
			payload:    `{"group_openid":"g1","member_openid":"u1","timestamp":1700000000}`,
			wantKind:   event.KindMemberJoin,
			wantSender: "u1",
			wantChat:   "g1",
			wantGroup:  true,
		},
		{
			name:       "GroupMemberAddOfficialOpMember",
			eventType:  "GROUP_MEMBER_ADD",
			payload:    `{"group_openid":"g1","op_member_openid":"u1","timestamp":1700000000}`,
			wantKind:   event.KindMemberJoin,
			wantSender: "u1",
			wantChat:   "g1",
			wantGroup:  true,
		},
		{
			name:       "GroupMemberRemove",
			eventType:  "GROUP_MEMBER_REMOVE",
			payload:    `{"group_openid":"g1","member_openid":"u1","op_member_openid":"admin-1","timestamp":1700000000}`,
			wantKind:   event.KindMemberLeave,
			wantSender: "u1",
			wantChat:   "g1",
			wantGroup:  true,
		},
		{
			name:       "GroupAddRobot",
			eventType:  "GROUP_ADD_ROBOT",
			payload:    `{"group_openid":"g1","op_member_openid":"u1","timestamp":1700000000}`,
			wantKind:   event.KindBotAdded,
			wantSender: "u1",
			wantChat:   "g1",
			wantGroup:  true,
		},
		{
			name:       "GroupDelRobot",
			eventType:  "GROUP_DEL_ROBOT",
			payload:    `{"group_openid":"g1","op_member_openid":"u1","timestamp":1700000000}`,
			wantKind:   event.KindBotRemoved,
			wantSender: "u1",
			wantChat:   "g1",
			wantGroup:  true,
		},
		{
			name:       "GroupJoinRequest",
			eventType:  "GROUP_JOIN_REQUEST",
			payload:    `{"group_openid":"g1","member_openid":"u1","op_member_openid":"admin-1","timestamp":1700000000}`,
			wantKind:   event.KindRequest,
			wantSender: "u1",
			wantChat:   "g1",
			wantGroup:  true,
		},
		{
			name:       "FriendAdd",
			eventType:  "FRIEND_ADD",
			payload:    `{"openid":"u4","timestamp":1700000000}`,
			wantKind:   event.KindFriendAdded,
			wantSender: "u4",
			wantChat:   "u4",
			wantDM:     true,
		},
		{
			name:       "FriendDel",
			eventType:  "FRIEND_DEL",
			payload:    `{"openid":"u4","timestamp":1700000000}`,
			wantKind:   event.KindFriendRemoved,
			wantSender: "u4",
			wantChat:   "u4",
			wantDM:     true,
		},
		{
			name:       "C2CMsgReject",
			eventType:  "C2C_MSG_REJECT",
			payload:    `{"openid":"u5","timestamp":1700000000}`,
			wantKind:   event.KindMsgPermission,
			wantSender: "u5",
			wantChat:   "u5",
			wantDM:     true,
		},
		{
			name:       "GroupMsgReject",
			eventType:  "GROUP_MSG_REJECT",
			payload:    `{"group_openid":"g1","op_member_openid":"u6","timestamp":1700000000}`,
			wantKind:   event.KindMsgPermission,
			wantSender: "u6",
			wantChat:   "g1",
			wantGroup:  true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, ev := decodeEnvelope(t, parityQQAdapter(), envelope{
				Op: 0,
				ID: "evt-" + c.name,
				T:  c.eventType,
				D:  jsonx.RawMessage(c.payload),
			})
			if ev.Kind != c.wantKind {
				t.Fatalf("kind = %s, want %s", ev.Kind, c.wantKind)
			}
			if ev.Sender.ID != c.wantSender {
				t.Fatalf("sender = %q, want %q", ev.Sender.ID, c.wantSender)
			}
			if ev.Chat.ID != c.wantChat {
				t.Fatalf("chat = %q, want %q", ev.Chat.ID, c.wantChat)
			}
			if ev.Chat.IsGroup != c.wantGroup || ev.Chat.IsDM != c.wantDM {
				t.Fatalf("chat flags = group:%v dm:%v, want group:%v dm:%v", ev.Chat.IsGroup, ev.Chat.IsDM, c.wantGroup, c.wantDM)
			}
			if ev.ID != "qq:evt-"+c.name {
				t.Fatalf("event id = %q, want qq:evt-%s", ev.ID, c.name)
			}
		})
	}
}

// TestParseDeliveryIdlessEventReceiptStable 覆盖 #266：没有内层 d.id 的事件
// 必须用外层 envelope id 生成稳定 receipt；QQ 在 503 或丢失 ACK 后会重试，
// 同一条重试不能被当成新事件。
func TestParseDeliveryIdlessEventReceiptStable(t *testing.T) {
	a := parityQQAdapter()
	env := envelope{
		Op: 0,
		ID: "evt-idless-1",
		T:  "GROUP_MEMBER_ADD",
		D:  jsonx.RawMessage(`{"group_openid":"g1","member_openid":"u1","timestamp":1700000000}`),
	}
	first, err := a.parseDelivery(env)
	if err != nil {
		t.Fatalf("first parseDelivery: %v", err)
	}
	second, err := a.parseDelivery(env)
	if err != nil {
		t.Fatalf("second parseDelivery: %v", err)
	}
	if first.Receipt == "" || first.Receipt != second.Receipt {
		t.Fatalf("receipts differ: %q vs %q", first.Receipt, second.Receipt)
	}

	// 外层 id 不同的事件必须保持不同 receipt，不能被稳定化误合并。
	env.ID = "evt-idless-2"
	other, err := a.parseDelivery(env)
	if err != nil {
		t.Fatalf("other parseDelivery: %v", err)
	}
	if other.Receipt == first.Receipt {
		t.Fatalf("different envelope ids share receipt %q", first.Receipt)
	}

	// 连外层 id 都没有时仍要用 payload 摘要保持稳定，不能退回时间戳。
	env.ID = ""
	third, err := a.parseDelivery(env)
	if err != nil {
		t.Fatalf("third parseDelivery: %v", err)
	}
	fourth, err := a.parseDelivery(env)
	if err != nil {
		t.Fatalf("fourth parseDelivery: %v", err)
	}
	if third.Receipt == "" || third.Receipt != fourth.Receipt {
		t.Fatalf("payload fallback receipts differ: %q vs %q", third.Receipt, fourth.Receipt)
	}
}

// TestMentionSegmentResolvesModerationTarget 覆盖 #268：QQ 的 @ 目标只存在于
// 正文，必须解析成 mention 段并填充 Caps.Mentions，供 moderation 的 targetOf
// 解析 `/mute @user 15m`。
func TestMentionSegmentResolvesModerationTarget(t *testing.T) {
	payload := `{"id":"msg-mention","content":"\u003c@!bot-openid\u003e /mute \u003c@!u2\u003e 15m",` +
		`"timestamp":"2023-11-15T06:13:20Z","group_openid":"g1",` +
		`"author":{"member_openid":"admin","member_nickname":"admin","member_role":"admin"}}`
	_, ev := decodeEnvelope(t, parityQQAdapter(), envelope{
		Op: 0,
		ID: "evt-mention",
		T:  "GROUP_AT_MESSAGE_CREATE",
		D:  jsonx.RawMessage(payload),
	})
	if !ev.Caps.MentionAware {
		t.Fatal("caps.mention_aware = false, want true")
	}
	if !ev.Caps.DirectedAtBot {
		t.Fatal("caps.directed_at_bot = false, want true for GROUP_AT_MESSAGE_CREATE")
	}
	if len(ev.Caps.Mentions) != 2 {
		t.Fatalf("mentions = %+v, want bot + u2", ev.Caps.Mentions)
	}
	if ev.Caps.Mentions[0].ID != "bot-openid" || !ev.Caps.Mentions[0].IsSelf {
		t.Fatalf("self mention = %+v", ev.Caps.Mentions[0])
	}
	if ev.Caps.Mentions[1].ID != "u2" || ev.Caps.Mentions[1].IsSelf {
		t.Fatalf("target mention = %+v", ev.Caps.Mentions[1])
	}

	// 目标身份必须保留在 mention 段里，不能只从文本里剥掉。
	var targetSegment bool
	for _, seg := range ev.Segments {
		if seg.Type == event.SegmentMention && seg.UserID == "u2" {
			targetSegment = true
		}
	}
	if !targetSegment {
		t.Fatalf("mention segment for u2 missing: %+v", ev.Segments)
	}
	if strings.Contains(event.Content(ev), "<@") {
		t.Fatalf("text content still carries mention token: %q", event.Content(ev))
	}
	// 命令正文只保留非 mention 文本，15m 必须是第一个位置参数。
	inv, ok := command.Parse(event.Content(ev), "/")
	if !ok || inv.Name != "mute" {
		t.Fatalf("parse %q = %+v %v", event.Content(ev), inv, ok)
	}
	if len(inv.Args) != 1 || inv.Args[0] != "15m" {
		t.Fatalf("args = %+v, want [15m]", inv.Args)
	}
}

// TestQQSeqCacheBounded 覆盖 #275：passive 回复序号缓存必须按被动回复窗口
// 过期，并带有硬上限，不能为每条回复消息永久保留一个 slot。
func TestQQSeqCacheBounded(t *testing.T) {
	a, err := New(Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:     "app",
		AppSecret: "secret",
		Mode:      "ws",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// 注入短 TTL，验证过期条目在下一次分配时被惰性清理。
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	if got := a.nextSeq("msg-1"); got != 1 {
		t.Fatalf("first seq = %d, want 1", got)
	}
	if got := a.nextSeq("msg-1"); got != 2 {
		t.Fatalf("second seq = %d, want 2", got)
	}
	now = now.Add(passiveTTL + time.Second)
	if got := a.nextSeq("msg-2"); got != 1 {
		t.Fatalf("new message seq = %d, want 1", got)
	}
	if got := a.SeqCacheSize(); got != 1 {
		t.Fatalf("seq cache size = %d, want 1 after passive window", got)
	}

	// 缓存达到上限时必须淘汰最旧条目，而不是继续增长。
	b, err := New(Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:     "app",
		AppSecret: "secret",
		Mode:      "ws",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	evictNow := now.Add(2 * passiveTTL)
	b.now = func() time.Time { return evictNow }
	for i := range maxSeqEntries {
		b.nextSeq(fmt.Sprintf("old-%d", i))
		evictNow = evictNow.Add(time.Millisecond)
	}
	b.nextSeq("overflow")
	if got := b.SeqCacheSize(); got != maxSeqEntries {
		t.Fatalf("seq cache size = %d, want %d", got, maxSeqEntries)
	}
	if got := b.nextSeq("old-0"); got != 1 {
		t.Fatalf("evicted oldest seq restarted at %d, want 1", got)
	}
	if got := b.nextSeq("overflow"); got != 2 {
		t.Fatalf("new entry seq = %d, want 2", got)
	}
	if got := b.SeqCacheSize(); got > maxSeqEntries {
		t.Fatalf("seq cache size = %d, want <= %d", got, maxSeqEntries)
	}
}

func newGatewayAdapter(t *testing.T, srvURL string) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:     "app",
		AppSecret: "secret",
		Mode:      "ws",
		BaseURL:   srvURL,
		TokenURL:  srvURL + "/app/getAppAccessToken",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

// TestWSConnectFailsWhenGatewayUnavailable 覆盖 #267：gateway 返回 500 时
// Connect 不能再返回 nil，必须暴露错误和健康状态，让 readiness 可以失败。
func TestWSConnectFailsWhenGatewayUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getAppAccessToken"):
			_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"7200"}`))
		case strings.HasSuffix(r.URL.Path, "/gateway"):
			http.Error(w, "gateway down", http.StatusInternalServerError)
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()
	a := newGatewayAdapter(t, srv.URL)

	err := a.Connect(context.Background())
	if err == nil {
		t.Fatal("Connect = nil, want gateway error")
	}
	if !strings.Contains(err.Error(), "500") {
		t.Fatalf("Connect error = %v, want status 500", err)
	}
	if a.GatewayHealthy() {
		t.Fatal("GatewayHealthy = true after gateway failure")
	}
	if a.LastGatewayError() == nil {
		t.Fatal("LastGatewayError = nil after gateway failure")
	}
	if a.LastGatewayErrorAt().IsZero() {
		t.Fatal("LastGatewayErrorAt is zero after gateway failure")
	}
	// 失败后必须清理 ws 状态，Close 不能挂起。
	if err := a.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestWSConnectFailsOnInvalidIntents 覆盖 #267：gateway 因 intents 非法以
// 4014 关闭连接时，Connect 必须返回错误而不是伪装成已连接。
func TestWSConnectFailsOnInvalidIntents(t *testing.T) {
	var srv *httptest.Server
	identifyCh := make(chan wsAuthFrame, 1)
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
		raw, _ := jsonx.Marshal(map[string]any{"op": 10, "d": map[string]any{"heartbeat_interval": 30000}})
		if err := conn.WriteMessage(websocket.TextMessage, raw); err != nil {
			return
		}
		_, raw, err = conn.ReadMessage()
		if err != nil {
			return
		}
		var auth wsAuthFrame
		if err := jsonx.Unmarshal(raw, &auth); err != nil {
			return
		}
		select {
		case identifyCh <- auth:
		default:
		}
		_ = conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(4014, "invalid intents"), time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC))
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()
	a := newGatewayAdapter(t, srv.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := a.Connect(ctx)
	if err == nil {
		t.Fatal("Connect = nil, want 4014 error")
	}
	if !strings.Contains(err.Error(), "4014") {
		t.Fatalf("Connect error = %v, want close code 4014", err)
	}
	// #877：缺少 INTERACTION 权限时 4014 必须给出可操作提示，而非静默成功。
	if !strings.Contains(err.Error(), "qq.intents") || !strings.Contains(err.Error(), "1<<26") {
		t.Fatalf("4014 error = %v, want actionable qq.intents/1<<26 guidance", err)
	}
	if a.GatewayHealthy() {
		t.Fatal("GatewayHealthy = true after 4014")
	}
	if a.LastGatewayError() == nil {
		t.Fatal("LastGatewayError = nil after 4014")
	}
	select {
	case auth := <-identifyCh:
		if auth.Op != 2 || auth.D.Intents != defaultIntents {
			t.Fatalf("identify = %+v, want op2 with default intents", auth)
		}
	default:
		t.Fatal("server did not receive Identify frame")
	}
	if err := a.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
