package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/secret"
)

// configApplyBackend 是热加载事务使用的运行期后端；*runtime.AccountManager 实现它。
type configApplyBackend interface {
	ReloadPluginConfig(ctx context.Context, name string, raw map[string]any) error
	ReloadSchedulerJobs(ctx context.Context, settings scheduler.ServiceConfig) error
}

// configLogApplier 是日志子系统的最小热加载接口；*logManager 实现它。
type configLogApplier interface {
	Apply(LoggingConfig) error
}

// configEgressUpdater 是 egress 订阅密钥轮换接口；*egress.Dispatcher 实现它。
type configEgressUpdater interface {
	UpdateSecrets(egress.Config) error
}

const configApplyTimeout = 10 * time.Second

// runtimeConfigApplier 把 #554 的通用插件/声明式作业/日志热加载与回滚逻辑
// 从 main 闭包中抽离，便于确定性集成测试与失败注入。
type runtimeConfigApplier struct {
	registry       *plugin.Registry
	log            configLogApplier
	secretRegistry *secret.Registry
	egress         configEgressUpdater
	manager        func() configApplyBackend
}

func (a *runtimeConfigApplier) canReloadPlugin(name string) bool {
	if a == nil || a.registry == nil {
		return false
	}
	manifest, ok := a.registry.Manifest(name)
	if !ok || manifest.Scope != plugin.ScopeAccount {
		return false
	}
	return a.registry.SupportsInPlaceReload(name)
}

func (a *runtimeConfigApplier) Classify(previous, next *Config) app.ConfigChangeClassification {
	return app.ClassifyConfigChanges(previous, next, a.canReloadPlugin)
}

func (a *runtimeConfigApplier) backend() configApplyBackend {
	if a == nil || a.manager == nil {
		return nil
	}
	return a.manager()
}

// Apply 事务式应用 previous -> next 的全部热加载变更。
//
// 顺序：插件（按名排序）→ scheduler.jobs → logging；任一步失败都会按相反
// 顺序回滚已完成步骤并保留旧配置/旧实例。失败回滚使用独立超时 ctx，避免请求
// 取消导致回滚本身被取消。
func (a *runtimeConfigApplier) Apply(ctx context.Context, previous, next *Config) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if previous == nil {
		previous = next
	}
	classification := a.Classify(previous, next)
	mgr := a.backend()
	if (len(classification.AppliedPlugins) > 0 || a.schedulerJobsApplied(previous, next, classification)) && mgr == nil {
		return errors.New("config: runtime manager not started")
	}

	type pluginRollback struct {
		name string
		raw  map[string]any
	}
	var appliedPlugins []pluginRollback
	schedulerApplied := false
	loggingApplied := false

	rollback := func() error {
		var errs []error
		if loggingApplied && a.log != nil {
			if err := a.log.Apply(previous.Logging); err != nil {
				errs = append(errs, fmt.Errorf("rollback logging: %w", err))
			}
		}
		if schedulerApplied && mgr != nil {
			oldSettings, err := previous.Scheduler.Settings()
			if err != nil {
				errs = append(errs, fmt.Errorf("rollback scheduler.jobs: %w", err))
			} else {
				rbCtx, cancel := context.WithTimeout(context.Background(), configApplyTimeout)
				if err := mgr.ReloadSchedulerJobs(rbCtx, oldSettings); err != nil {
					errs = append(errs, fmt.Errorf("rollback scheduler.jobs: %w", err))
				}
				cancel()
			}
		}
		for _, item := range slices.Backward(appliedPlugins) {

			rbCtx, cancel := context.WithTimeout(context.Background(), configApplyTimeout)
			if err := mgr.ReloadPluginConfig(rbCtx, item.name, item.raw); err != nil {
				errs = append(errs, fmt.Errorf("rollback plugins.%s: %w", item.name, err))
			}
			cancel()
		}
		return errors.Join(errs...)
	}
	fail := func(step string, cause error) error {
		if rbErr := rollback(); rbErr != nil {
			return fmt.Errorf("config: apply %s: %w (rollback failed: %v)", step, cause, rbErr)
		}
		return fmt.Errorf("config: apply %s: %w", step, cause)
	}

	for _, name := range classification.AppliedPlugins {
		oldRaw := clonePluginRaw(previous.Plugins[name])
		newRaw := clonePluginRaw(next.Plugins[name])
		// 先登记回滚项：多账号部分成功/失败时也把该插件恢复到旧配置。
		appliedPlugins = append(appliedPlugins, pluginRollback{name: name, raw: oldRaw})
		applyCtx, cancel := context.WithTimeout(ctx, configApplyTimeout)
		err := mgr.ReloadPluginConfig(applyCtx, name, newRaw)
		cancel()
		if err != nil {
			return fail("plugins."+name, err)
		}
	}

	if a.schedulerJobsApplied(previous, next, classification) {
		newSettings, err := next.Scheduler.Settings()
		if err != nil {
			return fail("scheduler.jobs", err)
		}
		schedulerApplied = true
		applyCtx, cancel := context.WithTimeout(ctx, configApplyTimeout)
		err = mgr.ReloadSchedulerJobs(applyCtx, newSettings)
		cancel()
		if err != nil {
			return fail("scheduler.jobs", err)
		}
	}

	if a.log != nil && previous.Logging != next.Logging {
		if err := a.log.Apply(next.Logging); err != nil {
			return fail("logging", err)
		}
		loggingApplied = true
	}
	return nil
}

