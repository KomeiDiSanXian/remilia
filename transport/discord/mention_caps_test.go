package discord

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func connectReadyGatewayAdapter(t *testing.T, botID string) *Adapter {
	t.Helper()
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v9/gateway":
			_, _ = w.Write([]byte(`{"url":"ws` + strings.TrimPrefix(srv.URL, "http") + `/ws"}`))
		case strings.HasPrefix(r.URL.Path, "/ws"):
			conn, err := up.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			write := func(v any) bool {
				raw, _ := jsonx.Marshal(v)
				return conn.WriteMessage(websocket.TextMessage, raw) == nil
			}
			if !write(map[string]any{"op": 10, "d": map[string]any{"heartbeat_interval": 45000}}) {
				return
			}
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			if !write(map[string]any{"op": 0, "s": 1, "t": "READY", "d": map[string]any{
				"v": 9, "user": map[string]any{"id": botID, "username": "Remilia"},
				"session_id": "sess-1", "guilds": []any{}, "private_channels": []any{},
				"application": map[string]any{"id": "app-1"},
			}}) {
				return
			}
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "discord", Account: "1"},
		Token:      "tok",
		Mode:       "gateway",
		HTTPClient: mockDiscordClient(t, srv),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		_ = a.Close(closeCtx)
	})
	return a
}

func decodeDiscordWire(t *testing.T, a *Adapter, w wireEvent) event.Event {
	t.Helper()
	raw, err := jsonx.Marshal(w)
	if err != nil {
		t.Fatalf("marshal wire event: %v", err)
	}
	ev, err := a.Decode(transport.Delivery{Receipt: "discord:test", Raw: transport.RawEvent{Payload: raw}})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	return ev
}

func mentionMessage(content string, mentions ...*discordgo.User) wireEvent {
	return wireEvent{
		Type:       "message_create",
		ChannelID:  "c1",
		GuildID:    "g1",
		OccurredAt: time.Unix(1700000000, 0),
		Message: &discordgo.Message{
			ID:        "m1",
			ChannelID: "c1",
			GuildID:   "g1",
			Content:   content,
			Author:    &discordgo.User{ID: "u1", Username: "alice"},
			Mentions:  mentions,
		},
	}
}

