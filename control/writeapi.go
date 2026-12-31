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
	"slices"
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
	Next         time.Time     `json:"next,omitzero"`
	LastStart    time.Time     `json:"last_start,omitzero"`
	LastEnd      time.Time     `json:"last_end,omitzero"`
	Name         string        `json:"name"`
	Kind         string        `json:"kind,omitempty"`
	Schedule     string        `json:"schedule,omitempty"`
	Timezone     string        `json:"timezone,omitempty"`
	MissedPolicy string        `json:"missed_policy,omitempty"`
	State        string        `json:"state,omitempty"`
	LastError    string        `json:"last_error,omitempty"`
	Jitter       time.Duration `json:"jitter,omitempty"`
	MaxBackfill  int           `json:"max_backfill,omitempty"`
	Attempts     int           `json:"attempts,omitempty"`
	Runs         int64         `json:"runs"`
	Failures     int64         `json:"failures"`
	Skips        int64         `json:"skips,omitempty"`
	LastDuration time.Duration `json:"last_duration,omitempty"`
	Singleton    bool          `json:"singleton,omitempty"`
	Running      bool          `json:"running"`
	Removed      bool          `json:"removed"`
	Canceled     bool          `json:"canceled"`
	HasRun       bool          `json:"has_run,omitempty"`
	LastSuccess  bool          `json:"last_success,omitempty"`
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
	Engine         *EngineMutationResult `json:"engine,omitempty"`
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
	// RedactSecrets 可选；在审计与重放响应写出前额外替换的请求级秘密快照。
	// 插件 admin 路由匹配时记录当前配置密钥，避免插件在请求并发期间被禁用/
	// 重载后从当前注册表快照消失而导致审计或重放泄漏（#920）。
	RedactSecrets []string
}

