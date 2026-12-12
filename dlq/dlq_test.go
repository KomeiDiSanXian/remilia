package dlq

import (
	"bufio"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
)

func TestAppendWritesJSONL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "handler.jsonl")
	f, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ev := event.Event{ID: "e1", DedupKey: "d1", Kind: event.KindGroupMessage, Chat: event.Chat{ID: "g"}}
	if err := f.Append(context.Background(), ev, errors.New("boom")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := f.Append(context.Background(), ev, nil); err != nil {
		t.Fatalf("Append nil: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	count := 0
	for scanner.Scan() {
		count++
		line := scanner.Text()
		if !strings.Contains(line, `"error":"boom"`) || !strings.Contains(line, `"id":"e1"`) {
			t.Fatalf("line = %s", line)
		}
	}
	if count != 1 {
		t.Fatalf("lines = %d", count)
	}
}
