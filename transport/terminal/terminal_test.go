package terminal

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

func TestTerminalRoundTrip(t *testing.T) {
	var out bytes.Buffer
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "terminal", Account: "local"},
		Input:   strings.NewReader("hello\n/ping\n"),
		Output:  &out,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer a.Close(context.Background())

	for i := 0; i < 2; i++ {
		items, err := a.Recv(ctx)
		if err != nil || len(items) != 1 {
			t.Fatalf("Recv %d = %d %v", i, len(items), err)
		}
		ev, err := a.Decode(items[0])
		if err != nil {
			t.Fatalf("Decode: %v", err)
		}
		if ev.Chat.ID != "terminal" || ev.Segments[0].Text == "" {
			t.Fatalf("event = %+v", ev)
		}
	}

	raw, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		Chat:    event.Chat{ID: "terminal"},
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "pong"}}},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if _, err := a.Send(ctx, raw); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if strings.TrimSpace(out.String()) != "pong" {
		t.Fatalf("output = %q", out.String())
	}
}

// TestTerminalMarkdownFallsBackToText 验证不认识 Markdown 的适配器只消费
// Segments 时仍能发送正文（#183）。生产路径由 Runtime.Emit 自动调用
// Message.WithTextFallback。
func TestTerminalMarkdownFallsBackToText(t *testing.T) {
	var out bytes.Buffer
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "terminal", Account: "local"},
		Input:   strings.NewReader(""),
		Output:  &out,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	msg := effect.Message{Markdown: "# 标题\n**正文**"}.WithTextFallback()
	raw, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		Chat:    event.Chat{ID: "terminal"},
		Message: msg,
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if _, err := a.Send(context.Background(), raw); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if got := strings.TrimSpace(out.String()); got != "标题\n正文" {
		t.Fatalf("output = %q", got)
	}
}

func terminalAdapter(t *testing.T, in io.Reader) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "terminal", Account: "local"},
		Input:   in,
		Output:  io.Discard,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

// TestCloseHonorsContextWithBlockedStdin 回归 #274：stdin（pipe）阻塞在 Scan 时，
// Close 必须在 ctx 截止前返回，不能无限等待读取循环；pipe 被关闭后 Scan 立即
// 退出，因此返回 nil 也可接受，关键是不挂死且读取循环确实结束。
func TestCloseHonorsContextWithBlockedStdin(t *testing.T) {
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	a := terminalAdapter(t, pr)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}

	closeCtx, closeCancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer closeCancel()
	closed := make(chan error, 1)
	go func() { closed <- a.Close(closeCtx) }()
	var err error
	select {
	case err = <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close blocked forever on blocked stdin")
	}
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close = %v, want nil or context deadline", err)
	}

	// Close 必须关闭注入的 pipe：writer 端应观察到 ErrClosedPipe。
	if _, werr := pw.Write([]byte("x")); !errors.Is(werr, io.ErrClosedPipe) {
		t.Fatalf("pipe write after Close = %v, want ErrClosedPipe", werr)
	}
	select {
	case <-a.readDone:
	default:
		t.Fatal("read loop still running after Close")
	}
}

// blockingReader 模拟不可关闭、永久阻塞的 reader，用于验证 Close 的 ctx 兜底。
type blockingReader struct {
	release <-chan struct{}
}

func (r blockingReader) Read([]byte) (int, error) {
	<-r.release
	return 0, io.EOF
}

// TestCloseReturnsOnUnclosableBlockedInput 回归 #274：内核 stdin 等不可关闭的
// reader 无法被 Close 打断，Close 必须按 ctx 返回 ctx.Err()，而不是无 ctx 的等待。
func TestCloseReturnsOnUnclosableBlockedInput(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	releaseReader := func() { once.Do(func() { close(release) }) }
	t.Cleanup(releaseReader)

	a := terminalAdapter(t, blockingReader{release: release})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}

	closeCtx, closeCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer closeCancel()
	closed := make(chan error, 1)
	go func() { closed <- a.Close(closeCtx) }()
	var err error
	select {
	case err = <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close ignored ctx on unclosable blocked input")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close = %v, want context deadline exceeded", err)
	}

	releaseReader()
	select {
	case <-a.readDone:
	case <-time.After(time.Second):
		t.Fatal("read loop did not exit after reader released")
	}
}
