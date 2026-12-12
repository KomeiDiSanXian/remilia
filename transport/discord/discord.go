// Package discord 是 v2 的 Discord gateway 适配器。
package discord

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// Config 是 Discord 适配器配置。
type Config struct {
	Account identity.AccountRef
	Token   string
	// Intents 覆盖默认 intents（默认 guilds/messages/dm/members/reactions + message content）。
	Intents discordgo.Intent
	// EventBufferSize 默认 128。
	EventBufferSize int
}

// Adapter 同时实现 transport.Source、Codec、Sink。
type Adapter struct {
	cfg Config

	mu      sync.Mutex
	session *discordgo.Session
	events  chan transport.Delivery
	closed  bool
}

// New 校验配置并创建适配器。
func New(cfg Config) (*Adapter, error) {
	if err := cfg.Account.Validate(); err != nil {
		return nil, err
	}
	if cfg.Token == "" {
		return nil, errors.New("discord: token is required")
	}
	if cfg.EventBufferSize <= 0 {
		cfg.EventBufferSize = 128
	}
	if cfg.Intents == 0 {
		cfg.Intents = discordgo.IntentsGuilds |
			discordgo.IntentsGuildMessages |
			discordgo.IntentsDirectMessages |
			discordgo.IntentsMessageContent |
			discordgo.IntentsGuildMembers |
			discordgo.IntentsGuildMessageReactions
	}
	return &Adapter{cfg: cfg, events: make(chan transport.Delivery, cfg.EventBufferSize)}, nil
}

// Identity 实现 transport.Source。
func (a *Adapter) Identity() identity.AccountRef { return a.cfg.Account }

