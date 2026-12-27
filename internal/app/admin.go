package app

import (
	"context"
	"errors"
	"sort"
	"sync"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/fsm"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/job"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
)

// Admin 是本节点的账号管理句柄注册表（#187）。
//
// 写 API 需要从账号 key 定位当前运行时的插件 Host / FSM / Scheduler；这些对象由
// BuildRuntimeWithOptions 构造，生命周期与 runtime 一致。这里只做注册与窄接口
// 适配，control 仍然不依赖 runtime/plugin/fsm/scheduler 的内部结构。
type Admin struct {
	mu       sync.RWMutex
	accounts map[string]*AccountAdmin
}

// AccountAdmin 是单个账号的管理句柄。
type AccountAdmin struct {
	Account   identity.AccountRef
	Registry  *plugin.Registry
	Host      *plugin.Host
	Engine    *engine.Engine
	FSM       *fsm.Manager
	Scheduler *scheduler.Scheduler
	// active 是可选运行态判定；nil 表示始终可用（直接构造的测试/嵌入句柄）。
	active func() bool
}

// SetActivePredicate 设置该账号句柄是否处于可管理状态（active/owned）。
func (h *AccountAdmin) SetActivePredicate(fn func() bool) {
	if h == nil {
		return
	}
	h.active = fn
}

func (h *AccountAdmin) available() bool {
	return h != nil && (h.active == nil || h.active())
}

// NewAdmin 创建空的账号管理注册表。
func NewAdmin() *Admin {
	return &Admin{accounts: make(map[string]*AccountAdmin)}
}

// NewAccountAdmin 构造一个账号管理句柄；参数可以为 nil（对应能力会返回 409/500）。
func NewAccountAdmin(account identity.AccountRef, registry *plugin.Registry, host *plugin.Host, manager *fsm.Manager, sched *scheduler.Scheduler) *AccountAdmin {
	return &AccountAdmin{
		Account:   account,
		Registry:  registry,
		Host:      host,
		FSM:       manager,
		Scheduler: sched,
	}
}

// Register 注册/替换某个账号的管理句柄。
func (a *Admin) Register(handle *AccountAdmin) {
	if a == nil || handle == nil {
		return
	}
	a.mu.Lock()
	if a.accounts == nil {
		a.accounts = make(map[string]*AccountAdmin)
	}
	a.accounts[handle.Account.Key()] = handle
	a.mu.Unlock()
}

// Unregister 仅在当前注册的仍是 handle 时移除，避免旧 runtime 的 Stop 抢走新句柄。
func (a *Admin) Unregister(account identity.AccountRef, handle *AccountAdmin) {
	if a == nil {
		return
	}
	a.mu.Lock()
	if a.accounts[account.Key()] == handle {
		delete(a.accounts, account.Key())
	}
	a.mu.Unlock()
}

// Handle 返回账号当前的管理句柄。
func (a *Admin) Handle(account identity.AccountRef) (*AccountAdmin, bool) {
	if a == nil {
		return nil, false
	}
	a.mu.RLock()
	handle, ok := a.accounts[account.Key()]
	a.mu.RUnlock()
	if !ok || !handle.available() {
		return nil, false
	}
	return handle, true
}

// Plugins 实现 control.Config.Plugins。
func (a *Admin) Plugins(ctx context.Context, account identity.AccountRef, action control.PluginAction, name string) (control.PluginState, error) {
	handle, ok := a.Handle(account)
	if !ok {
		return control.PluginState{}, control.NotFoundf("account %s is not running on this node", account.Key())
	}
	return handle.PluginAction(ctx, action, name)
}

func (a *Admin) engineFor(account identity.AccountRef) (*engine.Engine, error) {
	handle, ok := a.Handle(account)
	if !ok {
		return nil, control.NotFoundf("account %s is not running on this node", account.Key())
	}
	if handle.Engine == nil {
		return nil, control.Internalf("engine is not available")
	}
	return handle.Engine, nil
}

