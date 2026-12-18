package main

// Regression coverage for #446 (Redis requeue marshal error propagation and
// isolated CLI flag/admin seams) and #394 unit test gaps.

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/redisoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// dlqTestEnvelope 构造合法的事件信封，供正/负路径共享。
func dlqTestEnvelope(id string) egress.Envelope {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	return egress.Envelope{
		Schema:     egress.SchemaVersion,
		ID:         id,
		Type:       egress.TypeEvent,
		Tenant:     "t",
		Platform:   "p",
		Account:    "a",
		Kind:       string(event.KindGroupMessage),
		OccurredAt: at,
		Event: &event.Event{
			Schema:     event.SchemaVersion,
			ID:         id,
			DedupKey:   "dedup-" + id,
			Tenant:     "t",
			Platform:   "p",
			Account:    "a",
			Kind:       event.KindGroupMessage,
			OccurredAt: at,
			ReceivedAt: at,
			Chat:       event.Chat{ID: "chat-1"},
		},
	}
}

func appendDLQRecord(t *testing.T, store *egress.DLQ, subscription, deliveryID string, body []byte, bodyHash string) {
	t.Helper()
	if err := store.Append(egress.DLQRecord{
		Subscription: subscription,
		DeliveryID:   deliveryID,
		Type:         egress.TypeEvent,
		Kind:         string(event.KindGroupMessage),
		Attempts:     2,
		Reason:       "receiver unavailable",
		BodyHash:     bodyHash,
		Body:         body,
	}); err != nil {
		t.Fatalf("Append(%s): %v", deliveryID, err)
	}
}

func appendValidDLQRecord(t *testing.T, store *egress.DLQ, subscription, deliveryID string) {
	t.Helper()
	body, err := jsonx.Marshal(dlqTestEnvelope(deliveryID))
	if err != nil {
		t.Fatalf("Marshal envelope: %v", err)
	}
	appendDLQRecord(t, store, subscription, deliveryID, body, egress.BodyHash(body))
}

func TestRunFlagParsingAndHelp(t *testing.T) {
	t.Run("unknown flag", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		calls := 0
		err := runWithDeps([]string{"-definitely-unknown"}, &stdout, &stderr, dlqDeps{
			openAdmin: func(context.Context, identity.AccountRef, string, string, string, string, int) (dlqAdmin, error) {
				calls++
				return nil, errors.New("must not open Redis")
			},
		})
		if err == nil {
			t.Fatal("unknown flag must fail")
		}
		var parseErr *flagParseError
		if !errors.As(err, &parseErr) {
			t.Fatalf("error type = %T (%v), want *flagParseError", err, err)
		}
		if !strings.Contains(err.Error(), "flag provided but not defined") {
			t.Fatalf("error = %q", err)
		}
		if !strings.Contains(stderr.String(), "Usage of remilia-dlq") {
			t.Fatalf("stderr missing usage: %q", stderr.String())
		}
		if stdout.Len() != 0 || calls != 0 {
			t.Fatalf("stdout=%q openCalls=%d, want both empty/zero", stdout.String(), calls)
		}
	})

	t.Run("help", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		err := run([]string{"-h"}, &stdout, &stderr)
		if !errors.Is(err, flag.ErrHelp) {
			t.Fatalf("help error = %v", err)
		}
		if !strings.Contains(stderr.String(), "Usage of remilia-dlq") || stdout.Len() != 0 {
			t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
	})
}

func TestRunRedisValidationSkipsBackend(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"missing account", []string{"-list"}, "--account is required"},
		{"empty account", []string{"-account", "", "-requeue", "1-0"}, "--account is required"},
		{"account too short", []string{"-account", "bad", "-list"}, "account must be tenant/platform/account"},
		{"account too long", []string{"-account", "t/p/a/b", "-list"}, "account must be tenant/platform/account"},
		{"account empty segment", []string{"-account", "t//a", "-list"}, "is empty"},
		{"missing mode", []string{"-account", "default/onebot/10001"}, "either --list or --requeue is required"},
		{"empty requeue id", []string{"-account", "default/onebot/10001", "-requeue", ""}, "either --list or --requeue is required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			calls := 0
			err := runWithDeps(tc.args, &stdout, &stderr, dlqDeps{
				openAdmin: func(context.Context, identity.AccountRef, string, string, string, string, int) (dlqAdmin, error) {
					calls++
					return nil, errors.New("must not open Redis")
				},
			})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want contains %q", err, tc.wantErr)
			}
			if stdout.Len() != 0 || stderr.Len() != 0 || calls != 0 {
				t.Fatalf("stdout=%q stderr=%q openCalls=%d, want no output and no backend call", stdout.String(), stderr.String(), calls)
			}
		})
	}
}

