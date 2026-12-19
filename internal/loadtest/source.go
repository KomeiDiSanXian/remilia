package loadtest

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

var errSyntheticClosed = errors.New("loadtest: synthetic source closed")

// syntheticSource is a context-aware synthetic Source. Push blocks when the
// buffer is full; Recv delivers one delivery per call like the runtime expects.
type syntheticSource struct {
	ref      identity.AccountRef
	ch       chan transport.Delivery
	closedCh chan struct{}
	closeOne sync.Once
	acked    atomic.Int64
	nacked   atomic.Int64
}

func newSyntheticSource(ref identity.AccountRef, capacity int) *syntheticSource {
	if capacity < 1 {
		capacity = 1
	}
	return &syntheticSource{
		ref:      ref,
		ch:       make(chan transport.Delivery, capacity),
		closedCh: make(chan struct{}),
	}
}

func (s *syntheticSource) Identity() identity.AccountRef { return s.ref }
func (s *syntheticSource) Connect(context.Context) error { return nil }

func (s *syntheticSource) push(ctx context.Context, d transport.Delivery) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.closedCh:
		return errSyntheticClosed
	case s.ch <- d:
		return nil
	}
}

func (s *syntheticSource) Recv(ctx context.Context) ([]transport.Delivery, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.closedCh:
		return nil, errSyntheticClosed
	case d := <-s.ch:
		return []transport.Delivery{d}, nil
	}
}

func (s *syntheticSource) Ack(context.Context, transport.Receipt) error {
	s.acked.Add(1)
	return nil
}

func (s *syntheticSource) Nack(context.Context, transport.Receipt, error) error {
	s.nacked.Add(1)
	return nil
}

func (s *syntheticSource) Shard() (int, int, bool) { return 0, 1, false }

func (s *syntheticSource) Close(context.Context) error {
	s.closeOne.Do(func() { close(s.closedCh) })
	return nil
}
