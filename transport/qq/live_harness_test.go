//go:build live

package qq

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// 本文件是 QQ 官方平台真机联调测试（build tag: live）的公共基础设施。
// 凭证从环境变量或仓库根部 test 文件读取，任何日志/结果都不得输出 AppSecret
// 或 access token。

type liveCreds struct {
	AppID     string
	AppSecret string
}

func liveRepoRoot(t testing.TB) string {
	t.Helper()
	if _, file, _, ok := runtime.Caller(0); ok {
		dir := filepath.Dir(file)
		for {
			if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
				return dir
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("live: getwd: %v", err)
	}
	return wd
}

func liveLogDir(t testing.TB) string {
	t.Helper()
	dir := filepath.Join(liveRepoRoot(t), "logs", "qq-live")
	if sub := strings.TrimSpace(os.Getenv("QQ_LIVE_LOG_DIR")); sub != "" {
		if filepath.IsAbs(sub) {
			dir = sub
		} else {
			dir = filepath.Join(liveRepoRoot(t), sub)
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("live: mkdir log dir: %v", err)
	}
	return dir
}

func liveLoadCreds(t testing.TB) liveCreds {
	t.Helper()
	appID := strings.TrimSpace(os.Getenv("QQ_LIVE_APP_ID"))
	appSecret := strings.TrimSpace(os.Getenv("QQ_LIVE_APP_SECRET"))
	if appID == "" || appSecret == "" {
		path := strings.TrimSpace(os.Getenv("QQ_LIVE_CREDS_FILE"))
		if path == "" {
			path = filepath.Join(liveRepoRoot(t), "test")
		}
		prefix := strings.ToLower(strings.TrimSpace(os.Getenv("QQ_LIVE_CREDS_PREFIX")))
		f, err := os.Open(path)
		if err != nil {
			t.Fatalf("live: open creds file %q: %v (set QQ_LIVE_APP_ID/QQ_LIVE_APP_SECRET or QQ_LIVE_CREDS_FILE)", path, err)
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			line := strings.TrimSpace(strings.TrimPrefix(sc.Text(), "\ufeff"))
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			key, value, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			key = strings.ToLower(strings.TrimSpace(key))
			value = strings.TrimSpace(value)
			switch key {
			case prefix + "appid", prefix + "app_id":
				appID = value
			case prefix + "appsecret", prefix + "app_secret", prefix + "clientsecret", prefix + "client_secret":
				appSecret = value
			}
		}
		if err := sc.Err(); err != nil {
			t.Fatalf("live: read creds file: %v", err)
		}
	}
	if appID == "" || appSecret == "" {
		t.Fatalf("live: missing QQ AppID/AppSecret (env or creds file)")
	}
	return liveCreds{AppID: appID, AppSecret: appSecret}
}

func liveIntents(t testing.TB) int {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv("QQ_LIVE_INTENTS"))
	if raw == "" {
		return 0 // 适配器默认安全 intents
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		t.Fatalf("live: QQ_LIVE_INTENTS must be decimal integer bitmask: %v", err)
	}
	return int(n)
}

func liveNewAdapter(t testing.TB, creds liveCreds, intents int) *Adapter {
	return liveNewAdapterForMode(t, creds, intents, "ws")
}

func liveNewAdapterForMode(t testing.TB, creds liveCreds, intents int, mode string) *Adapter {
	t.Helper()
	cfg := Config{
		Account:   identity.AccountRef{Tenant: "live", Platform: "qq", Account: creds.AppID},
		AppID:     creds.AppID,
		AppSecret: creds.AppSecret,
		Mode:      mode,
		Intents:   intents,
	}
	if mode == "webhook" {
		cfg.ListenAddr = "127.0.0.1:9001"
		cfg.Path = "/qq/webhook"
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("live: new %s adapter: %v", mode, err)
	}
	return a
}

// liveMessage 是一次入站消息/事件的摘要，供控制接口和探针复用。
type liveMessage struct {
	ChatKind     string          `json:"chat_kind"`
	EventType    string          `json:"event_type"`
	EventID      string          `json:"event_id,omitempty"`
	ChatID       string          `json:"chat_id"`
	ChatParentID string          `json:"chat_parent_id,omitempty"`
	ChatUnionID  string          `json:"chat_union_id,omitempty"`
	SenderID     string          `json:"sender_id"`
	SenderName   string          `json:"sender_name,omitempty"`
	NativeID     string          `json:"native_id,omitempty"`
	Receipt      string          `json:"receipt,omitempty"`
	Content      string          `json:"content,omitempty"`
	Segments     []event.Segment `json:"segments,omitempty"`
	Mentions     []event.User    `json:"mentions,omitempty"`
	Directed     bool            `json:"directed_at_bot,omitempty"`
	Refs         []string        `json:"refs,omitempty"`
	OccurredAt   time.Time       `json:"occurred_at"`
	ReceivedAt   time.Time       `json:"received_at"`
}

type liveInteraction struct {
	Event      event.Event `json:"event"`
	Receipt    string      `json:"receipt,omitempty"`
	AckErr     string      `json:"ack_error,omitempty"`
	ReceivedAt time.Time   `json:"received_at"`
}

type liveEventLog struct {
	Time              time.Time        `json:"time"`
	Receipt           string           `json:"receipt,omitempty"`
	EventType         string           `json:"event_type,omitempty"`
	Raw               jsonx.RawMessage `json:"raw,omitempty"`
	DecodeErr         string           `json:"decode_error,omitempty"`
	Event             *event.Event     `json:"event,omitempty"`
	AckErr            string           `json:"ack_error,omitempty"`
	InteractionAckErr string           `json:"interaction_ack_error,omitempty"`
}

type liveState struct {
	mu            sync.Mutex
	dir           string
	UpdatedAt     time.Time               `json:"updated_at"`
	EventCount    int                     `json:"event_count"`
	LastEventType string                  `json:"last_event_type,omitempty"`
	LastError     string                  `json:"last_error,omitempty"`
	C2C           *liveMessage            `json:"c2c,omitempty"`
	Group         *liveMessage            `json:"group,omitempty"`
	Messages      []*liveMessage          `json:"messages,omitempty"`
	Samples       map[string]*liveMessage `json:"samples,omitempty"`
	Interactions  []liveInteraction       `json:"interactions,omitempty"`
	Results       map[string]any          `json:"results,omitempty"`
	PassiveUsed   map[string]int          `json:"passive_used,omitempty"`
}

func newLiveState(dir string) *liveState {
	return &liveState{
		dir:         dir,
		Samples:     make(map[string]*liveMessage),
		Results:     make(map[string]any),
		PassiveUsed: make(map[string]int),
	}
}

// AllocatePassive 取指定会话类型下还有被动回复余量的最近一条消息。
// QQ 官方单个 msg_id 最多 5 条被动回复，这里每批最多规划 4 条，留 1 条给
// typing/重试等用例。
func (s *liveState) AllocatePassive(kind string) *liveMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.PassiveUsed == nil {
		s.PassiveUsed = make(map[string]int)
	}
	for i := len(s.Messages) - 1; i >= 0; i-- {
		m := s.Messages[i]
		if m == nil || m.ChatKind != kind || m.Receipt == "" || m.EventType == "" {
			continue
		}
		if s.PassiveUsed[m.Receipt] < 3 {
			s.PassiveUsed[m.Receipt]++
			return m
		}
	}
	return nil
}

