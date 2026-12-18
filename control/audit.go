package control

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// AuditEvent 是一条管理面写操作审计记录（#187）。
//
// 记录里只保存 token 的 Name/Role，永远不保存 token 本身；写入前还会用当前
// 规则表做一次脱敏，避免调用方误把凭据放进 target/error。
type AuditEvent struct {
	Action         string              `json:"action"`
	Target         string              `json:"target,omitempty"`
	Account        identity.AccountRef `json:"account,omitzero"`
	Actor          string              `json:"actor,omitempty"`
	Role           Role                `json:"role,omitempty"`
	RemoteAddr     string              `json:"remote_addr,omitempty"`
	RequestID      string              `json:"request_id,omitempty"`
	Result         string              `json:"result"`
	Status         int                 `json:"status,omitempty"`
	IdempotencyKey string              `json:"idempotency_key,omitempty"`
	DurationMS     int64               `json:"duration_ms,omitempty"`
	Error          string              `json:"error,omitempty"`
	// Config 是 config.write 的结构化审计摘要（段名 + 脱敏后的差异）；
	// 其他写操作为空。不得在其中写入完整配置或未脱敏的敏感值。
	Config *ConfigAudit `json:"config,omitempty"`
	At     time.Time    `json:"at"`
}

// 审计结果取值。
const (
	AuditResultSuccess      = "success"
	AuditResultFailure      = "failure"
	AuditResultDenied       = "denied"
	AuditResultUnauthorized = "unauthorized"
	AuditResultConflict     = "conflict"
	AuditResultTimeout      = "timeout"
	AuditResultReplayed     = "replayed"
)

// AuditFilter 是 GET /api/v1/logs 的筛选条件。
type AuditFilter struct {
	Actor  string    `json:"actor,omitempty"`
	Action string    `json:"action,omitempty"`
	Result string    `json:"result,omitempty"`
	Since  time.Time `json:"since,omitzero"`
	Until  time.Time `json:"until,omitzero"`
	Limit  int       `json:"limit,omitempty"`
}

const (
	defaultAuditLimit = 100
	maxAuditLimit     = 1000
	// maxAuditFileBytes 防止一次查询把超大审计文件整体读入内存；运维需要轮转文件。
	maxAuditFileBytes = 64 << 20
)

// AuditStore 是审计记录存储；Get 端只读查询，Append 端追加写入。
type AuditStore interface {
	Append(AuditEvent) error
	Query(AuditFilter) ([]AuditEvent, error)
}

// FileAuditLog 是节点级 JSONL 审计日志。
//
// 每次 Append 都按路径重新打开并 fsync，避免 logrotate 重命名文件后仍写旧 inode；
// 查询按最新在前返回。文件只追加，不会自动轮转，运维应使用 logrotate 或定期归档。
type FileAuditLog struct {
	mu     sync.Mutex
	path   string
	closed bool
}

// OpenFileAuditLog 打开（或创建）审计 JSONL 文件。
func OpenFileAuditLog(path string) (*FileAuditLog, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, errors.New("control: audit path is required")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("control: audit dir: %w", err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("control: open audit log: %w", err)
	}
	if err := file.Close(); err != nil {
		return nil, fmt.Errorf("control: close audit log: %w", err)
	}
	return &FileAuditLog{path: path}, nil
}

// Path 返回审计文件路径。
func (l *FileAuditLog) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// Append 追加一条审计记录。
func (l *FileAuditLog) Append(event AuditEvent) error {
	if l == nil {
		return errors.New("control: audit log is closed")
	}
	raw, err := jsonx.Marshal(event)
	if err != nil {
		return fmt.Errorf("control: encode audit event: %w", err)
	}
	raw = append(raw, '\n')
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return errors.New("control: audit log is closed")
	}
	file, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("control: open audit event: %w", err)
	}
	defer func() { _ = file.Close() }()
	if _, err := file.Write(raw); err != nil {
		return fmt.Errorf("control: write audit event: %w", err)
	}
	// 管理面写操作频率很低，逐条 fsync 保证崩溃后仍能追溯破坏性操作。
	if err := file.Sync(); err != nil {
		return fmt.Errorf("control: sync audit event: %w", err)
	}
	return nil
}

// Query 按筛选条件返回审计记录（最新在前）。
func (l *FileAuditLog) Query(filter AuditFilter) ([]AuditEvent, error) {
	if l == nil {
		return nil, errors.New("control: audit log is closed")
	}
	// 读期间持有写锁，避免与 Append 交错看到半行记录；管理面查询频率很低。
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil, errors.New("control: audit log is closed")
	}
	path := l.path
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("control: stat audit log: %w", err)
	}
	if info.Size() > maxAuditFileBytes {
		return nil, fmt.Errorf("control: audit log is larger than %d bytes; rotate it before querying", maxAuditFileBytes)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("control: read audit log: %w", err)
	}
	events := make([]AuditEvent, 0, strings.Count(string(raw), "\n"))
	for line := range bytes.SplitSeq(raw, []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var event AuditEvent
		if err := jsonx.Unmarshal(line, &event); err != nil {
			// 单行损坏不应让整个查询失败；损坏行也绝不会被当作有效记录返回。
			log.Printf("[audit] skip malformed record: %v", err)
			continue
		}
		events = append(events, event)
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = defaultAuditLimit
	}
	if limit > maxAuditLimit {
		limit = maxAuditLimit
	}
	out := make([]AuditEvent, 0, min(limit, len(events)))
	for i := len(events) - 1; i >= 0 && len(out) < limit; i-- {
		if filter.matches(events[i]) {
			out = append(out, events[i])
		}
	}
	return out, nil
}

