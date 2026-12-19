package control

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
)

const (
	// ReadSchemaVersion 是新增只读端点的 JSON 契约版本（#430）。
	ReadSchemaVersion = 1
	// DefaultPageLimit 是分页只读端点的默认 limit。
	DefaultPageLimit = 50
	// MaxPageLimit 是分页只读端点的硬上限；超过返回 400 而不是静默截断。
	MaxPageLimit = 200
)

var (
	errInvalidCursor = errors.New("invalid cursor")
	errInvalidQuery  = errors.New("invalid query")
)

// PageMeta 是所有新增分页只读端点的统一分页元数据。
type PageMeta struct {
	Node          string    `json:"node"`
	SchemaVersion int       `json:"schema_version"`
	Resource      string    `json:"resource"`
	GeneratedAt   time.Time `json:"generated_at"`
	Limit         int       `json:"limit"`
	Count         int       `json:"count"`
	NextCursor    string    `json:"next_cursor,omitempty"`
}

type cursorToken struct {
	Version  int    `json:"v"`
	Resource string `json:"r"`
	Offset   int    `json:"o"`
	Filter   string `json:"f"`
}

type pageParams struct {
	Limit    int
	Offset   int
	Filters  map[string]string
	operator string // canonical filter fingerprint
}

func parsePageParams(r *http.Request, resource string, allowedFilters ...string) (pageParams, error) {
	query := r.URL.Query()
	allowed := make(map[string]bool, len(allowedFilters)+2)
	allowed["limit"] = true
	allowed["cursor"] = true
	for _, name := range allowedFilters {
		allowed[name] = true
	}
	for key, values := range query {
		if !allowed[key] {
			return pageParams{}, fmt.Errorf("%w: unknown query parameter %q", errInvalidQuery, key)
		}
		if len(values) > 1 {
			return pageParams{}, fmt.Errorf("%w: query parameter %q must be specified once", errInvalidQuery, key)
		}
	}
	params := pageParams{Limit: DefaultPageLimit, Filters: make(map[string]string, len(allowedFilters))}
	if raw := strings.TrimSpace(query.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 || n > MaxPageLimit {
			return pageParams{}, fmt.Errorf("%w: limit must be between 1 and %d", errInvalidQuery, MaxPageLimit)
		}
		params.Limit = n
	}
	for _, name := range allowedFilters {
		value := strings.TrimSpace(query.Get(name))
		if value != "" {
			params.Filters[name] = value
		}
	}
	params.operator = filterFingerprint(params.Filters)
	if raw := strings.TrimSpace(query.Get("cursor")); raw != "" {
		decoded, err := base64.RawURLEncoding.DecodeString(raw)
		if err != nil {
			return pageParams{}, fmt.Errorf("%w: malformed cursor", errInvalidCursor)
		}
		var token cursorToken
		if err := jsonx.Unmarshal(decoded, &token); err != nil {
			return pageParams{}, fmt.Errorf("%w: malformed cursor", errInvalidCursor)
		}
		if token.Version != ReadSchemaVersion || token.Resource != resource {
			return pageParams{}, fmt.Errorf("%w: cursor does not belong to this resource/version", errInvalidCursor)
		}
		if token.Filter != params.operator {
			return pageParams{}, fmt.Errorf("%w: cursor does not match current filters", errInvalidCursor)
		}
		if token.Offset < 0 {
			return pageParams{}, fmt.Errorf("%w: negative offset", errInvalidCursor)
		}
		params.Offset = token.Offset
	}
	return params, nil
}