func (s *liveState) LatestMessage(kind string) *liveMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.Messages) - 1; i >= 0; i-- {
		m := s.Messages[i]
		if m != nil && m.ChatKind == kind {
			return m
		}
	}
	return nil
}

func (s *liveState) Snapshot() liveState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotLocked()
}

func (s *liveState) SetResult(name string, result any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Results == nil {
		s.Results = make(map[string]any)
	}
	s.Results[name] = result
	s.UpdatedAt = time.Now().UTC()
	s.persistLocked()
}

func (s *liveState) persistLocked() {
	raw, err := jsonx.MarshalIndent(s.snapshotLocked())
	if err != nil {
		return
	}
	path := filepath.Join(s.dir, "state.json")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err == nil {
		_ = os.Rename(tmp, path)
	}
}

func (s *liveState) snapshotLocked() liveState {
	out := liveState{
		UpdatedAt:     s.UpdatedAt,
		EventCount:    s.EventCount,
		LastEventType: s.LastEventType,
		LastError:     s.LastError,
		Interactions:  append([]liveInteraction(nil), s.Interactions...),
		Results:       make(map[string]any, len(s.Results)),
		PassiveUsed:   make(map[string]int, len(s.PassiveUsed)),
	}
	for k, v := range s.PassiveUsed {
		out.PassiveUsed[k] = v
	}
	if s.C2C != nil {
		v := *s.C2C
		out.C2C = &v
	}
	if s.Group != nil {
		v := *s.Group
		out.Group = &v
	}
	for _, m := range s.Messages {
		if m == nil {
			continue
		}
		cp := *m
		out.Messages = append(out.Messages, &cp)
	}
	out.Samples = make(map[string]*liveMessage, len(s.Samples))
	for k, v := range s.Samples {
		if v == nil {
			continue
		}
		cp := *v
		out.Samples[k] = &cp
	}
	for k, v := range s.Results {
		out.Results[k] = v
	}
	return out
}

