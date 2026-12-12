// Package telegram 是 v2 的 Telegram Bot 适配器（long polling）。
//
// 实现 Source/Codec/Sink：消息/编辑/回调/成员事件入站，发送/编辑/撤回/回应出站。
// getUpdates 的 offset 在 Ack（spool 持久化成功）后推进，崩溃时最多重复投递。
package telegram

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// Config 是 Telegram 适配器配置。
type Config struct {
	Account identity.AccountRef
	// Token 是 BotFather 颁发的 token。
	Token string
	// BaseURL 默认 https://api.telegram.org（测试可指向 httptest）。
	BaseURL string
	// PollTimeout 是 getUpdates 的长轮询秒数，默认 30。
	PollTimeout time.Duration
	// HTTPClient 可选。
	HTTPClient *http.Client
	// AllowedUpdates 可选；默认 ["message","edited_message","callback_query","my_chat_member"]。
	AllowedUpdates []string
}

// Adapter 同时实现 transport.Source、Codec、Sink。
type Adapter struct {
	cfg    Config
	client *http.Client

	mu        sync.Mutex
	offset    int64
	connected bool
	closed    bool
}

// New 校验配置并创建适配器。
func New(cfg Config) (*Adapter, error) {
	if err := cfg.Account.Validate(); err != nil {
		return nil, err
	}
	if cfg.Token == "" {
		return nil, errors.New("telegram: token is required")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://api.telegram.org"
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.PollTimeout <= 0 {
		cfg.PollTimeout = 30 * time.Second
	}
	if len(cfg.AllowedUpdates) == 0 {
		cfg.AllowedUpdates = []string{"message", "edited_message", "callback_query", "my_chat_member"}
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: cfg.PollTimeout + 15*time.Second}
	}
	return &Adapter{cfg: cfg, client: client}, nil
}

// Identity 实现 transport.Source。
func (a *Adapter) Identity() identity.AccountRef { return a.cfg.Account }

// Connect 校验 token 并标记连接。
func (a *Adapter) Connect(ctx context.Context) error {
	a.mu.Lock()
	if a.connected {
		a.mu.Unlock()
		return errors.New("telegram: already connected")
	}
	a.mu.Unlock()
	var me struct {
		ID       int64  `json:"id"`
		Username string `json:"username"`
	}
	if err := a.call(ctx, "getMe", nil, &me); err != nil {
		return fmt.Errorf("telegram: getMe: %w", err)
	}
	a.mu.Lock()
	a.connected = true
	if a.offset == 0 {
		a.offset = 1
	}
	a.mu.Unlock()
	return nil
}

// Recv 实现 transport.Source：长轮询 getUpdates。
func (a *Adapter) Recv(ctx context.Context) ([]transport.Delivery, error) {
	a.mu.Lock()
	if !a.connected || a.closed {
		a.mu.Unlock()
		return nil, errors.New("telegram: not connected")
	}
	offset := a.offset
	a.mu.Unlock()

	params := map[string]any{
		"offset":          offset,
		"timeout":         int(a.cfg.PollTimeout.Seconds()),
		"allowed_updates": a.cfg.AllowedUpdates,
	}
	var updates []update
	if err := a.call(ctx, "getUpdates", params, &updates); err != nil {
		return nil, fmt.Errorf("telegram: getUpdates: %w", err)
	}
	out := make([]transport.Delivery, 0, len(updates))
	for _, u := range updates {
		raw, err := jsonx.Marshal(u)
		if err != nil {
			continue
		}
		cursor := transport.Cursor(fmt.Sprintf("tg:%d", u.UpdateID))
		out = append(out, transport.Delivery{
			Receipt: transport.Receipt(fmt.Sprintf("tg:%d", u.UpdateID)),
			Raw:     transport.RawEvent{Payload: raw},
			Cursor:  &cursor,
		})
	}
	return out, nil
}

// Ack 在 spool 持久化后推进 offset。
func (a *Adapter) Ack(_ context.Context, receipt transport.Receipt) error {
	id, ok := parseReceipt(receipt)
	if !ok {
		return nil
	}
	a.mu.Lock()
	if id+1 > a.offset {
		a.offset = id + 1
	}
	a.mu.Unlock()
	return nil
}