func filterFingerprint(filters map[string]string) string {
	keys := make([]string, 0, len(filters))
	for key := range filters {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var builder strings.Builder
	for _, key := range keys {
		builder.WriteString(key)
		builder.WriteByte('=')
		builder.WriteString(filters[key])
		builder.WriteByte(0)
	}
	sum := sha256.Sum256([]byte(builder.String()))
	return hex.EncodeToString(sum[:8])
}

func encodeCursor(resource string, offset int, fingerprint string) string {
	raw, err := jsonx.Marshal(cursorToken{Version: ReadSchemaVersion, Resource: resource, Offset: offset, Filter: fingerprint})
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// paginate 对已过滤并排序的条目应用 cursor/limit，返回当前页与下一页 cursor。
func paginate[T any](items []T, params pageParams, resource string) ([]T, string, error) {
	if params.Offset > len(items) {
		return nil, "", fmt.Errorf("%w: cursor offset is out of range", errInvalidCursor)
	}
	start := params.Offset
	end := min(start+params.Limit, len(items))
	page := make([]T, end-start)
	copy(page, items[start:end])
	next := ""
	if end < len(items) {
		next = encodeCursor(resource, end, params.operator)
	}
	return page, next, nil
}

func (s *Server) pageMeta(resource string, limit, count int, next string) PageMeta {
	return PageMeta{
		Node:          s.cfg.Node,
		SchemaVersion: ReadSchemaVersion,
		Resource:      resource,
		GeneratedAt:   s.now().UTC(),
		Limit:         limit,
		Count:         count,
		NextCursor:    next,
	}
}

func writeReadError(w http.ResponseWriter, err error) {
	code := "invalid"
	if errors.Is(err, errInvalidCursor) {
		code = "invalid_cursor"
	} else if !errors.Is(err, errInvalidQuery) {
		code = "invalid"
	}
	writeJSON(w, http.StatusBadRequest, errorResponse{Error: err.Error(), Code: code})
}

func (s *Server) redactReadText(value string) string {
	if value == "" {
		return value
	}
	value = s.scrubTokens(value)
	return redactPluginText(value, s.pluginSecrets())
}

func parseBoolFilter(filters map[string]string, name string) (value bool, present bool, err error) {
	raw, ok := filters[name]
	if !ok {
		return false, false, nil
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1", "yes":
		return true, true, nil
	case "false", "0", "no":
		return false, true, nil
	default:
		return false, true, fmt.Errorf("%w: %s must be true or false", errInvalidQuery, name)
	}
}

func validateAccountFilter(filters map[string]string) (identity.AccountRef, bool, error) {
	raw, ok := filters["account"]
	if !ok {
		return identity.AccountRef{}, false, nil
	}
	account, err := identity.ParseKey(raw)
	if err != nil {
		return identity.AccountRef{}, true, fmt.Errorf("%w: account: %v", errInvalidQuery, err)
	}
	return account, true, nil
}

// ---- plugins ----

// PluginInventoryEntry 是 Host 侧插件清单条目（#430）。
type PluginInventoryEntry struct {
	Plugin     string `json:"plugin"`
	Scope      string `json:"scope,omitempty"`
	Account    string `json:"account,omitempty"`
	Version    string `json:"version,omitempty"`
	Enabled    bool   `json:"enabled"`
	Loaded     bool   `json:"loaded"`
	Generation uint64 `json:"generation,omitempty"`
}

// PluginListEntry 是 GET /api/v1/plugins 的插件/健康合并条目。
type PluginListEntry struct {
	Plugin         string    `json:"plugin"`
	Scope          string    `json:"scope,omitempty"`
	Account        string    `json:"account,omitempty"`
	Version        string    `json:"version,omitempty"`
	Enabled        *bool     `json:"enabled,omitempty"`
	Loaded         *bool     `json:"loaded,omitempty"`
	State          string    `json:"state"`
	Reason         string    `json:"reason,omitempty"`
	UpdatedAt      time.Time `json:"updated_at,omitzero"`
	Generation     uint64    `json:"generation,omitempty"`
	HealthReported bool      `json:"health_reported"`
}

// PluginsResponse 是 GET /api/v1/plugins 的响应。
type PluginsResponse struct {
	PageMeta
	Plugins []PluginListEntry `json:"plugins"`
}

func pluginEntryKey(plugin, scope, account string) string {
	return plugin + "\x00" + scope + "\x00" + account
}

func (s *Server) handlePluginList(w http.ResponseWriter, r *http.Request) {
	params, err := parsePageParams(r, "plugins", "plugin", "scope", "account", "state")
	if err != nil {
		writeReadError(w, err)
		return
	}
	pluginFilter := params.Filters["plugin"]
	scopeFilter := params.Filters["scope"]
	accountFilter := params.Filters["account"]
	stateFilter := strings.ToLower(params.Filters["state"])

	entries := make(map[string]PluginListEntry)
	if s.cfg.PluginInventory != nil {
		for _, item := range s.cfg.PluginInventory() {
			key := pluginEntryKey(item.Plugin, item.Scope, item.Account)
			entry := entries[key]
			entry.Plugin = s.redactReadText(item.Plugin)
			entry.Scope = s.redactReadText(item.Scope)
			entry.Account = s.redactReadText(item.Account)
			entry.Version = s.redactReadText(item.Version)
			enabled := item.Enabled
			loaded := item.Loaded
			entry.Enabled = &enabled
			entry.Loaded = &loaded
			if item.Generation > 0 {
				entry.Generation = item.Generation
			}
			if entry.State == "" {
				entry.State = "unknown"
			}
			entries[key] = entry
		}
	}
	if s.cfg.Extensions != nil {
		raw, extSecrets := s.cfg.Extensions.HealthWithSecrets()
		secrets := s.pluginSecrets(extSecrets...)
		for _, item := range raw {
			key := pluginEntryKey(item.Plugin, string(item.Scope), item.Account)
			s.setStateForPluginEntry(entries, key, item.Plugin, string(item.Scope), item.Account,
				string(item.State), truncatePluginText(redactPluginText(item.Reason, secrets), 512), item.UpdatedAt, uint64(item.Generation))
		}
	}
	items := make([]PluginListEntry, 0, len(entries))
	for _, entry := range entries {
		if pluginFilter != "" && entry.Plugin != pluginFilter {
			continue
		}
		if scopeFilter != "" && entry.Scope != scopeFilter {
			continue
		}
		if accountFilter != "" && entry.Account != accountFilter {
			continue
		}
		if stateFilter != "" && strings.ToLower(entry.State) != stateFilter {
			continue
		}
		items = append(items, entry)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Plugin != items[j].Plugin {
			return items[i].Plugin < items[j].Plugin
		}
		if items[i].Scope != items[j].Scope {
			return items[i].Scope < items[j].Scope
		}
		return items[i].Account < items[j].Account
	})
	page, next, err := paginate(items, params, "plugins")
	if err != nil {
		writeReadError(w, err)
		return
	}
	resp := PluginsResponse{Plugins: page,
		PageMeta: s.pageMeta("plugins", params.Limit, len(page), next)}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) setStateForPluginEntry(entries map[string]PluginListEntry, key, plugin, scope, account, state, reason string, updated time.Time, generation uint64) {
	entry := entries[key]
	if entry.Plugin == "" {
		entry.Plugin = s.redactReadText(plugin)
		entry.Scope = s.redactReadText(scope)
		entry.Account = s.redactReadText(account)
	}
	entry.State = state
	entry.Reason = reason
	entry.UpdatedAt = updated
	if generation > 0 {
		entry.Generation = generation
	}
	entry.HealthReported = true
	entries[key] = entry
}

// ---- jobs ----

// JobListEntry 是跨账号作业列表条目。
type JobListEntry struct {
	Account identity.AccountRef `json:"account"`
	Job     JobState            `json:"job"`
}

// JobsResponse 是 GET /api/v1/jobs 的响应。
type JobsResponse struct {
	PageMeta
	Jobs []JobListEntry `json:"jobs"`
}

func (s *Server) handleJobList(w http.ResponseWriter, r *http.Request) {
	params, err := parsePageParams(r, "jobs", "account", "name", "kind", "state", "running")
	if err != nil {
		writeReadError(w, err)
		return
	}
	accountFilter, hasAccount, err := validateAccountFilter(params.Filters)
	if err != nil {
		writeReadError(w, err)
		return
	}
	runningFilter, hasRunning, err := parseBoolFilter(params.Filters, "running")
	if err != nil {
		writeReadError(w, err)
		return
	}
	nameFilter := params.Filters["name"]
	kindFilter := params.Filters["kind"]
	stateFilter := strings.ToLower(params.Filters["state"])
	items := make([]JobListEntry, 0)
	if s.cfg.JobListAll != nil {
		list, listErr := s.cfg.JobListAll(r.Context())
		if listErr != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{Error: s.redactReadText(listErr.Error()), Code: "internal"})
			return
		}
		items = append(items, list...)
	}
	filtered := make([]JobListEntry, 0, len(items))
	for _, item := range items {
		if hasAccount && item.Account != accountFilter {
			continue
		}
		if nameFilter != "" && item.Job.Name != nameFilter {
			continue
		}
		if kindFilter != "" && item.Job.Kind != kindFilter {
			continue
		}
		if stateFilter != "" && strings.ToLower(item.Job.State) != stateFilter {
			continue
		}
		if hasRunning && item.Job.Running != runningFilter {
			continue
		}
		item.Job.Name = s.redactReadText(item.Job.Name)
		item.Job.LastError = s.redactReadText(item.Job.LastError)
		filtered = append(filtered, item)
	}
	sort.Slice(filtered, func(i, j int) bool {
		if filtered[i].Account.Key() != filtered[j].Account.Key() {
			return filtered[i].Account.Key() < filtered[j].Account.Key()
		}
		return filtered[i].Job.Name < filtered[j].Job.Name
	})
	page, next, err := paginate(filtered, params, "jobs")
	if err != nil {
		writeReadError(w, err)
		return
	}
	resp := JobsResponse{Jobs: page,
		PageMeta: s.pageMeta("jobs", params.Limit, len(page), next)}
	writeJSON(w, http.StatusOK, resp)
}

