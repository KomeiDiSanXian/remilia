package control

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// ErrRevisionConflict 表示配置乐观并发令牌（If-Match）与当前修订不匹配。
var ErrRevisionConflict = errors.New("config revision conflict")

// RevisionConflictf 构造 409 revision_conflict 错误。
func RevisionConflictf(format string, args ...any) error {
	return &OpError{Kind: OpConflict, Err: fmt.Errorf("%w: %s", ErrRevisionConflict, fmt.Sprintf(format, args...))}
}

// IsRevisionConflict 报告错误是否为配置修订冲突。
func IsRevisionConflict(err error) bool {
	return errors.Is(err, ErrRevisionConflict)
}

// ConfigSecretRef 是配置密钥引用的只读元数据（绝不含密钥值）。
type ConfigSecretRef struct {
	Path     string `json:"path"`
	Provider string `json:"provider"`
	Name     string `json:"name"`
	Version  string `json:"version,omitempty"`
	Resolved bool   `json:"resolved"`
	Pending  bool   `json:"pending,omitempty"`
	Local    bool   `json:"local"`
}

// ConfigReadResult 是 GET /api/v1/config 的响应体。
type ConfigReadResult struct {
	Node                   string            `json:"node"`
	GeneratedAt            time.Time         `json:"generated_at"`
	Revision               string            `json:"revision"`
	ConfigYAML             string            `json:"config_yaml"`
	ParseError             string            `json:"parse_error,omitempty"`
	SecretRefs             []ConfigSecretRef `json:"secret_refs,omitempty"`
	AppliedSections        []string          `json:"applied_sections,omitempty"`
	AppliedPlugins         []string          `json:"applied_plugins,omitempty"`
	RestartRequired        []string          `json:"restart_required,omitempty"`
	RestartRequiredPlugins []string          `json:"restart_required_plugins,omitempty"`
	RestartDiagnostics     []string          `json:"restart_diagnostics,omitempty"`
	BackupAvailable        bool              `json:"backup_available"`
	BackupRevision         string            `json:"backup_revision,omitempty"`
	Status                 ReloadStatus      `json:"status"`
}

// ConfigValidateResult 是 POST /api/v1/config/validate 的成功响应数据。
type ConfigValidateResult struct {
	Valid                  bool           `json:"valid"`
	Revision               string         `json:"revision,omitempty"`
	ChangedSections        []string       `json:"changed_sections,omitempty"`
	AppliedSections        []string       `json:"applied_sections,omitempty"`
	AppliedPlugins         []string       `json:"applied_plugins,omitempty"`
	RestartRequired        []string       `json:"restart_required,omitempty"`
	RestartRequiredPlugins []string       `json:"restart_required_plugins,omitempty"`
	RestartDiagnostics     []string       `json:"restart_diagnostics,omitempty"`
	Changes                []ConfigChange `json:"changes,omitempty"`
}

// ConfigRollbackResult 是 POST /api/v1/config/rollback 的响应数据。
type ConfigRollbackResult struct {
	ConfigWriteResult
	PreviousRevision string `json:"previous_revision,omitempty"`
}

func parseConfigIfMatch(r *http.Request) (string, error) {
	raw := strings.TrimSpace(r.Header.Get(HeaderIfMatch))
	if raw == "" {
		return "", nil
	}
	if raw == "*" {
		return "*", nil
	}
	if strings.HasPrefix(raw, "W/") || strings.HasPrefix(raw, "w/") {
		return "", Invalidf("weak If-Match is not supported for config revisions")
	}
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		raw = raw[1 : len(raw)-1]
	}
	raw = strings.ToLower(strings.TrimPrefix(raw, "sha256:"))
	if len(raw) != 64 {
		return "", Invalidf("If-Match must be a 64-char SHA-256 config revision or *")
	}
	if _, err := hex.DecodeString(raw); err != nil {
		return "", Invalidf("If-Match must be a hexadecimal config revision or *")
	}
	return raw, nil
}

func quoteConfigRevision(revision string) string {
	return `"` + revision + `"`
}

