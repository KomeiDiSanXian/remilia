package discord

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type rewriteTransport struct {
	base *url.URL
	rt   http.RoundTripper
}

func (t *rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = t.base.Scheme
	clone.URL.Host = t.base.Host
	clone.Host = t.base.Host
	return t.rt.RoundTrip(clone)
}

func mockDiscordClient(t *testing.T, srv *httptest.Server) *http.Client {
	t.Helper()
	base, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	return &http.Client{Transport: &rewriteTransport{base: base, rt: http.DefaultTransport}}
}

type recordedRequest struct {
	Method string
	Path   string
	Body   string
}

type discordRESTMock struct {
	mu       sync.Mutex
	requests []recordedRequest
}

func (m *discordRESTMock) snapshot() []recordedRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]recordedRequest(nil), m.requests...)
}

func (m *discordRESTMock) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		m.mu.Lock()
		m.requests = append(m.requests, recordedRequest{Method: r.Method, Path: r.URL.Path, Body: string(raw)})
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path
		write := func(body string) { _, _ = io.WriteString(w, body) }
		switch {
		case r.Method == http.MethodGet && p == "/api/v9/users/@me":
			write(`{"id":"app-1","username":"bot"}`)
		case r.Method == http.MethodGet && p == "/api/v9/users/@me/guilds":
			write(`[{"id":"g1","name":"Guild One"},{"id":"g2","name":"Guild Two"}]`)
		case r.Method == http.MethodGet && p == "/api/v9/users/u1":
			write(`{"id":"u1","username":"alice","avatar":"a_123"}`)
		case r.Method == http.MethodPost && p == "/api/v9/users/@me/channels":
			write(`{"id":"dm1","type":1}`)
		case r.Method == http.MethodGet && p == "/api/v9/guilds/g1":
			write(`{"id":"g1","name":"Guild One","owner_id":"u1","member_count":3,"description":"desc"}`)
		case r.Method == http.MethodGet && p == "/api/v9/guilds/g1/members":
			write(`[{"user":{"id":"u1","username":"alice"},"nick":"Al","joined_at":"2023-11-14T22:13:20Z"},{"user":{"id":"u2","username":"bob"}}]`)
		case r.Method == http.MethodGet && p == "/api/v9/guilds/g1/members/u1":
			write(`{"user":{"id":"u2","username":"bob"},"nick":"Bob","joined_at":"2023-11-14T22:13:20Z"}`)
		case strings.HasPrefix(p, "/api/v9/guilds/g1/bans/"):
			w.WriteHeader(http.StatusNoContent)
		case strings.HasPrefix(p, "/api/v9/guilds/g1/members/"):
			if r.Method == http.MethodDelete {
				w.WriteHeader(http.StatusNoContent)
			} else {
				write(`{"user":{"id":"u2","username":"bob"},"roles":[]}`)
			}
		case r.Method == http.MethodPost && p == "/api/v9/channels/c1/messages":
			if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
				write(`{"id":"sent-file","channel_id":"c1"}`)
			} else {
				write(`{"id":"sent-1","channel_id":"c1"}`)
			}
		case r.Method == http.MethodPost && p == "/api/v9/channels/dm1/messages":
			write(`{"id":"sent-dm","channel_id":"dm1"}`)
		case r.Method == http.MethodPatch && p == "/api/v9/channels/c1/messages/m1":
			write(`{"id":"m1","channel_id":"c1"}`)
		case r.Method == http.MethodDelete && p == "/api/v9/channels/c1/messages/m1":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && p == "/api/v9/channels/c1/messages/m1":
			write(`{"id":"m1","channel_id":"c1","guild_id":"g1","content":"history","author":{"id":"u1","username":"alice"}}`)
		case r.Method == http.MethodGet && p == "/api/v9/channels/c1/messages":
			write(`[{"id":"m1","channel_id":"c1","guild_id":"g1","content":"history","author":{"id":"u1","username":"alice"}}]`)
		case strings.HasPrefix(p, "/api/v9/channels/c1/messages/m1/reactions/"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && p == "/api/v9/channels/c1/typing":
			w.WriteHeader(http.StatusNoContent)
		case strings.HasPrefix(p, "/api/v9/webhooks/app-1/itok"):
			write(`{"id":"follow-1","channel_id":"c1"}`)
		default:
			t.Errorf("unexpected Discord REST request %s %s body=%s", r.Method, p, raw)
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

func newMockSessionAdapter(t *testing.T, mock *discordRESTMock) (*Adapter, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(mock.handler(t))
	t.Cleanup(srv.Close)
	a := newAdapter(t)
	s, err := discordgo.New("Bot tok")
	if err != nil {
		t.Fatalf("discordgo.New: %v", err)
	}
	s.Client = mockDiscordClient(t, srv)
	a.session = s
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	return a, srv
}

func TestDiscordSendAndManagementWithMockREST(t *testing.T) {
	mock := &discordRESTMock{}
	a, _ := newMockSessionAdapter(t, mock)
	ctx := context.Background()

	t.Run("SendMethods", func(t *testing.T) {
		send := func(e effect.Effect) (transport.Receipt, error) {
			raw, err := a.Encode(e)
			if err != nil {
				t.Fatalf("Encode: %v", err)
			}
			return a.Send(ctx, raw)
		}
		if receipt, err := send(effect.Effect{
			Action:  effect.ActionSend,
			Chat:    event.Chat{ID: "c1"},
			Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}}},
		}); err != nil || receipt != "sent-1" {
			t.Fatalf("send = %q %v", receipt, err)
		}

		local := filepath.Join(t.TempDir(), "a.txt")
		if err := os.WriteFile(local, []byte("content"), 0o600); err != nil {
			t.Fatalf("write temp: %v", err)
		}
		if receipt, err := send(effect.Effect{
			Action: effect.ActionSend,
			Chat:   event.Chat{ID: "c1"},
			Message: effect.Message{Segments: []event.Segment{{
				Type:  event.SegmentFile,
				Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(strconv.Quote(local))},
			}}},
		}); err != nil || receipt != "sent-file" {
			t.Fatalf("send_file = %q %v", receipt, err)
		}

		a.putTicket("receipt-follow", "itok")
		if receipt, err := send(effect.Effect{
			Action:  effect.ActionSend,
			ReplyTo: "receipt-follow",
			Chat:    event.Chat{ID: "c1"},
			Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "follow"}}},
		}); err != nil || receipt != "follow-1" {
			t.Fatalf("followup = %q %v", receipt, err)
		}

		if _, err := send(effect.Effect{
			Action:  effect.ActionEdit,
			Chat:    event.Chat{ID: "c1"},
			Message: effect.Message{MessageID: "m1", Segments: []event.Segment{{Type: event.SegmentText, Text: "edit"}}},
		}); err != nil {
			t.Fatalf("edit: %v", err)
		}
		if _, err := send(effect.Effect{
			Action:  effect.ActionDelete,
			Chat:    event.Chat{ID: "c1"},
			Message: effect.Message{MessageID: "m1"},
		}); err != nil {
			t.Fatalf("delete: %v", err)
		}
		if _, err := send(effect.Effect{
			Action:  effect.ActionReact,
			Chat:    event.Chat{ID: "c1"},
			Message: effect.Message{MessageID: "m1", Segments: []event.Segment{{Type: event.SegmentText, Text: "👍"}}},
		}); err != nil {
			t.Fatalf("react: %v", err)
		}
		if _, err := send(effect.Effect{
			Action:  effect.ActionReact,
			Chat:    event.Chat{ID: "c1"},
			Message: effect.Message{MessageID: "m1", ReactionRemove: true, Segments: []event.Segment{{Type: event.SegmentText, Text: "👍"}}},
		}); err != nil {
			t.Fatalf("unreact: %v", err)
		}
		if _, err := send(effect.Effect{
			Action:  effect.ActionMute,
			Chat:    event.Chat{ID: "c1", ParentID: "g1"},
			Target:  "u2",
			Message: effect.Message{Duration: time.Minute},
		}); err != nil {
			t.Fatalf("timeout: %v", err)
		}
		if _, err := send(effect.Effect{
			Action: effect.ActionKick,
			Chat:   event.Chat{ID: "c1", ParentID: "g1"},
			Target: "u2",
		}); err != nil {
			t.Fatalf("kick: %v", err)
		}
		if _, err := send(effect.Effect{
			Action:  effect.ActionKick,
			Chat:    event.Chat{ID: "c1", ParentID: "g1"},
			Target:  "u2",
			Message: effect.Message{Ban: true},
		}); err != nil {
			t.Fatalf("ban: %v", err)
		}
		if _, err := a.Send(ctx, transport.RawCommand{Payload: []byte(`{"method":"bogus","params":{},"message":{}}`)}); !errors.Is(err, transport.ErrNotSupported) {
			t.Fatalf("unsupported Send method err = %v, want ErrNotSupported", err)
		}
	})

	t.Run("Management", func(t *testing.T) {
		if err := a.KickMember(ctx, "g1", "u2", false); err != nil {
			t.Fatalf("KickMember: %v", err)
		}
		if err := a.KickMember(ctx, "g1", "u2", true); err != nil {
			t.Fatalf("KickMember ban: %v", err)
		}
		if err := a.BanMember(ctx, "g1", "u2", 0); err != nil {
			t.Fatalf("BanMember clear: %v", err)
		}
		if err := a.BanMember(ctx, "g1", "u2", time.Minute); err != nil {
			t.Fatalf("BanMember: %v", err)
		}
		if err := a.SetAdmin(ctx, "g1", "u2", true); !errors.Is(err, transport.ErrNotSupported) {
			t.Fatalf("SetAdmin err = %v", err)
		}
		if err := a.MuteAll(ctx, "g1", true); !errors.Is(err, transport.ErrNotSupported) {
			t.Fatalf("MuteAll err = %v", err)
		}
		if err := a.DeleteMemberMessage(ctx, "c1", "m1"); err != nil {
			t.Fatalf("DeleteMemberMessage: %v", err)
		}
		info, err := a.GetGroupInfo(ctx, "g1")
		if err != nil || info.ID != "g1" || info.Name != "Guild One" || info.MemberCount != 3 || info.Description != "desc" {
			t.Fatalf("GetGroupInfo = %+v %v", info, err)
		}
		members, err := a.GetGroupMemberList(ctx, "g1")
		if err != nil || len(members) != 2 || members[0].Role != event.GroupRoleOwner ||
			members[1].UserID != "u2" || members[1].DisplayName != "bob" {
			t.Fatalf("GetGroupMemberList = %+v %v", members, err)
		}
		member, err := a.GetGroupMember(ctx, "g1", "u1")
		if err != nil || member.UserID != "u2" || member.DisplayName != "Bob" {
			t.Fatalf("GetGroupMember = %+v %v", member, err)
		}
		groups, err := a.GetJoinedGroups(ctx)
		if err != nil || len(groups) != 2 || groups[0].ID != "g1" {
			t.Fatalf("GetJoinedGroups = %+v %v", groups, err)
		}
		user, err := a.GetUserInfo(ctx, "u1")
		if err != nil || user.ID != "u1" || user.DisplayName != "alice" ||
			!strings.HasSuffix(user.AvatarURL, "/a_123.gif?size=1024") {
			t.Fatalf("GetUserInfo = %+v %v", user, err)
		}
		avatar, err := a.GetUserAvatarURL(ctx, "u1")
		if err != nil || avatar != user.AvatarURL {
			t.Fatalf("GetUserAvatarURL = %q %v", avatar, err)
		}
		if err := a.NotifyUser(ctx, "u1", effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "dm"}}}); err != nil {
			t.Fatalf("NotifyUser: %v", err)
		}
		if err := a.NotifyGroup(ctx, "c1", effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "group"}}}); err != nil {
			t.Fatalf("NotifyGroup: %v", err)
		}
		if err := a.SendTyping(ctx, "c1"); err != nil {
			t.Fatalf("SendTyping: %v", err)
		}
		msg, err := a.GetMessage(ctx, "c1", "m1")
		if err != nil || msg.Chat.ID != "c1" || len(msg.Segments) != 1 || msg.Segments[0].Text != "history" {
			t.Fatalf("GetMessage = %+v %v", msg, err)
		}
		history, err := a.GetHistory(ctx, "c1", "", 0)
		if err != nil || len(history) != 1 || history[0].NativeID != "m1" {
			t.Fatalf("GetHistory = %+v %v", history, err)
		}
	})

	t.Run("OfflineReturnsNotConnected", func(t *testing.T) {
		offline := newAdapter(t)
		if err := offline.KickMember(ctx, "g1", "u1", false); err == nil {
			t.Fatal("offline KickMember should fail")
		}
		if _, err := offline.GetGroupInfo(ctx, "g1"); err == nil {
			t.Fatal("offline GetGroupInfo should fail")
		}
		if _, err := offline.GetMessage(ctx, "c1", "m1"); err == nil {
			t.Fatal("offline GetMessage should fail")
		}
	})

	requests := mock.snapshot()
	if len(requests) == 0 {
		t.Fatal("no REST requests recorded")
	}
}