// ---- FSM ----

// FSMSessionEntry 是跨账号 FSM 活动会话条目。
type FSMSessionEntry struct {
	Account    identity.AccountRef `json:"account"`
	Machine    string              `json:"machine"`
	Scope      string              `json:"scope,omitempty"`
	Chat       string              `json:"chat_id"`
	User       string              `json:"user_id,omitempty"`
	State      string              `json:"state,omitempty"`
	Generation uint64              `json:"generation,omitempty"`
	CreatedAt  time.Time           `json:"created_at,omitzero"`
	UpdatedAt  time.Time           `json:"updated_at,omitzero"`
}

// FSMResponse 是 GET /api/v1/fsm 的响应。
type FSMResponse struct {
	PageMeta
	Enabled  bool              `json:"enabled"`
	Sessions []FSMSessionEntry `json:"sessions"`
}

func (s *Server) handleFSMList(w http.ResponseWriter, r *http.Request) {
	params, err := parsePageParams(r, "fsm", "account", "machine", "scope", "state", "chat", "user")
	if err != nil {
		writeReadError(w, err)
		return
	}
	accountFilter, hasAccount, err := validateAccountFilter(params.Filters)
	if err != nil {
		writeReadError(w, err)
		return
	}
	items := make([]FSMSessionEntry, 0)
	if s.cfg.FSMList != nil {
		list, listErr := s.cfg.FSMList(r.Context())
		if listErr != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{Error: s.redactReadText(listErr.Error()), Code: "internal"})
			return
		}
		items = append(items, list...)
	}
	filtered := make([]FSMSessionEntry, 0, len(items))
	for _, item := range items {
		if hasAccount && item.Account != accountFilter {
			continue
		}
		if machine := params.Filters["machine"]; machine != "" && item.Machine != machine {
			continue
		}
		if scope := params.Filters["scope"]; scope != "" && item.Scope != scope {
			continue
		}
		if state := params.Filters["state"]; state != "" && item.State != state {
			continue
		}
		if chat := params.Filters["chat"]; chat != "" && item.Chat != chat {
			continue
		}
		if user := params.Filters["user"]; user != "" && item.User != user {
			continue
		}
		item.Machine = s.redactReadText(item.Machine)
		item.Chat = s.redactReadText(item.Chat)
		item.User = s.redactReadText(item.User)
		item.State = s.redactReadText(item.State)
		filtered = append(filtered, item)
	}
	sort.Slice(filtered, func(i, j int) bool {
		a, b := filtered[i], filtered[j]
		if a.Account.Key() != b.Account.Key() {
			return a.Account.Key() < b.Account.Key()
		}
		if a.Machine != b.Machine {
			return a.Machine < b.Machine
		}
		if a.Chat != b.Chat {
			return a.Chat < b.Chat
		}
		return a.User < b.User
	})
	page, next, err := paginate(filtered, params, "fsm")
	if err != nil {
		writeReadError(w, err)
		return
	}
	resp := FSMResponse{Enabled: s.cfg.FSMList != nil, Sessions: page,
		PageMeta: s.pageMeta("fsm", params.Limit, len(page), next)}
	writeJSON(w, http.StatusOK, resp)
}

