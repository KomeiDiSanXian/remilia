package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/dlq"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func TestRemiliaDLQHandlersStatsAndPrune648(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "handler.jsonl")
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	current := now
	f, err := dlq.OpenWithOptions(path, dlq.Options{Now: func() time.Time { return current }})
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"e1", "e2", "e3"} {
		ev := event.Event{ID: id, DedupKey: "d-" + id, Kind: event.KindGroupMessage, Chat: event.Chat{ID: "g"}}
		current = now.Add(time.Duration(i) * time.Minute)
		if err := f.Append(context.Background(), ev, errors.New("boom-"+id)); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := runDLQCommandContext(context.Background(), []string{"handlers", "stats", "--file", path, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("stats code=%d stderr=%s", code, stderr.String())
	}
	var statsEntry struct {
		Path  string        `json:"path"`
		Stats dlq.FileStats `json:"stats"`
	}
	if err := jsonx.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &statsEntry); err != nil || statsEntry.Stats.Records != 3 {
		t.Fatalf("stats output = %q err=%v", stdout.String(), err)
	}

	stdout.Reset()
	stderr.Reset()
	code = runDLQCommandContext(context.Background(), []string{
		"handlers", "prune", "--file", path, "--json",
		"--max-records", "1", "--max-bytes", "-1", "--max-age", "-1s",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("prune code=%d stderr=%s", code, stderr.String())
	}
	var pruneEntry struct {
		Before dlq.FileStats `json:"before"`
		After  dlq.FileStats `json:"after"`
	}
	if err := jsonx.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &pruneEntry); err != nil || pruneEntry.Before.Records != 3 || pruneEntry.After.Records != 1 {
		t.Fatalf("prune output = %q err=%v", stdout.String(), err)
	}
	records, _, err := dlq.ListFile(context.Background(), path, dlq.Filter{}, 0)
	if err != nil || len(records) != 1 || !strings.Contains(records[0].Event.ID, "e3") {
		t.Fatalf("records after CLI prune = (%+v, %v)", records, err)
	}
	// 归档写入与数据保持用于简单验证（无残留临时文件）。
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("temp file leaked: %s", entry.Name())
		}
	}
}
