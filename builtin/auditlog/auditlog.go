// Package auditlog 将命令/交互事件追加写入 JSONL 审计日志。
package auditlog

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
)

const (
	defaultRetentionDays = 30
	defaultMaxBytes      = 10 << 20
	// maxRetentionDays 防止 retention_days 从 int64 转换到 int 时溢出（#285）。
	maxRetentionDays = 36500
)

// Plugin 写审计日志。
type Plugin struct {
	mu            sync.Mutex
	file          *os.File
	path          string
	size          int64
	retentionDays int
	maxBytes      int64
	engine        *engine.Engine
}

type record struct {
	Time    time.Time `json:"time"`
	EventID string    `json:"event_id"`
	ChatID  string    `json:"chat_id"`
	UserID  string    `json:"user_id"`
	Kind    string    `json:"kind"`
	Text    string    `json:"text"`
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:  "v2",
			Name:        "auditlog",
			Version:     "2.0.0",
			Description: "命令/交互审计日志（JSONL + /audit tail）",
			Scope:       plugin.ScopeAccount,
			Source:      plugin.SourceBuiltin,
			Isolation:   plugin.IsolationInProc,
		},
		Setup:    setup,
		Teardown: func(*plugin.Context) error { return nil },
	}
}

func setup(pctx *plugin.Context) (any, error) {
	if pctx.Engine == nil {
		return nil, fmt.Errorf("auditlog: engine is required")
	}
	path := ""
	if raw, ok := pctx.Config["path"].(string); ok {
		path = raw
	}
	if path == "" {
		base := filepath.Join("data")
		if pctx.Account != nil {
			base = filepath.Join("data", pctx.Account.Tenant, pctx.Account.Platform, pctx.Account.Account)
		}
		path = filepath.Join(base, "audit.jsonl")
	}
	retention := defaultRetentionDays
	if raw, ok := configInt(pctx.Config["retention_days"]); ok && raw > 0 {
		if raw > maxRetentionDays {
			return nil, fmt.Errorf("auditlog: retention_days %d exceeds limit %d", raw, maxRetentionDays)
		}
		retention = int(raw)
	}
	maxBytes := int64(defaultMaxBytes)
	if raw, ok := configInt(pctx.Config["max_bytes"]); ok && raw > 0 {
		maxBytes = raw
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("auditlog: mkdir: %w", err)
	}
	p := &Plugin{path: path, retentionDays: retention, maxBytes: maxBytes, engine: pctx.Engine}
	p.mu.Lock()
	err := p.openLocked()
	p.mu.Unlock()
	if err != nil {
		return nil, err
	}
	p.cleanup()
	// #285：周期清理旧轮转文件，避免长跑进程把审计目录无限撑大。
	if err := p.scheduleRetention(pctx.Scheduler, time.Hour); err != nil {
		_ = p.Close()
		return nil, err
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage, event.KindInteraction} {
		pctx.Engine.On(kind, func(c *engine.Context) bool {
			text := strings.TrimSpace(event.Content(c.Event()))
			return c.Event().Kind == event.KindInteraction || strings.HasPrefix(text, "/")
		}).
			ID("auditlog/" + string(kind)).
			Priority(3000).
			Handle(p.append)
	}
	p.registerCommand()
	return p, nil
}

func (p *Plugin) append(c *engine.Context) error {
	rec := record{
		Time:    time.Now().UTC(),
		EventID: c.Event().ID,
		ChatID:  c.Event().Chat.ID,
		UserID:  c.Event().Sender.ID,
		Kind:    string(c.Event().Kind),
		Text:    strings.TrimSpace(event.Content(c.Event())),
	}
	raw, err := jsonx.Marshal(rec)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.file == nil {
		return nil
	}
	// #285：按大小轮转，先滚动再写入，保证单个文件不会无限增长。
	if p.maxBytes > 0 && p.size > 0 && p.size+int64(len(raw)) > p.maxBytes {
		if err := p.rotateLocked(time.Now()); err != nil {
			return err
		}
	}
	if p.file == nil {
		return nil
	}
	n, err := p.file.Write(raw)
	if err == nil {
		p.size += int64(n)
	}
	return err
}

func (p *Plugin) openLocked() error {
	f, err := os.OpenFile(p.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("auditlog: open: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("auditlog: stat: %w", err)
	}
	p.file = f
	p.size = info.Size()
	return nil
}

// rotateLocked 把当前文件改名为带时间戳的轮转文件，再打开新的活动文件。
func (p *Plugin) rotateLocked(now time.Time) error {
	if p.file == nil {
		return nil
	}
	if err := p.file.Close(); err != nil {
		p.file = nil
		_ = p.openLocked()
		return fmt.Errorf("auditlog: close before rotate: %w", err)
	}
	p.file = nil
	if err := os.Rename(p.path, p.rotatedName(now)); err != nil {
		_ = p.openLocked()
		return fmt.Errorf("auditlog: rotate: %w", err)
	}
	return p.openLocked()
}

func (p *Plugin) rotatedName(now time.Time) string {
	base := strings.TrimSuffix(p.path, ".jsonl")
	return fmt.Sprintf("%s.%s.jsonl", base, now.UTC().Format("20060102T150405.000000000"))
}

func (p *Plugin) rotatedGlob() string {
	base := strings.TrimSuffix(p.path, ".jsonl")
	if base == p.path {
		return p.path + ".*.jsonl"
	}
	return base + ".*.jsonl"
}

// scheduleRetention 注册周期清理任务；账号未激活时 scheduler 不会启动（#285）。
func (p *Plugin) scheduleRetention(s *scheduler.Scheduler, interval time.Duration) error {
	if s == nil {
		return nil
	}
	return s.Every("auditlog/retention", interval, func(context.Context) error {
		p.cleanup()
		return nil
	})
}

func (p *Plugin) cleanup() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cleanupLocked()
}

