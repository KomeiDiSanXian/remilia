// Package welcome 在成员加入/离开时发送欢迎/告别消息。
//
// 设置分为三层：plugins.welcome.* 配置提供账号级默认值，持久化的 global:*
// 覆盖默认值，会话级 chat:<chatID>:* 再按字段覆盖全局值。未显式设置的字段
// 继续向外层回退，因此只设置告别不会意外屏蔽全局欢迎（#172）。
//
// 模板占位符：{user} 渲染发送者显示名（为空回退用户 ID，再回退“新成员”），
// {group} 渲染会话名（为空回退会话 ID）；{chat} 是 {group} 的兼容别名。
// 模板始终按纯文本渲染：不会把 {user} 转成 @ 提及，<@id> 之类的显式标记也
// 保持原样，避免平台间语义漂移。
//
// 成员加入/离开事件不区分群聊或私聊（平台通常只在群聊产生这两类事件）；
// 设置按 chat.ID 解析，私聊也有独立的会话级覆盖。
//
// v1 welcome 数据（group/global 配置）的迁移由 #170 的导入工具负责；本包只
// 读写 v2 state namespace "welcome"，并兼容读取旧版 v2 的账号级
// enabled/template 键作为全局覆盖。
package welcome

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	namespace = "welcome"

	defaultWelcomeText  = "欢迎 {user} 加入 {chat}！"
	defaultFarewellText = "{user} 离开了 {group}。"

	enabledField         = "enabled"
	farewellEnabledField = "farewell_enabled"
	legacyTemplateKey    = "template"
)

// messageKind 区分欢迎与告别两套设置。
type messageKind string

const (
	welcomeMessage  messageKind = "welcome"
	farewellMessage messageKind = "farewell"
)

func (k messageKind) label() string {
	if k == farewellMessage {
		return "告别"
	}
	return "欢迎"
}

// enabledField 返回开关在 state key 中的字段名。
func (k messageKind) enabledField() string {
	if k == farewellMessage {
		return farewellEnabledField
	}
	return enabledField
}

// templateField 返回模板在 state key 中的字段名。
func (k messageKind) templateField() string { return string(k) }

// valueSource 标记生效值来自哪一层设置。
type valueSource string

const (
	sourceDefault valueSource = "配置默认"
	sourceGlobal  valueSource = "全局"
	sourceChat    valueSource = "本群"
)

// defaults 是 plugins.welcome.* 提供的账号级默认值。
type defaults struct {
	welcomeEnabled   bool
	welcomeTemplate  string
	farewellEnabled  bool
	farewellTemplate string
}

func (d defaults) enabled(kind messageKind) bool {
	if kind == farewellMessage {
		return d.farewellEnabled
	}
	return d.welcomeEnabled
}

func (d defaults) template(kind messageKind) string {
	if kind == farewellMessage {
		return d.farewellTemplate
	}
	return d.welcomeTemplate
}

// settings 是一层显式设置；nil 字段表示该字段未设置、继续向外层回退。
type settings struct {
	welcomeEnabled   *bool
	welcomeTemplate  *string
	farewellEnabled  *bool
	farewellTemplate *string
}

func (s *settings) enabled(kind messageKind) *bool {
	if s == nil {
		return nil
	}
	if kind == farewellMessage {
		return s.farewellEnabled
	}
	return s.welcomeEnabled
}

func (s *settings) template(kind messageKind) *string {
	if s == nil {
		return nil
	}
	if kind == farewellMessage {
		return s.farewellTemplate
	}
	return s.welcomeTemplate
}

func (s *settings) setEnabled(kind messageKind, enabled bool) {
	value := enabled
	if kind == farewellMessage {
		s.farewellEnabled = &value
		return
	}
	s.welcomeEnabled = &value
}

func (s *settings) setTemplate(kind messageKind, template string) {
	value := template
	if kind == farewellMessage {
		s.farewellTemplate = &value
		return
	}
	s.welcomeTemplate = &value
}

// effectiveSettings 是合并后的生效设置。
type effectiveSettings struct {
	enabled        bool
	enabledSource  valueSource
	template       string
	templateSource valueSource
}

