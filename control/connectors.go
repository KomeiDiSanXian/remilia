package control

import (
	"sort"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/KomeiDiSanXian/remilia/v2/connector"
)

// connectorCollector 在 scrape 时读取账号连接器状态（#439）。
//
// label 仅含 node/tenant/platform/account/connector/type；不包含 URL、请求头、
// secret 或游标内容，避免敏感信息进入 metrics。
type connectorCollector struct {
	node  string
	stats func() []connector.Stats

	ready        *prometheus.Desc
	intake       *prometheus.Desc
	accepted     *prometheus.Desc
	rejected     *prometheus.Desc
	duplicates   *prometheus.Desc
	errors       *prometheus.Desc
	backpressure *prometheus.Desc
	queueDepth   *prometheus.Desc
	lastSuccess  *prometheus.Desc
	nacks        *prometheus.Desc
	cursorErrors *prometheus.Desc
}

func newConnectorCollector(node string, stats func() []connector.Stats) *connectorCollector {
	labels := []string{"node", "tenant", "platform", "account", "connector", "type"}
	return &connectorCollector{
		node:  node,
		stats: stats,
		ready: prometheus.NewDesc(
			"remilia_v2_connector_ready",
			"1 when the connector source is connected and healthy",
			labels, nil,
		),
		intake: prometheus.NewDesc(
			"remilia_v2_connector_intake_total",
			"Connector inbound requests/items observed",
			labels, nil,
		),
		accepted: prometheus.NewDesc(
			"remilia_v2_connector_accepted_total",
			"Connector deliveries durably acknowledged",
			labels, nil,
		),
		rejected: prometheus.NewDesc(
			"remilia_v2_connector_rejected_total",
			"Connector inbound requests/items rejected or failed",
			labels, nil,
		),
		duplicates: prometheus.NewDesc(
			"remilia_v2_connector_duplicates_total",
			"Duplicate connector inbound identities skipped or idempotently accepted",
			labels, nil,
		),
		errors: prometheus.NewDesc(
			"remilia_v2_connector_errors_total",
			"Connector processing errors (signature, mapping, upstream, state, etc.)",
			labels, nil,
		),
		backpressure: prometheus.NewDesc(
			"remilia_v2_connector_backpressure_total",
			"Connector backpressure events (spool unavailable/quota/queue full/nack)",
			labels, nil,
		),
		queueDepth: prometheus.NewDesc(
			"remilia_v2_connector_queue_depth",
			"Deliveries currently queued or pending acknowledgement for the connector",
			labels, nil,
		),
		lastSuccess: prometheus.NewDesc(
			"remilia_v2_connector_last_success_timestamp_seconds",
			"Unix timestamp of the connector's last successful intake/poll",
			labels, nil,
		),
		nacks: prometheus.NewDesc(
			"remilia_v2_connector_nacks_total",
			"Connector deliveries nacked after failed spool append",
			labels, nil,
		),
		cursorErrors: prometheus.NewDesc(
			"remilia_v2_connector_cursor_errors_total",
			"Connector cursor/state persistence failures",
			labels, nil,
		),
	}
}

// Describe 实现 prometheus.Collector。
func (c *connectorCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.ready
	ch <- c.intake
	ch <- c.accepted
	ch <- c.rejected
	ch <- c.duplicates
	ch <- c.errors
	ch <- c.backpressure
	ch <- c.queueDepth
	ch <- c.lastSuccess
	ch <- c.nacks
	ch <- c.cursorErrors
}

// Collect 实现 prometheus.Collector。
func (c *connectorCollector) Collect(ch chan<- prometheus.Metric) {
	for _, st := range c.stats() {
		labels := []string{c.node, st.Account.Tenant, st.Account.Platform, st.Account.Account, st.Name, string(st.Type)}
		ready := 0.0
		if st.Health.Ready {
			ready = 1.0
		}
		lastSuccess := 0.0
		if !st.Health.LastSuccess.IsZero() {
			lastSuccess = float64(st.Health.LastSuccess.UnixNano()) / float64(time.Second)
		}
		ch <- prometheus.MustNewConstMetric(c.ready, prometheus.GaugeValue, ready, labels...)
		ch <- prometheus.MustNewConstMetric(c.intake, prometheus.CounterValue, float64(st.Intake), labels...)
		ch <- prometheus.MustNewConstMetric(c.accepted, prometheus.CounterValue, float64(st.Accepted), labels...)
		ch <- prometheus.MustNewConstMetric(c.rejected, prometheus.CounterValue, float64(st.Rejected), labels...)
		ch <- prometheus.MustNewConstMetric(c.duplicates, prometheus.CounterValue, float64(st.Duplicates), labels...)
		ch <- prometheus.MustNewConstMetric(c.errors, prometheus.CounterValue, float64(st.Errors), labels...)
		ch <- prometheus.MustNewConstMetric(c.backpressure, prometheus.CounterValue, float64(st.Backpressure), labels...)
		ch <- prometheus.MustNewConstMetric(c.queueDepth, prometheus.GaugeValue, float64(st.QueueDepth), labels...)
		ch <- prometheus.MustNewConstMetric(c.lastSuccess, prometheus.GaugeValue, lastSuccess, labels...)
		ch <- prometheus.MustNewConstMetric(c.nacks, prometheus.CounterValue, float64(st.Nacks), labels...)
		ch <- prometheus.MustNewConstMetric(c.cursorErrors, prometheus.CounterValue, float64(st.CursorErrors), labels...)
	}
}

func sortedConnectorStats(stats []connector.Stats) []connector.Stats {
	out := append([]connector.Stats(nil), stats...)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Account.Key() != out[j].Account.Key() {
			return out[i].Account.Key() < out[j].Account.Key()
		}
		return out[i].Name < out[j].Name
	})
	return out
}
