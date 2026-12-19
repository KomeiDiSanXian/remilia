package dlq

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func readerTestRecord(id, account string, at time.Time, kind event.Kind, errText string) Record {
	return Record{
		Time: at,
		Event: event.Event{
			Schema:     event.SchemaVersion,
			ID:         id,
			DedupKey:   "dedup-" + id,
			NativeID:   "native-" + id,
			Tenant:     "default",
			Platform:   "onebot",
			Account:    account,
			Kind:       kind,
			OccurredAt: at,
			ReceivedAt: at,
			Chat:       event.Chat{ID: "chat-1", IsGroup: true},
			Sender:     event.User{ID: "u1"},
			Segments:   []event.Segment{{Type: event.SegmentText, Text: "hello"}},
		},
		Error:   errText,
		Handler: "handler-a",
	}
}

func marshalRecordLine(t *testing.T, rec Record) []byte {
	t.Helper()
	raw, err := jsonx.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal record: %v", err)
	}
	return raw
}

func TestScanFileTornTailMalformedOversizedAndConcurrentAppend(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 19, 4, 5, 6, 0, time.UTC)
	t.Run("torn tail keeps earlier records and derives stable id", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "handler.jsonl")
		legacy := readerTestRecord("legacy-1", "10001", at, event.KindGroupMessage, "boom")
		legacyRaw := marshalRecordLine(t, legacy) // 无 id 的历史记录
		torn := []byte(`{"time":"2026-12-19T04:05:07Z","event":{"id":"half"`)
		if err := os.WriteFile(path, append(append(legacyRaw, '\n'), torn...), 0o600); err != nil {
			t.Fatal(err)
		}
		var got []Record
		var tornLine int
		stats, err := ScanFile(ctx, path, ScanOptions{
			OnRecord:   func(rec Record) error { got = append(got, rec); return nil },
			OnTornTail: func(line int, offset int64) { tornLine = line },
		})
		if err != nil {
			t.Fatalf("ScanFile: %v", err)
		}
		if len(got) != 1 || got[0].Event.ID != "legacy-1" || len(got[0].ID) != 64 {
			t.Fatalf("records = %+v", got)
		}
		if got[0].ID != DeriveRecordID(legacy) {
			t.Fatalf("derived id = %q, want %q", got[0].ID, DeriveRecordID(legacy))
		}
		if !stats.TornTail || stats.TornLine != 2 || tornLine != 2 || stats.Records != 1 {
			t.Fatalf("stats = %+v tornLine=%d", stats, tornLine)
		}
		// 重读得到相同 ID（确定性）。
		records, _, err := ListFile(ctx, path, Filter{}, 0)
		if err != nil || len(records) != 1 || records[0].ID != got[0].ID {
			t.Fatalf("ListFile = (%+v, %v)", records, err)
		}
	})
	t.Run("malformed line reports line number", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "handler.jsonl")
		good := marshalRecordLine(t, readerTestRecord("ok", "10001", at, event.KindGroupMessage, "boom"))
		if err := os.WriteFile(path, append(append(good, '\n'), []byte("{broken\n")...), 0o600); err != nil {
			t.Fatal(err)
		}
		var got int
		_, err := ScanFile(ctx, path, ScanOptions{OnRecord: func(Record) error { got++; return nil }})
		var lineErr *LineError
		if !errors.As(err, &lineErr) || !errors.Is(err, ErrMalformed) || lineErr.Line != 2 {
			t.Fatalf("malformed error = %v (lineErr=%+v), want LineError line 2 ErrMalformed", err, lineErr)
		}
		if got != 1 {
			t.Fatalf("records before malformed = %d, want 1", got)
		}
	})
	t.Run("oversized line reports line number and type", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "handler.jsonl")
		if err := os.WriteFile(path, bytes.Repeat([]byte("x"), 64), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := ScanFile(ctx, path, ScanOptions{MaxLineBytes: 16})
		var lineErr *LineError
		if !errors.As(err, &lineErr) || !errors.Is(err, ErrLineTooLarge) || lineErr.Line != 1 {
			t.Fatalf("oversized error = %v (lineErr=%+v), want LineError line 1 ErrLineTooLarge", err, lineErr)
		}
	})
	t.Run("concurrent append while streaming", func(t *testing.T) {
		rec1 := marshalRecordLine(t, readerTestRecord("e1", "10001", at, event.KindGroupMessage, "boom1"))
		rec2 := marshalRecordLine(t, readerTestRecord("e2", "10001", at.Add(time.Second), event.KindGroupMessage, "boom2"))
		pr, pw := io.Pipe()
		gotFirst := make(chan struct{})
		type result struct {
			stats ScanStats
			err   error
		}
		done := make(chan result, 1)
		go func() {
			stats, err := ScanReader(ctx, pr, ScanOptions{
				OnRecord: func(rec Record) error {
					if rec.Event.ID == "e1" {
						close(gotFirst)
					}
					return nil
				},
			})
			done <- result{stats: stats, err: err}
		}()
		writerErr := make(chan error, 1)
		go func() {
			_, err := pw.Write(append(append([]byte(nil), rec1...), '\n'))
			if err == nil {
				<-gotFirst
				_, err = pw.Write(append(append([]byte(nil), rec2...), '\n'))
			}
			if closeErr := pw.Close(); err == nil {
				err = closeErr
			}
			writerErr <- err
		}()
		res := <-done
		if werr := <-writerErr; werr != nil {
			t.Fatalf("writer: %v", werr)
		}
		if res.err != nil {
			t.Fatalf("ScanReader: %v", res.err)
		}
		if res.stats.Records != 2 || res.stats.TornTail {
			t.Fatalf("concurrent stats = %+v, want 2 complete records", res.stats)
		}
	})
}