// Nack 是 no-op：offset 不推进，下轮会重投。
func (a *Adapter) Nack(context.Context, transport.Receipt, error) error { return nil }

// CommitCursor 在 spool 持久化后推进 offset。
func (a *Adapter) CommitCursor(_ context.Context, cursor transport.Cursor) error {
	s := string(cursor)
	if !strings.HasPrefix(s, "tg:") {
		return nil
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(s, "tg:"), 10, 64)
	if err != nil {
		return nil
	}
	a.mu.Lock()
	if id+1 > a.offset {
		a.offset = id + 1
	}
	a.mu.Unlock()
	return nil
}

// Shard 表示 Telegram 无分片。
func (a *Adapter) Shard() (int, int, bool) { return 0, 1, false }

// Limits 返回 Telegram 的常见发送配额提示。
func (a *Adapter) Limits() transport.RateLimits {
	return transport.RateLimits{PerSecond: 30, Burst: 30}
}

// Close 标记关闭。
func (a *Adapter) Close(context.Context) error {
	a.mu.Lock()
	a.closed = true
	a.connected = false
	a.mu.Unlock()
	return nil
}

func parseReceipt(r transport.Receipt) (int64, bool) {
	s := string(r)
	if !strings.HasPrefix(s, "tg:") {
		return 0, false
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(s, "tg:"), 10, 64)
	return id, err == nil
}

type update struct {
	UpdateID      int64              `json:"update_id"`
	Message       *message           `json:"message"`
	EditedMessage *message           `json:"edited_message"`
	CallbackQuery *callbackQuery     `json:"callback_query"`
	MyChatMember  *chatMemberUpdated `json:"my_chat_member"`
}

type user struct {
	ID        int64  `json:"id"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Username  string `json:"username"`
	IsBot     bool   `json:"is_bot"`
}

func (u *user) display() string {
	if u == nil {
		return ""
	}
	if u.Username != "" {
		return u.Username
	}
	return strings.TrimSpace(u.FirstName + " " + u.LastName)
}

type chat struct {
	ID       int64  `json:"id"`
	Type     string `json:"type"`
	Title    string `json:"title"`
	Username string `json:"username"`
}

type photoSize struct {
	FileID   string `json:"file_id"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	FileSize int64  `json:"file_size"`
}

type document struct {
	FileID   string `json:"file_id"`
	FileName string `json:"file_name"`
	MimeType string `json:"mime_type"`
	FileSize int64  `json:"file_size"`
}

type message struct {
	MessageID      int64       `json:"message_id"`
	Date           int64       `json:"date"`
	Chat           chat        `json:"chat"`
	From           *user       `json:"from"`
	Text           string      `json:"text"`
	Caption        string      `json:"caption"`
	Photo          []photoSize `json:"photo"`
	Document       *document   `json:"document"`
	ReplyToMessage *message    `json:"reply_to_message"`
	NewChatMembers []user      `json:"new_chat_members"`
	LeftChatMember *user       `json:"left_chat_member"`
}

type callbackQuery struct {
	ID      string   `json:"id"`
	From    *user    `json:"from"`
	Message *message `json:"message"`
	Data    string   `json:"data"`
}

type chatMemberUpdated struct {
	Chat          chat       `json:"chat"`
	From          *user      `json:"from"`
	NewChatMember chatMember `json:"new_chat_member"`
}

type chatMember struct {
	User   *user  `json:"user"`
	Status string `json:"status"`
}

