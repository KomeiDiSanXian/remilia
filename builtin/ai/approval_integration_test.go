package ai

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/interaction"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func approvalTestFactory(onHandler func()) plugin.Factory {
	return aiToolTestPluginFactory("approvalp", func(pctx *plugin.Context) (any, error) {
		danger := coreai.Tool{
			Name:             "danger",
			Description:      "敏感工具",
			Schema:           jsonx.RawMessage(`{"type":"object","properties":{"secret":{"type":"string"}}}`),
			Permission:       "ai.tool.approvalp.danger",
			RequiresApproval: true,
		}
		if err := pctx.AITools.Register(danger, coreai.ToolExecutorFunc(func(_ context.Context, _ jsonx.RawMessage) (string, error) {
			onHandler()
			return "approved-result", nil
		})); err != nil {
			return nil, err
		}
		gateStarted := make(chan struct{})
		gateRelease := make(chan struct{})
		gate := coreai.Tool{
			Name:             "gate",
			Permission:       "ai.tool.approvalp.gate",
			RequiresApproval: true,
		}
		if err := pctx.AITools.Register(gate, coreai.ToolExecutorFunc(func(_ context.Context, _ jsonx.RawMessage) (string, error) {
			onHandler()
			close(gateStarted)
			<-gateRelease
			return "gate-result", nil
		})); err != nil {
			return nil, err
		}
		_ = gateStarted
		_ = gateRelease

		cmdDef := command.Definition{
			Name:        "approvalcmd",
			Summary:     "需要审批的命令",
			Permissions: []string{"command:approvalcmd"},
			Arguments:   []command.Argument{{Name: "value", Type: command.ArgText, Required: true}},
			Tool: &command.ToolSpec{
				Name:            "cmd_approvalcmd",
				Description:     "需要审批的命令工具",
				Permission:      "ai.tool.cmd.approvalcmd",
				RequireApproval: true,
			},
		}
		cmdHandler := func(c *engine.Context) error {
			onHandler()
			inv, _ := c.Invocation()
			def, _ := c.Definition()
			bound, _ := def.Bind(inv)
			value, _ := bound.String("value")
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "cmd-approved:" + value})
		}
		for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
			pctx.Engine.OnDefinition(kind, cmdDef).ID("approvalp/cmd/" + string(kind)).Handle(cmdHandler)
		}
		return "approvalp", nil
	})
}

func takeApprovalPrompt(t *testing.T, em *captureEmitter) (approveToken, denyToken string, promptText string) {
	t.Helper()
	var promptEffects []effect.Effect
	for _, eff := range em.snapshot() {
		if len(eff.Message.Buttons) > 0 {
			promptEffects = append(promptEffects, eff)
		}
	}
	if len(promptEffects) != 1 {
		t.Fatalf("approval prompt effects = %d, want 1 (all=%+v)", len(promptEffects), em.snapshot())
	}
	eff := promptEffects[0]
	if len(eff.Message.Buttons) != 2 {
		t.Fatalf("approval buttons = %+v, want 2", eff.Message.Buttons)
	}
	for _, button := range eff.Message.Buttons {
		switch button.Label {
		case "批准":
			approveToken = button.ID
		case "拒绝":
			denyToken = button.ID
		}
	}
	if approveToken == "" || denyToken == "" || approveToken == denyToken {
		t.Fatalf("approval tokens approve=%q deny=%q", approveToken, denyToken)
	}
	return approveToken, denyToken, eff.Message.Markdown
}

