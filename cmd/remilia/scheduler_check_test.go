package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRemiliaCheckRejectsInvalidSchedulerScheduleWithPath(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad-scheduler.yaml")
	body := `version: 1
scheduler:
  jobs:
    - name: heartbeat
      schedule: "* * *"
accounts:
  - platform: terminal
    account: local
    state_dir: ` + filepath.Join(dir, "state") + `
`
	if err := os.WriteFile(bad, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	var stdout, stderr strings.Builder
	err := runWith(context.Background(), []string{"--config", bad, "--check"}, &stdout, &stderr)
	if err == nil {
		t.Fatal("--check should reject invalid scheduler schedule")
	}
	if !strings.Contains(err.Error(), "scheduler.jobs[0].schedule") {
		t.Fatalf("error = %v, want scheduler.jobs[0].schedule path", err)
	}

	valid := filepath.Join(dir, "valid-scheduler.yaml")
	body = `version: 1
scheduler:
  timezone: Asia/Shanghai
  jitter: 1s
  missed_policy: run-once
  jobs:
    - name: heartbeat
      schedule: "@daily"
accounts:
  - platform: terminal
    account: local
    state_dir: ` + filepath.Join(dir, "state") + `
`
	if err := os.WriteFile(valid, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	if err := runWith(context.Background(), []string{"--config", valid, "--check"}, &stdout, &stderr); err != nil {
		t.Fatalf("--check valid scheduler config: %v", err)
	}
}
