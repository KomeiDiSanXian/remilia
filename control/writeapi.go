package control

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// 写 API 使用的请求/响应头。
const (
	HeaderRequestID      = "X-Request-Id"
	HeaderIdempotencyKey = "Idempotency-Key"
	HeaderIdempotent     = "Idempotency-Replayed"
	// HeaderIfMatch 是配置写入/回滚/校验的乐观并发令牌（配置 revision 或 ETag）。
	HeaderIfMatch = "If-Match"

	maxIdempotencyKeyLen = 200
	maxFingerprintBody   = 1 << 20
)

var errRequestBodyTooLarge = errors.New("request body exceeds 1 MiB")

// OpErrorKind 是写操作回调的错误分类，决定 HTTP 状态码。
type OpErrorKind int

const (
	// OpInvalid 表示请求参数非法（400）。
	OpInvalid OpErrorKind = iota + 1
	// OpNotFound 表示账号/插件/会话/任务不存在（404）。
	OpNotFound
	// OpConflict 表示当前状态不允许该操作（409）。
	OpConflict
	// OpInternal 表示内部错误（500）。
	OpInternal
)

// OpError 把回调错误映射为稳定的 HTTP 语义。
type OpError struct {
	Kind OpErrorKind
	Err  error
}

// Error 实现 error。
func (e *OpError) Error() string {
	if e == nil || e.Err == nil {
		return "control: operation failed"
	}
	return e.Err.Error()
}

