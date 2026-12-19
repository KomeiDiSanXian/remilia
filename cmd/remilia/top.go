package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
)

const (
	topSchemaVersion        = 1
	topDefaultInterval      = 2 * time.Second
	topDefaultWidth         = 100
	topMinWidth             = 40
	topMaxWidth             = 240
	topRequestLimit         = control.MaxPageLimit
	topMaxPaginationPages   = 100
	topMaxCollectionItems   = 20000
	topMaxCollectionReason  = 200
	topPaginationCapMessage = "pagination safety cap reached"
)

var errTopPaginationCap = errors.New(topPaginationCapMessage)

type topOptions struct {
	ConfigPath string
	Admin      string
	Token      string
	JSON       bool
	Once       bool
	Interval   time.Duration
	Width      int
	Timeout    time.Duration
}

func parseTopArgs(args []string, stderr io.Writer) (topOptions, error) {
	opts := topOptions{Timeout: 10 * time.Second}
	fs := flag.NewFlagSet("top", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.ConfigPath, "config", "config.v2.yaml", "v2 config path (used for admin.listen/admin.token/tui.*)")
	fs.StringVar(&opts.Admin, "admin", "", "override admin listen address (host:port)")
	fs.StringVar(&opts.Token, "token", "", "override admin bearer token (default: admin.token or first viewer/operator/owner token)")
	fs.BoolVar(&opts.JSON, "json", false, "print a deterministic JSON snapshot once and exit")
	fs.BoolVar(&opts.Once, "once", false, "render one frame and exit")
	fs.DurationVar(&opts.Interval, "interval", 0, "refresh interval for live mode (default: tui.interval or 2s)")
	fs.IntVar(&opts.Width, "width", 0, "render width in columns (default: tui.width or 100)")
	fs.DurationVar(&opts.Timeout, "timeout", 10*time.Second, "per-snapshot HTTP timeout (all pages)")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: remilia top [--config path] [--admin host:port] [--token token] [--json | --once] [--interval 2s] [--width 100]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return opts, err
	}
	if fs.NArg() > 0 {
		return opts, fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if opts.Timeout <= 0 {
		return opts, errors.New("--timeout must be positive")
	}
	if opts.Interval < 0 {
		return opts, errors.New("--interval must be positive")
	}
	if opts.Width < 0 || (opts.Width > 0 && (opts.Width < topMinWidth || opts.Width > topMaxWidth)) {
		return opts, fmt.Errorf("--width must be between %d and %d", topMinWidth, topMaxWidth)
	}
	return opts, nil
}

// topAccount 是 top 快照中的单个账号视图（稳定字段，#430）。
type topAccount struct {
	Account             identity.AccountRef `json:"account"`
	Owned               bool                `json:"owned"`
	Ready               bool                `json:"ready"`
	Owner               string              `json:"owner,omitempty"`
	Epoch               uint64              `json:"epoch"`
	LeaseExpires        time.Time           `json:"lease_expires,omitzero"`
	SpoolPending        uint64              `json:"spool_pending"`
	OutboxPending       int                 `json:"outbox_pending"`
	QueueAgeSeconds     float64             `json:"queue_age_seconds"`
	QueueWaitAvgSeconds float64             `json:"queue_wait_avg_seconds,omitempty"`
	Throttled           uint64              `json:"throttled,omitempty"`
	DrainPhase          string              `json:"drain_phase"`
	DrainError          string              `json:"drain_error,omitempty"`
	PlacementAllowed    bool                `json:"placement_allowed"`
	PlacementReason     string              `json:"placement_reason,omitempty"`
	HandlerErrors       uint64              `json:"handler_errors"`
	SourceErrors        uint64              `json:"source_errors"`
	HealthReady         bool                `json:"health_ready"`
	HealthReason        string              `json:"health_reason,omitempty"`
	HealthLastError     string              `json:"health_last_error,omitempty"`
	QoS                 runtime.QoSStatus   `json:"qos"`
	Events              runtime.Stats       `json:"events"`
}

