package wasm

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/tetratelabs/wazero/api"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// 宿主函数结果状态码（打包在返回值高 32 位；低 32 位为写入 out 缓冲的字节数）。
const (
	HostStatusOK uint32 = iota
	HostStatusInvalid
	HostStatusDenied
	HostStatusLimit
	HostStatusNotFound
	HostStatusConflict
	HostStatusCanceled
	HostStatusUnavailable
	HostStatusInternal
	HostStatusTimeout
)

// HostErrorCode 是宿主调用错误的结构化代码（用于 guest JSON 与 Go 错误分类）。
type HostErrorCode string

const (
	HostErrCapabilityDenied HostErrorCode = "capability_denied"
	HostErrInvalidArgument  HostErrorCode = "invalid_argument"
	HostErrLimitExceeded    HostErrorCode = "limit_exceeded"
	HostErrNotFound         HostErrorCode = "not_found"
	HostErrConflict         HostErrorCode = "conflict"
	HostErrCanceled         HostErrorCode = "canceled"
	HostErrTimeout          HostErrorCode = "timeout"
	HostErrUnavailable      HostErrorCode = "unavailable"
	HostErrDenied           HostErrorCode = "denied"
	HostErrState            HostErrorCode = "state_error"
	HostErrInternal         HostErrorCode = "internal"
)

// HostError 是宿主函数返回给 guest 的结构化错误，也可作为 Go 错误分类。
type HostError struct {
	Code       HostErrorCode     `json:"code"`
	Capability plugin.Capability `json:"capability,omitempty"`
	Message    string            `json:"message"`
	// cause 是可选的内部 Go 错误分类（不编入 guest JSON），用于 errors.Is 细分。
	cause error
}

// Error 实现 error。
func (e *HostError) Error() string {
	if e == nil {
		return "wasm host: <nil>"
	}
	if e.Capability != "" {
		return fmt.Sprintf("wasm host %s (%s): %s", e.Capability, e.Code, e.Message)
	}
	return fmt.Sprintf("wasm host %s: %s", e.Code, e.Message)
}

// Unwrap 将结构化错误映射到公开 sentinel，便于 errors.Is 分类。
func (e *HostError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.cause != nil {
		return e.cause
	}
	switch e.Code {
	case HostErrCapabilityDenied:
		return ErrCapabilityDenied
	case HostErrInvalidArgument:
		return ErrHostRequest
	case HostErrLimitExceeded:
		return ErrLimitExceeded
	case HostErrNotFound:
		return ErrNotFound
	case HostErrConflict:
		return ErrConflict
	case HostErrCanceled:
		return context.Canceled
	case HostErrTimeout:
		return ErrHostTimeout
	case HostErrUnavailable:
		return ErrUnavailable
	case HostErrDenied:
		return ErrHostDenied
	default:
		return ErrHostCall
	}
}

type hostResponse struct {
	OK     bool       `json:"ok"`
	Result any        `json:"result,omitempty"`
	Error  *HostError `json:"error,omitempty"`
}

// HostCall 描述一次 guest 调用 remilia_host 函数的观察记录（#425/#915）。
//
// 能力函数记录脱敏后的 Request/Response JSON、状态码与结构化错误；host_log
// 记录 Level 与脱敏后的日志文本（Request）；host_now 记录 Unix 毫秒（Response）。
// 所有已配置 secret（HTTP secrets、ConfigSchema secret、敏感配置键值）及其
// JSON 转义形态都会在交给观察者前替换为 [REDACTED]。
type HostCall struct {
	Function   string            `json:"function"`
	Capability plugin.Capability `json:"capability,omitempty"`
	Request    string            `json:"request,omitempty"`
	Response   string            `json:"response,omitempty"`
	Status     uint32            `json:"status,omitempty"`
	OK         bool              `json:"ok,omitempty"`
	ErrorCode  HostErrorCode     `json:"error_code,omitempty"`
	Error      string            `json:"error,omitempty"`
	Level      int32             `json:"level,omitempty"`
}

func hostFunctionForCapability(capability plugin.Capability) string {
	switch capability {
	case plugin.CapabilityState:
		return HostState
	case plugin.CapabilityConfig:
		return HostConfig
	case plugin.CapabilityScheduler:
		return HostScheduler
	case plugin.CapabilityAudit:
		return HostAudit
	case plugin.CapabilityHTTP:
		return HostHTTP
	case plugin.CapabilityMedia:
		return HostMedia
	case plugin.CapabilityI18N:
		return HostI18N
	default:
		return ""
	}
}

