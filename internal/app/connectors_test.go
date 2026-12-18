package app

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/connector"
	"github.com/KomeiDiSanXian/remilia/v2/connector/poll"
	"github.com/KomeiDiSanXian/remilia/v2/connector/webhook"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const connectorBaseYAML = `
accounts:
  - tenant: t
    platform: terminal
    account: a
    spool_dir: @SPOOL@
    outbox_dir: @OUTBOX@
    state_dir: @STATE@
    connectors:
%s
`

func connectorTestYAML(t *testing.T, connectors string) string {
	t.Helper()
	dir := t.TempDir()
	body := strings.NewReplacer(
		"@SPOOL@", filepath.ToSlash(filepath.Join(dir, "spool")),
		"@OUTBOX@", filepath.ToSlash(filepath.Join(dir, "outbox")),
		"@STATE@", filepath.ToSlash(filepath.Join(dir, "state")),
	).Replace(connectorBaseYAML)
	return fmt.Sprintf(body, connectors)
}

const validWebhookConnectorYAML = `      - name: ci
        type: webhook
        enabled: true
        webhook:
          listen: "127.0.0.1:0"
          path: "/hook"
          secret: "webhook-literal-secret"
          replay_window: 5m
          max_body_bytes: 4096
          content_types: [application/json]
          queue_size: 16
          read_header_timeout: 5s
          shutdown_timeout: 5s
        mapping:
          kind: notice
          chat_id: "ci/{{ .repo }}"
          chat_name: "{{ .repo }}"
          user_id: "{{ .sender }}"
          user_name: "{{ .sender }}"
          text: "{{ .action }}: {{ .summary }}"
          native_id: "{{ .delivery_id }}"
          occurred_at: "{{ .occurred_at }}"
`

const validPollConnectorYAML = `      - name: feed
        type: poll
        enabled: false
        poll:
          url: "https://example.com/feed.xml"
          headers:
            Accept: "application/rss+xml"
          secret: "${FEED_CONNECTOR_SECRET}"
          secret_header: "Authorization"
          secret_prefix: "Bearer "
          interval: 30s
          timeout: 10s
          max_body_bytes: 1048576
          max_items: 50
          max_seen: 512
          backoff_initial: 1s
          backoff_max: 30s
        mapping:
          kind: notice
          chat_id: "feed/{{ .feed_title }}"
          native_id: "{{ .dedup_id }}"
          text: "{{ .title }}"
`

func TestConnectorConfigParseValidAndBuild(t *testing.T) {
	t.Setenv("FEED_CONNECTOR_SECRET", "feed-env-secret")
	cfg, err := ParseConfig([]byte(connectorTestYAML(t, validWebhookConnectorYAML+validPollConnectorYAML)))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	ac := cfg.Accounts[0]
	if len(ac.Connectors) != 2 {
		t.Fatalf("connectors = %d, want 2", len(ac.Connectors))
	}
	if !ac.Connectors[0].EnabledValue() || ac.Connectors[1].EnabledValue() {
		t.Fatalf("enabled defaults wrong: %+v / %+v", ac.Connectors[0].Enabled, ac.Connectors[1].Enabled)
	}
	if ac.Connectors[1].Poll.Secret != "feed-env-secret" {
		t.Fatalf("env secret expanded = %q", ac.Connectors[1].Poll.Secret)
	}
	st := state.Scoped(state.NewMemory(), ac.AccountRef().Key())
	sources, err := buildAccountConnectors(ac, st)
	if err != nil {
		t.Fatalf("buildAccountConnectors: %v", err)
	}
	if len(sources) != 1 {
		t.Fatalf("enabled sources = %d, want 1 (disabled poll skipped)", len(sources))
	}
	stats := []connector.Stats{}
	for _, src := range sources {
		if reporter, ok := src.(interface{ Status() connector.Stats }); ok {
			stats = append(stats, reporter.Status())
		}
	}
	if len(stats) != 1 || stats[0].Name != "ci" || stats[0].Type != connector.TypeWebhook || stats[0].Account != ac.AccountRef() {
		t.Fatalf("built connector stats = %+v", stats)
	}
	_ = connector.CloseSources(sources)
}