// topTotals 是跨账号汇总计数。
type topTotals struct {
	Accounts           int     `json:"accounts"`
	Owned              int     `json:"owned"`
	Ready              int     `json:"ready"`
	SpoolPending       uint64  `json:"spool_pending"`
	OutboxPending      int     `json:"outbox_pending"`
	MaxQueueAgeSeconds float64 `json:"max_queue_age_seconds"`
	HandlerErrors      uint64  `json:"handler_errors"`
	SourceErrors       uint64  `json:"source_errors"`
	Throttled          uint64  `json:"throttled"`
	EgressQueueDepth   int     `json:"egress_queue_depth"`
	EgressDLQ          uint64  `json:"egress_dlq"`
	DLQRecords         int     `json:"dlq_records"`
}

// topPlacement 是 top 快照中的 placement watch 摘要。
type topPlacement struct {
	Enabled                     bool    `json:"enabled"`
	DryRun                      bool    `json:"dry_run"`
	Running                     bool    `json:"running"`
	IntervalSeconds             float64 `json:"interval_seconds"`
	Hysteresis                  int     `json:"hysteresis"`
	MinViolationDurationSeconds float64 `json:"min_violation_duration_seconds"`
	CooldownSeconds             float64 `json:"cooldown_seconds"`
	MaxMovesPerCycle            int     `json:"max_moves_per_cycle"`
	Evaluations                 uint64  `json:"evaluations"`
	Moves                       uint64  `json:"moves"`
	MoveErrors                  uint64  `json:"move_errors"`
	WatchBackendErrors          uint64  `json:"watch_backend_errors"`
}

type topDLQ struct {
	Enabled bool              `json:"enabled"`
	Records []control.DLQItem `json:"records"`
}

type topPlugins struct {
	Total     int `json:"total"`
	Healthy   int `json:"healthy"`
	Degraded  int `json:"degraded"`
	Unhealthy int `json:"unhealthy"`
	Unknown   int `json:"unknown"`
}

// topCollectionError 描述分页采集不完整/不可用的资源与原因（#580）。
type topCollectionError struct {
	Resource string `json:"resource"`
	Status   string `json:"status"`
	Reason   string `json:"reason"`
}

// topSnapshot 是 remilia top --json 的稳定响应（schema_version=1）。
type topSnapshot struct {
	SchemaVersion int                        `json:"schema_version"`
	Node          string                     `json:"node"`
	GeneratedAt   time.Time                  `json:"generated_at"`
	Accounts      []topAccount               `json:"accounts"`
	Totals        topTotals                  `json:"totals"`
	Placement     topPlacement               `json:"placement"`
	Egress        []egress.SubscriptionStats `json:"egress"`
	DLQ           topDLQ                     `json:"dlq"`
	Plugins       topPlugins                 `json:"plugins"`
	Unavailable   []string                   `json:"unavailable,omitempty"`
	Truncated     []string                   `json:"truncated,omitempty"`
	Errors        []topCollectionError       `json:"errors,omitempty"`
}

type topAccountsEnvelope struct {
	Node        string                  `json:"node"`
	GeneratedAt time.Time               `json:"generated_at"`
	Accounts    []runtime.AccountStatus `json:"accounts"`
}

func topGetJSON(ctx context.Context, client *http.Client, url, token string, out any) (int, error) {
	status, _, raw, err := doAdminRequest(ctx, client, http.MethodGet, url, token, "", nil)
	if err != nil {
		return 0, err
	}
	if status != http.StatusOK {
		return status, errors.New(adminErrorFromBody(status, raw))
	}
	if err := jsonx.Unmarshal(raw, out); err != nil {
		return status, fmt.Errorf("decode response: %w", err)
	}
	return status, nil
}

