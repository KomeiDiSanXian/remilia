package identity

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	coreidentity "github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type emitter struct{ texts []string }

func (e *emitter) Emit(_ context.Context, eff effect.Effect) error {
	for _, seg := range eff.Message.Segments {
		e.texts = append(e.texts, seg.Text)
	}
	return nil
}

func (e *emitter) last() string {
	if len(e.texts) == 0 {
		return ""
	}
	return e.texts[len(e.texts)-1]
}

type auditSink struct {
	mu      sync.Mutex
	records []plugin.AuditRecord
}

func (s *auditSink) Audit(rec plugin.AuditRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, rec)
	return nil
}

func (s *auditSink) actions() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.records))
	for _, rec := range s.records {
		out = append(out, rec.Action)
	}
	return out
}

// containsText 检查审计记录正文或 Meta 是否泄露给定文本（#234）。
func (s *auditSink) containsText(text string) bool {
	if text == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range s.records {
		if strings.Contains(rec.Content, text) {
			return true
		}
		for _, value := range rec.Meta {
			if strings.Contains(fmt.Sprint(value), text) {
				return true
			}
		}
	}
	return false
}

func auditDescriptor(sink *auditSink) plugin.Factory {
	return func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2", Name: "auditlog", Version: "1.0.0",
				Scope: plugin.ScopeAccount, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
			},
			Setup: func(*plugin.Context) (any, error) { return sink, nil },
		}
	}
}

type hostOptions struct {
	audit     *auditSink
	admin     bool
	state     state.Store
	factories []plugin.Factory
}

func newLinkHost(t *testing.T, account coreidentity.AccountRef, hub coreidentity.Manager, opts hostOptions) (*engine.Engine, *emitter, *plugin.Host) {
	t.Helper()
	reg := plugin.NewRegistry()
	if opts.audit != nil {
		if err := reg.Register(auditDescriptor(opts.audit)); err != nil {
			t.Fatalf("Register auditlog: %v", err)
		}
	}
	if opts.admin {
		if err := reg.Register(permission.New); err != nil {
			t.Fatalf("Register permission: %v", err)
		}
	}
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register identity: %v", err)
	}
	for _, factory := range opts.factories {
		if err := reg.Register(factory); err != nil {
			t.Fatalf("Register extra factory: %v", err)
		}
	}
	eng := engine.New()
	services := map[string]any{}
	if hub != nil {
		services["identity"] = hub
	}
	cfg := map[string]map[string]any{}
	if opts.admin {
		cfg["permission"] = map[string]any{"admins": []any{"admin"}}
	}
	st := opts.state
	if st == nil {
		st = state.NewMemory()
	}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeAccount,
		Account:  &account,
		Registry: reg,
		Engine:   eng,
		State:    st,
		Services: services,
		Config:   cfg,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	return eng, &emitter{}, h
}

func linkEvent(account, sender, text string) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: account,
		Chat: event.Chat{ID: "g", IsGroup: true}, Sender: event.User{ID: sender},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func privateLinkEvent(account, sender, text string) event.Event {
	ev := linkEvent(account, sender, text)
	ev.Kind = event.KindPrivateMessage
	ev.Chat = event.Chat{ID: "dm-" + account, IsDM: true}
	return ev
}

func process(t *testing.T, eng *engine.Engine, em *emitter, ev event.Event) {
	t.Helper()
	ctx := engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, ev); err != nil {
		t.Fatalf("Process(%s): %v", event.Content(ev), err)
	}
}

var codePattern = regexp.MustCompile(`[A-Z2-9]{10}`)

func codeFromReply(t *testing.T, text string) string {
	t.Helper()
	code := codePattern.FindString(text)
	if code == "" {
		t.Fatalf("reply %q does not contain a link code", text)
	}
	return code
}

func account(id string) coreidentity.AccountRef {
	return coreidentity.AccountRef{Tenant: "t", Platform: "p", Account: id}
}

