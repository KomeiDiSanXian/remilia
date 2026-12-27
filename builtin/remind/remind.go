// Package remind 提供持久化的一次性提醒（scheduler + Emitter）。
package remind

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const namespace = "remind"

// Plugin 管理提醒。
type Plugin struct {
	store   state.Store
	emitter effect.Emitter
	account identity.AccountRef
	engine  *engine.Engine
	now     func() time.Time
	newID   func(string) string
}

type reminder struct {
	ID     string    `json:"id"`
	ChatID string    `json:"chat_id"`
	Group  bool      `json:"group"`
	UserID string    `json:"user_id"`
	Text   string    `json:"text"`
	FireAt time.Time `json:"fire_at"`
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:      "v2",
			Name:            "remind",
			Version:         "2.0.0",
			Description:     "持久化提醒（/remind 10m 内容）",
			Scope:           plugin.ScopeAccount,
			Source:          plugin.SourceBuiltin,
			Isolation:       plugin.IsolationInProc,
			StateNamespaces: []string{"remind"},
		},
		Setup: setup,
	}
}

func setup(pctx *plugin.Context) (any, error) {
	if pctx.Engine == nil {
		return nil, fmt.Errorf("remind: engine is required")
	}
	st := pctx.State
	if st == nil {
		st = state.NewMemory()
	}
	p := &Plugin{
		store: st, emitter: pctx.Emitter, engine: pctx.Engine,
		now: pctx.Now, newID: pctx.NewID,
	}
	if pctx.Account != nil {
		p.account = *pctx.Account
	}
	if pctx.Scheduler != nil {
		if err := pctx.Scheduler.Every("remind/due", 5*time.Second, p.due); err != nil {
			return nil, err
		}
	}
	if err := p.registerCommands(pctx); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *Plugin) due(ctx context.Context) error {
	items, err := p.store.List(ctx, namespace, "remind:", 0)
	if err != nil {
		return err
	}
	now := p.now()
	for _, item := range items {
		var r reminder
		if err := jsonx.Unmarshal(item.Value, &r); err != nil {
			continue
		}
		if r.FireAt.After(now) {
			continue
		}
		if p.emitter == nil {
			return fmt.Errorf("remind: emitter is not ready")
		}
		eff := effect.Effect{
			ID:       "remind:" + r.ID,
			DedupKey: effect.MakeDedupKey("remind:"+r.ID, "remind/fire", 0),
			ShardKey: effect.MakeShardKey(p.account, r.ChatID),
			Action:   effect.ActionSend,
			Chat:     event.Chat{ID: r.ChatID, IsGroup: r.Group},
			Message:  effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: r.Text}}},
		}
		if err := p.emitter.Emit(ctx, eff); err != nil {
			return err
		}
		if err := p.store.Delete(ctx, namespace, item.Key); err != nil {
			return err
		}
	}
	return nil
}

func (p *Plugin) registerCommands(pctx *plugin.Context) error {
	def := command.Definition{
		Name:     "remind",
		Aliases:  []string{"timer"},
		Usage:    "/remind <duration> <text> | /remind list | /remind del <id>",
		Summary:  "设置一次性提醒",
		Category: "通用",
	}
	handler := func(c *engine.Context) error {
		args := c.Args()
		if len(args) == 0 {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：" + def.Usage})
		}
		switch args[0] {
		case "list":
			list := p.list(c.Context(), c.Event().Sender.ID)
			if len(list) == 0 {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "暂无提醒。"})
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: strings.Join(list, "\n")})
		case "del":
			if len(args) < 2 {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：/remind del <id>"})
			}
			if err := p.delete(c.Context(), args[1], c.Event().Sender.ID); err != nil {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: err.Error()})
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "已删除提醒。"})
		default:
			d, err := time.ParseDuration(args[0])
			if err != nil || d <= 0 {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "时间格式示例：10m、1h30m。"})
			}
			text := strings.TrimSpace(strings.Join(args[1:], " "))
			if text == "" {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "请提供提醒内容。"})
			}
			r, err := p.add(c.Context(), c.Event(), text, d)
			if err != nil {
				return err
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: fmt.Sprintf("已设置提醒 %s（%s 后）。", r.ID, d)})
		}
	}
	return plugin.RegisterCommand(pctx, def, handler, event.KindGroupMessage, event.KindPrivateMessage)
}

func (p *Plugin) add(ctx context.Context, ev event.Event, text string, d time.Duration) (reminder, error) {
	now := p.now()
	id := ""
	if p.newID != nil {
		id = p.newID("remind")
	}
	if id == "" {
		id = strconv.FormatInt(now.UnixNano(), 36)
	}
	r := reminder{
		ID:     id,
		ChatID: ev.Chat.ID,
		Group:  ev.Chat.IsGroup,
		UserID: ev.Sender.ID,
		Text:   text,
		FireAt: now.Add(d).UTC(),
	}
	raw, err := jsonx.Marshal(r)
	if err != nil {
		return reminder{}, err
	}
	if err := p.store.Put(ctx, namespace, "remind:"+r.ID, raw); err != nil {
		return reminder{}, err
	}
	return r, nil
}

func (p *Plugin) list(ctx context.Context, userID string) []string {
	items, err := p.store.List(ctx, namespace, "remind:", 0)
	if err != nil {
		return nil
	}
	var out []string
	for _, item := range items {
		var r reminder
		if err := jsonx.Unmarshal(item.Value, &r); err != nil || r.UserID != userID {
			continue
		}
		out = append(out, fmt.Sprintf("%s  %s  %s", r.ID, r.FireAt.Local().Format("01-02 15:04"), r.Text))
	}
	sort.Strings(out)
	return out
}

func (p *Plugin) delete(ctx context.Context, id, userID string) error {
	raw, err := p.store.Get(ctx, namespace, "remind:"+id)
	if err != nil {
		return fmt.Errorf("提醒不存在")
	}
	var r reminder
	if err := jsonx.Unmarshal(raw, &r); err != nil {
		return err
	}
	if r.UserID != userID {
		return fmt.Errorf("只能删除自己的提醒")
	}
	return p.store.Delete(ctx, namespace, "remind:"+id)
}