// topPaginatedPath 返回资源对应的只读分页端点路径。
func topPaginatedPath(resource string) string {
	switch resource {
	case "spool":
		return "/api/v1/spool"
	case "placement":
		return "/api/v1/placement"
	case "egress":
		return "/api/v1/egress"
	case "dlq":
		return "/api/v1/dlq"
	case "plugins":
		return "/api/v1/plugins"
	default:
		return "/api/v1/" + resource
	}
}

func topPageURL(baseURL, resource, cursor string) string {
	u := baseURL + topPaginatedPath(resource) + fmt.Sprintf("?limit=%d", topRequestLimit)
	if cursor != "" {
		u += "&cursor=" + url.QueryEscape(cursor)
	}
	return u
}

// collectTopPages 沿 next_cursor 拉取分页集合，按稳定 key 对跨页重复条目去重，
// 并检测游标循环与页数/条目安全上限。首页失败时返回 first=nil；后续页失败/超限
// 时返回已采集的 first 与部分条目以及错误，由调用方标记 truncated/unavailable（#580）。
func collectTopPages[T any, Item any](
	ctx context.Context,
	client *http.Client,
	baseURL, token, resource string,
	newPage func() *T,
	meta func(*T) control.PageMeta,
	items func(*T) []Item,
	itemKey func(Item) string,
) (*T, []Item, error) {
	var first *T
	collected := make([]Item, 0)
	seenItems := make(map[string]struct{})
	seenCursors := map[string]bool{"": true}
	cursor := ""
	for pageNo := 1; ; pageNo++ {
		if err := ctx.Err(); err != nil {
			return first, collected, fmt.Errorf("%s: %w", resource, err)
		}
		page := newPage()
		if _, err := topGetJSON(ctx, client, topPageURL(baseURL, resource, cursor), token, page); err != nil {
			return first, collected, fmt.Errorf("%s: %w", resource, err)
		}
		if first == nil {
			first = page
		}
		for _, item := range items(page) {
			key := itemKey(item)
			if key != "" {
				if _, dup := seenItems[key]; dup {
					continue
				}
				if len(collected) >= topMaxCollectionItems {
					return first, collected, fmt.Errorf("%w for %s: item limit %d exceeded", errTopPaginationCap, resource, topMaxCollectionItems)
				}
				seenItems[key] = struct{}{}
			} else if len(collected) >= topMaxCollectionItems {
				return first, collected, fmt.Errorf("%w for %s: item limit %d exceeded", errTopPaginationCap, resource, topMaxCollectionItems)
			}
			collected = append(collected, item)
		}
		next := meta(page).NextCursor
		if next == "" {
			return first, collected, nil
		}
		if seenCursors[next] {
			return first, collected, fmt.Errorf("%s: cursor loop detected", resource)
		}
		if pageNo >= topMaxPaginationPages || len(collected) >= topMaxCollectionItems {
			return first, collected, fmt.Errorf("%w for %s after %d page(s)/%d item(s)", errTopPaginationCap, resource, pageNo, len(collected))
		}
		seenCursors[next] = true
		cursor = next
	}
}

func topSpoolItemKey(item control.SpoolItem) string { return item.Account.Key() }

func topPlacementItemKey(item runtime.PlacementAccountView) string { return item.Account.Key() }

func topEgressItemKey(item egress.SubscriptionStats) string { return item.Name }

func topDLQItemKey(item control.DLQItem) string {
	return item.Subscription + "\x00" + item.DeliveryID + "\x00" + item.Type + "\x00" + item.Time.UTC().Format(time.RFC3339Nano)
}

func topPluginItemKey(item control.PluginListEntry) string {
	return item.Plugin + "\x00" + item.Scope + "\x00" + item.Account
}

func sanitizeTopReason(reason string) string {
	reason = strings.Join(strings.Fields(reason), " ")
	return truncateTopText(reason, topMaxCollectionReason)
}