func (s *Server) configReadHandler(w http.ResponseWriter, r *http.Request) {
	requestID := s.requestID(r)
	w.Header().Set(HeaderRequestID, requestID)
	w.Header().Set("Cache-Control", "no-store")
	actor, ok := ActorFromContext(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "unauthorized", Code: "unauthorized", RequestID: requestID})
		return
	}
	if !actor.Role.Allows(RoleOwner) {
		s.audit(AuditEvent{
			Action: "config.read", Target: "config", Actor: actor.Name, Role: actor.Role,
			RemoteAddr: r.RemoteAddr, RequestID: requestID, Result: AuditResultDenied,
			Status: http.StatusForbidden, Error: "role " + string(actor.Role) + " requires owner",
		})
		writeJSON(w, http.StatusForbidden, errorResponse{
			Error: "forbidden", Code: "forbidden", Role: actor.Role,
			RequiredRole: RoleOwner, RequestID: requestID,
		})
		return
	}
	result, err := s.cfg.ConfigRead(r.Context())
	if err != nil {
		status, code := configReadErrorStatus(err)
		message := s.scrubTokens(err.Error())
		s.audit(AuditEvent{
			Action: "config.read", Target: "config", Actor: actor.Name, Role: actor.Role,
			RemoteAddr: r.RemoteAddr, RequestID: requestID,
			Result: auditResultFor(status), Status: status, Error: message,
		})
		writeJSON(w, status, errorResponse{Error: message, Code: code, RequestID: requestID})
		return
	}
	s.redactConfigReadResult(&result)
	if result.Revision != "" {
		w.Header().Set("ETag", quoteConfigRevision(result.Revision))
	}
	s.audit(AuditEvent{
		Action: "config.read", Target: "config", Actor: actor.Name, Role: actor.Role,
		RemoteAddr: r.RemoteAddr, RequestID: requestID,
		Result: AuditResultSuccess, Status: http.StatusOK,
	})
	writeJSON(w, http.StatusOK, result)
}

func configReadErrorStatus(err error) (int, string) {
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
			return http.StatusConflict, "conflict"
		case OpInternal:
			return http.StatusInternalServerError, "internal"
		}
	}
	return http.StatusInternalServerError, "internal"
}

func (s *Server) configValidateHandler(w http.ResponseWriter, r *http.Request) {
	var (
		captured  ConfigValidateResult
		hasResult bool
	)
	s.handleMutation(w, r, mutation{
		Action:   "config.validate",
		Target:   "config",
		Required: RoleOwner,
		AuditExtra: func(event *AuditEvent, _ int, _ error) {
			if !hasResult {
				return
			}
			event.Config = &ConfigAudit{
				ChangedSections:        append([]string(nil), captured.ChangedSections...),
				AppliedSections:        append([]string(nil), captured.AppliedSections...),
				AppliedPlugins:         append([]string(nil), captured.AppliedPlugins...),
				RestartRequired:        append([]string(nil), captured.RestartRequired...),
				RestartRequiredPlugins: append([]string(nil), captured.RestartRequiredPlugins...),
				RestartDiagnostics:     append([]string(nil), captured.RestartDiagnostics...),
				Changes:                append([]ConfigChange(nil), captured.Changes...),
			}
		},
		Run: func(ctx context.Context, r *http.Request, actor Actor, requestID string) (int, any, error) {
			if err := ctx.Err(); err != nil {
				return http.StatusRequestTimeout, errorResponse{
					Error: "config validate canceled: " + err.Error(), Code: "timeout", RequestID: requestID,
				}, err
			}
			ifMatch, err := parseConfigIfMatch(r)
			if err != nil {
				return http.StatusBadRequest, errorResponse{Error: err.Error(), Code: "invalid", RequestID: requestID}, err
			}
			body, err := readConfigWriteBody(r)
			if err != nil {
				status, code := configWriteBodyErrorStatus(err)
				message := s.scrubTokens(err.Error())
				return status, errorResponse{Error: message, Code: code, RequestID: requestID}, err
			}
			result, err := s.cfg.ConfigValidate(ctx, body, ifMatch)
			s.redactConfigValidateResult(&result)
			if err == nil {
				captured = result
				hasResult = true
			}
			if err != nil {
				status, code := configValidateErrorStatus(err)
				message := s.scrubTokens(err.Error())
				return status, errorResponse{Error: message, Code: code, RequestID: requestID}, err
			}
			if result.Revision != "" {
				w.Header().Set("ETag", quoteConfigRevision(result.Revision))
			}
			return http.StatusOK, MutationResponse{
				Action: "config.validate", Target: "config",
				Actor: actor.Name, Role: actor.Role, RequestID: requestID,
				ConfigValidate: &result,
			}, nil
		},
	})
}

