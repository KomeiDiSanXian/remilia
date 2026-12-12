package updater

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	stateKeyLastGood  = "last_good"
	stateKeyHistory   = "history"
	stateKeyLastCheck = "last_check"
)

// historyEntry 是一条更新历史；history 保持在 historyLimit 条以内。
type historyEntry struct {
	Action string    `json:"action"`
	From   string    `json:"from,omitempty"`
	To     string    `json:"to,omitempty"`
	Result string    `json:"result"`
	Detail string    `json:"detail,omitempty"`
	At     time.Time `json:"at"`
}

type lastCheck struct {
	Version string    `json:"version"`
	Channel string    `json:"channel"`
	At      time.Time `json:"at"`
}

func (p *Plugin) setLastGood(ctx context.Context, version string) {
	if p.store == nil || version == "" {
		return
	}
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	if err := p.store.Put(ctx, stateNamespace, stateKeyLastGood, []byte(version)); err != nil {
		p.logger.Warn("updater: 保存 last_good 失败", "err", err)
	}
}

func (p *Plugin) lastGood(ctx context.Context) (string, bool) {
	if p.store == nil {
		return "", false
	}
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	data, err := p.store.Get(ctx, stateNamespace, stateKeyLastGood)
	if err != nil {
		if !errors.Is(err, state.ErrNotFound) {
			p.logger.Warn("updater: 读取 last_good 失败", "err", err)
		}
		return "", false
	}
	return string(data), true
}

func (p *Plugin) appendHistory(ctx context.Context, entry historyEntry) {
	if p.store == nil {
		return
	}
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	history := p.loadHistoryLocked(ctx)
	history = append(history, entry)
	if len(history) > historyLimit {
		history = history[len(history)-historyLimit:]
	}
	data, err := jsonx.Marshal(history)
	if err != nil {
		p.logger.Warn("updater: 序列化更新历史失败", "err", err)
		return
	}
	if err := p.store.Put(ctx, stateNamespace, stateKeyHistory, data); err != nil {
		p.logger.Warn("updater: 保存更新历史失败", "err", err)
	}
}

func (p *Plugin) history(ctx context.Context) []historyEntry {
	if p.store == nil {
		return nil
	}
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	return p.loadHistoryLocked(ctx)
}

func (p *Plugin) loadHistoryLocked(ctx context.Context) []historyEntry {
	data, err := p.store.Get(ctx, stateNamespace, stateKeyHistory)
	if err != nil {
		if !errors.Is(err, state.ErrNotFound) {
			p.logger.Warn("updater: 读取更新历史失败", "err", err)
		}
		return nil
	}
	var history []historyEntry
	if err := jsonx.Unmarshal(data, &history); err != nil {
		p.logger.Warn("updater: 解析更新历史失败", "err", err)
		return nil
	}
	return history
}

func (p *Plugin) saveLastCheck(ctx context.Context, check lastCheck) {
	if p.store == nil {
		return
	}
	data, err := jsonx.Marshal(check)
	if err != nil {
		return
	}
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	if err := p.store.Put(ctx, stateNamespace, stateKeyLastCheck, data); err != nil {
		p.logger.Warn("updater: 保存 last_check 失败", "err", err)
	}
}

func (p *Plugin) loadLastCheck(ctx context.Context) (lastCheck, bool) {
	if p.store == nil {
		return lastCheck{}, false
	}
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	data, err := p.store.Get(ctx, stateNamespace, stateKeyLastCheck)
	if err != nil {
		return lastCheck{}, false
	}
	var check lastCheck
	if err := jsonx.Unmarshal(data, &check); err != nil {
		return lastCheck{}, false
	}
	return check, true
}

// sameVersion 比较两个版本字符串（容忍 v 前缀）；解析失败时退化为字符串比较。
func sameVersion(a, b string) bool {
	va, errA := plugin.ParseVersion(a)
	vb, errB := plugin.ParseVersion(b)
	if errA == nil && errB == nil {
		return va.Compare(vb) == 0
	}
	return strings.TrimPrefix(strings.TrimSpace(a), "v") == strings.TrimPrefix(strings.TrimSpace(b), "v")
}
