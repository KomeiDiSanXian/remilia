// Package wechat 是 v2 的企业微信智能机器人适配器（URL 回调模式）。
//
// 入站：企业微信 AES-256-CBC 回调（msg_signature 校验 + 解密），
// 出站：response_url 被动回复（一次一小时内有效），窗口过期返回
// effect.ErrReplyWindowExpired，交给 outbox 的 reply_policy 处理。
package wechat

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const (
	wecomPadBlockSize = 32
	randomPrefixLen   = 16
	msgLenFieldLen    = 4
	passiveTTL        = time.Hour
)

// Config 是 WeChat 智能机器人配置（webhook 模式）。
type Config struct {
	Account identity.AccountRef
	BotID   string
	Token   string
	// EncodingAESKey 是 43 位 Base64（可带 =）。
	EncodingAESKey string
	ListenAddr     string
	// Path 默认 /wechat/webhook。
	Path string
	// HTTPClient 可选（response_url 回复）。
	HTTPClient *http.Client
	// EventBufferSize 默认 128。
	EventBufferSize int
}

// Adapter 同时实现 transport.Source、Codec、Sink。
type Adapter struct {
	cfg    Config
	crypt  *wxCrypt
	client *http.Client

	mu      sync.Mutex
	server  *http.Server
	ln      net.Listener
	events  chan transport.Delivery
	closed  bool
	tickets map[string]string
	expires map[string]time.Time
}

// New 校验配置并创建适配器。
func New(cfg Config) (*Adapter, error) {
	if err := cfg.Account.Validate(); err != nil {
		return nil, err
	}
	if cfg.Token == "" || cfg.EncodingAESKey == "" {
		return nil, errors.New("wechat: token and encoding_aes_key are required")
	}
	if cfg.ListenAddr == "" {
		return nil, errors.New("wechat: listen is required")
	}
	if cfg.Path == "" {
		cfg.Path = "/wechat/webhook"
	}
	if cfg.EventBufferSize <= 0 {
		cfg.EventBufferSize = 128
	}
	crypt, err := newWXCrypt(cfg.Token, cfg.EncodingAESKey)
	if err != nil {
		return nil, err
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return &Adapter{
		cfg: cfg, crypt: crypt, client: client,
		events:  make(chan transport.Delivery, cfg.EventBufferSize),
		tickets: make(map[string]string),
		expires: make(map[string]time.Time),
	}, nil
}

// Identity 实现 transport.Source。
func (a *Adapter) Identity() identity.AccountRef { return a.cfg.Account }

// Connect 启动 webhook server。
func (a *Adapter) Connect(context.Context) error {
	a.mu.Lock()
	if a.server != nil {
		a.mu.Unlock()
		return errors.New("wechat: already connected")
	}
	mux := http.NewServeMux()
	mux.HandleFunc(a.cfg.Path, a.handleWebhook)
	ln, err := net.Listen("tcp", a.cfg.ListenAddr)
	if err != nil {
		a.mu.Unlock()
		return fmt.Errorf("wechat: listen: %w", err)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	a.server = srv
	a.ln = ln
	a.mu.Unlock()
	go func() { _ = srv.Serve(ln) }()
	return nil
}

// Addr 返回实际监听地址。
func (a *Adapter) Addr() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ln == nil {
		return ""
	}
	return a.ln.Addr().String()
}

// Recv 实现 transport.Source。
func (a *Adapter) Recv(ctx context.Context) ([]transport.Delivery, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case d, ok := <-a.events:
		if !ok {
			return nil, errors.New("wechat: closed")
		}
		return []transport.Delivery{d}, nil
	}
}

// Ack 是 no-op：webhook 已在入站时返回 200。
func (a *Adapter) Ack(context.Context, transport.Receipt) error { return nil }

// Nack 是 no-op。
func (a *Adapter) Nack(context.Context, transport.Receipt, error) error { return nil }

// Shard 表示企业微信无分片。
func (a *Adapter) Shard() (int, int, bool) { return 0, 1, false }

// Limits 返回企业微信常见配额提示。
func (a *Adapter) Limits() transport.RateLimits {
	return transport.RateLimits{PerSecond: 20, Burst: 20}
}

