package control

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/KomeiDiSanXian/remilia/v2/connector"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

const pluginRedacted = "<redacted>"

var (
	// 与 doctor 相同的通用凭据形态兜底脱敏；配置/token 明文另行整体替换。
	pluginSecretQuery = regexp.MustCompile(`(?i)(access_token|refresh_token|id_token|token|secret|password|passwd|api_key|apikey)=([^&\s"'<>]+)`)
	pluginTelegramBot = regexp.MustCompile(`bot[0-9]+:[A-Za-z0-9_-]{10,}`)
)

func tokenSecretValues(tokens []TokenRule) []string {
	out := make([]string, 0, len(tokens))
	for _, rule := range tokens {
		if rule.Token != "" {
			out = append(out, rule.Token)
		}
	}
	sort.Strings(out)
	return out
}

// pluginSecrets 汇总当前 admin token 与插件配置中的敏感值，用于插件输出脱敏。
func (s *Server) pluginSecrets(extra ...string) []string {
	set := make(map[string]struct{})
	for _, rule := range s.tokens {
		if rule.Token != "" {
			set[rule.Token] = struct{}{}
		}
	}
	for _, secret := range extra {
		if secret != "" {
			set[secret] = struct{}{}
		}
	}
	if s.cfg.Extensions != nil {
		for _, secret := range s.cfg.Extensions.Secrets() {
			if secret != "" {
				set[secret] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(set))
	for secret := range set {
		out = append(out, secret)
	}
	sort.Strings(out)
	return out
}

func redactPluginText(text string, secrets []string) string {
	if text == "" {
		return text
	}
	text = connector.RedactString(text, secrets...)
	text = pluginSecretQuery.ReplaceAllString(text, "$1="+pluginRedacted)
	text = pluginTelegramBot.ReplaceAllString(text, "bot"+pluginRedacted)
	return text
}

func truncatePluginText(text string, maxBytes int) string {
	if maxBytes <= 0 || len(text) <= maxBytes {
		return text
	}
	cut := maxBytes
	for cut > 0 && !utf8.ValidString(text[:cut]) {
		cut--
	}
	return text[:cut]
}

// pluginMetricsCollector 在每次 scrape 时读取当前生效的插件指标族（#426）。
//
// 它是 unchecked collector（Describe 为空），因为指标族集合随插件生命周期
// 动态变化。跨实例同名指标要求 schema 一致（由 ExtensionRegistry 发布时校验），
// 这里按 node/plugin/scope/account 隐式标签区分实例并合并输出。
type pluginMetricsCollector struct {
	node     string
	registry *plugin.ExtensionRegistry
	secrets  []string
	timeout  time.Duration
}

func newPluginMetricsCollector(node string, registry *plugin.ExtensionRegistry, secrets []string, timeout time.Duration) *pluginMetricsCollector {
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	return &pluginMetricsCollector{
		node:     node,
		registry: registry,
		secrets:  append([]string(nil), secrets...),
		timeout:  timeout,
	}
}

// Describe 实现 prometheus.Collector（unchecked：动态指标族集合）。
func (c *pluginMetricsCollector) Describe(chan<- *prometheus.Desc) {}

// Collect 实现 prometheus.Collector。
func (c *pluginMetricsCollector) Collect(ch chan<- prometheus.Metric) {
	if c == nil || c.registry == nil {
		return
	}
	families := c.registry.PluginMetrics()
	if len(families) == 0 {
		return
	}
	secrets := append([]string(nil), c.secrets...)
	secrets = append(secrets, c.registry.Secrets()...)
	secrets = uniqueSecrets(secrets)

	for _, family := range families {
		labelNames := pluginMetricLabelNames(family.Labels)
		help := redactPluginText(family.Help, secrets)
		desc := prometheus.NewDesc(family.Name, help, labelNames, nil)
		valueType := prometheus.GaugeValue
		if family.Type == plugin.MetricCounter {
			valueType = prometheus.CounterValue
		}
		samples, ok := collectPluginMetric(family, c.timeout)
		if !ok {
			continue
		}
		type renderedSample struct {
			key    string
			labels []string
			value  float64
		}
		rendered := make([]renderedSample, 0, len(samples))
		for _, sample := range samples {
			labels, valid := renderPluginMetricLabels(family, sample, c.node, secrets)
			if !valid {
				continue
			}
			rendered = append(rendered, renderedSample{
				key:    strings.Join(labels, "\x00"),
				labels: labels,
				value:  sample.Value,
			})
		}
		sort.Slice(rendered, func(i, j int) bool {
			if rendered[i].key != rendered[j].key {
				return rendered[i].key < rendered[j].key
			}
			return math.Float64bits(rendered[i].value) < math.Float64bits(rendered[j].value)
		})
		if len(rendered) > plugin.MaxPluginMetricSamples {
			rendered = rendered[:plugin.MaxPluginMetricSamples]
		}
		lastKey := ""
		for i, sample := range rendered {
			if i > 0 && sample.key == lastKey {
				continue
			}
			lastKey = sample.key
			metric, err := prometheus.NewConstMetric(desc, valueType, sample.value, sample.labels...)
			if err != nil {
				continue
			}
			ch <- metric
		}
	}
}

func uniqueSecrets(values []string) []string {
	set := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, ok := set[value]; ok {
			continue
		}
		set[value] = struct{}{}
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

// collectPluginMetric 在超时与 panic 隔离下调用插件采集回调。
func collectPluginMetric(family plugin.PluginMetricFamily, timeout time.Duration) ([]plugin.MetricSample, bool) {
	if family.Collect == nil {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	type result struct {
		samples  []plugin.MetricSample
		err      error
		panicked bool
	}
	ch := make(chan result, 1)
	go func() {
		var res result
		defer func() {
			if r := recover(); r != nil {
				res = result{panicked: true}
			}
			ch <- res
		}()
		res.samples, res.err = family.Collect(ctx)
	}()
	select {
	case res := <-ch:
		if res.panicked || res.err != nil {
			return nil, false
		}
		return res.samples, true
	case <-ctx.Done():
		return nil, false
	}
}

func pluginMetricLabelNames(declared []string) []string {
	names := make([]string, 0, len(declared)+4)
	names = append(names, "account", "node", "plugin", "scope")
	names = append(names, declared...)
	sort.Strings(names)
	return names
}

func renderPluginMetricLabels(family plugin.PluginMetricFamily, sample plugin.MetricSample, node string, secrets []string) ([]string, bool) {
	declared := make(map[string]bool, len(family.Labels))
	for _, label := range family.Labels {
		declared[label] = true
	}
	values := make(map[string]string, len(family.Labels)+4)
	for label, value := range sample.Labels {
		if !declared[label] {
			return nil, false
		}
		values[label] = value
	}
	values["account"] = family.Account
	values["node"] = node
	values["plugin"] = family.Plugin
	values["scope"] = string(family.Scope)

	names := pluginMetricLabelNames(family.Labels)
	out := make([]string, len(names))
	for i, name := range names {
		value := redactPluginText(values[name], secrets)
		out[i] = truncatePluginText(value, plugin.MaxPluginMetricLabelValueBytes)
	}
	return out, true
}

type pluginHealthResponse struct {
	Node        string                `json:"node"`
	GeneratedAt time.Time             `json:"generated_at"`
	Plugins     []plugin.PluginHealth `json:"plugins"`
}

// handlePluginHealth 暴露各插件实例的结构化健康状态（#426）。
func (s *Server) handlePluginHealth(w http.ResponseWriter, r *http.Request) {
	requestID := s.requestID(r)
	w.Header().Set(HeaderRequestID, requestID)
	w.Header().Set("Cache-Control", "no-store")
	entries := []plugin.PluginHealth{}
	if s.cfg.Extensions != nil {
		secrets := s.pluginSecrets()
		for _, entry := range s.cfg.Extensions.Health() {
			entry.Reason = truncatePluginText(redactPluginText(entry.Reason, secrets), plugin.MaxPluginHealthReasonBytes)
			entry.Secrets = nil
			entries = append(entries, entry)
		}
	}
	writeJSON(w, http.StatusOK, pluginHealthResponse{
		Node:        s.cfg.Node,
		GeneratedAt: time.Now().UTC(),
		Plugins:     entries,
	})
}

// pluginHealthReadyError 在显式启用 PluginHealthAffectsReady 时汇总 unhealthy
// 插件；degraded 与未上报健康的插件不影响就绪。
func (s *Server) pluginHealthReadyError() error {
	if s.cfg.Extensions == nil {
		return nil
	}
	entries := s.cfg.Extensions.Health()
	if len(entries) == 0 {
		return nil
	}
	secrets := s.pluginSecrets()
	var unhealthy []string
	for _, entry := range entries {
		if entry.State != plugin.HealthUnhealthy {
			continue
		}
		label := entry.Plugin
		if entry.Account != "" {
			label += "[" + entry.Account + "]"
		}
		reason := truncatePluginText(redactPluginText(entry.Reason, secrets), plugin.MaxPluginHealthReasonBytes)
		if strings.TrimSpace(reason) == "" {
			reason = "no reason provided"
		}
		unhealthy = append(unhealthy, fmt.Sprintf("plugin %q is unhealthy: %s", label, reason))
	}
	if len(unhealthy) == 0 {
		return nil
	}
	const maxListed = 5
	if len(unhealthy) > maxListed {
		extra := len(unhealthy) - maxListed
		unhealthy = append(unhealthy[:maxListed], fmt.Sprintf("(+%d more unhealthy plugins)", extra))
	}
	return errors.New(truncatePluginText("plugin health not ready: "+strings.Join(unhealthy, "; "), 2048))
}

type pluginRouteResult struct {
	panicked bool
	panicVal any
	overflow bool
}

type pluginRouteBuffer struct {
	header   http.Header
	status   int
	body     bytes.Buffer
	limit    int
	overflow bool
}

func newPluginRouteBuffer(limit int) *pluginRouteBuffer {
	return &pluginRouteBuffer{header: make(http.Header), limit: limit}
}

func (b *pluginRouteBuffer) Header() http.Header { return b.header }

func (b *pluginRouteBuffer) WriteHeader(code int) {
	if b.status != 0 {
		return
	}
	if code < 100 || code > 999 {
		code = http.StatusInternalServerError
	}
	b.status = code
}

func (b *pluginRouteBuffer) Write(p []byte) (int, error) {
	if b.status == 0 {
		b.status = http.StatusOK
	}
	remaining := b.limit - b.body.Len()
	if remaining <= 0 {
		b.overflow = true
		return len(p), nil
	}
	if len(p) > remaining {
		_, _ = b.body.Write(p[:remaining])
		b.overflow = true
		return len(p), nil
	}
	_, _ = b.body.Write(p)
	return len(p), nil
}

// handlePluginAdminRoute 动态分派插件注册的 admin 路由（#426）。
//
// 鉴权沿用 admin auth 中间件注入的 Actor；路由声明的 RequiredRole 在此再次
// 校验（viewer < operator < owner）。写方法仍受中间件 operator 下限保护。
func (s *Server) handlePluginAdminRoute(w http.ResponseWriter, r *http.Request) {
	requestID := s.requestID(r)
	w.Header().Set(HeaderRequestID, requestID)
	w.Header().Set("Cache-Control", "no-store")
	if s.cfg.Extensions == nil {
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "not found", Code: "not_found", RequestID: requestID})
		return
	}
	route, ok := s.cfg.Extensions.LookupAdminRoute(r.Method, r.URL.Path)
	if !ok {
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "not found", Code: "not_found", RequestID: requestID})
		return
	}
	actor, ok := ActorFromContext(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "unauthorized", Code: "unauthorized", RequestID: requestID})
		return
	}
	required := Role(route.RequiredRole)
	if !required.Valid() {
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "plugin admin route has invalid required role", Code: "internal", RequestID: requestID})
		return
	}
	if !actor.Role.Allows(required) {
		s.audit(AuditEvent{
			Action: "plugin.route." + route.Plugin, Target: route.Method + " " + route.Path,
			Actor: actor.Name, Role: actor.Role, RemoteAddr: r.RemoteAddr,
			RequestID: requestID, Result: AuditResultDenied, Status: http.StatusForbidden,
			Error: fmt.Sprintf("role %s requires %s", actor.Role, required),
		})
		writeJSON(w, http.StatusForbidden, errorResponse{
			Error: "forbidden", Code: "forbidden", Role: actor.Role,
			RequiredRole: required, RequestID: requestID,
		})
		return
	}
	secrets := s.pluginSecrets(route.Secrets...)

	// 有界读取请求体，避免插件 handler 读到无界输入。
	if r.Body != nil {
		body, err := io.ReadAll(io.LimitReader(r.Body, plugin.MaxPluginAdminRequestBodyBytes+1))
		_ = r.Body.Close()
		if err != nil {
			writeJSON(w, http.StatusBadRequest, errorResponse{
				Error: truncatePluginText(redactPluginText("read request body: "+err.Error(), secrets), 512),
				Code:  "invalid", RequestID: requestID,
			})
			return
		}
		if len(body) > plugin.MaxPluginAdminRequestBodyBytes {
			writeJSON(w, http.StatusRequestEntityTooLarge, errorResponse{
				Error: fmt.Sprintf("request body exceeds %d bytes", plugin.MaxPluginAdminRequestBodyBytes),
				Code:  "request_too_large", RequestID: requestID,
			})
			return
		}
		cloned := r.Clone(r.Context())
		cloned.Body = io.NopCloser(bytes.NewReader(body))
		cloned.ContentLength = int64(len(body))
		r = cloned
	}

	timeout := route.Timeout
	if timeout <= 0 {
		timeout = plugin.DefaultPluginAdminRouteTimeout
	}
	if timeout > plugin.MaxPluginAdminRouteTimeout {
		timeout = plugin.MaxPluginAdminRouteTimeout
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	req := r.WithContext(ctx)

	buf := newPluginRouteBuffer(plugin.MaxPluginAdminResponseBytes)
	resCh := make(chan pluginRouteResult, 1)
	go func() {
		var res pluginRouteResult
		defer func() {
			if recovered := recover(); recovered != nil {
				res.panicked = true
				res.panicVal = recovered
			}
			res.overflow = buf.overflow
			resCh <- res
		}()
		route.Handler(buf, req)
	}()

	select {
	case res := <-resCh:
		switch {
		case res.panicked:
			message := truncatePluginText(redactPluginText(fmt.Sprintf("plugin admin route panicked: %v", res.panicVal), secrets), 1024)
			writeJSON(w, http.StatusInternalServerError, errorResponse{
				Error: message, Code: "plugin_panic", RequestID: requestID,
			})
		case res.overflow:
			writeJSON(w, http.StatusBadGateway, errorResponse{
				Error: fmt.Sprintf("plugin admin route response exceeds %d bytes", plugin.MaxPluginAdminResponseBytes),
				Code:  "plugin_response_too_large", RequestID: requestID,
			})
		default:
			writeBufferedPluginResponse(w, buf, secrets, requestID)
		}
	case <-ctx.Done():
		status := http.StatusGatewayTimeout
		message := fmt.Sprintf("plugin admin route timed out after %s", timeout)
		if r.Context().Err() != nil {
			status = http.StatusRequestTimeout
			message = "plugin admin route canceled"
		}
		writeJSON(w, status, errorResponse{Error: message, Code: "timeout", RequestID: requestID})
	}
}

func writeBufferedPluginResponse(w http.ResponseWriter, buf *pluginRouteBuffer, secrets []string, requestID string) {
	header := w.Header()
	for name, values := range buf.header {
		if !safePluginHeaderName(name) {
			continue
		}
		switch strings.ToLower(name) {
		case "content-length", "transfer-encoding", "connection", "keep-alive",
			"proxy-authenticate", "proxy-authorization", "te", "trailer", "upgrade":
			continue
		}
		cleaned := make([]string, 0, len(values))
		for _, value := range values {
			value = redactPluginText(value, secrets)
			value = strings.ReplaceAll(value, "\r", "")
			value = strings.ReplaceAll(value, "\n", "")
			cleaned = append(cleaned, value)
		}
		header[name] = cleaned
	}
	status := buf.status
	if status == 0 {
		status = http.StatusOK
	}
	body := redactPluginText(buf.body.String(), secrets)
	if status == http.StatusNoContent || status == http.StatusNotModified {
		body = ""
	}
	if body != "" && header.Get("Content-Type") == "" {
		header.Set("Content-Type", http.DetectContentType([]byte(body)))
	}
	header.Set(HeaderRequestID, requestID)
	header.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func safePluginHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		}
		return false
	}
	return true
}