func TestLinkCreateAndRedeemAcrossAccounts(t *testing.T) {
	hub := coreidentity.NewHub(state.NewMemory())
	engA, emA, _ := newLinkHost(t, account("a"), hub, hostOptions{})
	engB, emB, _ := newLinkHost(t, account("b"), hub, hostOptions{})

	process(t, engA, emA, privateLinkEvent("a", "u1", "/link"))
	reply := emA.last()
	if !strings.Contains(reply, "关联码") {
		t.Fatalf("create reply = %q", reply)
	}
	code := codeFromReply(t, reply)

	process(t, engB, emB, privateLinkEvent("b", "u2", "/link redeem "+code))
	if !strings.Contains(emB.last(), "已关联") {
		t.Fatalf("redeem reply = %q", emB.last())
	}
	graph := hub.Graph("t")
	userA, ok, err := graph.Resolve(context.Background(), "t", "p", "a", "u1")
	if err != nil || !ok {
		t.Fatalf("Resolve u1 = (%+v, %v, %v)", userA, ok, err)
	}
	userB, ok, err := graph.Resolve(context.Background(), "t", "p", "b", "u2")
	if err != nil || !ok || userB.ID != userA.ID {
		t.Fatalf("Resolve u2 = (%+v, %v, %v), want %s", userB, ok, err, userA.ID)
	}
	if len(userA.Links) != 2 {
		t.Fatalf("links = %+v", userA.Links)
	}

	// /link list 在两个账号都显示相同主体。
	emA.texts = nil
	process(t, engA, emA, linkEvent("a", "u1", "/link list"))
	if !strings.Contains(emA.last(), userA.ID) || !strings.Contains(emA.last(), "p/b/u2") {
		t.Fatalf("list reply = %q", emA.last())
	}
}

func TestLinkCodeSingleUseAndDisabled(t *testing.T) {
	hub := coreidentity.NewHub(state.NewMemory())
	engA, emA, _ := newLinkHost(t, account("a"), hub, hostOptions{})
	engB, emB, _ := newLinkHost(t, account("b"), hub, hostOptions{})
	process(t, engA, emA, privateLinkEvent("a", "u1", "/link"))
	code := codeFromReply(t, emA.last())
	process(t, engB, emB, privateLinkEvent("b", "u2", "/link redeem "+code))
	if !strings.Contains(emB.last(), "已关联") {
		t.Fatalf("redeem reply = %q", emB.last())
	}
	emB.texts = nil
	process(t, engB, emB, privateLinkEvent("b", "u2", "/link redeem "+code))
	if !strings.Contains(emB.last(), "无效或已过期") {
		t.Fatalf("second redeem reply = %q", emB.last())
	}

	// 未注入 identity 服务时 /link 不注册：处理事件不产生任何回复。
	engOff, emOff, _ := newLinkHost(t, account("c"), nil, hostOptions{})
	process(t, engOff, emOff, privateLinkEvent("c", "u3", "/link"))
	if emOff.last() != "" {
		t.Fatalf("disabled plugin replied: %q", emOff.last())
	}
}

func TestLinkConflictRequiresExplicitBind(t *testing.T) {
	hub := coreidentity.NewHub(state.NewMemory())
	engA, emA, _ := newLinkHost(t, account("a"), hub, hostOptions{})
	engB, emB, _ := newLinkHost(t, account("b"), hub, hostOptions{})
	graph := hub.Graph("t")
	first, err := graph.Link(context.Background(), "t", "", coreidentity.Link{Platform: "p", Account: "a", UID: "u1"})
	if err != nil {
		t.Fatalf("seed u1: %v", err)
	}
	second, err := graph.Link(context.Background(), "t", "", coreidentity.Link{Platform: "p", Account: "b", UID: "u2"})
	if err != nil {
		t.Fatalf("seed u2: %v", err)
	}
	process(t, engA, emA, privateLinkEvent("a", "u1", "/link"))
	code := codeFromReply(t, emA.last())
	process(t, engB, emB, privateLinkEvent("b", "u2", "/link redeem "+code))
	if !strings.Contains(emB.last(), "关联冲突") || !strings.Contains(emB.last(), "/link bind") {
		t.Fatalf("conflict reply = %q", emB.last())
	}
	// 冲突不改变两个主体，也没有静默合并。
	gotFirst, _, err := graph.Get(context.Background(), "t", first.ID)
	if err != nil || len(gotFirst.Links) != 1 {
		t.Fatalf("first after conflict = (%+v, %v)", gotFirst, err)
	}
	gotSecond, _, err := graph.Get(context.Background(), "t", second.ID)
	if err != nil || len(gotSecond.Links) != 1 {
		t.Fatalf("second after conflict = (%+v, %v)", gotSecond, err)
	}
}

