package discord

// #905 回归：Discord gateway 事件队列满时不得静默丢弃；处理器必须显式传播
// 入队错误，gateway interaction 必须在入队/durable append 成功后才 ACK。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newGatewayTestAdapter905(t *testing.T, cfg Config) *Adapter {
	t.Helper()
	cfg.Account = identity.AccountRef{Tenant: "t", Platform: "discord", Account: "1"}
	cfg.Token = "tok"
	if cfg.Mode == "" {
		cfg.Mode = "gateway"
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	return a
}

func gatewayMessageCreate905(id string) *discordgo.MessageCreate {
	return &discordgo.MessageCreate{Message: &discordgo.Message{
		ID:        id,
		ChannelID: "c1",
		GuildID:   "g1",
		Content:   "payload " + id,
		Author:    &discordgo.User{ID: "u1", Username: "alice"},
	}}
}

func gatewayInteractionCreate905(id string) *discordgo.InteractionCreate {
	return &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID:        id,
		Type:      discordgo.InteractionMessageComponent,
		Token:     "itok",
		ChannelID: "c1",
		GuildID:   "g1",
		Member:    &discordgo.Member{User: &discordgo.User{ID: "u1", Username: "alice"}},
		Data:      discordgo.MessageComponentInteractionData{CustomID: "btn", Values: []string{"v1"}},
	}}
}

type gatewayHandlerCase905 struct {
	name        string
	wireType    string
	trigger     func(*Adapter)
	wantKind    event.Kind
	wantNative  string
	wantSender  string
	wantChat    string
	wantParent  string
	wantRemoved bool
}

func gatewayHandlerCases905() []gatewayHandlerCase905 {
	edited := time.Unix(1700000001, 0)
	emoji := discordgo.Emoji{Name: "👍"}
	return []gatewayHandlerCase905{
		{
			name: "MessageCreate", wireType: "message_create",
			trigger:  func(a *Adapter) { a.onMessageCreate(nil, gatewayMessageCreate905("m-create")) },
			wantKind: event.KindGroupMessage, wantNative: "m-create", wantSender: "u1", wantChat: "c1", wantParent: "g1",
		},
		{
			name: "MessageUpdate", wireType: "message_update",
			trigger: func(a *Adapter) {
				ts := edited
				a.onMessageUpdate(nil, &discordgo.MessageUpdate{Message: &discordgo.Message{
					ID: "m-update", ChannelID: "c1", GuildID: "g1", Content: "edited", EditedTimestamp: &ts,
				}})
			},
			wantKind: event.KindMessageUpdate, wantNative: "m-update", wantSender: "", wantChat: "c1", wantParent: "g1",
		},
		{
			name: "MessageDelete", wireType: "message_delete",
			trigger: func(a *Adapter) {
				a.onMessageDelete(nil, &discordgo.MessageDelete{Message: &discordgo.Message{ID: "m-delete", ChannelID: "c1", GuildID: "g1"}})
			},
			wantKind: event.KindMessageDelete, wantNative: "m-delete", wantChat: "c1", wantParent: "g1",
		},
		{
			name: "GuildCreate", wireType: "guild_create",
			trigger: func(a *Adapter) {
				a.onGuildCreate(nil, &discordgo.GuildCreate{Guild: &discordgo.Guild{ID: "g-create", Name: "New Guild"}})
			},
			wantKind: event.KindBotAdded, wantChat: "g-create", wantParent: "g-create",
		},
		{
			name: "GuildDelete", wireType: "guild_delete",
			trigger: func(a *Adapter) {
				a.onGuildDelete(nil, &discordgo.GuildDelete{Guild: &discordgo.Guild{ID: "g-delete"}})
			},
			wantKind: event.KindBotRemoved, wantChat: "g-delete", wantParent: "g-delete",
		},
		{
			name: "MemberAdd", wireType: "member_add",
			trigger: func(a *Adapter) {
				a.onMemberAdd(nil, &discordgo.GuildMemberAdd{Member: &discordgo.Member{
					GuildID: "g1", User: &discordgo.User{ID: "u-add", Username: "adder"},
				}})
			},
			wantKind: event.KindMemberJoin, wantSender: "u-add", wantChat: "g1", wantParent: "g1",
		},
		{
			name: "MemberRemove", wireType: "member_remove",
			trigger: func(a *Adapter) {
				a.onMemberRemove(nil, &discordgo.GuildMemberRemove{Member: &discordgo.Member{
					GuildID: "g1", User: &discordgo.User{ID: "u-remove", Username: "remover"},
				}})
			},
			wantKind: event.KindMemberLeave, wantSender: "u-remove", wantChat: "g1", wantParent: "g1",
		},
		{
			name: "ReactionAdd", wireType: "reaction_add",
			trigger: func(a *Adapter) {
				e := emoji
				a.onReactionAdd(nil, &discordgo.MessageReactionAdd{MessageReaction: &discordgo.MessageReaction{
					UserID: "u1", MessageID: "m-react", ChannelID: "c1", GuildID: "g1", Emoji: e,
				}})
			},
			wantKind: event.KindReaction, wantNative: "m-react", wantSender: "u1", wantChat: "c1", wantParent: "g1",
		},
		{
			name: "ReactionRemove", wireType: "reaction_remove",
			trigger: func(a *Adapter) {
				e := emoji
				a.onReactionRemove(nil, &discordgo.MessageReactionRemove{MessageReaction: &discordgo.MessageReaction{
					UserID: "u1", MessageID: "m-react", ChannelID: "c1", GuildID: "g1", Emoji: e,
				}})
			},
			wantKind: event.KindReaction, wantNative: "m-react", wantSender: "u1", wantChat: "c1", wantParent: "g1", wantRemoved: true,
		},
		{
			name: "InteractionCreate", wireType: "interaction_create",
			trigger: func(a *Adapter) {
				a.onInteractionCreate(nil, gatewayInteractionCreate905("i-bp"))
			},
			wantKind: event.KindInteraction, wantNative: "i-bp", wantSender: "u1", wantChat: "c1", wantParent: "g1",
		},
	}
}