// Unwrap 支持 errors.Is/As。
func (e *OpError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Invalidf 构造 400 错误。
func Invalidf(format string, args ...any) error {
	return &OpError{Kind: OpInvalid, Err: fmt.Errorf(format, args...)}
}

// NotFoundf 构造 404 错误。
func NotFoundf(format string, args ...any) error {
	return &OpError{Kind: OpNotFound, Err: fmt.Errorf(format, args...)}
}

// Conflictf 构造 409 错误。
func Conflictf(format string, args ...any) error {
	return &OpError{Kind: OpConflict, Err: fmt.Errorf(format, args...)}
}

// Internalf 构造 500 错误。
func Internalf(format string, args ...any) error {
	return &OpError{Kind: OpInternal, Err: fmt.Errorf(format, args...)}
}

// statusForError 把回调错误映射为 HTTP 状态码与稳定的 code。
func statusForError(err error) (int, string) {
	var op *OpError
	switch {
	case errors.As(err, &op):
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
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return http.StatusRequestTimeout, "timeout"
	}
	return http.StatusInternalServerError, "internal"
}

type errorResponse struct {
	Error        string `json:"error"`
	Code         string `json:"code,omitempty"`
	Role         Role   `json:"role,omitempty"`
	RequiredRole Role   `json:"required_role,omitempty"`
	RequestID    string `json:"request_id,omitempty"`
}

// PluginAction 是插件写操作。
type PluginAction string

const (
	PluginReload  PluginAction = "reload"
	PluginEnable  PluginAction = "enable"
	PluginDisable PluginAction = "disable"
)

// PluginState 是插件写操作后的状态。
type PluginState struct {
	Name       string `json:"name"`
	Scope      string `json:"scope,omitempty"`
	Version    string `json:"version,omitempty"`
	Enabled    bool   `json:"enabled"`
	Loaded     bool   `json:"loaded"`
	Generation uint64 `json:"generation,omitempty"`
}

// FSMRef 定位一个多步会话。
type FSMRef struct {
	Account identity.AccountRef `json:"account"`
	Machine string              `json:"machine"`
	Chat    string              `json:"chat_id"`
	User    string              `json:"user_id,omitempty"`
}

// FSMCancelResult 是取消会话的结果。
type FSMCancelResult struct {
	Account  identity.AccountRef `json:"account"`
	Machine  string              `json:"machine"`
	Chat     string              `json:"chat_id"`
	User     string              `json:"user_id,omitempty"`
	Canceled bool                `json:"canceled"`
}

// JobAction 是定时任务写操作。
type JobAction string

const (
	JobRun    JobAction = "run"
	JobCancel JobAction = "cancel"
)

// JobRef 定位一个账号级定时任务。
type JobRef struct {
	Account identity.AccountRef `json:"account"`
	Job     string              `json:"job"`
}

// JobState 是任务状态快照（读/写端点共用；#431 追加持久化/调度字段）。
type JobState struct {
	Name         string        `json:"name"`
	Kind         string        `json:"kind,omitempty"`
	Schedule     string        `json:"schedule,omitempty"`
	Timezone     string        `json:"timezone,omitempty"`
	Jitter       time.Duration `json:"jitter,omitempty"`
	Singleton    bool          `json:"singleton,omitempty"`
	MissedPolicy string        `json:"missed_policy,omitempty"`
	MaxBackfill  int           `json:"max_backfill,omitempty"`
	State        string        `json:"state,omitempty"`
	Next         time.Time     `json:"next,omitzero"`
	Running      bool          `json:"running"`
	Removed      bool          `json:"removed"`
	Canceled     bool          `json:"canceled"`
	Attempts     int           `json:"attempts,omitempty"`
	Runs         int64         `json:"runs"`
	Failures     int64         `json:"failures"`
	Skips        int64         `json:"skips,omitempty"`
	HasRun       bool          `json:"has_run,omitempty"`
	LastSuccess  bool          `json:"last_success,omitempty"`
	LastStart    time.Time     `json:"last_start,omitzero"`
	LastEnd      time.Time     `json:"last_end,omitzero"`
	LastDuration time.Duration `json:"last_duration,omitempty"`
	LastError    string        `json:"last_error,omitempty"`
}

// JobRecord 是统一的执行历史记录（scheduler/job 两种来源字段归一化）。
type JobRecord struct {
	Run         int64         `json:"run,omitempty"`
	Start       time.Time     `json:"start"`
	End         time.Time     `json:"end"`
	ScheduledAt time.Time     `json:"scheduled_at,omitzero"`
	Duration    time.Duration `json:"duration,omitempty"`
	Attempts    int           `json:"attempts,omitempty"`
	Success     bool          `json:"success"`
	Skipped     bool          `json:"skipped,omitempty"`
	Interrupted bool          `json:"interrupted,omitempty"`
	Error       string        `json:"error,omitempty"`
}

// ConfigReloadResult 是手动配置重载的结果。
type ConfigReloadResult struct {
	Applied                bool         `json:"applied"`
	AppliedSections        []string     `json:"applied_sections,omitempty"`
	AppliedPlugins         []string     `json:"applied_plugins,omitempty"`
	RestartRequired        []string     `json:"restart_required,omitempty"`
	RestartRequiredPlugins []string     `json:"restart_required_plugins,omitempty"`
	RestartDiagnostics     []string     `json:"restart_diagnostics,omitempty"`
	Status                 ReloadStatus `json:"status"`
}

// MutationResponse 是所有写端点的统一响应信封。
type MutationResponse struct {
	Action         string                `json:"action"`
	Target         string                `json:"target,omitempty"`
	Actor          string                `json:"actor"`
	Role           Role                  `json:"role"`
	RequestID      string                `json:"request_id"`
	Plugin         *PluginState          `json:"plugin,omitempty"`
	FSM            *FSMCancelResult      `json:"fsm,omitempty"`
	Job            *JobState             `json:"job,omitempty"`
	Config         *ConfigReloadResult   `json:"config,omitempty"`
	ConfigWrite    *ConfigWriteResult    `json:"config_write,omitempty"`
	ConfigValidate *ConfigValidateResult `json:"config_validate,omitempty"`
	ConfigRollback *ConfigRollbackResult `json:"config_rollback,omitempty"`
	Error          string                `json:"error,omitempty"`
}

// mutation 描述一次写请求的执行与审计语义。
type mutation struct {
	Action   string
	Target   string
	Account  identity.AccountRef
	Required Role
	// Timeout 覆盖 Config.WriteTimeout；0 表示使用全局默认。
	Timeout time.Duration
	// Run 执行副作用；返回值用于序列化响应，error 只用于审计与状态映射。
	Run func(ctx context.Context, r *http.Request, actor Actor, requestID string) (int, any, error)
	// AuditResult 可覆盖默认的 success/failure/conflict/timeout/denied 映射。
	AuditResult func(status int, err error) string
	// AuditExtra 可选；在业务执行结束、审计落盘前补充结构化字段（例如
	// config.write 的脱敏差异摘要）。403/幂等冲突等未进入 Run 的路径不会调用。
	AuditExtra func(event *AuditEvent, status int, err error)
}

type keyLock struct {
	mu   sync.Mutex
	refs int
}

// handleMutation 负责鉴权、幂等、审计与响应序列化。
func (s *Server) handleMutation(w http.ResponseWriter, r *http.Request, m mutation) {
	actor, ok := ActorFromContext(r.Context())
	if !ok {
		// 正常路径由 auth 中间件注入；这里保持 fail-closed。
		writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "unauthorized", Code: "unauthorized"})
		return
	}
	requestID := s.requestID(r)
	w.Header().Set(HeaderRequestID, requestID)
	w.Header().Set("Cache-Control", "no-store")
	if !actor.Role.Allows(m.Required) {
		s.audit(AuditEvent{
			Action: m.Action, Target: m.Target, Account: m.Account,
			Actor: actor.Name, Role: actor.Role, RemoteAddr: r.RemoteAddr,
			RequestID: requestID, Result: AuditResultDenied, Status: http.StatusForbidden,
			Error: fmt.Sprintf("role %s requires %s", actor.Role, m.Required),
		})
		writeJSON(w, http.StatusForbidden, errorResponse{
			Error: "forbidden", Code: "forbidden", Role: actor.Role,
			RequiredRole: m.Required, RequestID: requestID,
		})
		return
	}

	key := strings.TrimSpace(r.Header.Get(HeaderIdempotencyKey))
	if key == "" {
		s.executeMutation(w, r, m, actor, requestID, "", "")
		return
	}
	if !validIdempotencyKey(key) {
		s.audit(AuditEvent{
			Action: m.Action, Target: m.Target, Account: m.Account,
			Actor: actor.Name, Role: actor.Role, RemoteAddr: r.RemoteAddr,
			RequestID: requestID, Result: AuditResultFailure, Status: http.StatusBadRequest,
			Error: "invalid Idempotency-Key",
		})
		writeJSON(w, http.StatusBadRequest, errorResponse{
			Error: "Idempotency-Key must be 1-200 printable non-space characters",
			Code:  "invalid", RequestID: requestID,
		})
		return
	}

	unlock := s.lockIdempotencyKey(key)
	defer unlock()
	fingerprint, err := requestFingerprint(r)
	if err != nil {
		s.audit(AuditEvent{
			Action: m.Action, Target: m.Target, Account: m.Account,
			Actor: actor.Name, Role: actor.Role, RemoteAddr: r.RemoteAddr,
			RequestID: requestID, Result: AuditResultFailure, Status: http.StatusRequestEntityTooLarge,
			IdempotencyKey: key, Error: err.Error(),
		})
		writeJSON(w, http.StatusRequestEntityTooLarge, errorResponse{
			Error: err.Error(), Code: "request_too_large", RequestID: requestID,
		})
		return
	}
	if record, found := s.cfg.Idempotency.Get(key); found {
		if record.RequestHash != fingerprint {
			s.audit(AuditEvent{
				Action: m.Action, Target: m.Target, Account: m.Account,
				Actor: actor.Name, Role: actor.Role, RemoteAddr: r.RemoteAddr,
				RequestID: requestID, Result: AuditResultConflict, Status: http.StatusConflict,
				IdempotencyKey: key,
				Error:          "Idempotency-Key reused with a different request",
			})
			writeJSON(w, http.StatusConflict, errorResponse{
				Error: "Idempotency-Key was already used for a different request",
				Code:  "idempotency_conflict", RequestID: requestID,
			})
			return
		}
		w.Header().Set(HeaderIdempotent, "true")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(record.Status)
		_, _ = io.WriteString(w, record.Body)
		s.audit(AuditEvent{
			Action: m.Action, Target: m.Target, Account: m.Account,
			Actor: actor.Name, Role: actor.Role, RemoteAddr: r.RemoteAddr,
			RequestID: requestID, Result: AuditResultReplayed, Status: record.Status,
			IdempotencyKey: key,
		})
		return
	}
	s.executeMutation(w, r, m, actor, requestID, key, fingerprint)
}