func (p *Plugin) notifyHostCall(call HostCall) {
	if p == nil || p.hostCallObserver == nil {
		return
	}
	p.hostCallObserver(call)
}

func hostStatusForError(code HostErrorCode) uint32 {
	switch code {
	case HostErrCapabilityDenied, HostErrDenied:
		return HostStatusDenied
	case HostErrInvalidArgument:
		return HostStatusInvalid
	case HostErrLimitExceeded:
		return HostStatusLimit
	case HostErrNotFound:
		return HostStatusNotFound
	case HostErrConflict:
		return HostStatusConflict
	case HostErrCanceled:
		return HostStatusCanceled
	case HostErrTimeout:
		return HostStatusTimeout
	case HostErrUnavailable:
		return HostStatusUnavailable
	default:
		return HostStatusInternal
	}
}

func packHostResult(status uint32, length uint32) uint64 {
	return uint64(status)<<32 | uint64(length)
}

const (
	capabilityCount = 7
	// maxHostMessageBytes 是宿主错误/日志消息的最大字节数。
	maxHostMessageBytes = 512
	// maxHostLogBytes 是 guest 经 host_log 提交的日志最大字节数。
	maxHostLogBytes = 4096
)

type pluginStats struct {
	calls            atomic.Uint64
	hostCalls        atomic.Uint64
	capabilityDenied atomic.Uint64
	timeouts         atomic.Uint64
	traps            atomic.Uint64
	limitBreaches    atomic.Uint64
	malformed        atomic.Uint64
	httpRequests     atomic.Uint64
	httpDenied       atomic.Uint64
	timerFires       atomic.Uint64
	deniedByCap      [capabilityCount]atomic.Uint64
}

// Stats 是 WASM 插件的进程内统计快照（用于指标与测试）。
type Stats struct {
	Calls              uint64            `json:"calls"`
	HostCalls          uint64            `json:"host_calls"`
	CapabilityDenied   uint64            `json:"capability_denied"`
	Timeouts           uint64            `json:"timeouts"`
	Traps              uint64            `json:"traps"`
	LimitBreaches      uint64            `json:"limit_breaches"`
	Malformed          uint64            `json:"malformed"`
	HTTPRequests       uint64            `json:"http_requests"`
	HTTPDenied         uint64            `json:"http_denied"`
	TimerFires         uint64            `json:"timer_fires"`
	DeniedByCapability map[string]uint64 `json:"denied_by_capability,omitempty"`
}

func capabilityIndex(capability plugin.Capability) int {
	switch capability {
	case plugin.CapabilityState:
		return 0
	case plugin.CapabilityConfig:
		return 1
	case plugin.CapabilityScheduler:
		return 2
	case plugin.CapabilityAudit:
		return 3
	case plugin.CapabilityHTTP:
		return 4
	case plugin.CapabilityMedia:
		return 5
	case plugin.CapabilityI18N:
		return 6
	default:
		return -1
	}
}

// Stats 返回当前实例计数快照。
func (p *Plugin) Stats() Stats {
	if p == nil {
		return Stats{}
	}
	s := Stats{
		Calls:            p.stats.calls.Load(),
		HostCalls:        p.stats.hostCalls.Load(),
		CapabilityDenied: p.stats.capabilityDenied.Load(),
		Timeouts:         p.stats.timeouts.Load(),
		Traps:            p.stats.traps.Load(),
		LimitBreaches:    p.stats.limitBreaches.Load(),
		Malformed:        p.stats.malformed.Load(),
		HTTPRequests:     p.stats.httpRequests.Load(),
		HTTPDenied:       p.stats.httpDenied.Load(),
		TimerFires:       p.stats.timerFires.Load(),
	}
	for _, capability := range plugin.AllCapabilities() {
		idx := capabilityIndex(capability)
		if idx < 0 {
			continue
		}
		if n := p.stats.deniedByCap[idx].Load(); n > 0 {
			if s.DeniedByCapability == nil {
				s.DeniedByCapability = make(map[string]uint64)
			}
			s.DeniedByCapability[string(capability)] = n
		}
	}
	return s
}