// ---- spool/outbox/queue latency ----

// SpoolItem 是单个账号的 spool/outbox/延迟/错误计数视图。
type SpoolItem struct {
	Account             identity.AccountRef `json:"account"`
	Owned               bool                `json:"owned"`
	Ready               bool                `json:"ready"`
	Owner               string              `json:"owner,omitempty"`
	Epoch               uint64              `json:"epoch"`
	Spool               spool.Stats         `json:"spool"`
	OutboxPending       int                 `json:"outbox_pending"`
	QueueAgeSeconds     float64             `json:"queue_age_seconds"`
	QueueWaitCount      uint64              `json:"queue_wait_count,omitempty"`
	QueueWaitSumSeconds float64             `json:"queue_wait_sum_seconds,omitempty"`
	QueueWaitAvgSeconds float64             `json:"queue_wait_avg_seconds,omitempty"`
	Drain               runtime.DrainStatus `json:"drain"`
	Events              runtime.Stats       `json:"events"`
	Health              runtime.Health      `json:"health"`
	QoS                 runtime.QoSStatus   `json:"qos"`
}

// SpoolResponse 是 GET /api/v1/spool 的响应。
type SpoolResponse struct {
	PageMeta
	Accounts []SpoolItem `json:"accounts"`
}

func (s *Server) handleSpoolList(w http.ResponseWriter, r *http.Request) {
	params, err := parsePageParams(r, "spool", "account", "owned", "ready", "phase")
	if err != nil {
		writeReadError(w, err)
		return
	}
	accountFilter, hasAccount, err := validateAccountFilter(params.Filters)
	if err != nil {
		writeReadError(w, err)
		return
	}
	ownedFilter, hasOwned, err := parseBoolFilter(params.Filters, "owned")
	if err != nil {
		writeReadError(w, err)
		return
	}
	readyFilter, hasReady, err := parseBoolFilter(params.Filters, "ready")
	if err != nil {
		writeReadError(w, err)
		return
	}
	phaseFilter := params.Filters["phase"]

	statuses := append([]runtime.AccountStatus(nil), s.cfg.Accounts()...)
	sort.Slice(statuses, func(i, j int) bool { return statuses[i].Account.Key() < statuses[j].Account.Key() })
	items := make([]SpoolItem, 0, len(statuses))
	for _, st := range statuses {
		if hasAccount && st.Account != accountFilter {
			continue
		}
		if hasOwned && st.Owned != ownedFilter {
			continue
		}
		if hasReady && st.Ready != readyFilter {
			continue
		}
		if phaseFilter != "" && string(st.Drain.Phase) != phaseFilter {
			continue
		}
		item := SpoolItem{
			Account:             st.Account,
			Owned:               st.Owned,
			Ready:               st.Ready,
			Owner:               s.redactReadText(st.Owner),
			Epoch:               st.Epoch,
			Spool:               st.Spool,
			OutboxPending:       st.Drain.OutboxPending,
			QueueAgeSeconds:     st.QoS.QueueAgeSeconds,
			QueueWaitCount:      st.QoS.QueueWaitCount,
			QueueWaitSumSeconds: st.QoS.QueueWaitSumSeconds,
			Drain:               st.Drain,
			Events:              st.Events,
			Health:              st.Health,
			QoS:                 st.QoS,
		}
		if st.QoS.QueueWaitCount > 0 {
			item.QueueWaitAvgSeconds = st.QoS.QueueWaitSumSeconds / float64(st.QoS.QueueWaitCount)
		}
		item.Drain.Error = s.redactReadText(item.Drain.Error)
		item.Health.Reason = s.redactReadText(item.Health.Reason)
		item.Health.LastError = s.redactReadText(item.Health.LastError)
		items = append(items, item)
	}
	page, next, err := paginate(items, params, "spool")
	if err != nil {
		writeReadError(w, err)
		return
	}
	resp := SpoolResponse{Accounts: page,
		PageMeta: s.pageMeta("spool", params.Limit, len(page), next)}
	writeJSON(w, http.StatusOK, resp)
}