func configValidateErrorStatus(err error) (int, string) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return http.StatusRequestTimeout, "timeout"
	}
	if IsRevisionConflict(err) {
		return http.StatusConflict, "revision_conflict"
	}
	if op, ok := errors.AsType[*OpError](err); ok {
		switch op.Kind {
		case OpInvalid, OpConflict:
			return http.StatusBadRequest, "config_invalid"
		case OpInternal:
			return http.StatusInternalServerError, "internal"
		}
	}
	return http.StatusBadRequest, "config_invalid"
}

func (s *Server) configRollbackHandler(w http.ResponseWriter, r *http.Request) {
	var (
		captured  ConfigRollbackResult
		hasResult bool
	)
	s.handleMutation(w, r, mutation{
		Action:   "config.rollback",
		Target:   "config",
		Required: RoleOwner,
		AuditExtra: func(event *AuditEvent, _ int, _ error) {
			if !hasResult {
				return
			}
			write := captured.ConfigWriteResult
			event.Config = &ConfigAudit{
				Persisted:              write.Persisted,
				Applied:                write.Applied,
				RolledBack:             true,
				ChangedSections:        append([]string(nil), write.ChangedSections...),
				AppliedSections:        append([]string(nil), write.AppliedSections...),
				AppliedPlugins:         append([]string(nil), write.AppliedPlugins...),
				RestartRequired:        append([]string(nil), write.RestartRequired...),
				RestartRequiredPlugins: append([]string(nil), write.RestartRequiredPlugins...),
				RestartDiagnostics:     append([]string(nil), write.RestartDiagnostics...),
				Changes:                append([]ConfigChange(nil), write.Changes...),
			}
		},
		Run: func(ctx context.Context, r *http.Request, actor Actor, requestID string) (int, any, error) {
			if err := ctx.Err(); err != nil {
				return http.StatusRequestTimeout, errorResponse{
					Error: "config rollback canceled: " + err.Error(), Code: "timeout", RequestID: requestID,
				}, err
			}
			ifMatch, err := parseConfigIfMatch(r)
			if err != nil {
				return http.StatusBadRequest, errorResponse{Error: err.Error(), Code: "invalid", RequestID: requestID}, err
			}
			result, err := s.cfg.ConfigRollback(ctx, ifMatch)
			s.redactConfigRollbackResult(&result)
			captured = result
			hasResult = true
			if err != nil {
				status, code := configRollbackErrorStatus(err)
				message := s.scrubTokens(err.Error())
				return status, errorResponse{Error: message, Code: code, RequestID: requestID}, err
			}
			if result.Revision != "" {
				w.Header().Set("ETag", quoteConfigRevision(result.Revision))
			}
			return http.StatusOK, MutationResponse{
				Action: "config.rollback", Target: "config",
				Actor: actor.Name, Role: actor.Role, RequestID: requestID,
				ConfigRollback: &result,
			}, nil
		},
	})
}

func configRollbackErrorStatus(err error) (int, string) {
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
			return http.StatusConflict, "config_rejected"
		case OpInternal:
			return http.StatusInternalServerError, "internal"
		}
	}
	return http.StatusConflict, "config_rejected"
}