// Capabilities 返回 Manifest 中声明的能力副本。
func (p *Plugin) Capabilities() []plugin.Capability {
	if p == nil {
		return nil
	}
	return append([]plugin.Capability(nil), p.manifest.Capabilities...)
}

func (p *Plugin) hasCapability(capability plugin.Capability) bool {
	if p == nil {
		return false
	}
	return p.manifest.HasCapability(capability)
}

// hostCall 是七个能力宿主函数共用的协议层：校验内存边界、能力授予、
// 请求大小/响应大小限制，并把结构化结果写回 guest out 缓冲。
func (p *Plugin) hostCall(
	ctx context.Context,
	m api.Module,
	capability plugin.Capability,
	reqPtr, reqLen, outPtr, outCap uint32,
	handler func(context.Context, []byte) (any, *HostError),
) (packed uint64) {
	p.stats.hostCalls.Add(1)
	record := (*HostCall)(nil)
	if p.hostCallObserver != nil {
		record = &HostCall{Function: hostFunctionForCapability(capability), Capability: capability}
		defer func() {
			if record != nil {
				record.Status = uint32(packed >> 32)
				record.Request = p.redactJSONString(record.Request)
				record.Response = p.redactJSONString(record.Response)
				record.Error = p.redactString(record.Error)
				p.notifyHostCall(*record)
			}
		}()
	}
	if m == nil || m.Memory() == nil {
		if record != nil {
			record.ErrorCode = HostErrInternal
			record.Error = "guest memory is unavailable"
		}
		return packHostResult(HostStatusInternal, 0)
	}
	mem := m.Memory()
	if outCap == 0 || uint64(outPtr)+uint64(outCap) > uint64(mem.Size()) {
		if record != nil {
			record.ErrorCode = HostErrInvalidArgument
			record.Error = "guest output buffer is out of bounds"
		}
		return packHostResult(HostStatusInvalid, 0)
	}
	if uint64(reqPtr)+uint64(reqLen) > uint64(mem.Size()) {
		return p.writeHostResponse(m, outPtr, outCap, hostResponse{
			OK:    false,
			Error: p.hostError(HostErrInvalidArgument, "", "request memory range is out of bounds"),
		}, HostStatusInvalid, record)
	}
	if reqLen > p.maxHostRequestBytes() {
		herr := p.hostError(HostErrLimitExceeded, capability, fmt.Sprintf("host request %d bytes exceeds limit %d", reqLen, p.maxHostRequestBytes()))
		p.observeHostError(capability, herr)
		return p.writeHostResponse(m, outPtr, outCap, hostResponse{Error: herr}, hostStatusForError(herr.Code), record)
	}
	// deny-by-default：未授予能力时不解析 guest 请求内容，直接拒绝并审计。
	if !p.hasCapability(capability) {
		herr := p.capabilityDeniedError(capability)
		p.recordCapabilityDenied(capability)
		return p.writeHostResponse(m, outPtr, outCap, hostResponse{Error: herr}, HostStatusDenied, record)
	}
	data, ok := mem.Read(reqPtr, reqLen)
	if !ok {
		if record != nil {
			record.ErrorCode = HostErrInvalidArgument
			record.Error = "request memory range is unreadable"
		}
		return packHostResult(HostStatusInvalid, 0)
	}
	raw := bytes.Clone(data)
	if record != nil {
		record.Request = p.redactJSONString(string(raw))
	}
	result, herr := handler(ctx, raw)
	if herr == nil {
		return p.writeHostResponse(m, outPtr, outCap, hostResponse{OK: true, Result: result}, HostStatusOK, record)
	}
	if herr.Capability == "" {
		herr.Capability = capability
	}
	herr.Message = p.safeMessage(herr.Message)
	p.observeHostError(capability, herr)
	return p.writeHostResponse(m, outPtr, outCap, hostResponse{Error: herr}, hostStatusForError(herr.Code), record)
}

func (p *Plugin) maxHostRequestBytes() uint32 {
	const defaultMax uint32 = 64 << 10
	if p != nil && p.opts.ResponseSizeMax > 0 && p.opts.ResponseSizeMax < defaultMax {
		return p.opts.ResponseSizeMax
	}
	return defaultMax
}