// ---- DLQ ----

// DLQItem 是 GET /api/v1/dlq 的脱敏死信摘要（不包含原始 body）。
type DLQItem struct {
	Subscription string    `json:"subscription"`
	DeliveryID   string    `json:"delivery_id"`
	Type         string    `json:"type,omitempty"`
	Kind         string    `json:"kind"`
	Attempts     int       `json:"attempts"`
	Status       int       `json:"status,omitempty"`
	Reason       string    `json:"reason,omitempty"`
	BodyHash     string    `json:"body_hash,omitempty"`
	Time         time.Time `json:"time,omitzero"`
}

// DLQResponse 是 GET /api/v1/dlq 的响应。
type DLQResponse struct {
	PageMeta
	Enabled bool      `json:"enabled"`
	Records []DLQItem `json:"records"`
}

func (s *Server) handleDLQList(w http.ResponseWriter, r *http.Request) {
	params, err := parsePageParams(r, "dlq", "subscription", "kind", "type")
	if err != nil {
		writeReadError(w, err)
		return
	}
	subscription := params.Filters["subscription"]
	kind := params.Filters["kind"]
	recordType := params.Filters["type"]
	items := make([]DLQItem, 0)
	if s.cfg.DLQList != nil {
		records, listErr := s.cfg.DLQList(r.Context(), subscription)
		if listErr != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{Error: s.redactReadText(listErr.Error()), Code: "internal"})
			return
		}
		for _, rec := range records {
			if subscription != "" && rec.Subscription != subscription {
				continue
			}
			if kind != "" && rec.Kind != kind {
				continue
			}
			if recordType != "" && string(rec.Type) != recordType {
				continue
			}
			items = append(items, DLQItem{
				Subscription: s.redactReadText(rec.Subscription),
				DeliveryID:   s.redactReadText(rec.DeliveryID),
				Type:         string(rec.Type),
				Kind:         s.redactReadText(rec.Kind),
				Attempts:     rec.Attempts,
				Status:       rec.Status,
				Reason:       s.redactReadText(rec.Reason),
				BodyHash:     rec.BodyHash,
				Time:         rec.Time.UTC(),
			})
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Subscription != items[j].Subscription {
			return items[i].Subscription < items[j].Subscription
		}
		if !items[i].Time.Equal(items[j].Time) {
			return items[i].Time.Before(items[j].Time)
		}
		return items[i].DeliveryID < items[j].DeliveryID
	})
	page, next, err := paginate(items, params, "dlq")
	if err != nil {
		writeReadError(w, err)
		return
	}
	resp := DLQResponse{Enabled: s.cfg.DLQList != nil, Records: page,
		PageMeta: s.pageMeta("dlq", params.Limit, len(page), next)}
	writeJSON(w, http.StatusOK, resp)
}