// mergeSettings 按“会话 → 全局 → 配置默认”逐字段合并。
func mergeSettings(chat, global *settings, def defaults, kind messageKind) effectiveSettings {
	var eff effectiveSettings
	switch {
	case chat.enabled(kind) != nil:
		eff.enabled, eff.enabledSource = *chat.enabled(kind), sourceChat
	case global.enabled(kind) != nil:
		eff.enabled, eff.enabledSource = *global.enabled(kind), sourceGlobal
	default:
		eff.enabled, eff.enabledSource = def.enabled(kind), sourceDefault
	}
	switch {
	case chat.template(kind) != nil:
		eff.template, eff.templateSource = *chat.template(kind), sourceChat
	case global.template(kind) != nil:
		eff.template, eff.templateSource = *global.template(kind), sourceGlobal
	default:
		eff.template, eff.templateSource = def.template(kind), sourceDefault
	}
	return eff
}

// Plugin 保存欢迎/告别设置。
type Plugin struct {
	mu    sync.RWMutex
	store state.Store

	engine   *engine.Engine
	defaults defaults
	global   settings
	chats    map[string]*settings
}

// Config 是 plugins.welcome 的类型化配置，同时作为 ConfigSchema 的唯一来源。
type Config struct {
	Message         string `yaml:"message" plugin:"default=欢迎 {user} 加入 {chat}！;description=欢迎消息模板"`
	Enabled         bool   `yaml:"enabled" plugin:"default=true;description=是否启用欢迎消息"`
	FarewellMessage string `yaml:"farewell_message" plugin:"default={user} 离开了 {group}。;description=告别消息模板"`
	FarewellEnabled bool   `yaml:"farewell_enabled" plugin:"default=false;description=是否启用告别消息"`
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:      "v2",
			Name:            "welcome",
			Version:         "2.0.0",
			Description:     "成员加入欢迎/离开告别（全局默认 + 按会话覆盖，{user}/{group} 占位符）",
			Scope:           plugin.ScopeAccount,
			Source:          plugin.SourceBuiltin,
			Isolation:       plugin.IsolationInProc,
			StateNamespaces: []string{"welcome"},
		},
		ConfigSchema: plugin.MustSchemaFor[Config](),
		Setup:        setup,
	}
}

func setup(pctx *plugin.Context) (any, error) {
	if pctx.Engine == nil {
		return nil, fmt.Errorf("welcome: engine is required")
	}
	cfg, err := plugin.DecodeConfig[Config](pctx.Config)
	if err != nil {
		return nil, fmt.Errorf("welcome: %w", err)
	}
	st := pctx.State
	if st == nil {
		st = state.NewMemory()
	}
	def := defaults{
		welcomeEnabled:   cfg.Enabled,
		welcomeTemplate:  defaultWelcomeText,
		farewellEnabled:  cfg.FarewellEnabled,
		farewellTemplate: defaultFarewellText,
	}
	if strings.TrimSpace(cfg.Message) != "" {
		def.welcomeTemplate = cfg.Message
	}
	if strings.TrimSpace(cfg.FarewellMessage) != "" {
		def.farewellTemplate = cfg.FarewellMessage
	}
	p := &Plugin{
		store:    st,
		engine:   pctx.Engine,
		defaults: def,
		chats:    make(map[string]*settings),
	}
	if err := p.load(pctx.Ctx); err != nil {
		return nil, err
	}
	p.registerEvents()
	p.registerCommands()
	return p, nil
}

func (p *Plugin) registerEvents() {
	p.engine.On(event.KindMemberJoin).
		ID("welcome/join").
		Handle(func(c *engine.Context) error {
			return p.send(c, welcomeMessage)
		})
	p.engine.On(event.KindMemberLeave).
		ID("welcome/leave").
		Handle(func(c *engine.Context) error {
			return p.send(c, farewellMessage)
		})
}

func (p *Plugin) registerCommands() {
	for _, kind := range []messageKind{welcomeMessage, farewellMessage} {
		p.registerCommand(kind)
	}
}

