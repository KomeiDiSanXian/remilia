package control

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/KomeiDiSanXian/remilia/v2/runtime"
)

// accountCollector 在每次 scrape 时读取当前 owner 账号，避免另建指标状态。
type accountCollector struct {
	node     string
	version  string
	accounts func() []runtime.AccountStatus

	buildInfo *prometheus.Desc
	owned     *prometheus.Desc
	ready     *prometheus.Desc
	epoch     *prometheus.Desc
	pending   *prometheus.Desc
}

func newAccountCollector(node, version string, accounts func() []runtime.AccountStatus) *accountCollector {
	labels := []string{"node", "tenant", "platform", "account"}
	return &accountCollector{
		node:     node,
		version:  version,
		accounts: accounts,
		buildInfo: prometheus.NewDesc(
			"remilia_v2_build_info",
			"Build information for this v2 node",
			[]string{"node", "version"},
			nil,
		),
		owned: prometheus.NewDesc(
			"remilia_v2_account_owned",
			"1 when this node currently owns the account lease",
			labels,
			nil,
		),
		ready: prometheus.NewDesc(
			"remilia_v2_account_ready",
			"1 when the owned account runtime is started and not stopped",
			labels,
			nil,
		),
		epoch: prometheus.NewDesc(
			"remilia_v2_lease_epoch",
			"Current lease fencing epoch for the owned account",
			labels,
			nil,
		),
		pending: prometheus.NewDesc(
			"remilia_v2_spool_pending",
			"Spool entries appended but not yet committed",
			labels,
			nil,
		),
	}
}

// Describe 实现 prometheus.Collector。
func (c *accountCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.buildInfo
	ch <- c.owned
	ch <- c.ready
	ch <- c.epoch
	ch <- c.pending
}

// Collect 实现 prometheus.Collector。
func (c *accountCollector) Collect(ch chan<- prometheus.Metric) {
	ch <- prometheus.MustNewConstMetric(c.buildInfo, prometheus.GaugeValue, 1, c.node, c.version)
	for _, st := range c.accounts() {
		labels := []string{c.node, st.Account.Tenant, st.Account.Platform, st.Account.Account}
		ch <- prometheus.MustNewConstMetric(c.owned, prometheus.GaugeValue, 1, labels...)
		ready := 0.0
		if st.Ready {
			ready = 1
		}
		ch <- prometheus.MustNewConstMetric(c.ready, prometheus.GaugeValue, ready, labels...)
		ch <- prometheus.MustNewConstMetric(c.epoch, prometheus.GaugeValue, float64(st.Epoch), labels...)
		ch <- prometheus.MustNewConstMetric(c.pending, prometheus.GaugeValue, float64(st.Spool.Pending), labels...)
	}
}