func TestConnectorConfigValidationRejectsInvalid(t *testing.T) {
	table := []struct {
		name string
		body string
	}{
		{"unknown-connector-field", "      - name: c\n        type: webhook\n        bogus: true\n"},
		{"unknown-webhook-field", "      - name: c\n        type: webhook\n        webhook:\n          listen: \"127.0.0.1:0\"\n          secret: \"s\"\n          signature: hmac\n"},
		{"unsupported-type", "      - name: c\n        type: kafka\n"},
		{"missing-block", "      - name: c\n        type: webhook\n"},
		{"wrong-block", "      - name: c\n        type: webhook\n        poll:\n          url: \"https://example.com/feed\"\n"},
		{"poll-with-webhook-block", "      - name: c\n        type: poll\n        webhook:\n          listen: \"127.0.0.1:0\"\n          secret: \"s\"\n        poll:\n          url: \"https://example.com/feed\"\n"},
		{"missing-secret", "      - name: c\n        type: webhook\n        webhook:\n          listen: \"127.0.0.1:0\"\n"},
		{"secret-and-file", "      - name: c\n        type: webhook\n        webhook:\n          listen: \"127.0.0.1:0\"\n          secret: \"a\"\n          secret_file: \"b\"\n"},
		{"bad-duration", "      - name: c\n        type: webhook\n        webhook:\n          listen: \"127.0.0.1:0\"\n          secret: \"s\"\n          replay_window: \"soon\"\n"},
		{"bad-template", "      - name: c\n        type: webhook\n        webhook:\n          listen: \"127.0.0.1:0\"\n          secret: \"s\"\n        mapping:\n          text: \"{{ .bad\"\n"},
		{"poll-url-remote-http", "      - name: c\n        type: poll\n        poll:\n          url: \"http://example.com/feed\"\n"},
		{"poll-bad-header", "      - name: c\n        type: poll\n        poll:\n          url: \"https://example.com/feed\"\n          headers:\n            \"Bad Header\": x\n"},
		{"poll-bad-interval", "      - name: c\n        type: poll\n        poll:\n          url: \"https://example.com/feed\"\n          interval: \"soon\"\n"},
		{"disabled-still-validated", "      - name: c\n        type: poll\n        enabled: false\n        poll:\n          url: \"http://example.com/feed\"\n"},
		{"duplicate-name", validWebhookConnectorYAML + "      - name: ci\n        type: poll\n        poll:\n          url: \"https://example.com/feed\"\n"},
	}
	for _, tc := range table {
		t.Run(tc.name, func(t *testing.T) {
			body := connectorTestYAML(t, tc.body)
			if tc.name == "duplicate-name" {
				// validWebhookConnectorYAML 含 name ci；再拼一个同名 poll。
				body = connectorTestYAML(t, tc.body)
			}
			_, err := ParseConfig([]byte(body))
			if err == nil {
				t.Fatal("expected validation error")
			}
			if strings.Contains(err.Error(), "webhook-literal-secret") {
				t.Fatalf("validation error leaked secret: %v", err)
			}
		})
	}
}

func TestConnectorConfigEnvSecretReferenceNotInErrors(t *testing.T) {
	const secret = "very-sensitive-connector-secret"
	t.Setenv("CONNECTOR_TEST_SECRET", secret)
	// 合法配置展开 env secret；随后用未知字段触发错误，错误文本不能包含 secret 值。
	body := connectorTestYAML(t, `      - name: ci
        type: webhook
        webhook:
          listen: "127.0.0.1:0"
          secret: "${CONNECTOR_TEST_SECRET}"
`)
	cfg, err := ParseConfig([]byte(body))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if got := cfg.Accounts[0].Connectors[0].Webhook.Secret; got != secret {
		t.Fatalf("expanded secret = %q", got)
	}
	if _, err := ParseConfig([]byte(connectorTestYAML(t, `      - name: ci
        type: webhook
        webhook:
          listen: "127.0.0.1:0"
          secret: "${CONNECTOR_TEST_SECRET}"
          bogus: true
`))); err == nil {
		t.Fatal("unknown field should fail")
	} else if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaked secret: %v", err)
	}
}