// TestDiscordGatewayFullBufferBackpressureAllHandlers905 回归 #905：EventBufferSize=1
// 且队列已满时，每个 gateway 处理器都必须阻塞等待（背压），不得静默返回丢弃事件；
// 消费队列释放空间后，处理器必须把完整事件入队并可 Decode。错误实现（非阻塞丢弃
// 或忽略 enqueue 错误）会在队列仍满时直接返回，测试立即失败。
func TestDiscordGatewayFullBufferBackpressureAllHandlers905(t *testing.T) {
	for _, tc := range gatewayHandlerCases905() {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := newGatewayTestAdapter905(t, Config{EventBufferSize: 1})
				a.events <- transport.Delivery{Receipt: "prefill"}
				done := make(chan struct{})
				go func() {
					defer close(done)
					tc.trigger(a)
				}()

				synctest.Wait()
				select {
				case <-done:
					t.Fatalf("handler returned while event buffer was full (silent drop)")
				default:
				}
				if got := len(a.events); got != 1 {
					t.Fatalf("queue length with full buffer = %d, want 1", got)
				}
				select {
				case d := <-a.events:
					if d.Receipt != "prefill" {
						t.Fatalf("queue head = %q, want prefill", d.Receipt)
					}
				default:
					t.Fatal("prefilled event missing")
				}

				synctest.Wait()
				select {
				case <-done:
				default:
					t.Fatalf("handler stayed blocked after queue space was freed")
				}

				var d transport.Delivery
				select {
				case d = <-a.events:
				default:
					t.Fatalf("event was not enqueued after backpressure released")
				}
				if d.Receipt == "" || d.Receipt == "prefill" {
					t.Fatalf("enqueued receipt = %q, want new event receipt", d.Receipt)
				}
				ev, err := a.Decode(d)
				if err != nil {
					t.Fatalf("Decode: %v", err)
				}
				if ev.Kind != tc.wantKind || ev.NativeID != tc.wantNative || ev.Sender.ID != tc.wantSender ||
					ev.Chat.ID != tc.wantChat || ev.Chat.ParentID != tc.wantParent || ev.ReactionRemove != tc.wantRemoved {
					t.Fatalf("decoded event = %+v, want kind=%s native=%q sender=%q chat=%q parent=%q removed=%v",
						ev, tc.wantKind, tc.wantNative, tc.wantSender, tc.wantChat, tc.wantParent, tc.wantRemoved)
				}
				if got := len(a.events); got != 0 {
					t.Fatalf("unexpected extra events queued: %d", got)
				}
				if err := a.LastError(); err != nil {
					t.Fatalf("LastError after successful backpressure delivery = %v, want nil", err)
				}
			})
		})
	}
}

