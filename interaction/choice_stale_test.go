package interaction

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/fsm"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

func newChoiceEnv(t *testing.T, store state.Store) (*Router, *fsm.Manager) {
	t.Helper()
	if store == nil {
		store = state.NewMemory()
	}
	r := NewRouter(Options{Store: store, Tenant: "t", Platform: "test", Account: "a"})
	mgr := fsm.New(store)
	for _, name := range []string{"confirm", "other"} {
		if err := mgr.Register(fsm.Definition{
			Name: name, Initial: "idle", TTL: time.Hour,
			Handler: func(*engine.Context, *fsm.Session) error { return nil },
		}); err != nil {
			t.Fatalf("Register %s: %v", name, err)
		}
	}
	return r, mgr
}

func routeChoiceClick(t *testing.T, r *Router, em effect.Emitter, token, chat, user, dedup string) (Result, error) {
	t.Helper()
	ev := clickEvent(token, chat, user, "d-"+dedup, "i-"+dedup)
	return r.Route(engine.NewContext(context.Background(), ev, em))
}

func choiceValues(sess *fsm.Session) ([]string, bool) {
	choices, ok := PendingChoices(sess)
	if !ok {
		return nil, false
	}
	values := make([]string, 0, len(choices))
	for _, choice := range choices {
		values = append(values, choice.Value)
	}
	return values, true
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestAwaitChoiceStaleTokenAfterTextFallback538 验证文本兜底解决提示后，旧按钮
// token 只能得到 stale 拒绝，不会回滚或覆盖 FSM 状态（#538 原始问题 1）。
func TestAwaitChoiceStaleTokenAfterTextFallback538(t *testing.T) {
	store := state.NewMemory()
	r, mgr := newChoiceEnv(t, store)
	em := &captureEmitter{}
	c := engine.NewContext(context.Background(), groupEvent(), em)
	tokens, err := r.AwaitChoice(c, mgr, "confirm", AwaitChoiceOptions{
		Options: []Choice{{Value: "a", Label: "A"}, {Value: "b", Label: "B"}},
		TTL:     time.Minute,
		Buttons: true,
	})
	if err != nil {
		t.Fatalf("AwaitChoice: %v", err)
	}
	sess, err := mgr.Get(context.Background(), c, "confirm")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	value, ok, err := ApplyTextChoice(context.Background(), mgr, sess, "a")
	if err != nil || !ok || value != "a" {
		t.Fatalf("ApplyTextChoice = (%q, %v, %v), want (a, true, nil)", value, ok, err)
	}
	beforeEffects := len(em.snapshot())
	res, err := routeChoiceClick(t, r, em, tokens[1], "c1", "u1", "stale-after-text")
	if err != nil || res.Handled || res.Outcome != OutcomeStale || !errors.Is(res.Err, ErrChoiceStale) || res.Value != "" {
		t.Fatalf("stale click = %+v, %v; want OutcomeStale without handling", res, err)
	}
	reloaded, err := mgr.Get(context.Background(), c, "confirm")
	if err != nil {
		t.Fatalf("Get after stale click: %v", err)
	}
	if reloaded.State != "a" {
		t.Fatalf("state after stale click = %q, want a", reloaded.State)
	}
	if _, ok := PendingChoices(reloaded); ok {
		t.Fatal("stale click recreated pending choices")
	}
	if got := len(em.snapshot()); got != beforeEffects {
		t.Fatalf("stale click emitted effects: before=%d after=%d", beforeEffects, got)
	}
	// 同一旧 token 再次换平台交互 ID 点击也只能得到重放拒绝且不改状态。
	res, err = routeChoiceClick(t, r, em, tokens[1], "c1", "u1", "stale-replay")
	if err != nil || res.Handled || res.Outcome != OutcomeReplayed {
		t.Fatalf("replayed stale click = %+v, %v; want OutcomeReplayed", res, err)
	}
	reloaded, err = mgr.Get(context.Background(), c, "confirm")
	if err != nil || reloaded.State != "a" {
		t.Fatalf("state after replayed stale click = %+v, %v; want a", reloaded, err)
	}
}

// TestAwaitChoicePromptReplacementRevokesOldTokens538 验证新提示替换旧提示时旧
// token 被撤销，点击旧 token 不会应用旧值或删除新提示待选项，新 token 正常生效。
func TestAwaitChoicePromptReplacementRevokesOldTokens538(t *testing.T) {
	store := state.NewMemory()
	r, mgr := newChoiceEnv(t, store)
	em := &captureEmitter{}
	ctx := context.Background()
	c := engine.NewContext(ctx, groupEvent(), em)
	first, err := r.AwaitChoice(c, mgr, "confirm", AwaitChoiceOptions{
		Options: []Choice{{Value: "a", Label: "A"}, {Value: "b", Label: "B"}},
		TTL:     time.Minute,
		Buttons: true,
	})
	if err != nil {
		t.Fatalf("first AwaitChoice: %v", err)
	}
	sess, err := mgr.Get(ctx, c, "confirm")
	if err != nil {
		t.Fatalf("Get first: %v", err)
	}
	firstPending, ok := decodePendingChoice(sess.Data[pendingChoiceKey])
	if !ok || firstPending.Generation == "" || len(firstPending.Tokens) != 2 {
		t.Fatalf("first pending = %+v, %v; want generation and 2 tokens", firstPending, ok)
	}
	// 新提示使用相同选项值，验证同值跨提示仍通过代次与 token 区分。
	second, err := r.AwaitChoice(c, mgr, "confirm", AwaitChoiceOptions{
		Options: []Choice{{Value: "a", Label: "A2"}, {Value: "b", Label: "B2"}},
		TTL:     time.Minute,
		Buttons: true,
	})
	if err != nil {
		t.Fatalf("second AwaitChoice: %v", err)
	}
	sess, err = mgr.Get(ctx, c, "confirm")
	if err != nil {
		t.Fatalf("Get second: %v", err)
	}
	secondPending, ok := decodePendingChoice(sess.Data[pendingChoiceKey])
	if !ok || secondPending.Generation == "" || secondPending.Generation == firstPending.Generation {
		t.Fatalf("second pending generation = %q, first = %q", secondPending.Generation, firstPending.Generation)
	}
	// 旧调用方持有的会话视图/文本兜底不能把旧输入应用到代次已变化的新提示。
	oldView, err := mgr.Get(ctx, c, "confirm")
	if err != nil {
		t.Fatalf("Get old view: %v", err)
	}
	if _, err := mgr.Reload(ctx, oldView); err != nil {
		t.Fatalf("Reload old view: %v", err)
	}
	oldView.Set(pendingChoiceKey, mustPendingRaw(t, firstPending))
	if value, ok, err := ApplyTextChoice(ctx, mgr, oldView, "a"); err != nil || ok || value != "" {
		t.Fatalf("stale text view = (%q, %v, %v), want no match", value, ok, err)
	}
	sess, err = mgr.Get(ctx, c, "confirm")
	if err != nil {
		t.Fatalf("Get after stale text view: %v", err)
	}
	if sess.State != "idle" || !equalStrings(choiceValuesMust(t, sess), []string{"a", "b"}) {
		t.Fatalf("stale text view mutated new prompt: state=%q choices=%v", sess.State, choiceValuesMust(t, sess))
	}
	for _, token := range first {
		if _, err := r.Registry().Get(ctx, token); !errors.Is(err, ErrUnknown) {
			t.Fatalf("old token still persisted: err = %v, want ErrUnknown", err)
		}
	}
	for _, token := range first {
		res, err := routeChoiceClick(t, r, em, token, "c1", "u1", "old-"+token)
		if err != nil || res.Handled || res.Outcome != OutcomeUnknown {
			t.Fatalf("old token click = %+v, %v; want OutcomeUnknown no-op", res, err)
		}
	}
	reloaded, err := mgr.Get(ctx, c, "confirm")
	if err != nil {
		t.Fatalf("Get after old click: %v", err)
	}
	if reloaded.State != "idle" {
		t.Fatalf("state after old click = %q, want idle", reloaded.State)
	}
	values, ok := choiceValues(reloaded)
	if !ok || !equalStrings(values, []string{"a", "b"}) {
		t.Fatalf("new pending choices = %v, %v; want [a b]", values, ok)
	}
	res, err := routeChoiceClick(t, r, em, second[1], "c1", "u1", "new")
	if err != nil || !res.Handled || res.Outcome != OutcomeHandled || res.Value != "b" {
		t.Fatalf("new token click = %+v, %v; want handled b", res, err)
	}
	reloaded, err = mgr.Get(ctx, c, "confirm")
	if err != nil || reloaded.State != "b" {
		t.Fatalf("state after new click = %+v, %v; want b", reloaded, err)
	}
	if _, ok := PendingChoices(reloaded); ok {
		t.Fatal("pending choices not cleared after new click")
	}
	last, ok := em.last()
	if !ok || !strings.Contains(last.Message.Segments[0].Text, "已选择：B2") {
		t.Fatalf("confirmation after new click = %+v, %v", last, ok)
	}
}

// TestAwaitChoiceOldPromptTokenGenerationValidationWhenRevocationFails538 模拟
// 旧 token 删除失败（handler 仍存在），此时必须由 generation/token/选项校验
// 拒绝旧点击，不能修改新提示状态或删除新提示待选项。
func TestAwaitChoiceOldPromptTokenGenerationValidationWhenRevocationFails538(t *testing.T) {
	store := &hookStore{Store: state.NewMemory()}
	r, mgr := newChoiceEnv(t, store)
	em := &captureEmitter{}
	ctx := context.Background()
	c := engine.NewContext(ctx, groupEvent(), em)
	first, err := r.AwaitChoice(c, mgr, "confirm", AwaitChoiceOptions{
		Options: []Choice{{Value: "old-a", Label: "Old A"}, {Value: "old-b", Label: "Old B"}},
		TTL:     time.Minute,
		Buttons: true,
	})
	if err != nil {
		t.Fatalf("first AwaitChoice: %v", err)
	}
	deleteErr := errors.New("revoke delete failed")
	store.setDelete(func(namespace, key string) error {
		if namespace == Namespace && strings.HasPrefix(key, "token:") {
			return deleteErr
		}
		return nil
	})
	second, err := r.AwaitChoice(c, mgr, "confirm", AwaitChoiceOptions{
		Options: []Choice{{Value: "new-x", Label: "New X"}, {Value: "new-y", Label: "New Y"}},
		TTL:     time.Minute,
		Buttons: true,
	})
	if err != nil {
		t.Fatalf("second AwaitChoice after revoke failure: %v", err)
	}
	store.setDelete(nil)
	if _, err := r.Registry().Get(ctx, first[0]); err != nil {
		t.Fatalf("injected delete failure did not retain old record: %v", err)
	}
	res, err := routeChoiceClick(t, r, em, first[0], "c1", "u1", "stale-generation")
	if err != nil || res.Handled || res.Outcome != OutcomeStale || !errors.Is(res.Err, ErrChoiceStale) {
		t.Fatalf("old token with new pending = %+v, %v; want stale rejection", res, err)
	}
	sess, err := mgr.Get(ctx, c, "confirm")
	if err != nil {
		t.Fatalf("Get after stale generation click: %v", err)
	}
	if sess.State != "idle" {
		t.Fatalf("state after stale generation click = %q, want idle", sess.State)
	}
	values, ok := choiceValues(sess)
	if !ok || !equalStrings(values, []string{"new-x", "new-y"}) {
		t.Fatalf("new pending after stale click = %v, %v; want [new-x new-y]", values, ok)
	}
	res, err = routeChoiceClick(t, r, em, second[1], "c1", "u1", "new-valid")
	if err != nil || !res.Handled || res.Outcome != OutcomeHandled || res.Value != "new-y" {
		t.Fatalf("new token after stale click = %+v, %v; want handled new-y", res, err)
	}
	sess, err = mgr.Get(ctx, c, "confirm")
	if err != nil || sess.State != "new-y" {
		t.Fatalf("state after valid new click = %+v, %v; want new-y", sess, err)
	}
}

// TestAwaitChoiceReplacementSaveFailureKeepsPreviousPrompt538 验证保存新提示失败
// 时旧待选项、旧代次与旧 token 仍然有效，新 token 已回滚且不发送提示。
func TestAwaitChoiceReplacementSaveFailureKeepsPreviousPrompt538(t *testing.T) {
	store := &hookStore{Store: state.NewMemory()}
	r, mgr := newChoiceEnv(t, store)
	em := &captureEmitter{}
	ctx := context.Background()
	c := engine.NewContext(ctx, groupEvent(), em)
	first, err := r.AwaitChoice(c, mgr, "confirm", AwaitChoiceOptions{
		Options: []Choice{{Value: "a", Label: "A"}, {Value: "b", Label: "B"}},
		TTL:     time.Minute,
		Buttons: true,
	})
	if err != nil {
		t.Fatalf("first AwaitChoice: %v", err)
	}
	sess, err := mgr.Get(ctx, c, "confirm")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	beforePending, ok := decodePendingChoice(sess.Data[pendingChoiceKey])
	if !ok || beforePending.Generation == "" {
		t.Fatalf("before pending = %+v, %v", beforePending, ok)
	}
	beforeEffects := len(em.snapshot())
	saveErr := errors.New("replacement save failed")
	store.setCAS(func(namespace, key string, _, _ []byte) error {
		if namespace == "fsm" && strings.HasPrefix(key, "confirm/") {
			return saveErr
		}
		return nil
	})
	tokens, err := r.AwaitChoice(c, mgr, "confirm", AwaitChoiceOptions{
		Options: []Choice{{Value: "x", Label: "X"}, {Value: "y", Label: "Y"}},
		TTL:     time.Minute,
		Buttons: true,
	})
	store.setCAS(nil)
	if !errors.Is(err, saveErr) || tokens != nil {
		t.Fatalf("failed replacement = %v, %v; want save error", tokens, err)
	}
	if got := len(em.snapshot()); got != beforeEffects {
		t.Fatalf("failed replacement emitted prompt: before=%d after=%d", beforeEffects, got)
	}
	reloaded, err := mgr.Get(ctx, c, "confirm")
	if err != nil {
		t.Fatalf("Get after failed replacement: %v", err)
	}
	afterPending, ok := decodePendingChoice(reloaded.Data[pendingChoiceKey])
	if !ok || afterPending.Generation != beforePending.Generation || !equalStrings(choiceValuesMust(t, reloaded), []string{"a", "b"}) {
		t.Fatalf("previous pending not preserved: %+v, %v", afterPending, ok)
	}
	if items := store.remainingTokenRecords(t); len(items) != 2 {
		t.Fatalf("remaining token records = %d, want only 2 old tokens", len(items))
	}
	// 尝试生成的新 token 不应留在持久化后端。
	for _, token := range store.tokensPut() {
		if token == first[0] || token == first[1] {
			continue
		}
		res, err := routeChoiceClick(t, r, em, token, "c1", "u1", "orphan-"+token)
		if err != nil || res.Handled || res.Outcome != OutcomeUnknown {
			t.Fatalf("orphan replacement token route = %+v, %v; want unknown", res, err)
		}
	}
	res, err := routeChoiceClick(t, r, em, first[1], "c1", "u1", "old-still-valid")
	if err != nil || !res.Handled || res.Outcome != OutcomeHandled || res.Value != "b" {
		t.Fatalf("old token after failed replacement = %+v, %v; want handled b", res, err)
	}
}

func choiceValuesMust(t *testing.T, sess *fsm.Session) []string {
	t.Helper()
	values, ok := choiceValues(sess)
	if !ok {
		t.Fatal("pending choices missing")
	}
	return values
}

func mustPendingRaw(t *testing.T, pending pendingChoice) string {
	t.Helper()
	raw, err := jsonx.Marshal(pending)
	if err != nil {
		t.Fatalf("marshal pending: %v", err)
	}
	return string(raw)
}

// TestAwaitChoiceCanceledEmitRollsBackTokensAndKeepsPreviousPrompt538 验证发送
// 新提示时上下文取消/emit 失败会回滚新 token 并恢复旧提示，旧 token 继续可用。
func TestAwaitChoiceCanceledEmitRollsBackTokensAndKeepsPreviousPrompt538(t *testing.T) {
	store := &hookStore{Store: state.NewMemory()}
	r, mgr := newChoiceEnv(t, store)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	em := &cancelOnEmitEmitter{cancel: cancel}
	c := engine.NewContext(ctx, groupEvent(), em)
	first, err := r.AwaitChoice(c, mgr, "confirm", AwaitChoiceOptions{
		Options: []Choice{{Value: "a", Label: "A"}, {Value: "b", Label: "B"}},
		TTL:     time.Minute,
		Buttons: true,
	})
	if err != nil {
		t.Fatalf("first AwaitChoice: %v", err)
	}
	em.armCancel()
	tokens, err := r.AwaitChoice(c, mgr, "confirm", AwaitChoiceOptions{
		Options: []Choice{{Value: "x", Label: "X"}, {Value: "y", Label: "Y"}},
		TTL:     time.Minute,
		Buttons: true,
	})
	if !errors.Is(err, context.Canceled) || tokens != nil {
		t.Fatalf("canceled replacement = %v, %v; want context.Canceled", tokens, err)
	}
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("context error = %v, want canceled", ctx.Err())
	}
	reloaded, err := mgr.Get(context.Background(), c, "confirm")
	if err != nil {
		t.Fatalf("Get after canceled emit: %v", err)
	}
	if reloaded.State != "idle" || !equalStrings(choiceValuesMust(t, reloaded), []string{"a", "b"}) {
		t.Fatalf("previous prompt not restored: state=%q values=%v", reloaded.State, choiceValuesMust(t, reloaded))
	}
	if items := store.remainingTokenRecords(t); len(items) != 2 {
		t.Fatalf("remaining token records after rollback = %d, want 2", len(items))
	}
	var newTokens []string
	for _, token := range store.tokensPut() {
		if token == first[0] || token == first[1] {
			continue
		}
		newTokens = append(newTokens, token)
	}
	if len(newTokens) != 2 {
		t.Fatalf("new tokens attempted = %v, want 2", newTokens)
	}
	for _, token := range newTokens {
		res, err := routeChoiceClick(t, r, &captureEmitter{}, token, "c1", "u1", "canceled-"+token)
		if err != nil || res.Handled || res.Outcome != OutcomeUnknown {
			t.Fatalf("canceled replacement token route = %+v, %v; want unknown", res, err)
		}
	}
	var old []string
	for _, token := range first {
		res, err := routeChoiceClick(t, r, &captureEmitter{}, token, "c1", "u1", "old-"+token)
		if err == nil && res.Handled {
			old = append(old, res.Value)
		}
	}
	if len(old) != 1 || old[0] != "a" {
		t.Fatalf("old prompt tokens after canceled replacement = %v, want [a]", old)
	}
}