func (s *Server) executeMutation(w http.ResponseWriter, r *http.Request, m mutation, actor Actor, requestID, key, fingerprint string) {
	started := time.Now()
	timeout := m.Timeout
	if timeout <= 0 {
		timeout = s.cfg.WriteTimeout
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	status, payload, opErr := runMutation(ctx, r, m, actor, requestID)
	if status <= 0 {
		status = http.StatusOK
	}
	raw, err := jsonx.Marshal(payload)
	if err != nil {
		status = http.StatusInternalServerError
		raw, _ = jsonx.Marshal(errorResponse{Error: "encode response", Code: "internal", RequestID: requestID})
		if opErr == nil {
			opErr = err
		}
	}
	if opErr == nil && status >= http.StatusBadRequest {
		opErr = errors.New(http.StatusText(status))
	}
	// 只缓存确定性的结果：5xx/超时可能已经部分执行，缓存后会让重试永远拿到旧错误。
	if key != "" && status < http.StatusInternalServerError &&
		status != http.StatusRequestTimeout && status != http.StatusGatewayTimeout {
		record := IdempotencyRecord{
			Key:         key,
			RequestHash: fingerprint,
			Status:      status,
			Body:        string(raw),
			BodyHash:    hashString(string(raw)),
			CreatedAt:   time.Now().UTC(),
		}
		if err := s.cfg.Idempotency.Put(record); err != nil {
			// 幂等存储失败不应改变已经完成的业务结果，但必须留下痕迹。
			opErr = errors.Join(opErr, fmt.Errorf("persist idempotency record: %w", err))
		}
	}

	result := auditResultFor(status)
	if m.AuditResult != nil {
		result = m.AuditResult(status, opErr)
	}
	event := AuditEvent{
		Action: m.Action, Target: m.Target, Account: m.Account,
		Actor: actor.Name, Role: actor.Role, RemoteAddr: r.RemoteAddr,
		RequestID: requestID, Result: result, Status: status,
		IdempotencyKey: key,
		DurationMS:     time.Since(started).Milliseconds(),
	}
	if opErr != nil {
		event.Error = opErr.Error()
	}
	if m.AuditExtra != nil {
		m.AuditExtra(&event, status, opErr)
	}
	s.audit(event)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

// runMutation 隔离回调 panic，避免一个插件/任务故障拖垮整个 admin server。
func runMutation(ctx context.Context, r *http.Request, m mutation, actor Actor, requestID string) (status int, payload any, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			status = http.StatusInternalServerError
			payload = errorResponse{
				Error: fmt.Sprintf("admin mutation panicked: %v", recovered),
				Code:  "internal", RequestID: requestID,
			}
			err = fmt.Errorf("admin mutation panic: %v", recovered)
		}
	}()
	return m.Run(ctx, r, actor, requestID)
}