func TestDiscordInteractionsNegativeBranches(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("key: %v", err)
	}
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "discord", Account: "1"},
		Token:      "tok",
		Mode:       "interactions",
		ListenAddr: "127.0.0.1:0",
		PublicKey:  hex.EncodeToString(pub),
		Now:        func() time.Time { return time.Unix(1700000000, 0) },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	do := func(req *http.Request) int {
		rec := httptest.NewRecorder()
		a.handleInteraction(rec, req)
		return rec.Code
	}
	if code := do(httptest.NewRequest(http.MethodGet, "/discord/interactions", nil)); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want 405", code)
	}
	oversized := httptest.NewRequest(http.MethodPost, "/discord/interactions", strings.NewReader(strings.Repeat("x", maxInteractionBody+1)))
	oversized.Header.Set("X-Signature-Timestamp", "1700000000")
	oversized.Header.Set("X-Signature-Ed25519", hex.EncodeToString(make([]byte, ed25519.SignatureSize)))
	if code := do(oversized); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d, want 413", code)
	}

	body := `{"id":"i1","type":2,"channel_id":"c1","data":{"name":"ping"}}`
	badSig := httptest.NewRequest(http.MethodPost, "/discord/interactions", strings.NewReader(body))
	badSig.Header.Set("X-Signature-Ed25519", "zz")
	if code := do(badSig); code != http.StatusUnauthorized {
		t.Fatalf("bad signature hex status = %d, want 401", code)
	}
	noTS := httptest.NewRequest(http.MethodPost, "/discord/interactions", strings.NewReader(body))
	noTS.Header.Set("X-Signature-Ed25519", hex.EncodeToString(make([]byte, ed25519.SignatureSize)))
	if code := do(noTS); code != http.StatusUnauthorized {
		t.Fatalf("missing timestamp status = %d, want 401", code)
	}
	badVerify := httptest.NewRequest(http.MethodPost, "/discord/interactions", strings.NewReader(body))
	badVerify.Header.Set("X-Signature-Timestamp", "1700000000")
	badVerify.Header.Set("X-Signature-Ed25519", hex.EncodeToString(ed25519.Sign(priv, []byte("1700000000different"))))
	if code := do(badVerify); code != http.StatusUnauthorized {
		t.Fatalf("bad signature verify status = %d, want 401", code)
	}

	signed := func(body string) *http.Request {
		req := httptest.NewRequest(http.MethodPost, "/discord/interactions", strings.NewReader(body))
		req.Header.Set("X-Signature-Timestamp", "1700000000")
		req.Header.Set("X-Signature-Ed25519", hex.EncodeToString(ed25519.Sign(priv, []byte("1700000000"+body))))
		return req
	}
	if code := do(signed("{")); code != http.StatusBadRequest {
		t.Fatalf("malformed JSON status = %d, want 400", code)
	}
	if code := do(signed(`{"id":"i1","type":4}`)); code != http.StatusBadRequest {
		t.Fatalf("unsupported type status = %d, want 400", code)
	}
	if code := do(signed(`{"type":2,"channel_id":"c1"}`)); code != http.StatusBadRequest {
		t.Fatalf("missing ID status = %d, want 400", code)
	}
	if code := do(signed(`{"id":"i0","type":1}`)); code != http.StatusOK {
		t.Fatalf("ping status = %d, want 200", code)
	}
}

