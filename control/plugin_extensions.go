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
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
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
	for _, secret := range s.redactionSecrets() {
		if secret != "" {
			set[secret] = struct{}{}
		}
	}
	for _, secret := range extra {
		if secret != "" {
			set[secret] = struct{}{}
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
	// 复用 #919 的原文/JSON 转义变体替换，确保响应、幂等记录与审计中的
	// 引号/反斜杠等转义形式同样被替换为 <redacted>（#920）。
	for _, secret := range secrets {
		for _, variant := range redactionVariants(secret) {
			if variant != "" {
				text = strings.ReplaceAll(text, variant, pluginRedacted)
			}
		}
	}
	text = connector.RedactString(text)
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

	for _, family := range families {
		secrets := uniqueSecrets(append(append([]string(nil), c.secrets...), family.Secrets...))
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
		raw, extSecrets := s.cfg.Extensions.HealthWithSecrets()
		secrets := s.pluginSecrets(extSecrets...)
		for _, entry := range raw {
			entry.Reason = truncatePluginText(redactPluginText(entry.Reason, secrets), plugin.MaxPluginHealthReasonBytes)
			entry.Secrets = nil
			entries = append(entries, entry)
		}
	}
	writeJSON(w, http.StatusOK, pluginHealthResponse{
		Node:        s.cfg.Node,
		GeneratedAt: s.now().UTC(),
		Plugins:     entries,
	})
}

// pluginHealthReadyError 在显式启用 PluginHealthAffectsReady 时汇总 unhealthy
// 插件；degraded 与未上报健康的插件不影响就绪。
func (s *Server) pluginHealthReadyError() error {
	if s.cfg.Extensions == nil {
		return nil
	}
	entries, extSecrets := s.cfg.Extensions.HealthWithSecrets()
	if len(entries) == 0 {
		return nil
	}
	secrets := s.pluginSecrets(extSecrets...)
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
	panicVal any
	panicked bool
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

func pluginRouteTimeout(route plugin.PluginAdminRoute) time.Duration {
	timeout := route.Timeout
	if timeout <= 0 {
		timeout = plugin.DefaultPluginAdminRouteTimeout
	}
	if timeout > plugin.MaxPluginAdminRouteTimeout {
		timeout = plugin.MaxPluginAdminRouteTimeout
	}
	return timeout
}

// pluginErrorRawResponse 构造与控制面 errorResponse 同形的原始错误响应。
func pluginErrorRawResponse(status int, code, message, requestID string) *rawMutationResponse {
	raw, err := jsonx.Marshal(errorResponse{Error: message, Code: code, RequestID: requestID})
	if err != nil {
		raw = []byte(`{"error":"encode"}`)
	}
	header := make(http.Header)
	header.Set("Content-Type", "application/json")
	return &rawMutationResponse{Status: status, Header: header, Body: raw}
}

// buildPluginRouteResponse 把插件 handler 的输出缓冲转换为经过头过滤与脱敏的
// 原始响应；GET 读路径和写 mutation 幂等记录共用同一份字节（#920）。
func buildPluginRouteResponse(buf *pluginRouteBuffer, secrets []string, requestID string) *rawMutationResponse {
	header := make(http.Header)
	for name, values := range buf.header {
		if !safePluginHeaderName(name) {
			continue
		}
		switch strings.ToLower(name) {
		case "content-length", "transfer-encoding", "connection", "keep-alive",
			"proxy-authenticate", "proxy-authorization", "te", "trailer", "upgrade",
			"x-request-id", "cache-control":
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
	return &rawMutationResponse{Status: status, Header: header, Body: []byte(body)}
}

// readPluginAdminBody 有界读取请求体并按现有语义克隆请求，避免插件 handler 读到
// 无界输入；失败时返回已经构建好的错误响应与审计错误（#920）。
func readPluginAdminBody(r *http.Request, secrets []string, requestID string) (*http.Request, *rawMutationResponse, error) {
	if r.Body == nil {
		return r, nil, nil
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, plugin.MaxPluginAdminRequestBodyBytes+1))
	_ = r.Body.Close()
	if err != nil {
		message := truncatePluginText(redactPluginText("read request body: "+err.Error(), secrets), 512)
		return nil, pluginErrorRawResponse(http.StatusBadRequest, "invalid", message, requestID), errors.New(message)
	}
	if len(body) > plugin.MaxPluginAdminRequestBodyBytes {
		message := fmt.Sprintf("request body exceeds %d bytes", plugin.MaxPluginAdminRequestBodyBytes)
		return nil, pluginErrorRawResponse(http.StatusRequestEntityTooLarge, "request_too_large", message, requestID), errors.New(message)
	}
	cloned := r.Clone(r.Context())
	cloned.Body = io.NopCloser(bytes.NewReader(body))
	cloned.ContentLength = int64(len(body))
	return cloned, nil, nil
}

func pluginRouteCanceledResponse(parentCtx context.Context, timeout time.Duration, requestID string) (*rawMutationResponse, error) {
	status := http.StatusGatewayTimeout
	message := fmt.Sprintf("plugin admin route timed out after %s", timeout)
	cause := context.DeadlineExceeded
	if parentCtx.Err() != nil {
		status = http.StatusRequestTimeout
		message = "plugin admin route canceled"
		cause = context.Canceled
	}
	return pluginErrorRawResponse(status, "timeout", message, requestID), fmt.Errorf("%s: %w", message, cause)
}

// dispatchPluginAdminRoute 在独立 goroutine 中调用插件 handler，隔离超时与 panic。
func dispatchPluginAdminRoute(ctx, parentCtx context.Context, req *http.Request, route plugin.PluginAdminRoute, timeout time.Duration, secrets []string, requestID string) (*rawMutationResponse, error) {
	if ctx.Err() != nil {
		return pluginRouteCanceledResponse(parentCtx, timeout, requestID)
	}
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
			return pluginErrorRawResponse(http.StatusInternalServerError, "plugin_panic", message, requestID), errors.New(message)
		case res.overflow:
			message := fmt.Sprintf("plugin admin route response exceeds %d bytes", plugin.MaxPluginAdminResponseBytes)
			return pluginErrorRawResponse(http.StatusBadGateway, "plugin_response_too_large", message, requestID), errors.New(message)
		default:
			return buildPluginRouteResponse(buf, secrets, requestID), nil
		}
	case <-ctx.Done():
		return pluginRouteCanceledResponse(parentCtx, timeout, requestID)
	}
}

func writePluginRawResponse(w http.ResponseWriter, resp *rawMutationResponse, requestID string) {
	if resp == nil {
		resp = pluginErrorRawResponse(http.StatusInternalServerError, "internal", "plugin admin response missing", requestID)
	}
	for name, values := range resp.Header {
		if !safePluginHeaderName(name) {
			continue
		}
		w.Header()[name] = append([]string(nil), values...)
	}
	w.Header().Set(HeaderRequestID, requestID)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(resp.Status)
	if len(resp.Body) > 0 {
		_, _ = w.Write(resp.Body)
	}
}

// handlePluginAdminRoute 动态分派插件注册的 admin 路由（#426）。
//
// 鉴权沿用 admin auth 中间件注入的 Actor；路由声明的 RequiredRole 在此再次
// 校验（viewer < operator < owner）。读方法保持原读路径；非读方法统一进入
// handleMutation，获得相同幂等/审计/脱敏语义（#920）。
func (s *Server) handlePluginAdminRoute(w http.ResponseWriter, r *http.Request) {
	// HTTP 方法名按规范大写处理，与 ExtensionRegistry.LookupAdminRoute 和
	// 指纹计算保持一致（#920 方法大小写边界）。
	method := strings.ToUpper(strings.TrimSpace(r.Method))
	if method != r.Method {
		cloned := r.Clone(r.Context())
		cloned.Method = method
		r = cloned
	}
	if isReadMethod(method) {
		s.handlePluginAdminReadRoute(w, r)
		return
	}
	s.handlePluginAdminWriteRoute(w, r)
}

func (s *Server) handlePluginAdminReadRoute(w http.ResponseWriter, r *http.Request) {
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
	prepared, bodyResp, _ := readPluginAdminBody(r, secrets, requestID)
	if bodyResp != nil {
		writePluginRawResponse(w, bodyResp, requestID)
		return
	}
	timeout := pluginRouteTimeout(route)
	ctx, cancel := context.WithTimeout(prepared.Context(), timeout)
	defer cancel()
	req := prepared.WithContext(ctx)
	resp, _ := dispatchPluginAdminRoute(ctx, r.Context(), req, route, timeout, secrets, requestID)
	writePluginRawResponse(w, resp, requestID)
}

func (s *Server) handlePluginAdminWriteRoute(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Extensions == nil {
		requestID := s.requestID(r)
		w.Header().Set(HeaderRequestID, requestID)
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "not found", Code: "not_found", RequestID: requestID})
		return
	}
	route, ok := s.cfg.Extensions.LookupAdminRoute(r.Method, r.URL.Path)
	if !ok {
		requestID := s.requestID(r)
		w.Header().Set(HeaderRequestID, requestID)
		w.Header().Set("Cache-Control", "no-store")
		actor, hasActor := ActorFromContext(r.Context())
		actorName := "unknown"
		var role Role
		if hasActor {
			actorName = actor.Name
			role = actor.Role
		}
		s.audit(AuditEvent{
			Action: "plugin.route", Target: r.Method + " " + r.URL.Path,
			Actor: actorName, Role: role, RemoteAddr: r.RemoteAddr,
			RequestID: requestID, Result: AuditResultFailure, Status: http.StatusNotFound,
			Error: "plugin admin route not found",
		})
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "not found", Code: "not_found", RequestID: requestID})
		return
	}
	action := "plugin.route." + route.Plugin
	target := route.Method + " " + route.Path
	actor, hasActor := ActorFromContext(r.Context())
	if !hasActor {
		requestID := s.requestID(r)
		w.Header().Set(HeaderRequestID, requestID)
		w.Header().Set("Cache-Control", "no-store")
		s.audit(AuditEvent{
			Action: action, Target: target, Actor: "unknown", RemoteAddr: r.RemoteAddr,
			RequestID: requestID, Result: AuditResultUnauthorized, Status: http.StatusUnauthorized,
			Error: "unauthorized",
		})
		writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "unauthorized", Code: "unauthorized", RequestID: requestID})
		return
	}
	required := Role(route.RequiredRole)
	if !required.Valid() {
		requestID := s.requestID(r)
		w.Header().Set(HeaderRequestID, requestID)
		w.Header().Set("Cache-Control", "no-store")
		s.audit(AuditEvent{
			Action: action, Target: target, Actor: actor.Name, Role: actor.Role,
			RemoteAddr: r.RemoteAddr, RequestID: requestID, Result: AuditResultFailure,
			Status: http.StatusInternalServerError, Error: "plugin admin route has invalid required role",
		})
		writeJSON(w, http.StatusInternalServerError, errorResponse{
			Error: "plugin admin route has invalid required role", Code: "internal", RequestID: requestID,
		})
		return
	}
	timeout := pluginRouteTimeout(route)
	secrets := s.pluginSecrets(route.Secrets...)
	s.handleMutation(w, r, mutation{
		Action:        action,
		Target:        target,
		Required:      required,
		Timeout:       timeout,
		RedactSecrets: route.Secrets,
		Run: func(ctx context.Context, req *http.Request, _ Actor, requestID string) (int, any, error) {
			if ctx.Err() != nil {
				resp, err := pluginRouteCanceledResponse(req.Context(), timeout, requestID)
				return resp.Status, resp, err
			}
			prepared, bodyResp, bodyErr := readPluginAdminBody(req, secrets, requestID)
			if bodyResp != nil {
				return bodyResp.Status, bodyResp, bodyErr
			}
			handlerReq := prepared.WithContext(ctx)
			resp, err := dispatchPluginAdminRoute(ctx, req.Context(), handlerReq, route, timeout, secrets, requestID)
			return resp.Status, resp, err
		},
	})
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
