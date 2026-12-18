package integration

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

type egressRequest struct {
	path    string
	headers http.Header
	body    []byte
}

func egressTestConfig(t *testing.T, url, dlqDir string, filters string) *app.Config {
	t.Helper()
	body := fmt.Sprintf(`
version: 1
node: {id: egress-it}
accounts:
  - tenant: t
    platform: terminal
    account: a
    terminal: {chat_id: c1}
egress:
  enabled: true
  queue_size: 16
  workers: 1
  drop_policy: drop_oldest
  dlq_dir: %q
  subscriptions:
    - name: audit
      url: %q
      secret: "hook-secret"
      timeout: 2s
      retry: {max: 2, backoff: 1ms, max_backoff: 2ms}
%s
`, filepath.ToSlash(dlqDir), url, filters)
	cfg, err := app.ParseConfig([]byte(body))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	return cfg
}

func egressFilterBlock() string {
	return `      filters:
        tenants: [t]
        platforms: [terminal]
        accounts: ["t/terminal/a"]
        kinds: [group_message, send]
        types: [event, effect]`
}

func TestEgressBuildFromConfigFilterRedactSignedDelivery(t *testing.T) {
	var mu sync.Mutex
	var requests []egressRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		requests = append(requests, egressRequest{path: r.URL.Path, headers: r.Header.Clone(), body: body})
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	cfg := egressTestConfig(t, server.URL+"/all", t.TempDir(), egressFilterBlock())
	// Add a second subscription filtered to another tenant: publisher fan-out
	// must skip it entirely.
	cfg.Egress.Subscriptions = append(cfg.Egress.Subscriptions, app.EgressSubscriptionConfig{
		Name:    "other",
		URL:     server.URL + "/other",
		Secret:  "other-secret",
		Timeout: "2s",
		Retry:   app.EgressRetryConfig{Max: 1, Backoff: "1ms", MaxBackoff: "2ms"},
		Filters: app.EgressFiltersConfig{Tenants: []string{"other-tenant"}},
	})
	dispatcher, err := app.BuildEgress(cfg, nil)
	if err != nil {
		t.Fatalf("app.BuildEgress: %v", err)
	}
	if dispatcher == nil || !dispatcher.Enabled() {
		t.Fatal("egress dispatcher not enabled")
	}

	secret := "ref-secret"
	ev := event.Event{
		Schema: event.SchemaVersion, ID: "ev-1", DedupKey: "dedup-ev-1", Kind: event.KindGroupMessage,
		Tenant: "t", Platform: "terminal", Account: "a",
		OccurredAt: testNow, ReceivedAt: testNow,
		Chat:   event.Chat{ID: "c1"},
		Sender: event.User{ID: "u1", AvatarURL: "https://user:" + secret + "@cdn.example/avatar.png"},
		Segments: []event.Segment{{
			Type:      event.SegmentImage,
			URL:       "https://user:" + secret + "@cdn.example/img.png",
			MediaHash: "abcdef",
			Extra:     map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(`"C:/private/secret.png"`)},
		}},
		Refs: event.Refs{"raw": jsonx.RawMessage(`{"token":"` + secret + `"}`)},
	}
	eff := effect.Effect{
		ID: "eff-1", DedupKey: "dedup-eff-1", ShardKey: "shard-1", Action: effect.ActionSend,
		Chat: event.Chat{ID: "c1"},
		Message: effect.Message{Segments: []event.Segment{{
			Type:  event.SegmentImage,
			URL:   "https://user:" + secret + "@cdn.example/out.png",
			Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(`"C:/private/out.png"`)},
		}}},
	}
	dispatcher.PublishEvent(context.Background(), ev)
	dispatcher.PublishEffect(context.Background(), identity.AccountRef{Tenant: "t", Platform: "terminal", Account: "a"}, eff)

	closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := dispatcher.Close(closeCtx); err != nil {
		t.Fatalf("dispatcher.Close: %v", err)
	}

	mu.Lock()
	got := append([]egressRequest(nil), requests...)
	mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("webhook requests = %d, want 2 (filtered subscription must not receive)", len(got))
	}
	seenTypes := map[string]bool{}
	for _, req := range got {
		if req.path != "/all" {
			t.Fatalf("unexpected delivery path %q (filtered subscription leaked)", req.path)
		}
		if got := req.headers.Get("Content-Type"); got != "application/json" {
			t.Fatalf("Content-Type = %q", got)
		}
		if got := req.headers.Get(egress.HeaderSchema); got != "1" {
			t.Fatalf("schema header = %q", got)
		}
		if err := egress.VerifySignature(
			req.headers.Get(egress.HeaderSignature),
			req.headers.Get(egress.HeaderTimestamp),
			req.body,
			time.Now(),
			egress.DefaultReplayWindow,
			"hook-secret",
		); err != nil {
			t.Fatalf("signature verification: %v", err)
		}
		if bytes.Contains(req.body, []byte(secret)) || bytes.Contains(req.body, []byte("private")) {
			t.Fatalf("redaction failed, body leaked secret/local path: %s", req.body)
		}
		var env egress.Envelope
		if err := jsonx.Unmarshal(req.body, &env); err != nil {
			t.Fatalf("decode envelope: %v", err)
		}
		if err := env.Validate(); err != nil {
			t.Fatalf("envelope validate: %v", err)
		}
		if env.Tenant != "t" || env.Platform != "terminal" || env.Account != "a" {
			t.Fatalf("unexpected envelope identity: %+v", env)
		}
		seenTypes[string(env.Type)] = true
		switch env.Type {
		case egress.TypeEvent:
			if env.Event == nil || env.Event.Refs != nil || len(env.Event.Segments) != 1 ||
				env.Event.Segments[0].Extra != nil || strings.Contains(env.Event.Segments[0].URL, secret) {
				t.Fatalf("event envelope not redacted: %+v", env.Event)
			}
			if env.Event.Segments[0].MediaHash != "abcdef" || env.Event.Sender.AvatarURL != "https://cdn.example/avatar.png" {
				t.Fatalf("event envelope lost safe fields: %+v", env.Event)
			}
		case egress.TypeEffect:
			if env.Effect == nil || len(env.Effect.Message.Segments) != 1 ||
				env.Effect.Message.Segments[0].Extra != nil || strings.Contains(env.Effect.Message.Segments[0].URL, secret) {
				t.Fatalf("effect envelope not redacted: %+v", env.Effect)
			}
		}
	}
	if !seenTypes["event"] || !seenTypes["effect"] {
		t.Fatalf("delivered envelope types = %v, want event+effect", seenTypes)
	}
}