// EngineCommands 实现 control.EngineControl。
func (a *Admin) EngineCommands(ctx context.Context, account identity.AccountRef) ([]engine.CommandInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	eng, err := a.engineFor(account)
	if err != nil {
		return nil, err
	}
	return eng.Commands(), nil
}

// EngineMatcherStats 实现 control.EngineControl。
func (a *Admin) EngineMatcherStats(ctx context.Context, account identity.AccountRef) (engine.MatcherStats, error) {
	if err := ctx.Err(); err != nil {
		return engine.MatcherStats{}, err
	}
	eng, err := a.engineFor(account)
	if err != nil {
		return engine.MatcherStats{}, err
	}
	return eng.MatcherStats(), nil
}

// EngineMatcherGroups 实现 control.EngineControl。
func (a *Admin) EngineMatcherGroups(ctx context.Context, account identity.AccountRef) ([]engine.MatcherGroupInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	eng, err := a.engineFor(account)
	if err != nil {
		return nil, err
	}
	return eng.MatcherGroups(), nil
}

// SetEngineGroupEnabled 实现 control.EngineControl。
func (a *Admin) SetEngineGroupEnabled(ctx context.Context, account identity.AccountRef, group string, enabled bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if group == "" {
		return control.Invalidf("matcher group is required")
	}
	eng, err := a.engineFor(account)
	if err != nil {
		return err
	}
	if enabled {
		return eng.EnableGroup(group)
	}
	return eng.DisableGroup(group)
}

// SetEngineGlobalBlock 实现 control.EngineControl。
func (a *Admin) SetEngineGlobalBlock(ctx context.Context, account identity.AccountRef, block bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	eng, err := a.engineFor(account)
	if err != nil {
		return err
	}
	eng.SetGlobalBlock(block)
	return nil
}

// FSMCancel 实现 control.Config.FSMCancel。
func (a *Admin) FSMCancel(ctx context.Context, ref control.FSMRef) error {
	handle, ok := a.Handle(ref.Account)
	if !ok {
		return control.NotFoundf("account %s is not running on this node", ref.Account.Key())
	}
	return handle.CancelFSM(ctx, ref)
}

// JobAction 实现 control.Config.JobAction。
func (a *Admin) JobAction(ctx context.Context, ref control.JobRef, action control.JobAction) (control.JobState, error) {
	handle, ok := a.Handle(ref.Account)
	if !ok {
		return control.JobState{}, control.NotFoundf("account %s is not running on this node", ref.Account.Key())
	}
	return handle.JobAction(ctx, ref.Job, action)
}

// Jobs 实现 control.Config.JobList。
func (a *Admin) Jobs(ctx context.Context, account identity.AccountRef) ([]control.JobState, error) {
	handle, ok := a.Handle(account)
	if !ok {
		return nil, control.NotFoundf("account %s is not running on this node", account.Key())
	}
	return handle.Jobs(ctx, account)
}

// JobStatus 实现 control.Config.JobStatus。
func (a *Admin) JobStatus(ctx context.Context, ref control.JobRef) (control.JobState, error) {
	handle, ok := a.Handle(ref.Account)
	if !ok {
		return control.JobState{}, control.NotFoundf("account %s is not running on this node", ref.Account.Key())
	}
	return handle.JobStatus(ctx, ref)
}

// JobHistory 实现 control.Config.JobHistory。
func (a *Admin) JobHistory(ctx context.Context, ref control.JobRef, limit int) ([]control.JobRecord, error) {
	handle, ok := a.Handle(ref.Account)
	if !ok {
		return nil, control.NotFoundf("account %s is not running on this node", ref.Account.Key())
	}
	return handle.JobHistory(ctx, ref, limit)
}

