package workflow

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// failingSchedulerJobStore 让 durable scheduler 在注册指定新任务时返回持久化
// 错误，用于确定性地触发 workflow 同步定时器后的失败回滚（#546）。
type failingSchedulerJobStore struct {
	state.Store
	failKey atomic.Value // string: 失败 job key；空表示不注入错误
}

func (s *failingSchedulerJobStore) setFailKey(key string) {
	s.failKey.Store(key)
}

func (s *failingSchedulerJobStore) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	if keyValue, _ := s.failKey.Load().(string); keyValue != "" && namespace == "scheduler" && key == keyValue && old == nil {
		return false, errors.New("injected scheduler persist failure")
	}
	return s.Store.CAS(ctx, namespace, key, old, new)
}

// #546 回归：workflow 热重载在注册新定时器时遇到持久化失败，插件自身回滚
// 恢复旧定时器；Host 原地 reload 失败清理只能移除本次失败尝试新增的任务，
// 不得再次按前缀误删已恢复的旧实例定时任务。恢复后重载应正常替换定时器。
func TestWorkflowFailedReloadRollbackKeepsOldTimersAndRemovesNewTimerJobs546(t *testing.T) {
	store := &failingSchedulerJobStore{Store: state.NewMemory()}
	cfg := buildConfig(map[string]any{
		"id":      "tick",
		"trigger": map[string]any{"type": "timer", "every": "1m", "chat_id": "999"},
		"actions": listOf(map[string]any{"type": "send", "text": "tick"}),
	})
	h := newHarness(t, harnessOptions{
		config:           cfg,
		store:            store,
		durableScheduler: true,
	})
	const (
		oldTimer = "workflow/tick/timer"
		newTimer = "workflow/leaked/timer"
	)
	oldStatus, ok := h.scheduler.Status(oldTimer)
	if !ok || oldStatus.Removed || oldStatus.Canceled {
		t.Fatalf("initial timer status = %+v ok=%v, want active", oldStatus, ok)
	}
	if err := h.clock.Advance(time.Minute); err != nil {
		t.Fatalf("advance initial: %v", err)
	}
	if err := h.scheduler.RunDue(t.Context()); err != nil {
		t.Fatalf("initial RunDue: %v", err)
	}
	if effects := h.emitter.snapshot(); len(effects) != 1 || effectTexts(effects)[0] != "tick" {
		t.Fatalf("initial effects = %+v, want tick", effects)
	}

	// 新文档合法：syncTimersLocked 先移除旧 timer、注册 leaked 时注入持久化
	// 失败，随后自身回滚移除新任务并恢复旧 tick timer。
	store.setFailKey("job/" + newTimer)
	replaceConfig(h.config, buildConfig(map[string]any{
		"id":      "leaked",
		"trigger": map[string]any{"type": "timer", "every": "2m", "chat_id": "777"},
		"actions": listOf(map[string]any{"type": "send", "text": "leaked"}),
	}))
	err := h.host.ReloadPlugin(t.Context(), "workflow")
	if err == nil || !strings.Contains(err.Error(), "injected scheduler persist failure") {
		t.Fatalf("ReloadPlugin err = %v, want injected scheduler persist failure", err)
	}
	jobs := h.scheduler.Jobs()
	if len(jobs) != 1 || jobs[0] != oldTimer {
		t.Fatalf("Jobs after failed reload = %v, want [%s]", jobs, oldTimer)
	}
	restored, ok := h.scheduler.Status(oldTimer)
	if !ok || restored.Removed || restored.Canceled {
		t.Fatalf("restored old timer status = %+v ok=%v, want active", restored, ok)
	}
	if st, ok := h.scheduler.Status(newTimer); ok && !st.Removed && !st.Canceled {
		t.Fatalf("failed reload leaked timer status = %+v", st)
	}

	// 旧定时器在失败重载后必须继续触发，且新定时器不得执行。
	if err := h.clock.Advance(time.Minute); err != nil {
		t.Fatalf("advance after failed reload: %v", err)
	}
	if err := h.scheduler.RunDue(t.Context()); err != nil {
		t.Fatalf("RunDue after failed reload: %v", err)
	}
	effects := h.emitter.snapshot()
	if len(effects) != 2 || effects[1].Chat.ID != "999" || effectTexts(effects)[1] != "tick" {
		t.Fatalf("effects after failed reload = %+v, want second old tick", effects)
	}

	// 故障解除后重载应成功替换为 new timer，且无旧任务残留。
	store.setFailKey("")
	if err := h.host.ReloadPlugin(t.Context(), "workflow"); err != nil {
		t.Fatalf("ReloadPlugin after clearing fault: %v", err)
	}
	jobs = h.scheduler.Jobs()
	if len(jobs) != 1 || jobs[0] != newTimer {
		t.Fatalf("Jobs after successful reload = %v, want [%s]", jobs, newTimer)
	}
	newStatus, ok := h.scheduler.Status(newTimer)
	if !ok || newStatus.Removed || newStatus.Canceled {
		t.Fatalf("reloaded timer status = %+v ok=%v, want active", newStatus, ok)
	}
}