func (p *Plugin) registerCommand(kind messageKind) {
	name, label := string(kind), kind.label()
	def := command.Definition{
		Name:     name,
		Usage:    "/" + name + " <on|off|set <text>|status>\n       /" + name + " global <on|off|set <text>|status>",
		Summary:  "管理" + label + "消息",
		Category: "管理",
		// #217：欢迎/告别消息属于当前会话管理，群角色通过 chat-admin 即可操作。
		Permissions: []string{"chat-admin"},
		Subcommands: []command.Subcommand{
			{Name: "on", Summary: "开启本群" + label},
			{Name: "off", Summary: "关闭本群" + label},
			{Name: "set", Usage: "/" + name + " set <text>", Summary: "设置本群" + label + "模板"},
			{Name: "status", Summary: "查看生效设置与来源"},
			{Name: "global", Usage: "/" + name + " global <on|off|set|status> [text]", Summary: "管理全局默认（需要 admin）"},
		},
	}
	// global 子命令需要账号级 admin；matcher 权限是“满足任一”，因此不能把
	// chat-admin 与 admin 放在同一个 matcher 上，否则群管理员也能改全局配置。
	globalDef := def
	globalDef.Hidden = true
	globalDef.Summary = "管理全局默认" + label + "消息"
	globalDef.Usage = "/" + name + " global <on|off|set <text>|status>"
	globalDef.Permissions = []string{"admin"}
	globalDef.Subcommands = nil

	for _, eventKind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		suffix := string(eventKind)
		p.engine.OnDefinition(eventKind, def, chatScopeRule).
			ID("welcome/manage/" + name + "/" + suffix).
			OnDenied(chatDenied).
			Handle(func(c *engine.Context) error {
				return p.handleChatCommand(c, kind)
			})
		p.engine.OnDefinition(eventKind, globalDef, globalScopeRule).
			ID("welcome/manage/global/" + name + "/" + suffix).
			OnDenied(globalDenied).
			Handle(func(c *engine.Context) error {
				return p.handleGlobalCommand(c, kind)
			})
	}
}

// chatScopeRule 只匹配会话级子命令，把 global 留给需要 admin 的 matcher。
func chatScopeRule(c *engine.Context) bool {
	args := c.Args()
	return len(args) == 0 || args[0] != "global"
}

// globalScopeRule 只匹配 global 子命令。
func globalScopeRule(c *engine.Context) bool {
	args := c.Args()
	return len(args) > 0 && args[0] == "global"
}

func chatDenied(c *engine.Context) error {
	return replyText(c, "权限不足：需要 chat-admin 权限。")
}

func globalDenied(c *engine.Context) error {
	return replyText(c, "权限不足：需要 admin 权限。")
}

func (p *Plugin) handleChatCommand(c *engine.Context, kind messageKind) error {
	name := string(kind)
	args := c.Args()
	if len(args) == 0 {
		return replyText(c, "用法：/"+name+" <on|off|set <text>|status|global ...>")
	}
	chatID := c.Event().Chat.ID
	switch args[0] {
	case "on", "off":
		enabled := args[0] == "on"
		if err := p.setChatEnabled(c.Context(), chatID, kind, enabled); err != nil {
			return err
		}
		return replyText(c, "已"+toggleVerb(enabled)+"本群"+kind.label()+"消息。")
	case "set":
		if len(args) < 2 {
			return replyText(c, "用法：/"+name+" set <text>")
		}
		if err := p.setChatTemplate(c.Context(), chatID, kind, strings.Join(args[1:], " ")); err != nil {
			return err
		}
		// 与 v1 一致：设置模板即开启该会话的消息。
		if err := p.setChatEnabled(c.Context(), chatID, kind, true); err != nil {
			return err
		}
		return replyText(c, "已更新本群"+kind.label()+"模板。")
	case "status":
		return replyText(c, formatStatus(kind.label()+"消息", p.resolve(chatID, kind)))
	default:
		return replyText(c, "未知子命令："+args[0])
	}
}

func (p *Plugin) handleGlobalCommand(c *engine.Context, kind messageKind) error {
	name := string(kind)
	args := c.Args()
	if len(args) < 2 {
		return replyText(c, "用法：/"+name+" global <on|off|set <text>|status>")
	}
	switch args[1] {
	case "on", "off":
		enabled := args[1] == "on"
		if err := p.setGlobalEnabled(c.Context(), kind, enabled); err != nil {
			return err
		}
		return replyText(c, "已"+toggleVerb(enabled)+"全局"+kind.label()+"消息。")
	case "set":
		if len(args) < 3 {
			return replyText(c, "用法：/"+name+" global set <text>")
		}
		if err := p.setGlobalTemplate(c.Context(), kind, strings.Join(args[2:], " ")); err != nil {
			return err
		}
		// 与 v1 一致：设置全局模板即开启全局消息。
		if err := p.setGlobalEnabled(c.Context(), kind, true); err != nil {
			return err
		}
		return replyText(c, "已更新全局"+kind.label()+"模板。")
	case "status":
		return replyText(c, formatStatus("全局"+kind.label()+"消息", p.resolveGlobal(kind)))
	default:
		return replyText(c, "未知子命令："+args[1])
	}
}

func (p *Plugin) send(c *engine.Context, kind messageKind) error {
	ev := c.Event()
	eff := p.resolve(ev.Chat.ID, kind)
	if !eff.enabled || strings.TrimSpace(eff.template) == "" {
		return nil
	}
	segments := render(eff.template, ev)
	if len(segments) == 0 {
		return nil
	}
	return c.Reply(segments...)
}