// PluginAction 执行插件 reload/enable/disable 并返回操作后的状态。
func (h *AccountAdmin) PluginAction(ctx context.Context, action control.PluginAction, name string) (control.PluginState, error) {
	if h == nil {
		return control.PluginState{}, control.Internalf("plugin host is not available")
	}
	if !h.available() {
		return control.PluginState{}, control.NotFoundf("account %s is not active on this node", h.Account.Key())
	}
	if h.Host == nil {
		return control.PluginState{}, control.Internalf("plugin host is not available")
	}
	manifest, ok := h.manifest(name)
	if !ok {
		return control.PluginState{}, control.NotFoundf("unknown account plugin %q", name)
	}
	switch action {
	case control.PluginReload:
		if err := h.Host.ReloadPlugin(ctx, name); err != nil {
			return control.PluginState{}, pluginError(name, action, err)
		}
	case control.PluginEnable:
		if err := h.Host.EnablePlugin(ctx, name); err != nil {
			return control.PluginState{}, pluginError(name, action, err)
		}
	case control.PluginDisable:
		if err := h.Host.DisablePlugin(ctx, name); err != nil {
			return control.PluginState{}, pluginError(name, action, err)
		}
	default:
		return control.PluginState{}, control.Invalidf("unsupported plugin action %q", action)
	}
	return control.PluginState{
		Name:       name,
		Scope:      string(manifest.Scope),
		Version:    manifest.Version,
		Enabled:    !h.Host.Disabled(name),
		Loaded:     h.Host.Loaded(name),
		Generation: uint64(h.Host.Generation()),
	}, nil
}

// CancelFSM 关闭一个活动会话。
func (h *AccountAdmin) CancelFSM(ctx context.Context, ref control.FSMRef) error {
	if h == nil || h.FSM == nil {
		return control.Internalf("fsm manager is not available")
	}
	if !h.available() {
		return control.NotFoundf("account %s is not active on this node", h.Account.Key())
	}
	canceled, err := h.FSM.Cancel(ctx, ref.Machine, ref.Chat, ref.User)
	if err != nil {
		switch {
		case errors.Is(err, fsm.ErrUnknownMachine):
			return control.NotFoundf("unknown fsm machine %q", ref.Machine)
		case errors.Is(err, fsm.ErrInvalidSessionRef):
			return control.Invalidf("%v", err)
		case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
			return err
		default:
			return control.Internalf("cancel fsm session: %v", err)
		}
	}
	if !canceled {
		return control.NotFoundf("fsm session %s/%s/%s is not active", ref.Machine, ref.Chat, ref.User)
	}
	return nil
}

// jobManager 返回账号 jobs 插件暴露的后台作业管理器（未加载时为 nil）。
func (h *AccountAdmin) jobManager() *job.Manager {
	if h == nil || h.Host == nil {
		return nil
	}
	inst, ok := h.Host.Get("jobs")
	if !ok {
		return nil
	}
	provider, ok := inst.(interface{ Manager() *job.Manager })
	if !ok {
		return nil
	}
	return provider.Manager()
}

// JobAction 手动运行或取消一个账号级任务（先查找 job.Manager，再查找 scheduler）。
func (h *AccountAdmin) JobAction(ctx context.Context, name string, action control.JobAction) (control.JobState, error) {
	if h == nil {
		return control.JobState{}, control.Internalf("account admin is not available")
	}
	if !h.available() {
		return control.JobState{}, control.NotFoundf("account %s is not active on this node", h.Account.Key())
	}
	if mgr := h.jobManager(); mgr != nil {
		if _, ok := mgr.Status(name); ok {
			switch action {
			case control.JobRun:
				if err := mgr.Run(ctx, name); err != nil {
					switch {
					case errors.Is(err, job.ErrOverlap):
						return control.JobState{}, control.Conflictf("job %q is already running", name)
					case errors.Is(err, job.ErrNotFound):
						return control.JobState{}, control.NotFoundf("unknown job %q", name)
					case errors.Is(err, job.ErrCanceled):
						return control.JobState{}, control.Conflictf("job %q is canceled", name)
					case errors.Is(err, job.ErrNotOwner), errors.Is(err, job.ErrStaleOwner):
						return control.JobState{}, control.Conflictf("run job %q: %v", name, err)
					default:
						return control.JobState{}, control.Internalf("run job %q: %v", name, err)
					}
				}
			case control.JobCancel:
				mgr.Cancel(name)
			default:
				return control.JobState{}, control.Invalidf("unsupported job action %q", action)
			}
			st, ok := mgr.Status(name)
			if !ok {
				return control.JobState{}, control.NotFoundf("unknown job %q", name)
			}
			return managerJobState(st), nil
		}
	}
	if h.Scheduler == nil {
		return control.JobState{}, control.Internalf("scheduler is not available")
	}
	if _, ok := h.Scheduler.Status(name); !ok {
		return control.JobState{}, control.NotFoundf("unknown scheduler job %q", name)
	}
	switch action {
	case control.JobRun:
		if err := h.Scheduler.RunNow(ctx, name); err != nil {
			switch {
			case errors.Is(err, scheduler.ErrJobRunning):
				return control.JobState{}, control.Conflictf("job %q is already running", name)
			case errors.Is(err, scheduler.ErrJobNotFound):
				return control.JobState{}, control.NotFoundf("unknown scheduler job %q", name)
			case errors.Is(err, scheduler.ErrNotOwner), errors.Is(err, scheduler.ErrStaleOwner):
				return control.JobState{}, control.Conflictf("run job %q: %v", name, err)
			default:
				return control.JobState{}, control.Internalf("run job %q: %v", name, err)
			}
		}
	case control.JobCancel:
		h.Scheduler.Remove(name)
	default:
		return control.JobState{}, control.Invalidf("unsupported job action %q", action)
	}
	status, ok := h.Scheduler.Status(name)
	if !ok {
		return control.JobState{}, control.NotFoundf("unknown scheduler job %q", name)
	}
	return jobState(status), nil
}