func (a *runtimeConfigApplier) schedulerJobsApplied(previous, next *Config, classification app.ConfigChangeClassification) bool {
	if !app.SchedulerJobsOnlyChange(previous, next) {
		return false
	}
	return slices.Contains(classification.AppliedSections, "scheduler")
}

// Rollback 在 Apply 成功但后续密钥/egress 应用失败时，把已应用的热加载变更恢复为
// previous 对应的运行期状态。
func (a *runtimeConfigApplier) Rollback(_ context.Context, previous, next *Config) error {
	if previous == nil {
		return nil
	}
	if next == nil {
		next = previous
	}
	classification := a.Classify(previous, next)
	mgr := a.backend()
	var errs []error
	if a.log != nil && previous.Logging != next.Logging {
		if err := a.log.Apply(previous.Logging); err != nil {
			errs = append(errs, fmt.Errorf("rollback logging: %w", err))
		}
	}
	if a.schedulerJobsApplied(previous, next, classification) && mgr != nil {
		oldSettings, err := previous.Scheduler.Settings()
		if err != nil {
			errs = append(errs, fmt.Errorf("rollback scheduler.jobs: %w", err))
		} else {
			rbCtx, cancel := context.WithTimeout(context.Background(), configApplyTimeout)
			if err := mgr.ReloadSchedulerJobs(rbCtx, oldSettings); err != nil {
				errs = append(errs, fmt.Errorf("rollback scheduler.jobs: %w", err))
			}
			cancel()
		}
	}
	for _, name := range slices.Backward(classification.AppliedPlugins) {

		if mgr == nil {
			errs = append(errs, fmt.Errorf("rollback plugins.%s: runtime manager not started", name))
			continue
		}
		rbCtx, cancel := context.WithTimeout(context.Background(), configApplyTimeout)
		if err := mgr.ReloadPluginConfig(rbCtx, name, clonePluginRaw(previous.Plugins[name])); err != nil {
			errs = append(errs, fmt.Errorf("rollback plugins.%s: %w", name, err))
		}
		cancel()
	}
	return errors.Join(errs...)
}

// ApplyConfig 执行密钥注册表更新与 secret-only egress 轮换；与 applier 的
// 热加载事务分离，失败时由 reloader 调用 Rollback 撤销之前应用的热加载。
func (a *runtimeConfigApplier) ApplyConfig(previous, next *Config) error {
	if a == nil {
		return nil
	}
	if a.secretRegistry != nil && next != nil {
		a.secretRegistry.Add(next.SecretValues()...)
	}
	if a.egress != nil && app.SecretOnlyEgressChange(previous, next) {
		settings, err := next.EgressSettings()
		if err != nil {
			return err
		}
		if err := a.egress.UpdateSecrets(settings); err != nil {
			return err
		}
	}
	return nil
}

// RollbackConfig 撤销 ApplyConfig 中可能部分完成的 egress 密钥轮换（best effort）。
func (a *runtimeConfigApplier) RollbackConfig(previous, next *Config) error {
	if a == nil || a.egress == nil || previous == nil {
		return nil
	}
	if !app.SecretOnlyEgressChange(previous, next) {
		return nil
	}
	settings, err := previous.EgressSettings()
	if err != nil {
		return err
	}
	if err := a.egress.UpdateSecrets(settings); err != nil {
		return fmt.Errorf("rollback egress secrets: %w", err)
	}
	return nil
}

func clonePluginRaw(raw map[string]any) map[string]any {
	if raw == nil {
		return nil
	}
	out := make(map[string]any, len(raw))
	for key, value := range raw {
		out[key] = cloneConfigValue(value)
	}
	return out
}

func cloneConfigValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, child := range typed {
			out[key] = cloneConfigValue(child)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, child := range typed {
			out[i] = cloneConfigValue(child)
		}
		return out
	default:
		return value
	}
}