func (s *liveState) Record(rec liveEventLog) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.EventCount++
	s.UpdatedAt = rec.Time
	s.LastEventType = rec.EventType
	if rec.DecodeErr != "" {
		s.LastError = rec.DecodeErr
	}
	ev := rec.Event
	if ev != nil {
		kind := liveChatKind(*ev)
		msg := liveMessageFromEvent(*ev, rec.Receipt, rec.EventType, kind)
		out, err := jsonx.Marshal(rec)
		if err == nil {
			writeLiveLine(filepath.Join(s.dir, "events.jsonl"), out)
		}
		switch kind {
		case "c2c":
			if isLiveMessageKind(ev.Kind) {
				s.C2C = msg
			}
		case "group":
			if isLiveMessageKind(ev.Kind) {
				s.Group = msg
			}
		}
		if kind != "" && isLiveMessageKind(ev.Kind) {
			s.Messages = append(s.Messages, msg)
			if len(s.Messages) > 200 {
				s.Messages = s.Messages[len(s.Messages)-200:]
			}
		}
		if kind != "" && (ev.Kind != "" || rec.EventType != "") {
			if s.Samples == nil {
				s.Samples = make(map[string]*liveMessage)
			}
			if rec.EventType != "" {
				s.Samples["event:"+rec.EventType] = msg
				if kind != "" {
					s.Samples["event:"+kind+":"+rec.EventType] = msg
				}
			}
			if kind != "" {
				s.Samples["latest:"+kind] = msg
				for _, seg := range ev.Segments {
					key := "seg:" + kind + ":" + string(seg.Type)
					if _, exists := s.Samples[key]; !exists || seg.Type != event.SegmentText {
						s.Samples[key] = msg
					}
				}
			}
		}
		if ev.Kind == event.KindInteraction {
			s.Interactions = append(s.Interactions, liveInteraction{
				Event:      *ev,
				Receipt:    rec.Receipt,
				AckErr:     rec.InteractionAckErr,
				ReceivedAt: rec.Time,
			})
		}
	} else if rec.Raw != nil {
		out, err := jsonx.Marshal(rec)
		if err == nil {
			writeLiveLine(filepath.Join(s.dir, "events.jsonl"), out)
		}
	}
	s.persistLocked()
}

func writeLiveLine(path string, line []byte) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(line, '\n'))
}

func liveChatKind(ev event.Event) string {
	switch {
	case ev.Chat.IsDM && ev.Chat.ParentID == "":
		return "c2c"
	case ev.Chat.IsGroup && ev.Chat.ParentID == "":
		return "group"
	case ev.Kind == event.KindPrivateMessage:
		return "c2c"
	case ev.Kind == event.KindGroupMessage:
		return "group"
	default:
		return ""
	}
}

func isLiveMessageKind(k event.Kind) bool {
	return k == event.KindPrivateMessage || k == event.KindGroupMessage
}