func auditResultFor(status int) string {
	switch {
	case status >= 200 && status < 300:
		return AuditResultSuccess
	case status == http.StatusUnauthorized:
		return AuditResultUnauthorized
	case status == http.StatusForbidden:
		return AuditResultDenied
	case status == http.StatusConflict:
		return AuditResultConflict
	case status == http.StatusRequestTimeout, status == http.StatusGatewayTimeout:
		return AuditResultTimeout
	default:
		return AuditResultFailure
	}
}

func (s *Server) lockIdempotencyKey(key string) func() {
	s.keyMu.Lock()
	if s.keyLocks == nil {
		s.keyLocks = make(map[string]*keyLock)
	}
	lock := s.keyLocks[key]
	if lock == nil {
		lock = &keyLock{}
		s.keyLocks[key] = lock
	}
	lock.refs++
	s.keyMu.Unlock()

	lock.mu.Lock()
	return func() {
		lock.mu.Unlock()
		s.keyMu.Lock()
		lock.refs--
		if lock.refs == 0 && s.keyLocks[key] == lock {
			delete(s.keyLocks, key)
		}
		s.keyMu.Unlock()
	}
}

func validIdempotencyKey(key string) bool {
	if key == "" || len(key) > maxIdempotencyKeyLen {
		return false
	}
	for i := 0; i < len(key); i++ {
		if key[i] < 0x21 || key[i] > 0x7e {
			return false
		}
	}
	return true
}

