package control

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
)

// ResumeResponse 是 POST /api/v1/accounts/{tenant}/{platform}/{account}/resume 的结果（#430）。
type ResumeResponse struct {
	Account   identity.AccountRef  `json:"account"`
	Result    runtime.ResumeResult `json:"result"`
	Error     string               `json:"error,omitempty"`
	Actor     string               `json:"actor,omitempty"`
	Role      Role                 `json:"role,omitempty"`
	RequestID string               `json:"request_id,omitempty"`
}

func resumeAuditResult(_ int, err error) string {
	switch {
	case err == nil:
		return AuditResultSuccess
	case errors.Is(err, identity.ErrInvalidAccountRef):
		return "invalid"
	case errors.Is(err, runtime.ErrUnknownAccount):
		return "unknown_account"
	case errors.Is(err, runtime.ErrInvalidTransition):
		return "invalid_transition"
	case errors.Is(err, runtime.ErrPlacementDenied):
		return "placement_denied"
	case errors.Is(err, runtime.ErrClosed):
		return "closed"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "timeout"
	default:
		return "error"
	}
}

func resumeStatus(err error) int {
	switch {
	case err == nil:
		return http.StatusOK
	case errors.Is(err, identity.ErrInvalidAccountRef):
		return http.StatusBadRequest
	case errors.Is(err, runtime.ErrUnknownAccount):
		return http.StatusNotFound
	case errors.Is(err, runtime.ErrInvalidTransition),
		errors.Is(err, runtime.ErrPlacementDenied),
		errors.Is(err, runtime.ErrClosed):
		return http.StatusConflict
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return http.StatusRequestTimeout
	default:
		return http.StatusInternalServerError
	}
}

// handleResume 触发单个已 drain 账号的 resume（#430）。
func (s *Server) handleResume(w http.ResponseWriter, r *http.Request) {
	account := identity.AccountRef{
		Tenant:   r.PathValue("tenant"),
		Platform: r.PathValue("platform"),
		Account:  r.PathValue("account"),
	}
	s.handleMutation(w, r, mutation{
		Action:   "resume",
		Target:   "account/" + account.Key(),
		Account:  account,
		Required: RoleOperator,
		Timeout:  s.cfg.DrainTimeout,
		AuditResult: func(status int, err error) string {
			return resumeAuditResult(status, err)
		},
		Run: func(ctx context.Context, _ *http.Request, actor Actor, requestID string) (int, any, error) {
			resp := ResumeResponse{Account: account, Actor: actor.Name, Role: actor.Role, RequestID: requestID}
			if err := account.Validate(); err != nil {
				resp.Error = err.Error()
				return http.StatusBadRequest, resp, err
			}
			if s.cfg.Resume == nil {
				err := NotFoundf("resume endpoint is not enabled")
				resp.Error = err.Error()
				return http.StatusNotFound, resp, err
			}
			res, err := s.cfg.Resume(ctx, account)
			resp.Result = res
			status := resumeStatus(err)
			if err != nil {
				resp.Error = s.scrubTokens(err.Error())
			}
			return status, resp, err
		},
	})
}

// DrainAllResponse 是 POST /api/v1/accounts/drain-all 的结果（#430）。
type DrainAllResponse struct {
	Results   []runtime.DrainResult `json:"results"`
	Count     int                   `json:"count"`
	Errors    []string              `json:"errors,omitempty"`
	Error     string                `json:"error,omitempty"`
	Actor     string                `json:"actor,omitempty"`
	Role      Role                  `json:"role,omitempty"`
	RequestID string                `json:"request_id,omitempty"`
}

func drainAllAuditResult(status int, err error) string {
	switch {
	case err == nil:
		return AuditResultSuccess
	case errors.Is(err, runtime.ErrClosed):
		return "closed"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "incomplete"
	case status >= 400:
		return AuditResultFailure
	default:
		return "partial"
	}
}

