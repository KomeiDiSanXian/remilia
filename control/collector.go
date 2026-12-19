package control

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
)

// accountCollector 在每次 scrape 时读取当前 owner 账号，避免另建指标状态。
type accountCollector struct {
	node                string
	version             string
	distributionVersion string
	frameworkVersion    string
	commit              string
	accounts            func() []runtime.AccountStatus
	drains              func() runtime.DrainMetrics

	buildInfo       *prometheus.Desc
	owned           *prometheus.Desc
	ready           *prometheus.Desc
	epoch           *prometheus.Desc
	pending         *prometheus.Desc
	ingested        *prometheus.Desc
	dispatched      *prometheus.Desc
	handled         *prometheus.Desc
	handlerErrors   *prometheus.Desc
	effects         *prometheus.Desc
	expiredReplies  *prometheus.Desc
	dependencyStale *prometheus.Desc
	draining        *prometheus.Desc
	drainDuration   *prometheus.Desc
	handover        *prometheus.Desc
	placeable       *prometheus.Desc
	// QoS（#241）。
	throttled  *prometheus.Desc
	queueAge   *prometheus.Desc
	quotaToken *prometheus.Desc
	quotaUsed  *prometheus.Desc
	classTotal *prometheus.Desc
	queueWait  *prometheus.Desc
	// #638 admission backpressure gauges.
	admissionPending *prometheus.Desc
	admissionWaiting *prometheus.Desc
}