// Connect 打开 gateway。
func (a *Adapter) Connect(ctx context.Context) error {
	a.mu.Lock()
	if a.session != nil {
		a.mu.Unlock()
		return errors.New("discord: already connected")
	}
	a.mu.Unlock()
	s, err := discordgo.New("Bot " + a.cfg.Token)
	if err != nil {
		return fmt.Errorf("discord: new session: %w", err)
	}
	s.Identify.Intents = a.cfg.Intents
	s.AddHandler(a.onMessageCreate)
	s.AddHandler(a.onMessageUpdate)
	s.AddHandler(a.onMessageDelete)
	s.AddHandler(a.onGuildCreate)
	s.AddHandler(a.onGuildDelete)
	s.AddHandler(a.onMemberAdd)
	s.AddHandler(a.onMemberRemove)
	s.AddHandler(a.onReactionAdd)
	a.mu.Lock()
	a.session = s
	a.mu.Unlock()
	done := make(chan error, 1)
	go func() { done <- s.Open() }()
	select {
	case err := <-done:
		if err != nil {
			a.mu.Lock()
			a.session = nil
			a.mu.Unlock()
			return fmt.Errorf("discord: open: %w", err)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Recv 实现 transport.Source。
func (a *Adapter) Recv(ctx context.Context) ([]transport.Delivery, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case d, ok := <-a.events:
		if !ok {
			return nil, errors.New("discord: closed")
		}
		return []transport.Delivery{d}, nil
	}
}

// Ack 是 no-op：gateway 在事件交付时已确认。
func (a *Adapter) Ack(context.Context, transport.Receipt) error { return nil }

// Nack 是 no-op。
func (a *Adapter) Nack(context.Context, transport.Receipt, error) error { return nil }

// Shard 返回 gateway shard。
func (a *Adapter) Shard() (int, int, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.session == nil {
		return 0, 1, false
	}
	return a.session.ShardID, a.session.ShardCount, a.session.ShardCount > 1
}

// Limits 返回默认配额提示。
func (a *Adapter) Limits() transport.RateLimits { return transport.RateLimits{PerSecond: 5, Burst: 5} }

// Close 关闭 gateway。
func (a *Adapter) Close(context.Context) error {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil
	}
	a.closed = true
	s := a.session
	a.session = nil
	a.mu.Unlock()
	if s != nil {
		return s.Close()
	}
	return nil
}

type wireEvent struct {
	Type       string             `json:"type"`
	Message    *discordgo.Message `json:"message,omitempty"`
	Member     *discordgo.Member  `json:"member,omitempty"`
	Guild      *discordgo.Guild   `json:"guild,omitempty"`
	MessageID  string             `json:"message_id,omitempty"`
	ChannelID  string             `json:"channel_id,omitempty"`
	GuildID    string             `json:"guild_id,omitempty"`
	UserID     string             `json:"user_id,omitempty"`
	Emoji      *discordgo.Emoji   `json:"emoji,omitempty"`
	OccurredAt time.Time          `json:"occurred_at"`
}

func (a *Adapter) emit(w wireEvent) {
	if w.OccurredAt.IsZero() {
		w.OccurredAt = time.Now()
	}
	raw, err := jsonx.Marshal(w)
	if err != nil {
		return
	}
	native := w.Type
	switch {
	case w.Message != nil:
		native += ":" + w.Message.ID
	case w.MessageID != "":
		native += ":" + w.MessageID
	case w.Emoji != nil:
		native += ":" + w.Emoji.ID
	default:
		native += ":" + strconv.FormatInt(w.OccurredAt.UnixNano(), 10)
	}
	chat := w.ChannelID
	if chat == "" {
		chat = w.GuildID
	}
	receipt := event.MakeDedupKey(a.cfg.Account.Tenant, "discord", a.cfg.Account.Account, chat, native)
	select {
	case a.events <- transport.Delivery{Receipt: transport.Receipt(receipt), Raw: transport.RawEvent{Payload: raw}}:
	default:
		// 队列满时丢弃：Discord gateway 不重投，dedup 仍可防止乱序重复。
	}
}

func (a *Adapter) onMessageCreate(_ *discordgo.Session, m *discordgo.MessageCreate) {
	if m == nil || m.Message == nil {
		return
	}
	a.emit(wireEvent{Type: "message_create", Message: m.Message, ChannelID: m.ChannelID, GuildID: m.GuildID, OccurredAt: m.Timestamp})
}

func (a *Adapter) onMessageUpdate(_ *discordgo.Session, m *discordgo.MessageUpdate) {
	if m == nil || m.Message == nil {
		return
	}
	var ts time.Time
	if m.EditedTimestamp != nil {
		ts = *m.EditedTimestamp
	}
	a.emit(wireEvent{Type: "message_update", Message: m.Message, ChannelID: m.ChannelID, GuildID: m.GuildID, OccurredAt: ts})
}

func (a *Adapter) onMessageDelete(_ *discordgo.Session, m *discordgo.MessageDelete) {
	if m == nil {
		return
	}
	a.emit(wireEvent{Type: "message_delete", MessageID: m.ID, ChannelID: m.ChannelID, GuildID: m.GuildID})
}

func (a *Adapter) onGuildCreate(_ *discordgo.Session, g *discordgo.GuildCreate) {
	if g == nil || g.Guild == nil {
		return
	}
	a.emit(wireEvent{Type: "guild_create", Guild: g.Guild, GuildID: g.ID})
}

func (a *Adapter) onGuildDelete(_ *discordgo.Session, g *discordgo.GuildDelete) {
	if g == nil {
		return
	}
	a.emit(wireEvent{Type: "guild_delete", GuildID: g.ID})
}

func (a *Adapter) onMemberAdd(_ *discordgo.Session, m *discordgo.GuildMemberAdd) {
	if m == nil {
		return
	}
	a.emit(wireEvent{Type: "member_add", Member: m.Member, GuildID: m.GuildID, UserID: userID(m.Member)})
}

func (a *Adapter) onMemberRemove(_ *discordgo.Session, m *discordgo.GuildMemberRemove) {
	if m == nil {
		return
	}
	a.emit(wireEvent{Type: "member_remove", Member: m.Member, GuildID: m.GuildID, UserID: userID(m.Member)})
}

func (a *Adapter) onReactionAdd(_ *discordgo.Session, m *discordgo.MessageReactionAdd) {
	if m == nil {
		return
	}
	emoji := m.Emoji
	a.emit(wireEvent{Type: "reaction_add", MessageID: m.MessageID, ChannelID: m.ChannelID, GuildID: m.GuildID, UserID: m.UserID, Emoji: &emoji})
}

func userID(m *discordgo.Member) string {
	if m == nil || m.User == nil {
		return ""
	}
	return m.User.ID
}

// Decode 实现 transport.Codec。
func (a *Adapter) Decode(d transport.Delivery) (event.Event, error) {
	var w wireEvent
	if err := jsonx.Unmarshal(d.Raw.Payload, &w); err != nil {
		return event.Event{}, err
	}
	now := time.Now()
	ev := event.Event{
		Schema:     event.SchemaVersion,
		ID:         "discord:" + string(d.Receipt),
		DedupKey:   string(d.Receipt),
		Tenant:     a.cfg.Account.Tenant,
		Platform:   "discord",
		Account:    a.cfg.Account.Account,
		ReceivedAt: now,
		OccurredAt: w.OccurredAt,
		Seq:        d.Seq,
	}
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = now
	}
	ev.Chat.ID = w.ChannelID
	if ev.Chat.ID == "" {
		ev.Chat.ID = w.GuildID
	}
	ev.Chat.ParentID = w.GuildID
	ev.Chat.IsGroup = w.GuildID != ""
	ev.Chat.IsDM = w.GuildID == "" && w.ChannelID != ""

	switch w.Type {
	case "message_create", "message_update":
		m := w.Message
		if m == nil {
			return event.Event{}, errors.New("discord: message missing")
		}
		ev.NativeID = m.ID
		if w.Type == "message_update" {
			ev.Kind = event.KindMessageUpdate
			ev.Caps.Edited = true
		} else if w.GuildID == "" {
			ev.Kind = event.KindPrivateMessage
		} else {
			ev.Kind = event.KindGroupMessage
		}
		if m.Author != nil {
			ev.Sender.ID = m.Author.ID
			ev.Sender.DisplayName = m.Author.Username
			ev.Sender.IsBot = m.Author.Bot
		}
		if m.Content != "" {
			ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentText, Text: m.Content})
		}
		for _, att := range m.Attachments {
			segType := event.SegmentFile
			if strings.HasPrefix(att.ContentType, "image/") {
				segType = event.SegmentImage
			}
			ev.Segments = append(ev.Segments, event.Segment{Type: segType, URL: att.URL, Name: att.Filename})
		}
		if m.ReferencedMessage != nil {
			ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentReply, ReplyToID: m.ReferencedMessage.ID})
		}
		for _, u := range m.Mentions {
			ev.Caps.Mentions = append(ev.Caps.Mentions, event.User{ID: u.ID, DisplayName: u.Username, IsBot: u.Bot})
		}
	case "message_delete":
		ev.Kind = event.KindMessageDelete
		ev.NativeID = w.MessageID
	case "guild_create":
		ev.Kind = event.KindBotAdded
		if w.Guild != nil {
			ev.Chat.Name = w.Guild.Name
		}
	case "guild_delete":
		ev.Kind = event.KindBotRemoved
	case "member_add":
		ev.Kind = event.KindMemberJoin
		ev.Sender.ID = w.UserID
	case "member_remove":
		ev.Kind = event.KindMemberLeave
		ev.Sender.ID = w.UserID
	case "reaction_add":
		ev.Kind = event.KindReaction
		ev.Sender.ID = w.UserID
		ev.NativeID = w.MessageID
		if w.Emoji != nil {
			ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentText, Text: w.Emoji.Name})
		}
	default:
		ev.Kind = event.KindNotice
	}
	ev.Caps.CanEdit = true
	ev.Caps.CanDelete = true
	ev.Caps.CanReact = true
	return ev, nil
}

