package control

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
)

// maxConfigWriteBody 是 PUT /api/v1/config 请求体上限。
//
// 与带 Idempotency-Key 写请求的指纹上限保持一致（1 MiB），避免不带 key 时
// 接受任意大的请求体。配置行文件不会接近这个大小；超过上限返回 413。
const maxConfigWriteBody = 1 << 20

var errConfigWriteBodyTooLarge = errors.New("config body exceeds 1 MiB")

// ConfigChange 是一条脱敏后的配置叶子字段差异，用于 config.write 的响应和审计。
//
// Path 使用配置路径（例如 logging.level、accounts[0].onebot.token）；敏感字段
// 的 Previous/Current 固定为 [redacted]，Redacted 为 true。非敏感值超过长度
// 上限时会被截断。
type ConfigChange struct {
	Path     string `json:"path"`
	Previous string `json:"previous,omitempty"`
	Current  string `json:"current,omitempty"`
	Redacted bool   `json:"redacted,omitempty"`
}

// ConfigWriteResult 是 PUT /api/v1/config 的响应数据。
type ConfigWriteResult struct {
	Persisted              bool           `json:"persisted"`
	Applied                bool           `json:"applied"`
	Revision               string         `json:"revision,omitempty"`
	ChangedSections        []string       `json:"changed_sections,omitempty"`
	AppliedSections        []string       `json:"applied_sections,omitempty"`
	AppliedPlugins         []string       `json:"applied_plugins,omitempty"`
	RestartRequired        []string       `json:"restart_required,omitempty"`
	RestartRequiredPlugins []string       `json:"restart_required_plugins,omitempty"`
	RestartDiagnostics     []string       `json:"restart_diagnostics,omitempty"`
	Changes                []ConfigChange `json:"changes,omitempty"`
	Status                 ReloadStatus   `json:"status"`
}

// ConfigAudit 是 config.write 写操作审计的结构化摘要。
//
// 只保存段名与脱敏后的差异，不保存完整配置内容；敏感字段只保留 [redacted]。
type ConfigAudit struct {
	Persisted              bool           `json:"persisted"`
	Applied                bool           `json:"applied"`
	RolledBack             bool           `json:"rolled_back,omitempty"`
	ChangedSections        []string       `json:"changed_sections,omitempty"`
	AppliedSections        []string       `json:"applied_sections,omitempty"`
	AppliedPlugins         []string       `json:"applied_plugins,omitempty"`
	RestartRequired        []string       `json:"restart_required,omitempty"`
	RestartRequiredPlugins []string       `json:"restart_required_plugins,omitempty"`
	RestartDiagnostics     []string       `json:"restart_diagnostics,omitempty"`
	Changes                []ConfigChange `json:"changes,omitempty"`
}

// configWriteHandler 处理 PUT /api/v1/config（owner-only）。
//
// 请求体是完整的 YAML 配置内容（与 --config 指向的文件格式一致）；持久化、
// 原子替换、备份/回滚与热加载由 Config.ConfigWrite 回调完成。这里负责请求体
// 上限、错误映射、幂等/审计上下文以及 token 脱敏的纵深防御。
func (s *Server) configWriteHandler(w http.ResponseWriter, r *http.Request) {
	var (
		captured  ConfigWriteResult
		hasResult bool
	)
	s.handleMutation(w, r, mutation{
		Action:   "config.write",
		Target:   "config",
		Required: RoleOwner,
		AuditExtra: func(event *AuditEvent, _ int, _ error) {
			if !hasResult {
				return
			}
			audit := ConfigAudit{
				Persisted:              captured.Persisted,
				Applied:                captured.Applied,
				ChangedSections:        append([]string(nil), captured.ChangedSections...),
				AppliedSections:        append([]string(nil), captured.AppliedSections...),
				AppliedPlugins:         append([]string(nil), captured.AppliedPlugins...),
				RestartRequired:        append([]string(nil), captured.RestartRequired...),
				RestartRequiredPlugins: append([]string(nil), captured.RestartRequiredPlugins...),
				RestartDiagnostics:     append([]string(nil), captured.RestartDiagnostics...),
				Changes:                append([]ConfigChange(nil), captured.Changes...),
			}
			event.Config = &audit
		},
		Run: func(ctx context.Context, r *http.Request, actor Actor, requestID string) (int, any, error) {
			if err := ctx.Err(); err != nil {
				return http.StatusRequestTimeout, errorResponse{
					Error: "config write canceled: " + err.Error(), Code: "timeout", RequestID: requestID,
				}, err
			}
			ifMatch, err := parseConfigIfMatch(r)
			if err != nil {
				return http.StatusBadRequest, errorResponse{
					Error: err.Error(), Code: "invalid", RequestID: requestID,
				}, err
			}
			if ifMatch != "" && s.cfg.ConfigWriteConditional == nil {
				err := Invalidf("If-Match is not supported for config writes")
				return http.StatusBadRequest, errorResponse{Error: err.Error(), Code: "invalid", RequestID: requestID}, err
			}
			body, err := readConfigWriteBody(r)
			if err != nil {
				status, code := configWriteBodyErrorStatus(err)
				message := s.scrubTokens(err.Error())
				return status, errorResponse{Error: message, Code: code, RequestID: requestID}, err
			}
			var result ConfigWriteResult
			if ifMatch != "" {
				result, err = s.cfg.ConfigWriteConditional(ctx, body, ifMatch)
			} else {
				result, err = s.cfg.ConfigWrite(ctx, body)
			}
			s.redactConfigWriteResult(&result)
			captured = result
			hasResult = true
			if err == nil && result.Revision != "" {
				w.Header().Set("ETag", quoteConfigRevision(result.Revision))
			}
			if err != nil {
				status, code := configWriteErrorStatus(err)
				message := s.scrubTokens(err.Error())
				return status, errorResponse{Error: message, Code: code, RequestID: requestID}, err
			}
			return http.StatusOK, MutationResponse{
				Action: "config.write", Target: "config",
				Actor: actor.Name, Role: actor.Role, RequestID: requestID,
				ConfigWrite: &result,
			}, nil
		},
	})
}