func TestListFileFiltersRedactionAndMarkerRoundTrip(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 19, 5, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	path := filepath.Join(dir, "handler.jsonl")
	rec1 := readerTestRecord("e1", "10001", at, event.KindGroupMessage, "failed Authorization: Bearer TOP-SECRET-TOKEN password=hunter2")
	rec1.Event.Segments = []event.Segment{{
		Type: event.SegmentText, Text: "secret=EXPLICIT-SECRET",
		URL:   "https://user:pass@example.com/a?token=QUERY-SECRET",
		Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(`"C:/private/a.png"`)},
	}}
	rec1.Event.Refs = event.Refs{"onebot": jsonx.RawMessage(`{"raw":"PAYLOAD-SECRET"}`)}
	rec2 := readerTestRecord("e2", "20002", at.Add(time.Hour), event.KindPrivateMessage, "other failure")
	var buf bytes.Buffer
	buf.Write(marshalRecordLine(t, rec1))
	buf.WriteByte('\n')
	buf.Write(marshalRecordLine(t, rec2))
	buf.WriteByte('\n')
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	all, _, err := ListFile(ctx, path, Filter{}, 0, "EXPLICIT-SECRET")
	if err != nil || len(all) != 2 {
		t.Fatalf("ListFile all = (%d, %v)", len(all), err)
	}
	rawRedacted, _ := jsonx.Marshal(all[0])
	for _, forbidden := range []string{"TOP-SECRET-TOKEN", "hunter2", "EXPLICIT-SECRET", "QUERY-SECRET", "PAYLOAD-SECRET", "C:/private", "user:pass"} {
		if bytes.Contains(rawRedacted, []byte(forbidden)) {
			t.Fatalf("redacted record leaked %q: %s", forbidden, rawRedacted)
		}
	}
	if !bytes.Contains(rawRedacted, []byte("<redacted>")) {
		t.Fatalf("redacted record missing marker: %s", rawRedacted)
	}
	if all[0].Event.Refs != nil || all[0].Event.Segments[0].Extra != nil {
		t.Fatalf("redaction kept Refs/Extra: %+v", all[0].Event)
	}
	// 过滤器组合。
	filtered, _, err := ListFile(ctx, path, Filter{
		Account: "default/onebot/10001", Since: at, Until: at, Kind: "group_message", ErrorContains: "authorization",
	}, 0)
	if err != nil || len(filtered) != 1 || filtered[0].Event.ID != "e1" {
		t.Fatalf("filtered = (%+v, %v)", filtered, err)
	}
	byID, _, err := ListFile(ctx, path, Filter{IDs: []string{all[1].ID}}, 0)
	if err != nil || len(byID) != 1 || byID[0].Event.ID != "e2" {
		t.Fatalf("filter by id = (%+v, %v)", byID, err)
	}
	limited, _, err := ListFile(ctx, path, Filter{}, 1)
	if err != nil || len(limited) != 1 {
		t.Fatalf("limit = (%d, %v)", len(limited), err)
	}
	// 标记路径不允许路径穿越且 round-trip 正确。
	markerPath := RedriveMarkerPath(dir, all[0].ID)
	if !strings.HasPrefix(markerPath, filepath.Join(dir, ".redrive")+string(os.PathSeparator)) {
		t.Fatalf("marker path escaped dir: %s", markerPath)
	}
	marker := RedriveMarker{RecordID: all[0].ID, Account: "default/onebot/10001", Receipt: "r1", Status: RedriveStatusPending}
	if err := WriteRedriveMarkerAtomic(markerPath, marker); err != nil {
		t.Fatalf("WriteRedriveMarkerAtomic: %v", err)
	}
	got, ok, err := ReadRedriveMarker(markerPath)
	if err != nil || !ok || got.RecordID != all[0].ID || got.Status != RedriveStatusPending {
		t.Fatalf("ReadRedriveMarker = (%+v, %v, %v)", got, ok, err)
	}
	if err := RemoveRedriveMarker(markerPath); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := ReadRedriveMarker(markerPath); err != nil || ok {
		t.Fatalf("marker after remove = ok=%t err=%v", ok, err)
	}
}