// resolve 返回某个会话的生效设置。
func (p *Plugin) resolve(chatID string, kind messageKind) effectiveSettings {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return mergeSettings(p.chats[chatID], &p.global, p.defaults, kind)
}

// resolveGlobal 返回全局层（不含会话覆盖）的生效设置。
func (p *Plugin) resolveGlobal(kind messageKind) effectiveSettings {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return mergeSettings(nil, &p.global, p.defaults, kind)
}

// SetEnabled 持久化全局欢迎开关（兼容旧接口）。
func (p *Plugin) SetEnabled(ctx context.Context, enabled bool) error {
	return p.setGlobalEnabled(ctx, welcomeMessage, enabled)
}

// SetTemplate 持久化全局欢迎模板（兼容旧接口）。
func (p *Plugin) SetTemplate(ctx context.Context, template string) error {
	return p.setGlobalTemplate(ctx, welcomeMessage, template)
}

// SetFarewellEnabled 持久化全局告别开关。
func (p *Plugin) SetFarewellEnabled(ctx context.Context, enabled bool) error {
	return p.setGlobalEnabled(ctx, farewellMessage, enabled)
}

// SetFarewellTemplate 持久化全局告别模板。
func (p *Plugin) SetFarewellTemplate(ctx context.Context, template string) error {
	return p.setGlobalTemplate(ctx, farewellMessage, template)
}

func (p *Plugin) setGlobalEnabled(ctx context.Context, kind messageKind, enabled bool) error {
	key := "global:" + kind.enabledField()
	if err := p.store.Put(ctx, namespace, key, []byte(strconv.FormatBool(enabled))); err != nil {
		return err
	}
	p.mu.Lock()
	p.global.setEnabled(kind, enabled)
	p.mu.Unlock()
	return nil
}

func (p *Plugin) setGlobalTemplate(ctx context.Context, kind messageKind, template string) error {
	if strings.TrimSpace(template) == "" {
		return fmt.Errorf("welcome: template is empty")
	}
	key := "global:" + kind.templateField()
	if err := p.store.Put(ctx, namespace, key, []byte(template)); err != nil {
		return err
	}
	p.mu.Lock()
	p.global.setTemplate(kind, template)
	p.mu.Unlock()
	return nil
}

func (p *Plugin) setChatEnabled(ctx context.Context, chatID string, kind messageKind, enabled bool) error {
	if chatID == "" {
		return fmt.Errorf("welcome: chat id is empty")
	}
	key := chatKey(chatID, kind.enabledField())
	if err := p.store.Put(ctx, namespace, key, []byte(strconv.FormatBool(enabled))); err != nil {
		return err
	}
	p.mu.Lock()
	p.chatSettings(chatID).setEnabled(kind, enabled)
	p.mu.Unlock()
	return nil
}

func (p *Plugin) setChatTemplate(ctx context.Context, chatID string, kind messageKind, template string) error {
	if chatID == "" {
		return fmt.Errorf("welcome: chat id is empty")
	}
	if strings.TrimSpace(template) == "" {
		return fmt.Errorf("welcome: template is empty")
	}
	key := chatKey(chatID, kind.templateField())
	if err := p.store.Put(ctx, namespace, key, []byte(template)); err != nil {
		return err
	}
	p.mu.Lock()
	p.chatSettings(chatID).setTemplate(kind, template)
	p.mu.Unlock()
	return nil
}

// chatSettings 返回会话设置；调用方必须持有写锁（或处于 Setup 单线程阶段）。
func (p *Plugin) chatSettings(chatID string) *settings {
	s := p.chats[chatID]
	if s == nil {
		s = &settings{}
		p.chats[chatID] = s
	}
	return s
}

func chatKey(chatID, field string) string {
	return "chat:" + chatID + ":" + field
}

func (p *Plugin) load(ctx context.Context) error {
	if err := p.loadGlobal(ctx); err != nil {
		return err
	}
	items, err := p.store.List(ctx, namespace, "chat:", 0)
	if err != nil {
		return err
	}
	for _, item := range items {
		chatID, field, ok := splitChatKey(item.Key)
		if !ok {
			continue
		}
		switch field {
		case enabledField:
			if value, ok := parseBool(item.Value); ok {
				p.chatSettings(chatID).setEnabled(welcomeMessage, value)
			}
		case farewellEnabledField:
			if value, ok := parseBool(item.Value); ok {
				p.chatSettings(chatID).setEnabled(farewellMessage, value)
			}
		case welcomeMessage.templateField():
			if text := string(item.Value); strings.TrimSpace(text) != "" {
				p.chatSettings(chatID).setTemplate(welcomeMessage, text)
			}
		case farewellMessage.templateField():
			if text := string(item.Value); strings.TrimSpace(text) != "" {
				p.chatSettings(chatID).setTemplate(farewellMessage, text)
			}
		}
	}
	return nil
}