func fetchTopSnapshot(ctx context.Context, client *http.Client, baseURL, token string) (topSnapshot, error) {
	snapshot := topSnapshot{
		SchemaVersion: topSchemaVersion,
		Accounts:      make([]topAccount, 0),
		Egress:        make([]egress.SubscriptionStats, 0),
		DLQ: topDLQ{
			Records: make([]control.DLQItem, 0),
		},
		Unavailable: make([]string, 0),
	}
	var accountsEnv topAccountsEnvelope
	if _, err := topGetJSON(ctx, client, baseURL+"/api/v1/accounts", token, &accountsEnv); err != nil {
		return snapshot, fmt.Errorf("accounts: %w", err)
	}
	snapshot.Node = accountsEnv.Node
	snapshot.GeneratedAt = accountsEnv.GeneratedAt

	unavailable := make(map[string]bool)
	truncated := make(map[string]bool)
	var collectionErrors []topCollectionError
	markProblem := func(resource, status string, err error) {
		unavailable[resource] = true
		if status == "truncated" {
			truncated[resource] = true
		}
		collectionErrors = append(collectionErrors, topCollectionError{
			Resource: resource, Status: status, Reason: sanitizeTopReason(err.Error()),
		})
	}

	spoolFirst, spoolItems, spoolErr := collectTopPages[control.SpoolResponse, control.SpoolItem](
		ctx, client, baseURL, token, "spool",
		func() *control.SpoolResponse { return &control.SpoolResponse{} },
		func(p *control.SpoolResponse) control.PageMeta { return p.PageMeta },
		func(p *control.SpoolResponse) []control.SpoolItem { return p.Accounts },
		topSpoolItemKey,
	)
	if spoolErr != nil {
		if spoolFirst == nil {
			markProblem("spool", "unavailable", spoolErr)
		} else {
			markProblem("spool", "truncated", spoolErr)
		}
	}
	spoolOK := spoolFirst != nil

	placementFirst, placementItems, placementErr := collectTopPages[control.PlacementResponse, runtime.PlacementAccountView](
		ctx, client, baseURL, token, "placement",
		func() *control.PlacementResponse { return &control.PlacementResponse{} },
		func(p *control.PlacementResponse) control.PageMeta { return p.PageMeta },
		func(p *control.PlacementResponse) []runtime.PlacementAccountView { return p.Accounts },
		topPlacementItemKey,
	)
	if placementErr != nil {
		if placementFirst == nil {
			markProblem("placement", "unavailable", placementErr)
		} else {
			markProblem("placement", "truncated", placementErr)
		}
	}
	placementOK := placementFirst != nil

	egressFirst, egressItems, egressErr := collectTopPages[control.EgressResponse, egress.SubscriptionStats](
		ctx, client, baseURL, token, "egress",
		func() *control.EgressResponse { return &control.EgressResponse{} },
		func(p *control.EgressResponse) control.PageMeta { return p.PageMeta },
		func(p *control.EgressResponse) []egress.SubscriptionStats { return p.Subscriptions },
		topEgressItemKey,
	)
	if egressErr != nil {
		if egressFirst == nil {
			markProblem("egress", "unavailable", egressErr)
		} else {
			markProblem("egress", "truncated", egressErr)
		}
	}
	if egressFirst != nil {
		snapshot.Egress = append(snapshot.Egress, egressItems...)
	}

	dlqFirst, dlqItems, dlqErr := collectTopPages[control.DLQResponse, control.DLQItem](
		ctx, client, baseURL, token, "dlq",
		func() *control.DLQResponse { return &control.DLQResponse{} },
		func(p *control.DLQResponse) control.PageMeta { return p.PageMeta },
		func(p *control.DLQResponse) []control.DLQItem { return p.Records },
		topDLQItemKey,
	)
	if dlqErr != nil {
		if dlqFirst == nil {
			markProblem("dlq", "unavailable", dlqErr)
		} else {
			markProblem("dlq", "truncated", dlqErr)
		}
	}
	if dlqFirst != nil {
		snapshot.DLQ.Enabled = dlqFirst.Enabled
		snapshot.DLQ.Records = append(snapshot.DLQ.Records, dlqItems...)
	}

	pluginFirst, pluginItems, pluginErr := collectTopPages[control.PluginsResponse, control.PluginListEntry](
		ctx, client, baseURL, token, "plugins",
		func() *control.PluginsResponse { return &control.PluginsResponse{} },
		func(p *control.PluginsResponse) control.PageMeta { return p.PageMeta },
		func(p *control.PluginsResponse) []control.PluginListEntry { return p.Plugins },
		topPluginItemKey,
	)
	if pluginErr != nil {
		if pluginFirst == nil {
			markProblem("plugins", "unavailable", pluginErr)
		} else {
			markProblem("plugins", "truncated", pluginErr)
		}
	}
	if pluginFirst != nil {
		for _, entry := range pluginItems {
			snapshot.Plugins.Total++
			switch entry.State {
			case "healthy":
				snapshot.Plugins.Healthy++
			case "degraded":
				snapshot.Plugins.Degraded++
			case "unhealthy":
				snapshot.Plugins.Unhealthy++
			default:
				snapshot.Plugins.Unknown++
			}
		}
	}
	if placementOK {
		snapshot.Placement = topPlacement{
			Enabled:                     placementFirst.Watch.Enabled,
			DryRun:                      placementFirst.Watch.DryRun,
			Running:                     placementFirst.Watch.Running,
			IntervalSeconds:             placementFirst.Watch.IntervalSeconds,
			Hysteresis:                  placementFirst.Watch.Hysteresis,
			MinViolationDurationSeconds: placementFirst.Watch.MinViolationDurationSeconds,
			CooldownSeconds:             placementFirst.Watch.CooldownSeconds,
			MaxMovesPerCycle:            placementFirst.Watch.MaxMovesPerCycle,
			Evaluations:                 placementFirst.Watch.Evaluations,
			Moves:                       placementFirst.Watch.Moves,
			MoveErrors:                  placementFirst.Watch.MoveErrors,
			WatchBackendErrors:          placementFirst.Watch.WatchBackendErrors,
		}
	}

	spoolByKey := make(map[string]control.SpoolItem, len(spoolItems))
	if spoolOK {
		for _, item := range spoolItems {
			spoolByKey[item.Account.Key()] = item
		}
	}
	placementByKey := make(map[string]runtime.PlacementAccountView, len(placementItems))
	if placementOK {
		for _, item := range placementItems {
			placementByKey[item.Account.Key()] = item
		}
	}

	statuses := append([]runtime.AccountStatus(nil), accountsEnv.Accounts...)
	sort.Slice(statuses, func(i, j int) bool { return statuses[i].Account.Key() < statuses[j].Account.Key() })
	for _, st := range statuses {
		key := st.Account.Key()
		acc := topAccount{
			Account:          st.Account,
			Owned:            st.Owned,
			Ready:            st.Ready,
			Owner:            st.Owner,
			Epoch:            st.Epoch,
			LeaseExpires:     st.LeaseExpires,
			SpoolPending:     st.Spool.Pending,
			OutboxPending:    st.Drain.OutboxPending,
			QueueAgeSeconds:  st.QoS.QueueAgeSeconds,
			Throttled:        st.QoS.Throttled,
			DrainPhase:       string(st.Drain.Phase),
			DrainError:       st.Drain.Error,
			PlacementAllowed: st.Placement.Allowed,
			PlacementReason:  st.Placement.Reason,
			HandlerErrors:    st.Events.HandlerErrors,
			SourceErrors:     st.Health.SourceErrors,
			HealthReady:      st.Health.Ready,
			HealthReason:     st.Health.Reason,
			HealthLastError:  st.Health.LastError,
			QoS:              st.QoS,
			Events:           st.Events,
		}
		if acc.DrainPhase == "" && st.Owned {
			acc.DrainPhase = string(runtime.DrainPhaseRunning)
		}
		if spool, ok := spoolByKey[key]; ok {
			acc.SpoolPending = spool.Spool.Pending
			acc.OutboxPending = spool.OutboxPending
			acc.QueueAgeSeconds = spool.QueueAgeSeconds
			acc.QueueWaitAvgSeconds = spool.QueueWaitAvgSeconds
			acc.Throttled = spool.QoS.Throttled
			acc.DrainPhase = string(spool.Drain.Phase)
			acc.DrainError = spool.Drain.Error
			acc.HandlerErrors = spool.Events.HandlerErrors
			acc.SourceErrors = spool.Health.SourceErrors
			acc.HealthReady = spool.Health.Ready
			acc.HealthReason = spool.Health.Reason
			acc.HealthLastError = spool.Health.LastError
			acc.QoS = spool.QoS
			acc.Events = spool.Events
		}
		if placement, ok := placementByKey[key]; ok {
			acc.PlacementAllowed = placement.Allowed
			acc.PlacementReason = placement.Reason
		}
		snapshot.Accounts = append(snapshot.Accounts, acc)
	}

	sort.Slice(snapshot.Egress, func(i, j int) bool { return snapshot.Egress[i].Name < snapshot.Egress[j].Name })
	sort.SliceStable(snapshot.DLQ.Records, func(i, j int) bool {
		a, b := snapshot.DLQ.Records[i], snapshot.DLQ.Records[j]
		if a.Subscription != b.Subscription {
			return a.Subscription < b.Subscription
		}
		if !a.Time.Equal(b.Time) {
			return a.Time.Before(b.Time)
		}
		return a.DeliveryID < b.DeliveryID
	})
	for name := range unavailable {
		snapshot.Unavailable = append(snapshot.Unavailable, name)
	}
	sort.Strings(snapshot.Unavailable)
	for name := range truncated {
		snapshot.Truncated = append(snapshot.Truncated, name)
	}
	sort.Strings(snapshot.Truncated)
	sort.Slice(collectionErrors, func(i, j int) bool {
		if collectionErrors[i].Resource != collectionErrors[j].Resource {
			return collectionErrors[i].Resource < collectionErrors[j].Resource
		}
		if collectionErrors[i].Status != collectionErrors[j].Status {
			return collectionErrors[i].Status < collectionErrors[j].Status
		}
		return collectionErrors[i].Reason < collectionErrors[j].Reason
	})
	snapshot.Errors = collectionErrors

	snapshot.Totals = topTotals{
		Accounts:   len(snapshot.Accounts),
		DLQRecords: len(snapshot.DLQ.Records),
	}
	for _, acc := range snapshot.Accounts {
		if acc.Owned {
			snapshot.Totals.Owned++
		}
		if acc.Ready {
			snapshot.Totals.Ready++
		}
		snapshot.Totals.SpoolPending += acc.SpoolPending
		snapshot.Totals.OutboxPending += acc.OutboxPending
		if acc.QueueAgeSeconds > snapshot.Totals.MaxQueueAgeSeconds {
			snapshot.Totals.MaxQueueAgeSeconds = acc.QueueAgeSeconds
		}
		snapshot.Totals.HandlerErrors += acc.HandlerErrors
		snapshot.Totals.SourceErrors += acc.SourceErrors
		snapshot.Totals.Throttled += acc.Throttled
	}
	for _, sub := range snapshot.Egress {
		snapshot.Totals.EgressQueueDepth += sub.QueueDepth
		snapshot.Totals.EgressDLQ += sub.DLQ
	}
	return snapshot, nil
}