func TestAIApprovalFlowApproveDenyReplayAndAuditShape(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	var calls atomic.Int32
	var argsMu sync.Mutex
	var dangerArgs string
	factory := aiToolTestPluginFactory("approvalp", func(pctx *plugin.Context) (any, error) {
		tool := coreai.Tool{
			Name:             "danger",
			Description:      "敏感工具",
			Schema:           jsonx.RawMessage(`{"type":"object","properties":{"secret":{"type":"string"}}}`),
			Permission:       "ai.tool.approvalp.danger",
			RequiresApproval: true,
		}
		if err := pctx.AITools.Register(tool, coreai.ToolExecutorFunc(func(_ context.Context, raw jsonx.RawMessage) (string, error) {
			calls.Add(1)
			argsMu.Lock()
			dangerArgs = string(raw)
			argsMu.Unlock()
			return "approved-result", nil
		})); err != nil {
			return nil, err
		}
		return "approvalp", nil
	})
	store := state.NewMemory()
	eng, h, em, p := startAIToolHost(t, map[string]any{
		"provider":        "echo",
		"stream":          false,
		"max_tool_rounds": 2,
		"tools":           map[string]any{"approval": map[string]any{"ttl": "5m"}},
	}, aiToolHostOptions{extras: []plugin.Factory{factory}, store: store, now: nowFn})
	if h.AITools() == nil {
		t.Fatal("tool hub missing")
	}
	var auditMu sync.Mutex
	var audits []plugin.AuditRecord
	p.audit = func(rec plugin.AuditRecord) {
		auditMu.Lock()
		audits = append(audits, rec)
		auditMu.Unlock()
	}
	takeAudits := func() []plugin.AuditRecord {
		auditMu.Lock()
		defer auditMu.Unlock()
		out := append([]plugin.AuditRecord(nil), audits...)
		audits = nil
		return out
	}
	grantPermission(t, eng, em, "u", permissionUse)
	grantPermission(t, eng, em, "u", "ai.tool.approvalp.danger")
	const secretArg = "ARG-SECRET-435"
	em.reset()
	processEvent(t, eng, em, aiEvent("danger-call", "g", "u", `/ai [[tool:plugin_approvalp_danger {\"secret\":\"`+secretArg+`\"}]]`))
	if calls.Load() != 0 {
		t.Fatalf("sensitive tool executed before approval: %d", calls.Load())
	}
	approveToken, denyToken, promptText := takeApprovalPrompt(t, em)
	if strings.Contains(promptText, secretArg) || strings.Contains(em.text(), secretArg) {
		t.Fatalf("approval prompt/reply leaked secret args: %q", em.text())
	}
	pendingAudits := takeAudits()
	if len(pendingAudits) != 1 || pendingAudits[0].Action != "ai.tool" || pendingAudits[0].Content != "plugin_approvalp_danger" || pendingAudits[0].Meta["status"] != "approval_pending" {
		t.Fatalf("pending audits = %+v", pendingAudits)
	}
	if len(pendingAudits[0].Meta) != 2 || strings.Contains(fmt.Sprint(pendingAudits[0]), secretArg) {
		t.Fatalf("pending audit leaked args or extra meta: %+v", pendingAudits[0])
	}

	// 交互 token 记录持久化在既有 interaction namespace：单次、绑定 user/chat、TTL、不含秘密参数。
	items, err := store.List(ctx, interaction.Namespace, "token:", 10)
	if err != nil || len(items) == 0 {
		t.Fatalf("interaction token state = (%+v, %v)", items, err)
	}
	for _, item := range items {
		if strings.Contains(string(item.Value), secretArg) {
			t.Fatalf("persisted interaction token leaked arg: %s", item.Value)
		}
	}
	approveKey := interaction.Key(approveToken)
	raw, err := store.Get(ctx, interaction.Namespace, approveKey)
	if err != nil {
		t.Fatalf("get approve record: %v", err)
	}
	var approveRec interaction.Record
	if err := jsonx.Unmarshal(raw, &approveRec); err != nil {
		t.Fatalf("decode approve record: %v", err)
	}
	if !approveRec.SingleUse || approveRec.Chat != "g" || approveRec.User != "u" || approveRec.Payload != "approve" {
		t.Fatalf("approve record = %+v", approveRec)
	}
	if wantExpire := now.Add(5 * time.Minute); !approveRec.Expires.Equal(wantExpire) {
		t.Fatalf("approve expires = %v, want %v", approveRec.Expires, wantExpire)
	}
	// token 记录不含秘密参数；待审批请求状态独立保存在 interaction namespace 的
	// approval:<request_key>（可恢复审批，#559），终态清空参数。
	for _, ns := range []string{"approval", "ai.approval"} {
		if keys, err := store.List(ctx, ns, "", 10); err == nil && len(keys) > 0 {
			t.Fatalf("unexpected approval state namespace %q: %+v", ns, keys)
		}
	}

	// 批准：执行一次 handler、返回结果并审计 ok。
	em.reset()
	processEvent(t, eng, em, aiInteractionEvent("approve-click", "g", "u", approveToken))
	if calls.Load() != 1 {
		t.Fatalf("approved handler calls = %d, want 1", calls.Load())
	}
	argsMu.Lock()
	gotArgs := dangerArgs
	argsMu.Unlock()
	if gotArgs != `{"secret":"`+secretArg+`"}` {
		t.Fatalf("approved handler args = %q", gotArgs)
	}
	if !strings.Contains(em.text(), "工具 plugin_approvalp_danger 执行结果") || !strings.Contains(em.text(), "approved-result") {
		t.Fatalf("approval result reply = %q", em.text())
	}
	okAudits := takeAudits()
	if len(okAudits) != 1 || okAudits[0].Meta["status"] != "ok" || strings.Contains(fmt.Sprint(okAudits[0]), secretArg) {
		t.Fatalf("approved audits = %+v", okAudits)
	}

	// 重放同一 token：不执行、不产生新结果，审计 approval_replayed。
	em.reset()
	processEvent(t, eng, em, aiInteractionEvent("replay-click", "g", "u", approveToken))
	if calls.Load() != 1 {
		t.Fatalf("replayed token executed handler: %d", calls.Load())
	}
	if strings.Contains(em.text(), "approved-result") {
		t.Fatalf("replay produced result: %q", em.text())
	}
	replayAudits := takeAudits()
	if len(replayAudits) != 1 || replayAudits[0].Meta["status"] != "approval_replayed" {
		t.Fatalf("replay audits = %+v", replayAudits)
	}

	// 拒绝流程：点击拒绝不执行 handler，审计 approval_denied；另一个 token 之后失效。
	em.reset()
	processEvent(t, eng, em, aiEvent("deny-call", "g", "u", `/ai [[tool:plugin_approvalp_danger {\"secret\":\"x\"}]]`))
	approve2, deny2, _ := takeApprovalPrompt(t, em)
	_ = takeAudits()
	em.reset()
	processEvent(t, eng, em, aiInteractionEvent("deny-click", "g", "u", deny2))
	if calls.Load() != 1 {
		t.Fatalf("deny click executed handler: %d", calls.Load())
	}
	if !strings.Contains(em.text(), "已拒绝工具调用") {
		t.Fatalf("deny reply = %q", em.text())
	}
	denyAudits := takeAudits()
	if len(denyAudits) != 1 || denyAudits[0].Meta["status"] != "approval_denied" {
		t.Fatalf("deny audits = %+v", denyAudits)
	}
	em.reset()
	processEvent(t, eng, em, aiInteractionEvent("approve-after-deny", "g", "u", approve2))
	if calls.Load() != 1 {
		t.Fatalf("approve after deny executed handler: %d", calls.Load())
	}
	afterDenyAudits := takeAudits()
	if len(afterDenyAudits) != 1 || afterDenyAudits[0].Meta["status"] != "approval_replayed" {
		t.Fatalf("approve after deny audits = %+v", afterDenyAudits)
	}

	// ensure both configured tests untouched helpers
	_ = denyToken
	_ = h
}

