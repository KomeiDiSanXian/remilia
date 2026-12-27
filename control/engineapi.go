package control

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

// EngineControl 把账号级 Engine 的只读查询和运行期启停/全局 Block 控制
// 适配到 control（#713）。实现方负责把 account 解析到具体账号的 Engine，
// 账号不存在/未运行时返回 NotFoundf（404），Engine 缺失返回 Internalf（500）。
type EngineControl interface {
	EngineCommands(ctx context.Context, account identity.AccountRef) ([]engine.CommandInfo, error)
	EngineMatcherStats(ctx context.Context, account identity.AccountRef) (engine.MatcherStats, error)
	EngineMatcherGroups(ctx context.Context, account identity.AccountRef) ([]engine.MatcherGroupInfo, error)
	SetEngineGroupEnabled(ctx context.Context, account identity.AccountRef, group string, enabled bool) error
	SetEngineGlobalBlock(ctx context.Context, account identity.AccountRef, block bool) error
}

// EngineCommandsResponse 是 GET /api/v1/accounts/{tenant}/{platform}/{account}/engine/commands 的响应。
type EngineCommandsResponse struct {
	PageMeta
	Account  identity.AccountRef  `json:"account"`
	Commands []engine.CommandInfo `json:"commands"`
}

// EngineMatchersResponse 是 GET /api/v1/accounts/{tenant}/{platform}/{account}/engine/matchers 的响应。
type EngineMatchersResponse struct {
	Node        string              `json:"node"`
	Account     identity.AccountRef `json:"account"`
	GeneratedAt time.Time           `json:"generated_at"`
	Stats       engine.MatcherStats `json:"stats"`
}

// EngineGroupsResponse 是 GET /api/v1/accounts/{tenant}/{platform}/{account}/engine/matchers/groups 的响应。
type EngineGroupsResponse struct {
	PageMeta
	Account identity.AccountRef       `json:"account"`
	Groups  []engine.MatcherGroupInfo `json:"groups"`
}

// EngineMutationResult 是 engine 组启停/全局 Block 写端点的响应体。
type EngineMutationResult struct {
	Account      identity.AccountRef `json:"account"`
	Group        string              `json:"group,omitempty"`
	GroupEnabled *bool               `json:"group_enabled,omitempty"`
	GlobalBlock  *bool               `json:"global_block,omitempty"`
}

func engineErrorStatus(err error) (int, string) {
	if _, ok := errors.AsType[*OpError](err); ok {
		return statusForError(err)
	}
	if errors.Is(err, identity.ErrInvalidAccountRef) {
		return http.StatusBadRequest, "invalid"
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return http.StatusRequestTimeout, "timeout"
	}
	return http.StatusInternalServerError, "internal"
}

func (s *Server) writeEngineReadError(w http.ResponseWriter, r *http.Request, err error) {
	status, code := engineErrorStatus(err)
	s.writeEngineErrorBody(w, r, status, code, err.Error())
}

func (s *Server) writeEngineErrorBody(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	requestID := s.requestID(r)
	w.Header().Set(HeaderRequestID, requestID)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, errorResponse{Error: message, Code: code, RequestID: requestID})
}

func (s *Server) engineAccount(w http.ResponseWriter, r *http.Request) (identity.AccountRef, bool) {
	account := accountFromPath(r)
	if err := account.Validate(); err != nil {
		s.writeEngineErrorBody(w, r, http.StatusBadRequest, "invalid", err.Error())
		return identity.AccountRef{}, false
	}
	return account, true
}

func (s *Server) handleEngineCommands(w http.ResponseWriter, r *http.Request) {
	account, ok := s.engineAccount(w, r)
	if !ok {
		return
	}
	params, err := parsePageParams(r, "engine-commands", "category")
	if err != nil {
		writeReadError(w, err)
		return
	}
	commands, err := s.cfg.Engine.EngineCommands(r.Context(), account)
	if err != nil {
		s.writeEngineReadError(w, r, err)
		return
	}
	if commands == nil {
		commands = []engine.CommandInfo{}
	}
	if category := params.Filters["category"]; category != "" {
		filtered := make([]engine.CommandInfo, 0, len(commands))
		for _, cmd := range commands {
			if cmd.Category == category {
				filtered = append(filtered, cmd)
			}
		}
		commands = filtered
	}
	page, next, err := paginate(commands, params, "engine-commands")
	if err != nil {
		writeReadError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, EngineCommandsResponse{
		PageMeta: s.pageMeta("engine-commands", params.Limit, len(page), next),
		Account:  account,
		Commands: page,
	})
}