// Decode 实现 transport.Codec。
func (a *Adapter) Decode(d transport.Delivery) (event.Event, error) {
	var u update
	if err := jsonx.Unmarshal(d.Raw.Payload, &u); err != nil {
		return event.Event{}, err
	}
	now := time.Now()
	ev := event.Event{
		Schema:     event.SchemaVersion,
		ID:         fmt.Sprintf("telegram:%d", u.UpdateID),
		DedupKey:   string(d.Receipt),
		Tenant:     a.cfg.Account.Tenant,
		Platform:   "telegram",
		Account:    a.cfg.Account.Account,
		ReceivedAt: now,
		Seq:        d.Seq,
	}
	if ev.DedupKey == "" {
		ev.DedupKey = event.MakeDedupKey(a.cfg.Account.Tenant, "telegram", a.cfg.Account.Account, "update", strconv.FormatInt(u.UpdateID, 10))
	}
	switch {
	case u.Message != nil:
		fillMessage(&ev, u.Message, false)
	case u.EditedMessage != nil:
		fillMessage(&ev, u.EditedMessage, true)
	case u.CallbackQuery != nil:
		ev.Kind = event.KindInteraction
		if u.CallbackQuery.Message != nil {
			fillChat(&ev, u.CallbackQuery.Message.Chat)
			ev.NativeID = strconv.FormatInt(u.CallbackQuery.Message.MessageID, 10)
		}
		if u.CallbackQuery.From != nil {
			fillSender(&ev, *u.CallbackQuery.From)
		}
		if u.CallbackQuery.Data != "" {
			ev.Segments = []event.Segment{{Type: event.SegmentText, Text: u.CallbackQuery.Data}}
		}
	case u.MyChatMember != nil:
		fillChat(&ev, u.MyChatMember.Chat)
		if u.MyChatMember.From != nil {
			fillSender(&ev, *u.MyChatMember.From)
		}
		if u.MyChatMember.NewChatMember.Status == "member" || u.MyChatMember.NewChatMember.Status == "administrator" {
			ev.Kind = event.KindBotAdded
		} else {
			ev.Kind = event.KindBotRemoved
		}
	default:
		return event.Event{}, errors.New("telegram: unsupported update")
	}
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = now
	}
	return ev, nil
}

func fillMessage(ev *event.Event, m *message, edited bool) {
	fillChat(ev, m.Chat)
	if m.From != nil {
		fillSender(ev, *m.From)
	}
	ev.NativeID = strconv.FormatInt(m.MessageID, 10)
	ev.OccurredAt = time.Unix(m.Date, 0)
	text := m.Text
	if text == "" {
		text = m.Caption
	}
	switch {
	case edited:
		ev.Kind = event.KindMessageUpdate
		ev.Caps.Edited = true
	case len(m.NewChatMembers) > 0:
		ev.Kind = event.KindMemberJoin
		fillSender(ev, m.NewChatMembers[0])
	case m.LeftChatMember != nil:
		ev.Kind = event.KindMemberLeave
	case m.Chat.Type == "private":
		ev.Kind = event.KindPrivateMessage
	case m.Chat.Type == "channel":
		ev.Kind = event.KindGuildMessage
	default:
		ev.Kind = event.KindGroupMessage
	}
	if text != "" {
		ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentText, Text: text})
	}
	if len(m.Photo) > 0 {
		largest := m.Photo[len(m.Photo)-1]
		ev.Segments = append(ev.Segments, event.Segment{
			Type: event.SegmentImage,
			Extra: map[string]jsonx.RawMessage{
				"telegram_file_id": jsonx.RawMessage(strconv.Quote(largest.FileID)),
			},
		})
	}
	if m.Document != nil {
		ev.Segments = append(ev.Segments, event.Segment{
			Type: event.SegmentFile,
			Name: m.Document.FileName,
			Extra: map[string]jsonx.RawMessage{
				"telegram_file_id": jsonx.RawMessage(strconv.Quote(m.Document.FileID)),
				"mime":             jsonx.RawMessage(strconv.Quote(m.Document.MimeType)),
			},
		})
	}
	if edited {
		ev.Caps.CanEdit = true
	}
	ev.Caps.CanDelete = true
}

func fillChat(ev *event.Event, c chat) {
	ev.Chat.ID = strconv.FormatInt(c.ID, 10)
	ev.Chat.Name = c.Title
	if ev.Chat.Name == "" {
		ev.Chat.Name = c.Username
	}
	ev.Chat.IsGroup = c.Type == "group" || c.Type == "supergroup"
	ev.Chat.IsDM = c.Type == "private"
}

func fillSender(ev *event.Event, u user) {
	ev.Sender.ID = strconv.FormatInt(u.ID, 10)
	ev.Sender.DisplayName = u.display()
	ev.Sender.IsBot = u.IsBot
}