func TestDiscordShardAfterConnectAndInvalidValues(t *testing.T) {
	a := newAdapter(t)
	if id, total, ok := a.Shard(); id != 0 || total != 1 || ok {
		t.Fatalf("pre-connect Shard = %d/%d/%v, want 0/1/false", id, total, ok)
	}
	a.session = &discordgo.Session{ShardID: 1, ShardCount: 2}
	if id, total, ok := a.Shard(); id != 1 || total != 2 || !ok {
		t.Fatalf("connected Shard = %d/%d/%v, want 1/2/true", id, total, ok)
	}
	a.session = &discordgo.Session{ShardID: 0, ShardCount: 1}
	if id, total, ok := a.Shard(); id != 0 || total != 1 || ok {
		t.Fatalf("single shard Shard = %d/%d/%v, want 0/1/false", id, total, ok)
	}
	a.session = &discordgo.Session{ShardID: 2, ShardCount: 2}
	if id, total, ok := a.Shard(); id != 0 || total != 1 || ok {
		t.Fatalf("invalid shard id Shard = %d/%d/%v, want 0/1/false", id, total, ok)
	}
	a.session = &discordgo.Session{ShardID: 0, ShardCount: 0}
	if id, total, ok := a.Shard(); id != 0 || total != 1 || ok {
		t.Fatalf("zero shard count Shard = %d/%d/%v, want 0/1/false", id, total, ok)
	}
}

