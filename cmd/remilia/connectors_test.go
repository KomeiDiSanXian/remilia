package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/doctor"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func connectorCheckConfig(t *testing.T, connectors string) string {
	t.Helper()
	dir := t.TempDir()
	body := fmt.Sprintf(`accounts:
  - tenant: t
    platform: terminal
    account: a
    spool_dir: %q
    outbox_dir: %q
    state_dir: %q
    connectors:
%s
`, filepath.Join(dir, "spool"), filepath.Join(dir, "outbox"), filepath.Join(dir, "state"), connectors)
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return path
}

func TestCheckAcceptsValidConnectorConfig(t *testing.T) {
	t.Setenv("CI_CONNECTOR_TEST_SECRET", "check-secret")
	path := connectorCheckConfig(t, `      - name: ci
        type: webhook
        enabled: false
        webhook:
          listen: "127.0.0.1:9001"
          path: "/hook"
          secret: "${CI_CONNECTOR_TEST_SECRET}"
          replay_window: 5m
          max_body_bytes: 1048576
        mapping:
          kind: notice
          chat_id: "ci/{{ .repo }}"
          text: "{{ .summary }}"
          native_id: "{{ .id }}"
      - name: feed
        type: poll
        enabled: false
        poll:
          url: "https://example.com/feed.xml"
          headers:
            Accept: "application/rss+xml"
          interval: 30s
          timeout: 10s
          backoff_initial: 1s
          backoff_max: 30s
        mapping:
          kind: notice
          chat_id: "connector:feed"
          native_id: "{{ .dedup_id }}"
          occurred_at: "{{ .published }}"
`)
	var stdout, stderr bytes.Buffer
	err := runWith(context.Background(), []string{"-config", path, "-check"}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("--check valid connector config: %v\nstderr=%s", err, stderr.String())
	}
}

func TestCheckRejectsInvalidConnectorConfigAndNoSecretLeak(t *testing.T) {
	const secret = "super-secret-check-value"
	path := connectorCheckConfig(t, `      - name: ci
        type: webhook
        webhook:
          listen: "127.0.0.1:9001"
          secret: "`+secret+`"
          replay_window: "soon"
`)
	var stdout, stderr bytes.Buffer
	err := runWith(context.Background(), []string{"-config", path, "-check"}, &stdout, &stderr)
	if err == nil {
		t.Fatal("--check should reject invalid connector replay_window")
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(stderr.String(), secret) {
		t.Fatalf("--check leaked secret: err=%v stderr=%s", err, stderr.String())
	}
}

func TestDoctorProjectionRedactsConnectorSecrets(t *testing.T) {
	const webhookSecret = "doctor-connector-secret-44"
	const feedToken = "doctor-feed-token-55"
	path := connectorCheckConfig(t, `      - name: ci
        type: webhook
        enabled: false
        webhook:
          listen: "127.0.0.1:9001"
          secret: "`+webhookSecret+`"
      - name: feed
        type: poll
        enabled: false
        poll:
          url: "https://example.com/feed.xml"
          headers:
            Authorization: "Bearer `+feedToken+`"
`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	projected := projectDoctorConfig(cfg, path)
	report := doctor.Run(context.Background(), doctor.Input{
		Node:      "node-test",
		Config:    projected,
		ConfigErr: fmt.Errorf("failed reading config containing %s and %s", webhookSecret, feedToken),
		Timeout:   doctor.DefaultTimeout,
	})
	raw, err := jsonx.Marshal(report)
	if err != nil {
		t.Fatalf("marshal doctor report: %v", err)
	}
	for _, secret := range []string{webhookSecret, feedToken} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("doctor report leaked connector secret %q: %s", secret, raw)
		}
	}
	if !strings.Contains(string(raw), doctor.Redacted) {
		t.Fatalf("doctor report missing redaction marker: %s", raw)
	}
}