// ---- egress ----

// EgressResponse 是 GET /api/v1/egress 的响应。
type EgressResponse struct {
	PageMeta
	Enabled       bool                       `json:"enabled"`
	Subscriptions []egress.SubscriptionStats `json:"subscriptions"`
}

func (s *Server) handleEgressList(w http.ResponseWriter, r *http.Request) {
	params, err := parsePageParams(r, "egress", "subscription")
	if err != nil {
		writeReadError(w, err)
		return
	}
	subscription := params.Filters["subscription"]
	items := make([]egress.SubscriptionStats, 0)
	if s.cfg.EgressStats != nil {
		for _, stat := range s.cfg.EgressStats() {
			if subscription != "" && stat.Name != subscription {
				continue
			}
			stat.Name = s.redactReadText(stat.Name)
			items = append(items, stat)
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	page, next, err := paginate(items, params, "egress")
	if err != nil {
		writeReadError(w, err)
		return
	}
	resp := EgressResponse{Enabled: s.cfg.EgressStats != nil, Subscriptions: page,
		PageMeta: s.pageMeta("egress", params.Limit, len(page), next)}
	writeJSON(w, http.StatusOK, resp)
}

// ---- media entries ----

// MediaEntryItem 是媒体缓存条目的安全元数据（不包含对象字节与来源 URL）。
type MediaEntryItem struct {
	Hash     string    `json:"hash"`
	Size     int64     `json:"size,omitempty"`
	MIME     string    `json:"mime,omitempty"`
	Name     string    `json:"name,omitempty"`
	Created  time.Time `json:"created,omitzero"`
	Accessed time.Time `json:"accessed,omitzero"`
	Expires  time.Time `json:"expires,omitzero"`
	Hits     uint64    `json:"hits,omitempty"`
}

// MediaEntriesResponse 是 GET /api/v1/media/entries 的响应。
type MediaEntriesResponse struct {
	PageMeta
	Enabled bool             `json:"enabled"`
	Entries []MediaEntryItem `json:"entries"`
}

func isHexPrefix(value string) bool {
	if len(value) > 64 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') {
			continue
		}
		return false
	}
	return true
}

func (s *Server) handleMediaEntries(w http.ResponseWriter, r *http.Request) {
	params, err := parsePageParams(r, "media.entries", "mime", "hash_prefix")
	if err != nil {
		writeReadError(w, err)
		return
	}
	mimeFilter := strings.ToLower(params.Filters["mime"])
	hashPrefix := strings.ToLower(params.Filters["hash_prefix"])
	if raw, ok := params.Filters["hash_prefix"]; ok && !isHexPrefix(strings.ToLower(raw)) {
		writeReadError(w, fmt.Errorf("%w: hash_prefix must be lowercase hex up to 64 chars", errInvalidQuery))
		return
	}
	var entries []media.Entry
	if s.cfg.MediaEntries != nil {
		entries = s.cfg.MediaEntries()
	}
	items := make([]MediaEntryItem, 0, len(entries))
	for _, entry := range entries {
		if mimeFilter != "" && !strings.EqualFold(entry.MIME, mimeFilter) {
			continue
		}
		if hashPrefix != "" && !strings.HasPrefix(strings.ToLower(entry.Hash), hashPrefix) {
			continue
		}
		items = append(items, MediaEntryItem{
			Hash:     entry.Hash,
			Size:     entry.Size,
			MIME:     s.redactReadText(entry.MIME),
			Name:     s.redactReadText(entry.Name),
			Created:  entry.Created.UTC(),
			Accessed: entry.Accessed.UTC(),
			Expires:  entry.Expires.UTC(),
			Hits:     entry.Hits,
		})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Hash < items[j].Hash })
	page, next, err := paginate(items, params, "media.entries")
	if err != nil {
		writeReadError(w, err)
		return
	}
	resp := MediaEntriesResponse{Enabled: s.cfg.MediaEntries != nil, Entries: page,
		PageMeta: s.pageMeta("media.entries", params.Limit, len(page), next)}
	writeJSON(w, http.StatusOK, resp)
}

// ---- identity ----

// IdentityUserItem 是身份图主体视图（仅关联关系，不含权限/警告数据）。
type IdentityUserItem struct {
	Tenant    string          `json:"tenant"`
	ID        string          `json:"id"`
	CreatedAt time.Time       `json:"created_at,omitzero"`
	Links     []identity.Link `json:"links"`
}