func newAccountCollector(node, version, distributionVersion, frameworkVersion, commit string, accounts func() []runtime.AccountStatus, drains func() runtime.DrainMetrics) *accountCollector {
	labels := []string{"node", "tenant", "platform", "account"}
	return &accountCollector{
		node:                node,
		version:             version,
		distributionVersion: distributionVersion,
		frameworkVersion:    frameworkVersion,
		commit:              commit,
		accounts:            accounts,
		drains:              drains,
		buildInfo: prometheus.NewDesc(
			"remilia_v2_build_info",
			"Build information for this v2 node",
			[]string{"node", "version", "distribution_version", "framework_version", "commit"},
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
		ingested: prometheus.NewDesc(
			"remilia_v2_events_ingested_total",
			"Events durably appended to the spool",
			labels,
			nil,
		),
		dispatched: prometheus.NewDesc(
			"remilia_v2_events_dispatched_total",
			"Events submitted to chat actors",
			labels,
			nil,
		),
		handled: prometheus.NewDesc(
			"remilia_v2_events_handled_total",
			"Events handled without error",
			labels,
			nil,
		),
		handlerErrors: prometheus.NewDesc(
			"remilia_v2_events_handler_errors_total",
			"Events whose handler returned an error",
			labels,
			nil,
		),
		effects: prometheus.NewDesc(
			"remilia_v2_effects_total",
			"Effects durably emitted by handlers",
			labels,
			nil,
		),
		expiredReplies: prometheus.NewDesc(
			"remilia_v2_effect_expired_total",
			"Effects terminated because the passive reply window expired",
			append(append([]string{}, labels...), "policy"),
			nil,
		),
		dependencyStale: prometheus.NewDesc(
			"remilia_v2_dependency_stale",
			"1 when a plugin is bound to a stale cross-scope service generation",
			append(append([]string{}, labels...), "plugin", "scope", "name"),
			nil,
		),
		draining: prometheus.NewDesc(
			"remilia_v2_accounts_draining",
			"1 when the account is in the draining handover phase",
			labels,
			nil,
		),
		drainDuration: prometheus.NewDesc(
			"remilia_v2_drain_duration_seconds",
			"Account drain (handover) duration in seconds",
			labels,
			nil,
		),
		handover: prometheus.NewDesc(
			"remilia_v2_handover_total",
			"Account handover attempts by result (success/incomplete/error/not_owned)",
			append(append([]string{}, labels...), "result"),
			nil,
		),
		placeable: prometheus.NewDesc(
			"remilia_v2_account_placeable",
			"1 when the placement policy allows this node to own the account",
			labels,
			nil,
		),
		throttled: prometheus.NewDesc(
			"remilia_v2_account_throttled_total",
			"Events rejected or delayed by the per-account ingress quota, by reason",
			append(append([]string{}, labels...), "reason"),
			nil,
		),
		queueAge: prometheus.NewDesc(
			"remilia_v2_account_queue_age_seconds",
			"Queue wait of the most recently dispatched event for the account",
			labels,
			nil,
		),
		quotaToken: prometheus.NewDesc(
			"remilia_v2_account_quota_tokens",
			"Current per-account ingress token bucket level",
			labels,
			nil,
		),
		quotaUsed: prometheus.NewDesc(
			"remilia_v2_account_quota_used_today",
			"Ingress events admitted in the current UTC day",
			labels,
			nil,
		),
		classTotal: prometheus.NewDesc(
			"remilia_v2_events_by_class_total",
			"Events dispatched to chat workers by QoS priority class",
			append(append([]string{}, labels...), "class"),
			nil,
		),
		queueWait: prometheus.NewDesc(
			"remilia_v2_event_queue_wait_seconds",
			"Distribution of spool-to-handler queue wait per account",
			labels,
			nil,
		),
		admissionPending: prometheus.NewDesc(
			"remilia_v2_account_admission_pending",
			"Events decoded and waiting for a chat queue slot (#638)",
			labels,
			nil,
		),
		admissionWaiting: prometheus.NewDesc(
			"remilia_v2_account_admission_waiting_chats",
			"Chats with an active per-chat admission waiter (#638)",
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
	ch <- c.ingested
	ch <- c.dispatched
	ch <- c.handled
	ch <- c.handlerErrors
	ch <- c.effects
	ch <- c.expiredReplies
	ch <- c.dependencyStale
	ch <- c.draining
	ch <- c.drainDuration
	ch <- c.handover
	ch <- c.placeable
	ch <- c.throttled
	ch <- c.queueAge
	ch <- c.quotaToken
	ch <- c.quotaUsed
	ch <- c.classTotal
	ch <- c.queueWait
	ch <- c.admissionPending
	ch <- c.admissionWaiting
}

// Collect 实现 prometheus.Collector。
func (c *accountCollector) Collect(ch chan<- prometheus.Metric) {
	ch <- prometheus.MustNewConstMetric(c.buildInfo, prometheus.GaugeValue, 1,
		c.node, c.version, c.distributionVersion, c.frameworkVersion, c.commit)
	for _, st := range c.accounts() {
		labels := []string{c.node, st.Account.Tenant, st.Account.Platform, st.Account.Account}
		owned := 0.0
		if st.Owned {
			owned = 1
		}
		ch <- prometheus.MustNewConstMetric(c.owned, prometheus.GaugeValue, owned, labels...)
		ready := 0.0
		if st.Ready {
			ready = 1
		}
		ch <- prometheus.MustNewConstMetric(c.ready, prometheus.GaugeValue, ready, labels...)
		ch <- prometheus.MustNewConstMetric(c.epoch, prometheus.GaugeValue, float64(st.Epoch), labels...)
		ch <- prometheus.MustNewConstMetric(c.pending, prometheus.GaugeValue, float64(st.Spool.Pending), labels...)
		ch <- prometheus.MustNewConstMetric(c.ingested, prometheus.CounterValue, float64(st.Events.Ingested), labels...)
		ch <- prometheus.MustNewConstMetric(c.dispatched, prometheus.CounterValue, float64(st.Events.Dispatched), labels...)
		ch <- prometheus.MustNewConstMetric(c.handled, prometheus.CounterValue, float64(st.Events.Handled), labels...)
		ch <- prometheus.MustNewConstMetric(c.handlerErrors, prometheus.CounterValue, float64(st.Events.HandlerErrors), labels...)
		ch <- prometheus.MustNewConstMetric(c.effects, prometheus.CounterValue, float64(st.Events.Effects), labels...)
		policy := st.ReplyPolicy
		if policy == "" {
			policy = effect.ReplyPolicyFail
		}
		expiredLabels := append(append([]string{}, labels...), string(policy))
		ch <- prometheus.MustNewConstMetric(c.expiredReplies, prometheus.CounterValue, float64(st.ExpiredReplies), expiredLabels...)
		for _, dep := range st.Dependencies {
			depLabels := append(append([]string{}, labels...), dep.Plugin, string(dep.Scope), dep.Name)
			stale := 0.0
			if dep.Stale {
				stale = 1
			}
			ch <- prometheus.MustNewConstMetric(c.dependencyStale, prometheus.GaugeValue, stale, depLabels...)
		}
		draining := 0.0
		if st.Drain.Phase == runtime.DrainPhaseDraining {
			draining = 1
		}
		ch <- prometheus.MustNewConstMetric(c.draining, prometheus.GaugeValue, draining, labels...)
		placeable := 0.0
		if st.Placement.Allowed {
			placeable = 1
		}
		ch <- prometheus.MustNewConstMetric(c.placeable, prometheus.GaugeValue, placeable, labels...)
		// QoS（#241）：配额、限流与优先级可观测性。
		ch <- prometheus.MustNewConstMetric(c.queueAge, prometheus.GaugeValue, st.QoS.QueueAgeSeconds, labels...)
		ch <- prometheus.MustNewConstMetric(c.admissionPending, prometheus.GaugeValue, float64(st.QoS.AdmissionPending), labels...)
		ch <- prometheus.MustNewConstMetric(c.admissionWaiting, prometheus.GaugeValue, float64(st.QoS.AdmissionWaitingChats), labels...)
		for _, class := range []string{"interactive", "bulk"} {
			count := st.QoS.BulkDispatched
			if class == "interactive" {
				count = st.QoS.InteractiveDispatched
			}
			classLabels := append(append([]string{}, labels...), class)
			ch <- prometheus.MustNewConstMetric(c.classTotal, prometheus.CounterValue, float64(count), classLabels...)
		}
		for _, reason := range []string{"rate", "daily_quota"} {
			reasonLabels := append(append([]string{}, labels...), reason)
			ch <- prometheus.MustNewConstMetric(c.throttled, prometheus.CounterValue,
				float64(st.QoS.ThrottledByReason[reason]), reasonLabels...)
		}
		if st.QoS.QuotaEnabled {
			ch <- prometheus.MustNewConstMetric(c.quotaToken, prometheus.GaugeValue, st.QoS.Tokens, labels...)
			ch <- prometheus.MustNewConstMetric(c.quotaUsed, prometheus.GaugeValue, float64(st.QoS.DailyUsed), labels...)
		}
		if st.QoS.QueueWaitCount > 0 || len(st.QoS.QueueWaitBuckets) > 0 {
			buckets := make(map[float64]uint64, len(runtime.QueueWaitBuckets))
			for i, bound := range runtime.QueueWaitBuckets {
				if i < len(st.QoS.QueueWaitBuckets) {
					buckets[bound] = st.QoS.QueueWaitBuckets[i]
				} else {
					buckets[bound] = 0
				}
			}
			ch <- prometheus.MustNewConstHistogram(c.queueWait, st.QoS.QueueWaitCount,
				st.QoS.QueueWaitSumSeconds, buckets, labels...)
		}
	}
	if c.drains == nil {
		return
	}
	for _, stats := range c.drains().Accounts {
		labels := []string{c.node, stats.Account.Tenant, stats.Account.Platform, stats.Account.Account}
		buckets := make(map[float64]uint64, len(runtime.DrainDurationBuckets))
		for i, bound := range runtime.DrainDurationBuckets {
			if i < len(stats.DurationBuckets) {
				buckets[bound] = stats.DurationBuckets[i]
			} else {
				buckets[bound] = 0
			}
		}
		ch <- prometheus.MustNewConstHistogram(c.drainDuration, stats.DurationCount, stats.DurationSumSeconds, buckets, labels...)
		for result, count := range stats.Handover {
			resultLabels := append(append([]string{}, labels...), result)
			ch <- prometheus.MustNewConstMetric(c.handover, prometheus.CounterValue, float64(count), resultLabels...)
		}
	}
}

// mediaCollector 在 scrape 时读取媒体缓存统计（#238）。
type mediaCollector struct {
	node      string
	stats     func() media.Stats
	keyStatus func(context.Context) (media.KeyReport, error)

	bytes     *prometheus.Desc
	entries   *prometheus.Desc
	hits      *prometheus.Desc
	misses    *prometheus.Desc
	evictions *prometheus.Desc
	oldKeys   *prometheus.Desc
	// 入站媒体下载/解密（#433），label 只有 node（有界）。
	inboundAttempts  *prometheus.Desc
	inboundSuccess   *prometheus.Desc
	inboundFailures  *prometheus.Desc
	inboundCacheHits *prometheus.Desc
	inboundBytes     *prometheus.Desc
	// 对象存储后端/GC/上传缓存统计（#432）。
	backendErrors *prometheus.Desc
	gcRuns        *prometheus.Desc
	gcRemoved     *prometheus.Desc
	gcBytes       *prometheus.Desc
	gcExpired     *prometheus.Desc
	gcEvicted     *prometheus.Desc
	gcOrphans     *prometheus.Desc
	uploadHits    *prometheus.Desc
	uploadMisses  *prometheus.Desc
	uploadErrors  *prometheus.Desc
}

func newMediaCollector(node string, stats func() media.Stats, keyStatus ...func(context.Context) (media.KeyReport, error)) *mediaCollector {
	labels := []string{"node"}
	var keyFn func(context.Context) (media.KeyReport, error)
	if len(keyStatus) > 0 {
		keyFn = keyStatus[0]
	}
	return &mediaCollector{
		node:      node,
		stats:     stats,
		keyStatus: keyFn,
		bytes: prometheus.NewDesc(
			"remilia_v2_media_cache_bytes",
			"Bytes currently referenced by the content-addressed media cache",
			labels, nil,
		),
		entries: prometheus.NewDesc(
			"remilia_v2_media_cache_entries",
			"Number of objects currently referenced by the media cache",
			labels, nil,
		),
		hits: prometheus.NewDesc(
			"remilia_v2_media_cache_hits_total",
			"Media cache read hits",
			labels, nil,
		),
		misses: prometheus.NewDesc(
			"remilia_v2_media_cache_misses_total",
			"Media cache read misses",
			labels, nil,
		),
		evictions: prometheus.NewDesc(
			"remilia_v2_media_cache_evictions_total",
			"Media cache entries removed by LRU eviction",
			labels, nil,
		),
		oldKeys: prometheus.NewDesc(
			"remilia_v2_media_old_key_objects",
			"Media cache objects encrypted with a non-active key (including legacy RMEDIAC1)",
			labels, nil,
		),
		inboundAttempts: prometheus.NewDesc(
			"remilia_v2_media_inbound_downloads_total",
			"Inbound media download/decrypt attempts (including cache hits)",
			labels, nil,
		),
		inboundSuccess: prometheus.NewDesc(
			"remilia_v2_media_inbound_download_success_total",
			"Inbound media download/decrypt calls satisfied successfully",
			labels, nil,
		),
		inboundFailures: prometheus.NewDesc(
			"remilia_v2_media_inbound_download_failures_total",
			"Inbound media download/decrypt calls that failed",
			labels, nil,
		),
		inboundCacheHits: prometheus.NewDesc(
			"remilia_v2_media_inbound_cache_hits_total",
			"Inbound media calls satisfied from the content cache without downloading",
			labels, nil,
		),
		inboundBytes: prometheus.NewDesc(
			"remilia_v2_media_inbound_download_bytes_total",
			"Bytes downloaded by inbound media calls",
			labels, nil,
		),
		backendErrors: prometheus.NewDesc(
			"remilia_v2_media_backend_errors_total",
			"Media backend operation errors",
			labels, nil,
		),
		gcRuns: prometheus.NewDesc(
			"remilia_v2_media_gc_runs_total",
			"Media garbage collection runs",
			labels, nil,
		),
		gcRemoved: prometheus.NewDesc(
			"remilia_v2_media_gc_removed_total",
			"Media objects removed by garbage collection",
			labels, nil,
		),
		gcBytes: prometheus.NewDesc(
			"remilia_v2_media_gc_bytes_total",
			"Bytes reclaimed by media garbage collection",
			labels, nil,
		),
		gcExpired: prometheus.NewDesc(
			"remilia_v2_media_gc_expired_total",
			"Media objects removed because their TTL expired",
			labels, nil,
		),
		gcEvicted: prometheus.NewDesc(
			"remilia_v2_media_gc_evicted_total",
			"Media objects evicted by LRU capacity limits during GC",
			labels, nil,
		),
		gcOrphans: prometheus.NewDesc(
			"remilia_v2_media_gc_orphans_total",
			"Orphan media metadata/index entries removed by GC",
			labels, nil,
		),
		uploadHits: prometheus.NewDesc(
			"remilia_v2_media_upload_hits_total",
			"Upload cache hits",
			labels, nil,
		),
		uploadMisses: prometheus.NewDesc(
			"remilia_v2_media_upload_misses_total",
			"Upload cache misses",
			labels, nil,
		),
		uploadErrors: prometheus.NewDesc(
			"remilia_v2_media_upload_errors_total",
			"Upload cache operation errors",
			labels, nil,
		),
	}
}

// Describe 实现 prometheus.Collector。
func (c *mediaCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.bytes
	ch <- c.entries
	ch <- c.hits
	ch <- c.misses
	ch <- c.evictions
	ch <- c.oldKeys
	ch <- c.inboundAttempts
	ch <- c.inboundSuccess
	ch <- c.inboundFailures
	ch <- c.inboundCacheHits
	ch <- c.inboundBytes
	ch <- c.backendErrors
	ch <- c.gcRuns
	ch <- c.gcRemoved
	ch <- c.gcBytes
	ch <- c.gcExpired
	ch <- c.gcEvicted
	ch <- c.gcOrphans
	ch <- c.uploadHits
	ch <- c.uploadMisses
	ch <- c.uploadErrors
}

// Collect 实现 prometheus.Collector。
func (c *mediaCollector) Collect(ch chan<- prometheus.Metric) {
	stats := c.stats()
	ch <- prometheus.MustNewConstMetric(c.bytes, prometheus.GaugeValue, float64(stats.Bytes), c.node)
	ch <- prometheus.MustNewConstMetric(c.entries, prometheus.GaugeValue, float64(stats.Entries), c.node)
	ch <- prometheus.MustNewConstMetric(c.hits, prometheus.CounterValue, float64(stats.Hits), c.node)
	ch <- prometheus.MustNewConstMetric(c.misses, prometheus.CounterValue, float64(stats.Misses), c.node)
	ch <- prometheus.MustNewConstMetric(c.evictions, prometheus.CounterValue, float64(stats.Evictions), c.node)
	if c.keyStatus != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		report, err := c.keyStatus(ctx)
		cancel()
		if err == nil {
			ch <- prometheus.MustNewConstMetric(c.oldKeys, prometheus.GaugeValue, float64(report.OldKeyObjects), c.node)
		}
	}
	ch <- prometheus.MustNewConstMetric(c.inboundAttempts, prometheus.CounterValue, float64(stats.InboundAttempts), c.node)
	ch <- prometheus.MustNewConstMetric(c.inboundSuccess, prometheus.CounterValue, float64(stats.InboundSuccess), c.node)
	ch <- prometheus.MustNewConstMetric(c.inboundFailures, prometheus.CounterValue, float64(stats.InboundFailures), c.node)
	ch <- prometheus.MustNewConstMetric(c.inboundCacheHits, prometheus.CounterValue, float64(stats.InboundCacheHits), c.node)
	ch <- prometheus.MustNewConstMetric(c.inboundBytes, prometheus.CounterValue, float64(stats.InboundBytes), c.node)
	ch <- prometheus.MustNewConstMetric(c.backendErrors, prometheus.CounterValue, float64(stats.BackendErrors), c.node)
	ch <- prometheus.MustNewConstMetric(c.gcRuns, prometheus.CounterValue, float64(stats.GCRuns), c.node)
	ch <- prometheus.MustNewConstMetric(c.gcRemoved, prometheus.CounterValue, float64(stats.GCRemoved), c.node)
	ch <- prometheus.MustNewConstMetric(c.gcBytes, prometheus.CounterValue, float64(stats.GCBytes), c.node)
	ch <- prometheus.MustNewConstMetric(c.gcExpired, prometheus.CounterValue, float64(stats.GCExpired), c.node)
	ch <- prometheus.MustNewConstMetric(c.gcEvicted, prometheus.CounterValue, float64(stats.GCEvicted), c.node)
	ch <- prometheus.MustNewConstMetric(c.gcOrphans, prometheus.CounterValue, float64(stats.GCOrphans), c.node)
	ch <- prometheus.MustNewConstMetric(c.uploadHits, prometheus.CounterValue, float64(stats.UploadHits), c.node)
	ch <- prometheus.MustNewConstMetric(c.uploadMisses, prometheus.CounterValue, float64(stats.UploadMisses), c.node)
	ch <- prometheus.MustNewConstMetric(c.uploadErrors, prometheus.CounterValue, float64(stats.UploadErrors), c.node)
}
