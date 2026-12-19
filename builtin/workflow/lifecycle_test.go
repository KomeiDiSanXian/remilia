package workflow

import (
	"context"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/leaktest"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	coreworkflow "github.com/KomeiDiSanXian/remilia/v2/workflow"
)

func replaceConfig(dst, src map[string]any) {
	for key := range dst {
		delete(dst, key)
	}
	maps.Copy(dst, src)
}

func schedulerHasWorkflowJob(h *testHarness) bool {
	for _, name := range h.scheduler.Jobs() {
		if strings.HasPrefix(name, "workflow/") {
			return true
		}
	}
	return false
}

func TestWorkflowTimerTriggerVirtualClockReloadAndCleanup(t *testing.T) {
	leaktest.Check(t)
	cfg := buildConfig(map[string]any{
		"id":      "tick",
		"trigger": map[string]any{"type": "timer", "every": "1m", "chat_id": "999"},
		"actions": listOf(map[string]any{"type": "send", "text": "tick {{ .rule.id }}"}),
	})
	h := newHarness(t, harnessOptions{config: cfg})
	if !schedulerHasWorkflowJob(h) {
		t.Fatalf("timer job not registered: %v", h.scheduler.Jobs())
	}
	if err := h.clock.Advance(time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := h.scheduler.RunDue(t.Context()); err != nil {
		t.Fatalf("run due: %v", err)
	}
	effects := h.emitter.snapshot()
	if len(effects) != 1 || effects[0].Chat.ID != "999" || effectTexts(effects)[0] != "tick tick" {
		t.Fatalf("timer effects = %+v", effects)
	}
	// 同一虚拟时刻重复 RunDue 不得重复执行（scheduler 不补跑已完成触发点）。
	if err := h.scheduler.RunDue(t.Context()); err != nil {
		t.Fatalf("second run due: %v", err)
	}
	if h.emitter.count() != 1 {
		t.Fatalf("timer double executed: %d", h.emitter.count())
	}
	// 热重载失败保留旧定时器：时间推进后旧规则继续触发。
	replaceConfig(h.config, map[string]any{
		"version": 1,
		"rules": listOf(map[string]any{
			"id":      "tick",
			"trigger": map[string]any{"type": "timer", "cron": "not a cron"},
			"actions": listOf(actionReply("bad")),
		}),
	})
	if err := h.host.ReloadPlugin(t.Context(), "workflow"); err == nil {
		t.Fatal("invalid timer reload accepted")
	}
	if err := h.clock.Advance(time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := h.scheduler.RunDue(t.Context()); err != nil {
		t.Fatalf("run due after rejected reload: %v", err)
	}
	if h.emitter.count() != 2 {
		t.Fatalf("old timer stopped after failed reload: %d effects", h.emitter.count())
	}
	// 成功热重载替换定时器调度与 chat 上下文。
	replaceConfig(h.config, buildConfig(map[string]any{
		"id":      "tick",
		"trigger": map[string]any{"type": "timer", "every": "2m", "chat_id": "888"},
		"actions": listOf(map[string]any{"type": "send", "text": "new tick"}),
	}))
	if err := h.host.ReloadPlugin(t.Context(), "workflow"); err != nil {
		t.Fatalf("reload new timer: %v", err)
	}
	if err := h.clock.Advance(time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := h.scheduler.RunDue(t.Context()); err != nil {
		t.Fatal(err)
	}
	if h.emitter.count() != 2 {
		t.Fatalf("old 1m timer still active after reload: %d effects", h.emitter.count())
	}
	if err := h.clock.Advance(time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := h.scheduler.RunDue(t.Context()); err != nil {
		t.Fatal(err)
	}
	effects = h.emitter.snapshot()
	if len(effects) != 3 || effects[2].Chat.ID != "888" || effectTexts(effects)[2] != "new tick" {
		t.Fatalf("new timer effects = %+v", effects)
	}
	// 停用插件移除定时任务与 matcher。
	if err := h.host.DisablePlugin(t.Context(), "workflow"); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if schedulerHasWorkflowJob(h) {
		t.Fatalf("timer jobs left after disable: %v", h.scheduler.Jobs())
	}
	if err := h.clock.Advance(2 * time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := h.scheduler.RunDue(t.Context()); err != nil {
		t.Fatal(err)
	}
	if h.emitter.count() != 3 {
		t.Fatalf("disabled workflow still emitted: %d", h.emitter.count())
	}
}

// #532 回归：使用 durable scheduler 时，workflow 定时器规则在热重载、
// disable/enable 与优雅重启（新 Host/scheduler 共享 state）后仍持续触发。
func TestWorkflowDurableTimersSurviveReloadDisableEnableAndRestart(t *testing.T) {
	leaktest.Check(t)
	start := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	virtual := clock.NewVirtual(start)
	store := state.NewMemory()
	timerConfig := func(chatID, text string) map[string]any {
		return buildConfig(map[string]any{
			"id":      "tick",
			"trigger": map[string]any{"type": "timer", "every": "1m", "chat_id": chatID},
			"actions": listOf(map[string]any{"type": "send", "text": text}),
		})
	}
	h := newHarness(t, harnessOptions{
		config:           timerConfig("999", "tick"),
		clock:            virtual,
		store:            store,
		durableScheduler: true,
	})
	const timerName = "workflow/tick/timer"
	assertActive := func(t *testing.T, h *testHarness, label string) {
		t.Helper()
		st, ok := h.scheduler.Status(timerName)
		if !ok || st.Canceled || st.Removed {
			t.Fatalf("%s: timer status = %+v, ok=%v (want active)", label, st, ok)
		}
		found := false
		for _, name := range h.scheduler.Jobs() {
			if name == timerName {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s: Jobs = %v, want %s", label, h.scheduler.Jobs(), timerName)
		}
	}
	advanceAndRun := func(t *testing.T, h *testHarness) {
		t.Helper()
		if err := h.clock.Advance(time.Minute); err != nil {
			t.Fatalf("advance: %v", err)
		}
		if err := h.scheduler.RunDue(t.Context()); err != nil {
			t.Fatalf("RunDue: %v", err)
		}
	}
	assertActive(t, h, "initial")
	advanceAndRun(t, h)
	if effects := h.emitter.snapshot(); len(effects) != 1 || effects[0].Chat.ID != "999" || effectTexts(effects)[0] != "tick" {
		t.Fatalf("initial timer effects = %+v", effects)
	}

	// 1) 成功热重载：先 RemoveByPrefix 再同名注册，durable scheduler 必须激活新定时器。
	replaceConfig(h.config, timerConfig("888", "reloaded"))
	if err := h.host.ReloadPlugin(t.Context(), "workflow"); err != nil {
		t.Fatalf("reload durable timer: %v", err)
	}
	assertActive(t, h, "after reload")
	if st, ok := h.scheduler.Status(timerName); !ok || st.Runs != 1 {
		t.Fatalf("status after reload = %+v, ok=%v, want preserved runs=1", st, ok)
	}
	advanceAndRun(t, h)
	effects := h.emitter.snapshot()
	if len(effects) != 2 || effects[1].Chat.ID != "888" || effectTexts(effects)[1] != "reloaded" {
		t.Fatalf("effects after reload = %+v", effects)
	}

	// 2) 停用/重新启用：停用持久化 canceled，重新启用同名注册后恢复触发。
	if err := h.host.DisablePlugin(t.Context(), "workflow"); err != nil {
		t.Fatalf("disable workflow: %v", err)
	}
	if schedulerHasWorkflowJob(h) {
		t.Fatalf("timer job left after disable: %v", h.scheduler.Jobs())
	}
	if st, ok := h.scheduler.Status(timerName); !ok || !st.Canceled || !st.Removed {
		t.Fatalf("disabled timer status = %+v, ok=%v", st, ok)
	}
	advanceAndRun(t, h)
	if h.emitter.count() != 2 {
		t.Fatalf("disabled durable timer fired: %d", h.emitter.count())
	}
	if err := h.host.EnablePlugin(t.Context(), "workflow"); err != nil {
		t.Fatalf("enable workflow: %v", err)
	}
	inst, ok := h.host.Get("workflow")
	if !ok {
		t.Fatal("workflow instance missing after enable")
	}
	h.workflow = inst.(*Plugin)
	assertActive(t, h, "after enable")
	advanceAndRun(t, h)
	effects = h.emitter.snapshot()
	if len(effects) != 3 || effects[2].Chat.ID != "888" || effectTexts(effects)[2] != "reloaded" {
		t.Fatalf("effects after enable = %+v", effects)
	}

	// 3) 优雅关闭后重启：新 Host/scheduler 共享同一 state，定时器规则继续触发。
	stopCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := h.host.Stop(stopCtx); err != nil {
		t.Fatalf("stop first host: %v", err)
	}
	if schedulerHasWorkflowJob(h) {
		t.Fatalf("timer job left after stop: %v", h.scheduler.Jobs())
	}
	h2 := newHarness(t, harnessOptions{
		config:           timerConfig("777", "restarted"),
		clock:            virtual,
		store:            store,
		durableScheduler: true,
	})
	assertActive(t, h2, "after graceful restart")
	advanceAndRun(t, h2)
	effects2 := h2.emitter.snapshot()
	if len(effects2) != 1 || effects2[0].Chat.ID != "777" || effectTexts(effects2)[0] != "restarted" {
		t.Fatalf("restarted timer effects = %+v", effects2)
	}
}

func TestWorkflowHotReloadFromEmptyConfigRegistersRuntime(t *testing.T) {
	cfg := map[string]any{}
	h := newHarness(t, harnessOptions{config: cfg})
	if err := processEvent(h, eventOf(event.KindGroupMessage, "before")); err != nil {
		t.Fatalf("empty process: %v", err)
	}
	if h.emitter.count() != 0 {
		t.Fatal("empty config emitted effects")
	}
	replaceConfig(cfg, buildConfig(map[string]any{
		"id": "added", "trigger": triggerEvent("group_message"),
		"actions": listOf(actionReply("added")),
	}))
	if err := h.host.ReloadPlugin(t.Context(), "workflow"); err != nil {
		t.Fatalf("reload from empty: %v", err)
	}
	if err := processEvent(h, eventWithDedup(eventOf(event.KindGroupMessage, "after"), "after-1", "after-1")); err != nil {
		t.Fatalf("process after reload: %v", err)
	}
	if got := effectTexts(h.emitter.snapshot()); len(got) != 1 || got[0] != "added" {
		t.Fatalf("effects after reload from empty = %v", got)
	}
	// 添加后失败重载仍保留刚生效的规则。
	replaceConfig(cfg, map[string]any{"version": 1, "rules": listOf(map[string]any{
		"id": "bad", "trigger": triggerEvent("group_message"), "actions": listOf(map[string]any{"type": "bad"}),
	})})
	if err := h.host.ReloadPlugin(t.Context(), "workflow"); err == nil {
		t.Fatal("invalid reload accepted")
	}
	if err := processEvent(h, eventWithDedup(eventOf(event.KindGroupMessage, "after2"), "after-2", "after-2")); err != nil {
		t.Fatal(err)
	}
	if got := effectTexts(h.emitter.snapshot()); len(got) != 2 || got[1] != "added" {
		t.Fatalf("old rule lost after failed reload from empty state: %v", got)
	}
}

func TestWorkflowHotReloadValidatesAtomicallyKeepsOldRulesAndNoDuplicateHandlers(t *testing.T) {
	cfg := buildConfig(map[string]any{
		"id": "r1", "trigger": triggerEvent("group_message"),
		"actions": listOf(actionReply("v1")),
	})
	h := newHarness(t, harnessOptions{config: cfg})
	process := func(id int) []string {
		ev := eventWithDedup(eventOf(event.KindGroupMessage, "hi"), "evt-"+string(rune('0'+id)), "dedup-"+string(rune('0'+id)))
		matches := map[string]int{}
		ctx := engine.WithEmitter(t.Context(), h.emitter)
		ctx = engine.WithMatchObserver(ctx, func(info engine.MatchInfo) {
			matches[info.MatcherID]++
		})
		if err := h.engine.Process(ctx, ev); err != nil {
			t.Fatalf("process %d: %v", id, err)
		}
		if matches["workflow/events"] != 1 {
			t.Fatalf("process %d matched workflow/events %d times, want 1 (duplicate matcher/orphan handler)", id, matches["workflow/events"])
		}
		return effectTexts(h.emitter.snapshot())
	}
	if got := process(1); len(got) != 1 || got[0] != "v1" {
		t.Fatalf("initial effects = %v", got)
	}
	// 直接 ApplyConfig 收到非法动作：返回带路径错误并保留旧规则。
	invalid := buildConfig(map[string]any{
		"id": "bad", "trigger": triggerEvent("group_message"),
		"actions": listOf(map[string]any{"type": "bogus"}),
	})
	err := h.workflow.ApplyConfig(invalid)
	if err == nil || !strings.Contains(err.Error(), "plugins.workflow.rules[0].actions[0].type") {
		t.Fatalf("ApplyConfig error = %v", err)
	}
	if got := process(2); len(got) != 2 || got[1] != "v1" {
		t.Fatalf("old rule lost after failed ApplyConfig: %v", got)
	}
	errs := h.workflow.LastValidationErrors()
	if len(errs) == 0 || !strings.Contains(errs[0], "plugins.workflow.rules[0].actions[0].type") {
		t.Fatalf("last validation errors = %v", errs)
	}
	// Host ReloadPlugin 也重新执行 ConfigSchema：类型错误不触发 Reload、旧规则保持。
	replaceConfig(h.config, map[string]any{"version": 1, "dry_run": "not-a-bool", "rules": listOf()})
	if err := h.host.ReloadPlugin(t.Context(), "workflow"); err == nil {
		t.Fatal("schema-invalid reload accepted")
	}
	if got := process(3); len(got) != 3 || got[2] != "v1" {
		t.Fatalf("old rule lost after schema-invalid reload: %v", got)
	}
	// 失败热重载的 validation errors 也进入 dry-run 报告。
	if report := h.workflow.DryRunReport(); len(report.ValidationErrors) == 0 {
		t.Fatalf("dry-run report missing validation errors: %+v", report)
	}
	// 合法替换：旧规则移除、新规则生效。
	next := buildConfig(map[string]any{
		"id": "r2", "trigger": triggerEvent("group_message"),
		"actions": listOf(actionReply("v2 {{ .content }}")),
	})
	replaceConfig(h.config, next)
	if err := h.host.ReloadPlugin(t.Context(), "workflow"); err != nil {
		t.Fatalf("reload valid: %v", err)
	}
	got := process(4)
	if len(got) != 4 || got[3] != "v2 hi" {
		t.Fatalf("new rule effects = %v", got)
	}
	if report := h.workflow.DryRunReport(); len(report.ValidationErrors) != 0 {
		t.Fatalf("successful reload did not clear validation errors: %v", report.ValidationErrors)
	}
	// 重复同配置热重载不叠加 matcher/handler。
	for range 2 {
		if err := h.host.ReloadPlugin(t.Context(), "workflow"); err != nil {
			t.Fatalf("repeated reload: %v", err)
		}
	}
	got = process(5)
	if len(got) != 5 || got[4] != "v2 hi" {
		t.Fatalf("duplicate handler after repeated reload: %v", got)
	}
	if runs := h.workflow.Stats().Runs["r2"]; runs != 2 {
		t.Fatalf("r2 runs = %d, want 2", runs)
	}
}

func TestWorkflowDisableCancelsInFlightTimersAndLeavesNoOrphans(t *testing.T) {
	leaktest.Check(t)
	cfg := buildConfig(
		map[string]any{
			"id": "slow", "trigger": triggerCommand("slow"),
			"actions": listOf(map[string]any{"type": "ai", "prompt": "wait", "permission": "ai.use"}),
		},
		map[string]any{
			"id": "fast", "trigger": triggerCommand("fast"),
			"actions": listOf(actionReply("fast")),
		},
		map[string]any{
			"id":      "tick",
			"trigger": map[string]any{"type": "timer", "every": "1m", "chat_id": "999"},
			"actions": listOf(map[string]any{"type": "send", "text": "tick"}),
		},
	)
	cfg["limits"] = map[string]any{"rule_timeout": "30s"}
	h := newHarness(t, harnessOptions{config: cfg})
	h.ai.blockCh = make(chan struct{})
	h.ai.started = make(chan struct{})
	h.ai.canceled = make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- processEvent(h, eventWithDedup(eventOf(event.KindGroupMessage, "/slow"), "slow-1", "slow-1"))
	}()
	<-h.ai.started
	if !schedulerHasWorkflowJob(h) {
		t.Fatal("timer job missing before disable")
	}
	if err := h.host.DisablePlugin(t.Context(), "workflow"); err != nil {
		t.Fatalf("disable: %v", err)
	}
	// Close 在返回前必须已取消并等待在途动作退出，因此此处同步断言无需等待/轮询。
	select {
	case <-h.ai.canceled:
	default:
		t.Fatal("in-flight action context not canceled before disable returned")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("canceled event returned engine error: %v", err)
		}
	case <-t.Context().Done():
		t.Fatal("event handler did not return after disable")
	}
	if _, ok := h.host.Get("workflow"); ok {
		t.Fatal("workflow instance still registered after disable")
	}
	if schedulerHasWorkflowJob(h) {
		t.Fatalf("timer jobs left after disable: %v", h.scheduler.Jobs())
	}
	if err := processEvent(h, eventWithDedup(eventOf(event.KindGroupMessage, "/fast"), "fast-1", "fast-1")); err != nil {
		t.Fatalf("process after disable: %v", err)
	}
	if h.emitter.count() != 0 {
		t.Fatalf("disabled plugin handled event: %v", effectTexts(h.emitter.snapshot()))
	}
	if err := h.clock.Advance(time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := h.scheduler.RunDue(t.Context()); err != nil {
		t.Fatal(err)
	}
	if h.emitter.count() != 0 {
		t.Fatalf("disabled timer ran: %v", effectTexts(h.emitter.snapshot()))
	}
	// 重新启用：新实例重新注册 matcher/timer，无旧 handler 叠加。
	if err := h.host.EnablePlugin(t.Context(), "workflow"); err != nil {
		t.Fatalf("enable: %v", err)
	}
	inst, ok := h.host.Get("workflow")
	if !ok {
		t.Fatal("workflow not loaded after enable")
	}
	h.workflow = inst.(*Plugin)
	if err := processEvent(h, eventWithDedup(eventOf(event.KindGroupMessage, "/fast"), "fast-2", "fast-2")); err != nil {
		t.Fatalf("process after enable: %v", err)
	}
	if got := effectTexts(h.emitter.snapshot()); len(got) != 1 || got[0] != "fast" {
		t.Fatalf("effects after enable = %v", got)
	}
	if err := h.clock.Advance(time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := h.scheduler.RunDue(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := effectTexts(h.emitter.snapshot()); len(got) != 2 || got[1] != "tick" {
		t.Fatalf("timer after enable = %v", got)
	}
	// 再次处理同一命令不同事件只执行一次 fast，确认没有重复 matcher。
	if err := processEvent(h, eventWithDedup(eventOf(event.KindGroupMessage, "/fast"), "fast-3", "fast-3")); err != nil {
		t.Fatal(err)
	}
	if got := effectTexts(h.emitter.snapshot()); len(got) != 3 || got[2] != "fast" {
		t.Fatalf("duplicate handler after re-enable: %v", got)
	}
}

func TestWorkflowConnectorTriggerMatchesConnectorEventID(t *testing.T) {
	cfg := buildConfig(map[string]any{
		"id":      "ci",
		"trigger": map[string]any{"type": "connector", "name": "ci"},
		"actions": listOf(actionReply("ci event")),
	})
	h := newHarness(t, harnessOptions{config: cfg})
	ev := eventOf(event.KindNotice, "pipeline ok")
	ev.ID = "connector:ci:abc"
	ev.DedupKey = "connector-dedup-1"
	if err := processEvent(h, ev); err != nil {
		t.Fatalf("process connector: %v", err)
	}
	if got := effectTexts(h.emitter.snapshot()); len(got) != 1 || got[0] != "ci event" {
		t.Fatalf("connector effects = %v", got)
	}
	// 其它连接器事件不匹配。
	ev2 := ev
	ev2.ID = "connector:other:abc"
	ev2.DedupKey = "connector-dedup-2"
	if err := processEvent(h, ev2); err != nil {
		t.Fatal(err)
	}
	if h.emitter.count() != 1 {
		t.Fatalf("other connector matched: %v", effectTexts(h.emitter.snapshot()))
	}
}

func TestWorkflowHostReloadPluginConfigAppliesOrPreservesRules(t *testing.T) {
	cfg := buildConfig(
		map[string]any{
			"id": "r1", "trigger": triggerEvent("group_message"),
			"actions": listOf(actionReply("v1")),
		},
		map[string]any{
			"id":      "tick",
			"trigger": map[string]any{"type": "timer", "every": "1m", "chat_id": "999"},
			"actions": listOf(map[string]any{"type": "send", "text": "tick"}),
		},
	)
	h := newHarness(t, harnessOptions{config: cfg})
	if err := processEvent(h, eventWithDedup(eventOf(event.KindGroupMessage, "a"), "cfg-1", "cfg-1")); err != nil {
		t.Fatal(err)
	}
	if got := effectTexts(h.emitter.snapshot()); len(got) != 1 || got[0] != "v1" {
		t.Fatalf("initial effects = %v", got)
	}
	invalid := buildConfig(map[string]any{
		"id": "bad", "trigger": triggerEvent("group_message"),
		"actions": listOf(map[string]any{"type": "unsupported"}),
	})
	err := h.host.ReloadPluginConfig(t.Context(), "workflow", invalid)
	if err == nil || !strings.Contains(err.Error(), "plugins.workflow.rules[0].actions[0].type") {
		t.Fatalf("invalid ReloadPluginConfig error = %v", err)
	}
	if err := processEvent(h, eventWithDedup(eventOf(event.KindGroupMessage, "b"), "cfg-2", "cfg-2")); err != nil {
		t.Fatal(err)
	}
	if got := effectTexts(h.emitter.snapshot()); len(got) != 2 || got[1] != "v1" {
		t.Fatalf("old rules lost after failed config reload: %v", got)
	}
	if !schedulerHasWorkflowJob(h) {
		t.Fatal("timer lost after failed config reload")
	}
	valid := buildConfig(map[string]any{
		"id": "r2", "trigger": triggerEvent("group_message"),
		"actions": listOf(actionReply("v2")),
	})
	if err := h.host.ReloadPluginConfig(t.Context(), "workflow", valid); err != nil {
		t.Fatalf("valid ReloadPluginConfig: %v", err)
	}
	if schedulerHasWorkflowJob(h) {
		t.Fatal("timer from old document survived config reload")
	}
	if err := processEvent(h, eventWithDedup(eventOf(event.KindGroupMessage, "c"), "cfg-3", "cfg-3")); err != nil {
		t.Fatal(err)
	}
	if got := effectTexts(h.emitter.snapshot()); len(got) != 3 || got[2] != "v2" {
		t.Fatalf("new rules not applied: %v", got)
	}
	// 移除 plugins.workflow 时清空规则与定时器，恢复为空配置 no-op。
	if err := h.host.ReloadPluginConfig(t.Context(), "workflow", nil); err != nil {
		t.Fatalf("remove workflow config: %v", err)
	}
	if err := processEvent(h, eventWithDedup(eventOf(event.KindGroupMessage, "d"), "cfg-4", "cfg-4")); err != nil {
		t.Fatal(err)
	}
	if got := effectTexts(h.emitter.snapshot()); len(got) != 3 {
		t.Fatalf("removed workflow config still executed: %v", got)
	}
}

func TestWorkflowAbsentConfigRegistersNoMatcherOrCommand(t *testing.T) {
	h := newHarness(t, harnessOptions{config: nil})
	if h.workflow == nil {
		t.Fatal("workflow plugin not loaded")
	}
	before := len(h.engine.Commands())
	for _, info := range h.engine.Commands() {
		if info.Name == "workflow" {
			t.Fatalf("workflow management command registered with empty config: %+v", info)
		}
	}
	if err := processEvent(h, eventOf(event.KindGroupMessage, "hi")); err != nil {
		t.Fatalf("process with empty workflow: %v", err)
	}
	if len(h.engine.Commands()) != before || h.emitter.count() != 0 {
		t.Fatalf("empty workflow changed engine behavior: commands=%d effects=%d", len(h.engine.Commands()), h.emitter.count())
	}
	if report := h.workflow.DryRunReport(); report.Rules != 0 || len(report.Plans) != 0 {
		t.Fatalf("empty workflow report = %+v", report)
	}
}

func TestValidateReportReportsPathValidationErrors(t *testing.T) {
	raw := buildConfig(map[string]any{
		"id": "bad", "trigger": triggerEvent("group_message"),
		"actions": listOf(map[string]any{"type": "reply", "text": "{{ env \"X\" }}"}),
	})
	report := coreworkflow.ValidateReport(raw, "plugins.workflow")
	if len(report.ValidationErrors) == 0 {
		t.Fatal("expected validation errors")
	}
	if !strings.Contains(report.ValidationErrors[0], "plugins.workflow.rules[0].actions[0].text") {
		t.Fatalf("validation error missing path: %v", report.ValidationErrors)
	}
	if !report.DryRun || report.Schema != coreworkflow.ReportSchema {
		t.Fatalf("report metadata = %+v", report)
	}
}