func TestBuildRuntimeWiresConnectorSources(t *testing.T) {
	ctx := context.Background()
	// enabled webhook + enabled poll：两者都构造并进入 Runtime Sources。
	body := connectorTestYAML(t, validWebhookConnectorYAML+strings.Replace(validPollConnectorYAML, "enabled: false", "enabled: true", 1))
	// poll URL 指向本地 httptest 空 feed 服务。
	feedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>empty</title></channel></rss>`)
	}))
	defer feedServer.Close()
	body = strings.ReplaceAll(body, "https://example.com/feed.xml", feedServer.URL)
	t.Setenv("FEED_CONNECTOR_SECRET", "secret")
	cfg, err := ParseConfig([]byte(body))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	ac := cfg.Accounts[0]
	rt, err := BuildRuntimeWithOptions(ctx, cfg, ac, Deps{Registry: plugin.NewRegistry()}, RuntimeOptions{
		Outbox: &noopConnectorOutbox{},
		State:  state.NewMemory(),
	})
	if err != nil {
		t.Fatalf("BuildRuntimeWithOptions: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt.Stop(stopCtx)
	})
	if statuses := rt.ConnectorStatuses(); len(statuses) != 2 {
		t.Fatalf("connectors = %d, want 2: %+v", len(statuses), statuses)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	statuses := rt.ConnectorStatuses()
	found := map[string]connector.Stats{}
	for _, st := range statuses {
		found[st.Name] = st
	}
	if ci, ok := found["ci"]; !ok || ci.Type != connector.TypeWebhook || !ci.Health.Ready {
		t.Fatalf("webhook connector status = %+v", found)
	}
	if feed, ok := found["feed"]; !ok || feed.Type != connector.TypePoll || !feed.Health.Ready {
		t.Fatalf("poll connector status = %+v", found)
	}
	if err := rt.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

type noopConnectorOutbox struct{}

func (noopConnectorOutbox) Enqueue(context.Context, effect.Effect) error { return nil }
func (noopConnectorOutbox) Close(context.Context) error                  { return nil }

// waitSignal 是通道等待的 deadlock guard（不作为时序/性能判定）。
func waitConnectorSignal(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s (deadlock guard)", what)
	}
}

func waitConnectorValue[T any](t *testing.T, what string, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		var zero T
		t.Fatalf("timed out waiting for %s (deadlock guard)", what)
		return zero
	}
}

func connectorSign(secret string, body []byte, now time.Time) (string, string) {
	ts := strconv.FormatInt(now.Unix(), 10)
	return ts, egress.Sign(secret, ts, body)
}

func TestConnectorIntegrationWebhookPollEngineOutboxHistory(t *testing.T) {
	ctx := t.Context()
	account := identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "a"}
	const webhookSecret = "integration-hook-secret"
	const webhookBody = `{"repo":"remilia","sender":"alice","action":"push","summary":"fix","delivery_id":"evt-1","occurred_at":"2026-12-19T11:59:00Z"}`

	feedBody := `<?xml version="1.0"?><rss version="2.0"><channel><title>Integration Feed</title><item><guid>feed-item-1</guid><title>Feed Item</title><link>https://example.com/feed/1</link><description>summary</description><author>feed-author</author><pubDate>Sat, 19 Dec 2026 10:00:00 GMT</pubDate></item></channel></rss>`
	feedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"v1"`)
		_, _ = io.WriteString(w, feedBody)
	}))
	defer feedServer.Close()

	dir := t.TempDir()
	spoolDir := filepath.Join(dir, "spool")
	ac := AccountConfig{
		Tenant: "t", Platform: "onebot", Account: "a",
		SpoolDir: spoolDir,
		Connectors: []ConnectorConfig{
			{
				Name: "ci",
				Type: "webhook",
				Webhook: &ConnectorWebhookConfig{
					Listen: "127.0.0.1:0",
					Path:   "/hook",
					Secret: webhookSecret,
				},
				Mapping: ConnectorMappingConfig{
					Kind: "notice", ChatID: `ci/{{ .repo }}`, ChatName: `{{ .repo }}`,
					UserID: `{{ .sender }}`, UserName: `{{ .sender }}`,
					Text: `{{ .action }}: {{ .summary }}`, NativeID: `{{ .delivery_id }}`,
					OccurredAt: `{{ .occurred_at }}`,
				},
			},
			{
				Name: "feed",
				Type: "poll",
				Poll: &ConnectorPollConfig{
					URL:      feedServer.URL,
					Interval: "1h",
					Timeout:  "5s",
				},
			},
		},
	}
	scopedState := state.Scoped(state.NewMemory(), account.Key())
	sources, err := buildAccountConnectors(ac, scopedState)
	if err != nil {
		t.Fatalf("buildAccountConnectors: %v", err)
	}
	webhookSource, ok := sources[0].(*webhook.Source)
	if !ok {
		t.Fatalf("first source = %T, want *webhook.Source", sources[0])
	}

	w, err := wal.Open(spoolDir)
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	eng := engine.New()
	eng.On(event.KindNotice, func(*engine.Context) bool { return true }).Handle(func(c *engine.Context) error {
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "handled:" + c.Event().Chat.ID})
	})
	effects := make(chan effect.Effect, 8)
	outbox, err := effect.NewMemoryOutbox(ctx, effect.OutboxConfig{
		Workers: 1, QueueSize: 16, MaxAttempts: 1, RetryDelay: time.Millisecond,
		Send: func(_ context.Context, e effect.Effect) error {
			effects <- e
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewMemoryOutbox: %v", err)
	}
	rt, err := runtime.New(runtime.Config{
		Account:     account,
		Sources:     sources,
		Codec:       connector.NewCodec(nil),
		Spool:       w,
		Outbox:      outbox,
		Handler:     eng,
		Dedup:       state.NewMemoryDedup(),
		ChatWorkers: 2, ChatQueueSize: 16, DispatchQueueSize: 32,
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("runtime.Start: %v", err)
	}

	// Webhook fixture：真实 HTTP 请求 -> Runtime spool append -> Ack -> 200。
	now := time.Now()
	ts, sig := connectorSign(webhookSecret, []byte(webhookBody), now)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+webhookSource.Addr()+"/hook", bytes.NewReader([]byte(webhookBody)))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(egress.HeaderTimestamp, ts)
	req.Header.Set(egress.HeaderSignature, sig)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("webhook POST: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("webhook status = %d, want 200", resp.StatusCode)
	}

	// Polling fixture：Runtime Recv 拉取 feed -> spool -> Ack/CommitCursor。
	seenEffects := map[string]effect.Effect{}
	for len(seenEffects) < 2 {
		e := waitConnectorValue(t, "effect from engine/outbox", effects)
		seenEffects[e.DedupKey] = e
	}
	for _, e := range seenEffects {
		if e.Chat.ID != "ci/remilia" && e.Chat.ID != "connector:feed" {
			t.Fatalf("unexpected effect chat = %q (%+v)", e.Chat.ID, e)
		}
		if len(e.Message.Segments) == 0 || !strings.HasPrefix(e.Message.Segments[0].Text, "handled:") {
			t.Fatalf("unexpected effect segments = %+v", e.Message.Segments)
		}
	}
	// poll cursor 已持久化到账号作用域 state。
	rawCursor, err := scopedState.Get(ctx, poll.StateNamespace("feed"), "cursor")
	if err != nil {
		t.Fatalf("poll cursor state missing: %v", err)
	}
	if !bytes.Contains(rawCursor, []byte("schema_version")) || !bytes.Contains(rawCursor, []byte("sha256:")) {
		t.Fatalf("unexpected poll cursor state: %s", rawCursor)
	}

	if err := rt.Stop(ctx); err != nil {
		t.Fatalf("runtime.Stop: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("wal.Close: %v", err)
	}
	if err := outbox.Close(context.Background()); err != nil {
		t.Fatalf("outbox.Close: %v", err)
	}

	// 历史读取：标准 event.Event wire 可由 connector.Codec 解码，Receipt/DedupKey 一致。
	history, err := wal.OpenHistory(wal.HistoryConfig{Dir: spoolDir})
	if err != nil {
		t.Fatalf("OpenHistory: %v", err)
	}
	deliveries, err := history.History(context.Background(), time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	if len(deliveries) != 2 {
		t.Fatalf("history deliveries = %d, want 2", len(deliveries))
	}
	decoded := map[string]event.Event{}
	for _, d := range deliveries {
		ev, err := connector.NewCodec(nil).Decode(d)
		if err != nil {
			t.Fatalf("decode history delivery: %v", err)
		}
		if ev.DedupKey != string(d.Receipt) || ev.Kind != event.KindNotice {
			t.Fatalf("history event = %+v receipt=%q", ev, d.Receipt)
		}
		if got := d.Raw.Headers[connector.HeaderConnector]; got != "ci" && got != "feed" {
			t.Fatalf("history connector header = %q", got)
		}
		decoded[string(d.Receipt)] = ev
	}
	if len(decoded) != 2 {
		t.Fatalf("decoded history = %+v", decoded)
	}
	foundWebhook, foundPoll := false, false
	for _, ev := range decoded {
		if ev.Chat.ID == "ci/remilia" && ev.NativeID == "evt-1" && ev.Sender.ID == "alice" {
			foundWebhook = true
		}
		if ev.Chat.ID == "connector:feed" && ev.Sender.ID == "feed-author" {
			foundPoll = true
		}
	}
	if !foundWebhook || !foundPoll {
		t.Fatalf("history missing webhook/poll events: webhook=%v poll=%v decoded=%+v", foundWebhook, foundPoll, decoded)
	}
}

type quotaOnceSpool struct {
	*spool.Memory
	hitOnce    sync.Once
	hit        chan struct{}
	commitCh   chan struct{}
	commitOnce sync.Once
	mu         sync.Mutex
	appends    int
	commits    int
}

func newQuotaOnceSpool() *quotaOnceSpool {
	return &quotaOnceSpool{
		Memory:   spool.NewMemory(),
		hit:      make(chan struct{}),
		commitCh: make(chan struct{}),
	}
}

func (s *quotaOnceSpool) Append(ctx context.Context, d transport.Delivery) (spool.Stored, error) {
	s.mu.Lock()
	s.appends++
	n := s.appends
	s.mu.Unlock()
	if n == 1 {
		s.hitOnce.Do(func() { close(s.hit) })
		return spool.Stored{}, wal.ErrQuotaExceeded
	}
	return s.Memory.Append(ctx, d)
}

func (s *quotaOnceSpool) Commit(ctx context.Context, receipt transport.Receipt) error {
	if err := s.Memory.Commit(ctx, receipt); err != nil {
		return err
	}
	s.mu.Lock()
	s.commits++
	n := s.commits
	s.mu.Unlock()
	if n == 2 {
		s.commitOnce.Do(func() { close(s.commitCh) })
	}
	return nil
}

func TestConnectorBackpressureSlowEngineNoDropAcknowledged(t *testing.T) {
	ctx := t.Context()
	account := identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "a"}
	const secret = "backpressure-hook-secret"
	body1 := []byte(`{"repo":"remilia","sender":"alice","action":"push","summary":"backpressure","delivery_id":"bp-1","occurred_at":"2026-12-19T11:59:00Z"}`)
	body2 := []byte(`{"repo":"remilia","sender":"alice","action":"push","summary":"backpressure-2","delivery_id":"bp-2","occurred_at":"2026-12-19T11:59:01Z"}`)
	ac := AccountConfig{
		Tenant: "t", Platform: "onebot", Account: "a",
		Connectors: []ConnectorConfig{{
			Name: "ci",
			Type: "webhook",
			Webhook: &ConnectorWebhookConfig{
				Listen: "127.0.0.1:0", Path: "/hook", Secret: secret,
			},
			Mapping: ConnectorMappingConfig{
				Kind: "notice", ChatID: `ci/{{ .repo }}`, UserID: `{{ .sender }}`,
				Text: `{{ .action }}: {{ .summary }}`, NativeID: `{{ .delivery_id }}`,
				OccurredAt: `{{ .occurred_at }}`,
			},
		}},
	}
	sources, err := buildAccountConnectors(ac, state.Scoped(state.NewMemory(), account.Key()))
	if err != nil {
		t.Fatalf("buildAccountConnectors: %v", err)
	}
	webhookSource := sources[0].(*webhook.Source)
	quotaSpool := newQuotaOnceSpool()
	handlerStarted := make(chan struct{}, 2)
	releaseHandler := make(chan struct{})
	handler := runtime.HandlerFunc(func(_ context.Context, ev event.Event) error {
		handlerStarted <- struct{}{}
		<-releaseHandler
		return nil
	})
	rt, err := runtime.New(runtime.Config{
		Account: account, Sources: sources, Codec: connector.NewCodec(nil),
		Spool: quotaSpool, Handler: handler,
		ChatWorkers: 1, ChatQueueSize: 16, DispatchQueueSize: 32,
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("runtime.Start: %v", err)
	}
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = rt.Stop(stopCtx)
	}()

	sendRequest := func(body []byte) chan int {
		statusCh := make(chan int, 1)
		go func() {
			ts, sig := connectorSign(secret, body, time.Now())
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+webhookSource.Addr()+"/hook", bytes.NewReader(body))
			if err != nil {
				statusCh <- 0
				return
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(egress.HeaderTimestamp, ts)
			req.Header.Set(egress.HeaderSignature, sig)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				statusCh <- 0
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			statusCh <- resp.StatusCode
		}()
		return statusCh
	}

	// 第一次 spool.Append 返回配额错误：HTTP 请求在 append 重试成功并 Ack 前不得返回。
	status1 := sendRequest(body1)
	waitConnectorSignal(t, "first quota rejection", quotaSpool.hit)
	select {
	case code := <-status1:
		t.Fatalf("webhook acknowledged with status %d before quota append retry succeeded", code)
	default:
	}
	if code := waitConnectorValue(t, "first webhook response", status1); code != http.StatusOK {
		t.Fatalf("first response = %d, want 200", code)
	}
	// 慢 engine：handler 阻塞期间第二条事件仍能 durable append 并返回 200，不丢失。
	waitConnectorSignal(t, "first handler start", handlerStarted)
	status2 := sendRequest(body2)
	if code := waitConnectorValue(t, "second webhook response", status2); code != http.StatusOK {
		t.Fatalf("second response = %d, want 200", code)
	}
	close(releaseHandler)
	waitConnectorSignal(t, "second handler start", handlerStarted)
	waitConnectorSignal(t, "second spool commit", quotaSpool.commitCh)
	stats := quotaSpool.Stats()
	if stats.Appended != 2 || stats.Committed != 2 || stats.Pending != 0 {
		t.Fatalf("spool stats = %+v, want appended=2 committed=2 pending=0", stats)
	}
}
