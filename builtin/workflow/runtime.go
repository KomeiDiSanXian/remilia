package workflow

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	coreworkflow "github.com/KomeiDiSanXian/remilia/v2/workflow"
)

func commandDefinition() command.Definition {
	return command.Definition{
		Name:        "workflow",
		Usage:       "/workflow status|report",
		Summary:     "查看声明式工作流状态与 dry-run 报告",
		Category:    "管理",
		Permissions: []string{"admin"},
		Description: "工作流由 plugins.workflow 配置；/workflow report 输出最近一次 dry-run/离线计划报告。",
		Subcommands: []command.Subcommand{
			{Name: "status", Usage: "/workflow status", Summary: "查看规则数、dry-run/离线模式与计数"},
			{Name: "report", Usage: "/workflow report", Summary: "输出 dry-run/回放计划 JSON（已脱敏）"},
		},
		Examples: []string{"/workflow status", "/workflow report"},
	}
}

// syncTimersLocked 原子同步定时器任务：先移除旧 workflow/ 前缀任务，再按新文档
// 注册；任何注册失败都恢复旧文档的定时任务并返回错误（旧规则继续工作）。
func (p *Plugin) syncTimersLocked(doc, oldDoc *coreworkflow.Document) error {
	if p.scheduler == nil {
		if hasTimerRules(doc) {
			return errors.New("workflow: timer trigger requires scheduler")
		}
		return nil
	}
	p.scheduler.RemoveByPrefix(timerJobPrefix)
	if err := p.addTimerJobs(doc); err != nil {
		p.scheduler.RemoveByPrefix(timerJobPrefix)
		if oldDoc != nil {
			if restoreErr := p.addTimerJobs(oldDoc); restoreErr != nil && p.logger != nil {
				p.logger.Warn("workflow: restore timers after failed reload", "error", restoreErr)
			}
		}
		return err
	}
	return nil
}

func (p *Plugin) restoreTimersLocked(oldDoc *coreworkflow.Document) {
	if p.scheduler == nil {
		return
	}
	p.scheduler.RemoveByPrefix(timerJobPrefix)
	if oldDoc != nil {
		if err := p.addTimerJobs(oldDoc); err != nil && p.logger != nil {
			p.logger.Warn("workflow: restore timers", "error", err)
		}
	}
}

func hasTimerRules(doc *coreworkflow.Document) bool {
	if doc == nil {
		return false
	}
	for i := range doc.Rules {
		rule := &doc.Rules[i]
		if rule.Enabled && rule.Trigger.Type == coreworkflow.TriggerTimer {
			return true
		}
	}
	return false
}

func (p *Plugin) addTimerJobs(doc *coreworkflow.Document) error {
	if doc == nil || p.scheduler == nil {
		return nil
	}
	for i := range doc.Rules {
		rule := &doc.Rules[i]
		if !rule.Enabled || rule.Trigger.Type != coreworkflow.TriggerTimer {
			continue
		}
		name := fmt.Sprintf("workflow/%s/timer", rule.ID)
		ruleID := rule.ID
		job := p.timerCallback(ruleID)
		var err error
		switch {
		case rule.Trigger.Every != "":
			interval, parseErr := time.ParseDuration(rule.Trigger.Every)
			if parseErr != nil {
				return fmt.Errorf("workflow: timer rule %s: %w", rule.ID, parseErr)
			}
			err = p.scheduler.Every(name, interval, job)
		case rule.Trigger.After != "":
			delay, parseErr := time.ParseDuration(rule.Trigger.After)
			if parseErr != nil {
				return fmt.Errorf("workflow: timer rule %s: %w", rule.ID, parseErr)
			}
			err = p.scheduler.After(name, delay, job)
		case rule.Trigger.Cron != "":
			err = p.scheduler.AddCron(name, rule.Trigger.Cron, job)
		default:
			err = errors.New("timer trigger has no schedule")
		}
		if err != nil {
			return fmt.Errorf("workflow: timer rule %s: %w", rule.ID, err)
		}
	}
	return nil
}

func (p *Plugin) timerCallback(ruleID string) func(context.Context) error {
	return func(ctx context.Context) error {
		return p.runTimer(ctx, ruleID)
	}
}

func (p *Plugin) runTimer(jobCtx context.Context, ruleID string) error {
	p.lifeMu.Lock()
	if p.closed {
		p.lifeMu.Unlock()
		return nil
	}
	p.inflight.Add(1)
	p.lifeMu.Unlock()
	defer p.inflight.Done()
	doc := p.exec.Document()
	if doc == nil {
		return nil
	}
	found := false
	for i := range doc.Rules {
		if doc.Rules[i].ID == ruleID && doc.Rules[i].Enabled && doc.Rules[i].Trigger.Type == coreworkflow.TriggerTimer {
			found = true
			break
		}
	}
	if !found {
		return nil
	}
	at := p.primitives.Now().UTC()
	ev, err := p.exec.NewTimerEvent(ruleID, at)
	if err != nil {
		return err
	}
	ctx := coreworkflow.WithTimerRule(jobCtx, ruleID)
	if ctx == nil {
		ctx = context.Background()
	}
	if p.emitter != nil {
		ctx = engine.WithEmitter(ctx, p.emitter)
	}
	return p.engine.Process(ctx, ev)
}