func truncateTopText(value string, max int) string {
	if max <= 0 || len(value) <= max {
		return value
	}
	if max <= 3 {
		return value[:max]
	}
	return value[:max-3] + "..."
}

func renderTopSnapshot(snapshot topSnapshot, width int) string {
	if width <= 0 {
		width = topDefaultWidth
	}
	var out strings.Builder
	fmt.Fprintf(&out, "REMILIA TOP node=%s generated=%s (read-only)\n",
		snapshot.Node, snapshot.GeneratedAt.UTC().Format(time.RFC3339))
	fmt.Fprintf(&out, "ACCOUNTS total=%d owned=%d ready=%d\n",
		snapshot.Totals.Accounts, snapshot.Totals.Owned, snapshot.Totals.Ready)
	keyWidth := max(12, min(28, width-66))
	fmt.Fprintf(&out, "%-*s %-5s %-5s %-5s %-6s %-6s %-8s %-9s %-9s\n",
		keyWidth, "ACCOUNT", "OWNED", "READY", "EPOCH", "SPOOL", "OUTBOX", "Q_AGE", "DRAIN", "PLACEMENT")
	for _, acc := range snapshot.Accounts {
		owned := "no"
		if acc.Owned {
			owned = "yes"
		}
		ready := "no"
		if acc.Ready {
			ready = "yes"
		}
		placement := "denied"
		if acc.PlacementAllowed {
			placement = "allowed"
		}
		drain := acc.DrainPhase
		if drain == "" {
			drain = "-"
		}
		fmt.Fprintf(&out, "%-*s %-5s %-5s %-5d %-6d %-6d %-8s %-9s %-9s\n",
			keyWidth, truncateTopText(acc.Account.Key(), keyWidth),
			owned, ready, acc.Epoch, acc.SpoolPending, acc.OutboxPending,
			fmt.Sprintf("%.3fs", acc.QueueAgeSeconds), drain, placement)
	}
	fmt.Fprintf(&out, "QUEUES spool_pending=%d outbox_pending=%d max_queue_age=%.3fs\n",
		snapshot.Totals.SpoolPending, snapshot.Totals.OutboxPending, snapshot.Totals.MaxQueueAgeSeconds)
	fmt.Fprintf(&out, "QOS throttled_total=%d\n", snapshot.Totals.Throttled)
	fmt.Fprintf(&out, "DLQ egress_records=%d egress_dlq_total=%d\n",
		snapshot.Totals.DLQRecords, snapshot.Totals.EgressDLQ)
	fmt.Fprintf(&out, "ERRORS handler_errors=%d source_errors=%d unhealthy_plugins=%d\n",
		snapshot.Totals.HandlerErrors, snapshot.Totals.SourceErrors, snapshot.Plugins.Unhealthy)
	fmt.Fprintf(&out, "PLACEMENT watch_enabled=%t dry_run=%t running=%t hysteresis=%d evaluations=%d moves=%d errors=%d\n",
		snapshot.Placement.Enabled, snapshot.Placement.DryRun, snapshot.Placement.Running,
		snapshot.Placement.Hysteresis, snapshot.Placement.Evaluations, snapshot.Placement.Moves,
		snapshot.Placement.MoveErrors+snapshot.Placement.WatchBackendErrors)
	for _, sub := range snapshot.Egress {
		fmt.Fprintf(&out, "EGRESS name=%s delivered=%d failed=%d dropped=%d queue=%d dlq=%d\n",
			sub.Name, sub.Delivered, sub.Failed, sub.Dropped, sub.QueueDepth, sub.DLQ)
	}
	shown := 0
	for _, rec := range snapshot.DLQ.Records {
		if shown >= 10 {
			break
		}
		fmt.Fprintf(&out, "DLQ_RECORD subscription=%s delivery_id=%s attempts=%d reason=%s\n",
			rec.Subscription, rec.DeliveryID, rec.Attempts, truncateTopText(rec.Reason, 80))
		shown++
	}
	if len(snapshot.Truncated) > 0 {
		fmt.Fprintf(&out, "TRUNCATED %s\n", strings.Join(snapshot.Truncated, ","))
	}
	if len(snapshot.Unavailable) > 0 {
		fmt.Fprintf(&out, "UNAVAILABLE %s\n", strings.Join(snapshot.Unavailable, ","))
	}
	for _, problem := range snapshot.Errors {
		fmt.Fprintf(&out, "COLLECTION_ERROR %s %s: %s\n",
			problem.Resource, problem.Status, sanitizeTopReason(problem.Reason))
	}
	return out.String()
}