func TestAIApprovalBindingExpiryNonInteractiveAndPermissionRevocation(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}
	var calls atomic.Int32
	eng, h, em, p := startAIToolHost(t, map[string]any{
		"provider":        "echo",
		"stream":          false,
		"max_tool_rounds": 2,
		"tools":           map[string]any{"approval": map[string]any{"ttl": "5m"}},
	}, aiToolHostOptions{extras: []plugin.Factory{approvalTestFactory(func() { calls.Add(1) })}, now: nowFn})
	var auditMu sync.Mutex
	var audits []plugin.AuditRecord
	p.audit = func(rec plugin.AuditRecord) {
		auditMu.Lock()
		audits = append(audits, rec)
		auditMu.Unlock()
	}
	takeAudits := func() []plugin.AuditRecord {
		auditMu.Lock()
		defer auditMu.Unlock()
		out := append([]plugin.AuditRecord(nil), audits...)
		audits = nil
		return out
	}
	grantPermission(t, eng, em, "u", permissionUse)
	grantPermission(t, eng, em, "u", "ai.tool.approvalp.danger")
	takeAudits()

	// 错误用户点击：token 不消费，审计 wrong_user，随后正确用户可批准执行。
	em.reset()
	processEvent(t, eng, em, aiEvent("wrong-user-call", "g", "u", `/ai [[tool:plugin_approvalp_danger {}]]`))
	wrongUserToken, _, _ := takeApprovalPrompt(t, em)
	_ = takeAudits()
	em.reset()
	processEvent(t, eng, em, aiInteractionEvent("wrong-user-click", "g", "intruder", wrongUserToken))
	if calls.Load() != 0 {
		t.Fatalf("wrong user approval executed handler: %d", calls.Load())
	}
	wrongAudits := takeAudits()
	if len(wrongAudits) != 1 || wrongAudits[0].Meta["status"] != "approval_wrong_user" {
		t.Fatalf("wrong user audits = %+v", wrongAudits)
	}
	em.reset()
	processEvent(t, eng, em, aiInteractionEvent("correct-user-click", "g", "u", wrongUserToken))
	if calls.Load() != 1 {
		t.Fatalf("correct user after wrong-user attempt calls = %d, want 1", calls.Load())
	}
	_ = takeAudits()

	// 错误会话点击：审计 wrong_chat，不执行；正确会话点击成功。
	em.reset()
	processEvent(t, eng, em, aiEvent("wrong-chat-call", "g", "u", `/ai [[tool:plugin_approvalp_danger {}]]`))
	_ = takeAudits()
	wrongChatToken, _, _ := takeApprovalPrompt(t, em)
	_ = takeAudits()
	em.reset()
	processEvent(t, eng, em, aiInteractionEvent("wrong-chat-click", "other-chat", "u", wrongChatToken))
	if calls.Load() != 1 {
		t.Fatalf("wrong chat approval executed handler: %d", calls.Load())
	}
	wrongChatAudits := takeAudits()
	if len(wrongChatAudits) != 1 || wrongChatAudits[0].Meta["status"] != "approval_wrong_chat" {
		t.Fatalf("wrong chat audits = %+v", wrongChatAudits)
	}
	em.reset()
	processEvent(t, eng, em, aiInteractionEvent("correct-chat-click", "g", "u", wrongChatToken))
	if calls.Load() != 2 {
		t.Fatalf("correct chat after wrong-chat attempt calls = %d, want 2", calls.Load())
	}
	_ = takeAudits()

	// 过期：点击过期 token 不执行 handler，审计 approval_expired。
	em.reset()
	processEvent(t, eng, em, aiEvent("expire-call", "g", "u", `/ai [[tool:plugin_approvalp_danger {}]]`))
	expireToken, _, _ := takeApprovalPrompt(t, em)
	_ = takeAudits()
	advance(5*time.Minute + time.Second)
	em.reset()
	processEvent(t, eng, em, aiInteractionEvent("expired-click", "g", "u", expireToken))
	if calls.Load() != 2 {
		t.Fatalf("expired approval executed handler: %d", calls.Load())
	}
	if strings.Contains(em.text(), "approved-result") {
		t.Fatalf("expired approval produced result: %q", em.text())
	}
	expiredAudits := takeAudits()
	if len(expiredAudits) != 1 || expiredAudits[0].Meta["status"] != "approval_expired" {
		t.Fatalf("expired audits = %+v", expiredAudits)
	}

	// 审批等待期间撤销权限：点击批准也重新检查权限并拒绝执行。
	em.reset()
	processEvent(t, eng, em, aiEvent("revoke-call", "g", "u", `/ai [[tool:plugin_approvalp_danger {}]]`))
	revokeToken, _, _ := takeApprovalPrompt(t, em)
	_ = takeAudits()
	grantPermission(t, eng, em, "admin", "ai.tool.approvalp.danger")
	em.reset()
	processEvent(t, eng, em, aiEvent("revoke-perm", "g", "admin", "/perm revoke u ai.tool.approvalp.danger"))
	_ = takeAudits()
	em.reset()
	processEvent(t, eng, em, aiInteractionEvent("revoked-approve", "g", "u", revokeToken))
	if calls.Load() != 2 {
		t.Fatalf("revoked permission approval executed handler: %d", calls.Load())
	}
	if !strings.Contains(em.text(), "拒绝") {
		t.Fatalf("revoked approval reply = %q", em.text())
	}
	revokedAudits := takeAudits()
	if len(revokedAudits) != 1 || revokedAudits[0].Meta["status"] != "denied" {
		t.Fatalf("revoked approval audits = %+v", revokedAudits)
	}

	// 取消：/ai stop 取消当前 chat 待审批调用并审计 approval_cancelled，之后点击不执行。
	em.reset()
	grantPermission(t, eng, em, "u", "ai.tool.approvalp.danger")
	processEvent(t, eng, em, aiEvent("cancel-call", "g", "u", `/ai [[tool:plugin_approvalp_danger {}]]`))
	cancelToken, _, _ := takeApprovalPrompt(t, em)
	_ = takeAudits()
	em.reset()
	processEvent(t, eng, em, aiEvent("stop-approval", "g", "u", "/ai stop"))
	if !strings.Contains(em.text(), "取消 1 个待审批") {
		t.Fatalf("stop reply = %q", em.text())
	}
	cancelAudits := takeAudits()
	var approvalCancelled []plugin.AuditRecord
	for _, rec := range cancelAudits {
		if rec.Action == "ai.tool" {
			approvalCancelled = append(approvalCancelled, rec)
		}
	}
	if len(approvalCancelled) != 1 || approvalCancelled[0].Meta["status"] != "approval_cancelled" {
		t.Fatalf("cancel audits = %+v (all=%+v)", approvalCancelled, cancelAudits)
	}
	em.reset()
	processEvent(t, eng, em, aiInteractionEvent("cancel-click", "g", "u", cancelToken))
	if calls.Load() != 2 {
		t.Fatalf("cancelled approval executed handler: %d", calls.Load())
	}
	if !strings.Contains(em.text(), "审批已取消") {
		t.Fatalf("cancelled click reply = %q", em.text())
	}

	// 插件 Close（禁用 ai）同样取消待审批并审计。
	em.reset()
	processEvent(t, eng, em, aiEvent("close-cancel-call", "g", "u", `/ai [[tool:plugin_approvalp_danger {}]]`))
	closeToken, _, _ := takeApprovalPrompt(t, em)
	_ = takeAudits()
	if err := h.DisablePlugin(context.Background(), "ai"); err != nil {
		t.Fatalf("DisablePlugin ai: %v", err)
	}
	closeAudits := takeAudits()
	foundCloseCancelled := false
	for _, rec := range closeAudits {
		if rec.Action == "ai.tool" && rec.Meta["status"] == "approval_cancelled" {
			foundCloseCancelled = true
		}
	}
	if !foundCloseCancelled {
		t.Fatalf("missing approval_cancelled audit on ai Close: %+v", closeAudits)
	}
	em.reset()
	processEvent(t, eng, em, aiInteractionEvent("close-cancel-click", "g", "u", closeToken))
	if calls.Load() != 2 {
		t.Fatalf("close-cancelled approval executed handler: %d", calls.Load())
	}
	if !strings.Contains(em.text(), "审批已取消") {
		t.Fatalf("close-cancelled click reply = %q", em.text())
	}
}