// IdentityResponse 是 GET /api/v1/identity 的响应。
type IdentityResponse struct {
	PageMeta
	Enabled bool               `json:"enabled"`
	Users   []IdentityUserItem `json:"users"`
}

func (s *Server) handleIdentityList(w http.ResponseWriter, r *http.Request) {
	params, err := parsePageParams(r, "identity", "tenant", "user", "platform", "account")
	if err != nil {
		writeReadError(w, err)
		return
	}
	enabled := s.cfg.IdentityEnabled != nil && s.cfg.IdentityEnabled()
	tenantFilter := params.Filters["tenant"]
	if tenantFilter != "" {
		if err := identity.ValidateTenant(tenantFilter); err != nil {
			writeReadError(w, fmt.Errorf("%w: tenant: %v", errInvalidQuery, err))
			return
		}
	}
	userFilter := params.Filters["user"]
	platformFilter := params.Filters["platform"]
	accountFilter := params.Filters["account"]
	tenants := make([]string, 0)
	if tenantFilter != "" {
		tenants = append(tenants, tenantFilter)
	} else if enabled {
		set := make(map[string]struct{})
		for _, st := range s.cfg.Accounts() {
			if err := identity.ValidateTenant(st.Account.Tenant); err == nil {
				set[st.Account.Tenant] = struct{}{}
			}
		}
		for tenant := range set {
			tenants = append(tenants, tenant)
		}
		sort.Strings(tenants)
	}
	items := make([]IdentityUserItem, 0)
	if enabled && s.cfg.IdentityList != nil {
		for _, tenant := range tenants {
			users, listErr := s.cfg.IdentityList(r.Context(), tenant)
			if listErr != nil {
				writeJSON(w, http.StatusInternalServerError, errorResponse{Error: s.redactReadText(listErr.Error()), Code: "internal"})
				return
			}
			for _, user := range users {
				if user.Tenant != "" && user.Tenant != tenant {
					continue
				}
				if userFilter != "" && user.ID != userFilter {
					continue
				}
				links := make([]identity.Link, 0, len(user.Links))
				match := platformFilter == "" && accountFilter == ""
				for _, link := range user.Links {
					if platformFilter != "" && link.Platform != platformFilter {
						continue
					}
					if accountFilter != "" && link.Account != accountFilter {
						continue
					}
					match = true
					links = append(links, identity.Link{
						Platform: s.redactReadText(link.Platform),
						Account:  s.redactReadText(link.Account),
						UID:      s.redactReadText(link.UID),
						LinkedAt: link.LinkedAt.UTC(),
						LinkedBy: s.redactReadText(link.LinkedBy),
					})
				}
				if !match {
					continue
				}
				items = append(items, IdentityUserItem{
					Tenant:    s.redactReadText(tenant),
					ID:        s.redactReadText(user.ID),
					CreatedAt: user.CreatedAt.UTC(),
					Links:     links,
				})
			}
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Tenant != items[j].Tenant {
			return items[i].Tenant < items[j].Tenant
		}
		return items[i].ID < items[j].ID
	})
	page, next, err := paginate(items, params, "identity")
	if err != nil {
		writeReadError(w, err)
		return
	}
	resp := IdentityResponse{Enabled: enabled, Users: page,
		PageMeta: s.pageMeta("identity", params.Limit, len(page), next)}
	writeJSON(w, http.StatusOK, resp)
}

// ---- placement ----

// PlacementResponse 是 GET /api/v1/placement 的响应。
type PlacementResponse struct {
	PageMeta
	Policy   runtime.PlacementPolicy        `json:"policy"`
	Watch    runtime.PlacementWatchStatus   `json:"watch"`
	Accounts []runtime.PlacementAccountView `json:"accounts"`
}