// rawMutationResponse 是 mutation 回调直接产生的原始 HTTP 响应（目前用于插件
// admin 写路由）。非 nil 时 executeMutation 跳过 JSON 信封序列化，但保留状态、
// 响应头与正文，并继续执行脱敏、幂等记录/重放与审计。
type rawMutationResponse struct {
	Status int
	Header http.Header
	Body   []byte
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
		s.auditMutationEvent(m, AuditEvent{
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
		s.auditMutationEvent(m, AuditEvent{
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
	fingerprints, err := requestFingerprintsFor(r)
	if err != nil {
		s.auditMutationEvent(m, AuditEvent{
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
		if !fingerprints.matches(record.RequestHash) {
			s.auditMutationEvent(m, AuditEvent{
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
		s.applyReplayHeaders(w.Header(), record.Headers, m.RedactSecrets...)
		if w.Header().Get("Content-Type") == "" && len(record.Body) > 0 {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(record.Status)
		// 旧版本记录可能未脱敏；重放前再做一次兜底清洗，避免历史文件泄漏秘密。
		_, _ = io.WriteString(w, s.scrubMutationValue(record.Body, m.RedactSecrets))
		s.auditMutationEvent(m, AuditEvent{
			Action: m.Action, Target: m.Target, Account: m.Account,
			Actor: actor.Name, Role: actor.Role, RemoteAddr: r.RemoteAddr,
			RequestID: requestID, Result: AuditResultReplayed, Status: record.Status,
			IdempotencyKey: key,
		})
		return
	}
	s.executeMutation(w, r, m, actor, requestID, key, fingerprints.current)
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
	rawResp, isRaw := payload.(*rawMutationResponse)
	if rawResp == nil {
		isRaw = false
	}
	var raw []byte
	if isRaw {
		if rawResp.Status > 0 {
			status = rawResp.Status
		}
		for name, values := range rawResp.Header {
			if name == "" {
				continue
			}
			w.Header()[name] = append([]string(nil), values...)
		}
		w.Header().Set(HeaderRequestID, requestID)
		w.Header().Set("Cache-Control", "no-store")
		raw = append([]byte(nil), rawResp.Body...)
		raw = []byte(s.scrubMutationValue(string(raw), m.RedactSecrets))
	} else {
		// 先对结构化 payload 做预序列化脱敏，再做 JSON 转义变体兜底清洗；在线响应与
		// 幂等记录共用同一份已脱敏字节，确保落盘记录不含秘密（#919）。
		payload = s.redactPayload(payload)
		var err error
		raw, err = jsonx.Marshal(payload)
		if err != nil {
			status = http.StatusInternalServerError
			raw, _ = jsonx.Marshal(errorResponse{Error: "encode response", Code: "internal", RequestID: requestID})
			if opErr == nil {
				opErr = err
			}
		}
		raw = []byte(s.scrubTokens(string(raw)))
	}
	headers := s.captureReplayableResponseHeaders(w.Header(), m.RedactSecrets...)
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
			Headers:     headers,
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
	s.auditMutationEvent(m, event)

	if !isRaw {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

// auditMutationEvent 在写入审计前额外应用请求级秘密快照（#920）。
func (s *Server) auditMutationEvent(m mutation, event AuditEvent) {
	for _, secret := range m.RedactSecrets {
		if secret != "" {
			redactAuditEvent(&event, secret)
		}
	}
	s.audit(event)
}

// scrubMutationValue 用全局秘密与请求级秘密快照清洗字符串（#919/#920）。
func (s *Server) scrubMutationValue(value string, extraSecrets []string) string {
	value = s.scrubTokens(value)
	for _, secret := range extraSecrets {
		if secret != "" {
			value = redactValue(value, secret)
		}
	}
	return value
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

// replayableResponseHeaders 是幂等记录持久化并在重放时恢复的响应头白名单。
//
// 核心写端点会设置 ETag（配置写入/校验/回滚）；Location/Retry-After 为后续
// 写端点保留；Content-Type 用于插件 admin 原始响应（#920）在重放时保持首次
// 响应类型（旧记录缺少该字段时仍按 JSON 响应处理）。Cache-Control/X-Request-Id
// 始终由重放路径按当前请求重新生成，不写入记录。
var replayableResponseHeaders = []string{"ETag", "Location", "Retry-After", "Content-Type"}

func normalizeReplayableResponseHeader(name string) (string, bool) {
	for _, allowed := range replayableResponseHeaders {
		if strings.EqualFold(name, allowed) {
			return allowed, true
		}
	}
	return "", false
}

func sanitizeReplayHeaderValue(value string) string {
	value = strings.TrimSpace(value)
	value = strings.ReplaceAll(value, "\r", "")
	return strings.ReplaceAll(value, "\n", "")
}

// captureReplayableResponseHeaders 读取并脱敏白名单响应头，同时把脱敏值写回
// 在线响应，保证在线响应与幂等记录一致（#919/#920）。extraSecrets 为可选的
// 请求级秘密快照。
func (s *Server) captureReplayableResponseHeaders(header http.Header, extraSecrets ...string) map[string]string {
	var captured map[string]string
	for _, name := range replayableResponseHeaders {
		values := header.Values(name)
		if len(values) == 0 {
			continue
		}
		cleaned := sanitizeReplayHeaderValue(s.scrubMutationValue(strings.Join(values, ", "), extraSecrets))
		if cleaned == "" {
			continue
		}
		if captured == nil {
			captured = make(map[string]string, len(replayableResponseHeaders))
		}
		captured[name] = cleaned
		header.Set(name, cleaned)
	}
	return captured
}

// applyReplayHeaders 恢复幂等记录中的白名单响应头并再次脱敏（兼容旧记录）。
func (s *Server) applyReplayHeaders(header http.Header, saved map[string]string, extraSecrets ...string) {
	for name, value := range saved {
		allowed, ok := normalizeReplayableResponseHeader(name)
		if !ok {
			continue
		}
		cleaned := sanitizeReplayHeaderValue(s.scrubMutationValue(value, extraSecrets))
		if cleaned == "" {
			continue
		}
		header.Set(allowed, cleaned)
	}
}

// fingerprintDomainV2 是当前指纹预映像的域分隔前缀（#919）。
//
// 旧版指纹预映像以 HTTP 方法 token 开头（base + ContentLength + "\x00" + body）；
// 当前指纹以首字节 0x00 的域前缀开头，因此当前 body 无法构造出旧版预映像，反之亦然。
// 若去掉该前缀，body C = strconv.Itoa(len(B)) + "\x00" + B 会使 current(C) 与 legacy(B)
// 完全相同，导致不同请求体错误重放（review #946）。
const fingerprintDomainV2 = "\x00v2\x00"

// requestFingerprints 保存当前指纹与旧版本（包含 ContentLength）指纹候选。
//
// 旧版本记录在升级后 24h TTL 内仍可能存在于持久化文件；对同一方法/路径/查询/
// If-Match/请求体，兼容匹配旧帧指纹（含原始 Content-Length 或 chunked=-1），
// 避免升级后重试被误判为 idempotency_conflict（#919）。旧候选保持未加前缀的
// 旧格式，当前指纹加版本域前缀，二者预映像不会再碰撞。
type requestFingerprints struct {
	current string
	legacy  []string
}

func (f requestFingerprints) matches(hash string) bool {
	if hash == f.current {
		return true
	}
	return slices.Contains(f.legacy, hash)
}

// requestFingerprint 生成与方法/路径/查询/请求体绑定的稳定指纹。
//
// 指纹不包含 ContentLength/Transfer-Encoding 等传输分帧字段：语义等价的
// Content-Length 与 chunked 重试必须得到相同指纹（#919）。
// 最多读取 1MiB 请求体并把 body 还给 handler；超过上限时拒绝请求，避免截断
// 请求体后把不同请求映射成同一个指纹。
func requestFingerprint(r *http.Request) (string, error) {
	fingerprints, err := requestFingerprintsFor(r)
	if err != nil {
		return "", err
	}
	return fingerprints.current, nil
}

func requestFingerprintsFor(r *http.Request) (requestFingerprints, error) {
	var body []byte
	if r.Body != nil {
		var err error
		body, err = io.ReadAll(io.LimitReader(r.Body, maxFingerprintBody+1))
		if err != nil {
			return requestFingerprints{}, fmt.Errorf("read request body: %w", err)
		}
		if len(body) > maxFingerprintBody {
			return requestFingerprints{}, errRequestBodyTooLarge
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	var base strings.Builder
	base.WriteString(r.Method)
	base.WriteByte(0)
	base.WriteString(r.URL.EscapedPath())
	base.WriteByte(0)
	base.WriteString(r.URL.Query().Encode())
	base.WriteByte(0)
	base.WriteString(r.Header.Get(HeaderIfMatch))
	base.WriteByte(0)

	current := fingerprintDomainV2 + base.String() + string(body)
	legacy := make([]string, 0, 2)
	seen := make(map[string]struct{}, 2)
	for _, contentLength := range []int64{r.ContentLength, int64(len(body)), -1} {
		key := strconv.FormatInt(contentLength, 10)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		var builder strings.Builder
		builder.WriteString(base.String())
		builder.WriteString(key)
		builder.WriteByte(0)
		builder.Write(body)
		legacy = append(legacy, hashString(builder.String()))
	}
	return requestFingerprints{current: hashString(current), legacy: legacy}, nil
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

// accountFromPath 解析规范路径形态 /api/v1/.../{tenant}/{platform}/{account}/...。
func accountFromPath(r *http.Request) identity.AccountRef {
	return identity.AccountRef{
		Tenant:   r.PathValue("tenant"),
		Platform: r.PathValue("platform"),
		Account:  r.PathValue("account"),
	}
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
// rest 使用规范账号形态 tenant/platform/account/<job...>/run。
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

// parseJobPath 从 rest 中解析规范三段账号、任务名与动作。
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
