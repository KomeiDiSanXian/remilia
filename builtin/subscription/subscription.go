// Package subscription 周期性抓取 HTTP 源，内容变化时推送到会话。
package subscription

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const namespace = "subscription"

// Feed 是一个订阅源。
type Feed struct {
	Name     string
	URL      string
	ChatID   string
	Group    bool
	Interval time.Duration
	Template string
	Initial  bool
}

// Plugin 管理订阅源。
type Plugin struct {
	mu      sync.RWMutex
	store   state.Store
	emitter effect.Emitter
	account identity.AccountRef
	engine  *engine.Engine
	client  *http.Client
	feeds   map[string]Feed
}

// Config 是 plugins.subscription 的类型化配置，同时作为 ConfigSchema 的唯一来源。
// Feeds 保留 any 以承接列表形式的订阅源定义。
type Config struct {
	Feeds any `yaml:"feeds" plugin:"description=HTTP 订阅源列表（name/url/chat_id/group/template/interval/initial）"`
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:      "v2",
			Name:            "subscription",
			Version:         "2.0.0",
			Description:     "HTTP 订阅源轮询（scheduler + Emitter）",
			Scope:           plugin.ScopeAccount,
			Source:          plugin.SourceBuiltin,
			Isolation:       plugin.IsolationInProc,
			StateNamespaces: []string{"subscription"},
		},
		ConfigSchema: plugin.MustSchemaFor[Config](),
		Setup:        setup,
	}
}

func setup(pctx *plugin.Context) (any, error) {
	if pctx.Engine == nil {
		return nil, fmt.Errorf("subscription: engine is required")
	}
	cfg, err := plugin.DecodeConfig[Config](pctx.Config)
	if err != nil {
		return nil, fmt.Errorf("subscription: %w", err)
	}
	st := pctx.State
	if st == nil {
		st = state.NewMemory()
	}
	client := pctx.HTTPClient("subscription")
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	p := &Plugin{
		store: st, emitter: pctx.Emitter, engine: pctx.Engine,
		client: client,
		feeds:  make(map[string]Feed),
	}
	if pctx.Account != nil {
		p.account = *pctx.Account
	}
	for _, feed := range parseFeeds(cfg.Feeds) {
		if feed.Name == "" || feed.URL == "" || feed.ChatID == "" {
			continue
		}
		if feed.Interval <= 0 {
			feed.Interval = 5 * time.Minute
		}
		if feed.Template == "" {
			feed.Template = "【{name}】更新：\n{body}"
		}
		p.feeds[feed.Name] = feed
		if pctx.Scheduler != nil {
			f := feed
			if err := pctx.Scheduler.Every("subscription/"+feed.Name, feed.Interval, func(ctx context.Context) error {
				return p.check(ctx, f)
			}); err != nil {
				return nil, err
			}
		}
	}
	p.registerCommand()
	return p, nil
}

func (p *Plugin) check(ctx context.Context, feed Feed) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, feed.URL, nil)
	if err != nil {
		return err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("subscription %s: status %d", feed.Name, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])
	key := "feed:" + feed.Name
	old, err := p.store.Get(ctx, namespace, key)
	if err != nil && !errors.Is(err, state.ErrNotFound) {
		// #380：除 ErrNotFound 外的读取错误必须返回给调度器重试，
		// 不能当成首次运行而提前写入新哈希丢失本次更新。
		return fmt.Errorf("subscription: read state %s: %w", key, err)
	}
	if err == nil && string(old) == hash {
		return nil
	}
	first := errors.Is(err, state.ErrNotFound)
	if first && !feed.Initial {
		return p.store.Put(ctx, namespace, key, []byte(hash))
	}
	if p.emitter == nil {
		return fmt.Errorf("subscription: emitter is not ready")
	}
	text := strings.ReplaceAll(feed.Template, "{name}", feed.Name)
	text = strings.ReplaceAll(text, "{url}", feed.URL)
	text = strings.ReplaceAll(text, "{body}", truncate(strings.TrimSpace(string(body)), 1800))
	eff := effect.Effect{
		ID:       "subscription:" + feed.Name + ":" + hash[:12],
		DedupKey: effect.MakeDedupKey("subscription:"+feed.Name+":"+hash, "subscription/"+feed.Name, 0),
		ShardKey: effect.MakeShardKey(p.account, feed.ChatID),
		Action:   effect.ActionSend,
		Chat:     event.Chat{ID: feed.ChatID, IsGroup: feed.Group},
		Message:  effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: text}}},
	}
	if err := p.emitter.Emit(ctx, eff); err != nil {
		return err
	}
	return p.store.Put(ctx, namespace, key, []byte(hash))
}

func (p *Plugin) registerCommand() {
	def := command.Definition{
		Name:        "sub",
		Usage:       "/sub <list|check> [name]",
		Summary:     "管理 HTTP 订阅",
		Category:    "管理",
		Permissions: []string{"admin"},
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		p.engine.OnDefinition(kind, def).
			ID("subscription/cmd/" + string(kind)).
			OnDenied(func(c *engine.Context) error {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
			}).
			Handle(func(c *engine.Context) error {
				args := c.Args()
				if len(args) == 0 {
					return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：" + def.Usage})
				}
				switch args[0] {
				case "list":
					names := p.names()
					if len(names) == 0 {
						return c.Reply(event.Segment{Type: event.SegmentText, Text: "暂无订阅源。"})
					}
					return c.Reply(event.Segment{Type: event.SegmentText, Text: "订阅源：" + strings.Join(names, ", ")})
				case "check":
					if len(args) < 2 {
						return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：/sub check <name>"})
					}
					feed, ok := p.feed(args[1])
					if !ok {
						return c.Reply(event.Segment{Type: event.SegmentText, Text: "未知订阅源：" + args[1]})
					}
					if err := p.check(c.Context(), feed); err != nil {
						return c.Reply(event.Segment{Type: event.SegmentText, Text: "检查失败：" + err.Error()})
					}
					return c.Reply(event.Segment{Type: event.SegmentText, Text: "已检查 " + feed.Name + "。"})
				default:
					return c.Reply(event.Segment{Type: event.SegmentText, Text: "未知子命令：" + args[0]})
				}
			})
	}
}

func (p *Plugin) names() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]string, 0, len(p.feeds))
	for name := range p.feeds {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func (p *Plugin) feed(name string) (Feed, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	f, ok := p.feeds[name]
	return f, ok
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func parseFeeds(raw any) []Feed {
	list, ok := raw.([]any)
	if !ok {
		return nil
	}
	var out []Feed
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		f := Feed{
			Name:     stringVal(m["name"]),
			URL:      stringVal(m["url"]),
			ChatID:   stringVal(m["chat_id"]),
			Group:    boolVal(m["group"], true),
			Template: stringVal(m["template"]),
			Initial:  boolVal(m["initial"], false),
		}
		if rawInt, ok := m["interval"].(string); ok {
			if d, err := time.ParseDuration(rawInt); err == nil {
				f.Interval = d
			}
		}
		out = append(out, f)
	}
	return out
}

func stringVal(v any) string {
	s, _ := v.(string)
	return s
}

func boolVal(v any, def bool) bool {
	b, ok := v.(bool)
	if !ok {
		return def
	}
	return b
}