// Capabilities 实现 transport.CapabilityReporter。
func (a *Adapter) Capabilities() transport.Capabilities {
	return transport.Capabilities{
		Actions:      transport.CapSend,
		MaxTextBytes: 20480,
		Passive:      transport.PassiveLimits{MaxAge: passiveTTL, MaxReplies: 1},
	}
}

// Close 关闭 server。
func (a *Adapter) Close(ctx context.Context) error {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil
	}
	a.closed = true
	srv := a.server
	a.server = nil
	a.ln = nil
	a.mu.Unlock()
	if srv == nil {
		return nil
	}
	if err := srv.Shutdown(ctx); err != nil && !errors.Is(err, net.ErrClosed) {
		return err
	}
	return nil
}

type callback struct {
	MsgID      string `json:"msgid"`
	AIBotID    string `json:"aibotid"`
	CreateTime int64  `json:"create_time"`
	ChatID     string `json:"chatid"`
	ChatType   string `json:"chattype"`
	From       struct {
		UserID string `json:"userid"`
		CorpID string `json:"corpid"`
	} `json:"from"`
	ResponseURL string `json:"response_url"`
	MsgType     string `json:"msgtype"`
	Text        *struct {
		Content string `json:"content"`
	} `json:"text"`
	Image *struct {
		URL string `json:"url"`
	} `json:"image"`
	Voice *struct {
		Content string `json:"content"`
	} `json:"voice"`
	File *struct {
		URL  string `json:"url"`
		Name string `json:"name"`
		Size int    `json:"size"`
	} `json:"file"`
	Mixed *struct {
		Items []struct {
			MsgType string `json:"msgtype"`
			Text    *struct {
				Content string `json:"content"`
			} `json:"text"`
			Image *struct {
				URL string `json:"url"`
			} `json:"image"`
		} `json:"msg_item"`
	} `json:"mixed"`
}