func TestDiscordConnectContextCancelClearsSession(t *testing.T) {
	var calls atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			close(entered)
			<-release
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"message":"unauthorized","code":0}`)
	}))
	t.Cleanup(srv.Close)
	client := mockDiscordClient(t, srv)
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "discord", Account: "1"},
		Token:      "tok",
		Mode:       "gateway",
		HTTPClient: client,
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
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Connect err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Connect did not honor ctx cancel")
	}
	a.mu.Lock()
	session := a.session
	a.mu.Unlock()
	if session != nil {
		t.Fatalf("session not cleared after cancelled Connect: %+v", session)
	}
	close(release)
	if err := a.Connect(context.Background()); err == nil || strings.Contains(err.Error(), "already connected") {
		t.Fatalf("second Connect err = %v, want fresh open failure not already connected", err)
	}
}

func TestDiscordSendRESTErrorIsReturned(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"message":"server error","code":0}`)
	}))
	t.Cleanup(srv.Close)
	a := newAdapter(t)
	s, err := discordgo.New("Bot tok")
	if err != nil {
		t.Fatalf("discordgo.New: %v", err)
	}
	s.Client = mockDiscordClient(t, srv)
	a.session = s
	raw, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		Chat:    event.Chat{ID: "c1"},
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}}},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if _, err := a.Send(context.Background(), raw); err == nil {
		t.Fatal("Send should return REST error")
	}
}

