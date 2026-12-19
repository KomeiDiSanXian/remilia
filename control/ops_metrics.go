package control

import (
	"errors"
	"fmt"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/KomeiDiSanXian/remilia/v2/runtime"
)

// opsMetricsCollector 暴露 #430 新增控制面（SSE/placement watch）的低基数指标。
//
// label 仅包含 node 与固定枚举（result/reason），不会随账号或订阅数量增长；
// 指标名与语义作为稳定契约记录在 docs/02-user-guides/API_SERVER.md。
type opsMetricsCollector struct {
	node      string
	events    *sseBroker
	placement func() runtime.PlacementReport

	sseSubscribers *prometheus.Desc
	ssePublished   *prometheus.Desc
	sseDropped     *prometheus.Desc
	watchEnabled   *prometheus.Desc
	watchRunning   *prometheus.Desc
	watchEvals     *prometheus.Desc
	watchMoves     *prometheus.Desc
	watchErrors    *prometheus.Desc
	watchBackend   *prometheus.Desc
	watchSkipped   *prometheus.Desc
}

func newOpsMetricsCollector(node string, events *sseBroker, placement func() runtime.PlacementReport) *opsMetricsCollector {
	nodeLabels := []string{"node"}
	return &opsMetricsCollector{
		node:      node,
		events:    events,
		placement: placement,
		sseSubscribers: prometheus.NewDesc(
			"remilia_v2_admin_sse_subscribers",
			"Current number of active SSE event stream subscribers",
			nodeLabels, nil,
		),
		ssePublished: prometheus.NewDesc(
			"remilia_v2_admin_sse_events_published_total",
			"Events (control/log) published to the SSE broker",
			nodeLabels, nil,
		),
		sseDropped: prometheus.NewDesc(
			"remilia_v2_admin_sse_events_dropped_total",
			"Events dropped for slow SSE subscribers due to bounded buffers",
			nodeLabels, nil,
		),
		watchEnabled: prometheus.NewDesc(
			"remilia_v2_placement_watch_enabled",
			"1 when optional placement watch/rebalance is enabled",
			nodeLabels, nil,
		),
		watchRunning: prometheus.NewDesc(
			"remilia_v2_placement_watch_running",
			"1 when the placement watch loop is running",
			nodeLabels, nil,
		),
		watchEvals: prometheus.NewDesc(
			"remilia_v2_placement_watch_evaluations_total",
			"Placement rebalance evaluations performed",
			nodeLabels, nil,
		),
		watchMoves: prometheus.NewDesc(
			"remilia_v2_placement_watch_moves_total",
			"Placement watch drain actions by result",
			[]string{"node", "result"}, nil,
		),
		watchErrors: prometheus.NewDesc(
			"remilia_v2_placement_watch_move_errors_total",
			"Placement watch drain actions that failed",
			nodeLabels, nil,
		),
		watchBackend: prometheus.NewDesc(
			"remilia_v2_placement_watch_backend_errors_total",
			"Placement watch lease backend watch/reconnect errors",
			nodeLabels, nil,
		),
		watchSkipped: prometheus.NewDesc(
			"remilia_v2_placement_watch_skipped_total",
			"Placement rebalance observations skipped by reason",
			[]string{"node", "reason"}, nil,
		),
	}
}

func (c *opsMetricsCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.sseSubscribers
	ch <- c.ssePublished
	ch <- c.sseDropped
	if c.placement == nil {
		return
	}
	ch <- c.watchEnabled
	ch <- c.watchRunning
	ch <- c.watchEvals
	ch <- c.watchMoves
	ch <- c.watchErrors
	ch <- c.watchBackend
	ch <- c.watchSkipped
}

func (c *opsMetricsCollector) Collect(ch chan<- prometheus.Metric) {
	if c.events != nil {
		stats := c.events.stats()
		ch <- prometheus.MustNewConstMetric(c.sseSubscribers, prometheus.GaugeValue, float64(stats.Subscribers), c.node)
		ch <- prometheus.MustNewConstMetric(c.ssePublished, prometheus.CounterValue, float64(stats.Published), c.node)
		ch <- prometheus.MustNewConstMetric(c.sseDropped, prometheus.CounterValue, float64(stats.Dropped), c.node)
	}
	if c.placement == nil {
		return
	}
	report := c.placement()
	watch := report.Watch
	enabled := 0.0
	if watch.Enabled {
		enabled = 1
	}
	running := 0.0
	if watch.Running {
		running = 1
	}
	ch <- prometheus.MustNewConstMetric(c.watchEnabled, prometheus.GaugeValue, enabled, c.node)
	ch <- prometheus.MustNewConstMetric(c.watchRunning, prometheus.GaugeValue, running, c.node)
	ch <- prometheus.MustNewConstMetric(c.watchEvals, prometheus.CounterValue, float64(watch.Evaluations), c.node)
	ch <- prometheus.MustNewConstMetric(c.watchMoves, prometheus.CounterValue, float64(watch.Moves), c.node, "success")
	ch <- prometheus.MustNewConstMetric(c.watchErrors, prometheus.CounterValue, float64(watch.MoveErrors), c.node)
	ch <- prometheus.MustNewConstMetric(c.watchBackend, prometheus.CounterValue, float64(watch.WatchBackendErrors), c.node)
	for reason, value := range map[string]uint64{
		"draining":   watch.SkippedDraining,
		"unready":    watch.SkippedUnready,
		"cooldown":   watch.SkippedCooldown,
		"hysteresis": watch.SkippedHysteresis,
	} {
		ch <- prometheus.MustNewConstMetric(c.watchSkipped, prometheus.CounterValue, float64(value), c.node, reason)
	}
	// move error counter 与 success 共享 moves_total 语义；这里同时暴露 error 行
	// 以保持面板查询简单且 cardinality 固定。
	ch <- prometheus.MustNewConstMetric(c.watchMoves, prometheus.CounterValue, float64(watch.MoveErrors), c.node, "error")
}

// registerOpsMetrics 注册 SSE/placement 指标；重复注册按 already registered 忽略。
func registerOpsMetrics(registry *prometheus.Registry, collector *opsMetricsCollector) error {
	if err := registry.Register(collector); err != nil {
		if _, ok := errors.AsType[prometheus.AlreadyRegisteredError](err); !ok {
			return fmt.Errorf("control: register ops metrics: %w", err)
		}
	}
	return nil
}