// handleDrainAll 触发本节点当前持有账号的节点级 drain（#430）。
func (s *Server) handleDrainAll(w http.ResponseWriter, r *http.Request) {
	s.handleMutation(w, r, mutation{
		Action:   "drain_all",
		Target:   "node/" + s.cfg.Node,
		Required: RoleOperator,
		Timeout:  s.cfg.DrainTimeout,
		AuditResult: func(status int, err error) string {
			return drainAllAuditResult(status, err)
		},
		Run: func(ctx context.Context, _ *http.Request, actor Actor, requestID string) (int, any, error) {
			resp := DrainAllResponse{Actor: actor.Name, Role: actor.Role, RequestID: requestID}
			if s.cfg.DrainAll == nil {
				err := NotFoundf("drain-all endpoint is not enabled")
				resp.Error = err.Error()
				return http.StatusNotFound, resp, err
			}
			results, err := s.cfg.DrainAll(ctx)
			if results == nil {
				results = []runtime.DrainResult{}
			}
			resp.Results = results
			resp.Count = len(results)
			status := http.StatusOK
			if err != nil {
				status = http.StatusInternalServerError
				if errors.Is(err, runtime.ErrClosed) {
					status = http.StatusConflict
				} else if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
					status = http.StatusRequestTimeout
				}
				message := s.scrubTokens(err.Error())
				resp.Error = message
				resp.Errors = []string{message}
			}
			return status, resp, err
		},
	})
}

// PlacementReloadResponse 是 POST /api/v1/placement/reload 的响应（#430）。
type PlacementReloadResponse struct {
	Applied   bool                    `json:"applied"`
	Policy    runtime.PlacementPolicy `json:"policy"`
	Error     string                  `json:"error,omitempty"`
	Actor     string                  `json:"actor,omitempty"`
	Role      Role                    `json:"role,omitempty"`
	RequestID string                  `json:"request_id,omitempty"`
}

// handlePlacementReload 从最新已接受配置重载 placement 策略（owner，#430）。
func (s *Server) handlePlacementReload(w http.ResponseWriter, r *http.Request) {
	s.handleMutation(w, r, mutation{
		Action:   "placement.reload",
		Target:   "placement",
		Required: RoleOwner,
		Timeout:  s.cfg.WriteTimeout,
		Run: func(ctx context.Context, _ *http.Request, actor Actor, requestID string) (int, any, error) {
			resp := PlacementReloadResponse{Actor: actor.Name, Role: actor.Role, RequestID: requestID}
			if s.cfg.PlacementReload == nil {
				err := NotFoundf("placement reload is not enabled")
				resp.Error = err.Error()
				return http.StatusNotFound, resp, err
			}
			policy, err := s.cfg.PlacementReload(ctx)
			if err != nil {
				status, code := statusForError(err)
				if code == "internal" || code == "conflict" {
					status = http.StatusConflict
					code = "placement_rejected"
				}
				resp.Error = s.scrubTokens(err.Error())
				return status, errorResponse{Error: resp.Error, Code: code, RequestID: requestID}, err
			}
			policy = s.redactPlacementPolicy(policy)
			resp.Policy = policy
			resp.Applied = true
			return http.StatusOK, resp, nil
		},
	})
}

// PlacementRebalanceResponse 是 POST /api/v1/placement/rebalance 的响应（#430）。
type PlacementRebalanceResponse struct {
	Result    runtime.PlacementRebalanceResult `json:"result"`
	DryRun    bool                             `json:"dry_run"`
	Error     string                           `json:"error,omitempty"`
	Actor     string                           `json:"actor,omitempty"`
	Role      Role                             `json:"role,omitempty"`
	RequestID string                           `json:"request_id,omitempty"`
}

// maxPlacementRebalanceBody 是 rebalance JSON 请求体上限。
const maxPlacementRebalanceBody = 64 << 10

var errPlacementRebalanceBodyTooLarge = errors.New("placement rebalance body exceeds 64 KiB")

// parsePlacementRebalanceDryRunQuery 解析 query 中的 dry_run（兼容旧语义）。
func parsePlacementRebalanceDryRunQuery(values url.Values) (dryRun bool, present bool, err error) {
	raw, ok := values["dry_run"]
	if !ok {
		return true, false, nil
	}
	if len(raw) != 1 {
		return false, true, Invalidf("dry_run must be specified once")
	}
	switch strings.ToLower(strings.TrimSpace(raw[0])) {
	case "", "true", "1", "yes":
		return true, true, nil
	case "false", "0", "no":
		return false, true, nil
	default:
		return false, true, Invalidf("dry_run must be true or false")
	}
}