// requestFingerprint 生成与方法/路径/查询/请求体绑定的稳定指纹。
//
// 最多读取 1MiB 请求体并把 body 还给 handler；超过上限时拒绝请求，避免截断
// 请求体后把不同请求映射成同一个指纹。
func requestFingerprint(r *http.Request) (string, error) {
	var body []byte
	if r.Body != nil {
		var err error
		body, err = io.ReadAll(io.LimitReader(r.Body, maxFingerprintBody+1))
		if err != nil {
			return "", fmt.Errorf("read request body: %w", err)
		}
		if len(body) > maxFingerprintBody {
			return "", errRequestBodyTooLarge
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	var builder strings.Builder
	builder.WriteString(r.Method)
	builder.WriteByte(0)
	builder.WriteString(r.URL.EscapedPath())
	builder.WriteByte(0)
	builder.WriteString(r.URL.Query().Encode())
	builder.WriteByte(0)
	builder.WriteString(r.Header.Get(HeaderIfMatch))
	builder.WriteByte(0)
	builder.WriteString(strconv.FormatInt(r.ContentLength, 10))
	builder.WriteByte(0)
	builder.Write(body)
	return hashString(builder.String()), nil
}

// requestID 复用合法的客户端 X-Request-Id，否则生成一个。
func (s *Server) requestID(r *http.Request) string {
	if id := strings.TrimSpace(r.Header.Get(HeaderRequestID)); id != "" && len(id) <= 128 && printableASCII(id) {
		return id
	}
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err == nil {
		return "req-" + hex.EncodeToString(raw[:])
	}
	return fmt.Sprintf("req-%d", time.Now().UnixNano())
}

func printableASCII(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] < 0x21 || value[i] > 0x7e {
			return false
		}
	}
	return true
}

// pluginHandler 返回 POST /api/v1/plugins/{name}/{action} 的处理器。
func (s *Server) pluginHandler(action PluginAction) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimSpace(r.PathValue("name"))
		accountRaw := strings.TrimSpace(r.URL.Query().Get("account"))
		target := "plugin/" + name
		if accountRaw != "" {
			target += "?account=" + accountRaw
		}
		s.handleMutation(w, r, mutation{
			Action:   "plugin." + string(action),
			Target:   target,
			Required: RoleOperator,
			Run: func(ctx context.Context, _ *http.Request, actor Actor, requestID string) (int, any, error) {
				if name == "" {
					err := Invalidf("plugin name is required")
					return http.StatusBadRequest, errorResponse{Error: err.Error(), Code: "invalid", RequestID: requestID}, err
				}
				account, err := identity.ParseKey(accountRaw)
				if err != nil {
					status, code := statusForError(err)
					if status == http.StatusInternalServerError {
						status, code = http.StatusBadRequest, "invalid"
					}
					return status, errorResponse{Error: "account query: " + err.Error(), Code: code, RequestID: requestID}, err
				}
				state, err := s.cfg.Plugins(ctx, account, action, name)
				if err != nil {
					status, code := statusForError(err)
					return status, errorResponse{Error: err.Error(), Code: code, RequestID: requestID}, err
				}
				return http.StatusOK, MutationResponse{
					Action: "plugin." + string(action), Target: "plugin/" + name + "?account=" + account.Key(),
					Actor: actor.Name, Role: actor.Role, RequestID: requestID, Plugin: &state,
				}, nil
			},
		})
	}
}