func (s *Server) handlePlacementList(w http.ResponseWriter, r *http.Request) {
	params, err := parsePageParams(r, "placement", "account", "allowed", "owned", "reason")
	if err != nil {
		writeReadError(w, err)
		return
	}
	accountFilter, hasAccount, err := validateAccountFilter(params.Filters)
	if err != nil {
		writeReadError(w, err)
		return
	}
	allowedFilter, hasAllowed, err := parseBoolFilter(params.Filters, "allowed")
	if err != nil {
		writeReadError(w, err)
		return
	}
	ownedFilter, hasOwned, err := parseBoolFilter(params.Filters, "owned")
	if err != nil {
		writeReadError(w, err)
		return
	}
	reasonFilter := params.Filters["reason"]

	var report runtime.PlacementReport
	if s.cfg.PlacementReport != nil {
		report = s.cfg.PlacementReport()
	} else {
		report = runtime.PlacementReport{SchemaVersion: 1}
		for _, st := range s.cfg.Accounts() {
			report.Accounts = append(report.Accounts, runtime.PlacementAccountView{
				Account: st.Account, Owned: st.Owned, Ready: st.Ready,
				Owner: st.Owner, Epoch: st.Epoch, DrainPhase: st.Drain.Phase,
				Allowed: st.Placement.Allowed, Reason: st.Placement.Reason, Labels: st.Placement.Labels,
			})
		}
	}
	filtered := make([]runtime.PlacementAccountView, 0, len(report.Accounts))
	for _, view := range report.Accounts {
		if hasAccount && view.Account != accountFilter {
			continue
		}
		if hasAllowed && view.Allowed != allowedFilter {
			continue
		}
		if hasOwned && view.Owned != ownedFilter {
			continue
		}
		if reasonFilter != "" && view.Reason != reasonFilter {
			continue
		}
		view.Owner = s.redactReadText(view.Owner)
		view.Reason = s.redactReadText(view.Reason)
		if view.Labels != nil {
			labels := make(map[string]string, len(view.Labels))
			for key, value := range view.Labels {
				labels[s.redactReadText(key)] = s.redactReadText(value)
			}
			view.Labels = labels
		}
		view.Watch.PendingReason = s.redactReadText(view.Watch.PendingReason)
		view.Watch.BlockedReason = s.redactReadText(view.Watch.BlockedReason)
		filtered = append(filtered, view)
	}
	sort.Slice(filtered, func(i, j int) bool { return filtered[i].Account.Key() < filtered[j].Account.Key() })
	page, next, err := paginate(filtered, params, "placement")
	if err != nil {
		writeReadError(w, err)
		return
	}
	report.Policy = s.redactPlacementPolicy(report.Policy)
	report.Watch.LastActions = s.redactPlacementActions(report.Watch.LastActions)
	resp := PlacementResponse{Policy: report.Policy, Watch: report.Watch, Accounts: page,
		PageMeta: s.pageMeta("placement", params.Limit, len(page), next)}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) redactPlacementActions(actions []runtime.PlacementAction) []runtime.PlacementAction {
	if len(actions) == 0 {
		return actions
	}
	out := make([]runtime.PlacementAction, len(actions))
	for i, action := range actions {
		action.Reason = s.redactReadText(action.Reason)
		action.Result = s.redactReadText(action.Result)
		action.Error = s.redactReadText(action.Error)
		out[i] = action
	}
	return out
}

func (s *Server) redactPlacementPolicy(policy runtime.PlacementPolicy) runtime.PlacementPolicy {
	if len(policy.NodeLabels) > 0 {
		labels := make(map[string]string, len(policy.NodeLabels))
		for key, value := range policy.NodeLabels {
			labels[s.redactReadText(key)] = s.redactReadText(value)
		}
		policy.NodeLabels = labels
	}
	if len(policy.AccountLabels) > 0 {
		accounts := make(map[string]map[string]string, len(policy.AccountLabels))
		for key, values := range policy.AccountLabels {
			labels := make(map[string]string, len(values))
			for k, v := range values {
				labels[s.redactReadText(k)] = s.redactReadText(v)
			}
			accounts[s.redactReadText(key)] = labels
		}
		policy.AccountLabels = accounts
	}
	redactSelectors := func(selectors []runtime.PlacementSelector) []runtime.PlacementSelector {
		out := make([]runtime.PlacementSelector, len(selectors))
		for i, selector := range selectors {
			selector.Tenants = s.redactReadStrings(selector.Tenants)
			selector.Platforms = s.redactReadStrings(selector.Platforms)
			selector.Accounts = s.redactReadStrings(selector.Accounts)
			if len(selector.MatchNodeLabels) > 0 {
				labels := make(map[string]string, len(selector.MatchNodeLabels))
				for k, v := range selector.MatchNodeLabels {
					labels[s.redactReadText(k)] = s.redactReadText(v)
				}
				selector.MatchNodeLabels = labels
			}
			if len(selector.MatchAccountLabels) > 0 {
				labels := make(map[string]string, len(selector.MatchAccountLabels))
				for k, v := range selector.MatchAccountLabels {
					labels[s.redactReadText(k)] = s.redactReadText(v)
				}
				selector.MatchAccountLabels = labels
			}
			out[i] = selector
		}
		return out
	}
	policy.Affinity = redactSelectors(policy.Affinity)
	policy.AntiAffinity = redactSelectors(policy.AntiAffinity)
	return policy
}

func (s *Server) redactReadStrings(values []string) []string {
	if len(values) == 0 {
		return values
	}
	out := make([]string, len(values))
	for i, value := range values {
		out[i] = s.redactReadText(value)
	}
	return out
}
