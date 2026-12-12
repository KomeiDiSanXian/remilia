// Package messagelog 将消息按日写入 JSONL 归档，并提供 /msglog tail。
package messagelog

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// Plugin 写消息归档。
type Plugin struct {
	mu        sync.Mutex
	dir       string
	retention int
	day       string
	file      *os.File
	engine    *engine.Engine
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
			Name:        "messagelog",
			Version:     "2.0.0",
			Description: "按日消息归档（JSONL + /msglog tail）",
			Scope:       plugin.ScopeAccount,
			Source:      plugin.SourceBuiltin,
			Isolation:   plugin.IsolationInProc,
		},
		Setup: setup,
	}
}

func setup(pctx *plugin.Context) (any, error) {
	if pctx.Engine == nil {
		return nil, fmt.Errorf("messagelog: engine is required")
	}
	dir := ""
	if raw, ok := pctx.Config["dir"].(string); ok {
		dir = raw
	}
	if dir == "" {
		base := filepath.Join("data")
		if pctx.Account != nil {
			base = filepath.Join("data", pctx.Account.Tenant, pctx.Account.Platform, pctx.Account.Account)
		}
		dir = filepath.Join(base, "messages")
	}
	retention := 7
	if raw, ok := pctx.Config["retention_days"].(int); ok && raw > 0 {
		retention = raw
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("messagelog: mkdir: %w", err)
	}
	p := &Plugin{dir: dir, retention: retention, engine: pctx.Engine}
	p.cleanup()
	if err := p.rotateLocked(time.Now()); err != nil {
		return nil, err
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage, event.KindGuildMessage, event.KindMessageUpdate} {
		pctx.Engine.On(kind).
			ID("messagelog/" + string(kind)).
			Priority(4000).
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
		Text:    event.Content(c.Event()),
	}
	raw, err := jsonx.Marshal(rec)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.rotateLocked(rec.Time); err != nil {
		return err
	}
	if p.file == nil {
		return nil
	}
	_, err = p.file.Write(raw)
	return err
}

func (p *Plugin) rotateLocked(now time.Time) error {
	day := now.Format("2006-01-02")
	if p.file != nil && day == p.day {
		return nil
	}
	if p.file != nil {
		_ = p.file.Close()
		p.file = nil
	}
	path := filepath.Join(p.dir, day+".jsonl")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("messagelog: open: %w", err)
	}
	p.file = f
	p.day = day
	return nil
}

func (p *Plugin) cleanup() {
	entries, err := os.ReadDir(p.dir)
	if err != nil {
		return
	}
	cutoff := time.Now().AddDate(0, 0, -p.retention)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		day := strings.TrimSuffix(entry.Name(), ".jsonl")
		if t, err := time.Parse("2006-01-02", day); err == nil && t.Before(cutoff) {
			_ = os.Remove(filepath.Join(p.dir, entry.Name()))
		}
	}
}

func (p *Plugin) registerCommand() {
	def := command.Definition{
		Name:        "msglog",
		Usage:       "/msglog tail [n]",
		Summary:     "查看今日消息归档",
		Category:    "管理",
		Permissions: []string{"admin"},
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		p.engine.OnDefinition(kind, def).
			ID("messagelog/cmd/" + string(kind)).
			OnDenied(func(c *engine.Context) error {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
			}).
			Handle(func(c *engine.Context) error {
				n := 20
				if args := c.Args(); len(args) > 0 {
					if parsed, err := strconv.Atoi(args[0]); err == nil && parsed > 0 {
						n = parsed
					}
				}
				lines := p.tail(n)
				if len(lines) == 0 {
					return c.Reply(event.Segment{Type: event.SegmentText, Text: "今日暂无消息归档。"})
				}
				return c.Reply(event.Segment{Type: event.SegmentText, Text: strings.Join(lines, "\n")})
			})
	}
}

func (p *Plugin) tail(n int) []string {
	p.mu.Lock()
	if p.file != nil {
		_ = p.file.Sync()
	}
	path := filepath.Join(p.dir, p.day+".jsonl")
	p.mu.Unlock()
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if n > 0 && len(lines) > n {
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
