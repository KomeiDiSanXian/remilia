package runtime

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// Config 是单账号运行时配置。
type Config struct {
	Account identity.AccountRef

	Sources []transport.Source
	Codec   transport.Codec
	Spool   spool.Spool
	Sink    transport.Sink
	Handler Handler

	ChatQueueSize int
	OnError       func(error)
}

// Runtime 是单个账号的运行时。
type Runtime struct {
	cfg Config

	mu           sync.Mutex
	sourceCtx    context.Context
	sourceCancel context.CancelFunc
	chatCtx      context.Context
	chatCancel   context.CancelFunc
	chats        *ChatRunnerSet
	wg           sync.WaitGroup
	started      bool
	stopped      bool
}

// New 校验配置并创建 Runtime。
func New(cfg Config) (*Runtime, error) {
	if err := cfg.Account.Validate(); err != nil {
		return nil, err
	}
	if cfg.Spool == nil {
		return nil, errors.New("runtime: spool is required")
	}
	if cfg.Codec == nil {
		return nil, errors.New("runtime: codec is required")
	}
	if cfg.Handler == nil {
		return nil, errors.New("runtime: handler is required")
	}
	if cfg.ChatQueueSize <= 0 {
		cfg.ChatQueueSize = 64
	}
	return &Runtime{cfg: cfg}, nil
}

// Account 返回账号标识。
func (r *Runtime) Account() identity.AccountRef { return r.cfg.Account }

// Start 连接所有 source 并开始消费。
func (r *Runtime) Start(ctx context.Context) error {
	r.mu.Lock()
	if r.started {
		r.mu.Unlock()
		return errors.New("runtime: already started")
	}
	if r.stopped {
		r.mu.Unlock()
		return errors.New("runtime: already stopped")
	}
	r.started = true
	r.sourceCtx, r.sourceCancel = context.WithCancel(ctx)
	r.chatCtx, r.chatCancel = context.WithCancel(ctx)
	sourceCtx := r.sourceCtx
	r.chats = NewChatRunnerSet(r.chatCtx, r.wrapHandler(), r.cfg.ChatQueueSize, r.cfg.OnError)
	r.mu.Unlock()

	for _, src := range r.cfg.Sources {
		if err := src.Connect(sourceCtx); err != nil {
			r.stopSources()
			_ = r.chats.Close(context.Background())
			r.chatCancel()
			r.mu.Lock()
			r.started = false
			r.mu.Unlock()
			return fmt.Errorf("runtime: connect source: %w", err)
		}
		r.wg.Add(1)
		go r.runSource(sourceCtx, src)
	}
	return nil
}

// Emit 把效果编码后交给 Sink；M2 尚未接 outbox。
func (r *Runtime) Emit(ctx context.Context, e effect.Effect) error {
	if r.cfg.Sink == nil {
		return errors.New("runtime: sink is not configured")
	}
	cmd, err := r.cfg.Codec.Encode(e)
	if err != nil {
		return err
	}
	_, err = r.cfg.Sink.Send(ctx, cmd)
	return err
}

// Stop 停止 source、排空 chat 队列并关闭连接。
func (r *Runtime) Stop(ctx context.Context) error {
	r.mu.Lock()
	if r.stopped || !r.started {
		r.mu.Unlock()
		return nil
	}
	r.stopped = true
	sourceCancel := r.sourceCancel
	chatCancel := r.chatCancel
	chats := r.chats
	r.mu.Unlock()

	if sourceCancel != nil {
		sourceCancel()
	}
	r.wg.Wait()
	var closeErr error
	if chats != nil {
		closeErr = chats.Close(ctx)
	}
	if chatCancel != nil {
		chatCancel()
	}
	for _, src := range r.cfg.Sources {
		if err := src.Close(ctx); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	return closeErr
}

func (r *Runtime) runSource(ctx context.Context, src transport.Source) {
	defer r.wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		deliveries, err := src.Recv(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			r.report(fmt.Errorf("runtime: recv: %w", err))
			return
		}
		for _, d := range deliveries {
			r.handleDelivery(ctx, src, d)
		}
	}
}

func (r *Runtime) handleDelivery(ctx context.Context, src transport.Source, d transport.Delivery) {
	stored, err := r.cfg.Spool.Append(ctx, d)
	if err != nil {
		r.report(fmt.Errorf("runtime: spool append: %w", err))
		_ = src.Nack(ctx, d.Receipt, err)
		return
	}
	if err := src.Ack(ctx, d.Receipt); err != nil {
		r.report(fmt.Errorf("runtime: source ack: %w", err))
	}
	d.Seq = stored.Seq
	d.Pos = stored.Pos
	e, err := r.cfg.Codec.Decode(d)
	if err != nil {
		r.report(fmt.Errorf("runtime: decode: %w", err))
		_ = r.cfg.Spool.Commit(ctx, stored.Receipt)
		return
	}
	if e.Seq == 0 {
		e.Seq = stored.Seq
	}
	if e.DedupKey == "" {
		e.DedupKey = string(stored.Receipt)
	}
	if err := r.chats.Submit(ctx, e); err != nil {
		r.report(fmt.Errorf("runtime: submit: %w", err))
	}
}

func (r *Runtime) wrapHandler() Handler {
	return HandlerFunc(func(ctx context.Context, e event.Event) error {
		if err := r.cfg.Handler.Process(ctx, e); err != nil {
			return err
		}
		if e.DedupKey == "" {
			return nil
		}
		return r.cfg.Spool.Commit(ctx, transport.Receipt(e.DedupKey))
	})
}

func (r *Runtime) report(err error) {
	if err != nil && r.cfg.OnError != nil {
		r.cfg.OnError(err)
	}
}

func (r *Runtime) stopSources() {
	if r.sourceCancel != nil {
		r.sourceCancel()
	}
	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
}