func (p *Plugin) hostError(code HostErrorCode, capability plugin.Capability, message string) *HostError {
	return &HostError{
		Code:       code,
		Capability: capability,
		Message:    p.safeMessage(message),
	}
}

func (p *Plugin) capabilityDeniedError(capability plugin.Capability) *HostError {
	return p.hostError(HostErrCapabilityDenied, capability, "capability "+string(capability)+" is not granted")
}

func (p *Plugin) writeHostResponse(m api.Module, outPtr, outCap uint32, payload hostResponse, status uint32, record *HostCall) uint64 {
	data, err := jsonx.Marshal(payload)
	if err != nil {
		status = HostStatusInternal
		payload = hostResponse{Error: p.hostError(HostErrInternal, "", "encode host response")}
		data = []byte(`{"ok":false,"error":{"code":"internal","message":"encode host response"}}`)
	}
	data = p.redactJSONBytes(data)
	limit := p.opts.ResponseSizeMax
	if limit > 0 && uint32(len(data)) > limit {
		status = HostStatusLimit
		herr := p.hostError(HostErrLimitExceeded, "", fmt.Sprintf("host response %d bytes exceeds limit %d", len(data), limit))
		payload = hostResponse{Error: herr}
		limited, err := jsonx.Marshal(payload)
		if err != nil {
			if record != nil {
				record.Status = HostStatusLimit
				record.ErrorCode = herr.Code
				record.Error = p.redactString(herr.Message)
			}
			return packHostResult(HostStatusLimit, 0)
		}
		data = p.redactJSONBytes(limited)
	}
	if uint32(len(data)) > outCap {
		// 响应超过 guest 缓冲区：返回 typed limit 状态，尽量写入精简错误。
		status = HostStatusLimit
		herr := p.hostError(HostErrLimitExceeded, "", fmt.Sprintf("host response %d bytes exceeds guest buffer %d", len(data), outCap))
		payload = hostResponse{Error: herr}
		limited, err := jsonx.Marshal(payload)
		if err != nil || uint32(len(limited)) > outCap {
			if record != nil {
				record.Status = HostStatusLimit
				record.ErrorCode = herr.Code
				record.Error = p.redactString(herr.Message)
			}
			return packHostResult(HostStatusLimit, 0)
		}
		data = p.redactJSONBytes(limited)
		if uint32(len(data)) > outCap {
			if record != nil {
				record.Status = HostStatusLimit
				record.ErrorCode = herr.Code
				record.Error = p.redactString(herr.Message)
			}
			return packHostResult(HostStatusLimit, 0)
		}
	}
	if record != nil {
		record.OK = status == HostStatusOK && payload.OK
		record.Response = p.redactJSONString(string(data))
		if payload.Error != nil {
			record.ErrorCode = payload.Error.Code
			record.Error = p.redactString(payload.Error.Message)
		} else {
			record.ErrorCode = ""
			record.Error = ""
		}
	}
	mem := m.Memory()
	if mem == nil || uint64(outPtr)+uint64(outCap) > uint64(mem.Size()) {
		if record != nil {
			record.OK = false
			record.ErrorCode = HostErrInvalidArgument
			record.Error = "guest output buffer is out of bounds"
		}
		return packHostResult(HostStatusInvalid, 0)
	}
	if !mem.Write(outPtr, data) {
		if record != nil {
			record.OK = false
			record.ErrorCode = HostErrInvalidArgument
			record.Error = "guest output buffer is not writable"
		}
		return packHostResult(HostStatusInvalid, 0)
	}
	return packHostResult(status, uint32(len(data)))
}

func (p *Plugin) logAttrs(extra ...any) []any {
	if p.loggerHasPlugin {
		return extra
	}
	attrs := make([]any, 0, len(extra)+2)
	attrs = append(attrs, "plugin", p.name)
	return append(attrs, extra...)
}

func (p *Plugin) recordCapabilityDenied(capability plugin.Capability) {
	p.stats.capabilityDenied.Add(1)
	if idx := capabilityIndex(capability); idx >= 0 {
		p.stats.deniedByCap[idx].Add(1)
	}
	p.logger.Warn("wasm capability denied", p.logAttrs("capability", string(capability))...)
	p.emitAudit(plugin.AuditRecord{
		Action:  "wasm.capability.denied",
		Content: "capability " + string(capability) + " is not granted",
		Meta: map[string]any{
			"plugin":     p.name,
			"capability": string(capability),
		},
	})
}