func TestLinkUnlinkKeepsPlatformLocalState(t *testing.T) {
	st := state.NewMemory()
	hub := coreidentity.NewHub(st)
	engA, emA, _ := newLinkHost(t, account("a"), hub, hostOptions{state: st})
	engB, emB, _ := newLinkHost(t, account("b"), hub, hostOptions{})
	process(t, engA, emA, privateLinkEvent("a", "u1", "/link"))
	code := codeFromReply(t, emA.last())
	process(t, engB, emB, privateLinkEvent("b", "u2", "/link redeem "+code))

	// 模拟平台本地状态（例如权限/警告），解除关联不应删除它。
	platformKey := "permission"
	if err := st.Put(context.Background(), platformKey, "user:u1", []byte(`["admin"]`)); err != nil {
		t.Fatalf("Put platform state: %v", err)
	}

	emB.texts = nil
	process(t, engB, emB, linkEvent("b", "u2", "/link unlink"))
	if !strings.Contains(emB.last(), "已解除关联") {
		t.Fatalf("unlink reply = %q", emB.last())
	}
	graph := hub.Graph("t")
	if _, ok, err := graph.Resolve(context.Background(), "t", "p", "b", "u2"); err != nil || ok {
		t.Fatalf("u2 still resolves after unlink: ok=%v err=%v", ok, err)
	}
	if _, ok, err := graph.Resolve(context.Background(), "t", "p", "a", "u1"); err != nil || !ok {
		t.Fatalf("u1 should stay linked: ok=%v err=%v", ok, err)
	}

	emA.texts = nil
	process(t, engA, emA, linkEvent("a", "u1", "/link erase confirm"))
	if !strings.Contains(emA.last(), "已删除全部身份图关联") {
		t.Fatalf("erase reply = %q", emA.last())
	}
	if list, err := graph.List(context.Background(), "t", 0); err != nil || len(list) != 0 {
		t.Fatalf("graph after erase = (%+v, %v)", list, err)
	}
	if raw, err := st.Get(context.Background(), platformKey, "user:u1"); err != nil || string(raw) != `["admin"]` {
		t.Fatalf("platform-local state changed: %q, %v", raw, err)
	}
}