// Jobs 返回账号 scheduler 与 job.Manager 的任务状态（含持久化记录，按名称排序）。
func (h *AccountAdmin) Jobs(_ context.Context, _ identity.AccountRef) ([]control.JobState, error) {
	if h == nil {
		return nil, control.Internalf("account admin is not available")
	}
	if !h.available() {
		return nil, control.NotFoundf("account %s is not active on this node", h.Account.Key())
	}
	seen := make(map[string]bool)
	out := make([]control.JobState, 0)
	if mgr := h.jobManager(); mgr != nil {
		for _, st := range mgr.List() {
			seen[st.ID] = true
			out = append(out, managerJobState(st))
		}
	}
	if h.Scheduler != nil {
		for _, st := range h.Scheduler.Statuses() {
			if seen[st.Name] {
				continue
			}
			seen[st.Name] = true
			out = append(out, jobState(st))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// JobStatus 返回单个任务状态（优先 job.Manager）。
func (h *AccountAdmin) JobStatus(_ context.Context, ref control.JobRef) (control.JobState, error) {
	if h == nil {
		return control.JobState{}, control.Internalf("account admin is not available")
	}
	if !h.available() {
		return control.JobState{}, control.NotFoundf("account %s is not active on this node", h.Account.Key())
	}
	if mgr := h.jobManager(); mgr != nil {
		if st, ok := mgr.Status(ref.Job); ok {
			return managerJobState(st), nil
		}
	}
	if h.Scheduler != nil {
		if st, ok := h.Scheduler.Status(ref.Job); ok {
			return jobState(st), nil
		}
	}
	return control.JobState{}, control.NotFoundf("unknown job %q", ref.Job)
}

// JobHistory 返回任务历史的最近 limit 条（受存储 retention 上界约束）。
func (h *AccountAdmin) JobHistory(_ context.Context, ref control.JobRef, limit int) ([]control.JobRecord, error) {
	if limit <= 0 {
		limit = control.DefaultJobHistoryLimit
	}
	if limit > control.MaxJobHistoryLimit {
		limit = control.MaxJobHistoryLimit
	}
	if h == nil {
		return nil, control.Internalf("account admin is not available")
	}
	if !h.available() {
		return nil, control.NotFoundf("account %s is not active on this node", h.Account.Key())
	}
	if mgr := h.jobManager(); mgr != nil {
		if _, ok := mgr.Status(ref.Job); ok {
			records, _ := mgr.History(ref.Job, limit)
			out := make([]control.JobRecord, 0, len(records))
			for _, r := range records {
				out = append(out, control.JobRecord{
					Run: r.Run, Start: r.Start, End: r.End, ScheduledAt: r.ScheduledAt,
					Duration: r.Duration, Attempts: r.Attempts, Success: r.Success,
					Skipped: r.Skipped, Interrupted: r.Interrupted, Error: r.Error,
				})
			}
			return out, nil
		}
	}
	if h.Scheduler != nil {
		if _, ok := h.Scheduler.Status(ref.Job); ok {
			records, _ := h.Scheduler.History(ref.Job, limit)
			out := make([]control.JobRecord, 0, len(records))
			for _, r := range records {
				out = append(out, control.JobRecord{
					Start: r.Start, End: r.End, ScheduledAt: r.Scheduled,
					Duration: r.Duration, Success: r.Success, Skipped: r.Skipped, Error: r.Error,
				})
			}
			return out, nil
		}
	}
	return nil, control.NotFoundf("unknown job %q", ref.Job)
}

// JobsAll 返回本节点所有账号的作业列表（GET /api/v1/jobs，#430）。
func (a *Admin) JobsAll(ctx context.Context) ([]control.JobListEntry, error) {
	if a == nil {
		return nil, nil
	}
	a.mu.RLock()
	handles := make([]*AccountAdmin, 0, len(a.accounts))
	for _, h := range a.accounts {
		if h.available() {
			handles = append(handles, h)
		}
	}
	a.mu.RUnlock()
	sort.Slice(handles, func(i, j int) bool { return handles[i].Account.Key() < handles[j].Account.Key() })
	out := make([]control.JobListEntry, 0)
	var errs []error
	for _, h := range handles {
		jobs, err := h.Jobs(ctx, h.Account)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, job := range jobs {
			out = append(out, control.JobListEntry{Account: h.Account, Job: job})
		}
	}
	if len(errs) > 0 {
		return out, errors.Join(errs...)
	}
	return out, nil
}

// FSMList 返回本节点所有账号的活动 FSM 会话（GET /api/v1/fsm，#430）。
func (a *Admin) FSMList(ctx context.Context) ([]control.FSMSessionEntry, error) {
	if a == nil {
		return nil, nil
	}
	a.mu.RLock()
	handles := make([]*AccountAdmin, 0, len(a.accounts))
	for _, h := range a.accounts {
		if h.available() {
			handles = append(handles, h)
		}
	}
	a.mu.RUnlock()
	sort.Slice(handles, func(i, j int) bool { return handles[i].Account.Key() < handles[j].Account.Key() })
	out := make([]control.FSMSessionEntry, 0)
	for _, h := range handles {
		if h.FSM == nil {
			continue
		}
		sessions, err := h.FSM.AllSessions(ctx)
		if err != nil {
			return out, err
		}
		for _, session := range sessions {
			out = append(out, control.FSMSessionEntry{
				Account:    h.Account,
				Machine:    session.Machine,
				Scope:      string(session.Scope),
				Chat:       session.ChatID,
				User:       session.UserID,
				State:      session.State,
				Generation: session.Generation,
				CreatedAt:  session.CreatedAt,
				UpdatedAt:  session.UpdatedAt,
			})
		}
	}
	return out, nil
}

// PluginInventory 返回本节点账号级 Host 的插件清单（#430）。
func (a *Admin) PluginInventory() []control.PluginInventoryEntry {
	if a == nil {
		return nil
	}
	a.mu.RLock()
	handles := make([]*AccountAdmin, 0, len(a.accounts))
	for _, h := range a.accounts {
		if h.available() {
			handles = append(handles, h)
		}
	}
	a.mu.RUnlock()
	sort.Slice(handles, func(i, j int) bool { return handles[i].Account.Key() < handles[j].Account.Key() })
	out := make([]control.PluginInventoryEntry, 0)
	for _, h := range handles {
		if h.Host == nil {
			continue
		}
		for _, item := range h.Host.Inventory() {
			out = append(out, control.PluginInventoryEntry{
				Plugin:     item.Name,
				Scope:      string(item.Scope),
				Account:    item.Account,
				Version:    item.Version,
				Enabled:    item.Enabled,
				Loaded:     item.Loaded,
				Generation: uint64(item.Generation),
			})
		}
	}
	return out
}

// JobMetrics 汇总本节点账号的 scheduler/job 指标（#431）。
func (a *Admin) JobMetrics() []control.JobMetric {
	if a == nil {
		return nil
	}
	a.mu.RLock()
	handles := make([]*AccountAdmin, 0, len(a.accounts))
	for _, h := range a.accounts {
		if h.available() {
			handles = append(handles, h)
		}
	}
	a.mu.RUnlock()
	sort.Slice(handles, func(i, j int) bool { return handles[i].Account.Key() < handles[j].Account.Key() })
	out := make([]control.JobMetric, 0, len(handles)*2)
	for _, h := range handles {
		if h.Scheduler != nil {
			s := h.Scheduler.Stats()
			out = append(out, control.JobMetric{
				Account: h.Account,
				Source:  "scheduler",
				Stats: control.JobMetricStats{
					Scheduled: s.Scheduled, Runs: s.Runs, Failures: s.Failures, Retries: s.Retries,
					Missed: s.Missed, LeaderSkips: s.LeaderSkips, RetentionCleanup: s.RetentionCleanup,
					Corrupt: s.Corrupt, StaleCommits: s.StaleCommits,
				},
			})
		}
		if mgr := h.jobManager(); mgr != nil {
			s := mgr.Stats()
			out = append(out, control.JobMetric{
				Account: h.Account,
				Source:  "job",
				Stats: control.JobMetricStats{
					Scheduled: s.Scheduled, Runs: s.Runs, Failures: s.Failures, Retries: s.Retries,
					Missed: s.Missed, LeaderSkips: s.LeaderSkips, RetentionCleanup: s.RetentionCleanup,
					Corrupt: s.Corrupt, StaleCommits: s.StaleCommits,
				},
			})
		}
	}
	return out
}

func (h *AccountAdmin) manifest(name string) (plugin.Manifest, bool) {
	if h.Registry == nil {
		return plugin.Manifest{}, false
	}
	manifest, ok := h.Registry.Manifest(name)
	if !ok || manifest.Scope != plugin.ScopeAccount {
		return plugin.Manifest{}, false
	}
	return manifest, true
}

func pluginError(name string, action control.PluginAction, err error) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	return control.Conflictf("plugin %q %s: %v", name, action, err)
}

func jobState(status scheduler.JobStatus) control.JobState {
	return control.JobState{
		Name:         status.Name,
		Kind:         status.Kind,
		Schedule:     status.Schedule,
		Timezone:     status.Timezone,
		Jitter:       status.Jitter,
		Singleton:    status.Singleton,
		MissedPolicy: string(status.MissedPolicy),
		Next:         status.Next,
		Running:      status.Running,
		Removed:      status.Removed,
		Canceled:     status.Canceled,
		Runs:         status.Runs,
		Failures:     status.Failures,
		Skips:        status.Skips,
		HasRun:       status.HasRun,
		LastSuccess:  status.LastSuccess,
		LastStart:    status.LastStart,
		LastEnd:      status.LastEnd,
		LastDuration: status.LastDuration,
		LastError:    status.LastError,
	}
}

func managerJobState(st job.Status) control.JobState {
	return control.JobState{
		Name:         st.ID,
		Kind:         "job",
		Schedule:     st.Schedule,
		Timezone:     st.Timezone,
		Jitter:       st.Jitter,
		Singleton:    st.Singleton,
		MissedPolicy: string(st.MissedPolicy),
		MaxBackfill:  st.MaxBackfill,
		State:        string(st.State),
		Next:         st.Next,
		Running:      st.Running,
		Canceled:     st.State == job.StateCanceled,
		Attempts:     st.Attempts,
		Runs:         st.Runs,
		Failures:     st.Failures,
		Skips:        st.Skips,
		HasRun:       st.HasRun,
		LastSuccess:  st.LastSuccess,
		LastStart:    st.LastStart,
		LastEnd:      st.LastEnd,
		LastDuration: st.LastDuration,
		LastError:    st.LastError,
	}
}