func (a *Adapter) handleWebhook(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	msgSig := q.Get("msg_signature")
	ts := q.Get("timestamp")
	nonce := q.Get("nonce")
	if r.Method == http.MethodGet {
		plain, err := a.crypt.VerifyURL(msgSig, ts, nonce, q.Get("echostr"))
		if err != nil {
			http.Error(w, "invalid signature", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, plain)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		http.Error(w, "read", http.StatusBadRequest)
		return
	}
	var env struct {
		Encrypt string `json:"encrypt"`
	}
	if err := jsonx.Unmarshal(body, &env); err != nil || env.Encrypt == "" {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	plain, err := a.crypt.DecryptMessage(msgSig, ts, nonce, env.Encrypt)
	if err != nil {
		http.Error(w, "invalid signature", http.StatusForbidden)
		return
	}
	var cb callback
	if err := jsonx.Unmarshal([]byte(plain), &cb); err != nil {
		http.Error(w, "bad payload", http.StatusBadRequest)
		return
	}
	if cb.MsgID != "" {
		chat := cb.ChatID
		if chat == "" {
			chat = cb.From.UserID
		}
		receipt := event.MakeDedupKey(a.cfg.Account.Tenant, "wechat", a.cfg.Account.Account, chat, cb.MsgID)
		if cb.ResponseURL != "" {
			a.putTicket(receipt, cb.ResponseURL)
		}
		d := transport.Delivery{Receipt: transport.Receipt(receipt), Raw: transport.RawEvent{Payload: []byte(plain)}}
		select {
		case a.events <- d:
		default:
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

func (a *Adapter) putTicket(key, url string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	for k, exp := range a.expires {
		if now.After(exp) {
			delete(a.expires, k)
			delete(a.tickets, k)
		}
	}
	a.tickets[key] = url
	a.expires[key] = now.Add(passiveTTL)
}

func (a *Adapter) getTicket(key string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	url, ok := a.tickets[key]
	if !ok {
		return "", false
	}
	if time.Now().After(a.expires[key]) {
		delete(a.tickets, key)
		delete(a.expires, key)
		return "", false
	}
	return url, true
}

// Decode 实现 transport.Codec。
func (a *Adapter) Decode(d transport.Delivery) (event.Event, error) {
	var cb callback
	if err := jsonx.Unmarshal(d.Raw.Payload, &cb); err != nil {
		return event.Event{}, err
	}
	now := time.Now()
	ev := event.Event{
		Schema:     event.SchemaVersion,
		ID:         "wechat:" + cb.MsgID,
		DedupKey:   string(d.Receipt),
		NativeID:   cb.MsgID,
		Tenant:     a.cfg.Account.Tenant,
		Platform:   "wechat",
		Account:    a.cfg.Account.Account,
		ReceivedAt: now,
		OccurredAt: now,
		Seq:        d.Seq,
	}
	if cb.CreateTime > 0 {
		ev.OccurredAt = time.Unix(cb.CreateTime, 0)
	}
	chat := cb.ChatID
	if chat == "" {
		chat = cb.From.UserID
	}
	ev.Chat.ID = chat
	ev.Chat.IsGroup = cb.ChatType == "group"
	ev.Chat.IsDM = !ev.Chat.IsGroup
	ev.Sender.ID = cb.From.UserID
	if ev.Chat.IsGroup {
		ev.Kind = event.KindGroupMessage
	} else {
		ev.Kind = event.KindPrivateMessage
	}
	addText := func(text string) {
		if text != "" {
			ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentText, Text: text})
		}
	}
	switch cb.MsgType {
	case "text":
		if cb.Text != nil {
			addText(cb.Text.Content)
		}
	case "voice":
		if cb.Voice != nil {
			addText(cb.Voice.Content)
		}
	case "image":
		if cb.Image != nil && cb.Image.URL != "" {
			ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentImage, URL: cb.Image.URL})
		}
	case "file":
		if cb.File != nil {
			ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentFile, URL: cb.File.URL, Name: cb.File.Name, Size: int64(cb.File.Size)})
		}
	case "mixed":
		if cb.Mixed != nil {
			for _, item := range cb.Mixed.Items {
				if item.Text != nil {
					addText(item.Text.Content)
				}
				if item.Image != nil && item.Image.URL != "" {
					ev.Segments = append(ev.Segments, event.Segment{Type: event.SegmentImage, URL: item.Image.URL})
				}
			}
		}
	case "event":
		ev.Kind = event.KindNotice
	}
	return ev, nil
}