type cancelOnEmitEmitter struct {
	cancel context.CancelFunc
	armed  atomic.Bool
}

func (e *cancelOnEmitEmitter) Emit(ctx context.Context, _ effect.Effect) error {
	if e.armed.Swap(false) {
		e.cancel()
		return ctx.Err()
	}
	return nil
}

func (e *cancelOnEmitEmitter) armCancel() { e.armed.Store(true) }

// TestAwaitChoiceRestartPersistenceOnlyMatchingTokens538 使用真实 SQLite 后端
// 模拟重启：持久化待选 JSON 有效，旧代次 token 不能修改会话；重启后新提示
// 正确撤销旧记录并接受新 token。
func TestAwaitChoiceRestartPersistenceOnlyMatchingTokens538(t *testing.T) {
	path := t.TempDir() + "/state.db"
	ctx := context.Background()
	st1, err := sqlitestore.Open(sqlitestore.Config{Path: path})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	r1, mgr1 := newChoiceEnv(t, st1)
	em1 := &captureEmitter{}
	c1 := engine.NewContext(ctx, groupEvent(), em1)
	first, err := r1.AwaitChoice(c1, mgr1, "confirm", AwaitChoiceOptions{
		Options: []Choice{{Value: "a", Label: "A"}, {Value: "b", Label: "B"}},
		TTL:     time.Minute,
		Buttons: true,
	})
	if err != nil {
		t.Fatalf("first AwaitChoice: %v", err)
	}
	second, err := r1.AwaitChoice(c1, mgr1, "confirm", AwaitChoiceOptions{
		Options: []Choice{{Value: "a", Label: "A2"}, {Value: "b", Label: "B2"}},
		TTL:     time.Minute,
		Buttons: true,
	})
	if err != nil {
		t.Fatalf("second AwaitChoice: %v", err)
	}
	sess, err := mgr1.Get(ctx, c1, "confirm")
	if err != nil {
		t.Fatalf("Get before restart: %v", err)
	}
	rawPending := sess.Data[pendingChoiceKey]
	encoded, ok := rawPending.(string)
	if !ok || encoded == "" {
		t.Fatalf("persisted pending data = %#v, want JSON string", rawPending)
	}
	var schema map[string]any
	if err := jsonx.Unmarshal([]byte(encoded), &schema); err != nil {
		t.Fatalf("pending JSON invalid: %v (%q)", err, encoded)
	}
	gen, _ := schema["generation"].(string)
	if gen == "" {
		t.Fatalf("persisted generation missing: %v", schema)
	}
	pending, ok := decodePendingChoice(encoded)
	if !ok || pending.Generation != gen || len(pending.Tokens) != 2 {
		t.Fatalf("persisted pending = %+v, %v; want generation and 2 tokens", pending, ok)
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("close sqlite: %v", err)
	}

	st2, err := sqlitestore.Open(sqlitestore.Config{Path: path})
	if err != nil {
		t.Fatalf("reopen sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st2.Close() })
	r2, mgr2 := newChoiceEnv(t, st2)
	em2 := &captureEmitter{}
	c2 := engine.NewContext(ctx, groupEvent(), em2)
	reloaded, err := mgr2.Get(ctx, c2, "confirm")
	if err != nil {
		t.Fatalf("Get after restart: %v", err)
	}
	if reloaded.State != "idle" || !equalStrings(choiceValuesMust(t, reloaded), []string{"a", "b"}) {
		t.Fatalf("session after restart = %+v", reloaded)
	}
	reloadedPending, ok := decodePendingChoice(reloaded.Data[pendingChoiceKey])
	if !ok || reloadedPending.Generation != gen {
		t.Fatalf("pending generation after restart = %q, want %q", reloadedPending.Generation, gen)
	}
	// 重启前已被撤销的旧 token 记录不存在。
	res, err := routeChoiceClick(t, r2, em2, first[0], "c1", "u1", "restart-old-revoked")
	if err != nil || res.Handled || res.Outcome != OutcomeUnknown {
		t.Fatalf("old revoked token after restart = %+v, %v; want unknown", res, err)
	}
	// 重启后 handler 闭包未恢复：记录有效但按 no_handler 拒绝，不消费且不改状态。
	res, err = routeChoiceClick(t, r2, em2, second[0], "c1", "u1", "restart-no-handler")
	if err != nil || res.Handled || res.Outcome != OutcomeNoHandler {
		t.Fatalf("persisted token without handler = %+v, %v; want no_handler", res, err)
	}
	reloaded, err = mgr2.Get(ctx, c2, "confirm")
	if err != nil || reloaded.State != "idle" || !equalStrings(choiceValuesMust(t, reloaded), []string{"a", "b"}) {
		t.Fatalf("session mutated by no_handler click: %+v, %v", reloaded, err)
	}
	third, err := r2.AwaitChoice(c2, mgr2, "confirm", AwaitChoiceOptions{
		Options: []Choice{{Value: "c", Label: "C"}, {Value: "d", Label: "D"}},
		TTL:     time.Minute,
		Buttons: true,
	})
	if err != nil {
		t.Fatalf("third AwaitChoice after restart: %v", err)
	}
	res, err = routeChoiceClick(t, r2, em2, second[1], "c1", "u1", "restart-old-second")
	if err != nil || res.Handled || res.Outcome != OutcomeUnknown {
		t.Fatalf("old prompt token after new prompt = %+v, %v; want unknown", res, err)
	}
	res, err = routeChoiceClick(t, r2, em2, third[0], "c1", "u1", "restart-new")
	if err != nil || !res.Handled || res.Value != "c" {
		t.Fatalf("new token after restart = %+v, %v; want handled c", res, err)
	}
	reloaded, err = mgr2.Get(ctx, c2, "confirm")
	if err != nil || reloaded.State != "c" {
		t.Fatalf("state after new token = %+v, %v; want c", reloaded, err)
	}
}

// TestAwaitChoicePersistsGenerationAndTokenBindings538 验证持久化 pending JSON
// 与 token 记录包含 generation/选项绑定，且状态始终是可解析的合法 JSON。
func TestAwaitChoicePersistsGenerationAndTokenBindings538(t *testing.T) {
	store := state.NewMemory()
	r, mgr := newChoiceEnv(t, store)
	em := &captureEmitter{}
	ctx := context.Background()
	c := engine.NewContext(ctx, groupEvent(), em)
	tokens, err := r.AwaitChoice(c, mgr, "confirm", AwaitChoiceOptions{
		Options: []Choice{{Value: "a", Label: "A"}, {Value: "b", Label: "B"}},
		TTL:     time.Minute,
		Buttons: true,
	})
	if err != nil {
		t.Fatalf("AwaitChoice: %v", err)
	}
	rawSession, err := store.Get(ctx, "fsm", "confirm/c1/u1")
	if err != nil {
		t.Fatalf("Get persisted session: %v", err)
	}
	var stored fsm.Session
	if err := jsonx.Unmarshal(rawSession, &stored); err != nil {
		t.Fatalf("persisted session invalid JSON: %v", err)
	}
	if stored.State != "idle" {
		t.Fatalf("persisted state = %q, want idle", stored.State)
	}
	rawPending, ok := stored.Data[pendingChoiceKey].(string)
	if !ok {
		t.Fatalf("persisted pending value = %#v, want string", stored.Data[pendingChoiceKey])
	}
	var schema map[string]any
	if err := jsonx.Unmarshal([]byte(rawPending), &schema); err != nil {
		t.Fatalf("pending JSON invalid: %v", err)
	}
	gen, _ := schema["generation"].(string)
	if gen == "" {
		t.Fatalf("pending schema generation = %#v", schema["generation"])
	}
	options, ok := schema["options"].([]any)
	if !ok || len(options) != 2 {
		t.Fatalf("pending schema options = %#v", schema["options"])
	}
	tokenList, ok := schema["tokens"].([]any)
	if !ok || len(tokenList) != 2 {
		t.Fatalf("pending schema tokens = %#v", schema["tokens"])
	}
	for i, token := range tokens {
		rec, err := r.Registry().Get(ctx, token)
		if err != nil {
			t.Fatalf("Get token %d: %v", i, err)
		}
		if rec.ChoiceGeneration != gen || rec.ChoiceIndex != i || rec.Payload != []string{"a", "b"}[i] {
			t.Fatalf("token %d record = %+v, want generation=%q index=%d", i, rec, gen, i)
		}
	}
	sess, err := mgr.Get(ctx, c, "confirm")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	value, ok, err := ApplyTextChoice(ctx, mgr, sess, "2")
	if err != nil || !ok || value != "b" {
		t.Fatalf("ApplyTextChoice = (%q, %v, %v), want (b, true, nil)", value, ok, err)
	}
	rawSession, err = store.Get(ctx, "fsm", "confirm/c1/u1")
	if err != nil {
		t.Fatalf("Get persisted session after text: %v", err)
	}
	var after fsm.Session
	if err := jsonx.Unmarshal(rawSession, &after); err != nil {
		t.Fatalf("persisted session after text invalid JSON: %v", err)
	}
	if after.State != "b" {
		t.Fatalf("persisted state after text = %q, want b", after.State)
	}
	if _, ok := after.Data[pendingChoiceKey]; ok {
		t.Fatalf("persisted pending choice not cleared after text: %#v", after.Data)
	}
}

// TestAwaitChoiceStaleTokenMultiChatAndMachineIsolation538 验证同账号多会话、
// 多 machine 的待选项与 stale 拒绝互不干扰。
func TestAwaitChoiceStaleTokenMultiChatAndMachineIsolation538(t *testing.T) {
	store := state.NewMemory()
	r, mgr := newChoiceEnv(t, store)
	em := &captureEmitter{}
	ctx := context.Background()
	ev1 := groupEvent()
	c1 := engine.NewContext(ctx, ev1, em)
	ev2 := groupEvent()
	ev2.Chat.ID = "c2"
	c2 := engine.NewContext(ctx, ev2, em)
	tokens1, err := r.AwaitChoice(c1, mgr, "confirm", AwaitChoiceOptions{
		Options: []Choice{{Value: "a", Label: "A"}, {Value: "b", Label: "B"}},
		TTL:     time.Minute,
		Buttons: true,
	})
	if err != nil {
		t.Fatalf("chat1 AwaitChoice: %v", err)
	}
	tokens2, err := r.AwaitChoice(c2, mgr, "confirm", AwaitChoiceOptions{
		Options: []Choice{{Value: "x", Label: "X"}, {Value: "y", Label: "Y"}},
		TTL:     time.Minute,
		Buttons: true,
	})
	if err != nil {
		t.Fatalf("chat2 AwaitChoice: %v", err)
	}
	tokensOther, err := r.AwaitChoice(c1, mgr, "other", AwaitChoiceOptions{
		Options: []Choice{{Value: "m", Label: "M"}, {Value: "n", Label: "N"}},
		TTL:     time.Minute,
		Buttons: true,
	})
	if err != nil {
		t.Fatalf("other machine AwaitChoice: %v", err)
	}
	// 跨会话点击 chat2 的 token：绑定校验必须拒绝且不影响任何会话。
	res, err := routeChoiceClick(t, r, em, tokens2[0], "c1", "u1", "cross-chat")
	if err != nil || res.Handled || res.Outcome != OutcomeWrongChat {
		t.Fatalf("cross-chat click = %+v, %v; want wrong_chat", res, err)
	}
	res, err = routeChoiceClick(t, r, em, tokens1[1], "c1", "u1", "chat1")
	if err != nil || !res.Handled || res.Value != "b" {
		t.Fatalf("chat1 click = %+v, %v; want handled b", res, err)
	}
	sess1, err := mgr.Get(ctx, c1, "confirm")
	if err != nil || sess1.State != "b" {
		t.Fatalf("chat1 session = %+v, %v; want b", sess1, err)
	}
	sess2, err := mgr.Get(ctx, c2, "confirm")
	if err != nil || sess2.State != "idle" || !equalStrings(choiceValuesMust(t, sess2), []string{"x", "y"}) {
		t.Fatalf("chat2 session after chat1 click = %+v, %v", sess2, err)
	}
	other, err := mgr.Get(ctx, c1, "other")
	if err != nil || other.State != "idle" || !equalStrings(choiceValuesMust(t, other), []string{"m", "n"}) {
		t.Fatalf("other machine session = %+v, %v", other, err)
	}
	res, err = routeChoiceClick(t, r, em, tokens2[1], "c2", "u1", "chat2")
	if err != nil || !res.Handled || res.Value != "y" {
		t.Fatalf("chat2 click = %+v, %v; want handled y", res, err)
	}
	res, err = routeChoiceClick(t, r, em, tokensOther[0], "c1", "u1", "other")
	if err != nil || !res.Handled || res.Value != "m" {
		t.Fatalf("other machine click = %+v, %v; want handled m", res, err)
	}
	sess2, err = mgr.Get(ctx, c2, "confirm")
	if err != nil || sess2.State != "y" {
		t.Fatalf("chat2 final state = %+v, %v; want y", sess2, err)
	}
	other, err = mgr.Get(ctx, c1, "other")
	if err != nil || other.State != "m" {
		t.Fatalf("other machine final state = %+v, %v; want m", other, err)
	}
}

// TestAwaitChoiceConcurrentClicksAndPromptChangesOnlyOneTransition538 使用启动
// 屏障并发执行点击/新提示/文本兜底，验证最终状态可线性化为仅一个状态推进生效，
// 且不会出现两个操作都成功或互相覆盖待选数据（#538）。
func TestAwaitChoiceConcurrentClicksAndPromptChangesOnlyOneTransition538(t *testing.T) {
	ctx := context.Background()

	t.Run("concurrent clicks on same prompt", func(t *testing.T) {
		store := state.NewMemory()
		r, mgr := newChoiceEnv(t, store)
		em := &captureEmitter{}
		c := engine.NewContext(ctx, groupEvent(), em)
		tokens, err := r.AwaitChoice(c, mgr, "confirm", AwaitChoiceOptions{
			Options: []Choice{{Value: "a", Label: "A"}, {Value: "b", Label: "B"}},
			TTL:     time.Minute,
			Buttons: true,
		})
		if err != nil {
			t.Fatalf("AwaitChoice: %v", err)
		}
		type outcome struct {
			res Result
			err error
		}
		start := make(chan struct{})
		results := make(chan outcome, 2)
		var wg sync.WaitGroup
		for i, token := range tokens {
			wg.Add(1)
			go func(i int, token string) {
				defer wg.Done()
				<-start
				ev := clickEvent(token, "c1", "u1", "d-click-"+string(rune('a'+i)), "i-click-"+string(rune('a'+i)))
				res, err := r.Route(engine.NewContext(ctx, ev, em))
				results <- outcome{res, err}
			}(i, token)
		}
		close(start)
		wg.Wait()
		close(results)
		var handled, stale int
		var winner string
		for got := range results {
			if got.err != nil {
				t.Fatalf("click error: %v", got.err)
			}
			switch {
			case got.res.Handled && got.res.Outcome == OutcomeHandled:
				handled++
				winner = got.res.Value
			case !got.res.Handled && got.res.Outcome == OutcomeStale:
				stale++
			default:
				t.Fatalf("unexpected click result: %+v", got.res)
			}
		}
		if handled != 1 || stale != 1 {
			t.Fatalf("handled=%d stale=%d, want 1/1", handled, stale)
		}
		sess, err := mgr.Get(ctx, c, "confirm")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if sess.State != winner {
			t.Fatalf("final state = %q, want winner %q", sess.State, winner)
		}
		if _, ok := PendingChoices(sess); ok {
			t.Fatal("pending choices not cleared after winning click")
		}
		if got := len(em.snapshot()); got != 2 {
			t.Fatalf("effects = %d, want 2 (prompt + one confirmation)", got)
		}
	})

	t.Run("click races new prompt replacement", func(t *testing.T) {
		store := state.NewMemory()
		r, mgr := newChoiceEnv(t, store)
		em := &captureEmitter{}
		c := engine.NewContext(ctx, groupEvent(), em)
		first, err := r.AwaitChoice(c, mgr, "confirm", AwaitChoiceOptions{
			Options: []Choice{{Value: "old-a", Label: "Old A"}, {Value: "old-b", Label: "Old B"}},
			TTL:     time.Minute,
			Buttons: true,
		})
		if err != nil {
			t.Fatalf("first AwaitChoice: %v", err)
		}
		start := make(chan struct{})
		clickDone := make(chan struct {
			res Result
			err error
		}, 1)
		replaceDone := make(chan struct {
			tokens []string
			err    error
		}, 1)
		go func() {
			<-start
			ev := clickEvent(first[0], "c1", "u1", "d-old-click", "i-old-click")
			res, err := r.Route(engine.NewContext(ctx, ev, em))
			clickDone <- struct {
				res Result
				err error
			}{res, err}
		}()
		go func() {
			<-start
			tokens, err := r.AwaitChoice(c, mgr, "confirm", AwaitChoiceOptions{
				Options: []Choice{{Value: "new-x", Label: "New X"}, {Value: "new-y", Label: "New Y"}},
				TTL:     time.Minute,
				Buttons: true,
			})
			replaceDone <- struct {
				tokens []string
				err    error
			}{tokens, err}
		}()
		close(start)
		clicked := <-clickDone
		replaced := <-replaceDone
		if clicked.err != nil || replaced.err != nil || len(replaced.tokens) != 2 {
			t.Fatalf("race results: click=%+v,%v replace=%+v,%v", clicked.res, clicked.err, replaced.tokens, replaced.err)
		}
		if clicked.res.Handled && clicked.res.Value != "old-a" {
			t.Fatalf("handled click value = %q, want old-a", clicked.res.Value)
		}
		// 并发替换期间旧 handler 可能已撤销而记录尚未删除，此时 Route 安全返回 no_handler（无状态变更，#622）。
		if !clicked.res.Handled && clicked.res.Outcome != OutcomeStale && clicked.res.Outcome != OutcomeUnknown && clicked.res.Outcome != OutcomeNoHandler {
			t.Fatalf("rejected click outcome = %+v, want stale, unknown or no_handler", clicked.res)
		}
		wantState := "idle"
		if clicked.res.Handled {
			wantState = "old-a"
		}
		sess, err := mgr.Get(ctx, c, "confirm")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if sess.State != wantState || !equalStrings(choiceValuesMust(t, sess), []string{"new-x", "new-y"}) {
			t.Fatalf("session after race = state %q pending %v, want %q with new prompt", sess.State, choiceValuesMust(t, sess), wantState)
		}
		res, err := routeChoiceClick(t, r, em, replaced.tokens[1], "c1", "u1", "new-valid")
		if err != nil || !res.Handled || res.Value != "new-y" {
			t.Fatalf("new prompt token after race = %+v, %v; want handled new-y", res, err)
		}
	})

	t.Run("click races text fallback", func(t *testing.T) {
		store := state.NewMemory()
		r, mgr := newChoiceEnv(t, store)
		em := &captureEmitter{}
		c := engine.NewContext(ctx, groupEvent(), em)
		tokens, err := r.AwaitChoice(c, mgr, "confirm", AwaitChoiceOptions{
			Options: []Choice{{Value: "a", Label: "A"}, {Value: "b", Label: "B"}},
			TTL:     time.Minute,
			Buttons: true,
		})
		if err != nil {
			t.Fatalf("AwaitChoice: %v", err)
		}
		sess, err := mgr.Get(ctx, c, "confirm")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		start := make(chan struct{})
		clickDone := make(chan struct {
			res Result
			err error
		}, 1)
		textDone := make(chan struct {
			value string
			ok    bool
			err   error
		}, 1)
		go func() {
			<-start
			ev := clickEvent(tokens[0], "c1", "u1", "d-click-text-race", "i-click-text-race")
			res, err := r.Route(engine.NewContext(ctx, ev, em))
			clickDone <- struct {
				res Result
				err error
			}{res, err}
		}()
		go func() {
			<-start
			value, ok, err := ApplyTextChoice(ctx, mgr, sess, "b")
			textDone <- struct {
				value string
				ok    bool
				err   error
			}{value, ok, err}
		}()
		close(start)
		clicked := <-clickDone
		text := <-textDone
		if clicked.err != nil || text.err != nil {
			t.Fatalf("race errors: click=%v text=%v", clicked.err, text.err)
		}
		wantState := ""
		switch {
		case clicked.res.Handled && clicked.res.Value == "a":
			if text.ok || text.value != "" {
				t.Fatalf("text fallback also succeeded: %+v (click=%+v)", text, clicked.res)
			}
			wantState = "a"
		case !clicked.res.Handled && clicked.res.Outcome == OutcomeStale:
			if !text.ok || text.value != "b" {
				t.Fatalf("text fallback did not win race: %+v (click=%+v)", text, clicked.res)
			}
			wantState = "b"
		default:
			t.Fatalf("unexpected race outcome: click=%+v text=%+v", clicked.res, text)
		}
		reloaded, err := mgr.Get(ctx, c, "confirm")
		if err != nil {
			t.Fatalf("Get after race: %v", err)
		}
		if reloaded.State != wantState {
			t.Fatalf("state after race = %q, want %q", reloaded.State, wantState)
		}
		if _, ok := PendingChoices(reloaded); ok {
			t.Fatal("pending choices not cleared after race")
		}
	})
}