// TestDiscordGatewayClosedEnqueueErrorPropagated905 回归 #905：关闭适配器后所有
// gateway 处理器都必须传播 enqueue 错误（可观测 LastError），不能静默忽略错误。
func TestDiscordGatewayClosedEnqueueErrorPropagated905(t *testing.T) {
	for _, tc := range gatewayHandlerCases905() {
		t.Run(tc.name, func(t *testing.T) {
			a := newGatewayTestAdapter905(t, Config{EventBufferSize: 1})
			if err := a.Close(context.Background()); err != nil {
				t.Fatalf("Close: %v", err)
			}
			tc.trigger(a)
			if got := len(a.events); got != 0 {
				t.Fatalf("closed adapter enqueued %d event(s)", got)
			}
			err := a.LastError()
			if err == nil {
				t.Fatal("handler ignored closed enqueue error: LastError is nil")
			}
			if !errors.Is(err, errDiscordClosed) {
				t.Fatalf("LastError = %v, want wrapped errDiscordClosed", err)
			}
			if !strings.Contains(err.Error(), tc.wireType) {
				t.Fatalf("LastError = %q, want handler wire type %q context", err, tc.wireType)
			}
			if a.LastErrorAt().IsZero() {
				t.Fatal("LastErrorAt is zero after propagated gateway error")
			}
		})
	}
}

// TestDiscordGatewayCloseUnblocksBackpressure905 回归 #905：队列满阻塞的 gateway
// 处理器在适配器 Close 时必须被解除阻塞并返回关闭错误，队列不追加任何事件，
// Recv 也不再悬挂。
func TestDiscordGatewayCloseUnblocksBackpressure905(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newGatewayTestAdapter905(t, Config{EventBufferSize: 1})
		a.events <- transport.Delivery{Receipt: "prefill"}
		done := make(chan struct{})
		go func() {
			defer close(done)
			a.onMessageCreate(nil, gatewayMessageCreate905("m-close"))
		}()

		synctest.Wait()
		select {
		case <-done:
			t.Fatal("handler returned before Close while queue was full")
		default:
		}
		if err := a.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("Close did not unblock waiting gateway handler")
		}
		if got := len(a.events); got != 1 {
			t.Fatalf("queue length after Close = %d, want only prefill", got)
		}
		if d := <-a.events; d.Receipt != "prefill" {
			t.Fatalf("queue head after Close = %q, want prefill", d.Receipt)
		}
		if got := len(a.events); got != 0 {
			t.Fatalf("closed adapter enqueued %d event(s)", got)
		}
		err := a.LastError()
		if !errors.Is(err, errDiscordClosed) {
			t.Fatalf("LastError after close-unblock = %v, want wrapped errDiscordClosed", err)
		}
		if _, err := a.Recv(context.Background()); !errors.Is(err, errDiscordClosed) {
			t.Fatalf("Recv after Close = %v, want errDiscordClosed", err)
		}
	})
}