func TestNewClientURLAndExplicitOptions(t *testing.T) {
	fromURL, err := newClient("redis://alice:secret@example.com:6380/3", "ignored:1", "ignored-user", "ignored-pass", 9)
	if err != nil {
		t.Fatalf("newClient URL: %v", err)
	}
	t.Cleanup(func() { _ = fromURL.Close() })
	opt := fromURL.Options()
	if opt.Addr != "example.com:6380" || opt.Username != "alice" || opt.Password != "secret" || opt.DB != 3 {
		t.Fatalf("URL options = %+v", opt)
	}

	explicit, err := newClient("", "127.0.0.1:6381", "bob", "pw", 4)
	if err != nil {
		t.Fatalf("newClient explicit: %v", err)
	}
	t.Cleanup(func() { _ = explicit.Close() })
	opt = explicit.Options()
	if opt.Addr != "127.0.0.1:6381" || opt.Username != "bob" || opt.Password != "pw" || opt.DB != 4 {
		t.Fatalf("explicit options = %+v", opt)
	}

	if _, err := newClient("http://localhost:6379", "", "", "", 0); err == nil || !strings.Contains(err.Error(), "invalid URL scheme") {
		t.Fatalf("invalid URL error = %v", err)
	}
}

func TestRunRejectsMalformedRedisURLWithoutDialing(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := run([]string{
		"-account", "default/onebot/10001",
		"-list",
		"-redis", "http://127.0.0.1:6379",
	}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "invalid URL scheme") {
		t.Fatalf("error = %v, want invalid URL scheme", err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q, want empty", stdout.String())
	}
}

func TestRunEgressFlagsAndNegativeEnvelopes(t *testing.T) {
	t.Run("validation before opening store", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "dlq")
		cases := []struct {
			name    string
			args    []string
			wantErr string
		}{
			{"missing subscription", []string{"-egress-dir", dir, "-egress-list"}, "--egress-subscription is required with --egress-dir"},
			{"missing mode", []string{"-egress-dir", dir, "-egress-subscription", "audit"}, "either --egress-list or --egress-requeue is required with --egress-dir"},
			{"empty requeue id", []string{"-egress-dir", dir, "-egress-subscription", "audit", "-egress-requeue", ""}, "either --egress-list or --egress-requeue is required with --egress-dir"},
			{"blank dir", []string{"-egress-dir", "   ", "-egress-subscription", "audit", "-egress-list"}, "egress: dlq dir is required"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var stdout, stderr bytes.Buffer
				err := runWithDeps(tc.args, &stdout, &stderr, dlqDeps{
					openAdmin: func(context.Context, identity.AccountRef, string, string, string, string, int) (dlqAdmin, error) {
						return nil, errors.New("egress mode must not open Redis")
					},
				})
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want contains %q", err, tc.wantErr)
				}
				if stdout.Len() != 0 {
					t.Fatalf("stdout = %q, want empty", stdout.String())
				}
			})
		}
	})

	t.Run("directory path is a file", func(t *testing.T) {
		dir := t.TempDir()
		blocked := filepath.Join(dir, "not-a-dir")
		if err := os.WriteFile(blocked, []byte("keep"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		var stdout, stderr bytes.Buffer
		err := run([]string{
			"-egress-dir", blocked,
			"-egress-subscription", "audit",
			"-egress-list",
		}, &stdout, &stderr)
		if err == nil || !strings.Contains(err.Error(), "dlq mkdir") {
			t.Fatalf("error = %v, want dlq mkdir", err)
		}
		if raw, readErr := os.ReadFile(blocked); readErr != nil || string(raw) != "keep" {
			t.Fatalf("blocked file changed: %q %v", raw, readErr)
		}
		if stdout.Len() != 0 {
			t.Fatalf("stdout = %q, want empty", stdout.String())
		}
	})

	t.Run("missing directory and subscription list as empty", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "fresh-dlq")
		var stdout, stderr bytes.Buffer
		if err := run([]string{
			"-egress-dir", dir,
			"-egress-subscription", "audit",
			"-egress-list",
		}, &stdout, &stderr); err != nil {
			t.Fatalf("list empty egress dlq: %v (stderr=%s)", err, stderr.String())
		}
		if got := stdout.String(); got != "[]\n" {
			t.Fatalf("stdout = %q, want []", got)
		}
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			t.Fatalf("OpenDLQ did not create dir: %v %v", info, err)
		}
	})

	t.Run("requeue prints envelope and removes record", func(t *testing.T) {
		dir := t.TempDir()
		store, err := egress.OpenDLQ(dir)
		if err != nil {
			t.Fatalf("OpenDLQ: %v", err)
		}
		appendValidDLQRecord(t, store, "audit", "e1")

		var stdout, stderr bytes.Buffer
		if err := run([]string{
			"-egress-dir", dir,
			"-egress-subscription", "audit",
			"-egress-requeue", "e1",
		}, &stdout, &stderr); err != nil {
			t.Fatalf("requeue: %v (stderr=%s)", err, stderr.String())
		}
		line := strings.TrimSpace(stdout.String())
		prefix := "requeued e1: "
		if !strings.HasPrefix(line, prefix) {
			t.Fatalf("stdout = %q, want prefix %q", stdout.String(), prefix)
		}
		var env egress.Envelope
		if err := jsonx.Unmarshal([]byte(strings.TrimPrefix(line, prefix)), &env); err != nil {
			t.Fatalf("decode printed envelope: %v", err)
		}
		if env.ID != "e1" || env.Type != egress.TypeEvent {
			t.Fatalf("printed envelope = %+v", env)
		}
		records, err := store.List(context.Background(), "audit")
		if err != nil || len(records) != 0 {
			t.Fatalf("records after requeue = %+v %v", records, err)
		}
		requeued, err := store.Requeued("audit")
		if err != nil || len(requeued) != 1 || requeued[0].ID != "e1" {
			t.Fatalf("requeue file = %+v %v", requeued, err)
		}
	})

	t.Run("unknown delivery id fails without mutation", func(t *testing.T) {
		dir := t.TempDir()
		store, err := egress.OpenDLQ(dir)
		if err != nil {
			t.Fatalf("OpenDLQ: %v", err)
		}
		appendValidDLQRecord(t, store, "audit", "e1")
		before, err := os.ReadFile(filepath.Join(dir, "audit.jsonl"))
		if err != nil {
			t.Fatalf("ReadFile before: %v", err)
		}

		var stdout, stderr bytes.Buffer
		err = run([]string{
			"-egress-dir", dir,
			"-egress-subscription", "audit",
			"-egress-requeue", "missing",
		}, &stdout, &stderr)
		if !errors.Is(err, egress.ErrNotFound) || !strings.Contains(err.Error(), "missing") {
			t.Fatalf("error = %v, want ErrNotFound for missing", err)
		}
		if stdout.Len() != 0 {
			t.Fatalf("stdout = %q, want empty", stdout.String())
		}
		after, err := os.ReadFile(filepath.Join(dir, "audit.jsonl"))
		if err != nil || !bytes.Equal(before, after) {
			t.Fatalf("DLQ file changed on unknown id: %v\nbefore=%q\nafter=%q", err, before, after)
		}
		if requeued, err := store.Requeued("audit"); err != nil || len(requeued) != 0 {
			t.Fatalf("requeue file should stay empty: %+v %v", requeued, err)
		}
	})

	badSchema := dlqTestEnvelope("bad")
	badSchema.Schema = egress.SchemaVersion + 1
	missingEvent := dlqTestEnvelope("bad")
	missingEvent.Event = nil
	validBody, err := jsonx.Marshal(dlqTestEnvelope("bad"))
	if err != nil {
		t.Fatalf("Marshal valid envelope: %v", err)
	}
	badSchemaBody, err := jsonx.Marshal(badSchema)
	if err != nil {
		t.Fatalf("Marshal bad schema envelope: %v", err)
	}
	missingEventBody, err := jsonx.Marshal(missingEvent)
	if err != nil {
		t.Fatalf("Marshal missing event envelope: %v", err)
	}
	nonObjectBody := []byte(`[]`)
	negativeCases := []struct {
		name    string
		body    []byte
		hash    string
		wantErr string
	}{
		{"non-object envelope body", nonObjectBody, egress.BodyHash(nonObjectBody), "invalid envelope"},
		{"unsupported schema", badSchemaBody, egress.BodyHash(badSchemaBody), "unsupported schema"},
		{"missing event payload", missingEventBody, egress.BodyHash(missingEventBody), "event payload is required"},
		{"hash mismatch", validBody, "sha256:deadbeef", "body hash mismatch"},
	}
	for _, tc := range negativeCases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			store, err := egress.OpenDLQ(dir)
			if err != nil {
				t.Fatalf("OpenDLQ: %v", err)
			}
			appendDLQRecord(t, store, "audit", "bad", tc.body, tc.hash)

			var stdout, stderr bytes.Buffer
			err = run([]string{
				"-egress-dir", dir,
				"-egress-subscription", "audit",
				"-egress-requeue", "bad",
			}, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want contains %q", err, tc.wantErr)
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout = %q, want empty", stdout.String())
			}
			records, err := store.List(context.Background(), "audit")
			if err != nil || len(records) != 1 || records[0].DeliveryID != "bad" {
				t.Fatalf("record must remain after rejected requeue: %+v %v", records, err)
			}
			if requeued, err := store.Requeued("audit"); err != nil || len(requeued) != 0 {
				t.Fatalf("requeue file must stay empty: %+v %v", requeued, err)
			}
		})
	}
	t.Run("corrupt DLQ line fails list", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "audit.jsonl")
		if err := os.WriteFile(path, []byte("{broken\n"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		var stdout, stderr bytes.Buffer
		err := run([]string{
			"-egress-dir", dir,
			"-egress-subscription", "audit",
			"-egress-list",
		}, &stdout, &stderr)
		if err == nil || !strings.Contains(err.Error(), "line 1") {
			t.Fatalf("error = %v, want line 1", err)
		}
		if raw, readErr := os.ReadFile(path); readErr != nil || string(raw) != "{broken\n" {
			t.Fatalf("corrupt file changed: %q %v", raw, readErr)
		}
		if stdout.Len() != 0 {
			t.Fatalf("stdout = %q, want empty", stdout.String())
		}
	})
}