func runTopLoop(ctx context.Context, baseURL, token string, jsonMode, once bool, interval time.Duration, width int, timeout time.Duration, stdout, stderr io.Writer) int {
	client := &http.Client{}
	render := func(first bool) error {
		reqCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		snapshot, err := fetchTopSnapshot(reqCtx, client, baseURL, token)
		if err != nil {
			return err
		}
		if jsonMode {
			raw, err := jsonx.MarshalIndent(snapshot)
			if err != nil {
				return fmt.Errorf("encode snapshot: %w", err)
			}
			raw = append(raw, '\n')
			_, err = stdout.Write(raw)
			return err
		}
		text := renderTopSnapshot(snapshot, width)
		if !once && !first {
			text = "\x1b[H\x1b[2J" + text
		}
		_, err = io.WriteString(stdout, text)
		return err
	}
	if err := render(true); err != nil {
		fmt.Fprintf(stderr, "top: %v\n", err)
		return 1
	}
	if once || jsonMode {
		return 0
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return 0
		case <-ticker.C:
			if err := render(false); err != nil {
				fmt.Fprintf(stderr, "top: refresh: %v\n", err)
			}
		}
	}
}

func resolveTopDefaults(opts topOptions) (baseURL, token string, interval time.Duration, width int, err error) {
	baseURL, token, cfg, targetErr := resolveAdminTarget(adminCLIOptions{
		ConfigPath: opts.ConfigPath, Admin: opts.Admin, Token: opts.Token, Timeout: opts.Timeout,
	}, true)
	if targetErr != nil {
		return "", "", 0, 0, targetErr
	}
	if cfg == nil && (opts.Interval == 0 || opts.Width == 0) {
		if loaded, loadErr := LoadConfig(opts.ConfigPath); loadErr == nil {
			cfg = loaded
		}
	}
	interval = opts.Interval
	if interval == 0 {
		interval = topDefaultInterval
		if cfg != nil && strings.TrimSpace(cfg.TUI.Interval) != "" {
			if parsed, parseErr := time.ParseDuration(strings.TrimSpace(cfg.TUI.Interval)); parseErr == nil {
				interval = parsed
			}
		}
	}
	if interval < 100*time.Millisecond {
		return "", "", 0, 0, errors.New("--interval must be >= 100ms")
	}
	width = opts.Width
	if width == 0 {
		width = topDefaultWidth
		if cfg != nil && cfg.TUI.Width > 0 {
			width = cfg.TUI.Width
		}
	}
	if width < topMinWidth || width > topMaxWidth {
		return "", "", 0, 0, fmt.Errorf("--width must be between %d and %d", topMinWidth, topMaxWidth)
	}
	return baseURL, token, interval, width, nil
}

// runTopWithContext 是可测试入口：接受外部 context，不依赖真实信号/TTY。
func runTopWithContext(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	opts, err := parseTopArgs(args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(stderr, "top: %v\n", err)
		return 2
	}
	baseURL, token, interval, width, err := resolveTopDefaults(opts)
	if err != nil {
		fmt.Fprintf(stderr, "top: %v\n", err)
		return 2
	}
	return runTopLoop(ctx, baseURL, token, opts.JSON, opts.Once, interval, width, opts.Timeout, stdout, stderr)
}

// runTopCommand 通过 admin API 渲染只读终端视图（#430）。
func runTopCommand(args []string, stdout, stderr io.Writer) int {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	return runTopWithContext(ctx, args, stdout, stderr)
}
