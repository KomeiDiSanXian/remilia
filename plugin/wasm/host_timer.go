package wasm

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

const (
	maxTimerIDBytes = 64
	maxTimerMillis  = int64(30 * 24 * time.Hour / time.Millisecond)
	// maxTimersPerPlugin 限制单个插件实例同时注册的定时器数量，避免沙箱
	// 插件无限创建定时器耗尽宿主调度器/内存（#915）。
	maxTimersPerPlugin = 64
)

type schedulerHostRequest struct {
	Op         string `json:"op"`
	ID         string `json:"id"`
	IntervalMS int64  `json:"interval_ms"`
	DelayMS    int64  `json:"delay_ms"`
}

type timerHostInfo struct {
	ID       string    `json:"id"`
	Kind     string    `json:"kind"`
	Next     time.Time `json:"next"`
	Interval int64     `json:"interval_ms,omitempty"`
}

type hostTimerState struct {
	ID         string
	Kind       string
	IntervalMS int64
}

func validateTimerID(id string) error {
	if id == "" {
		return errors.New("timer id is required")
	}
	if len(id) > maxTimerIDBytes {
		return fmt.Errorf("timer id exceeds %d bytes", maxTimerIDBytes)
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.' {
			continue
		}
		return errors.New("timer id may only contain [A-Za-z0-9_.-]")
	}
	return nil
}

func (p *Plugin) timerJobName(id string) string {
	return p.manifest.Name + "/wasm-timer/" + id
}

func (p *Plugin) handleScheduler(_ context.Context, raw []byte) (any, *HostError) {
	if p.scheduler == nil {
		return nil, p.hostError(HostErrUnavailable, plugin.CapabilityScheduler, "scheduler is not configured")
	}
	var req schedulerHostRequest
	if err := jsonx.Unmarshal(raw, &req); err != nil {
		return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityScheduler, "decode scheduler request: "+err.Error())
	}
	op := strings.ToLower(strings.TrimSpace(req.Op))
	switch op {
	case "every", "after":
		if err := validateTimerID(req.ID); err != nil {
			return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityScheduler, err.Error())
		}
		delayMS := req.DelayMS
		kind := "after"
		if op == "every" {
			delayMS = req.IntervalMS
			kind = "every"
		}
		if delayMS <= 0 {
			return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityScheduler, "timer duration must be positive")
		}
		if delayMS > maxTimerMillis {
			return nil, p.hostError(HostErrLimitExceeded, plugin.CapabilityScheduler, fmt.Sprintf("timer duration %dms exceeds limit %dms", delayMS, int64(maxTimerMillis)))
		}
		p.timersMu.Lock()
		if p.timers == nil {
			p.timers = make(map[string]hostTimerState)
		}
		if _, exists := p.timers[req.ID]; exists {
			p.timersMu.Unlock()
			return nil, p.hostError(HostErrConflict, plugin.CapabilityScheduler, fmt.Sprintf("timer %q is already registered", req.ID))
		}
		if len(p.timers) >= maxTimersPerPlugin {
			p.timersMu.Unlock()
			return nil, p.hostError(HostErrLimitExceeded, plugin.CapabilityScheduler, fmt.Sprintf("timer count exceeds limit %d", maxTimersPerPlugin))
		}
		p.timers[req.ID] = hostTimerState{ID: req.ID, Kind: kind, IntervalMS: delayMS}
		p.timersMu.Unlock()

		job := p.timerJobName(req.ID)
		duration := time.Duration(delayMS) * time.Millisecond
		fn := func(ctx context.Context) error {
			return p.fireTimer(ctx, req.ID)
		}
		var err error
		if kind == "every" {
			err = p.scheduler.Every(job, duration, fn)
		} else {
			err = p.scheduler.After(job, duration, fn)
		}
		if err != nil {
			p.timersMu.Lock()
			delete(p.timers, req.ID)
			p.timersMu.Unlock()
			code := HostErrState
			if strings.Contains(err.Error(), "already registered") {
				code = HostErrConflict
			}
			return nil, p.hostError(code, plugin.CapabilityScheduler, err.Error())
		}
		next, _ := p.scheduler.Next(job)
		return timerHostInfo{ID: req.ID, Kind: kind, Next: next, Interval: delayMS}, nil
	case "cancel":
		if err := validateTimerID(req.ID); err != nil {
			return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityScheduler, err.Error())
		}
		p.timersMu.Lock()
		_, ok := p.timers[req.ID]
		if ok {
			delete(p.timers, req.ID)
		}
		p.timersMu.Unlock()
		if !ok {
			return nil, p.hostError(HostErrNotFound, plugin.CapabilityScheduler, "timer not found")
		}
		p.scheduler.Remove(p.timerJobName(req.ID))
		return map[string]any{"canceled": true}, nil
	case "list":
		p.timersMu.Lock()
		ids := make([]string, 0, len(p.timers))
		for id := range p.timers {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		out := make([]timerHostInfo, 0, len(ids))
		for _, id := range ids {
			state := p.timers[id]
			next, _ := p.scheduler.Next(p.timerJobName(id))
			out = append(out, timerHostInfo{ID: id, Kind: state.Kind, Next: next, Interval: state.IntervalMS})
		}
		p.timersMu.Unlock()
		return map[string]any{"timers": out}, nil
	default:
		return nil, p.hostError(HostErrInvalidArgument, plugin.CapabilityScheduler, fmt.Sprintf("unsupported scheduler op %q", req.Op))
	}
}