func (s *Server) redactConfigReadResult(result *ConfigReadResult) {
	if result == nil {
		return
	}
	result.Revision = s.scrubTokens(result.Revision)
	result.ConfigYAML = s.scrubTokens(result.ConfigYAML)
	result.ParseError = s.scrubTokens(result.ParseError)
	result.AppliedSections = s.scrubTokenSlice(result.AppliedSections)
	result.AppliedPlugins = s.scrubTokenSlice(result.AppliedPlugins)
	result.RestartRequired = s.scrubTokenSlice(result.RestartRequired)
	result.RestartRequiredPlugins = s.scrubTokenSlice(result.RestartRequiredPlugins)
	result.RestartDiagnostics = s.scrubTokenSlice(result.RestartDiagnostics)
	result.BackupRevision = s.scrubTokens(result.BackupRevision)
	if len(result.SecretRefs) > 0 {
		refs := make([]ConfigSecretRef, len(result.SecretRefs))
		for i, ref := range result.SecretRefs {
			refs[i] = ConfigSecretRef{
				Path: s.scrubTokens(ref.Path), Provider: s.scrubTokens(ref.Provider),
				Name: s.scrubTokens(ref.Name), Version: s.scrubTokens(ref.Version),
				Resolved: ref.Resolved, Pending: ref.Pending, Local: ref.Local,
			}
		}
		result.SecretRefs = refs
	}
	s.redactReloadStatus(&result.Status)
}

func (s *Server) redactConfigReloadResult(result *ConfigReloadResult) {
	if result == nil {
		return
	}
	result.AppliedSections = s.scrubTokenSlice(result.AppliedSections)
	result.AppliedPlugins = s.scrubTokenSlice(result.AppliedPlugins)
	result.RestartRequired = s.scrubTokenSlice(result.RestartRequired)
	result.RestartRequiredPlugins = s.scrubTokenSlice(result.RestartRequiredPlugins)
	result.RestartDiagnostics = s.scrubTokenSlice(result.RestartDiagnostics)
	s.redactReloadStatus(&result.Status)
}

func (s *Server) redactConfigValidateResult(result *ConfigValidateResult) {
	if result == nil {
		return
	}
	result.Revision = s.scrubTokens(result.Revision)
	result.ChangedSections = s.scrubTokenSlice(result.ChangedSections)
	result.AppliedSections = s.scrubTokenSlice(result.AppliedSections)
	result.AppliedPlugins = s.scrubTokenSlice(result.AppliedPlugins)
	result.RestartRequired = s.scrubTokenSlice(result.RestartRequired)
	result.RestartRequiredPlugins = s.scrubTokenSlice(result.RestartRequiredPlugins)
	result.RestartDiagnostics = s.scrubTokenSlice(result.RestartDiagnostics)
	result.Changes = s.redactConfigChanges(result.Changes)
}

func (s *Server) redactConfigRollbackResult(result *ConfigRollbackResult) {
	if result == nil {
		return
	}
	s.redactConfigWriteResult(&result.ConfigWriteResult)
	result.PreviousRevision = s.scrubTokens(result.PreviousRevision)
}

func (s *Server) redactReloadStatus(status *ReloadStatus) {
	if status == nil {
		return
	}
	status.AppliedSections = s.scrubTokenSlice(status.AppliedSections)
	status.AppliedPlugins = s.scrubTokenSlice(status.AppliedPlugins)
	status.RestartRequired = s.scrubTokenSlice(status.RestartRequired)
	status.RestartRequiredPlugins = s.scrubTokenSlice(status.RestartRequiredPlugins)
	status.RestartDiagnostics = s.scrubTokenSlice(status.RestartDiagnostics)
	status.Error = s.scrubTokens(status.Error)
}

func (s *Server) redactConfigChanges(changes []ConfigChange) []ConfigChange {
	if changes == nil {
		return nil
	}
	out := make([]ConfigChange, len(changes))
	for i, change := range changes {
		out[i] = ConfigChange{
			Path: s.scrubTokens(change.Path), Previous: s.scrubTokens(change.Previous),
			Current: s.scrubTokens(change.Current), Redacted: change.Redacted,
		}
	}
	return out
}