func TestAIPluginToolManyToolsBoundedAndRepeatedRounds(t *testing.T) {
	const toolCount = 40
	var calls atomic.Int32
	factory := aiToolTestPluginFactory("manyp", func(pctx *plugin.Context) (any, error) {
		for i := range toolCount {
			name := fmt.Sprintf("tool_%02d", i)
			tool := coreai.Tool{
				Name:       name,
				Schema:     jsonx.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
				Permission: "ai.tool.manyp." + name,
			}
			if err := pctx.AITools.Register(tool, coreai.ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
				calls.Add(1)
				return name + "-ok", nil
			})); err != nil {
				return nil, err
			}
		}
		return "manyp", nil
	})
	eng, h, em, p := startAIToolHost(t, map[string]any{
		"provider":        "echo",
		"stream":          false,
		"max_tool_rounds": 2,
	}, aiToolHostOptions{extras: []plugin.Factory{factory}})
	if got := len(h.AITools().List()); got != toolCount {
		t.Fatalf("hub tools = %d, want %d", got, toolCount)
	}
	listed := p.listTools(event.KindGroupMessage)
	if len(listed) != toolCount+1 {
		t.Fatalf("merged tools = %d, want %d (+kb_search)", len(listed), toolCount+1)
	}
	for i := 1; i < len(listed); i++ {
		if listed[i-1].Name >= listed[i].Name {
			t.Fatalf("tools not sorted/deterministic at %d: %q >= %q", i, listed[i-1].Name, listed[i].Name)
		}
	}
	grantPermission(t, eng, em, "u", permissionUse)
	grantPermission(t, eng, em, "u", "ai.tool.manyp.tool_00")
	const rounds = 25
	for i := range rounds {
		em.reset()
		processEvent(t, eng, em, aiEvent(fmt.Sprintf("repeat-%d", i), "g", "u", `/ai [[tool:plugin_manyp_tool_00 {}]]`))
		if !strings.Contains(em.text(), "tool_00-ok") {
			t.Fatalf("round %d reply = %q", i, em.text())
		}
	}
	if calls.Load() != rounds {
		t.Fatalf("tool calls = %d, want %d", calls.Load(), rounds)
	}
	if got := len(h.AITools().List()); got != toolCount {
		t.Fatalf("hub tools grew after repeated rounds: %d", got)
	}
}

