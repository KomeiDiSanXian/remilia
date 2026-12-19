package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func TestRemiliaDLQEgressPruneStatsAndLimitFlags648(t *testing.T) {
	dir := t.TempDir()
	store, err := egress.OpenDLQ(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	for i, id := range []string{"e1", "e2", "e3"} {
		env := dlqTestEnvelope(id)
		body, err := jsonx.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Append(egress.DLQRecord{
			Time: now.Add(time.Duration(i) * time.Minute), Subscription: "audit", DeliveryID: id,
			Type: env.Type, Kind: env.Kind, Attempts: 1, Reason: "down", BodyHash: egress.BodyHash(body), Body: body,
		}); err != nil {
			t.Fatal(err)
		}
	}
	_ = store.Close()

	var stdout, stderr bytes.Buffer
	if err := run([]string{"-h"}, &stdout, &stderr); err == nil || !strings.Contains(err.Error(), "help") {
		t.Fatalf("-h: %v", err)
	}
	for _, flagName := range []string{"-egress-prune", "-egress-stats", "-egress-limit", "-egress-max-bytes", "-egress-max-records", "-egress-max-age"} {
		if !strings.Contains(stderr.String(), flagName) {
			t.Fatalf("help missing %s: %s", flagName, stderr.String())
		}
	}

	stdout.Reset()
	stderr.Reset()
	if err := run([]string{"-egress-dir", dir, "-egress-subscription", "audit", "-egress-stats"}, &stdout, &stderr); err != nil {
		t.Fatalf("stats: %v", err)
	}
	var stats egress.DLQStats
	if err := jsonUnmarshalForTest(stdout.Bytes(), &stats); err != nil || stats.Records != 3 || stats.Bytes == 0 {
		t.Fatalf("stats = (%+v, %v)", stats, err)
	}

	stdout.Reset()
	stderr.Reset()
	err = run([]string{"-egress-dir", dir, "-egress-subscription", "audit", "-egress-list", "-egress-limit", "1"}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "list record limit") {
		t.Fatalf("limited list error = %v, want list record limit", err)
	}

	stdout.Reset()
	stderr.Reset()
	if err := run([]string{
		"-egress-dir", dir, "-egress-subscription", "audit", "-egress-prune",
		"-egress-max-records", "1", "-egress-max-bytes", "-1", "-egress-max-age", "-1s",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("prune: %v", err)
	}
	var prune struct {
		Before egress.DLQStats `json:"before"`
		After  egress.DLQStats `json:"after"`
	}
	if err := jsonUnmarshalForTest(stdout.Bytes(), &prune); err != nil {
		t.Fatalf("decode prune output %q: %v", stdout.String(), err)
	}
	if prune.Before.Records != 3 || prune.After.Records != 1 {
		t.Fatalf("prune report = %+v", prune)
	}
	// 旋转后列表/重投继续可用。
	stdout.Reset()
	if err := run([]string{"-egress-dir", dir, "-egress-subscription", "audit", "-egress-list"}, &stdout, &stderr); err != nil {
		t.Fatalf("list after prune: %v", err)
	}
	var records []egress.DLQRecord
	if err := jsonUnmarshalForTest(stdout.Bytes(), &records); err != nil || len(records) != 1 || records[0].DeliveryID != "e3" {
		t.Fatalf("records after prune = (%+v, %v)", records, err)
	}
}

func jsonUnmarshalForTest(data []byte, out any) error {
	return jsonx.Unmarshal(bytes.TrimSpace(data), out)
}
