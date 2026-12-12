// Package auditlog 将命令/交互事件追加写入 JSONL 审计日志。
package auditlog

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// Plugin 写审计日志。
type Plugin struct {
	mu     sync.Mutex
	file   *os.File
	path   string
	engine *engine.Engine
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
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("auditlog: mkdir: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("auditlog: open: %w", err)
	}
	p := &Plugin{file: f, path: path, engine: pctx.Engine}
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
	_, err = p.file.Write(raw)
	return err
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
				lines := p.tail(20)
				if len(lines) == 0 {
					return c.Reply(event.Segment{Type: event.SegmentText, Text: "审计日志为空。"})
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
	p.mu.Unlock()
	raw, err := os.ReadFile(p.path)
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