func TestAIApprovalCommandToolFlow(t *testing.T) {
	var calls atomic.Int32
	eng, _, em, p := startAIToolHost(t, map[string]any{
		"provider":        "echo",
		"stream":          false,
		"max_tool_rounds": 2,
		"tools":           map[string]any{"approval": map[string]any{"ttl": "5m"}},
	}, aiToolHostOptions{extras: []plugin.Factory{approvalTestFactory(func() { calls.Add(1) })}})
	processEvent(t, eng, em, aiEvent("ai-tools-admin", "g", "admin", "/ai tools"))
	if !strings.Contains(em.text(), "cmd_approvalcmd") || !strings.Contains(em.text(), "approval=required") {
		t.Fatalf("/ai tools missing approval command tool: %q", em.text())
	}
	grantPermission(t, eng, em, "u", permissionUse)
	grantPermission(t, eng, em, "u", "ai.tool.cmd.approvalcmd")
	grantPermission(t, eng, em, "u", "command:approvalcmd")
	em.reset()
	processEvent(t, eng, em, aiEvent("approval-cmd-call", "g", "u", `/ai [[tool:cmd_approvalcmd {\"value\":\"hello\"}]]`))
	if calls.Load() != 0 {
		t.Fatalf("command tool executed before approval: %d", calls.Load())
	}
	approveToken, _, _ := takeApprovalPrompt(t, em)
	em.reset()
	processEvent(t, eng, em, aiInteractionEvent("approval-cmd-approve", "g", "u", approveToken))
	if calls.Load() != 1 {
		t.Fatalf("approved command tool calls = %d, want 1", calls.Load())
	}
	if !strings.Contains(em.text(), "cmd-approved:hello") {
		t.Fatalf("approved command tool reply = %q", em.text())
	}

	// 审批期间撤销命令自身权限：点击批准也重新检查并拒绝执行。
	em.reset()
	processEvent(t, eng, em, aiEvent("approval-cmd-call-2", "g", "u", `/ai [[tool:cmd_approvalcmd {\"value\":\"second\"}]]`))
	secondToken, _, _ := takeApprovalPrompt(t, em)
	em.reset()
	processEvent(t, eng, em, aiEvent("revoke-command-perm", "g", "admin", "/perm revoke u command:approvalcmd"))
	var audits []plugin.AuditRecord
	p.audit = func(rec plugin.AuditRecord) { audits = append(audits, rec) }
	em.reset()
	processEvent(t, eng, em, aiInteractionEvent("approval-cmd-revoked", "g", "u", secondToken))
	if calls.Load() != 1 {
		t.Fatalf("revoked command permission approval executed handler: %d", calls.Load())
	}
	if !strings.Contains(em.text(), "拒绝") {
		t.Fatalf("revoked command approval reply = %q", em.text())
	}
	foundDenied := false
	for _, rec := range audits {
		if rec.Action == "ai.tool" && rec.Meta["status"] == "denied" {
			foundDenied = true
		}
	}
	if !foundDenied {
		t.Fatalf("missing denied audit after revoking command permission: %+v", audits)
	}
}