// Encode 实现 transport.Codec。
func (a *Adapter) Encode(e effect.Effect) (transport.RawCommand, error) {
	if e.Action != effect.ActionSend {
		return transport.RawCommand{}, fmt.Errorf("wechat: unsupported action %s", e.Action)
	}
	url, ok := a.getTicket(e.ReplyTo)
	if !ok {
		return transport.RawCommand{}, effect.ErrReplyWindowExpired
	}
	text := textOf(e.Message.Segments)
	if text == "" {
		return transport.RawCommand{}, errors.New("wechat: empty content")
	}
	body, err := jsonx.Marshal(map[string]any{
		"msgtype":  "markdown",
		"markdown": map[string]string{"content": text},
	})
	if err != nil {
		return transport.RawCommand{}, err
	}
	return transport.RawCommand{Account: a.cfg.Account, ChatID: e.Chat.ID, Payload: body, Headers: map[string]string{"response_url": url}}, nil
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
	url := cmd.Headers["response_url"]
	if url == "" {
		return "", errors.New("wechat: missing response_url")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(cmd.Payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("wechat: response_url status %d", resp.StatusCode)
	}
	return transport.Receipt("wechat:ok"), nil
}

// wxCrypt 实现企业微信回调签名与 AES 解密。
type wxCrypt struct {
	token string
	key   []byte
}

func newWXCrypt(token, encodingAESKey string) (*wxCrypt, error) {
	s := strings.TrimSpace(encodingAESKey)
	if s == "" {
		return nil, errors.New("wechat: encoding_aes_key is empty")
	}
	if pad := len(s) % 4; pad != 0 {
		s += strings.Repeat("=", 4-pad)
	}
	key, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(key) != 32 {
		return nil, errors.New("wechat: encoding_aes_key must decode to 32 bytes")
	}
	return &wxCrypt{token: token, key: key}, nil
}

func (c *wxCrypt) signature(ts, nonce, encrypt string) string {
	parts := []string{c.token, ts, nonce, encrypt}
	sort.Strings(parts)
	sum := sha1.Sum([]byte(strings.Join(parts, "")))
	return hex.EncodeToString(sum[:])
}

func (c *wxCrypt) verify(sig, ts, nonce, encrypt string) error {
	want := c.signature(ts, nonce, encrypt)
	if subtle.ConstantTimeCompare([]byte(strings.ToLower(sig)), []byte(want)) != 1 {
		return errors.New("wechat: signature mismatch")
	}
	return nil
}

// VerifyURL 校验 GET echostr 并返回明文。
func (c *wxCrypt) VerifyURL(sig, ts, nonce, echo string) (string, error) {
	if err := c.verify(sig, ts, nonce, echo); err != nil {
		return "", err
	}
	return c.decrypt(echo)
}

// DecryptMessage 校验并解密 POST 报文。
func (c *wxCrypt) DecryptMessage(sig, ts, nonce, encrypt string) (string, error) {
	if err := c.verify(sig, ts, nonce, encrypt); err != nil {
		return "", err
	}
	return c.decrypt(encrypt)
}

func (c *wxCrypt) decrypt(encrypt string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encrypt))
	if err != nil || len(raw) == 0 || len(raw)%aes.BlockSize != 0 {
		return "", errors.New("wechat: invalid ciphertext")
	}
	block, err := aes.NewCipher(c.key)
	if err != nil {
		return "", err
	}
	plain := make([]byte, len(raw))
	cipher.NewCBCDecrypter(block, c.key[:aes.BlockSize]).CryptBlocks(plain, raw)
	plain, err = unpad(plain, wecomPadBlockSize)
	if err != nil {
		return "", err
	}
	if len(plain) < randomPrefixLen+msgLenFieldLen {
		return "", errors.New("wechat: plaintext too short")
	}
	body := plain[randomPrefixLen:]
	n := int(binary.BigEndian.Uint32(body[:msgLenFieldLen]))
	body = body[msgLenFieldLen:]
	if n < 0 || n > len(body) {
		return "", errors.New("wechat: invalid msg length")
	}
	return string(body[:n]), nil
}

// Encrypt 供测试/自建应用使用：按企业微信结构加密。
func (c *wxCrypt) Encrypt(msg string) (string, error) {
	plain := make([]byte, 0, randomPrefixLen+msgLenFieldLen+len(msg)+wecomPadBlockSize)
	prefix := make([]byte, randomPrefixLen)
	if _, err := rand.Read(prefix); err != nil {
		return "", err
	}
	plain = append(plain, prefix...)
	var n [msgLenFieldLen]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(msg)))
	plain = append(plain, n[:]...)
	plain = append(plain, msg...)
	plain = pad(plain, wecomPadBlockSize)
	block, err := aes.NewCipher(c.key)
	if err != nil {
		return "", err
	}
	out := make([]byte, len(plain))
	cipher.NewCBCEncrypter(block, c.key[:aes.BlockSize]).CryptBlocks(out, plain)
	return base64.StdEncoding.EncodeToString(out), nil
}

// Signature 返回回调签名，供测试/自建应用使用。
func (c *wxCrypt) Signature(ts, nonce, encrypt string) string { return c.signature(ts, nonce, encrypt) }

func pad(data []byte, blockSize int) []byte {
	n := blockSize - len(data)%blockSize
	return append(data, bytes.Repeat([]byte{byte(n)}, n)...)
}

func unpad(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 {
		return nil, errors.New("wechat: empty plaintext")
	}
	n := int(data[len(data)-1])
	if n <= 0 || n > blockSize || n > len(data) {
		return nil, errors.New("wechat: invalid padding")
	}
	for _, b := range data[len(data)-n:] {
		if int(b) != n {
			return nil, errors.New("wechat: invalid padding")
		}
	}
	return data[:len(data)-n], nil
}