// accountFromPath 解析两种路径形态：
//   - 规范形态：/api/v1/.../{tenant}/{platform}/{account}/...；
//   - v1 兼容形态：/api/v1/.../{account}/...，account 为 URL 转义后的三段 key。
func accountFromPath(r *http.Request) identity.AccountRef {
	account := identity.AccountRef{
		Tenant:   r.PathValue("tenant"),
		Platform: r.PathValue("platform"),
		Account:  r.PathValue("account"),
	}
	if account.Tenant == "" && account.Platform == "" {
		if parsed, err := identity.ParseKey(account.Account); err == nil {
			return parsed
		}
	}
	return account
}

// fsmCancelHandler 处理 POST /api/v1/fsm/{tenant}/{platform}/{account}/{machine}/{chat}/{user}/cancel。
func (s *Server) fsmCancelHandler(w http.ResponseWriter, r *http.Request) {
	account := accountFromPath(r)
	ref := FSMRef{
		Account: account,
		Machine: r.PathValue("machine"),
		Chat:    r.PathValue("chat"),
		User:    emptyPlaceholder(r.PathValue("user")),
	}
	s.handleMutation(w, r, mutation{
		Action:   "fsm.cancel",
		Target:   "fsm/" + account.Key() + "/" + ref.Machine + "/" + ref.Chat + "/" + ref.User,
		Account:  account,
		Required: RoleOperator,
		Run: func(ctx context.Context, _ *http.Request, actor Actor, requestID string) (int, any, error) {
			if err := account.Validate(); err != nil {
				return http.StatusBadRequest, errorResponse{Error: err.Error(), Code: "invalid", RequestID: requestID}, err
			}
			if ref.Machine == "" || ref.Chat == "" {
				err := Invalidf("machine and chat are required")
				return http.StatusBadRequest, errorResponse{Error: err.Error(), Code: "invalid", RequestID: requestID}, err
			}
			if err := s.cfg.FSMCancel(ctx, ref); err != nil {
				status, code := statusForError(err)
				return status, errorResponse{Error: err.Error(), Code: code, RequestID: requestID}, err
			}
			return http.StatusOK, MutationResponse{
				Action: "fsm.cancel", Target: "fsm/" + account.Key() + "/" + ref.Machine + "/" + ref.Chat + "/" + ref.User,
				Actor: actor.Name, Role: actor.Role, RequestID: requestID,
				FSM: &FSMCancelResult{Account: account, Machine: ref.Machine, Chat: ref.Chat, User: ref.User, Canceled: true},
			}, nil
		},
	})
}

// jobHandler 处理 POST /api/v1/jobs/{rest...}，其中 rest 的最后一段是 run 或 cancel。
//
// rest 支持两种账号形态：
//   - 规范形态：tenant/platform/account/<job...>/run；
//   - v1 兼容形态：<account 转义段>/<job...>/run（PathValue 会先解码，因此看起来
//     与规范形态相同）。
func (s *Server) jobHandler(w http.ResponseWriter, r *http.Request) {
	account, job, actionRaw := parseJobPath(r.PathValue("rest"))
	action := JobAction(actionRaw)
	s.handleMutation(w, r, mutation{
		Action:   "job." + actionRaw,
		Target:   "job/" + account.Key() + "/" + job,
		Account:  account,
		Required: RoleOperator,
		Run: func(ctx context.Context, _ *http.Request, actor Actor, requestID string) (int, any, error) {
			if err := account.Validate(); err != nil {
				return http.StatusBadRequest, errorResponse{Error: err.Error(), Code: "invalid", RequestID: requestID}, err
			}
			if job == "" {
				err := Invalidf("job name is required")
				return http.StatusBadRequest, errorResponse{Error: err.Error(), Code: "invalid", RequestID: requestID}, err
			}
			if action != JobRun && action != JobCancel {
				err := NotFoundf("unknown job action %q (run|cancel)", actionRaw)
				return http.StatusNotFound, errorResponse{Error: err.Error(), Code: "not_found", RequestID: requestID}, err
			}
			state, err := s.cfg.JobAction(ctx, JobRef{Account: account, Job: job}, action)
			if err != nil {
				status, code := statusForError(err)
				return status, errorResponse{Error: err.Error(), Code: code, RequestID: requestID}, err
			}
			return http.StatusOK, MutationResponse{
				Action: "job." + string(action), Target: "job/" + account.Key() + "/" + job,
				Actor: actor.Name, Role: actor.Role, RequestID: requestID, Job: &state,
			}, nil
		},
	})
}