// TestDiscordGatewayEnqueueCancelUnblocks905 回归 #905：阻塞在背压 enqueue 的调用
// 必须在 ctx 取消后返回 context.Canceled、不写入事件；随后适配器仍可继续交付事件。
func TestDiscordGatewayEnqueueCancelUnblocks905(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newGatewayTestAdapter905(t, Config{EventBufferSize: 1})
		a.events <- transport.Delivery{Receipt: "prefill"}
		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- a.emitContext(ctx, wireEvent{
				Type:    "message_create",
				Message: &discordgo.Message{ID: "m-canceled", ChannelID: "c1", GuildID: "g1"},
			})
		}()

		synctest.Wait()
		select {
		case err := <-errCh:
			t.Fatalf("emit returned before cancel: %v", err)
		default:
		}
		cancel()
		synctest.Wait()
		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("emit error = %v, want context.Canceled", err)
			}
		default:
			t.Fatal("emit did not unblock after context cancel")
		}
		if d := <-a.events; d.Receipt != "prefill" {
			t.Fatalf("queue head = %q, want prefill", d.Receipt)
		}
		if got := len(a.events); got != 0 {
			t.Fatalf("canceled emit enqueued %d event(s)", got)
		}

		// 取消后适配器仍可正常交付事件。
		if err := a.emitContext(context.Background(), wireEvent{
			Type:       "message_delete",
			MessageID:  "m-after-cancel",
			ChannelID:  "c1",
			GuildID:    "g1",
			OccurredAt: time.Unix(1700000000, 0),
		}); err != nil {
			t.Fatalf("emit after cancel: %v", err)
		}
		d := <-a.events
		ev, err := a.Decode(d)
		if err != nil || ev.Kind != event.KindMessageDelete || ev.NativeID != "m-after-cancel" {
			t.Fatalf("decoded event after cancel = %+v %v", ev, err)
		}
	})
}

// TestDiscordGatewayFullBufferConcurrentBurstNoDrop905 回归 #905：EventBufferSize=1
// 下并发多个 gateway 处理器，慢消费者逐个读取时所有事件都必须入队且无重复/丢失，
// 并在 -race 下无数据竞争。
func TestDiscordGatewayFullBufferConcurrentBurstNoDrop905(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const n = 8
		a := newGatewayTestAdapter905(t, Config{EventBufferSize: 1})
		a.events <- transport.Delivery{Receipt: "prefill"}
		var remaining atomic.Int32
		remaining.Store(n)
		for i := range n {
			id := fmt.Sprintf("m-burst-%d", i)
			go func() {
				defer remaining.Add(-1)
				a.onMessageCreate(nil, gatewayMessageCreate905(id))
			}()
		}

		synctest.Wait()
		if got := remaining.Load(); got != 0 && got != n {
			t.Fatalf("remaining handlers = %d, want all %d blocked or completed", got, n)
		}
		if got := remaining.Load(); got == 0 {
			t.Fatal("all handlers completed while queue was full (silent drops)")
		}
		if d := <-a.events; d.Receipt != "prefill" {
			t.Fatalf("queue head = %q, want prefill", d.Receipt)
		}

		receipts := make(map[string]struct{}, n)
		nativeIDs := make(map[string]struct{}, n)
		for range n {
			synctest.Wait()
			deliveries, err := a.Recv(context.Background())
			if err != nil || len(deliveries) != 1 {
				t.Fatalf("Recv = %d deliveries, %v; want 1", len(deliveries), err)
			}
			d := deliveries[0]
			if _, dup := receipts[string(d.Receipt)]; dup {
				t.Fatalf("duplicate receipt delivered: %q", d.Receipt)
			}
			receipts[string(d.Receipt)] = struct{}{}
			ev, err := a.Decode(d)
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			if _, dup := nativeIDs[ev.NativeID]; dup {
				t.Fatalf("duplicate event delivered: %q", ev.NativeID)
			}
			nativeIDs[ev.NativeID] = struct{}{}
		}
		synctest.Wait()
		if got := remaining.Load(); got != 0 {
			t.Fatalf("remaining handlers after draining all events = %d, want 0", got)
		}
		for i := range n {
			id := fmt.Sprintf("m-burst-%d", i)
			if _, ok := nativeIDs[id]; !ok {
				t.Fatalf("event %q was dropped", id)
			}
		}
		if len(receipts) != n {
			t.Fatalf("unique receipts = %d, want %d", len(receipts), n)
		}
		if got := len(a.events); got != 0 {
			t.Fatalf("unexpected events left in queue: %d", got)
		}
		if err := a.LastError(); err != nil {
			t.Fatalf("LastError after burst = %v, want nil", err)
		}
	})
}