func TestDiscordGatewayReconnectAfterServerDrop(t *testing.T) {
	dropFirst := make(chan struct{})
	reconnected := make(chan struct{})
	var wsConns atomic.Int32
	var srv *httptest.Server
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v9/gateway":
			_, _ = io.WriteString(w, `{"url":"ws`+strings.TrimPrefix(srv.URL, "http")+`/ws"}`)
		case strings.HasPrefix(r.URL.Path, "/ws"):
			conn, err := up.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			n := wsConns.Add(1)
			write := func(v any) {
				raw, _ := jsonx.Marshal(v)
				_ = conn.WriteMessage(websocket.TextMessage, raw)
			}
			write(map[string]any{"op": 10, "d": map[string]any{"heartbeat_interval": 45000}})
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var auth struct {
				Op int `json:"op"`
			}
			_ = jsonx.Unmarshal(raw, &auth)
			resumed := auth.Op == 6
			if resumed {
				write(map[string]any{"op": 0, "s": 2, "t": "RESUMED", "d": map[string]any{}})
			} else {
				write(map[string]any{"op": 0, "s": 1, "t": "READY", "d": map[string]any{
					"v": 9, "user": map[string]any{"id": "1", "username": "bot"},
					"session_id": "sess-1", "guilds": []any{}, "private_channels": []any{},
					"application": map[string]any{"id": "1"},
				}})
			}
			if n == 1 {
				<-dropFirst
				return
			}
			select {
			case <-reconnected:
			default:
				close(reconnected)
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
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	close(dropFirst)
	select {
	case <-reconnected:
	case <-time.After(10 * time.Second):
		t.Fatal("Discord gateway did not reconnect after server drop")
	}
	if got := wsConns.Load(); got < 2 {
		t.Fatalf("gateway WS connections = %d, want >= 2", got)
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer closeCancel()
	if err := a.Close(closeCtx); err != nil {
		t.Fatalf("Close after reconnect: %v", err)
	}
}

func TestDiscordCloseIdempotent(t *testing.T) {
	a := newAdapter(t)
	if err := a.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := a.Close(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}