func (p *Plugin) observeHostError(capability plugin.Capability, herr *HostError) {
	if herr == nil {
		return
	}
	switch herr.Code {
	case HostErrLimitExceeded:
		p.stats.limitBreaches.Add(1)
		p.logger.Warn("wasm host call limit exceeded", p.logAttrs("capability", string(capability), "error", p.safeMessage(herr.Message))...)
	case HostErrTimeout:
		p.stats.timeouts.Add(1)
		p.logger.Warn("wasm host call timed out", p.logAttrs("capability", string(capability), "error", p.safeMessage(herr.Message))...)
	case HostErrDenied:
		p.stats.httpDenied.Add(1)
		p.logger.Warn("wasm host request denied", p.logAttrs("capability", string(capability), "error", p.safeMessage(herr.Message))...)
		p.emitAudit(plugin.AuditRecord{
			Action:  "wasm.host.denied",
			Content: string(capability) + " request denied",
			Meta: map[string]any{
				"plugin":     p.name,
				"capability": string(capability),
				"code":       string(herr.Code),
			},
		})
	case HostErrInvalidArgument:
		p.stats.malformed.Add(1)
	}
}

func (p *Plugin) logCallFailure(kind, detail string) {
	switch kind {
	case "timeout":
		p.stats.timeouts.Add(1)
		p.logger.Warn("wasm call timed out", p.logAttrs("detail", p.safeMessage(detail))...)
	case "trap":
		p.stats.traps.Add(1)
		p.logger.Warn("wasm guest trapped", p.logAttrs("detail", p.safeMessage(detail))...)
	case "limit":
		p.stats.limitBreaches.Add(1)
		p.logger.Warn("wasm limit breached", p.logAttrs("detail", p.safeMessage(detail))...)
	case "malformed":
		p.stats.malformed.Add(1)
		p.logger.Warn("wasm malformed call", p.logAttrs("detail", p.safeMessage(detail))...)
	}
}

func (p *Plugin) safeMessage(s string) string {
	s = p.redactString(s)
	s = strings.ToValidUTF8(s, "?")
	if len(s) > maxHostMessageBytes {
		s = s[:maxHostMessageBytes]
	}
	return s
}

func (p *Plugin) safeLogMessage(s string) string {
	s = p.redactString(s)
	s = strings.ToValidUTF8(s, "?")
	if len(s) > maxHostLogBytes {
		s = s[:maxHostLogBytes]
	}
	return s
}

// buildSecretRedactionPatterns 在原始 secret 之外补充 JSON 转义（含重复转义）
// 形态，保证请求/响应 JSON 中的转义 secret 也能被统一替换（#915）。
func buildSecretRedactionPatterns(secrets []string) []string {
	if len(secrets) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(secrets)*4)
	add := func(value string) {
		if value != "" {
			seen[value] = struct{}{}
		}
	}
	for _, secret := range secrets {
		add(secret)
		if escaped := url.PathEscape(secret); escaped != secret {
			add(escaped)
		}
		if escaped := url.QueryEscape(secret); escaped != secret {
			add(escaped)
		}
		current := secret
		for range 3 {
			encoded, err := jsonx.Marshal(current)
			if err != nil || len(encoded) < 2 || encoded[0] != '"' || encoded[len(encoded)-1] != '"' {
				break
			}
			escaped := string(encoded[1 : len(encoded)-1])
			if escaped == current {
				break
			}
			add(escaped)
			current = escaped
		}
	}
	out := make([]string, 0, len(seen))
	for pattern := range seen {
		out = append(out, pattern)
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) > len(out[j])
		}
		return out[i] < out[j]
	})
	return out
}

// redactString 替换所有已配置的 secret 值（含 JSON 转义形态），保证 secret 不进入
// guest 可见结果、日志、错误、审计或观察记录。
func (p *Plugin) redactString(s string) string {
	if p == nil || s == "" || len(p.secretValues) == 0 {
		return s
	}
	for _, secret := range p.secretValues {
		if secret == "" {
			continue
		}
		s = strings.ReplaceAll(s, secret, "[REDACTED]")
	}
	return s
}

