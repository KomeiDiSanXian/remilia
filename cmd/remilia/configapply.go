package main

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/secret"
)

const configApplyTimeout = 10 * time.Second

// configRuntimeApplier 封装配置热加载对运行期组件的副作用，并把 Apply 阶段
// 的变更记录为可回滚事务（#607）。
//
// ApplyWithRollback 应用 logging.* 与 plugins.workflow，返回的回滚函数在后续
// ApplyConfig（密钥/egress 轮换）失败时恢复 logging、workflow 规则与
// appliedWorkflow 基线；ApplyConfig 自身先完成可验证的前置校验，再原子更新
// egress sink 密钥。
type configRuntimeApplier struct {
	logMgr            *logManager
	egress            *egress.Dispatcher
	secrets           *secret.Registry
	workflowAvailable func() bool
	reloadWorkflow    func(ctx context.Context, raw map[string]any) error

	mu                 sync.Mutex
	appliedWorkflow    map[string]any
	appliedHasWorkflow bool
}

func newConfigRuntimeApplier(
	initial *Config,
	logMgr *logManager,
	egressDispatcher *egress.Dispatcher,
	secrets *secret.Registry,
	workflowAvailable func() bool,
	reloadWorkflow func(ctx context.Context, raw map[string]any) error,
) *configRuntimeApplier {
	workflow, present := workflowFromConfig(initial)
	return &configRuntimeApplier{
		logMgr:             logMgr,
		egress:             egressDispatcher,
		secrets:            secrets,
		workflowAvailable:  workflowAvailable,
		reloadWorkflow:     reloadWorkflow,
		appliedWorkflow:    workflow,
		appliedHasWorkflow: present,
	}
}

func workflowFromConfig(cfg *Config) (map[string]any, bool) {
	if cfg == nil {
		return nil, false
	}
	workflow, ok := cfg.Plugins["workflow"]
	return workflow, ok
}

// ApplyWithRollback 应用 logging 与 workflow 变更；失败时保持原状态并返回错误。
func (a *configRuntimeApplier) ApplyWithRollback(previous, next *Config) (func() error, error) {
	if a == nil {
		return func() error { return nil }, nil
	}
	if next == nil {
		return nil, errors.New("config: next config is nil")
	}

	a.mu.Lock()
	prevWorkflow := a.appliedWorkflow
	prevPresent := a.appliedHasWorkflow
	a.mu.Unlock()

	var prevLogging LoggingConfig
	if a.logMgr != nil {
		prevLogging = a.logMgr.Config()
	} else if previous != nil {
		prevLogging = previous.Logging
	}
	nextWorkflow, nextPresent := workflowFromConfig(next)
	workflowChanged := nextPresent != prevPresent ||
		(nextPresent && !reflect.DeepEqual(prevWorkflow, nextWorkflow))
	loggingChanged := a.logMgr != nil && next.Logging != prevLogging

	workflowApplied := false
	if workflowChanged {
		if a.workflowAvailable == nil || !a.workflowAvailable() || a.reloadWorkflow == nil {
			return nil, errors.New("config: workflow reload requested before runtime manager started")
		}
		if err := a.reloadWorkflowWithTimeout(nextWorkflow); err != nil {
			if rbErr := a.reloadWorkflowWithTimeout(prevWorkflow); rbErr != nil {
				return nil, fmt.Errorf("config: apply plugins.workflow: %w (rollback failed: %v)", err, rbErr)
			}
			return nil, fmt.Errorf("config: apply plugins.workflow: %w", err)
		}
		workflowApplied = true
	}

	loggingApplied := false
	if loggingChanged {
		if err := a.logMgr.Apply(next.Logging); err != nil {
			if workflowApplied {
				if rbErr := a.reloadWorkflowWithTimeout(prevWorkflow); rbErr != nil {
					return nil, fmt.Errorf("config: apply logging: %w (workflow rollback failed: %v)", err, rbErr)
				}
			}
			return nil, err
		}
		loggingApplied = true
	}

	a.mu.Lock()
	a.appliedWorkflow = nextWorkflow
	a.appliedHasWorkflow = nextPresent
	a.mu.Unlock()

	rollback := func() error {
		var errs []error
		// 与正向应用相反顺序回滚：先恢复 logging，再恢复 workflow。
		if loggingApplied {
			if err := a.logMgr.Apply(prevLogging); err != nil {
				errs = append(errs, fmt.Errorf("restore logging: %w", err))
			}
		}
		if workflowApplied {
			if err := a.reloadWorkflowWithTimeout(prevWorkflow); err != nil {
				errs = append(errs, fmt.Errorf("restore plugins.workflow: %w", err))
			} else {
				a.mu.Lock()
				a.appliedWorkflow = prevWorkflow
				a.appliedHasWorkflow = prevPresent
				a.mu.Unlock()
			}
		}
		return errors.Join(errs...)
	}
	return rollback, nil
}

func (a *configRuntimeApplier) reloadWorkflowWithTimeout(raw map[string]any) error {
	ctx, cancel := context.WithTimeout(context.Background(), configApplyTimeout)
	defer cancel()
	return a.reloadWorkflow(ctx, raw)
}

// ApplyConfig 执行密钥注册与 egress 订阅密钥轮换；egress 未变化或未启用时为空操作。
func (a *configRuntimeApplier) ApplyConfig(previous, next *Config) error {
	if a == nil || next == nil {
		return nil
	}
	// 安全地累积脱敏值：轮换窗口内旧值与新值都不应出现在日志中。
	if a.secrets != nil {
		a.secrets.Add(next.SecretValues()...)
	}
	if a.egress != nil && app.SecretOnlyEgressChange(previous, next) {
		settings, err := next.EgressSettings()
		if err != nil {
			return err
		}
		return a.egress.UpdateSecrets(settings)
	}
	return nil
}