// parsePlacementRebalanceBody 严格解析可选的 JSON body。
//
// 仅允许 `{"dry_run": <bool>}`；空 body 视为未指定，非对象、未知字段、重复字段、
// 非布尔值或超过大小上限均拒绝（#919）。
func parsePlacementRebalanceBody(r *http.Request) (dryRun *bool, status int, err error) {
	if r.Body == nil {
		return nil, 0, nil
	}
	raw, readErr := io.ReadAll(io.LimitReader(r.Body, maxPlacementRebalanceBody+1))
	if readErr != nil {
		return nil, http.StatusBadRequest, Invalidf("read rebalance body: %v", readErr)
	}
	if len(raw) > maxPlacementRebalanceBody {
		return nil, http.StatusRequestEntityTooLarge, errPlacementRebalanceBodyTooLarge
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, 0, nil
	}
	var fields map[string]jsonx.RawMessage
	if err := jsonx.Unmarshal(raw, &fields); err != nil {
		return nil, http.StatusBadRequest, Invalidf("rebalance body must be a JSON object: %v", err)
	}
	if fields == nil {
		return nil, http.StatusBadRequest, Invalidf("rebalance body must be a JSON object")
	}
	var unknown []string
	for key := range fields {
		if key != "dry_run" {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return nil, http.StatusBadRequest, Invalidf("unknown field %q in rebalance body", unknown[0])
	}
	rawValue, ok := fields["dry_run"]
	if !ok {
		return nil, 0, nil
	}
	switch string(bytes.TrimSpace(rawValue)) {
	case "true":
		value := true
		return &value, 0, nil
	case "false":
		value := false
		return &value, 0, nil
	default:
		return nil, http.StatusBadRequest, Invalidf("dry_run in rebalance body must be a JSON boolean")
	}
}

func rebalanceBodyError(status int, err error, requestID string) (int, errorResponse, error) {
	code := "invalid"
	if status == http.StatusRequestEntityTooLarge {
		code = "request_too_large"
	}
	return status, errorResponse{Error: err.Error(), Code: code, RequestID: requestID}, err
}

// handlePlacementRebalance 执行一次 placement 评估/再平衡（支持 dry_run）。
//
// dry_run 解析规则（#919，文档同 WRITE_API/TOP_TUI/DRAIN）：
//   - 默认 true（显式调用也必须显式请求执行 drain），避免误触迁移；
//   - query `dry_run=true|false`（兼容空值、1/0、yes/no，重复参数拒绝）或 JSON
//     body `{"dry_run": true|false}` 均可指定，显式值覆盖默认；
//   - query 与 body 同时提供时必须一致，冲突返回 400 invalid（不静默覆盖）；
//   - body 仅允许 dry_run 字段，非对象/未知字段/非布尔/超过 64KiB 在调用
//     PlacementRebalance 前拒绝（400/413）。
func (s *Server) handlePlacementRebalance(w http.ResponseWriter, r *http.Request) {
	s.handleMutation(w, r, mutation{
		Action:   "placement.rebalance",
		Target:   "placement",
		Required: RoleOperator,
		Timeout:  s.cfg.DrainTimeout,
		Run: func(ctx context.Context, req *http.Request, actor Actor, requestID string) (int, any, error) {
			queryDryRun, queryPresent, err := parsePlacementRebalanceDryRunQuery(req.URL.Query())
			if err != nil {
				return http.StatusBadRequest, errorResponse{Error: err.Error(), Code: "invalid", RequestID: requestID}, err
			}
			bodyDryRun, bodyStatus, err := parsePlacementRebalanceBody(req)
			if err != nil {
				return rebalanceBodyError(bodyStatus, err, requestID)
			}
			if queryPresent && bodyDryRun != nil && queryDryRun != *bodyDryRun {
				err := Invalidf("dry_run query and body disagree")
				return http.StatusBadRequest, errorResponse{Error: err.Error(), Code: "invalid", RequestID: requestID}, err
			}
			dryRun := true
			if queryPresent {
				dryRun = queryDryRun
			} else if bodyDryRun != nil {
				dryRun = *bodyDryRun
			}
			resp := PlacementRebalanceResponse{DryRun: dryRun, Actor: actor.Name, Role: actor.Role, RequestID: requestID}
			if s.cfg.PlacementRebalance == nil {
				err := NotFoundf("placement rebalance is not enabled")
				resp.Error = err.Error()
				return http.StatusNotFound, resp, err
			}
			result, err := s.cfg.PlacementRebalance(ctx, dryRun)
			result.GeneratedAt = s.now().UTC()
			result.Actions = s.redactPlacementActions(result.Actions)
			resp.Result = result
			resp.DryRun = result.DryRun
			status := http.StatusOK
			if err != nil {
				status = resumeStatus(err) // 与 resume 相同的错误映射（unknown/closed/timeout）
				if errors.Is(err, identity.ErrInvalidAccountRef) || errors.Is(err, runtime.ErrUnknownAccount) {
					status = http.StatusConflict
				}
				resp.Error = s.scrubTokens(err.Error())
			}
			return status, resp, err
		},
	})
}
