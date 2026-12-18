package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

const egressBaseConfig = `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`

func TestEgressConfigDefaults(t *testing.T) {
	cfg, err := ParseConfig([]byte(egressBaseConfig + `
egress:
  enabled: true
  subscriptions:
    - name: audit
      url: "https://hooks.example.com/remilia"
      secret: "current-secret"
      secret_previous: "old-secret"
`))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if cfg.Egress.QueueSize != 256 || cfg.Egress.Workers != 1 || cfg.Egress.DropPolicy != "drop_oldest" {
		t.Fatalf("unexpected egress defaults: %+v", cfg.Egress)
	}
	if cfg.Egress.DLQDir == "" {
		t.Fatal("dlq_dir default missing")
	}
	sub := cfg.Egress.Subscriptions[0]
	if sub.Timeout != "10s" || sub.Retry.Max != 5 || sub.Retry.Backoff != "500ms" || sub.Retry.MaxBackoff != "30s" {
		t.Fatalf("unexpected subscription defaults: %+v", sub)
	}
	settings, err := cfg.EgressSettings()
	if err != nil {
		t.Fatalf("EgressSettings: %v", err)
	}
	if !settings.Enabled || len(settings.Subscriptions) != 1 {
		t.Fatalf("unexpected settings: %+v", settings)
	}
	if settings.Subscriptions[0].Timeout != 10*time.Second {
		t.Fatalf("timeout = %s", settings.Subscriptions[0].Timeout)
	}
	if settings.Subscriptions[0].SecretPrevious == "" {
		t.Fatal("secret_previous must be preserved for rotation")
	}
}

func TestEgressConfigValidation(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "enabled-without-subscriptions",
			body: `
egress:
  enabled: true
`,
		},
		{
			name: "http-remote",
			body: `
egress:
  enabled: true
  subscriptions:
    - name: audit
      url: "http://hooks.example.com/remilia"
      secret: "secret"
`,
		},
		{
			name: "missing-secret",
			body: `
egress:
  enabled: true
  subscriptions:
    - name: audit
      url: "https://hooks.example.com/remilia"
`,
		},
		{
			name: "bad-duration",
			body: `
egress:
  enabled: true
  subscriptions:
    - name: audit
      url: "https://hooks.example.com/remilia"
      secret: "secret"
      timeout: "soon"
`,
		},
		{
			name: "bad-type-filter",
			body: `
egress:
  enabled: true
  subscriptions:
    - name: audit
      url: "https://hooks.example.com/remilia"
      secret: "secret"
      filters:
        types: [message]
`,
		},
		{
			name: "unknown-field",
			body: `
egress:
  enabled: true
  subscriptions:
    - name: audit
      url: "https://hooks.example.com/remilia"
      secret: "secret"
      signature: "hmac"
`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseConfig([]byte(egressBaseConfig + tc.body)); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestEgressConfigDisabledWithSubscriptionsStillValidated(t *testing.T) {
	// 预配置但关闭时仍然校验 URL/secret，避免启用后发现配置错误。
	if _, err := ParseConfig([]byte(egressBaseConfig + `
egress:
  enabled: false
  subscriptions:
    - name: audit
      url: "http://hooks.example.com/remilia"
      secret: "secret"
`)); err == nil {
		t.Fatal("expected URL validation even when disabled")
	}
}

func TestBuildEgressDisabled(t *testing.T) {
	cfg, err := ParseConfig([]byte(egressBaseConfig))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	d, err := BuildEgress(cfg, nil)
	if err != nil {
		t.Fatalf("BuildEgress: %v", err)
	}
	if d != nil {
		t.Fatalf("disabled egress dispatcher = %+v, want nil", d)
	}
}

type capturePublisher struct {
	mu      sync.Mutex
	events  []event.Event
	effects []effect.Effect
}

func (p *capturePublisher) PublishEvent(_ context.Context, ev event.Event) {
	p.mu.Lock()
	p.events = append(p.events, ev)
	p.mu.Unlock()
}

func (p *capturePublisher) PublishEffect(_ context.Context, _ identity.AccountRef, e effect.Effect) {
	p.mu.Lock()
	p.effects = append(p.effects, e)
	p.mu.Unlock()
}

func (p *capturePublisher) counts() (int, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.events), len(p.effects)
}

func TestPublishEffectAfterSend(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	pub := &capturePublisher{}
	e := effect.Effect{ID: "eff-1", DedupKey: "d1", ShardKey: "s", Action: effect.ActionSend,
		Chat: event.Chat{ID: "c1"}}

	sent := 0
	next := func(context.Context, effect.Effect) error {
		sent++
		return nil
	}
	if err := publishEffectAfterSend(pub, account, next)(context.Background(), e); err != nil {
		t.Fatalf("send: %v", err)
	}
	if sent != 1 {
		t.Fatalf("sent = %d", sent)
	}
	if _, effects := pub.counts(); effects != 1 {
		t.Fatalf("effects published = %d, want 1", effects)
	}

	failure := errors.New("send failed")
	if err := publishEffectAfterSend(pub, account, func(context.Context, effect.Effect) error {
		return failure
	})(context.Background(), e); !errors.Is(err, failure) {
		t.Fatalf("error = %v, want %v", err, failure)
	}
	if _, effects := pub.counts(); effects != 1 {
		t.Fatalf("failed send must not publish, effects = %d", effects)
	}
}