func TestEgressRetryDLQRequeueRestartSignedDelivery(t *testing.T) {
	var attempts atomic.Int32
	requests := make(chan egressRequest, 8)
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		body, _ := io.ReadAll(r.Body)
		requests <- egressRequest{path: r.URL.Path, headers: r.Header.Clone(), body: body}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer failing.Close()

	dlqDir := filepath.Join(t.TempDir(), "dlq")
	cfg := egressTestConfig(t, failing.URL+"/audit", dlqDir, egressFilterBlock())
	dispatcher, err := app.BuildEgress(cfg, nil)
	if err != nil {
		t.Fatalf("app.BuildEgress: %v", err)
	}
	ev := event.Event{
		Schema: event.SchemaVersion, ID: "e-dlq", DedupKey: "dedup-e-dlq", Kind: event.KindGroupMessage,
		Tenant: "t", Platform: "terminal", Account: "a",
		OccurredAt: testNow, ReceivedAt: testNow,
		Chat:     event.Chat{ID: "c1"},
		Sender:   event.User{ID: "u1"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: "dead letter me"}},
	}
	dispatcher.PublishEvent(context.Background(), ev)
	closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := dispatcher.Close(closeCtx); err != nil {
		t.Fatalf("dispatcher.Close: %v", err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("failing attempts = %d, want 2 (retry.max)", got)
	}
	stats := dispatcher.Stats()
	if len(stats) != 1 || stats[0].Delivered != 0 || stats[0].Failed != 2 || stats[0].DLQ != 1 {
		t.Fatalf("egress stats = %+v, want failed=2 dlq=1", stats)
	}
	firstReq := <-requests
	if got := firstReq.headers.Get(egress.HeaderEvent); got != "event.group_message" {
		t.Fatalf("event header = %q, want event.group_message", got)
	}
	if err := egress.VerifySignature(
		firstReq.headers.Get(egress.HeaderSignature),
		firstReq.headers.Get(egress.HeaderTimestamp),
		firstReq.body,
		time.Now(),
		egress.DefaultReplayWindow,
		"hook-secret",
	); err != nil {
		t.Fatalf("initial failed delivery signature: %v", err)
	}

	dlq, err := egress.OpenDLQ(dlqDir)
	if err != nil {
		t.Fatalf("OpenDLQ: %v", err)
	}
	records, err := dlq.List(context.Background(), "audit")
	if err != nil {
		t.Fatalf("DLQ.List: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("DLQ records = %d, want 1", len(records))
	}
	rec := records[0]
	if rec.DeliveryID != "e-dlq" || rec.Subscription != "audit" || rec.Attempts != 2 || rec.Status != http.StatusServiceUnavailable {
		t.Fatalf("DLQ record = %+v", rec)
	}
	if rec.BodyHash != egress.BodyHash(rec.Body) {
		t.Fatal("DLQ body hash mismatch")
	}
	if strings.Contains(rec.Reason, "hook-secret") {
		t.Fatalf("DLQ reason leaked secret: %q", rec.Reason)
	}
	requeued, err := dlq.Requeue(context.Background(), "audit", "e-dlq")
	if err != nil {
		t.Fatalf("DLQ.Requeue: %v", err)
	}
	if requeued.ID != "e-dlq" {
		t.Fatalf("requeued envelope = %+v", requeued)
	}
	if list, err := dlq.List(context.Background(), "audit"); err != nil || len(list) != 0 {
		t.Fatalf("DLQ after requeue = %v, %v; want empty", list, err)
	}
	if pending, err := dlq.Requeued("audit"); err != nil || len(pending) != 1 || pending[0].ID != "e-dlq" {
		t.Fatalf("requeued file = %v, %v; want e-dlq", pending, err)
	}

	// Restart dispatcher against a healthy receiver: startup imports the
	// requeue file and delivers the same signed envelope once.
	var delivered atomic.Int32
	healthyReq := make(chan egressRequest, 1)
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		delivered.Add(1)
		healthyReq <- egressRequest{path: r.URL.Path, headers: r.Header.Clone(), body: body}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer healthy.Close()

	cfg2 := egressTestConfig(t, healthy.URL+"/audit", dlqDir, egressFilterBlock())
	restarted, err := app.BuildEgress(cfg2, nil)
	if err != nil {
		t.Fatalf("app.BuildEgress restart: %v", err)
	}
	closeCtx2, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel2()
	if err := restarted.Close(closeCtx2); err != nil {
		t.Fatalf("restarted.Close: %v", err)
	}
	if got := delivered.Load(); got != 1 {
		t.Fatalf("healthy delivered = %d, want 1 (requeue imported once)", got)
	}
	gotReq := <-healthyReq
	if gotReq.headers.Get(egress.HeaderDelivery) != "e-dlq" || gotReq.headers.Get(egress.HeaderEvent) != "event.group_message" {
		t.Fatalf("requeued headers = %v", gotReq.headers)
	}
	if err := egress.VerifySignature(
		gotReq.headers.Get(egress.HeaderSignature),
		gotReq.headers.Get(egress.HeaderTimestamp),
		gotReq.body,
		time.Now(),
		egress.DefaultReplayWindow,
		"hook-secret",
	); err != nil {
		t.Fatalf("requeued signature: %v", err)
	}
	reopenedDLQ, err := egress.OpenDLQ(dlqDir)
	if err != nil {
		t.Fatalf("OpenDLQ after restart: %v", err)
	}
	if pending, err := reopenedDLQ.Requeued("audit"); err != nil || len(pending) != 0 {
		t.Fatalf("requeue file after restart = %v, %v; want empty", pending, err)
	}
	if stale, err := app.BuildEgress(cfg2, nil); err != nil {
		t.Fatalf("BuildEgress empty requeue: %v", err)
	} else if stale != nil {
		// New dispatcher with no requeue work must not duplicate delivery.
		closeCtx3, cancel3 := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel3()
		if err := stale.Close(closeCtx3); err != nil {
			t.Fatalf("stale.Close: %v", err)
		}
	}
	if got := delivered.Load(); got != 1 {
		t.Fatalf("healthy delivered after second restart = %d, want 1 (no duplicate)", got)
	}
}
