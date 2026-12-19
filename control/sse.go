package control

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// LogSource 是 SSE 日志流的最小日志源接口（#430）。
//
// *logbuf.Buffer 满足该接口；Tail 用于可选的历史回放（tail=N），
// Subscribe 返回有界通道与取消函数，慢订阅者只会丢行而不会阻塞日志写入。
type LogSource interface {
	Tail(n int) []string
	Subscribe(buffer int) (<-chan string, func())
}

const (
	defaultSSEMaxSubscribers = 16
	maxSSEMaxSubscribers     = 256
	defaultSSESubscriberBuf  = 32
	maxSSESubscriberBuf      = 256
	defaultSSEHeartbeat      = 15 * time.Second
	maxSSETail               = 100
)

var errSSECapacity = errors.New("control: SSE subscriber capacity exceeded")

type sseEvent struct {
	ID   uint64
	Type string
	Data []byte
}

type sseSubscriber struct {
	id      uint64
	types   map[string]bool
	ch      chan sseEvent
	dropped atomic.Uint64
}

type sseBroker struct {
	mu        sync.Mutex
	subs      map[uint64]*sseSubscriber
	nextID    uint64
	nextEvent atomic.Uint64
	dropped   atomic.Uint64
	maxSubs   int
	buffer    int
	closed    bool
}

// SSEStats 是 broker 的只读统计快照。
type SSEStats struct {
	Subscribers int    `json:"subscribers"`
	Published   uint64 `json:"published"`
	Dropped     uint64 `json:"dropped"`
}

func newSSEBroker(maxSubs, buffer int) *sseBroker {
	if maxSubs <= 0 {
		maxSubs = defaultSSEMaxSubscribers
	}
	if maxSubs > maxSSEMaxSubscribers {
		maxSubs = maxSSEMaxSubscribers
	}
	if buffer <= 0 {
		buffer = defaultSSESubscriberBuf
	}
	if buffer > maxSSESubscriberBuf {
		buffer = maxSSESubscriberBuf
	}
	return &sseBroker{
		subs:    make(map[uint64]*sseSubscriber),
		maxSubs: maxSubs,
		buffer:  buffer,
	}
}

func (b *sseBroker) subscribe(types map[string]bool) (*sseSubscriber, error) {
	if b == nil {
		return nil, errors.New("control: SSE broker is unavailable")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, errors.New("control: SSE broker is closed")
	}
	if len(b.subs) >= b.maxSubs {
		return nil, errSSECapacity
	}
	b.nextID++
	subTypes := make(map[string]bool, len(types))
	maps.Copy(subTypes, types)
	sub := &sseSubscriber{id: b.nextID, types: subTypes, ch: make(chan sseEvent, b.buffer)}
	b.subs[sub.id] = sub
	return sub, nil
}

func (b *sseBroker) unsubscribe(id uint64) {
	if b == nil {
		return
	}
	b.mu.Lock()
	delete(b.subs, id)
	b.mu.Unlock()
}

// publish 以非阻塞方式把事件投递给有界订阅者；满队列丢弃新事件并计数，
// 绝不阻塞审计/控制面或核心运行时。
func (b *sseBroker) publish(eventType string, data []byte) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	id := b.nextEvent.Add(1)
	for _, sub := range b.subs {
		if len(sub.types) > 0 && !sub.types[eventType] {
			continue
		}
		ev := sseEvent{ID: id, Type: eventType, Data: append([]byte(nil), data...)}
		select {
		case sub.ch <- ev:
		default:
			sub.dropped.Add(1)
			b.dropped.Add(1)
		}
	}
}

func (b *sseBroker) nextEventID() uint64 {
	if b == nil {
		return 0
	}
	return b.nextEvent.Add(1)
}

func (b *sseBroker) stats() SSEStats {
	if b == nil {
		return SSEStats{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	stats := SSEStats{Subscribers: len(b.subs), Dropped: b.dropped.Load()}
	stats.Published = b.nextEvent.Load()
	return stats
}

func (b *sseBroker) subscriberCount() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.subs)
}

func (b *sseBroker) close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.closed = true
	b.subs = make(map[uint64]*sseSubscriber)
	b.mu.Unlock()
}

func parseSSETypes(raw string) (map[string]bool, error) {
	types := make(map[string]bool)
	raw = strings.TrimSpace(raw)
	if raw == "" {
		types["control"] = true
		types["log"] = true
		return types, nil
	}
	for part := range strings.SplitSeq(raw, ",") {
		name := strings.ToLower(strings.TrimSpace(part))
		if name == "" {
			continue
		}
		switch name {
		case "control", "log":
			types[name] = true
		default:
			return nil, fmt.Errorf("unknown SSE event type %q (control|log)", part)
		}
	}
	if len(types) == 0 {
		return nil, errors.New("types must include control and/or log")
	}
	return types, nil
}

func parseSSETail(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 || n > maxSSETail {
		return 0, fmt.Errorf("tail must be between 0 and %d", maxSSETail)
	}
	return n, nil
}

type sseLogPayload struct {
	Line string `json:"line"`
}

func (s *Server) redactSSEText(value string) string {
	if value == "" {
		return value
	}
	value = s.scrubTokens(value)
	return redactPluginText(value, s.pluginSecrets())
}