type gatewayRecordedRequest905 struct {
	method string
	path   string
	body   string
}

type gatewayRoundTripper905 struct {
	mu        sync.Mutex
	status    int
	requests  []gatewayRecordedRequest905
	onRequest func(gatewayRecordedRequest905)
}

func (rt *gatewayRoundTripper905) RoundTrip(req *http.Request) (*http.Response, error) {
	var raw []byte
	if req.Body != nil {
		raw, _ = io.ReadAll(req.Body)
		_ = req.Body.Close()
	}
	rec := gatewayRecordedRequest905{method: req.Method, path: req.URL.Path, body: string(raw)}
	rt.mu.Lock()
	rt.requests = append(rt.requests, rec)
	status := rt.status
	onRequest := rt.onRequest
	rt.mu.Unlock()
	if onRequest != nil {
		onRequest(rec)
	}
	if status == 0 {
		status = http.StatusNoContent
	}
	body := ""
	if status >= 400 {
		body = `{"message":"request failed","code":0}`
	}
	return &http.Response{
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

func (rt *gatewayRoundTripper905) snapshot() []gatewayRecordedRequest905 {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return append([]gatewayRecordedRequest905(nil), rt.requests...)
}

func newGatewaySession905(t *testing.T, rt http.RoundTripper) *discordgo.Session {
	t.Helper()
	s, err := discordgo.New("Bot tok")
	if err != nil {
		t.Fatalf("discordgo.New: %v", err)
	}
	s.Client = &http.Client{Transport: rt}
	return s
}

// TestDiscordGatewayInteractionAckAfterAcceptance905 回归 #905：gateway 交互在
// EventBufferSize=1 队列满时必须先阻塞等待事件被事件队列接收（配置 Spool 时先
// durable Append），之后才发送 deferred ACK；队列满期间不得 ACK。
func TestDiscordGatewayInteractionAckAfterAcceptance905(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sp := spool.NewMemory()
		a := newGatewayTestAdapter905(t, Config{EventBufferSize: 1, Spool: sp})
		var ackQueueLen atomic.Int32
		var ackSpoolAppended atomic.Int32
		rt := &gatewayRoundTripper905{
			onRequest: func(gatewayRecordedRequest905) {
				ackQueueLen.Store(int32(len(a.events)))
				ackSpoolAppended.Store(int32(sp.Stats().Appended))
			},
		}
		s := newGatewaySession905(t, rt)
		a.events <- transport.Delivery{Receipt: "prefill"}
		done := make(chan struct{})
		go func() {
			defer close(done)
			a.onInteractionCreate(s, gatewayInteractionCreate905("i-ack"))
		}()

		synctest.Wait()
		select {
		case <-done:
			t.Fatal("interaction handler completed while queue was full")
		default:
		}
		if reqs := rt.snapshot(); len(reqs) != 0 {
			t.Fatalf("ACK sent while queue full: %+v", reqs)
		}
		if got := sp.Stats().Appended; got != 1 {
			t.Fatalf("spool appended = %d, want 1 before ACK (durable acceptance)", got)
		}
		if got := len(a.events); got != 1 {
			t.Fatalf("queue length while blocked = %d, want 1", got)
		}

		if d := <-a.events; d.Receipt != "prefill" {
			t.Fatalf("queue head = %q, want prefill", d.Receipt)
		}
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("interaction handler stayed blocked after queue space was freed")
		}

		reqs := rt.snapshot()
		if len(reqs) != 1 {
			t.Fatalf("interaction callback requests = %d, want 1", len(reqs))
		}
		if reqs[0].method != http.MethodPost || !strings.HasSuffix(reqs[0].path, "/interactions/i-ack/itok/callback") {
			t.Fatalf("interaction callback = %s %s", reqs[0].method, reqs[0].path)
		}
		var response struct {
			Type int `json:"type"`
		}
		if err := jsonx.Unmarshal([]byte(reqs[0].body), &response); err != nil {
			t.Fatalf("decode callback body %q: %v", reqs[0].body, err)
		}
		if response.Type != int(discordgo.InteractionResponseDeferredMessageUpdate) {
			t.Fatalf("callback type = %d, want %d", response.Type, discordgo.InteractionResponseDeferredMessageUpdate)
		}
		if got := ackQueueLen.Load(); got != 1 {
			t.Fatalf("queue length at ACK = %d, want 1 (event accepted before ACK)", got)
		}
		if got := ackSpoolAppended.Load(); got != 1 {
			t.Fatalf("spool appended at ACK = %d, want 1", got)
		}

		var d transport.Delivery
		select {
		case d = <-a.events:
		default:
			t.Fatal("accepted interaction was not enqueued")
		}
		if d.Receipt == "" || d.Receipt == "prefill" {
			t.Fatalf("interaction receipt = %q, want interaction event", d.Receipt)
		}
		ev, err := a.Decode(d)
		if err != nil {
			t.Fatalf("Decode interaction: %v", err)
		}
		if ev.Kind != event.KindInteraction || ev.NativeID != "i-ack" || ev.Chat.ID != "c1" || ev.Sender.ID != "u1" {
			t.Fatalf("decoded interaction = %+v", ev)
		}
		items, err := sp.Read(context.Background(), "")
		if err != nil || len(items) != 1 || items[0].Receipt != d.Receipt {
			t.Fatalf("spool items = %+v %v, want persisted receipt %q", items, err, d.Receipt)
		}
		if err := a.LastError(); err != nil {
			t.Fatalf("LastError after accepted interaction = %v, want nil", err)
		}
	})
}