func liveMessageFromEvent(ev event.Event, receipt, eventType, kind string) *liveMessage {
	msg := &liveMessage{
		ChatKind:     kind,
		EventType:    eventType,
		EventID:      ev.ID,
		ChatID:       ev.Chat.ID,
		ChatParentID: ev.Chat.ParentID,
		ChatUnionID:  ev.Chat.UnionID,
		SenderID:     ev.Sender.ID,
		SenderName:   ev.Sender.DisplayName,
		NativeID:     ev.NativeID,
		Receipt:      receipt,
		Segments:     append([]event.Segment(nil), ev.Segments...),
		Mentions:     append([]event.User(nil), ev.Caps.Mentions...),
		Directed:     ev.Caps.DirectedAtBot,
		OccurredAt:   ev.OccurredAt,
		ReceivedAt:   ev.ReceivedAt,
	}
	for _, seg := range ev.Segments {
		if seg.Type == event.SegmentText {
			msg.Content += seg.Text
		}
	}
	for key := range ev.Refs {
		msg.Refs = append(msg.Refs, key)
	}
	return msg
}

func liveEnvelopeType(raw []byte) string {
	var env struct {
		Op int    `json:"op"`
		T  string `json:"t"`
	}
	_ = jsonx.Unmarshal(raw, &env)
	return env.T
}

func liveSegmentSummary(segs []event.Segment) string {
	if len(segs) == 0 {
		return "-"
	}
	parts := make([]string, 0, len(segs))
	for _, seg := range segs {
		switch seg.Type {
		case event.SegmentText:
			text := seg.Text
			if len(text) > 60 {
				text = text[:60] + "..."
			}
			parts = append(parts, fmt.Sprintf("text(%q)", text))
		case event.SegmentImage, event.SegmentAudio, event.SegmentVideo, event.SegmentFile:
			parts = append(parts, fmt.Sprintf("%s(url=%v,mime=%s,name=%s)", seg.Type, seg.URL != "", seg.MIME, seg.Name))
		default:
			parts = append(parts, string(seg.Type))
		}
	}
	return strings.Join(parts, ",")
}

func liveErrorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func liveIsNotSupported(err error) bool {
	return errors.Is(err, transport.ErrNotSupported)
}

func liveHasSuffixFold(s, suffix string) bool {
	return strings.HasSuffix(strings.ToLower(s), strings.ToLower(suffix))
}

func liveContextTimeout() time.Duration {
	raw := strings.TrimSpace(os.Getenv("QQ_LIVE_CALL_TIMEOUT"))
	if raw == "" {
		return 20 * time.Second
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 20 * time.Second
	}
	return d
}

// liveResult 是一条测试用例的结构化结果。
type liveResult struct {
	Name       string         `json:"name"`
	Category   string         `json:"category,omitempty"`
	Target     string         `json:"target,omitempty"`
	OK         bool           `json:"ok"`
	Status     string         `json:"status,omitempty"`
	Expected   string         `json:"expected,omitempty"`
	Detail     string         `json:"detail,omitempty"`
	Error      string         `json:"error,omitempty"`
	DurationMS int64          `json:"duration_ms,omitempty"`
	Data       map[string]any `json:"data,omitempty"`
	At         time.Time      `json:"at"`
}

func (r *liveResult) markOK(detail string) {
	r.OK = true
	r.Status = "pass"
	if detail != "" {
		r.Detail = detail
	}
}

func (r *liveResult) markFail(err string) {
	r.OK = false
	r.Status = "fail"
	r.Error = err
}

func liveRecordResult(dir, scope string, results []liveResult) {
	now := time.Now().UTC()
	for i := range results {
		if results[i].At.IsZero() {
			results[i].At = now
		}
		line, err := jsonx.Marshal(results[i])
		if err == nil {
			writeLiveLine(filepath.Join(dir, "results.jsonl"), line)
		}
	}
	summary, _ := jsonx.MarshalIndent(results)
	_ = os.WriteFile(filepath.Join(dir, "last-"+scope+".json"), summary, 0o600)
}

// liveCall 在有限超时内执行一次适配器调用并统一输出耗时。
func liveCall(fn func(context.Context) error) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(context.Background(), liveContextTimeout())
	defer cancel()
	start := time.Now()
	err := fn(ctx)
	return time.Since(start), err
}

var _ = sync.Mutex{}