// handleEvents 提供受鉴权的 SSE 事件/日志流（#430）。
//
// 所有非健康检查端点一样由 auth 中间件校验 Bearer token（viewer 即可读）；
// 订阅者数量与每订阅缓冲有界，慢客户端丢事件而不阻塞发布者；请求取消、
// 客户端断开或 server Stop 时立即退订并释放日志订阅。
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	requestID := s.requestID(r)
	w.Header().Set(HeaderRequestID, requestID)
	query := r.URL.Query()
	for key, values := range query {
		if key != "types" && key != "tail" {
			writeJSON(w, http.StatusBadRequest, errorResponse{
				Error: fmt.Sprintf("unknown query parameter %q", key), Code: "invalid", RequestID: requestID,
			})
			return
		}
		if len(values) > 1 {
			writeJSON(w, http.StatusBadRequest, errorResponse{
				Error: fmt.Sprintf("query parameter %q must be specified once", key), Code: "invalid", RequestID: requestID,
			})
			return
		}
	}
	types, err := parseSSETypes(query.Get("types"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: err.Error(), Code: "invalid", RequestID: requestID})
		return
	}
	tail, err := parseSSETail(query.Get("tail"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: err.Error(), Code: "invalid", RequestID: requestID})
		return
	}
	if !responseSupportsFlush(w) {
		writeJSON(w, http.StatusInternalServerError, errorResponse{
			Error: "streaming unsupported by response writer", Code: "sse_unsupported", RequestID: requestID,
		})
		return
	}
	sub, err := s.events.subscribe(types)
	if err != nil {
		if errors.Is(err, errSSECapacity) {
			writeJSON(w, http.StatusServiceUnavailable, errorResponse{
				Error: "SSE subscriber limit reached", Code: "subscriber_limit", RequestID: requestID,
			})
			return
		}
		writeJSON(w, http.StatusServiceUnavailable, errorResponse{
			Error: s.redactSSEText(err.Error()), Code: "sse_unavailable", RequestID: requestID,
		})
		return
	}
	defer s.events.unsubscribe(sub.id)

	var logCh <-chan string
	if types["log"] && s.cfg.LogSource != nil {
		var logCancel func()
		logCh, logCancel = s.cfg.LogSource.Subscribe(s.cfg.SSESubscriberBuffer)
		if logCh == nil {
			writeJSON(w, http.StatusServiceUnavailable, errorResponse{
				Error: "log stream subscriber limit reached", Code: "subscriber_limit", RequestID: requestID,
			})
			return
		}
		defer logCancel()
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, ": connected\n\n")
	if err := http.NewResponseController(w).Flush(); err != nil {
		return
	}

	if tail > 0 && types["log"] && s.cfg.LogSource != nil {
		lines := s.cfg.LogSource.Tail(tail)
		for _, line := range lines {
			payload, _ := jsonx.Marshal(sseLogPayload{Line: s.redactSSEText(line)})
			if err := writeSSEFrame(w, sseEvent{ID: s.events.nextEventID(), Type: "log", Data: payload}); err != nil {
				return
			}
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			return
		}
	}

	heartbeat := time.NewTicker(s.cfg.SSEHeartbeat)
	defer heartbeat.Stop()
	flush := func() error {
		return http.NewResponseController(w).Flush()
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.stopCh:
			return
		case ev := <-sub.ch:
			if err := writeSSEFrame(w, ev); err != nil {
				return
			}
			if err := flush(); err != nil {
				return
			}
		case line, ok := <-logCh:
			if !ok {
				logCh = nil
				continue
			}
			payload, _ := jsonx.Marshal(sseLogPayload{Line: s.redactSSEText(line)})
			if err := writeSSEFrame(w, sseEvent{ID: s.events.nextEventID(), Type: "log", Data: payload}); err != nil {
				return
			}
			if err := flush(); err != nil {
				return
			}
		case <-heartbeat.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			if err := flush(); err != nil {
				return
			}
		}
	}
}

// responseSupportsFlush 检查底层 ResponseWriter 是否支持 http.Flusher（穿透 Unwrap 包装）。
func responseSupportsFlush(w http.ResponseWriter) bool {
	for w != nil {
		if unwrapper, ok := w.(interface{ Unwrap() http.ResponseWriter }); ok {
			next := unwrapper.Unwrap()
			if next == nil || next == w {
				break
			}
			w = next
			continue
		}
		break
	}
	_, ok := w.(http.Flusher)
	return ok
}

func writeSSEFrame(w io.Writer, ev sseEvent) error {
	var builder strings.Builder
	builder.WriteString("id: ")
	builder.WriteString(strconv.FormatUint(ev.ID, 10))
	builder.WriteByte('\n')
	builder.WriteString("event: ")
	builder.WriteString(ev.Type)
	builder.WriteByte('\n')
	for line := range strings.SplitSeq(string(ev.Data), "\n") {
		builder.WriteString("data: ")
		builder.WriteString(line)
		builder.WriteByte('\n')
	}
	builder.WriteByte('\n')
	_, err := io.WriteString(w, builder.String())
	return err
}

func (s *Server) publishControlEvent(event AuditEvent) {
	if s.events == nil {
		return
	}
	raw, err := jsonx.Marshal(event)
	if err != nil {
		return
	}
	s.events.publish("control", raw)
}