// TestDiscordDecodeMentionCaps596 回归 #596：Discord Decode 必须设置
// MentionAware，按机器人 ID 标记 IsSelf/DirectedAtBot，并保留 Mentions 顺序。
func TestDiscordDecodeMentionCaps596(t *testing.T) {
	a := connectReadyGatewayAdapter(t, "bot-1")
	if got := a.currentSelfID(); got != "bot-1" {
		t.Fatalf("selfID after Connect READY = %q, want bot-1", got)
	}
	bot := &discordgo.User{ID: "bot-1", Username: "Remilia", Bot: true}
	u2 := &discordgo.User{ID: "u2", Username: "alice"}

	both := decodeDiscordWire(t, a, mentionMessage("<@bot-1> /mute <@u2> 15m", bot, u2))
	if !both.Caps.MentionAware || !both.Caps.DirectedAtBot {
		t.Fatalf("caps = %+v, want MentionAware + DirectedAtBot", both.Caps)
	}
	if len(both.Caps.Mentions) != 2 {
		t.Fatalf("mentions = %+v, want 2", both.Caps.Mentions)
	}
	if both.Caps.Mentions[0].ID != "bot-1" || !both.Caps.Mentions[0].IsSelf || !both.Caps.Mentions[0].IsBot ||
		both.Caps.Mentions[0].DisplayName != "Remilia" {
		t.Fatalf("self mention = %+v", both.Caps.Mentions[0])
	}
	if both.Caps.Mentions[1].ID != "u2" || both.Caps.Mentions[1].IsSelf ||
		both.Caps.Mentions[1].DisplayName != "alice" {
		t.Fatalf("target mention = %+v", both.Caps.Mentions[1])
	}

	onlyTarget := decodeDiscordWire(t, a, mentionMessage("hello <@u2>", u2))
	if !onlyTarget.Caps.MentionAware || onlyTarget.Caps.DirectedAtBot || len(onlyTarget.Caps.Mentions) != 1 ||
		onlyTarget.Caps.Mentions[0].IsSelf {
		t.Fatalf("only-target caps = %+v", onlyTarget.Caps)
	}

	none := decodeDiscordWire(t, a, mentionMessage("plain message"))
	if !none.Caps.MentionAware || none.Caps.DirectedAtBot || len(none.Caps.Mentions) != 0 {
		t.Fatalf("mention-less caps = %+v", none.Caps)
	}

	edited := mentionMessage("edited", bot)
	edited.Type = "message_update"
	edited.Message.EditedTimestamp = func() *time.Time { ts := time.Unix(1700000001, 0); return &ts }()
	editEv := decodeDiscordWire(t, a, edited)
	if !editEv.Caps.Edited || !editEv.Caps.MentionAware || !editEv.Caps.DirectedAtBot ||
		len(editEv.Caps.Mentions) != 1 || !editEv.Caps.Mentions[0].IsSelf {
		t.Fatalf("message_update caps = %+v", editEv.Caps)
	}

	// nil/duplicate mention 条目按顺序稳定处理：跳过 nil，保留重复项。
	dup := decodeDiscordWire(t, a, mentionMessage("dup", nil, u2, bot, u2))
	if len(dup.Caps.Mentions) != 3 || dup.Caps.Mentions[1].ID != "bot-1" || !dup.Caps.Mentions[1].IsSelf ||
		!dup.Caps.DirectedAtBot {
		t.Fatalf("nil/duplicate mentions = %+v", dup.Caps)
	}

	// self ID 未知时保持 mention-aware 且不误标 IsSelf/DirectedAtBot。
	unknown := newAdapter(t)
	unknownEv := decodeDiscordWire(t, unknown, mentionMessage("<@bot-1>", bot, u2))
	if !unknownEv.Caps.MentionAware || unknownEv.Caps.DirectedAtBot ||
		len(unknownEv.Caps.Mentions) != 2 || unknownEv.Caps.Mentions[0].IsSelf {
		t.Fatalf("unknown self caps = %+v", unknownEv.Caps)
	}

	// interactions 模式可通过 BotUserID 配置提供 self ID；交互事件本身不 mislabel。
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("key: %v", err)
	}
	interactions, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "discord", Account: "1"},
		Token:      "tok",
		Mode:       "interactions",
		ListenAddr: "127.0.0.1:0",
		PublicKey:  hex.EncodeToString(pub),
		BotUserID:  "bot-i",
	})
	if err != nil {
		t.Fatalf("New interactions: %v", err)
	}
	interactionsEv := decodeDiscordWire(t, interactions, mentionMessage("hi", &discordgo.User{ID: "bot-i", Username: "Remilia"}, u2))
	if !interactionsEv.Caps.MentionAware || !interactionsEv.Caps.DirectedAtBot ||
		len(interactionsEv.Caps.Mentions) != 2 || !interactionsEv.Caps.Mentions[0].IsSelf {
		t.Fatalf("interactions mention caps = %+v", interactionsEv.Caps)
	}
	inter := decodeDiscordWire(t, interactions, wireEvent{
		Type:       "interaction_create",
		ChannelID:  "c1",
		GuildID:    "g1",
		OccurredAt: time.Unix(1700000000, 0),
		Interaction: &discordgo.Interaction{
			ID: "i1", Type: discordgo.InteractionApplicationCommand, Token: "itok",
			ChannelID: "c1", GuildID: "g1",
			Member: &discordgo.Member{User: &discordgo.User{ID: "u1", Username: "alice"}},
			Data:   discordgo.ApplicationCommandInteractionData{Name: "ping"},
		},
	})
	if inter.Caps.MentionAware || inter.Caps.DirectedAtBot || len(inter.Caps.Mentions) != 0 {
		t.Fatalf("interaction caps should stay mention-free: %+v", inter.Caps)
	}
}