func TestLinkEraseRequiresConfirmation(t *testing.T) {
	hub := coreidentity.NewHub(state.NewMemory())
	engA, emA, _ := newLinkHost(t, account("a"), hub, hostOptions{})
	graph := hub.Graph("t")
	if _, err := graph.Link(context.Background(), "t", "", coreidentity.Link{Platform: "p", Account: "a", UID: "u1"}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	process(t, engA, emA, linkEvent("a", "u1", "/link erase"))
	if !strings.Contains(emA.last(), "确认请发送") {
		t.Fatalf("confirmation reply = %q", emA.last())
	}
	if list, err := graph.List(context.Background(), "t", 0); err != nil || len(list) != 1 {
		t.Fatalf("graph changed without confirmation: %+v, %v", list, err)
	}
}

func TestLinkAdminBindUnlinkEraseAudited(t *testing.T) {
	hub := coreidentity.NewHub(state.NewMemory())
	sink := &auditSink{}
	eng, em, _ := newLinkHost(t, account("a"), hub, hostOptions{audit: sink, admin: true})
	graph := hub.Graph("t")
	target, err := graph.Link(context.Background(), "t", "", coreidentity.Link{Platform: "p", Account: "a", UID: "u1"})
	if err != nil {
		t.Fatalf("seed target: %v", err)
	}
	source, err := graph.Link(context.Background(), "t", "", coreidentity.Link{Platform: "p", Account: "b", UID: "u2"})
	if err != nil {
		t.Fatalf("seed source: %v", err)
	}

	process(t, eng, em, linkEvent("a", "admin", "/link bind "+target.ID+" "+source.ID))
	if !strings.Contains(em.last(), "已合并") && !strings.Contains(em.last(), "已将") {
		t.Fatalf("bind reply = %q", em.last())
	}
	merged, ok, err := graph.Get(context.Background(), "t", target.ID)
	if err != nil || !ok || len(merged.Links) != 2 {
		t.Fatalf("merged = (%+v, %v, %v)", merged, ok, err)
	}

	em.texts = nil
	process(t, eng, em, linkEvent("a", "admin", "/link unlink "+target.ID+" b"))
	if !strings.Contains(em.last(), "已解除") {
		t.Fatalf("admin unlink reply = %q", em.last())
	}
	process(t, eng, em, linkEvent("a", "admin", "/link erase "+target.ID+" confirm"))
	if !strings.Contains(em.last(), "已删除主体") {
		t.Fatalf("admin erase reply = %q", em.last())
	}
	actions := strings.Join(sink.actions(), ",")
	for _, want := range []string{"identity.bind", "identity.unlink", "identity.erase"} {
		if !strings.Contains(actions, want) {
			t.Fatalf("audit actions = %q, missing %s", actions, want)
		}
	}
}

func TestLinkSelfFlowAudited(t *testing.T) {
	hub := coreidentity.NewHub(state.NewMemory())
	sink := &auditSink{}
	engA, emA, _ := newLinkHost(t, account("a"), hub, hostOptions{audit: sink})
	engB, emB, _ := newLinkHost(t, account("b"), hub, hostOptions{audit: sink})
	process(t, engA, emA, privateLinkEvent("a", "u1", "/link"))
	code := codeFromReply(t, emA.last())
	process(t, engB, emB, privateLinkEvent("b", "u2", "/link redeem "+code))
	process(t, engB, emB, linkEvent("b", "u2", "/link unlink"))
	process(t, engA, emA, linkEvent("a", "u1", "/link erase confirm"))
	actions := strings.Join(sink.actions(), ",")
	for _, want := range []string{"identity.link", "identity.unlink", "identity.erase"} {
		if !strings.Contains(actions, want) {
			t.Fatalf("audit actions = %q, missing %s", actions, want)
		}
	}
	// #234/#445：关联码是 bearer 凭据，审计正文与 Meta 均不得记录完整 code。
	if sink.containsText(code) {
		t.Fatalf("audit records leaked link code %q", code)
	}
}

func TestLinkTenantIsolation(t *testing.T) {
	hub := coreidentity.NewHub(state.NewMemory())
	tenantA := coreidentity.AccountRef{Tenant: "ta", Platform: "p", Account: "a"}
	tenantB := coreidentity.AccountRef{Tenant: "tb", Platform: "p", Account: "a"}
	engA, emA, _ := newLinkHost(t, tenantA, hub, hostOptions{})
	engB, emB, _ := newLinkHost(t, tenantB, hub, hostOptions{})
	process(t, engA, emA, privateLinkEvent("a", "u1", "/link"))
	code := codeFromReply(t, emA.last())
	// 事件里的租户与 Host 不一致不会改变图作用域：插件始终使用 Host 账号租户。
	process(t, engB, emB, privateLinkEvent("a", "u1", "/link redeem "+code))
	if !strings.Contains(emB.last(), "无效或已过期") {
		t.Fatalf("cross-tenant redeem reply = %q", emB.last())
	}
	if list, err := hub.Graph("tb").List(context.Background(), "tb", 0); err != nil || len(list) != 0 {
		t.Fatalf("tenant-b graph = (%+v, %v)", list, err)
	}
}

func TestLinkExpiredCode(t *testing.T) {
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	hub := coreidentity.NewHubWithClock(state.NewMemory(), func() time.Time { return now })
	engA, emA, _ := newLinkHost(t, account("a"), hub, hostOptions{})
	engB, emB, _ := newLinkHost(t, account("b"), hub, hostOptions{})
	process(t, engA, emA, privateLinkEvent("a", "u1", "/link"))
	code := codeFromReply(t, emA.last())
	now = now.Add(11 * time.Minute)
	process(t, engB, emB, privateLinkEvent("b", "u2", "/link redeem "+code))
	if !strings.Contains(emB.last(), "无效或已过期") {
		t.Fatalf("expired redeem reply = %q", emB.last())
	}
}

// TestLinkCodeRequiresPrivateChannel 回归 #379：关联码只能在私聊生成/兑换，
// 群聊回复绝不能包含可兑换的关联码，也不应留下关联码记录。
func TestLinkCodeRequiresPrivateChannel(t *testing.T) {
	base := state.NewMemory()
	hub := coreidentity.NewHub(base)
	engA, emA, _ := newLinkHost(t, account("a"), hub, hostOptions{})
	engB, emB, _ := newLinkHost(t, account("b"), hub, hostOptions{})

	process(t, engA, emA, linkEvent("a", "u1", "/link"))
	reply := emA.last()
	if codePattern.MatchString(reply) {
		t.Fatalf("group /link reply exposed a code: %q", reply)
	}
	if !strings.Contains(reply, "私聊") {
		t.Fatalf("group /link refusal reply = %q, want private-chat guidance", reply)
	}
	codes, err := base.List(context.Background(), "tenant:t/identity", "code:", 0)
	if err != nil {
		t.Fatalf("list link codes: %v", err)
	}
	if len(codes) != 0 {
		t.Fatalf("group /link created code records: %+v", codes)
	}
	if list, err := hub.Graph("t").List(context.Background(), "t", 0); err != nil || len(list) != 0 {
		t.Fatalf("group /link changed graph: %+v, %v", list, err)
	}

	// 即使事件 kind 声称私聊，带 IsGroup 标志的会话仍按群聊处理。
	mixed := linkEvent("a", "u1", "/link")
	mixed.Kind = event.KindPrivateMessage
	emA.texts = nil
	process(t, engA, emA, mixed)
	if codePattern.MatchString(emA.last()) {
		t.Fatalf("IsGroup event exposed a code: %q", emA.last())
	}

	// 私聊仍能正常生成关联码。
	emA.texts = nil
	process(t, engA, emA, privateLinkEvent("a", "u1", "/link"))
	code := codeFromReply(t, emA.last())

	// 在群聊中兑换同样被拒绝，且不会消耗关联码。
	process(t, engB, emB, linkEvent("b", "u2", "/link redeem "+code))
	if !strings.Contains(emB.last(), "私聊") || strings.Contains(emB.last(), "已关联") {
		t.Fatalf("group redeem reply = %q", emB.last())
	}
	// 同一关联码随后可在私聊中正常兑换。
	emB.texts = nil
	process(t, engB, emB, privateLinkEvent("b", "u2", "/link redeem "+code))
	if !strings.Contains(emB.last(), "已关联") {
		t.Fatalf("private redeem reply = %q", emB.last())
	}
}

// TestObserverCannotRedeemGroupLinkCode 回归 #379：受害者在群聊尝试 /link
// 不会暴露关联码；另一账号/UID 的观察者无法借此加入受害者主体。
func TestObserverCannotRedeemGroupLinkCode(t *testing.T) {
	ctx := context.Background()
	base := state.NewMemory()
	hub := coreidentity.NewHub(base)
	graph := hub.Graph("t")

	victim := mustLinkForTest(t, graph, "t", coreidentity.Link{Platform: "p", Account: "a", UID: "u1"})
	engA, emA, _ := newLinkHost(t, account("a"), hub, hostOptions{})
	engB, emB, _ := newLinkHost(t, account("b"), hub, hostOptions{})

	process(t, engA, emA, linkEvent("a", "u1", "/link"))
	reply := emA.last()
	code := codePattern.FindString(reply)
	if code != "" {
		t.Fatalf("group /link exposed redeemable code %q: %q", code, reply)
	}
	if !strings.Contains(reply, "私聊") {
		t.Fatalf("group /link reply = %q, want private-chat refusal", reply)
	}
	codes, err := base.List(ctx, "tenant:t/identity", "code:", 0)
	if err != nil {
		t.Fatalf("list link codes: %v", err)
	}
	if len(codes) != 0 {
		t.Fatalf("group /link left code records: %+v", codes)
	}

	// 观察者在自己的私聊里尝试兑换（若泄漏则用泄漏的码，否则使用格式合法的探测码）。
	probe := code
	if probe == "" {
		probe = "ABCD234567"
	}
	process(t, engB, emB, privateLinkEvent("b", "u2", "/link redeem "+probe))
	if !strings.Contains(emB.last(), "无效或已过期") {
		t.Fatalf("observer redeem reply = %q, want invalid code", emB.last())
	}
	if _, ok, err := graph.Resolve(ctx, "t", "p", "b", "u2"); err != nil || ok {
		t.Fatalf("observer joined a subject: ok=%v err=%v", ok, err)
	}
	gotVictim, ok, err := graph.Get(ctx, "t", victim.ID)
	if err != nil || !ok || len(gotVictim.Links) != 1 {
		t.Fatalf("victim subject changed: %+v, ok=%v, err=%v", gotVictim, ok, err)
	}
}

func mustLinkForTest(t *testing.T, graph coreidentity.Graph, tenant string, link coreidentity.Link) coreidentity.User {
	t.Helper()
	user, err := graph.Link(context.Background(), tenant, "", link)
	if err != nil {
		t.Fatalf("seed Link(%s): %v", link.Key(), err)
	}
	return user
}

// 确保测试没有意外依赖具体错误文本之外的错误值。
