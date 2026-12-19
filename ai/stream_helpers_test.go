package ai

import (
	"io"
	"net/http"
	"sync/atomic"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// chunkReader 按固定块大小返回数据，用于确定性模拟网络分片。
type chunkReader struct {
	data []byte
	size int
	pos  int
}

func (r *chunkReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	n := r.size
	if n <= 0 {
		n = 1
	}
	if remain := len(r.data) - r.pos; n > remain {
		n = remain
	}
	if len(p) < n {
		n = len(p)
	}
	copy(p, r.data[r.pos:r.pos+n])
	r.pos += n
	return n, nil
}

// trackingBody 是一个可观测 Close 次数且可阻塞 Read 的响应体。
type trackingBody struct {
	data      []byte
	pos       int
	blockCh   <-chan struct{}
	ctxDone   <-chan struct{}
	closed    atomic.Bool
	closeSeen chan struct{}
	closeOnce atomic.Int32
}

func newTrackingBody(data []byte) *trackingBody {
	return &trackingBody{data: data, closeSeen: make(chan struct{})}
}

func newBlockingTrackingBody(block <-chan struct{}, ctxDone <-chan struct{}) *trackingBody {
	return &trackingBody{blockCh: block, ctxDone: ctxDone, closeSeen: make(chan struct{})}
}

func (b *trackingBody) Read(p []byte) (int, error) {
	if b.blockCh != nil {
		select {
		case <-b.blockCh:
		case <-b.ctxDone:
			return 0, io.ErrClosedPipe
		}
	}
	if b.pos >= len(b.data) {
		return 0, io.EOF
	}
	n := copy(p, b.data[b.pos:])
	b.pos += n
	return n, nil
}

func (b *trackingBody) Close() error {
	b.closed.Store(true)
	if n := b.closeOnce.Add(1); n == 1 {
		close(b.closeSeen)
	}
	return nil
}