// Close 关闭审计文件。
func (l *FileAuditLog) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	return nil
}

func (f AuditFilter) matches(event AuditEvent) bool {
	if f.Actor != "" && !strings.EqualFold(f.Actor, event.Actor) {
		return false
	}
	if f.Action != "" && !strings.EqualFold(f.Action, event.Action) {
		return false
	}
	if f.Result != "" && !strings.EqualFold(f.Result, event.Result) {
		return false
	}
	if !f.Since.IsZero() && event.At.Before(f.Since) {
		return false
	}
	if !f.Until.IsZero() && event.At.After(f.Until) {
		return false
	}
	return true
}

// parseAuditFilter 解析 /api/v1/logs 查询参数。
//
// since/until 接受 RFC3339 或 Unix 秒；limit 默认 100，上限 1000。
func parseAuditFilter(query map[string][]string) (AuditFilter, error) {
	get := func(key string) string {
		values := query[key]
		if len(values) == 0 {
			return ""
		}
		return strings.TrimSpace(values[0])
	}
	filter := AuditFilter{
		Actor:  get("actor"),
		Action: get("action"),
		Result: get("result"),
	}
	var err error
	if filter.Since, err = parseAuditTime(get("since")); err != nil {
		return AuditFilter{}, fmt.Errorf("since: %w", err)
	}
	if filter.Until, err = parseAuditTime(get("until")); err != nil {
		return AuditFilter{}, fmt.Errorf("until: %w", err)
	}
	if !filter.Since.IsZero() && !filter.Until.IsZero() && filter.Since.After(filter.Until) {
		return AuditFilter{}, errors.New("since must not be after until")
	}
	if raw := get("limit"); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit <= 0 {
			return AuditFilter{}, errors.New("limit must be a positive integer")
		}
		if limit > maxAuditLimit {
			limit = maxAuditLimit
		}
		filter.Limit = limit
	}
	return filter, nil
}

func parseAuditTime(raw string) (time.Time, error) {
	if raw == "" {
		return time.Time{}, nil
	}
	if seconds, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return time.Unix(seconds, 0).UTC(), nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, errors.New("must be RFC3339 or Unix seconds")
	}
	return parsed.UTC(), nil
}

const redactedValue = "[redacted]"

// redactEvent 用当前 token 规则表清洗字符串字段；只替换完整 token 值。
func (s *Server) redactEvent(event *AuditEvent) {
	for _, rule := range s.tokens {
		if rule.Token == "" {
			continue
		}
		event.Action = redactValue(event.Action, rule.Token)
		event.Target = redactValue(event.Target, rule.Token)
		event.Actor = redactValue(event.Actor, rule.Token)
		event.RemoteAddr = redactValue(event.RemoteAddr, rule.Token)
		event.RequestID = redactValue(event.RequestID, rule.Token)
		event.IdempotencyKey = redactValue(event.IdempotencyKey, rule.Token)
		event.Error = redactValue(event.Error, rule.Token)
		event.Account.Tenant = redactValue(event.Account.Tenant, rule.Token)
		event.Account.Platform = redactValue(event.Account.Platform, rule.Token)
		event.Account.Account = redactValue(event.Account.Account, rule.Token)
		if event.Config != nil {
			redactConfigAudit(event.Config, rule.Token)
		}
	}
}

func redactConfigAudit(audit *ConfigAudit, secret string) {
	if audit == nil || secret == "" {
		return
	}
	for i := range audit.ChangedSections {
		audit.ChangedSections[i] = redactValue(audit.ChangedSections[i], secret)
	}
	for i := range audit.AppliedSections {
		audit.AppliedSections[i] = redactValue(audit.AppliedSections[i], secret)
	}
	for i := range audit.RestartRequired {
		audit.RestartRequired[i] = redactValue(audit.RestartRequired[i], secret)
	}
	for i := range audit.Changes {
		audit.Changes[i].Path = redactValue(audit.Changes[i].Path, secret)
		audit.Changes[i].Previous = redactValue(audit.Changes[i].Previous, secret)
		audit.Changes[i].Current = redactValue(audit.Changes[i].Current, secret)
	}
}

func redactValue(value, secret string) string {
	if value == "" || secret == "" {
		return value
	}
	return strings.ReplaceAll(value, secret, redactedValue)
}

// logsResponse 是 GET /api/v1/logs 的响应。
type logsResponse struct {
	Node        string       `json:"node"`
	GeneratedAt time.Time    `json:"generated_at"`
	Filter      AuditFilter  `json:"filter"`
	Events      []AuditEvent `json:"events"`
}