// Encode 实现 transport.Codec。
func (a *Adapter) Encode(e effect.Effect) (transport.RawCommand, error) {
	params := map[string]any{"channel_id": e.Chat.ID}
	var method string
	switch e.Action {
	case effect.ActionSend:
		method = "send"
		params["content"] = textOf(e.Message.Segments)
		if path := mediaPath(e.Message.Segments); path != "" {
			method = "send_file"
			params["file_path"] = path
		} else {
			for _, s := range e.Message.Segments {
				if s.Type == event.SegmentFile || s.Type == event.SegmentImage {
					if s.URL != "" {
						params["content"] = strings.TrimSpace(params["content"].(string) + "\n" + s.URL)
					}
				}
			}
		}
	case effect.ActionEdit:
		if e.Message.MessageID == "" {
			return transport.RawCommand{}, errors.New("discord: edit requires message id")
		}
		method = "edit"
		params["message_id"] = e.Message.MessageID
		params["content"] = textOf(e.Message.Segments)
	case effect.ActionDelete:
		if e.Message.MessageID == "" {
			return transport.RawCommand{}, errors.New("discord: delete requires message id")
		}
		method = "delete"
		params["message_id"] = e.Message.MessageID
	case effect.ActionReact:
		if e.Message.MessageID == "" {
			return transport.RawCommand{}, errors.New("discord: react requires message id")
		}
		method = "react"
		params["message_id"] = e.Message.MessageID
		params["emoji"] = textOf(e.Message.Segments)
	case effect.ActionMute:
		if e.Target == "" || e.Chat.ParentID == "" {
			return transport.RawCommand{}, errors.New("discord: timeout requires guild and target")
		}
		method = "timeout"
		params["guild_id"] = e.Chat.ParentID
		params["user_id"] = e.Target
		params["until"] = time.Now().Add(e.Message.Duration).UTC().Format(time.RFC3339)
	case effect.ActionKick:
		if e.Target == "" || e.Chat.ParentID == "" {
			return transport.RawCommand{}, errors.New("discord: kick requires guild and target")
		}
		method = "kick"
		params["guild_id"] = e.Chat.ParentID
		params["user_id"] = e.Target
	default:
		return transport.RawCommand{}, fmt.Errorf("discord: unsupported action %s", e.Action)
	}
	payload, err := jsonx.Marshal(map[string]any{"method": method, "params": params})
	if err != nil {
		return transport.RawCommand{}, err
	}
	return transport.RawCommand{Account: a.cfg.Account, ChatID: e.Chat.ID, Payload: payload}, nil
}

