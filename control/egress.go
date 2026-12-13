package control

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/KomeiDiSanXian/remilia/v2/egress"
)

// egressCollector 在 scrape 时读取出口订阅计数（#237）。
//
// label 只有 node + subscription（订阅名在配置中唯一且受格式约束），
// 不包含 URL/secret，避免敏感信息进入 metrics。
type egressCollector struct {
	node  string
	stats func() []egress.SubscriptionStats

	delivered  *prometheus.Desc
	failed     *prometheus.Desc
	dropped    *prometheus.Desc
	queueDepth *prometheus.Desc
	dlq        *prometheus.Desc
}

func newEgressCollector(node string, stats func() []egress.SubscriptionStats) *egressCollector {
	labels := []string{"node", "subscription"}
	return &egressCollector{
		node:  node,
		stats: stats,
		delivered: prometheus.NewDesc(
			"remilia_v2_egress_delivered_total",
			"Envelopes delivered successfully to the subscription",
			labels, nil,
		),
		failed: prometheus.NewDesc(
			"remilia_v2_egress_failed_total",
			"Failed delivery attempts to the subscription (including retries)",
			labels, nil,
		),
		dropped: prometheus.NewDesc(
			"remilia_v2_egress_dropped_total",
			"Envelopes dropped because the per-subscription queue was full",
			labels, nil,
		),
		queueDepth: prometheus.NewDesc(
			"remilia_v2_egress_queue_depth",
			"Envelopes currently waiting in the subscription queue",
			labels, nil,
		),
		dlq: prometheus.NewDesc(
			"remilia_v2_egress_dlq_total",
			"Envelopes written to the subscription dead-letter log",
			labels, nil,
		),
	}
}

// Describe 实现 prometheus.Collector。
func (c *egressCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.delivered
	ch <- c.failed
	ch <- c.dropped
	ch <- c.queueDepth
	ch <- c.dlq
}

// Collect 实现 prometheus.Collector。
func (c *egressCollector) Collect(ch chan<- prometheus.Metric) {
	for _, st := range c.stats() {
		labels := []string{c.node, st.Name}
		ch <- prometheus.MustNewConstMetric(c.delivered, prometheus.CounterValue, float64(st.Delivered), labels...)
		ch <- prometheus.MustNewConstMetric(c.failed, prometheus.CounterValue, float64(st.Failed), labels...)
		ch <- prometheus.MustNewConstMetric(c.dropped, prometheus.CounterValue, float64(st.Dropped), labels...)
		ch <- prometheus.MustNewConstMetric(c.queueDepth, prometheus.GaugeValue, float64(st.QueueDepth), labels...)
		ch <- prometheus.MustNewConstMetric(c.dlq, prometheus.CounterValue, float64(st.DLQ), labels...)
	}
}
