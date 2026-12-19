package control

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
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

// handlePlacementRebalance 执行一次 placement 评估/再平衡（支持 dry_run）。
//
// dry_run 可通过 query `dry_run=true|false` 或 JSON body 指定；默认 true
// （显式调用也必须显式请求执行 drain），避免误触迁移。
func (s *Server) handlePlacementRebalance(w http.ResponseWriter, r *http.Request) {
	s.handleMutation(w, r, mutation{
		Action:   "placement.rebalance",
		Target:   "placement",
		Required: RoleOperator,
		Timeout:  s.cfg.DrainTimeout,
		Run: func(ctx context.Context, _ *http.Request, actor Actor, requestID string) (int, any, error) {
			dryRun := true
			if raw, ok := r.URL.Query()["dry_run"]; ok {
				if len(raw) != 1 {
					err := Invalidf("dry_run must be specified once")
					return http.StatusBadRequest, errorResponse{Error: err.Error(), Code: "invalid", RequestID: requestID}, err
				}
				switch strings.ToLower(strings.TrimSpace(raw[0])) {
				case "", "true", "1", "yes":
					dryRun = true
				case "false", "0", "no":
					dryRun = false
				default:
					err := Invalidf("dry_run must be true or false")
					return http.StatusBadRequest, errorResponse{Error: err.Error(), Code: "invalid", RequestID: requestID}, err
				}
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