func (p *Plugin) fireTimer(ctx context.Context, id string) error {
	p.timersMu.Lock()
	info, ok := p.timers[id]
	if !ok {
		p.timersMu.Unlock()
		return nil
	}
	if info.Kind == "after" {
		delete(p.timers, id)
	}
	p.timersMu.Unlock()

	p.stats.timerFires.Add(1)
	now := p.now().UTC()
	accountKey := ""
	tenant, platform, accountID := "", "", ""
	if p.account != nil {
		accountKey = p.account.Key()
		tenant, platform, accountID = p.account.Tenant, p.account.Platform, p.account.Account
	}
	base := event.Event{
		Schema:     event.SchemaVersion,
		ID:         fmt.Sprintf("wasm-timer:%s:%s:%s", accountKey, p.manifest.Name, id),
		DedupKey:   fmt.Sprintf("wasm-timer:%s:%s:%s:%d", accountKey, p.manifest.Name, id, now.UnixMilli()),
		Tenant:     tenant,
		Platform:   platform,
		Account:    accountID,
		Kind:       event.KindSynthetic,
		OccurredAt: now,
		ReceivedAt: now,
	}
	req := request{
		Schema: SchemaVersion,
		Op:     OpTimer,
		Event:  base,
		Timer: &TimerRequest{
			ID:      id,
			Kind:    info.Kind,
			FiredAt: now,
		},
	}
	effects, err := p.invoke(ctx, req, normalizeOptions{
		name:    p.manifest.Name,
		base:    base,
		op:      OpTimer,
		timerID: id,
	})
	if err != nil {
		if errors.Is(err, ErrClosed) {
			return nil
		}
		p.logCallFailure("malformed", "timer "+id+": "+err.Error())
		return fmt.Errorf("wasm plugin %s: timer %s: %w", p.manifest.Name, id, err)
	}
	if len(effects) == 0 {
		return nil
	}
	if p.emitter == nil {
		return fmt.Errorf("wasm plugin %s: timer %s: emitter is not configured", p.manifest.Name, id)
	}
	emitCtx := context.WithoutCancel(normalizeHostContext(ctx))
	var errs []error
	for i, eff := range effects {
		if err := p.emitter.Emit(emitCtx, eff); err != nil {
			errs = append(errs, fmt.Errorf("effect[%d]: %w", i, err))
		}
	}
	return errors.Join(errs...)
}

// stopTimers 在关闭/卸载时移除本实例注册的全部定时器并清空本地索引。
func (p *Plugin) stopTimers() {
	if p == nil {
		return
	}
	p.timersMu.Lock()
	p.timers = nil
	p.timersMu.Unlock()
	if p.scheduler != nil {
		p.scheduler.RemoveByPrefix(p.manifest.Name + "/wasm-timer/")
	}
}