func (p *Plugin) cleanupLocked() {
	if p.retentionDays <= 0 {
		return
	}
	cutoff := time.Now().AddDate(0, 0, -p.retentionDays)
	matches, err := filepath.Glob(p.rotatedGlob())
	if err != nil {
		return
	}
	for _, path := range matches {
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			_ = os.Remove(path)
		}
	}
}

func (p *Plugin) registerCommand() {
	def := command.Definition{
		Name:        "audit",
		Usage:       "/audit tail [n]",
		Summary:     "查看审计日志",
		Category:    "管理",
		Permissions: []string{"admin"},
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		p.engine.OnDefinition(kind, def).
			ID("auditlog/cmd/" + string(kind)).
			OnDenied(func(c *engine.Context) error {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
			}).
			Handle(func(c *engine.Context) error {
				// #285：/audit tail [n] 必须解析数量；原实现忽略所有参数固定 20。
				n := tailCount(c.Args())
				lines := p.tail(n)
				if len(lines) == 0 {
					return c.Reply(event.Segment{Type: event.SegmentText, Text: "审计日志为空。"})
				}
				return c.Reply(event.Segment{Type: event.SegmentText, Text: strings.Join(lines, "\n")})
			})
	}
}

// tail 从活动文件与轮转文件尾部读取最多 n 行，不把整个审计文件读入内存（#285）。
func (p *Plugin) tail(n int) []string {
	if n <= 0 {
		n = 20
	}
	p.mu.Lock()
	if p.file != nil {
		_ = p.file.Sync()
	}
	active := p.path
	glob := p.rotatedGlob()
	p.mu.Unlock()

	lines := tailFile(active, n)
	if len(lines) >= n {
		return lines
	}
	for _, path := range rotatedFiles(glob) {
		remaining := n - len(lines)
		if remaining <= 0 {
			break
		}
		part := tailFile(path, remaining)
		lines = append(part, lines...)
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines
}

// tailCount 解析 `/audit tail [n]`；args[0] 是 tail，数量在 args[1]（#285）。
func tailCount(args []string) int {
	n := 20
	if len(args) >= 2 && args[0] == "tail" {
		if parsed, err := strconv.Atoi(args[1]); err == nil && parsed > 0 {
			n = parsed
		}
	}
	return n
}

func configInt(raw any) (int64, bool) {
	switch value := raw.(type) {
	case int:
		return int64(value), true
	case int64:
		return value, true
	case float64:
		return int64(value), true
	case string:
		parsed, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}

// rotatedFiles 返回按修改时间从新到旧排序的轮转文件。
func rotatedFiles(glob string) []string {
	matches, err := filepath.Glob(glob)
	if err != nil || len(matches) == 0 {
		return nil
	}
	type entry struct {
		path string
		mod  time.Time
	}
	entries := make([]entry, 0, len(matches))
	for _, path := range matches {
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		entries = append(entries, entry{path: path, mod: info.ModTime()})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].mod.After(entries[j].mod)
	})
	out := make([]string, 0, len(entries))
	for _, item := range entries {
		out = append(out, item.path)
	}
	return out
}

// tailFile 从文件末尾按块向前读取，最多返回 n 行；内存上限 8 MiB。
func tailFile(path string, n int) []string {
	if n <= 0 {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return nil
	}
	const chunkSize = 32 << 10
	const maxTailBytes = 8 << 20
	offset := info.Size()
	var data []byte
	for offset > 0 {
		size := int64(chunkSize)
		if size > offset {
			size = offset
		}
		offset -= size
		buf := make([]byte, size)
		if _, err := f.ReadAt(buf, offset); err != nil {
			return nil
		}
		data = append(buf, data...)
		if bytes.Count(data, []byte{'\n'}) > n || len(data) >= maxTailBytes {
			break
		}
	}
	// 中途开始时首行可能被截断，丢弃这半行。
	if offset > 0 {
		index := bytes.IndexByte(data, '\n')
		if index < 0 {
			return nil
		}
		data = data[index+1:]
	}
	text := strings.TrimSpace(string(data))
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines
}

// Close 实现 io.Closer；Host 在 Teardown 时自动调用。
func (p *Plugin) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.file == nil {
		return nil
	}
	err := p.file.Close()
	p.file = nil
	return err
}
