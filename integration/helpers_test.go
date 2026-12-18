// Package integration contains cross-module integration tests for Remilia v2.
//
// Tests compose real in-process components (WAL spool, file outbox, state
// stores, engine, plugin host, lease backends, egress dispatcher, media cache,
// AI plugin, CLI entrypoints) and mock only external boundaries (HTTP servers,
// transport sources/sinks, external object stores).
package integration

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

var testAccount = identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}

var testNow = time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)

// pipelinePayload is the JSON wire payload used by the integration codec.
type pipelinePayload struct {
	Chat string `json:"chat"`
	Text string `json:"text"`
	Kind string `json:"kind,omitempty"`
}

// pipelineCodec converts test deliveries to events and effects to raw commands.
type pipelineCodec struct {
	account identity.AccountRef
}

func (c pipelineCodec) Decode(d transport.Delivery) (event.Event, error) {
	var p pipelinePayload
	if err := jsonx.Unmarshal(d.Raw.Payload, &p); err != nil {
		return event.Event{}, err
	}
	kind := event.KindGroupMessage
	if p.Kind != "" {
		kind = event.Kind(p.Kind)
	}
	at := d.ReceivedAt
	if at.IsZero() {
		at = testNow
	}
	return event.Event{
		Schema:     event.SchemaVersion,
		ID:         string(d.Receipt),
		DedupKey:   string(d.Receipt),
		NativeID:   "n-" + string(d.Receipt),
		Tenant:     c.account.Tenant,
		Platform:   c.account.Platform,
		Account:    c.account.Account,
		Kind:       kind,
		OccurredAt: at,
		ReceivedAt: at,
		Chat:       event.Chat{ID: p.Chat, IsGroup: true},
		Sender:     event.User{ID: "u1"},
		Segments:   []event.Segment{{Type: event.SegmentText, Text: p.Text}},
	}, nil
}

func (c pipelineCodec) Encode(e effect.Effect) (transport.RawCommand, error) {
	text := e.Message.Markdown
	if text == "" {
		for _, seg := range e.Message.Segments {
			if seg.Type == event.SegmentText && seg.Text != "" {
				text += seg.Text
			}
		}
	}
	raw, err := jsonx.Marshal(struct {
		Text     string `json:"text"`
		DedupKey string `json:"dedup_key"`
		Epoch    uint64 `json:"epoch,omitempty"`
	}{
		Text:     text,
		DedupKey: e.DedupKey,
		Epoch:    e.Epoch,
	})
	if err != nil {
		return transport.RawCommand{}, err
	}
	return transport.RawCommand{
		Account: c.account,
		ChatID:  e.Chat.ID,
		Payload: raw,
		Headers: map[string]string{"dedup_key": e.DedupKey},
	}, nil
}

func deliveryJSON(receipt, chat, text string) transport.Delivery {
	raw, _ := jsonx.Marshal(pipelinePayload{Chat: chat, Text: text})
	return transport.Delivery{
		Receipt:    transport.Receipt(receipt),
		Raw:        transport.RawEvent{Payload: raw},
		ReceivedAt: testNow,
	}
}

// recordingSink implements transport.Sink and exposes each sent command on a
// buffered channel for deterministic synchronization.
type recordingSink struct {
	mu       sync.Mutex
	commands []transport.RawCommand
	sent     chan transport.RawCommand
	fail     func(cmd transport.RawCommand, attempt int) error
	attempts map[string]int
}

func newRecordingSink(buffer int) *recordingSink {
	return &recordingSink{
		sent:     make(chan transport.RawCommand, buffer),
		attempts: make(map[string]int),
	}
}

func (s *recordingSink) Send(_ context.Context, cmd transport.RawCommand) (transport.Receipt, error) {
	key := cmd.Headers["dedup_key"]
	s.mu.Lock()
	s.attempts[key]++
	attempt := s.attempts[key]
	fail := s.fail
	s.mu.Unlock()
	if fail != nil {
		if err := fail(cmd, attempt); err != nil {
			return "", err
		}
	}
	s.mu.Lock()
	s.commands = append(s.commands, cmd)
	s.mu.Unlock()
	select {
	case s.sent <- cmd:
	default:
	}
	return transport.Receipt("send-" + key), nil
}

func (s *recordingSink) Limits() transport.RateLimits { return transport.RateLimits{} }

func (s *recordingSink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.commands)
}

func commandPayload(t *testing.T, cmd transport.RawCommand) struct {
	Text     string `json:"text"`
	DedupKey string `json:"dedup_key"`
	Epoch    uint64 `json:"epoch"`
} {
	t.Helper()
	var payload struct {
		Text     string `json:"text"`
		DedupKey string `json:"dedup_key"`
		Epoch    uint64 `json:"epoch"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &payload); err != nil {
		t.Fatalf("decode command payload %q: %v", cmd.Payload, err)
	}
	return payload
}

// observingSpool wraps a real spool and signals after Append/Commit calls.
// It never changes spool semantics.
type observingSpool struct {
	spool.Spool
	appended  chan transport.Receipt
	committed chan transport.Receipt
}

func newObservingSpool(inner spool.Spool) *observingSpool {
	return &observingSpool{
		Spool:     inner,
		appended:  make(chan transport.Receipt, 128),
		committed: make(chan transport.Receipt, 128),
	}
}

func (s *observingSpool) Append(ctx context.Context, d transport.Delivery) (spool.Stored, error) {
	stored, err := s.Spool.Append(ctx, d)
	if err == nil {
		select {
		case s.appended <- d.Receipt:
		default:
		}
	}
	return stored, err
}

func (s *observingSpool) Commit(ctx context.Context, receipt transport.Receipt) error {
	err := s.Spool.Commit(ctx, receipt)
	if err == nil {
		select {
		case s.committed <- receipt:
		default:
		}
	}
	return err
}

// recvWithin waits for a value or fails the test with a generous safety
// deadline. It never uses elapsed time for assertions.
func recvWithin[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case v := <-ch:
		return v
	case <-timer.C:
		var zero T
		t.Fatalf("timed out waiting for %s", what)
		return zero
	}
}