func TestAIApprovalNonInteractiveFallbackDenies(t *testing.T) {
	var calls atomic.Int32
	eng, _, em, p := startAIToolHost(t, map[string]any{
		"provider":        "echo",
		"stream":          false,
		"max_tool_rounds": 2,
	}, aiToolHostOptions{
		extras:              []plugin.Factory{approvalTestFactory(func() { calls.Add(1) })},
		withoutInteractions: true,
	})
	var audits []plugin.AuditRecord
	p.audit = func(rec plugin.AuditRecord) { audits = append(audits, rec) }
	grantPermission(t, eng, em, "u", permissionUse)
	grantPermission(t, eng, em, "u", "ai.tool.approvalp.danger")
	em.reset()
	processEvent(t, eng, em, aiEvent("no-interaction", "g", "u", `/ai [[tool:plugin_approvalp_danger {}]]`))
	if calls.Load() != 0 {
		t.Fatalf("non-interactive sensitive tool executed: %d", calls.Load())
	}
	for _, eff := range em.snapshot() {
		if len(eff.Message.Buttons) > 0 {
			t.Fatalf("non-interactive fallback emitted approval buttons: %+v", eff.Message.Buttons)
		}
	}
	if !strings.Contains(em.text(), "不支持交互审批") && !strings.Contains(em.text(), "拒绝执行") {
		t.Fatalf("non-interactive reply = %q", em.text())
	}
	found := false
	for _, rec := range audits {
		if rec.Action == "ai.tool" && rec.Meta["status"] == "approval_unavailable" {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing approval_unavailable audit: %+v", audits)
	}
}

func TestAIApprovalConcurrentReplaySingleUseAndStoreErrors(t *testing.T) {
	var calls atomic.Int32
	store := state.NewMemory()
	eng, _, em, p := startAIToolHost(t, map[string]any{
		"provider":        "echo",
		"stream":          false,
		"max_tool_rounds": 2,
	}, aiToolHostOptions{
		extras: []plugin.Factory{approvalTestFactory(func() { calls.Add(1) })},
		store:  store,
	})
	var auditMu sync.Mutex
	var audits []plugin.AuditRecord
	p.audit = func(rec plugin.AuditRecord) {
		auditMu.Lock()
		audits = append(audits, rec)
		auditMu.Unlock()
	}
	takeAudits := func() []plugin.AuditRecord {
		auditMu.Lock()
		defer auditMu.Unlock()
		out := append([]plugin.AuditRecord(nil), audits...)
		audits = nil
		return out
	}
	grantPermission(t, eng, em, "u", permissionUse)
	grantPermission(t, eng, em, "u", "ai.tool.approvalp.danger")
	em.reset()
	processEvent(t, eng, em, aiEvent("concurrent-call", "g", "u", `/ai [[tool:plugin_approvalp_danger {}]]`))
	approveToken, _, _ := takeApprovalPrompt(t, em)
	_ = takeAudits()
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			emit := &captureEmitter{}
			errs[i] = eng.Process(engine.WithEmitter(context.Background(), emit),
				aiInteractionEvent(fmt.Sprintf("concurrent-click-%d", i), "g", "u", approveToken))
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent click %d error = %v", i, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("concurrent single-use approval executed %d times, want 1", calls.Load())
	}
	auditStatuses := map[string]int{}
	for _, rec := range takeAudits() {
		auditStatuses[rec.Meta["status"].(string)]++
	}
	if auditStatuses["ok"] != 1 {
		t.Fatalf("concurrent approval audits = %+v", auditStatuses)
	}

	// store 写入失败：审批令牌无法持久化时 fail closed，不执行 handler 且审计 unavailable。
	fault := newFaultStore(store)
	engF, _, emF, pF := startAIToolHost(t, map[string]any{
		"provider":        "echo",
		"stream":          false,
		"max_tool_rounds": 2,
	}, aiToolHostOptions{
		extras: []plugin.Factory{approvalTestFactory(func() { calls.Add(1) })},
		store:  fault,
	})
	var faultAudits []plugin.AuditRecord
	pF.audit = func(rec plugin.AuditRecord) { faultAudits = append(faultAudits, rec) }
	grantPermission(t, engF, emF, "u", permissionUse)
	grantPermission(t, engF, emF, "u", "ai.tool.approvalp.danger")
	fault.setWriteError(interaction.Namespace, errors.New("interaction store write failed"))
	emF.reset()
	processEvent(t, engF, emF, aiEvent("store-fail-call", "g", "u", `/ai [[tool:plugin_approvalp_danger {}]]`))
	if calls.Load() != 1 {
		t.Fatalf("store failure executed handler: %d", calls.Load())
	}
	foundUnavailable := false
	for _, rec := range faultAudits {
		if rec.Meta["status"] == "approval_unavailable" {
			foundUnavailable = true
		}
		if strings.Contains(fmt.Sprint(rec), "interaction store write failed") {
			t.Fatalf("audit leaked backend internals: %+v", rec)
		}
	}
	if !foundUnavailable {
		t.Fatalf("missing approval_unavailable audit: %+v", faultAudits)
	}
	// 故障恢复后重试可发送审批并执行。
	fault.setWriteError(interaction.Namespace, nil)
	faultAudits = nil
	emF.reset()
	processEvent(t, engF, emF, aiEvent("store-recover-call", "g", "u", `/ai [[tool:plugin_approvalp_danger {}]]`))
	recoverToken, _, _ := takeApprovalPrompt(t, emF)
	emF.reset()
	processEvent(t, engF, emF, aiInteractionEvent("store-recover-click", "g", "u", recoverToken))
	if calls.Load() != 2 {
		t.Fatalf("recovered approval calls = %d, want 2", calls.Load())
	}
}