// readConfigWriteBody 读取并限制配置写入请求体。
func readConfigWriteBody(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, Invalidf("config body is required")
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxConfigWriteBody+1))
	if err != nil {
		return nil, Invalidf("read config body: %v", err)
	}
	if len(raw) > maxConfigWriteBody {
		return nil, errConfigWriteBodyTooLarge
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, Invalidf("config body is required")
	}
	return raw, nil
}

func configWriteBodyErrorStatus(err error) (int, string) {
	if errors.Is(err, errConfigWriteBodyTooLarge) {
		return http.StatusRequestEntityTooLarge, "request_too_large"
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return http.StatusRequestTimeout, "timeout"
	}
	return http.StatusBadRequest, "invalid"
}

func configWriteErrorStatus(err error) (int, string) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return http.StatusRequestTimeout, "timeout"
	}
	if IsRevisionConflict(err) {
		return http.StatusConflict, "revision_conflict"
	}
	if op, ok := errors.AsType[*OpError](err); ok {
		switch op.Kind {
		case OpInvalid:
			return http.StatusBadRequest, "invalid"
		case OpNotFound:
			return http.StatusNotFound, "not_found"
		case OpConflict:
			// 与 POST /api/v1/config/reload 保持一致：校验/应用失败用 409 表示
			// 整份配置被拒绝，客户端修正后可重试。
			return http.StatusConflict, "config_rejected"
		case OpInternal:
			return http.StatusInternalServerError, "internal"
		}
	}
	return http.StatusConflict, "config_rejected"
}

// redactConfigWriteResult 用当前 token 规则表对响应中的配置差异做纵深脱敏。
//
// 正常路径由配置写入器按敏感字段路径脱敏；这里额外保证当前 admin token 原文
// 不会通过任何字段（包括状态错误文本）出现在响应或审计中。
func (s *Server) redactConfigWriteResult(result *ConfigWriteResult) {
	if result == nil {
		return
	}
	result.ChangedSections = s.scrubTokenSlice(result.ChangedSections)
	result.AppliedSections = s.scrubTokenSlice(result.AppliedSections)
	result.AppliedPlugins = s.scrubTokenSlice(result.AppliedPlugins)
	result.RestartRequired = s.scrubTokenSlice(result.RestartRequired)
	result.RestartRequiredPlugins = s.scrubTokenSlice(result.RestartRequiredPlugins)
	if len(result.RestartDiagnostics) > 0 {
		diags := make([]string, len(result.RestartDiagnostics))
		for i, diag := range result.RestartDiagnostics {
			diags[i] = s.scrubTokens(diag)
		}
		result.RestartDiagnostics = diags
	}
	result.Status.RestartRequired = s.scrubTokenSlice(result.Status.RestartRequired)
	if len(result.Status.RestartDiagnostics) > 0 {
		diags := make([]string, len(result.Status.RestartDiagnostics))
		for i, diag := range result.Status.RestartDiagnostics {
			diags[i] = s.scrubTokens(diag)
		}
		result.Status.RestartDiagnostics = diags
	}
	result.Status.Error = s.scrubTokens(result.Status.Error)
	if result.Changes != nil {
		changes := make([]ConfigChange, len(result.Changes))
		for i, change := range result.Changes {
			changes[i] = ConfigChange{
				Path:     s.scrubTokens(change.Path),
				Previous: s.scrubTokens(change.Previous),
				Current:  s.scrubTokens(change.Current),
				Redacted: change.Redacted,
			}
		}
		result.Changes = changes
	}
}

// scrubTokens 用当前 token 规则表替换字符串中的 token 原文与 JSON 转义形式（#919）。
func (s *Server) scrubTokens(value string) string {
	for _, secret := range s.redactionSecrets() {
		value = redactValue(value, secret)
	}
	return value
}

func (s *Server) scrubTokenSlice(values []string) []string {
	if len(values) == 0 {
		return values
	}
	out := make([]string, len(values))
	for i, value := range values {
		out[i] = s.scrubTokens(strings.TrimSpace(value))
	}
	return out
}