func (s *Server) handleEngineMatchers(w http.ResponseWriter, r *http.Request) {
	account, ok := s.engineAccount(w, r)
	if !ok {
		return
	}
	stats, err := s.cfg.Engine.EngineMatcherStats(r.Context(), account)
	if err != nil {
		s.writeEngineReadError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, EngineMatchersResponse{
		Node:        s.cfg.Node,
		Account:     account,
		GeneratedAt: s.now().UTC(),
		Stats:       stats,
	})
}

func (s *Server) handleEngineGroups(w http.ResponseWriter, r *http.Request) {
	account, ok := s.engineAccount(w, r)
	if !ok {
		return
	}
	params, err := parsePageParams(r, "engine-groups")
	if err != nil {
		writeReadError(w, err)
		return
	}
	groups, err := s.cfg.Engine.EngineMatcherGroups(r.Context(), account)
	if err != nil {
		s.writeEngineReadError(w, r, err)
		return
	}
	if groups == nil {
		groups = []engine.MatcherGroupInfo{}
	}
	page, next, err := paginate(groups, params, "engine-groups")
	if err != nil {
		writeReadError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, EngineGroupsResponse{
		PageMeta: s.pageMeta("engine-groups", params.Limit, len(page), next),
		Account:  account,
		Groups:   page,
	})
}

func (s *Server) engineGroupHandler(enabled bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account := accountFromPath(r)
		group := strings.TrimSpace(r.PathValue("name"))
		action := "engine.group.disable"
		if enabled {
			action = "engine.group.enable"
		}
		target := "account/" + account.Key() + "/engine/group/" + group
		s.handleMutation(w, r, mutation{
			Action:   action,
			Target:   target,
			Account:  account,
			Required: RoleOperator,
			Run: func(ctx context.Context, _ *http.Request, actor Actor, requestID string) (int, any, error) {
				if err := account.Validate(); err != nil {
					return http.StatusBadRequest, errorResponse{Error: err.Error(), Code: "invalid", RequestID: requestID}, err
				}
				if group == "" {
					err := Invalidf("matcher group is required")
					return http.StatusBadRequest, errorResponse{Error: err.Error(), Code: "invalid", RequestID: requestID}, err
				}
				if s.cfg.Engine == nil {
					err := NotFoundf("engine endpoints are not enabled")
					return http.StatusNotFound, errorResponse{Error: err.Error(), Code: "not_found", RequestID: requestID}, err
				}
				if err := s.cfg.Engine.SetEngineGroupEnabled(ctx, account, group, enabled); err != nil {
					status, code := engineErrorStatus(err)
					return status, errorResponse{Error: err.Error(), Code: code, RequestID: requestID}, err
				}
				value := enabled
				result := &EngineMutationResult{Account: account, Group: group, GroupEnabled: &value}
				return http.StatusOK, MutationResponse{
					Action: action, Target: target, Actor: actor.Name, Role: actor.Role, RequestID: requestID, Engine: result,
				}, nil
			},
		})
	}
}

func (s *Server) engineGlobalHandler(block bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account := accountFromPath(r)
		action := "engine.global.disable"
		if block {
			action = "engine.global.enable"
		}
		target := "account/" + account.Key() + "/engine/global"
		s.handleMutation(w, r, mutation{
			Action:   action,
			Target:   target,
			Account:  account,
			Required: RoleOperator,
			Run: func(ctx context.Context, _ *http.Request, actor Actor, requestID string) (int, any, error) {
				if err := account.Validate(); err != nil {
					return http.StatusBadRequest, errorResponse{Error: err.Error(), Code: "invalid", RequestID: requestID}, err
				}
				if s.cfg.Engine == nil {
					err := NotFoundf("engine endpoints are not enabled")
					return http.StatusNotFound, errorResponse{Error: err.Error(), Code: "not_found", RequestID: requestID}, err
				}
				if err := s.cfg.Engine.SetEngineGlobalBlock(ctx, account, block); err != nil {
					status, code := engineErrorStatus(err)
					return status, errorResponse{Error: err.Error(), Code: code, RequestID: requestID}, err
				}
				value := block
				result := &EngineMutationResult{Account: account, GlobalBlock: &value}
				return http.StatusOK, MutationResponse{
					Action: action, Target: target, Actor: actor.Name, Role: actor.Role, RequestID: requestID, Engine: result,
				}, nil
			},
		})
	}
}