// Encode 实现 transport.Codec。
func (a *Adapter) Encode(e effect.Effect) (transport.RawCommand, error) {
	chatID := e.Chat.ID
	if chatID == "" {
		return transport.RawCommand{}, errors.New("telegram: chat id is required")
	}
	params := map[string]any{"chat_id": chatID}
	var method string
	switch e.Action {
	case effect.ActionSend:
		text, image := flatten(e.Message.Segments)
		if path, kind := mediaPath(e.Message.Segments); path != "" {
			if kind == event.SegmentImage {
				method = "sendPhotoFile"
				params["photo_file"] = path
			} else {
				method = "sendDocumentFile"
				params["document_file"] = path
			}
			if text != "" {
				params["caption"] = text
			}
		} else if image != "" && text == "" {
			method = "sendPhoto"
			params["photo"] = image
		} else {
			method = "sendMessage"
			params["text"] = text
			if image != "" {
				params["text"] = strings.TrimSpace(text + "\n" + image)
			}
		}
	case effect.ActionEdit:
		if e.Message.MessageID == "" {
			return transport.RawCommand{}, errors.New("telegram: edit requires message id")
		}
		method = "editMessageText"
		params["message_id"] = e.Message.MessageID
		text, _ := flatten(e.Message.Segments)
		params["text"] = text
	case effect.ActionDelete:
		if e.Message.MessageID == "" {
			return transport.RawCommand{}, errors.New("telegram: delete requires message id")
		}
		method = "deleteMessage"
		params["message_id"] = e.Message.MessageID
	case effect.ActionReact:
		if e.Message.MessageID == "" {
			return transport.RawCommand{}, errors.New("telegram: react requires message id")
		}
		method = "setMessageReaction"
		params["message_id"] = e.Message.MessageID
		emoji, _ := flatten(e.Message.Segments)
		params["reaction"] = []map[string]any{{"type": "emoji", "emoji": strings.TrimSpace(emoji)}}
	case effect.ActionMute:
		if e.Target == "" {
			return transport.RawCommand{}, errors.New("telegram: mute requires target")
		}
		method = "restrictChatMember"
		params["user_id"] = e.Target
		params["permissions"] = map[string]any{"can_send_messages": false}
		if e.Message.Duration > 0 {
			params["until_date"] = time.Now().Add(e.Message.Duration).Unix()
		}
	case effect.ActionKick:
		if e.Target == "" {
			return transport.RawCommand{}, errors.New("telegram: kick requires target")
		}
		method = "banChatMember"
		params["user_id"] = e.Target
	default:
		return transport.RawCommand{}, fmt.Errorf("telegram: unsupported action %s", e.Action)
	}
	payload, err := jsonx.Marshal(map[string]any{"method": method, "params": params})
	if err != nil {
		return transport.RawCommand{}, err
	}
	return transport.RawCommand{Account: a.cfg.Account, ChatID: chatID, Payload: payload}, nil
}

func flatten(segs []event.Segment) (text, image string) {
	var b strings.Builder
	for _, s := range segs {
		switch s.Type {
		case event.SegmentText:
			b.WriteString(s.Text)
		case event.SegmentImage, event.SegmentFile:
			if image == "" {
				image = s.URL
			}
			if s.URL == "" {
				if raw, ok := s.Extra["telegram_file_id"]; ok {
					var id string
					if jsonx.Unmarshal(raw, &id) == nil && image == "" {
						image = id
					}
				}
			}
		case event.SegmentMention:
			b.WriteString("@" + s.UserID)
		}
	}
	return strings.TrimSpace(b.String()), image
}

func mediaPath(segs []event.Segment) (string, event.SegmentType) {
	for _, s := range segs {
		if s.Type != event.SegmentImage && s.Type != event.SegmentFile {
			continue
		}
		if path := event.SegmentFilePath(s); path != "" {
			return path, s.Type
		}
	}
	return "", ""
}