type fakeDLQAdmin struct {
	deadLetters []redisoutbox.DeadLetter
	deadErr     error
	requeueEff  effect.Effect
	requeueErr  error
	closeErr    error
	gotFrom     string
	gotLimit    int64
	gotStream   string
	closeCalls  int
	listCalls   int
	requeueCall int
}

func (f *fakeDLQAdmin) DeadLetters(_ context.Context, from string, count int64) ([]redisoutbox.DeadLetter, error) {
	f.listCalls++
	f.gotFrom = from
	f.gotLimit = count
	return f.deadLetters, f.deadErr
}

func (f *fakeDLQAdmin) Requeue(_ context.Context, streamID string) (effect.Effect, error) {
	f.requeueCall++
	f.gotStream = streamID
	return f.requeueEff, f.requeueErr
}

func (f *fakeDLQAdmin) Close(context.Context) error {
	f.closeCalls++
	return f.closeErr
}

type openAdminCall struct {
	ref       identity.AccountRef
	redisURL  string
	addr      string
	username  string
	password  string
	db        int
	callCount int
}

func TestRunRedisListAndRequeueThroughInjectedAdmin(t *testing.T) {
	t.Run("list default flags", func(t *testing.T) {
		fixed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		admin := &fakeDLQAdmin{
			deadLetters: []redisoutbox.DeadLetter{{
				StreamID: "1-0",
				DedupKey: "dedup-1",
				ShardKey: "shard-1",
				Error:    "boom",
				Attempts: 3,
				DeadAt:   fixed,
				Effect:   effect.Effect{ID: "eff-1", DedupKey: "dedup-1", ShardKey: "shard-1"},
			}},
		}
		var call openAdminCall
		deps := dlqDeps{openAdmin: func(_ context.Context, ref identity.AccountRef, redisURL, addr, username, password string, db int) (dlqAdmin, error) {
			call = openAdminCall{ref: ref, redisURL: redisURL, addr: addr, username: username, password: password, db: db}
			call.callCount++
			return admin, nil
		}}
		var stdout, stderr bytes.Buffer
		err := runWithDeps([]string{"-account", "default/onebot/10001", "-list"}, &stdout, &stderr, deps)
		if err != nil {
			t.Fatalf("run list: %v", err)
		}
		if call.callCount != 1 || call.ref.Key() != "default/onebot/10001" ||
			call.redisURL != "" || call.addr != "127.0.0.1:6379" ||
			call.username != "" || call.password != "" || call.db != 0 {
			t.Fatalf("open call = %+v", call)
		}
		if admin.listCalls != 1 || admin.requeueCall != 0 || admin.closeCalls != 1 ||
			admin.gotFrom != "" || admin.gotLimit != 50 {
			t.Fatalf("admin calls = %+v", admin)
		}
		var got []redisoutbox.DeadLetter
		if err := jsonx.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &got); err != nil {
			t.Fatalf("decode stdout %q: %v", stdout.String(), err)
		}
		if len(got) != 1 || got[0].StreamID != "1-0" || got[0].DedupKey != "dedup-1" ||
			got[0].ShardKey != "shard-1" || got[0].Attempts != 3 || !got[0].DeadAt.Equal(fixed) ||
			got[0].Effect.ID != "eff-1" {
			t.Fatalf("decoded dead letters = %+v", got)
		}
		if stderr.Len() != 0 {
			t.Fatalf("stderr = %q", stderr.String())
		}
	})

	t.Run("custom flags passed through", func(t *testing.T) {
		admin := &fakeDLQAdmin{deadLetters: []redisoutbox.DeadLetter{}}
		var call openAdminCall
		deps := dlqDeps{openAdmin: func(_ context.Context, ref identity.AccountRef, redisURL, addr, username, password string, db int) (dlqAdmin, error) {
			call = openAdminCall{ref: ref, redisURL: redisURL, addr: addr, username: username, password: password, db: db}
			call.callCount++
			return admin, nil
		}}
		var stdout, stderr bytes.Buffer
		err := runWithDeps([]string{
			"-account", "t/p/a",
			"-list",
			"-redis", "redis://alice:secret@example.com:6380/2",
			"-addr", "ignored:1234",
			"-username", "explicit-user",
			"-password", "explicit-pass",
			"-db", "7",
			"-from", "1-0",
			"-limit", "9",
		}, &stdout, &stderr, deps)
		if err != nil {
			t.Fatalf("run list: %v", err)
		}
		if call.callCount != 1 || call.ref.Key() != "t/p/a" ||
			call.redisURL != "redis://alice:secret@example.com:6380/2" || call.addr != "ignored:1234" ||
			call.username != "explicit-user" || call.password != "explicit-pass" || call.db != 7 {
			t.Fatalf("open call = %+v", call)
		}
		if admin.listCalls != 1 || admin.closeCalls != 1 || admin.gotFrom != "1-0" || admin.gotLimit != 9 {
			t.Fatalf("admin calls = %+v", admin)
		}
		if stdout.String() != "[]\n" {
			t.Fatalf("stdout = %q, want []", stdout.String())
		}
	})

	t.Run("requeue returns effect and prints JSON", func(t *testing.T) {
		wantEff := effect.Effect{
			ID:       "eff-1",
			DedupKey: "dedup-1",
			ShardKey: "shard-1",
			Action:   effect.ActionSend,
			Chat:     event.Chat{ID: "chat-1"},
		}
		admin := &fakeDLQAdmin{requeueEff: wantEff}
		var call openAdminCall
		deps := dlqDeps{openAdmin: func(_ context.Context, ref identity.AccountRef, redisURL, addr, username, password string, db int) (dlqAdmin, error) {
			call.callCount++
			return admin, nil
		}}
		var stdout, stderr bytes.Buffer
		err := runWithDeps([]string{"-account", "t/p/a", "-requeue", "10-0"}, &stdout, &stderr, deps)
		if err != nil {
			t.Fatalf("run requeue: %v", err)
		}
		if call.callCount != 1 || admin.requeueCall != 1 || admin.listCalls != 0 || admin.closeCalls != 1 {
			t.Fatalf("calls: open=%+v admin=%+v", call, admin)
		}
		if admin.gotStream != "10-0" {
			t.Fatalf("requeue stream = %q", admin.gotStream)
		}
		line := strings.TrimSpace(stdout.String())
		prefix := "requeued 10-0: "
		if !strings.HasPrefix(line, prefix) {
			t.Fatalf("stdout = %q, want prefix %q", stdout.String(), prefix)
		}
		var got effect.Effect
		if err := jsonx.Unmarshal([]byte(strings.TrimPrefix(line, prefix)), &got); err != nil {
			t.Fatalf("decode effect: %v", err)
		}
		if got.ID != wantEff.ID || got.DedupKey != wantEff.DedupKey ||
			got.ShardKey != wantEff.ShardKey || got.Action != wantEff.Action || got.Chat.ID != "chat-1" {
			t.Fatalf("decoded effect = %+v", got)
		}
	})

	t.Run("unknown stream id propagates not found", func(t *testing.T) {
		admin := &fakeDLQAdmin{requeueErr: redisoutbox.ErrDLQNotFound}
		deps := dlqDeps{openAdmin: func(context.Context, identity.AccountRef, string, string, string, string, int) (dlqAdmin, error) {
			return admin, nil
		}}
		var stdout, stderr bytes.Buffer
		err := runWithDeps([]string{"-account", "t/p/a", "-requeue", "missing"}, &stdout, &stderr, deps)
		if !errors.Is(err, redisoutbox.ErrDLQNotFound) {
			t.Fatalf("error = %v, want ErrDLQNotFound", err)
		}
		if admin.gotStream != "missing" || admin.requeueCall != 1 || admin.closeCalls != 1 || stdout.Len() != 0 {
			t.Fatalf("admin=%+v stdout=%q", admin, stdout.String())
		}
	})

	t.Run("list error propagates", func(t *testing.T) {
		listErr := errors.New("redis list failed")
		admin := &fakeDLQAdmin{deadErr: listErr}
		deps := dlqDeps{openAdmin: func(context.Context, identity.AccountRef, string, string, string, string, int) (dlqAdmin, error) {
			return admin, nil
		}}
		var stdout, stderr bytes.Buffer
		err := runWithDeps([]string{"-account", "t/p/a", "-list"}, &stdout, &stderr, deps)
		if !errors.Is(err, listErr) {
			t.Fatalf("error = %v, want %v", err, listErr)
		}
		if admin.listCalls != 1 || admin.closeCalls != 1 || stdout.Len() != 0 {
			t.Fatalf("admin=%+v stdout=%q", admin, stdout.String())
		}
	})

	t.Run("open error propagates without admin", func(t *testing.T) {
		openErr := errors.New("dial tcp 127.0.0.1:6379: connection refused")
		calls := 0
		deps := dlqDeps{openAdmin: func(context.Context, identity.AccountRef, string, string, string, string, int) (dlqAdmin, error) {
			calls++
			return nil, openErr
		}}
		var stdout, stderr bytes.Buffer
		err := runWithDeps([]string{"-account", "t/p/a", "-list"}, &stdout, &stderr, deps)
		if !errors.Is(err, openErr) {
			t.Fatalf("error = %v, want %v", err, openErr)
		}
		if calls != 1 || stdout.Len() != 0 {
			t.Fatalf("calls=%d stdout=%q", calls, stdout.String())
		}
	})
}
