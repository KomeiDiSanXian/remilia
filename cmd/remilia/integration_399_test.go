package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/fileoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type cancelOnNeedleWriter struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	needle []byte
	found  chan struct{}
	once   sync.Once
	cancel context.CancelFunc
	hit    bool
}

func newCancelOnNeedleWriter(needle string, cancel context.CancelFunc) *cancelOnNeedleWriter {
	return &cancelOnNeedleWriter{needle: []byte(needle), found: make(chan struct{}), cancel: cancel}
}

func (w *cancelOnNeedleWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buf.Write(p)
	hit := !w.hit && bytes.Contains(w.buf.Bytes(), w.needle)
	if hit {
		w.hit = true
	}
	w.mu.Unlock()
	if hit {
		w.once.Do(func() {
			close(w.found)
			if w.cancel != nil {
				w.cancel()
			}
		})
	}
	return n, err
}

func (w *cancelOnNeedleWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// TestRunWithStartupShutdownWiringRealComponents starts cmd/remilia in-process
// with real WAL spool, file outbox, SQLite state, media cache and egress
// dispatcher enabled (no external account network: OneBot reverse binds
// loopback), waits for the running marker, triggers graceful shutdown through
// the parent context and verifies admin server closure and resource cleanup.
func TestRunWithStartupShutdownWiringRealComponents(t *testing.T) {
	dir := t.TempDir()
	egressServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer egressServer.Close()

	spoolDir := filepath.Join(dir, "spool")
	outboxDir := filepath.Join(dir, "outbox")
	stateDir := filepath.Join(dir, "state")
	mediaDir := filepath.Join(dir, "media")
	dlqDir := filepath.Join(dir, "egress-dlq")
	configPath := filepath.Join(dir, "config.yaml")
	body := fmt.Sprintf(`version: 1
node: {id: startup-it}
logging: {level: info, format: text}
reload: {enabled: false}
admin: {listen: "127.0.0.1:0"}
state: {backend: sqlite}
media:
  dir: %q
  gc_interval: 1h
egress:
  enabled: true
  queue_size: 8
  workers: 1
  dlq_dir: %q
  subscriptions:
    - name: audit
      url: %q
      secret: "hook-secret"
      timeout: 1s
      retry: {max: 1, backoff: 10ms, max_backoff: 10ms}
accounts:
  - tenant: t
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:0", path: /}
    spool_dir: %q
    outbox_dir: %q
    state_dir: %q
`, filepath.ToSlash(mediaDir), filepath.ToSlash(dlqDir), egressServer.URL,
		filepath.ToSlash(spoolDir), filepath.ToSlash(outboxDir), filepath.ToSlash(stateDir))
	if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile config: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stderr := newCancelOnNeedleWriter("[remilia] v2 running:", cancel)
	var stdout bytes.Buffer
	errCh := make(chan error, 1)
	go func() {
		errCh <- runWith(ctx, []string{"-config", configPath}, &stdout, stderr)
	}()
	select {
	case <-stderr.found:
	case <-time.After(15 * time.Second):
		cancel()
		t.Fatalf("startup did not reach running state:\nstdout=%s\nstderr=%s", stdout.String(), stderr.String())
	}
	var runErr error
	select {
	case runErr = <-errCh:
	case <-time.After(15 * time.Second):
		cancel()
		t.Fatal("runWith did not shut down after context cancellation")
	}
	if runErr != nil {
		t.Fatalf("runWith returned error: %v\nstderr=%s", runErr, stderr.String())
	}
	logs := stderr.String()
	for _, want := range []string{
		"[remilia] v2 running:",
		"distribution_version=",
		"framework_version=",
		"node=startup-it",
		"[remilia] admin listening on 127.0.0.1:",
		"[remilia] egress enabled:",
		"[remilia] media cache enabled:",
		"admin stop:",
	} {
		if want == "admin stop:" {
			if strings.Contains(logs, want) {
				t.Fatalf("shutdown logged an admin stop error: %s", logs)
			}
			continue
		}
		if !strings.Contains(logs, want) {
			t.Fatalf("startup logs missing %q:\n%s", want, logs)
		}
	}

	// Admin listener must be closed after graceful shutdown.
	match := regexp.MustCompile(`admin listening on (127\.0\.0\.1:\d+)`).FindStringSubmatch(logs)
	if len(match) != 2 {
		t.Fatalf("admin address not found in logs:\n%s", logs)
	}
	conn, dialErr := net.DialTimeout("tcp", match[1], 200*time.Millisecond)
	if dialErr == nil {
		_ = conn.Close()
		t.Fatalf("admin server still accepting connections on %s after shutdown", match[1])
	}

	// Real storage artifacts exist and can be reopened (closed cleanly).
	if info, err := os.Stat(filepath.Join(stateDir, "state.db")); err != nil || info.IsDir() {
		t.Fatalf("sqlite state db missing after startup: %v %v", info, err)
	}
	if info, err := os.Stat(filepath.Join(mediaDir, "uploads.json")); err != nil && !os.IsNotExist(err) {
		t.Fatalf("media cache dir unreadable: %v", err)
	} else if err == nil && info.IsDir() {
		t.Fatalf("media uploads path is directory")
	}
	w, err := wal.Open(spoolDir)
	if err != nil {
		t.Fatalf("reopen WAL after shutdown: %v", err)
	}
	if _, err := w.Append(context.Background(), transportDelivery("reopen-1")); err != nil {
		_ = w.Close()
		t.Fatalf("append WAL after shutdown: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close WAL: %v", err)
	}
	box, err := fileoutbox.Open(context.Background(), fileoutbox.Config{
		Dir:  outboxDir,
		Send: func(context.Context, effect.Effect) error { return nil },
	})
	if err != nil {
		t.Fatalf("reopen outbox after shutdown: %v", err)
	}
	if err := box.Close(context.Background()); err != nil {
		t.Fatalf("close outbox: %v", err)
	}
	if info, err := fileoutbox.Inspect(outboxDir); err != nil || info.Corrupted {
		t.Fatalf("inspect outbox after shutdown: %+v %v", info, err)
	}
}

func TestRunWithFlagBehaviorWithoutNetwork(t *testing.T) {
	missingConfig := filepath.Join(t.TempDir(), "missing.yaml")
	var stdout, stderr bytes.Buffer
	err := runWith(context.Background(), []string{"-config", missingConfig, "-unknown-flag"}, &stdout, &stderr)
	if err == nil || !errors.Is(err, errFlagUsage) {
		t.Fatalf("unknown flag error = %v, want errFlagUsage", err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("unknown flag wrote stdout=%q", stdout.String())
	}
	stderr.Reset()
	err = runWith(context.Background(), []string{"-config", missingConfig}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "missing.yaml") {
		t.Fatalf("missing config error = %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	if err := runWith(context.Background(), []string{"--help", "-config", missingConfig}, &stdout, &stderr); err != nil {
		t.Fatalf("--help returned error: %v", err)
	}
	if !strings.Contains(stderr.String(), "-config") || !strings.Contains(stderr.String(), "-check") {
		t.Fatalf("--help usage missing flags: %q", stderr.String())
	}
}

func transportDelivery(receipt string) transport.Delivery {
	return transport.Delivery{Receipt: transport.Receipt(receipt), Raw: transport.RawEvent{Payload: []byte(`{"text":"/ping"}`)}}
}