// TestDiscordGatewayInteractionAckFailureKeepsEvent905 回归 #905：平台 ACK 失败
// 不得影响已经入队的事件交付；错误必须通过 LastError 可观测。
func TestDiscordGatewayInteractionAckFailureKeepsEvent905(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newGatewayTestAdapter905(t, Config{EventBufferSize: 1})
		rt := &gatewayRoundTripper905{status: http.StatusInternalServerError}
		s := newGatewaySession905(t, rt)
		a.onInteractionCreate(s, gatewayInteractionCreate905("i-ack-fail"))

		reqs := rt.snapshot()
		if len(reqs) != 1 {
			t.Fatalf("interaction callback requests = %d, want 1", len(reqs))
		}
		var d transport.Delivery
		select {
		case d = <-a.events:
		default:
			t.Fatal("interaction event lost after ACK failure")
		}
		ev, err := a.Decode(d)
		if err != nil || ev.Kind != event.KindInteraction || ev.NativeID != "i-ack-fail" {
			t.Fatalf("decoded interaction = %+v %v", ev, err)
		}
		last := a.LastError()
		if last == nil || !strings.Contains(last.Error(), "interaction ack") {
			t.Fatalf("LastError = %v, want interaction ack error", last)
		}
	})
}

// TestDiscordGatewayInteractionEnqueueFailureNoAck905 回归 #905：关闭适配器或
// 入队失败时 gateway 交互不得发送 deferred ACK，事件不得丢失/误入队，错误可观测。
func TestDiscordGatewayInteractionEnqueueFailureNoAck905(t *testing.T) {
	t.Run("ClosedAdapter", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := newGatewayTestAdapter905(t, Config{EventBufferSize: 1})
			rt := &gatewayRoundTripper905{}
			s := newGatewaySession905(t, rt)
			if err := a.Close(context.Background()); err != nil {
				t.Fatalf("Close: %v", err)
			}
			a.onInteractionCreate(s, gatewayInteractionCreate905("i-closed"))
			if reqs := rt.snapshot(); len(reqs) != 0 {
				t.Fatalf("closed adapter sent ACK: %+v", reqs)
			}
			if got := len(a.events); got != 0 {
				t.Fatalf("closed adapter enqueued %d event(s)", got)
			}
			if err := a.LastError(); !errors.Is(err, errDiscordClosed) {
				t.Fatalf("LastError = %v, want wrapped errDiscordClosed", err)
			}
		})
	})

	t.Run("CloseWhileWaiting", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := newGatewayTestAdapter905(t, Config{EventBufferSize: 1})
			rt := &gatewayRoundTripper905{}
			s := newGatewaySession905(t, rt)
			a.events <- transport.Delivery{Receipt: "prefill"}
			done := make(chan struct{})
			go func() {
				defer close(done)
				a.onInteractionCreate(s, gatewayInteractionCreate905("i-close-wait"))
			}()

			synctest.Wait()
			if reqs := rt.snapshot(); len(reqs) != 0 {
				t.Fatalf("ACK sent while queue full: %+v", reqs)
			}
			if err := a.Close(context.Background()); err != nil {
				t.Fatalf("Close: %v", err)
			}
			synctest.Wait()
			select {
			case <-done:
			default:
				t.Fatal("interaction handler did not unblock on Close")
			}
			if reqs := rt.snapshot(); len(reqs) != 0 {
				t.Fatalf("ACK sent after enqueue failure: %+v", reqs)
			}
			if got := len(a.events); got != 1 {
				t.Fatalf("queue length after Close = %d, want only prefill", got)
			}
			if d := <-a.events; d.Receipt != "prefill" {
				t.Fatalf("queue head after Close = %q, want prefill", d.Receipt)
			}
			if err := a.LastError(); !errors.Is(err, errDiscordClosed) {
				t.Fatalf("LastError = %v, want wrapped errDiscordClosed", err)
			}
		})
	})

	t.Run("SpoolAppendFailure", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sp := newDiscordDurableSpool(errors.New("spool: disk full"))
			a := newGatewayTestAdapter905(t, Config{EventBufferSize: 1, Spool: sp})
			rt := &gatewayRoundTripper905{}
			s := newGatewaySession905(t, rt)
			a.onInteractionCreate(s, gatewayInteractionCreate905("i-spool-fail"))
			if reqs := rt.snapshot(); len(reqs) != 0 {
				t.Fatalf("spool failure sent ACK: %+v", reqs)
			}
			if got := len(a.events); got != 0 {
				t.Fatalf("spool failure enqueued %d event(s)", got)
			}
			if got := sp.calls.Load(); got != 1 {
				t.Fatalf("Spool.Append calls = %d, want 1", got)
			}
			last := a.LastError()
			if last == nil || !strings.Contains(last.Error(), "spool append") ||
				!strings.Contains(last.Error(), "disk full") {
				t.Fatalf("LastError = %v, want spool append failure detail", last)
			}
		})
	})
}

// TestDiscordGatewayEventBufferDefaults905 验证 EventBufferSize=0 保持默认 128，
// 且 EventBufferSize=1 的通道容量精确生效（边界值）。
func TestDiscordGatewayEventBufferDefaults905(t *testing.T) {
	a := newGatewayTestAdapter905(t, Config{EventBufferSize: 0})
	if a.cfg.EventBufferSize != 128 || cap(a.events) != 128 {
		t.Fatalf("default EventBufferSize = %d cap=%d, want 128", a.cfg.EventBufferSize, cap(a.events))
	}
	one := newGatewayTestAdapter905(t, Config{EventBufferSize: 1})
	if cap(one.events) != 1 {
		t.Fatalf("cap(events) = %d, want 1", cap(one.events))
	}
}
