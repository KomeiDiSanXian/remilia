// Package terminal 是 v2 的本地终端适配器，用于开发与冒烟测试。
package terminal

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// Config 是终端适配器配置。
type Config struct {
	Account identity.AccountRef
	// ChatID 默认 "terminal"。
	ChatID string
	// Input/Output 默认 os.Stdin/os.Stdout（测试可注入）。
	Input  io.Reader
	Output io.Writer
	// Prompt 为空时不打印提示符。
	Prompt string
}

// Adapter 同时实现 transport.Source、Codec、Sink。
type Adapter struct {
	cfg    Config
	events chan transport.Delivery

	mu     sync.Mutex
	cancel context.CancelFunc
	// readDone 在 readLoop 退出后关闭；Close 用它按 ctx 限时等待读取循环（#274）。
	readDone chan struct{}
	// closeInput 是外部注入且可关闭的 Input；Close 关闭它以解除 Scan 阻塞。
	closeInput io.Closer
	done       chan struct{}
	closed     bool
}

// New 校验配置并创建适配器。
func New(cfg Config) (*Adapter, error) {
	if err := cfg.Account.Validate(); err != nil {
		return nil, err
	}
	if cfg.ChatID == "" {
		cfg.ChatID = "terminal"
	}
	var closeInput io.Closer
	if cfg.Input == nil {
		// os.Stdin 是进程级资源，不归适配器所有：Close 不能关闭它，
		// 否则账号重载后新建的终端适配器将读不到任何输入。
		cfg.Input = os.Stdin
	} else if closer, ok := cfg.Input.(io.Closer); ok {
		closeInput = closer
	}
	if cfg.Output == nil {
		cfg.Output = os.Stdout
	}
	return &Adapter{cfg: cfg, events: make(chan transport.Delivery, 64), closeInput: closeInput, done: make(chan struct{})}, nil
}

// Identity 实现 transport.Source。
func (a *Adapter) Identity() identity.AccountRef { return a.cfg.Account }

// Connect 启动 stdin 读取循环。
func (a *Adapter) Connect(parent context.Context) error {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return errors.New("terminal: closed")
	}
	if a.cancel != nil {
		a.mu.Unlock()
		return errors.New("terminal: already connected")
	}
	ctx, cancel := context.WithCancel(parent)
	a.cancel = cancel
	done := make(chan struct{})
	a.readDone = done
	a.mu.Unlock()
	go a.readLoop(ctx, done)
	return nil
}

func (a *Adapter) readLoop(ctx context.Context, done chan struct{}) {
	defer close(done)
	scanner := bufio.NewScanner(a.cfg.Input)
	for {
		if a.cfg.Prompt != "" {
			_, _ = fmt.Fprint(a.cfg.Output, a.cfg.Prompt)
		}
		if !scanner.Scan() {
			return
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		payload, _ := jsonx.Marshal(map[string]string{"text": line})
		d := transport.Delivery{
			Receipt: transport.Receipt(fmt.Sprintf("terminal:%d", time.Now().UnixNano())),
			Raw:     transport.RawEvent{Payload: payload},
		}
		select {
		case <-ctx.Done():
			return
		case a.events <- d:
		}
	}
}

// Recv 实现 transport.Source。
func (a *Adapter) Recv(ctx context.Context) ([]transport.Delivery, error) {
	a.mu.Lock()
	closed := a.closed
	a.mu.Unlock()
	if closed {
		return nil, errors.New("terminal: closed")
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-a.done:
		return nil, errors.New("terminal: closed")
	case d, ok := <-a.events:
		if !ok {
			return nil, errors.New("terminal: closed")
		}
		return []transport.Delivery{d}, nil
	}
}

// Ack 是 no-op。
func (a *Adapter) Ack(context.Context, transport.Receipt) error { return nil }

// Nack 是 no-op。
func (a *Adapter) Nack(context.Context, transport.Receipt, error) error { return nil }

// Shard 表示终端无分片。
func (a *Adapter) Shard() (int, int, bool) { return 0, 1, false }

// Limits 返回默认配额提示。
func (a *Adapter) Limits() transport.RateLimits { return transport.RateLimits{} }

// Capabilities 实现 transport.CapabilityReporter。
func (a *Adapter) Capabilities() transport.Capabilities {
	return transport.Capabilities{Actions: transport.CapSend, MaxTextBytes: 0}
}

// Close 停止读取。
func (a *Adapter) Close(ctx context.Context) error {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil
	}
	a.closed = true
	if a.done != nil {
		close(a.done)
	}
	cancel := a.cancel
	a.cancel = nil
	done := a.readDone
	closer := a.closeInput
	a.closeInput = nil
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	// #274：readLoop 阻塞在 scanner.Scan 时不会观察 ctx；关闭注入的 reader/pipe
	// 让 Scan 立即返回。之后仍按 ctx 限时等待，覆盖不可关闭 reader 的兜底场景，
	// 避免 Close 无限挂起把 runtime.Stop 一起拖住。
	if closer != nil {
		_ = closer.Close()
	}
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Decode 实现 transport.Codec。
func (a *Adapter) Decode(d transport.Delivery) (event.Event, error) {
	var payload struct {
		Text string `json:"text"`
	}
	if err := jsonx.Unmarshal(d.Raw.Payload, &payload); err != nil {
		payload.Text = string(d.Raw.Payload)
	}
	if strings.TrimSpace(payload.Text) == "" {
		return event.Event{}, errors.New("terminal: empty input")
	}
	now := time.Now()
	return event.Event{
		Schema:     event.SchemaVersion,
		ID:         string(d.Receipt),
		DedupKey:   string(d.Receipt),
		Tenant:     a.cfg.Account.Tenant,
		Platform:   "terminal",
		Account:    a.cfg.Account.Account,
		Kind:       event.KindGroupMessage,
		OccurredAt: now,
		ReceivedAt: now,
		Seq:        d.Seq,
		Chat:       event.Chat{ID: a.cfg.ChatID, IsGroup: true},
		Sender:     event.User{ID: "local", DisplayName: "local"},
		Segments:   []event.Segment{{Type: event.SegmentText, Text: payload.Text}},
	}, nil
}

// Encode 实现 transport.Codec。
func (a *Adapter) Encode(e effect.Effect) (transport.RawCommand, error) {
	if e.Action != effect.ActionSend {
		return transport.RawCommand{}, fmt.Errorf("%w: terminal: unsupported action %s", transport.ErrNotSupported, e.Action)
	}
	var text strings.Builder
	for _, seg := range e.Message.Segments {
		if seg.Type == event.SegmentText {
			text.WriteString(seg.Text)
		}
	}
	if text.Len() == 0 {
		return transport.RawCommand{}, errors.New("terminal: empty message")
	}
	payload, _ := jsonx.Marshal(map[string]string{"text": text.String()})
	return transport.RawCommand{Account: a.cfg.Account, ChatID: e.Chat.ID, Payload: payload}, nil
}

// Send 实现 transport.Sink。
func (a *Adapter) Send(_ context.Context, cmd transport.RawCommand) (transport.Receipt, error) {
	var payload struct {
		Text string `json:"text"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &payload); err != nil {
		return "", err
	}
	a.mu.Lock()
	out := a.cfg.Output
	a.mu.Unlock()
	if _, err := fmt.Fprintln(out, payload.Text); err != nil {
		return "", err
	}
	return transport.Receipt("terminal:ok"), nil
}