// parseJobPath 从 rest 中解析账号、任务名与动作。
//
// 先按规范形态取前三段作为账号；再尝试把第一段当作完整账号 key（v1 兼容形态）。
// 账号 key 在 PathValue 中已解码，所以转义形态最终也会走规范分支。
func parseJobPath(raw string) (identity.AccountRef, string, string) {
	raw = strings.Trim(raw, "/")
	index := strings.LastIndex(raw, "/")
	if index <= 0 {
		return identity.AccountRef{}, "", ""
	}
	body, action := raw[:index], raw[index+1:]
	parts := strings.Split(body, "/")
	if len(parts) >= 4 {
		if account, err := identity.ParseKey(strings.Join(parts[:3], "/")); err == nil {
			return account, strings.Join(parts[3:], "/"), action
		}
	}
	if len(parts) >= 2 {
		if account, err := identity.ParseKey(parts[0]); err == nil {
			return account, strings.Join(parts[1:], "/"), action
		}
	}
	return identity.AccountRef{}, "", action
}

// configReloadHandler 处理 POST /api/v1/config/reload（owner）。
func (s *Server) configReloadHandler(w http.ResponseWriter, r *http.Request) {
	var (
		captured  ConfigReloadResult
		hasResult bool
	)
	s.handleMutation(w, r, mutation{
		Action:   "config.reload",
		Target:   "config",
		Required: RoleOwner,
		AuditExtra: func(event *AuditEvent, _ int, _ error) {
			if !hasResult {
				return
			}
			event.Config = &ConfigAudit{
				Applied:                captured.Applied,
				AppliedSections:        append([]string(nil), captured.AppliedSections...),
				AppliedPlugins:         append([]string(nil), captured.AppliedPlugins...),
				RestartRequired:        append([]string(nil), captured.RestartRequired...),
				RestartRequiredPlugins: append([]string(nil), captured.RestartRequiredPlugins...),
				RestartDiagnostics:     append([]string(nil), captured.RestartDiagnostics...),
			}
		},
		Run: func(ctx context.Context, _ *http.Request, actor Actor, requestID string) (int, any, error) {
			result, err := s.cfg.ConfigReload(ctx)
			s.redactConfigReloadResult(&result)
			captured = result
			hasResult = true
			if err != nil {
				status, code := statusForError(err)
				if code == "timeout" {
					return status, errorResponse{Error: err.Error(), Code: code, RequestID: requestID}, err
				}
				// 读取/解析/校验失败都不会应用新配置；对调用方统一是“被拒绝”，
				// 用 409 让客户端可以修正文件后重试。
				return http.StatusConflict, errorResponse{
					Error: s.scrubTokens(err.Error()), Code: "config_rejected", RequestID: requestID,
				}, err
			}
			return http.StatusOK, MutationResponse{
				Action: "config.reload", Target: "config",
				Actor: actor.Name, Role: actor.Role, RequestID: requestID, Config: &result,
			}, nil
		},
	})
}

// logsHandler 处理 GET /api/v1/logs。
func (s *Server) logsHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(HeaderRequestID, s.requestID(r))
	w.Header().Set("Cache-Control", "no-store")
	filter, err := parseAuditFilter(r.URL.Query())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: err.Error(), Code: "invalid"})
		return
	}
	events, err := s.cfg.AuditStore.Query(filter)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: s.scrubTokens(err.Error()), Code: "internal"})
		return
	}
	for i := range events {
		s.redactEvent(&events[i])
	}
	writeJSON(w, http.StatusOK, logsResponse{
		Node:        s.cfg.Node,
		GeneratedAt: s.now().UTC(),
		Filter:      filter,
		Events:      events,
	})
}

func emptyPlaceholder(value string) string {
	if value == "-" {
		return ""
	}
	return value
}