// redactJSONValue 递归脱敏已解析的 JSON 值；非字符串标量保持类型不变，
// secret 字段本身在配置快照阶段已掩码，避免把普通布尔/数字误判为 secret。
func (p *Plugin) redactJSONValue(value any) (any, bool) {
	if p == nil || value == nil || len(p.secretValues) == 0 {
		return value, false
	}
	switch typed := value.(type) {
	case string:
		redacted := p.redactString(typed)
		return redacted, redacted != typed
	case map[string]any:
		changed := false
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			newKey := p.redactString(key)
			if newKey != key {
				changed = true
			}
			newItem, itemChanged := p.redactJSONValue(item)
			if itemChanged {
				changed = true
			}
			out[newKey] = newItem
		}
		if !changed {
			return value, false
		}
		return out, true
	case []any:
		changed := false
		out := make([]any, len(typed))
		for i, item := range typed {
			newItem, itemChanged := p.redactJSONValue(item)
			if itemChanged {
				changed = true
			}
			out[i] = newItem
		}
		if !changed {
			return value, false
		}
		return out, true
	default:
		return value, false
	}
}

// redactJSONString 对观察记录中的 JSON 文本进行结构化脱敏；非合法 JSON
// 回退到文本脱敏（仍覆盖 JSON 转义形态）。
func (p *Plugin) redactJSONString(raw string) string {
	if p == nil || raw == "" || len(p.secretValues) == 0 {
		return raw
	}
	var value any
	if err := jsonx.Unmarshal([]byte(raw), &value); err == nil {
		redacted, changed := p.redactJSONValue(value)
		if !changed {
			return raw
		}
		if data, marshalErr := jsonx.Marshal(redacted); marshalErr == nil {
			return string(data)
		}
	}
	return p.redactString(raw)
}

func (p *Plugin) redactJSONBytes(data []byte) []byte {
	if p == nil || len(data) == 0 || len(p.secretValues) == 0 {
		return data
	}
	var value any
	if err := jsonx.Unmarshal(data, &value); err == nil {
		redacted, changed := p.redactJSONValue(value)
		if !changed {
			return data
		}
		if out, marshalErr := jsonx.Marshal(redacted); marshalErr == nil {
			return out
		}
	}
	return []byte(p.redactString(string(data)))
}

func (p *Plugin) emitAudit(rec plugin.AuditRecord) {
	if p == nil || p.audit == nil {
		return
	}
	if rec.Time.IsZero() {
		rec.Time = p.now().UTC()
	}
	if rec.Account == "" && p.account != nil {
		rec.Account = p.account.Key()
	}
	rec.Action = truncateUTF8(p.redactString(rec.Action), 128)
	rec.Content = truncateUTF8(p.redactString(rec.Content), 1024)
	rec.UserID = truncateUTF8(p.redactString(rec.UserID), 128)
	rec.ChatID = truncateUTF8(p.redactString(rec.ChatID), 128)
	if rec.Meta != nil {
		if redacted, ok := redactAuditValue(rec.Meta, p.redactString).(map[string]any); ok {
			rec.Meta = redacted
		}
	}
	p.audit(rec)
}

func redactAuditValue(value any, redact func(string) string) any {
	switch v := value.(type) {
	case string:
		return truncateUTF8(redact(v), 512)
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[truncateUTF8(redact(key), 128)] = redactAuditValue(item, redact)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = redactAuditValue(item, redact)
		}
		return out
	default:
		return value
	}
}

func truncateUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	s = s[:max]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