func mediaPath(segs []event.Segment) string {
	for _, s := range segs {
		if s.Type != event.SegmentImage && s.Type != event.SegmentFile {
			continue
		}
		if path := event.SegmentFilePath(s); path != "" {
			return path
		}
	}
	return ""
}

func textOf(segs []event.Segment) string {
	var b strings.Builder
	for _, s := range segs {
		switch s.Type {
		case event.SegmentText:
			b.WriteString(s.Text)
		case event.SegmentMention:
			b.WriteString("<@" + s.UserID + ">")
		}
	}
	return strings.TrimSpace(b.String())
}

// Send 实现 transport.Sink。
func (a *Adapter) Send(ctx context.Context, cmd transport.RawCommand) (transport.Receipt, error) {
	a.mu.Lock()
	s := a.session
	a.mu.Unlock()
	if s == nil {
		return "", errors.New("discord: not connected")
	}
	var call struct {
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
		return "", err
	}
	channelID, _ := call.Params["channel_id"].(string)
	switch call.Method {
	case "send":
		content, _ := call.Params["content"].(string)
		msg, err := s.ChannelMessageSendComplex(channelID, &discordgo.MessageSend{Content: content})
		if err != nil {
			return "", err
		}
		return transport.Receipt(msg.ID), nil
	case "send_file":
		content, _ := call.Params["content"].(string)
		path, _ := call.Params["file_path"].(string)
		f, err := os.Open(path)
		if err != nil {
			return "", err
		}
		defer func() { _ = f.Close() }()
		msg, err := s.ChannelMessageSendComplex(channelID, &discordgo.MessageSend{
			Content: content,
			Files: []*discordgo.File{{
				Name:   filepath.Base(path),
				Reader: f,
			}},
		})
		if err != nil {
			return "", err
		}
		return transport.Receipt(msg.ID), nil
	case "edit":
		messageID, _ := call.Params["message_id"].(string)
		content, _ := call.Params["content"].(string)
		msg, err := s.ChannelMessageEdit(channelID, messageID, content)
		if err != nil {
			return "", err
		}
		return transport.Receipt(msg.ID), nil
	case "delete":
		messageID, _ := call.Params["message_id"].(string)
		return "", s.ChannelMessageDelete(channelID, messageID)
	case "react":
		messageID, _ := call.Params["message_id"].(string)
		emoji, _ := call.Params["emoji"].(string)
		return "", s.MessageReactionAdd(channelID, messageID, emoji)
	case "timeout":
		guildID, _ := call.Params["guild_id"].(string)
		userID, _ := call.Params["user_id"].(string)
		var until time.Time
		if raw, ok := call.Params["until"].(string); ok {
			until, _ = time.Parse(time.RFC3339, raw)
		}
		return "", s.GuildMemberTimeout(guildID, userID, &until)
	case "kick":
		guildID, _ := call.Params["guild_id"].(string)
		userID, _ := call.Params["user_id"].(string)
		return "", s.GuildMemberDelete(guildID, userID)
	default:
		return "", fmt.Errorf("discord: unsupported method %q", call.Method)
	}
}

// Capabilities 实现 transport.CapabilityReporter。
func (a *Adapter) Capabilities() transport.Capabilities {
	return transport.Capabilities{
		Actions:       transport.CapSend | transport.CapEdit | transport.CapDelete | transport.CapReact,
		MaxTextBytes:  2000,
		MaxMediaBytes: 8 << 20,
		MediaUpload:   true,
		MultiMedia:    true,
		Shardable:     true,
	}
}