// TestDiscordMentionSelfIDRefreshAndApplicationID596 覆盖 reconnect/READY
// 身份刷新、applicationID(/users/@me) 学习与并发 Decode 的竞态安全。
func TestDiscordMentionSelfIDRefreshAndApplicationID596(t *testing.T) {
	a := newAdapter(t)
	a.setSelfID("bot-1")
	bot1 := &discordgo.User{ID: "bot-1", Username: "Remilia", Bot: true}
	bot2 := &discordgo.User{ID: "bot-2", Username: "RemiliaNew", Bot: true}
	u2 := &discordgo.User{ID: "u2", Username: "alice"}

	ev := decodeDiscordWire(t, a, mentionMessage("hi", bot1, u2))
	if !ev.Caps.DirectedAtBot || !ev.Caps.Mentions[0].IsSelf {
		t.Fatalf("initial caps = %+v", ev.Caps)
	}
	a.onReady(nil, &discordgo.Ready{User: bot2})
	if got := a.currentSelfID(); got != "bot-2" {
		t.Fatalf("selfID after READY = %q, want bot-2", got)
	}
	ev = decodeDiscordWire(t, a, mentionMessage("hi", bot1, u2))
	if ev.Caps.DirectedAtBot || ev.Caps.Mentions[0].IsSelf {
		t.Fatalf("stale bot-1 still self: %+v", ev.Caps)
	}
	ev = decodeDiscordWire(t, a, mentionMessage("hi", bot1, bot2))
	if !ev.Caps.DirectedAtBot || ev.Caps.Mentions[0].IsSelf || !ev.Caps.Mentions[1].IsSelf {
		t.Fatalf("refreshed bot-2 caps = %+v", ev.Caps)
	}
	a.onReady(nil, nil)
	if got := a.currentSelfID(); got != "bot-2" {
		t.Fatalf("nil READY changed selfID: %q", got)
	}

	// applicationID 通过 /users/@me 学习 self ID（应用 ID 即机器人用户 ID）。
	mock := &discordRESTMock{}
	withSession, _ := newMockSessionAdapter(t, mock)
	if _, err := withSession.applicationID(withSession.session); err != nil {
		t.Fatalf("applicationID: %v", err)
	}
	learned := decodeDiscordWire(t, withSession, mentionMessage("hi", &discordgo.User{ID: "app-1", Username: "bot"}, u2))
	if !learned.Caps.DirectedAtBot || !learned.Caps.MentionAware || !learned.Caps.Mentions[0].IsSelf {
		t.Fatalf("applicationID self learning failed: %+v", learned.Caps)
	}

	// 并发 Decode 与同 ID READY 刷新在 -race 下安全且结果稳定。
	concurrent := newAdapter(t)
	concurrent.setSelfID("bot-1")
	var wg sync.WaitGroup
	errs := make(chan string, 32)
	for range 16 {
		wg.Go(func() {
			ev := decodeDiscordWire(t, concurrent, mentionMessage("hi", bot1, u2))
			if !ev.Caps.MentionAware || !ev.Caps.DirectedAtBot || len(ev.Caps.Mentions) != 2 ||
				!ev.Caps.Mentions[0].IsSelf {
				errs <- "unexpected concurrent mention caps"
			}
			concurrent.onReady(nil, &discordgo.Ready{User: bot1})
		})
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatal(msg)
	}
}

// TestDiscordCanceledConnectLeavesNoSelfID596 验证取消 Connect 后不会残留
// 从半途会话学到的 self ID（配置未提供时）。
func TestDiscordCanceledConnectLeavesNoSelfID596(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v9/gateway" {
			select {
			case <-entered:
			default:
				close(entered)
			}
			<-release
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"unavailable"}`))
	}))
	t.Cleanup(srv.Close)
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "discord", Account: "1"},
		Token:      "tok",
		Mode:       "gateway",
		HTTPClient: mockDiscordClient(t, srv),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Connect(ctx) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Connect did not reach gateway endpoint")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("canceled Connect should return error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Connect did not honor cancellation")
	}
	if got := a.currentSelfID(); got != "" {
		t.Fatalf("selfID after canceled Connect = %q, want empty", got)
	}
	close(release)
}