func (p *Plugin) registerHostModule(ctx context.Context) error {
	builder := p.runtime.NewHostModuleBuilder(HostModuleName)
	builder = builder.NewFunctionBuilder().WithFunc(p.hostLog).Export(HostLog)
	builder = builder.NewFunctionBuilder().WithFunc(p.hostNow).Export(HostNow)
	builder = builder.NewFunctionBuilder().WithFunc(p.hostFunc(plugin.CapabilityState, p.handleState)).Export(HostState)
	builder = builder.NewFunctionBuilder().WithFunc(p.hostFunc(plugin.CapabilityConfig, p.handleConfig)).Export(HostConfig)
	builder = builder.NewFunctionBuilder().WithFunc(p.hostFunc(plugin.CapabilityScheduler, p.handleScheduler)).Export(HostScheduler)
	builder = builder.NewFunctionBuilder().WithFunc(p.hostFunc(plugin.CapabilityAudit, p.handleAudit)).Export(HostAudit)
	builder = builder.NewFunctionBuilder().WithFunc(p.hostFunc(plugin.CapabilityHTTP, p.handleHTTP)).Export(HostHTTP)
	builder = builder.NewFunctionBuilder().WithFunc(p.hostFunc(plugin.CapabilityMedia, p.handleMedia)).Export(HostMedia)
	builder = builder.NewFunctionBuilder().WithFunc(p.hostFunc(plugin.CapabilityI18N, p.handleI18N)).Export(HostI18N)
	_, err := builder.Instantiate(ctx)
	return err
}

func (p *Plugin) hostFunc(capability plugin.Capability, handler func(context.Context, []byte) (any, *HostError)) func(context.Context, api.Module, uint32, uint32, uint32, uint32) uint64 {
	return func(ctx context.Context, m api.Module, reqPtr, reqLen, outPtr, outCap uint32) uint64 {
		return p.hostCall(ctx, m, capability, reqPtr, reqLen, outPtr, outCap, handler)
	}
}

func (p *Plugin) hostLog(_ context.Context, m api.Module, level, ptr, length uint32) {
	if m == nil || m.Memory() == nil {
		return
	}
	mem := m.Memory()
	if uint64(ptr)+uint64(length) > uint64(mem.Size()) {
		p.logger.Warn("wasm host_log: invalid memory range", p.logAttrs("ptr", ptr, "len", length)...)
		return
	}
	data, ok := mem.Read(ptr, length)
	if !ok {
		p.logger.Warn("wasm host_log: invalid memory range", p.logAttrs("ptr", ptr, "len", length)...)
		return
	}
	msg := p.safeLogMessage(string(data))
	attrs := p.logAttrs()
	switch level {
	case 0:
		p.logger.Debug(msg, attrs...)
	case 2:
		p.logger.Warn(msg, attrs...)
	case 3:
		p.logger.Error(msg, attrs...)
	default:
		p.logger.Info(msg, attrs...)
	}
	p.notifyHostCall(HostCall{Function: HostLog, Request: msg, OK: true, Level: int32(level)})
}

func (p *Plugin) hostNow(context.Context) uint64 {
	ms := p.now().UnixMilli()
	p.notifyHostCall(HostCall{Function: HostNow, Response: strconv.FormatInt(ms, 10), OK: true})
	return uint64(ms)
}

func (p *Plugin) registerMetrics(metrics *plugin.MetricsRegistrar) {
	if metrics == nil {
		return
	}
	err := metrics.Add(plugin.MetricFamily{
		Name:   "wasm_events",
		Help:   "WASM 插件宿主调用与能力拒绝/超时/trap/限制事件计数",
		Type:   plugin.MetricCounter,
		Labels: []string{"category", "capability"},
		Collect: func(context.Context) ([]plugin.MetricSample, error) {
			s := p.Stats()
			samples := make([]plugin.MetricSample, 0, 12+len(s.DeniedByCapability))
			add := func(category, capability string, value uint64) {
				if value == 0 {
					return
				}
				samples = append(samples, plugin.MetricSample{
					Labels: map[string]string{"category": category, "capability": capability},
					Value:  float64(value),
				})
			}
			add("calls", "", s.Calls)
			add("host_calls", "", s.HostCalls)
			add("timeout", "", s.Timeouts)
			add("trap", "", s.Traps)
			add("limit_breach", "", s.LimitBreaches)
			add("malformed", "", s.Malformed)
			add("http_request", "", s.HTTPRequests)
			add("http_denied", "", s.HTTPDenied)
			add("timer_fire", "", s.TimerFires)
			caps := make([]string, 0, len(s.DeniedByCapability))
			for capability := range s.DeniedByCapability {
				caps = append(caps, capability)
			}
			sort.Strings(caps)
			for _, capability := range caps {
				add("capability_denied", capability, s.DeniedByCapability[capability])
			}
			return samples, nil
		},
	})
	if err != nil {
		p.logger.Warn("wasm metrics registration failed", p.logAttrs("error", err)...)
	}
}