// Send 实现 transport.Sink。
func (a *Adapter) Send(ctx context.Context, cmd transport.RawCommand) (transport.Receipt, error) {
	var call struct {
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
		return "", fmt.Errorf("telegram: decode command: %w", err)
	}
	if strings.HasSuffix(call.Method, "File") {
		return a.sendFile(ctx, call.Method, call.Params)
	}
	var result jsonx.RawMessage
	if err := a.call(ctx, call.Method, call.Params, &result); err != nil {
		return "", err
	}
	var msg struct {
		MessageID int64 `json:"message_id"`
	}
	if len(result) > 0 && result[0] == '{' {
		if err := jsonx.Unmarshal(result, &msg); err == nil && msg.MessageID != 0 {
			return transport.Receipt(strconv.FormatInt(msg.MessageID, 10)), nil
		}
	}
	return transport.Receipt("tg:ok"), nil
}

type apiResponse struct {
	OK          bool             `json:"ok"`
	Result      jsonx.RawMessage `json:"result"`
	ErrorCode   int              `json:"error_code"`
	Description string           `json:"description"`
	Parameters  struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters"`
}

func (a *Adapter) sendFile(ctx context.Context, method string, params map[string]any) (transport.Receipt, error) {
	path, _ := params["photo_file"].(string)
	field := "photo"
	if path == "" {
		path, _ = params["document_file"].(string)
		field = "document"
	}
	if path == "" {
		return "", errors.New("telegram: missing file path")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("telegram: open media: %w", err)
	}
	defer func() { _ = file.Close() }()
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	if chatID, ok := params["chat_id"].(string); ok {
		_ = writer.WriteField("chat_id", chatID)
	}
	if caption, ok := params["caption"].(string); ok && caption != "" {
		_ = writer.WriteField("caption", caption)
	}
	part, err := writer.CreateFormFile(field, filepath.Base(path))
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(part, file); err != nil {
		return "", err
	}
	if err := writer.Close(); err != nil {
		return "", err
	}
	endpoint := a.cfg.BaseURL + "/bot" + a.cfg.Token + "/" + method
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &buf)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	resp, err := a.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return "", err
	}
	var api apiResponse
	if err := jsonx.Unmarshal(raw, &api); err != nil {
		return "", fmt.Errorf("telegram: decode file response: %w", err)
	}
	if !api.OK {
		return "", fmt.Errorf("telegram: api error %d: %s", api.ErrorCode, api.Description)
	}
	var msg struct {
		MessageID int64 `json:"message_id"`
	}
	if len(api.Result) > 0 {
		_ = jsonx.Unmarshal(api.Result, &msg)
	}
	if msg.MessageID != 0 {
		return transport.Receipt(strconv.FormatInt(msg.MessageID, 10)), nil
	}
	return transport.Receipt("tg:ok"), nil
}

func (a *Adapter) call(ctx context.Context, method string, params any, out any) error {
	body := []byte("{}")
	if params != nil {
		raw, err := jsonx.Marshal(params)
		if err != nil {
			return err
		}
		body = raw
	}
	endpoint := a.cfg.BaseURL + "/bot" + a.cfg.Token + "/" + method
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	var api apiResponse
	if err := jsonx.Unmarshal(raw, &api); err != nil {
		return fmt.Errorf("telegram: decode response (status %d): %w", resp.StatusCode, err)
	}
	if !api.OK {
		if api.ErrorCode == http.StatusTooManyRequests && api.Parameters.RetryAfter > 0 {
			return &transport.RateLimitedError{
				After:   time.Duration(api.Parameters.RetryAfter) * time.Second,
				Message: api.Description,
			}
		}
		return fmt.Errorf("telegram: api error %d: %s", api.ErrorCode, api.Description)
	}
	if out != nil && len(api.Result) > 0 {
		if err := jsonx.Unmarshal(api.Result, out); err != nil {
			return fmt.Errorf("telegram: decode result: %w", err)
		}
	}
	return nil
}

// APIURL 返回 getUpdates 的完整 URL，便于诊断。
func (a *Adapter) APIURL(method string) string {
	return a.cfg.BaseURL + "/bot<token>/" + url.PathEscape(method)
}

// Capabilities 实现 transport.CapabilityReporter。
func (a *Adapter) Capabilities() transport.Capabilities {
	return transport.Capabilities{
		Actions:       transport.CapSend | transport.CapEdit | transport.CapDelete | transport.CapReact,
		MaxTextBytes:  4096,
		MaxMediaBytes: 50 << 20,
		MediaUpload:   true,
		MultiMedia:    false,
	}
}