func TestAIApprovalCancellationBeforePromptEmitAndRestartStorage(t *testing.T) {
	t.Run("context canceled during approval setup emits no prompt", func(t *testing.T) {
		procCtx, cancelProc := context.WithCancel(context.Background())
		var calls atomic.Int32
		svc := &cancelInteractionService{onRegister: func(count int) {
			if count == 2 {
				cancelProc()
			}
		}}
		eng, _, em, p := startAIToolHost(t, map[string]any{
			"provider":        "echo",
			"stream":          false,
			"max_tool_rounds": 2,
		}, aiToolHostOptions{
			extras:              []plugin.Factory{approvalTestFactory(func() { calls.Add(1) })},
			withoutInteractions: true,
			prepareEngine:       func(e *engine.Engine) { e.SetInteractionService(svc) },
		})
		grantPermission(t, eng, em, "u", permissionUse)
		grantPermission(t, eng, em, "u", "ai.tool.approvalp.danger")
		var audits []plugin.AuditRecord
		p.audit = func(rec plugin.AuditRecord) { audits = append(audits, rec) }
		em.reset()
		if err := eng.Process(engine.WithEmitter(procCtx, em), aiEvent("cancel-setup", "g", "u", `/ai [[tool:plugin_approvalp_danger {}]]`)); err != nil {
			t.Fatalf("Process: %v", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("canceled approval executed handler: %d", calls.Load())
		}
		for _, eff := range em.snapshot() {
			if len(eff.Message.Buttons) > 0 {
				t.Fatalf("canceled approval emitted prompt effects: %+v", eff.Message.Buttons)
			}
		}
		found := false
		for _, rec := range audits {
			if rec.Meta["status"] == "approval_cancelled" {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing approval_cancelled audit: %+v", audits)
		}
	})

	t.Run("restart resumes persisted approval once and expiry stays rejected", func(t *testing.T) {
		store := state.NewMemory()
		now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
		var nowMu sync.Mutex
		nowFn := func() time.Time { nowMu.Lock(); defer nowMu.Unlock(); return now }
		var calls1, calls2 atomic.Int32
		eng1, h1, em1, _ := startAIToolHost(t, map[string]any{
			"provider": "echo", "stream": false, "max_tool_rounds": 2,
			"tools": map[string]any{"approval": map[string]any{"ttl": "5m"}},
		}, aiToolHostOptions{extras: []plugin.Factory{approvalTestFactory(func() { calls1.Add(1) })}, store: store, now: nowFn})
		grantPermission(t, eng1, em1, "u", permissionUse)
		grantPermission(t, eng1, em1, "u", "ai.tool.approvalp.danger")
		em1.reset()
		processEvent(t, eng1, em1, aiEvent("restart-call", "g", "u", `/ai [[tool:plugin_approvalp_danger {}]]`))
		oldToken, _, _ := takeApprovalPrompt(t, em1)
		if err := h1.Stop(context.Background()); err != nil {
			t.Fatalf("Stop h1: %v", err)
		}

		eng2, _, em2, p2 := startAIToolHost(t, map[string]any{
			"provider": "echo", "stream": false, "max_tool_rounds": 2,
			"tools": map[string]any{"approval": map[string]any{"ttl": "5m"}},
		}, aiToolHostOptions{extras: []plugin.Factory{approvalTestFactory(func() { calls2.Add(1) })}, store: store, now: nowFn})
		var auditMu sync.Mutex
		var audits2 []plugin.AuditRecord
		p2.audit = func(rec plugin.AuditRecord) {
			auditMu.Lock()
			audits2 = append(audits2, rec)
			auditMu.Unlock()
		}
		takeAudits2 := func() []plugin.AuditRecord {
			auditMu.Lock()
			defer auditMu.Unlock()
			out := append([]plugin.AuditRecord(nil), audits2...)
			audits2 = nil
			return out
		}
		// 重启后持久化描述符重建 handler：旧 token 仍由新实例执行一次。
		em2.reset()
		processEvent(t, eng2, em2, aiInteractionEvent("restart-click", "g", "u", oldToken))
		if calls1.Load() != 0 || calls2.Load() != 1 {
			t.Fatalf("restart token calls1=%d calls2=%d, want 0/1", calls1.Load(), calls2.Load())
		}
		if !strings.Contains(em2.text(), "approved-result") {
			t.Fatalf("restart approval reply = %q", em2.text())
		}
		restartAudits := takeAudits2()
		if len(restartAudits) != 1 || restartAudits[0].Meta["status"] != "ok" {
			t.Fatalf("restart approval audits = %+v", restartAudits)
		}
		// 同一 token 再点击：单次消费拒绝、不执行，审计 approval_replayed。
		em2.reset()
		processEvent(t, eng2, em2, aiInteractionEvent("restart-replay-click", "g", "u", oldToken))
		if calls2.Load() != 1 {
			t.Fatalf("replayed restart token calls2 = %d, want 1", calls2.Load())
		}
		replayAudits := takeAudits2()
		if len(replayAudits) != 1 || replayAudits[0].Meta["status"] != "approval_replayed" {
			t.Fatalf("restart replay audits = %+v", replayAudits)
		}
		// 推进过期时间后再次点击仍安全拒绝。
		nowMu.Lock()
		now = now.Add(10 * time.Minute)
		nowMu.Unlock()
		processEvent(t, eng2, em2, aiInteractionEvent("restart-expired-click", "g", "u", oldToken))
		if calls1.Load() != 0 || calls2.Load() != 1 {
			t.Fatalf("expired old token executed handler after restart: calls1=%d calls2=%d", calls1.Load(), calls2.Load())
		}
		// 重启后的新审批仍可正常完成。
		grantPermission(t, eng2, em2, "u", permissionUse)
		grantPermission(t, eng2, em2, "u", "ai.tool.approvalp.danger")
		em2.reset()
		processEvent(t, eng2, em2, aiEvent("restart-new-call", "g", "u", `/ai [[tool:plugin_approvalp_danger {}]]`))
		newToken, _, _ := takeApprovalPrompt(t, em2)
		em2.reset()
		processEvent(t, eng2, em2, aiInteractionEvent("restart-new-click", "g", "u", newToken))
		if calls2.Load() != 2 {
			t.Fatalf("new approval after restart calls = %d, want 2", calls2.Load())
		}
	})
}

type cancelInteractionService struct {
	mu         sync.Mutex
	registered int
	onRegister func(int)
}

func (s *cancelInteractionService) RegisterInteraction(_ context.Context, _ event.Event, _ engine.InteractionSpec, _ engine.InteractionHandler) (string, error) {
	s.mu.Lock()
	s.registered++
	n := s.registered
	cb := s.onRegister
	token := fmt.Sprintf("fake-token-%d", n)
	s.mu.Unlock()
	if cb != nil {
		cb(n)
	}
	return token, nil
}

func (s *cancelInteractionService) DispatchInteraction(*engine.Context) (bool, error) {
	return false, nil
}
