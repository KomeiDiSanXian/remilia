package dxacceptance

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// handleDX 实现 /dx [name]：读取配置与实时依赖、更新插件 State 并回复。
func (p *Plugin) handleDX(c *engine.Context) error {
	name := "world"
	if args := c.Args(); len(args) > 0 && args[0] != "" {
		name = args[0]
	}
	storage, err := p.storage.MustCurrent()
	if err != nil {
		return fmt.Errorf("%s: dependency %s: %w", PluginName, StoragePluginName, err)
	}
	cfg := p.config()
	text := fmt.Sprintf("%s, %s [%s]", cfg.Greeting, name, storage.Prefix())
	if p.state != nil {
		ctx := c.Context()
		count := 0
		raw, err := p.state.Get(ctx, PluginName, "count")
		switch {
		case err == nil:
			if parsed, parseErr := strconv.Atoi(string(raw)); parseErr == nil {
				count = parsed
			}
		case errors.Is(err, state.ErrNotFound):
		default:
			return fmt.Errorf("%s: read state: %w", PluginName, err)
		}
		if err := p.state.Put(ctx, PluginName, "count", []byte(strconv.Itoa(count+1))); err != nil {
			return fmt.Errorf("%s: write state count: %w", PluginName, err)
		}
		if err := p.state.Put(ctx, PluginName, "last_reply", []byte(text)); err != nil {
			return fmt.Errorf("%s: write state last_reply: %w", PluginName, err)
		}
	}
	return c.Reply(event.Segment{Type: event.SegmentText, Text: text})
}