func (p *Plugin) loadGlobal(ctx context.Context) error {
	// 新键优先；旧版 v2 的账号级 enabled/template 作为全局覆盖兼容读取。
	if value, ok, err := p.loadBool(ctx, "global:"+enabledField); err != nil {
		return err
	} else if ok {
		p.global.setEnabled(welcomeMessage, value)
	} else if value, ok, err := p.loadBool(ctx, enabledField); err != nil {
		return err
	} else if ok {
		p.global.setEnabled(welcomeMessage, value)
	}

	if value, ok, err := p.loadText(ctx, "global:"+welcomeMessage.templateField()); err != nil {
		return err
	} else if ok {
		p.global.setTemplate(welcomeMessage, value)
	} else if value, ok, err := p.loadText(ctx, legacyTemplateKey); err != nil {
		return err
	} else if ok {
		p.global.setTemplate(welcomeMessage, value)
	}

	if value, ok, err := p.loadBool(ctx, "global:"+farewellMessage.enabledField()); err != nil {
		return err
	} else if ok {
		p.global.setEnabled(farewellMessage, value)
	}

	if value, ok, err := p.loadText(ctx, "global:"+farewellMessage.templateField()); err != nil {
		return err
	} else if ok {
		p.global.setTemplate(farewellMessage, value)
	}
	return nil
}

func (p *Plugin) loadRaw(ctx context.Context, key string) ([]byte, bool, error) {
	raw, err := p.store.Get(ctx, namespace, key)
	if errors.Is(err, state.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return raw, true, nil
}

func (p *Plugin) loadBool(ctx context.Context, key string) (bool, bool, error) {
	raw, ok, err := p.loadRaw(ctx, key)
	if err != nil || !ok {
		return false, false, err
	}
	value, ok := parseBool(raw)
	return value, ok, nil
}

func (p *Plugin) loadText(ctx context.Context, key string) (string, bool, error) {
	raw, ok, err := p.loadRaw(ctx, key)
	if err != nil || !ok {
		return "", false, err
	}
	text := string(raw)
	if strings.TrimSpace(text) == "" {
		return "", false, nil
	}
	return text, true, nil
}

func splitChatKey(key string) (chatID, field string, ok bool) {
	rest, found := strings.CutPrefix(key, "chat:")
	if !found {
		return "", "", false
	}
	idx := strings.LastIndexByte(rest, ':')
	if idx <= 0 || idx == len(rest)-1 {
		return "", "", false
	}
	return rest[:idx], rest[idx+1:], true
}

func parseBool(raw []byte) (bool, bool) {
	value, err := strconv.ParseBool(strings.TrimSpace(string(raw)))
	if err != nil {
		return false, false
	}
	return value, true
}

// render 按占位符渲染模板，返回纯文本段。
//
// {user} 使用发送者显示名（v1 语义），不回退为 @ 提及；{group}/{chat} 使用
// 会话名，缺失时回退会话 ID。
func render(template string, ev event.Event) []event.Segment {
	user := strings.TrimSpace(ev.Sender.DisplayName)
	if user == "" {
		user = strings.TrimSpace(ev.Sender.ID)
	}
	if user == "" {
		user = "新成员"
	}
	group := strings.TrimSpace(ev.Chat.Name)
	if group == "" {
		group = ev.Chat.ID
	}
	text := strings.NewReplacer(
		"{user}", user,
		"{group}", group,
		"{chat}", group,
	).Replace(template)
	if strings.TrimSpace(text) == "" {
		return nil
	}
	return []event.Segment{{Type: event.SegmentText, Text: text}}
}

func replyText(c *engine.Context, text string) error {
	return c.Reply(event.Segment{Type: event.SegmentText, Text: text})
}

func toggleVerb(enabled bool) string {
	if enabled {
		return "开启"
	}
	return "关闭"
}

func toggleState(enabled bool) string {
	if enabled {
		return "已开启"
	}
	return "已关闭"
}

func formatStatus(title string, eff effectiveSettings) string {
	template := eff.template
	if strings.TrimSpace(template) == "" {
		template = "（未设置）"
	}
	return fmt.Sprintf("%s：%s（来源：%s）\n模板：%s（来源：%s）",
		title, toggleState(eff.enabled), eff.enabledSource, template, eff.templateSource)
}
