package scheduler

import "time"

// DeclarativeJob 是配置声明的命名调度定义（#431）。
//
// 它不携带回调，由 builtin/jobs 注册为可观测心跳作业（更新状态、历史与指标），
// 并提供 --check 阶段的 cron/timezone/jitter/missed policy 校验路径。
type DeclarativeJob struct {
	Name         string        `json:"name"`
	Schedule     string        `json:"schedule"`
	Timezone     string        `json:"timezone,omitempty"`
	Jitter       time.Duration `json:"jitter,omitempty"`
	Singleton    bool          `json:"singleton,omitempty"`
	MissedPolicy MissedPolicy  `json:"missed_policy,omitempty"`
	MaxBackfill  int           `json:"max_backfill,omitempty"`
}

// ServiceConfig 是 scheduler 运行期默认值与声明式作业配置，通过
// plugin.Context.Services[plugin.ServiceScheduler] 暴露给 builtin/jobs。
type ServiceConfig struct {
	CronDefaults     CronOptions
	MissedPolicy     MissedPolicy
	MaxBackfill      int
	HistoryLimit     int
	HistoryRetention time.Duration
	MaxJobs          int
	ClaimRetention   time.Duration
	Jobs             []DeclarativeJob
}
