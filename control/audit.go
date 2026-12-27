package control

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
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
	mu      sync.Mutex
	path    string
	closed  bool
	keyring *envelope.Keyring
	scope   string
}

const encryptedAuditSchema = 1

type encryptedAuditLine struct {
	Schema int    `json:"remilia_encrypted"`
	Sealed string `json:"sealed"`
}

// OpenFileAuditLog 打开（或创建）审计 JSONL 文件。
func OpenFileAuditLog(path string) (*FileAuditLog, error) {
	return openFileAuditLog(path, nil, "")
}

// OpenEncryptedFileAuditLog 打开审计日志并在追加时使用信封加密（#429）。
//
// 每条记录以明文 JSON 经 Keyring.Seal(scope, ...) 加密后写入带 key id 的
// 密文行；历史明文行仍可查询（兼容），key 轮换期间 Keyring 保留旧 key 即可
// 继续读取旧密文。
func OpenEncryptedFileAuditLog(path string, keyring *envelope.Keyring, scope string) (*FileAuditLog, error) {
	if keyring == nil {
		return nil, fmt.Errorf("control: encrypted audit log requires keyring: %w", envelope.ErrNoKey)
	}
	if strings.TrimSpace(scope) == "" {
		return nil, fmt.Errorf("control: encrypted audit log requires scope: %w", envelope.ErrScopeMismatch)
	}
	return openFileAuditLog(path, keyring, scope)
}

func openFileAuditLog(path string, keyring *envelope.Keyring, scope string) (*FileAuditLog, error) {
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
	return &FileAuditLog{path: path, keyring: keyring, scope: scope}, nil
}