func TestPublishEffectAfterSendNotBlockedByEgress(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	dispatcher, err := egress.New(egress.Config{
		Enabled:    true,
		QueueSize:  1,
		Workers:    1,
		DropPolicy: egress.DropOldest,
		DLQDir:     t.TempDir(),
		Subscriptions: []egress.Subscription{{
			Name:    "blocked",
			URL:     server.URL,
			Secret:  "secret",
			Timeout: 5 * time.Second,
			Retry:   egress.RetryPolicy{Max: 1, Backoff: time.Millisecond, MaxBackoff: time.Millisecond},
		}},
	})
	if err != nil {
		t.Fatalf("egress.New: %v", err)
	}
	defer func() {
		close(release)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := dispatcher.Close(ctx); err != nil {
			t.Errorf("egress Close: %v", err)
		}
	}()

	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	send := publishEffectAfterSend(dispatcher, account, func(context.Context, effect.Effect) error { return nil })
	type sendFailure struct {
		index int
		err   error
	}
	sendDone := make(chan sendFailure, 1)
	go func() {
		for i := range 100 {
			e := testEffectForApp("eff-" + string(rune('a'+i%26)))
			if err := send(context.Background(), e); err != nil {
				sendDone <- sendFailure{index: i, err: err}
				return
			}
		}
		sendDone <- sendFailure{index: -1}
	}()
	select {
	case failure := <-sendDone:
		if failure.err != nil {
			t.Fatalf("send %d: %v", failure.index, failure.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("effect sending blocked by egress (deadlock guard)")
	}
	stats := dispatcher.Stats()
	if len(stats) != 1 || stats[0].Dropped == 0 {
		t.Fatalf("expected egress queue drops, stats = %+v", stats)
	}
}

func testEffectForApp(id string) effect.Effect {
	return effect.Effect{
		ID:       id,
		DedupKey: "dedup-" + id,
		ShardKey: "shard",
		Action:   effect.ActionSend,
		Chat:     event.Chat{ID: "c1"},
		Message:  effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}}},
	}
}

func TestPublishEventFuncNil(t *testing.T) {
	if publishEventFunc(nil) != nil {
		t.Fatal("nil publisher must map to nil hook")
	}
	pub := &capturePublisher{}
	publishEventFunc(pub)(context.Background(), event.Event{ID: "e1"})
	if events, _ := pub.counts(); events != 1 {
		t.Fatalf("events = %d", events)
	}
}

func TestEgressSettingsFilters(t *testing.T) {
	cfg, err := ParseConfig([]byte(egressBaseConfig + `
egress:
  enabled: true
  queue_size: 16
  workers: 2
  drop_policy: drop_newest
  dlq_dir: data/test-egress-dlq
  subscriptions:
    - name: audit
      url: "https://hooks.example.com/remilia"
      secret: "secret"
      timeout: 3s
      retry: {max: 4, backoff: 100ms, max_backoff: 2s}
      filters:
        tenants: [t]
        platforms: [p]
        accounts: ["t/p/a"]
        kinds: [group_message]
        types: [event, effect]
`))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	settings, err := cfg.EgressSettings()
	if err != nil {
		t.Fatalf("EgressSettings: %v", err)
	}
	if settings.QueueSize != 16 || settings.Workers != 2 || settings.DropPolicy != "drop_newest" {
		t.Fatalf("unexpected settings: %+v", settings)
	}
	sub := settings.Subscriptions[0]
	if sub.Timeout != 3*time.Second || sub.Retry.Max != 4 || sub.Retry.Backoff != 100*time.Millisecond {
		t.Fatalf("unexpected subscription: %+v", sub)
	}
	if len(sub.Filters.Types) != 2 || sub.Filters.Types[0] != "event" {
		t.Fatalf("unexpected filters: %+v", sub.Filters)
	}
	if err := settings.Validate(); err != nil {
		t.Fatalf("settings.Validate: %v", err)
	}
}

func TestEgressSettingsErrorMentionsKey(t *testing.T) {
	cfg, err := ParseConfig([]byte(egressBaseConfig + `
egress:
  enabled: true
  subscriptions:
    - name: audit
      url: "https://hooks.example.com/remilia"
      secret: "secret"
      retry: {backoff: "soon"}
`))
	// ParseConfig 会先拒绝非法时长；这里确认错误包含配置键。
	if err == nil {
		t.Fatal("expected validation error")
	}
	if !strings.Contains(err.Error(), "egress.subscriptions[0].retry.backoff") {
		t.Fatalf("error should mention config key: %v", err)
	}
	_ = cfg
}