// Encrypted 报告审计日志是否启用信封加密写入。
func (l *FileAuditLog) Encrypted() bool {
	return l != nil && l.keyring != nil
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
	l.mu.Lock()
	keyring, scope := l.keyring, l.scope
	l.mu.Unlock()
	if keyring != nil {
		sealed, sealErr := keyring.Seal(scope, raw)
		if sealErr != nil {
			return fmt.Errorf("control: encrypt audit event: %w", sealErr)
		}
		raw, err = jsonx.Marshal(encryptedAuditLine{
			Schema: encryptedAuditSchema,
			Sealed: base64.StdEncoding.EncodeToString(sealed),
		})
		if err != nil {
			return fmt.Errorf("control: encode encrypted audit event: %w", err)
		}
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
	// 预分配容量取固定小块，避免按文件内容行数/查询 limit 直接分配大切片。
	events := make([]AuditEvent, 0, defaultAuditLimit)
	for line := range bytes.SplitSeq(raw, []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var event AuditEvent
		if err := decodeAuditLine(line, l.keyring, l.scope, &event); err != nil {
			// 加密审计文件保留 authentic encrypted wrapper 的类型化解密错误
			// （#429/#564 显式策略）；明文文件中的伪加密/损坏行按普通坏行跳过，
			// 单行坏数据不能让 GET /api/v1/logs 永久失败。
			if l.keyring != nil && isEncryptedAuditError(err) {
				return nil, fmt.Errorf("control: decrypt audit record: %w", err)
			}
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
	out := make([]AuditEvent, 0, defaultAuditLimit)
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

// redactEvent 用当前 token 规则表与配置密钥值清洗字符串字段。
func (s *Server) redactEvent(event *AuditEvent) {
	for _, secret := range s.redactionSecrets() {
		redactAuditEvent(event, secret)
	}
}

func redactAuditEvent(event *AuditEvent, secret string) {
	if secret == "" {
		return
	}
	event.Action = redactValue(event.Action, secret)
	event.Target = redactValue(event.Target, secret)
	event.Actor = redactValue(event.Actor, secret)
	event.RemoteAddr = redactValue(event.RemoteAddr, secret)
	event.RequestID = redactValue(event.RequestID, secret)
	event.IdempotencyKey = redactValue(event.IdempotencyKey, secret)
	event.Error = redactValue(event.Error, secret)
	event.Account.Tenant = redactValue(event.Account.Tenant, secret)
	event.Account.Platform = redactValue(event.Account.Platform, secret)
	event.Account.Account = redactValue(event.Account.Account, secret)
	if event.Config != nil {
		redactConfigAudit(event.Config, secret)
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
	for i := range audit.AppliedPlugins {
		audit.AppliedPlugins[i] = redactValue(audit.AppliedPlugins[i], secret)
	}
	for i := range audit.RestartRequired {
		audit.RestartRequired[i] = redactValue(audit.RestartRequired[i], secret)
	}
	for i := range audit.RestartRequiredPlugins {
		audit.RestartRequiredPlugins[i] = redactValue(audit.RestartRequiredPlugins[i], secret)
	}
	for i := range audit.RestartDiagnostics {
		audit.RestartDiagnostics[i] = redactValue(audit.RestartDiagnostics[i], secret)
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

// errMalformedAuditWrapper 表示行看起来像加密包装，但顶层结构不合法。
//
// 它不属于 isEncryptedAuditError 的类型化解密错误，因此 Query 按普通损坏行
// 跳过并记录日志，避免攻击者写入伪加密行永久破坏 GET /api/v1/logs（#564）。
var errMalformedAuditWrapper = errors.New("control: malformed encrypted audit wrapper")

// parseEncryptedAuditWrapper 按 JSON 顶层结构识别加密行，不做子串匹配。
//
// 只有顶层对象恰好包含 remilia_encrypted 与 sealed 两个字段且 schema 匹配时
// 才认定为加密包装；字段值中的同名文本（例如 target="/remilia_encrypted"）
// 属于普通明文审计记录。看起来像包装但结构/类型不合法的行返回 encrypted=true
// 与 errMalformedAuditWrapper，由调用方跳过。
func parseEncryptedAuditWrapper(line []byte) (wrapper encryptedAuditLine, encrypted bool, err error) {
	var fields map[string]jsonx.RawMessage
	if unmarshalErr := jsonx.Unmarshal(line, &fields); unmarshalErr != nil {
		return encryptedAuditLine{}, false, nil
	}
	_, hasSchema := fields["remilia_encrypted"]
	_, hasSealed := fields["sealed"]
	if !hasSchema && !hasSealed {
		return encryptedAuditLine{}, false, nil
	}
	if len(fields) != 2 || !hasSchema || !hasSealed {
		return encryptedAuditLine{}, true, errMalformedAuditWrapper
	}
	if err := jsonx.Unmarshal(line, &wrapper); err != nil ||
		wrapper.Schema != encryptedAuditSchema || strings.TrimSpace(wrapper.Sealed) == "" {
		return encryptedAuditLine{}, true, errMalformedAuditWrapper
	}
	return wrapper, true, nil
}

func decodeAuditLine(line []byte, keyring *envelope.Keyring, scope string, out *AuditEvent) error {
	wrapper, encrypted, wrapperErr := parseEncryptedAuditWrapper(line)
	if encrypted {
		if wrapperErr != nil {
			return wrapperErr
		}
		blob, err := base64.StdEncoding.DecodeString(wrapper.Sealed)
		if err != nil {
			return envelope.ErrCorrupt
		}
		if keyring == nil {
			return fmt.Errorf("%w: encrypted audit record requires a keyring", envelope.ErrNoKey)
		}
		plain, err := keyring.Open(scope, blob)
		if err != nil {
			return err
		}
		if err := jsonx.Unmarshal(plain, out); err != nil {
			return envelope.ErrCorrupt
		}
		return nil
	}
	if err := jsonx.Unmarshal(line, out); err != nil {
		return err
	}
	return nil
}

func isEncryptedAuditError(err error) bool {
	return errors.Is(err, envelope.ErrCorrupt) || errors.Is(err, envelope.ErrUnknownKey) ||
		errors.Is(err, envelope.ErrWrongKey) || errors.Is(err, envelope.ErrScopeMismatch) ||
		errors.Is(err, envelope.ErrNoKey) || errors.Is(err, envelope.ErrPlaintext) ||
		errors.Is(err, envelope.ErrInvalidKey)
}

func encodeEncryptedAuditLine(keyring *envelope.Keyring, scope string, plain []byte) ([]byte, error) {
	sealed, err := keyring.Seal(scope, plain)
	if err != nil {
		return nil, err
	}
	return jsonx.Marshal(encryptedAuditLine{
		Schema: encryptedAuditSchema,
		Sealed: base64.StdEncoding.EncodeToString(sealed),
	})
}

// AuditMigrationOptions 控制审计日志迁移行为。
type AuditMigrationOptions struct {
	// DryRun 为 true 时只扫描/验证并统计，不创建临时文件也不替换原文件。
	DryRun bool
}

// AuditMigrationReport 是审计日志迁移/预演统计。
type AuditMigrationReport struct {
	Scanned         int `json:"scanned"`
	Migrated        int `json:"migrated"`
	AlreadyActive   int `json:"already_active"`
	LegacyPlaintext int `json:"legacy_plaintext"`
	WouldMigrate    int `json:"would_migrate,omitempty"`
	Verified        int `json:"verified"`
}

// ErrAuditMigrationIncomplete 表示审计日志中仍存在明文或旧 key 记录。
var ErrAuditMigrationIncomplete = errors.New("control: audit migration incomplete")

const maxAuditLineBytes = 32 << 20

// MigrateFileAuditLog 把审计日志中的历史明文行与旧 key 密文行迁移到 active key
// 加密格式；已使用 active key 的行保持字节不变，可重复执行（幂等）。
// 迁移写入同目录临时文件并原子替换；失败不破坏原文件。
func MigrateFileAuditLog(path string, keyring *envelope.Keyring, scope string) (int, error) {
	report, err := MigrateFileAuditLogWithOptions(path, keyring, scope, AuditMigrationOptions{})
	return report.Migrated, err
}

// MigrateFileAuditLogWithOptions 是 MigrateFileAuditLog 的预演/统计版本。
//
// 非 DryRun 时先写同目录临时文件，用 active-key-only keyring 完整回读验证
// （无明文、无旧 key、逐行可解密）后再原子替换目标；DryRun 不写入任何字节。
func MigrateFileAuditLogWithOptions(path string, keyring *envelope.Keyring, scope string, opts AuditMigrationOptions) (AuditMigrationReport, error) {
	if strings.TrimSpace(path) == "" {
		return AuditMigrationReport{}, errors.New("control: audit path is required")
	}
	if keyring == nil {
		return AuditMigrationReport{}, fmt.Errorf("control: migrate audit log requires keyring: %w", envelope.ErrNoKey)
	}
	if strings.TrimSpace(scope) == "" {
		return AuditMigrationReport{}, fmt.Errorf("control: migrate audit log requires scope: %w", envelope.ErrScopeMismatch)
	}
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return AuditMigrationReport{}, nil
		}
		return AuditMigrationReport{}, fmt.Errorf("control: read audit log: %w", err)
	}
	defer func() { _ = file.Close() }()

	var (
		tmp     *os.File
		tmpName string
		closed  bool
	)
	cleanup := func() {
		if tmp != nil && !closed {
			_ = tmp.Close()
		}
		if tmpName != "" {
			_ = os.Remove(tmpName)
		}
	}
	if !opts.DryRun {
		tmp, err = os.CreateTemp(filepath.Dir(path), ".audit-migrate-*")
		if err != nil {
			return AuditMigrationReport{}, fmt.Errorf("control: create audit migration temp: %w", err)
		}
		tmpName = tmp.Name()
		defer cleanup()
	}
	var report AuditMigrationReport
	reader := bufio.NewReaderSize(file, 64<<10)
	lineNo := 0
	for {
		line, atEOF, readErr := readAuditBoundedLine(reader, maxAuditLineBytes)
		if readErr != nil {
			if errors.Is(readErr, io.EOF) && len(line) == 0 {
				break
			}
			return report, fmt.Errorf("control: read audit log line %d: %w", lineNo+1, readErr)
		}
		if len(line) == 0 && atEOF {
			break
		}
		lineNo++
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			if atEOF {
				break
			}
			continue
		}
		report.Scanned++
		var output []byte
		wrapper, encrypted, wrapperErr := parseEncryptedAuditWrapper(trimmed)
		if encrypted {
			if wrapperErr != nil {
				return report, fmt.Errorf("control: migrate audit record line %d: %w", lineNo, envelope.ErrCorrupt)
			}
			blob, decodeErr := base64.StdEncoding.DecodeString(wrapper.Sealed)
			if decodeErr != nil {
				return report, fmt.Errorf("control: migrate audit record line %d: %w", lineNo, envelope.ErrCorrupt)
			}
			id, idErr := envelope.HeaderKeyID(blob)
			plain, openErr := keyring.Open(scope, blob)
			if openErr != nil {
				return report, fmt.Errorf("control: migrate audit record line %d: %w", lineNo, openErr)
			}
			if idErr == nil && id == keyring.ActiveKeyID() {
				if jsonx.Unmarshal(plain, &AuditEvent{}) != nil {
					return report, fmt.Errorf("control: migrate audit record line %d: %w", lineNo, envelope.ErrCorrupt)
				}
				report.AlreadyActive++
				output = trimmed
			} else {
				normalized, marshalErr := normalizeAuditEventJSON(plain)
				if marshalErr != nil {
					return report, fmt.Errorf("control: migrate audit record line %d: %w", lineNo, marshalErr)
				}
				report.WouldMigrate++
				if opts.DryRun {
					if atEOF {
						break
					}
					continue
				}
				encoded, encErr := encodeEncryptedAuditLine(keyring, scope, normalized)
				if encErr != nil {
					return report, fmt.Errorf("control: re-encrypt audit record line %d: %w", lineNo, encErr)
				}
				output = encoded
				report.Migrated++
			}
		} else {
			var event AuditEvent
			if unmarshalErr := jsonx.Unmarshal(trimmed, &event); unmarshalErr != nil {
				return report, fmt.Errorf("control: migrate audit record line %d: malformed legacy record: %w", lineNo, envelope.ErrCorrupt)
			}
			report.LegacyPlaintext++
			report.WouldMigrate++
			if !opts.DryRun {
				normalized, marshalErr := jsonx.Marshal(event)
				if marshalErr != nil {
					return report, fmt.Errorf("control: encode audit record line %d: %w", lineNo, marshalErr)
				}
				encoded, encErr := encodeEncryptedAuditLine(keyring, scope, normalized)
				if encErr != nil {
					return report, fmt.Errorf("control: encrypt legacy audit record line %d: %w", lineNo, encErr)
				}
				output = encoded
				report.Migrated++
			}
		}
		if !opts.DryRun {
			output = append(append([]byte(nil), output...), '\n')
			if _, writeErr := tmp.Write(output); writeErr != nil {
				return report, fmt.Errorf("control: write migrated audit record line %d: %w", lineNo, writeErr)
			}
		}
		if atEOF {
			break
		}
	}
	if err := file.Close(); err != nil {
		return report, fmt.Errorf("control: close audit log: %w", err)
	}
	if opts.DryRun {
		return report, nil
	}
	if report.Migrated == 0 {
		cleanup()
		tmp, tmpName = nil, ""
		verified, err := verifyAuditLogFile(path, keyring.ActiveOnly(), scope)
		if err != nil {
			return report, err
		}
		report.Verified = verified
		return report, nil
	}
	if err := tmp.Sync(); err != nil {
		return report, fmt.Errorf("control: sync migrated audit log: %w", err)
	}
	if err := tmp.Close(); err != nil {
		closed = true
		return report, fmt.Errorf("control: close migrated audit log: %w", err)
	}
	closed = true
	verified, err := verifyAuditLogFile(tmpName, keyring.ActiveOnly(), scope)
	if err != nil {
		return report, err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return report, fmt.Errorf("control: chmod migrated audit log: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return report, fmt.Errorf("control: replace audit log: %w", err)
	}
	tmpName = ""
	report.Verified = verified
	return report, nil
}

// VerifyMigratedFileAuditLog 使用 active-key-only keyring 回读审计日志，
// 确认所有行均为 active key 密文且可解码；返回验证行数。
func VerifyMigratedFileAuditLog(path string, keyring *envelope.Keyring, scope string) (int, error) {
	if keyring == nil {
		return 0, fmt.Errorf("control: verify audit log requires keyring: %w", envelope.ErrNoKey)
	}
	return verifyAuditLogFile(path, keyring.ActiveOnly(), scope)
}

func verifyAuditLogFile(path string, activeRing *envelope.Keyring, scope string) (int, error) {
	if activeRing == nil {
		return 0, fmt.Errorf("control: verify audit log requires keyring: %w", envelope.ErrNoKey)
	}
	file, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("control: verify audit log: %w", err)
	}
	defer func() { _ = file.Close() }()
	reader := bufio.NewReaderSize(file, 64<<10)
	lineNo := 0
	verified := 0
	for {
		line, atEOF, readErr := readAuditBoundedLine(reader, maxAuditLineBytes)
		if readErr != nil {
			if errors.Is(readErr, io.EOF) && len(line) == 0 {
				break
			}
			return verified, fmt.Errorf("control: verify audit log line %d: %w", lineNo+1, readErr)
		}
		if len(line) == 0 && atEOF {
			break
		}
		lineNo++
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			if atEOF {
				break
			}
			continue
		}
		wrapper, encrypted, wrapperErr := parseEncryptedAuditWrapper(trimmed)
		if !encrypted {
			return verified, fmt.Errorf("%w: line %d is plaintext", ErrAuditMigrationIncomplete, lineNo)
		}
		if wrapperErr != nil {
			return verified, fmt.Errorf("%w: line %d: %v", envelope.ErrCorrupt, lineNo, wrapperErr)
		}
		blob, decodeErr := base64.StdEncoding.DecodeString(wrapper.Sealed)
		if decodeErr != nil {
			return verified, fmt.Errorf("%w: line %d", envelope.ErrCorrupt, lineNo)
		}
		id, idErr := envelope.HeaderKeyID(blob)
		if idErr != nil {
			return verified, fmt.Errorf("control: verify audit log line %d: %w", lineNo, idErr)
		}
		if id != activeRing.ActiveKeyID() {
			return verified, fmt.Errorf("%w: line %d uses key %q (active %q)", ErrAuditMigrationIncomplete, lineNo, id, activeRing.ActiveKeyID())
		}
		plain, openErr := activeRing.Open(scope, blob)
		if openErr != nil {
			return verified, fmt.Errorf("control: verify audit log line %d: %w", lineNo, openErr)
		}
		if jsonx.Unmarshal(plain, &AuditEvent{}) != nil {
			return verified, fmt.Errorf("%w: line %d", envelope.ErrCorrupt, lineNo)
		}
		verified++
		if atEOF {
			break
		}
	}
	return verified, nil
}

func readAuditBoundedLine(br *bufio.Reader, max int) ([]byte, bool, error) {
	var buf []byte
	for {
		chunk, err := br.ReadSlice('\n')
		buf = append(buf, chunk...)
		if max > 0 && len(buf) > max {
			return nil, false, fmt.Errorf("%w: audit line exceeds %d bytes", envelope.ErrCorrupt, max)
		}
		switch {
		case err == nil:
			return buf, false, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			return buf, true, nil
		default:
			return nil, false, err
		}
	}
}

func normalizeAuditEventJSON(plain []byte) ([]byte, error) {
	var event AuditEvent
	if err := jsonx.Unmarshal(plain, &event); err != nil {
		return nil, fmt.Errorf("control: decode audit record: %w", envelope.ErrCorrupt)
	}
	raw, err := jsonx.Marshal(event)
	if err != nil {
		return nil, fmt.Errorf("control: encode audit record: %w", err)
	}
	return raw, nil
}
