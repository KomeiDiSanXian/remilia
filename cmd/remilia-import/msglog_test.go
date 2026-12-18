package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/messagelog"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type storedMsglogAttachment struct {
	Type    string `json:"type"`
	URL     string `json:"url,omitempty"`
	MIME    string `json:"mime,omitempty"`
	Name    string `json:"name,omitempty"`
	Size    int64  `json:"size,omitempty"`
	MediaID string `json:"media_id,omitempty"`
}

type storedMsglogRecord struct {
	Time        time.Time                `json:"time"`
	EventID     string                   `json:"event_id"`
	NativeID    string                   `json:"native_id,omitempty"`
	ChatID      string                   `json:"chat_id"`
	UserID      string                   `json:"user_id"`
	Kind        string                   `json:"kind"`
	Direction   string                   `json:"direction,omitempty"`
	Text        string                   `json:"text,omitempty"`
	Attachments []storedMsglogAttachment `json:"attachments,omitempty"`
}

type v1MsglogFixture struct {
	path string
	base time.Time
}

func newV1MsglogFixtureAt(t *testing.T, path, attachmentTable string, withIDColumn bool) *v1MsglogFixture {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open v1 messagelog fixture: %v", err)
	}
	defer func() { _ = db.Close() }()
	stmts := []string{
		`CREATE TABLE message_records (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			request_id TEXT NOT NULL DEFAULT '',
			platform TEXT NOT NULL DEFAULT '',
			kind TEXT NOT NULL DEFAULT '',
			event_id TEXT NOT NULL DEFAULT '',
			platform_message_id TEXT DEFAULT '',
			chat_id TEXT NOT NULL DEFAULT '',
			chat_name TEXT DEFAULT '',
			parent_id TEXT DEFAULT '',
			user_id TEXT NOT NULL DEFAULT '',
			user_name TEXT DEFAULT '',
			user_role TEXT DEFAULT '',
			content TEXT,
			reply_to_id TEXT DEFAULT '',
			reply_to_event_id TEXT DEFAULT '',
			reply_to_message_id TEXT DEFAULT '',
			raw_type TEXT DEFAULT '',
			send_status TEXT DEFAULT '',
			last_error TEXT DEFAULT '',
			triggered_by TEXT DEFAULT '',
			timestamp INTEGER,
			created_at INTEGER DEFAULT 0,
			edited_at INTEGER DEFAULT 0,
			recalled_at INTEGER DEFAULT 0,
			is_group BOOLEAN DEFAULT 0,
			is_outbound BOOLEAN DEFAULT 0,
			is_edited BOOLEAN DEFAULT 0,
			is_recalled BOOLEAN DEFAULT 0
		)`,
		`CREATE TABLE message_mentions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			event_id TEXT NOT NULL,
			mention_id TEXT NOT NULL,
			display_name TEXT DEFAULT ''
		)`,
	}
	if attachmentTable == "attachment_records" {
		stmts = append(stmts, `CREATE TABLE attachment_records (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			message_id INTEGER,
			event_id TEXT,
			type TEXT,
			url TEXT,
			name TEXT,
			mime_type TEXT,
			size INTEGER,
			media_id TEXT
		)`)
	} else if withIDColumn {
		stmts = append(stmts, `CREATE TABLE message_attachments (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			message_id INTEGER,
			event_id TEXT,
			type TEXT,
			url TEXT,
			name TEXT,
			mime TEXT,
			size INTEGER,
			media_id TEXT
		)`)
	} else {
		stmts = append(stmts, `CREATE TABLE message_attachments (
			message_id INTEGER,
			event_id TEXT,
			type TEXT,
			url TEXT,
			name TEXT,
			mime TEXT,
			size INTEGER,
			media_id TEXT
		)`)
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("create v1 messagelog schema: %v", err)
		}
	}
	return &v1MsglogFixture{path: path}
}

func newV1MsglogFixture(t *testing.T, attachmentTable string, withIDColumn bool) *v1MsglogFixture {
	t.Helper()
	return newV1MsglogFixtureAt(t, filepath.Join(t.TempDir(), "messagelog.db"), attachmentTable, withIDColumn)
}

func (f *v1MsglogFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", f.path)
	if err != nil {
		t.Fatalf("open v1 fixture: %v", err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("exec v1 fixture %q: %v", query, err)
	}
}

func seedRichV1MsglogFixture(t *testing.T, base time.Time) *v1MsglogFixture {
	t.Helper()
	f := newV1MsglogFixture(t, "attachment_records", true)
	f.exec(t, `INSERT INTO message_records
		(id, timestamp, event_id, platform, kind, platform_message_id, chat_id, user_id, content,
		 is_outbound, request_id, reply_to_id, is_recalled, recalled_at, send_status, triggered_by,
		 user_name, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		1, base.UnixNano(), "ev-1", "onebot", "GROUP_MESSAGE", "native-1", "g1", "u1", "hello import",
		0, "req-1", "ev-0", 0, 0, "", "", "Alice", base.UnixNano())
	f.exec(t, `INSERT INTO message_records
		(id, timestamp, event_id, platform, kind, platform_message_id, chat_id, user_id, content,
		 is_recalled, recalled_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		2, base.Add(time.Minute).UnixNano(), "ev-2", "onebot", "GROUP_MESSAGE", "native-2", "g1", "u2",
		"second with files", 1, base.Add(2*time.Minute).UnixNano())
	f.exec(t, `INSERT INTO message_records
		(id, timestamp, event_id, platform, kind, platform_message_id, chat_id, user_id, content,
		 is_outbound, send_status, triggered_by)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		3, base.Add(24*time.Hour).UnixNano(), "ev-3", "onebot", "OUTBOUND", "native-3", "g2", "bot",
		"outbound reply", 1, "sent", "u1")
	f.exec(t, `INSERT INTO attachment_records (message_id, event_id, type, url, name, mime_type, size, media_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		1, "ev-1", "image", "https://x/a.png", "a.png", "image/png", 123, "media-1")
	f.exec(t, `INSERT INTO attachment_records (message_id, event_id, type, url, name, mime_type, size, media_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		0, "ev-2", "file", "https://x/b.pdf", "b.pdf", "application/pdf", 456, "media-2")
	f.exec(t, `INSERT INTO message_mentions (event_id, mention_id, display_name) VALUES (?, ?, ?)`, "ev-1", "u9", "User9")
	f.exec(t, `INSERT INTO message_mentions (event_id, mention_id, display_name) VALUES (?, ?, ?)`, "ev-2", "u10", "User10")
	f.base = base
	return f
}

func msglogImportCLIArgs(f *v1MsglogFixture, dir, backend string, extra ...string) []string {
	args := []string{
		"-account", "t/p/a",
		"-types", "messagelog",
		"-msglog-db", f.path,
		"-msglog-dir", dir,
		"-msglog-backend", backend,
	}
	return append(args, extra...)
}

func readStoredMsglogRecords(t *testing.T, backend, dir string) []storedMsglogRecord {
	t.Helper()
	switch backend {
	case "sqlite":
		db, err := sql.Open("sqlite", filepath.Join(dir, "messages.db"))
		if err != nil {
			t.Fatalf("open v2 messages.db: %v", err)
		}
		defer func() { _ = db.Close() }()
		rows, err := db.Query(`SELECT id, ts, event_id, native_id, chat_id, user_id, kind, direction, text FROM messages ORDER BY ts, id`)
		if err != nil {
			t.Fatalf("query v2 messages: %v", err)
		}
		var (
			out    []storedMsglogRecord
			rowIDs []int64
		)
		for rows.Next() {
			var (
				rec  storedMsglogRecord
				id   int64
				ts   int64
				text sql.NullString
			)
			if err := rows.Scan(&id, &ts, &rec.EventID, &rec.NativeID, &rec.ChatID, &rec.UserID, &rec.Kind, &rec.Direction, &text); err != nil {
				_ = rows.Close()
				t.Fatalf("scan v2 message: %v", err)
			}
			rec.Time = time.Unix(0, ts).UTC()
			rec.Text = text.String
			out = append(out, rec)
			rowIDs = append(rowIDs, id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			t.Fatalf("iterate v2 messages: %v", err)
		}
		if err := rows.Close(); err != nil {
			t.Fatalf("close v2 messages rows: %v", err)
		}
		for i, id := range rowIDs {
			arows, err := db.Query(`SELECT type, url, mime, name, size, media_id FROM attachments WHERE message_id = ? ORDER BY id`, id)
			if err != nil {
				t.Fatalf("query v2 attachments: %v", err)
			}
			for arows.Next() {
				var att storedMsglogAttachment
				if err := arows.Scan(&att.Type, &att.URL, &att.MIME, &att.Name, &att.Size, &att.MediaID); err != nil {
					_ = arows.Close()
					t.Fatalf("scan v2 attachment: %v", err)
				}
				out[i].Attachments = append(out[i].Attachments, att)
			}
			if err := arows.Err(); err != nil {
				_ = arows.Close()
				t.Fatalf("iterate v2 attachments: %v", err)
			}
			if err := arows.Close(); err != nil {
				t.Fatalf("close v2 attachments rows: %v", err)
			}
		}
		return out
	default:
		entries, err := os.ReadDir(dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			t.Fatalf("read v2 jsonl dir: %v", err)
		}
		var out []storedMsglogRecord
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
			if err != nil {
				t.Fatalf("read v2 jsonl %s: %v", entry.Name(), err)
			}
			for line := range bytes.SplitSeq(raw, []byte{'\n'}) {
				trimmed := bytes.TrimSpace(line)
				if len(trimmed) == 0 {
					continue
				}
				var rec storedMsglogRecord
				if err := jsonx.Unmarshal(trimmed, &rec); err != nil {
					t.Fatalf("decode v2 jsonl line: %v (%s)", err, trimmed)
				}
				out = append(out, rec)
			}
		}
		return out
	}
}

// TestImporterMessagelogPreservesRecordsAndAttachments 覆盖 #453 AC-1：
// v1 夹具（message_records/message_mentions/attachment_records）导入 v2 JSONL
// 与 SQLite，保留时间、chat/user/event ID、text 与附件元数据（type/url/mime/
// name/size/media_id），两种后端结果一致。
func TestImporterMessagelogPreservesRecordsAndAttachments(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	var snapshots = map[string][]storedMsglogRecord{}
	for _, backend := range []string{"jsonl", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			f := seedRichV1MsglogFixture(t, base)
			dir := filepath.Join(t.TempDir(), "messages")
			stdout, stderr, err := runImportCLI(t, msglogImportCLIArgs(f, dir, backend)...)
			if err != nil {
				t.Fatalf("import: %v (stderr=%s stdout=%s)", err, stderr, stdout)
			}
			for _, want := range []string{
				"type=messagelog total=3 mapped=3 unmapped=0 skipped=0",
				"note: unmappable v1 fields: request_id=1",
				"note: unmappable v1 fields: reply_chain=1",
				"note: unmappable v1 fields: recalled=1",
				"note: unmappable v1 fields: send_status=1",
				"note: unmappable v1 fields: mentions=2",
				"note: unmappable v1 fields: provenance=3",
				"note: v1 attachment metadata mapped=2",
				"messagelog=3",
			} {
				if !strings.Contains(stdout, want) {
					t.Fatalf("import output missing %q:\n%s", want, stdout)
				}
			}
			records := readStoredMsglogRecords(t, backend, dir)
			if len(records) != 3 {
				t.Fatalf("stored records = %d, want 3: %+v", len(records), records)
			}
			byID := make(map[string]storedMsglogRecord, len(records))
			for _, rec := range records {
				byID[rec.EventID] = rec
			}
			first := byID["ev-1"]
			if !first.Time.Equal(base) || first.NativeID != "native-1" || first.ChatID != "g1" || first.UserID != "u1" ||
				first.Kind != "group_message" || first.Direction != "in" || first.Text != "hello import" {
				t.Fatalf("ev-1 = %+v", first)
			}
			wantAtt1 := storedMsglogAttachment{Type: "image", URL: "https://x/a.png", MIME: "image/png", Name: "a.png", Size: 123, MediaID: "media-1"}
			if len(first.Attachments) != 1 || first.Attachments[0] != wantAtt1 {
				t.Fatalf("ev-1 attachments = %+v, want %+v", first.Attachments, wantAtt1)
			}
			second := byID["ev-2"]
			if !second.Time.Equal(base.Add(time.Minute)) || second.NativeID != "native-2" || second.ChatID != "g1" ||
				second.UserID != "u2" || second.Kind != "group_message" || second.Direction != "in" ||
				second.Text != "second with files" {
				t.Fatalf("ev-2 = %+v", second)
			}
			wantAtt2 := storedMsglogAttachment{Type: "file", URL: "https://x/b.pdf", MIME: "application/pdf", Name: "b.pdf", Size: 456, MediaID: "media-2"}
			if len(second.Attachments) != 1 || second.Attachments[0] != wantAtt2 {
				t.Fatalf("ev-2 attachments = %+v, want %+v", second.Attachments, wantAtt2)
			}
			third := byID["ev-3"]
			if !third.Time.Equal(base.Add(24*time.Hour)) || third.NativeID != "native-3" || third.ChatID != "g2" ||
				third.UserID != "bot" || third.Kind != "outbound" || third.Direction != "out" ||
				third.Text != "outbound reply" {
				t.Fatalf("ev-3 = %+v", third)
			}
			snapshots[backend] = records
			if backend == "sqlite" {
				var msgCount, attCount int
				db, err := sql.Open("sqlite", filepath.Join(dir, "messages.db"))
				if err != nil {
					t.Fatalf("open messages.db: %v", err)
				}
				defer func() { _ = db.Close() }()
				if err := db.QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&msgCount); err != nil {
					t.Fatalf("count sqlite messages: %v", err)
				}
				if err := db.QueryRow(`SELECT COUNT(*) FROM attachments`).Scan(&attCount); err != nil {
					t.Fatalf("count sqlite attachments: %v", err)
				}
				if msgCount != 3 || attCount != 2 {
					t.Fatalf("sqlite counts messages=%d attachments=%d, want 3/2", msgCount, attCount)
				}
			}
		})
	}
	if !reflect.DeepEqual(snapshots["jsonl"], snapshots["sqlite"]) {
		t.Fatalf("jsonl/sqlite imported records differ:\njsonl=%+v\nsqlite=%+v", snapshots["jsonl"], snapshots["sqlite"])
	}
}

// TestImporterMessagelogIdempotent 覆盖 #453 AC-2：重复导入不产生重复记录或
// 附件，第二次返回 messagelog=0 与 skipped 汇总。
func TestImporterMessagelogIdempotent(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for _, backend := range []string{"jsonl", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			f := seedRichV1MsglogFixture(t, base)
			dir := filepath.Join(t.TempDir(), "messages")
			firstOut, firstErr, err := runImportCLI(t, msglogImportCLIArgs(f, dir, backend)...)
			if err != nil {
				t.Fatalf("first import: %v (stderr=%s stdout=%s)", err, firstErr, firstOut)
			}
			first := readStoredMsglogRecords(t, backend, dir)
			if len(first) != 3 {
				t.Fatalf("first import records = %d, want 3", len(first))
			}
			secondOut, secondErr, err := runImportCLI(t, msglogImportCLIArgs(f, dir, backend)...)
			if err != nil {
				t.Fatalf("second import: %v (stderr=%s stdout=%s)", err, secondErr, secondOut)
			}
			for _, want := range []string{
				"type=messagelog total=3 mapped=0 unmapped=0 skipped=3",
				"already present in v2 messagelog and skipped=3",
				"messagelog=0",
			} {
				if !strings.Contains(secondOut, want) {
					t.Fatalf("second import output missing %q:\n%s", want, secondOut)
				}
			}
			second := readStoredMsglogRecords(t, backend, dir)
			if !reflect.DeepEqual(first, second) {
				t.Fatalf("rerun changed records:\nfirst=%+v\nsecond=%+v", first, second)
			}
			if backend == "sqlite" {
				db, err := sql.Open("sqlite", filepath.Join(dir, "messages.db"))
				if err != nil {
					t.Fatalf("open messages.db: %v", err)
				}
				defer func() { _ = db.Close() }()
				var attCount int
				if err := db.QueryRow(`SELECT COUNT(*) FROM attachments`).Scan(&attCount); err != nil {
					t.Fatalf("count attachments: %v", err)
				}
				if attCount != 2 {
					t.Fatalf("attachments after rerun = %d, want 2", attCount)
				}
			}
		})
	}
}

// TestImporterMessagelogDryRunDoesNotWrite 覆盖 #453 AC-2：--dry-run 不创建
// 目标目录/数据库/state，也不修改已有导入数据，并输出计划与 unmappable 说明。
func TestImporterMessagelogDryRunDoesNotWrite(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for _, backend := range []string{"jsonl", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			f := seedRichV1MsglogFixture(t, base)
			baseDir := t.TempDir()
			dir := filepath.Join(baseDir, "messages")
			stateDir := filepath.Join(baseDir, "state")
			args := append(msglogImportCLIArgs(f, dir, backend, "-dry-run"), "-state-dir", stateDir)
			stdout, stderr, err := runImportCLI(t, args...)
			if err != nil {
				t.Fatalf("dry-run: %v (stderr=%s stdout=%s)", err, stderr, stdout)
			}
			for _, want := range []string{
				"type=messagelog total=3 mapped=3 unmapped=0 skipped=0",
				"note: unmappable v1 fields: request_id=1",
				"note: unmappable v1 fields: reply_chain=1",
				"note: unmappable v1 fields: recalled=1",
				"note: unmappable v1 fields: mentions=2",
				"note: dry-run: planned records=3 attachments=2",
				"dry-run: no messages written",
				"dry-run: no state written",
			} {
				if !strings.Contains(stdout, want) {
					t.Fatalf("dry-run output missing %q:\n%s", want, stdout)
				}
			}
			if strings.Contains(stdout, "imported permissions=") || strings.Contains(stdout, "messagelog=3") {
				t.Fatalf("dry-run must not print real import summary:\n%s", stdout)
			}
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("dry-run created target dir: %v", err)
			}
			if _, err := os.Stat(stateDir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("dry-run created state dir: %v", err)
			}

			// 已有导入数据时 dry-run 仍不得修改任何文件。
			if out, errOut, err := runImportCLI(t, msglogImportCLIArgs(f, dir, backend)...); err != nil {
				t.Fatalf("real import: %v (stderr=%s stdout=%s)", err, errOut, out)
			}
			before := snapshotStateDir(t, dir)
			stdout, stderr, err = runImportCLI(t, msglogImportCLIArgs(f, dir, backend, "-dry-run")...)
			if err != nil {
				t.Fatalf("second dry-run: %v (stderr=%s stdout=%s)", err, stderr, stdout)
			}
			if !strings.Contains(stdout, "dry-run: no messages written") {
				t.Fatalf("second dry-run output:\n%s", stdout)
			}
			if after := snapshotStateDir(t, dir); !maps.Equal(before, after) {
				t.Fatalf("dry-run modified existing target:\nbefore=%v\nafter=%v", before, after)
			}
		})
	}
}

func TestImporterMessagelogReportsUnmappableFieldsWithoutAborting(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	f := newV1MsglogFixture(t, "attachment_records", true)
	f.exec(t, `INSERT INTO message_records
		(id, timestamp, event_id, kind, chat_id, user_id, content, request_id, reply_to_id,
		 reply_to_event_id, reply_to_message_id, is_edited, edited_at, is_recalled, recalled_at,
		 send_status, last_error, triggered_by, platform, raw_type, chat_name, user_name, user_role, parent_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		1, base.UnixNano(), "all-unmappable", "GROUP_MESSAGE", "g", "u", "still imported",
		"req", "r1", "r2", "r3", 1, base.UnixNano(), 1, base.UnixNano(),
		"failed", "send error", "trigger", "onebot", "RAW", "chat name", "user name", "member", "parent", base.UnixNano())
	f.exec(t, `INSERT INTO message_mentions (event_id, mention_id, display_name) VALUES (?, ?, ?)`, "all-unmappable", "u1", "U1")
	dir := filepath.Join(t.TempDir(), "messages")
	stdout, stderr, err := runImportCLI(t, msglogImportCLIArgs(f, dir, "jsonl")...)
	if err != nil {
		t.Fatalf("import: %v (stderr=%s stdout=%s)", err, stderr, stdout)
	}
	for _, want := range []string{
		"type=messagelog total=1 mapped=1 unmapped=0 skipped=0",
		"note: unmappable v1 fields: request_id=1",
		"note: unmappable v1 fields: reply_chain=1",
		"note: unmappable v1 fields: recalled=1",
		"note: unmappable v1 fields: edited=1",
		"note: unmappable v1 fields: send_status=1",
		"note: unmappable v1 fields: provenance=1",
		"note: unmappable v1 fields: mentions=1",
		"messagelog=1",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("output missing %q:\n%s", want, stdout)
		}
	}
	records := readStoredMsglogRecords(t, "jsonl", dir)
	if len(records) != 1 || records[0].Text != "still imported" || records[0].EventID != "all-unmappable" {
		t.Fatalf("valid record not imported despite unmappable fields: %+v", records)
	}
}

func TestImporterMessagelogDeduplicatesDuplicateSourceRowsAndAttachments(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for _, backend := range []string{"jsonl", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			f := newV1MsglogFixture(t, "attachment_records", true)
			f.exec(t, `INSERT INTO message_records (id, timestamp, event_id, kind, chat_id, user_id, content) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				1, base.UnixNano(), "dup-src", "GROUP_MESSAGE", "g1", "u1", "first copy")
			f.exec(t, `INSERT INTO message_records (id, timestamp, event_id, kind, chat_id, user_id, content) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				2, base.Add(time.Second).UnixNano(), "dup-src", "GROUP_MESSAGE", "g1", "u1", "retried copy")
			// 重复的附件行也必须确定性去重，只保留一条元数据。
			f.exec(t, `INSERT INTO attachment_records (message_id, event_id, type, url, name, mime_type, size, media_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				1, "dup-src", "image", "https://x/dup.png", "dup.png", "image/png", 7, "media-dup")
			f.exec(t, `INSERT INTO attachment_records (message_id, event_id, type, url, name, mime_type, size, media_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				1, "dup-src", "image", "https://x/dup.png", "dup.png", "image/png", 7, "media-dup")
			dir := filepath.Join(t.TempDir(), "messages")
			stdout, stderr, err := runImportCLI(t, msglogImportCLIArgs(f, dir, backend)...)
			if err != nil {
				t.Fatalf("import: %v (stderr=%s stdout=%s)", err, stderr, stdout)
			}
			for _, want := range []string{
				"type=messagelog total=2 mapped=1 unmapped=0 skipped=1",
				"note: v1 attachment metadata mapped=1",
				"messagelog=1",
			} {
				if !strings.Contains(stdout, want) {
					t.Fatalf("output missing %q:\n%s", want, stdout)
				}
			}
			records := readStoredMsglogRecords(t, backend, dir)
			if len(records) != 1 || records[0].Text != "first copy" || len(records[0].Attachments) != 1 {
				t.Fatalf("deduped records = %+v, want 1 record/1 attachment", records)
			}
		})
	}
}

func TestConvertV1MessageRowMapping(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	tests := []struct {
		name    string
		row     v1MessageRow
		wantErr string
		check   func(t *testing.T, got convertedV1Message)
	}{
		{
			name: "inbound full fields",
			row: v1MessageRow{
				ID: 1, Timestamp: base.UnixNano(), EventID: "ev", Platform: "onebot",
				Kind: " GROUP_MESSAGE ", PlatformMessageID: "native", ChatID: "g1", UserID: "u1", Content: "hi",
				RequestID: "req", ReplyToID: "r1", IsOutbound: 0,
			},
			check: func(t *testing.T, got convertedV1Message) {
				rec := got.Record
				if !rec.Time.Equal(base) || rec.EventID != "ev" || rec.NativeID != "native" || rec.ChatID != "g1" ||
					rec.UserID != "u1" || rec.Kind != "group_message" || rec.Direction != "in" || rec.Text != "hi" {
					t.Fatalf("record = %+v", rec)
				}
				if !got.Unmappable.RequestID || !got.Unmappable.ReplyChain || got.Unmappable.Recalled ||
					got.Unmappable.Edited || got.Unmappable.SendStatus || !got.Unmappable.Provenance {
					t.Fatalf("unmappable flags = %+v", got.Unmappable)
				}
				if got.SourceID != 1 {
					t.Fatalf("source id = %d", got.SourceID)
				}
			},
		},
		{
			name: "outbound maps direction",
			row: v1MessageRow{
				ID: 2, Timestamp: strconv.FormatInt(base.UnixNano(), 10), EventID: "ev-out",
				Kind: "OUTBOUND", ChatID: "g", UserID: "bot", Content: "reply", IsOutbound: 1, SendStatus: "sent",
			},
			check: func(t *testing.T, got convertedV1Message) {
				if got.Record.Direction != "out" || got.Record.Kind != "outbound" || !got.Unmappable.SendStatus {
					t.Fatalf("got = %+v", got)
				}
			},
		},
		{
			name: "zero optional fields",
			row: v1MessageRow{
				ID: 3, Timestamp: []byte(fmt.Sprintf("%d", base.UnixNano())), EventID: "ev-min",
				ChatID: "g", UserID: "u", Content: "text",
			},
			check: func(t *testing.T, got convertedV1Message) {
				if got.Record.Direction != "in" || got.Record.Kind != "" || got.Record.NativeID != "" {
					t.Fatalf("record = %+v", got.Record)
				}
				if got.Unmappable != (v1UnmappableFields{}) {
					t.Fatalf("unexpected unmappable flags = %+v", got.Unmappable)
				}
			},
		},
		{
			name: "empty event id derives deterministic id",
			row: v1MessageRow{
				ID: 4, Timestamp: base.UnixNano(), EventID: "  ", ChatID: "g", UserID: "u", Content: "same",
			},
			check: func(t *testing.T, got convertedV1Message) {
				if !strings.HasPrefix(got.Record.EventID, "v1-msg-") || len(got.Record.EventID) != len("v1-msg-")+24 {
					t.Fatalf("derived event id = %q", got.Record.EventID)
				}
				again, err := convertV1MessageRow(v1MessageRow{
					ID: 99, Timestamp: base.UnixNano(), EventID: "", ChatID: "g", UserID: "u", Content: "same",
				})
				if err != nil || again.Record.EventID != got.Record.EventID {
					t.Fatalf("derived id not deterministic across duplicate rows: %q vs %q err=%v",
						got.Record.EventID, again.Record.EventID, err)
				}
			},
		},
		{name: "zero timestamp", row: v1MessageRow{ID: 5, Timestamp: int64(0), EventID: "e"}, wantErr: "malformed timestamp"},
		{name: "null timestamp", row: v1MessageRow{ID: 6, Timestamp: nil, EventID: "e"}, wantErr: "malformed timestamp"},
		{name: "text timestamp", row: v1MessageRow{ID: 7, Timestamp: "not-a-time", EventID: "e"}, wantErr: "malformed timestamp"},
		{name: "fractional timestamp", row: v1MessageRow{ID: 8, Timestamp: 1.5, EventID: "e"}, wantErr: "malformed timestamp"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := convertV1MessageRow(tt.row)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want contains %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("convertV1MessageRow: %v", err)
			}
			tt.check(t, got)
		})
	}
}

func TestConvertV1AttachmentRowMapping(t *testing.T) {
	row := v1AttachmentRow{
		ID: 7, MessageID: 3, EventID: "ev", Type: "video",
		URL: "https://x/v.mp4", Name: "v.mp4", MimeType: "video/mp4", Size: 987, MediaID: "media-v",
	}
	got := convertV1AttachmentRow(row)
	want := messagelog.ImportAttachment{
		Type: "video", URL: "https://x/v.mp4", MIME: "video/mp4", Name: "v.mp4", Size: 987, MediaID: "media-v",
	}
	if got != want {
		t.Fatalf("mapped attachment = %+v, want %+v", got, want)
	}
	zero := convertV1AttachmentRow(v1AttachmentRow{Type: "file"})
	if zero != (messagelog.ImportAttachment{Type: "file"}) {
		t.Fatalf("zero optional fields = %+v", zero)
	}
}

func TestOpenV1MessagelogSourceSchemaValidation(t *testing.T) {
	createDB := func(t *testing.T, stmts ...string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "messagelog.db")
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatalf("open db: %v", err)
		}
		defer func() { _ = db.Close() }()
		for _, stmt := range stmts {
			if _, err := db.Exec(stmt); err != nil {
				t.Fatalf("exec schema %q: %v", stmt, err)
			}
		}
		return path
	}
	if src, err := openV1MessagelogSource(filepath.Join(t.TempDir(), "missing.db"), true); err != nil || src != nil {
		t.Fatalf("missing optional source = %+v, %v; want nil,nil", src, err)
	}
	if _, err := openV1MessagelogSource(filepath.Join(t.TempDir(), "missing.db"), false); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("missing required source error = %v", err)
	}
	if _, err := openV1MessagelogSource(" ", false); err == nil {
		t.Fatal("empty path should fail")
	}
	emptyPath := filepath.Join(t.TempDir(), "empty.db")
	if err := os.WriteFile(emptyPath, nil, 0o600); err != nil {
		t.Fatalf("write empty file: %v", err)
	}
	if _, err := openV1MessagelogSource(emptyPath, false); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("empty source error = %v", err)
	}
	dirPath := t.TempDir()
	if _, err := openV1MessagelogSource(dirPath, false); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Fatalf("directory source error = %v", err)
	}
	corruptPath := filepath.Join(t.TempDir(), "corrupt.db")
	if err := os.WriteFile(corruptPath, []byte("not a sqlite database"), 0o600); err != nil {
		t.Fatalf("write corrupt db: %v", err)
	}
	if _, err := openV1MessagelogSource(corruptPath, false); err == nil || !strings.Contains(err.Error(), "v1 messagelog db") ||
		!strings.Contains(err.Error(), "not a database") {
		t.Fatalf("corrupt source error = %v", err)
	}

	cases := []struct {
		name     string
		stmts    []string
		wantText string
	}{
		{
			name:     "missing message_records",
			stmts:    []string{`CREATE TABLE unrelated (x INTEGER)`},
			wantText: "no message_records table",
		},
		{
			name: "missing required columns",
			stmts: []string{
				`CREATE TABLE message_records (id INTEGER PRIMARY KEY, timestamp INTEGER, event_id TEXT, chat_id TEXT, user_id TEXT)`,
			},
			wantText: "content",
		},
		{
			name: "attachment missing type",
			stmts: []string{
				`CREATE TABLE message_records (id INTEGER PRIMARY KEY, timestamp INTEGER, event_id TEXT, chat_id TEXT, user_id TEXT, content TEXT)`,
				`CREATE TABLE message_attachments (message_id INTEGER, event_id TEXT, url TEXT)`,
			},
			wantText: "type",
		},
		{
			name: "attachment missing link",
			stmts: []string{
				`CREATE TABLE message_records (id INTEGER PRIMARY KEY, timestamp INTEGER, event_id TEXT, chat_id TEXT, user_id TEXT, content TEXT)`,
				`CREATE TABLE message_attachments (type TEXT, url TEXT)`,
			},
			wantText: "message_id or event_id",
		},
		{
			name: "mentions missing mention_id",
			stmts: []string{
				`CREATE TABLE message_records (id INTEGER PRIMARY KEY, timestamp INTEGER, event_id TEXT, chat_id TEXT, user_id TEXT, content TEXT)`,
				`CREATE TABLE message_mentions (event_id TEXT)`,
			},
			wantText: "mention_id",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := createDB(t, tc.stmts...)
			_, err := openV1MessagelogSource(path, false)
			if err == nil || !strings.Contains(err.Error(), tc.wantText) {
				t.Fatalf("error = %v, want contains %q", err, tc.wantText)
			}
		})
	}

	t.Run("minimal legacy schema opens", func(t *testing.T) {
		path := createDB(t,
			`CREATE TABLE message_records (id INTEGER PRIMARY KEY, timestamp INTEGER, event_id TEXT, chat_id TEXT, user_id TEXT, content TEXT)`,
			`INSERT INTO message_records VALUES (1, 1796119200000000000, 'ev', 'g', 'u', 'text')`,
		)
		src, err := openV1MessagelogSource(path, false)
		if err != nil {
			t.Fatalf("open minimal source: %v", err)
		}
		defer func() { _ = src.Close() }()
		rows, err := src.db.Query(src.messageQuery)
		if err != nil {
			t.Fatalf("query minimal source: %v", err)
		}
		defer func() { _ = rows.Close() }()
		if !rows.Next() {
			t.Fatal("minimal source returned no rows")
		}
		row, err := src.scanMessage(rows)
		if err != nil {
			t.Fatalf("scan minimal row: %v", err)
		}
		if row.EventID != "ev" || row.Content != "text" || row.Kind != "" || row.PlatformMessageID != "" {
			t.Fatalf("minimal row = %+v", row)
		}
	})
}

func TestImporterMessagelogMinimalLegacySchema(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	for _, stmt := range []string{
		`CREATE TABLE message_records (id INTEGER PRIMARY KEY, timestamp INTEGER, event_id TEXT, chat_id TEXT, user_id TEXT, content TEXT)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("exec schema: %v", err)
		}
	}
	if _, err := db.Exec(`INSERT INTO message_records (id, timestamp, event_id, chat_id, user_id, content) VALUES (?, ?, ?, ?, ?, ?)`,
		1, base.UnixNano(), "", "g", "u", "legacy no event id"); err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}
	f := &v1MsglogFixture{path: path, base: base}
	for _, backend := range []string{"jsonl", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "messages")
			stdout, stderr, err := runImportCLI(t, msglogImportCLIArgs(f, dir, backend)...)
			if err != nil {
				t.Fatalf("import minimal legacy: %v (stderr=%s stdout=%s)", err, stderr, stdout)
			}
			if !strings.Contains(stdout, "type=messagelog total=1 mapped=1 unmapped=0 skipped=0") {
				t.Fatalf("minimal schema output:\n%s", stdout)
			}
			records := readStoredMsglogRecords(t, backend, dir)
			if len(records) != 1 {
				t.Fatalf("minimal schema records = %+v", records)
			}
			if !strings.HasPrefix(records[0].EventID, "v1-msg-") || records[0].Direction != "in" ||
				records[0].Kind != "" || records[0].NativeID != "" || records[0].Text != "legacy no event id" {
				t.Fatalf("minimal schema record = %+v", records[0])
			}
		})
	}
}

func TestImporterMessagelogReadsTablesFromDBFallback(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	f := newV1MsglogFixture(t, "attachment_records", true)
	f.exec(t, `INSERT INTO message_records (id, timestamp, event_id, kind, chat_id, user_id, content) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		1, base.UnixNano(), "ev-fallback", "GROUP_MESSAGE", "g", "u", "from -db fixture")
	dir := filepath.Join(t.TempDir(), "messages")
	stdout, stderr, err := runImportCLI(t, "-account", "t/p/a", "-types", "messagelog", "-db", f.path, "-msglog-dir", dir)
	if err != nil {
		t.Fatalf("fallback import: %v (stderr=%s stdout=%s)", err, stderr, stdout)
	}
	if !strings.Contains(stdout, "messagelog=1") {
		t.Fatalf("fallback output:\n%s", stdout)
	}
	records := readStoredMsglogRecords(t, "jsonl", dir)
	if len(records) != 1 || records[0].EventID != "ev-fallback" {
		t.Fatalf("fallback records = %+v", records)
	}
}

func TestImporterMessagelogMultipleAttachmentsAndLongText(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	longText := strings.Repeat("long message 世界 ", 500)
	f := newV1MsglogFixture(t, "attachment_records", true)
	f.exec(t, `INSERT INTO message_records (id, timestamp, event_id, kind, chat_id, user_id, content) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		1, base.UnixNano(), "ev-multi", "GROUP_MESSAGE", "g", "u", longText)
	for _, att := range []struct {
		typ, url, name, mime, media string
		size                        int64
	}{
		{"image", "https://x/1.png", "1.png", "image/png", "m1", 10},
		{"audio", "https://x/2.ogg", "2.ogg", "audio/ogg", "m2", 20},
		{"file", "https://x/3.bin", "3.bin", "application/octet-stream", "m3", 30},
	} {
		f.exec(t, `INSERT INTO attachment_records (message_id, event_id, type, url, name, mime_type, size, media_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			1, "ev-multi", att.typ, att.url, att.name, att.mime, att.size, att.media)
	}
	for _, backend := range []string{"jsonl", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "messages")
			if out, errOut, err := runImportCLI(t, msglogImportCLIArgs(f, dir, backend)...); err != nil {
				t.Fatalf("import: %v (stderr=%s stdout=%s)", err, errOut, out)
			}
			records := readStoredMsglogRecords(t, backend, dir)
			if len(records) != 1 || records[0].Text != longText || len(records[0].Attachments) != 3 {
				t.Fatalf("records = %+v (len=%d attachments=%d)", records, len(records), len(records[0].Attachments))
			}
			wantMedia := []string{"m1", "m2", "m3"}
			for i, want := range wantMedia {
				if records[0].Attachments[i].MediaID != want {
					t.Fatalf("attachment %d media_id = %q, want %q", i, records[0].Attachments[i].MediaID, want)
				}
			}
		})
	}
}

func TestImporterMessagelogSupportsMessageAttachmentsAndMimeColumn(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	f := newV1MsglogFixture(t, "message_attachments", false)
	f.exec(t, `INSERT INTO message_records (id, timestamp, event_id, kind, chat_id, user_id, content) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		1, base.UnixNano(), "ev-ma", "GROUP_MESSAGE", "g", "u", "with attachment")
	f.exec(t, `INSERT INTO message_attachments (message_id, event_id, type, url, name, mime, size, media_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		1, "ev-ma", "audio", "https://x/a.ogg", "a.ogg", "audio/ogg", 321, "media-a")
	dir := filepath.Join(t.TempDir(), "messages")
	stdout, stderr, err := runImportCLI(t, msglogImportCLIArgs(f, dir, "jsonl")...)
	if err != nil {
		t.Fatalf("import message_attachments: %v (stderr=%s stdout=%s)", err, stderr, stdout)
	}
	if !strings.Contains(stdout, "note: v1 attachment metadata mapped=1") {
		t.Fatalf("output missing attachment note:\n%s", stdout)
	}
	records := readStoredMsglogRecords(t, "jsonl", dir)
	if len(records) != 1 || len(records[0].Attachments) != 1 {
		t.Fatalf("records = %+v", records)
	}
	want := storedMsglogAttachment{Type: "audio", URL: "https://x/a.ogg", MIME: "audio/ogg", Name: "a.ogg", Size: 321, MediaID: "media-a"}
	if records[0].Attachments[0] != want {
		t.Fatalf("attachment = %+v, want %+v", records[0].Attachments[0], want)
	}
}

func TestImporterMessagelogMalformedRowsReportedAndValidRowsImported(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for _, backend := range []string{"jsonl", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			f := newV1MsglogFixture(t, "attachment_records", true)
			f.exec(t, `INSERT INTO message_records (id, timestamp, event_id, kind, chat_id, user_id, content) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				1, base.UnixNano(), "good-row", "GROUP_MESSAGE", "g", "u", "valid")
			f.exec(t, `INSERT INTO message_records (id, timestamp, event_id, kind, chat_id, user_id, content) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				2, "not-a-timestamp", "bad-row", "GROUP_MESSAGE", "g", "u", "invalid timestamp")
			dir := filepath.Join(t.TempDir(), "messages")
			stdout, stderr, err := runImportCLI(t, msglogImportCLIArgs(f, dir, backend)...)
			if err == nil || !strings.Contains(err.Error(), "messagelog=1") {
				t.Fatalf("import error = %v, want messagelog=1 (stderr=%s stdout=%s)", err, stderr, stdout)
			}
			for _, want := range []string{
				"type=messagelog total=2 mapped=1 unmapped=1 skipped=0",
				"unmapped: row id=2: malformed timestamp",
				"messagelog=1",
			} {
				if !strings.Contains(stdout, want) {
					t.Fatalf("output missing %q:\n%s", want, stdout)
				}
			}
			records := readStoredMsglogRecords(t, backend, dir)
			if len(records) != 1 || records[0].EventID != "good-row" || records[0].Text != "valid" {
				t.Fatalf("valid row not imported: %+v", records)
			}
		})
	}
}

func TestImporterMessagelogCorruptOrMissingInputLeavesTargetUntouched(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	newArgs := func(dbPath, dir, backend string) []string {
		return []string{
			"-account", "t/p/a", "-types", "messagelog",
			"-msglog-db", dbPath, "-msglog-dir", dir, "-msglog-backend", backend,
		}
	}
	// 显式指定缺失源库：可操作错误且不创建目标目录。
	missingTarget := filepath.Join(t.TempDir(), "missing-target")
	missingDB := filepath.Join(t.TempDir(), "missing.db")
	_, _, err := runImportCLI(t, newArgs(missingDB, missingTarget, "jsonl")...)
	if err == nil || !strings.Contains(err.Error(), "does not exist") || !strings.Contains(err.Error(), "-msglog-db") {
		t.Fatalf("missing source error = %v", err)
	}
	if _, statErr := os.Stat(missingTarget); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("missing source created target dir: %v", statErr)
	}

	// 损坏的 v1 SQLite：报错且不创建目标。
	corruptDB := filepath.Join(t.TempDir(), "corrupt.db")
	if err := os.WriteFile(corruptDB, []byte("definitely not sqlite"), 0o600); err != nil {
		t.Fatalf("write corrupt db: %v", err)
	}
	corruptTarget := filepath.Join(t.TempDir(), "corrupt-target")
	_, _, err = runImportCLI(t, newArgs(corruptDB, corruptTarget, "sqlite")...)
	if err == nil || !strings.Contains(err.Error(), "v1 messagelog db") {
		t.Fatalf("corrupt source error = %v", err)
	}
	if _, statErr := os.Stat(corruptTarget); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("corrupt source created target dir: %v", statErr)
	}

	f := seedRichV1MsglogFixture(t, base)
	// 未知后端在写入前失败。
	bogusTarget := filepath.Join(t.TempDir(), "bogus-target")
	_, _, err = runImportCLI(t, msglogImportCLIArgs(f, bogusTarget, "bogus")...)
	if err == nil || !strings.Contains(err.Error(), "unsupported msglog backend") {
		t.Fatalf("bogus backend error = %v", err)
	}
	if _, statErr := os.Stat(bogusTarget); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("bogus backend created target dir: %v", statErr)
	}

	// 目标路径是普通文件时返回可操作错误。
	fileTarget := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(fileTarget, []byte("keep"), 0o600); err != nil {
		t.Fatalf("write target file: %v", err)
	}
	_, _, err = runImportCLI(t, msglogImportCLIArgs(f, fileTarget, "jsonl")...)
	if err == nil || !strings.Contains(err.Error(), "open v2 messagelog target") {
		t.Fatalf("file target error = %v", err)
	}
	if raw, readErr := os.ReadFile(fileTarget); readErr != nil || string(raw) != "keep" {
		t.Fatalf("file target modified: %q %v", raw, readErr)
	}
}

// TestImporterMessagelogSQLiteBatchFailureRollsBackAndRerun 覆盖 #453 系统/故障：
// 真实 SQLite 后端批内写入失败时整批回滚、既有记录保持完整，修复后重跑成功。
func TestImporterMessagelogSQLiteBatchFailureRollsBackAndRerun(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	dir := filepath.Join(t.TempDir(), "messages")
	// 先用导入器初始化目标并写入既有记录，模拟目标中已有在线归档。
	imp, err := messagelog.OpenImporter(messagelog.ImportOptions{Dir: dir, Backend: "sqlite"})
	if err != nil {
		t.Fatalf("OpenImporter: %v", err)
	}
	if _, err := imp.ImportBatch(context.Background(), []messagelog.ImportRecord{{
		Time: base.Add(-time.Hour), EventID: "prior", NativeID: "native-prior",
		ChatID: "g-prior", UserID: "u", Kind: "group_message", Direction: "in", Text: "prior record",
		Attachments: []messagelog.ImportAttachment{{Type: "image", Name: "prior.png", Size: 1}},
	}}); err != nil {
		t.Fatalf("seed prior record: %v", err)
	}
	if err := imp.Close(); err != nil {
		t.Fatalf("close importer: %v", err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "messages.db"))
	if err != nil {
		t.Fatalf("open target db: %v", err)
	}
	if _, err := db.Exec(`
CREATE TRIGGER fail_import_bad BEFORE INSERT ON messages
WHEN NEW.event_id = 'ev-bad'
BEGIN SELECT RAISE(ABORT, 'injected write failure'); END;`); err != nil {
		_ = db.Close()
		t.Fatalf("create failure trigger: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close target db: %v", err)
	}

	f := newV1MsglogFixture(t, "attachment_records", true)
	f.exec(t, `INSERT INTO message_records (id, timestamp, event_id, kind, chat_id, user_id, content) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		1, base.UnixNano(), "ev-good", "GROUP_MESSAGE", "g", "u", "good in failed batch")
	f.exec(t, `INSERT INTO message_records (id, timestamp, event_id, kind, chat_id, user_id, content) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		2, base.Add(time.Second).UnixNano(), "ev-bad", "GROUP_MESSAGE", "g", "u", "triggered failure")
	f.exec(t, `INSERT INTO attachment_records (message_id, event_id, type, url, name, mime_type, size, media_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		1, "ev-good", "image", "https://x/g.png", "g.png", "image/png", 9, "media-g")

	stdout, stderr, err := runImportCLI(t, msglogImportCLIArgs(f, dir, "sqlite")...)
	if err == nil || !strings.Contains(err.Error(), "injected write failure") {
		t.Fatalf("failed import error = %v (stderr=%s stdout=%s)", err, stderr, stdout)
	}
	records := readStoredMsglogRecords(t, "sqlite", dir)
	if len(records) != 1 || records[0].EventID != "prior" || len(records[0].Attachments) != 1 {
		t.Fatalf("failed batch left partial records / damaged prior: %+v", records)
	}
	db, err = sql.Open("sqlite", filepath.Join(dir, "messages.db"))
	if err != nil {
		t.Fatalf("reopen target db: %v", err)
	}
	if _, err := db.Exec(`DROP TRIGGER fail_import_bad`); err != nil {
		_ = db.Close()
		t.Fatalf("drop trigger: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close target db: %v", err)
	}

	stdout, stderr, err = runImportCLI(t, msglogImportCLIArgs(f, dir, "sqlite")...)
	if err != nil {
		t.Fatalf("rerun after failure: %v (stderr=%s stdout=%s)", err, stderr, stdout)
	}
	records = readStoredMsglogRecords(t, "sqlite", dir)
	ids := make([]string, 0, len(records))
	for _, rec := range records {
		ids = append(ids, rec.EventID)
	}
	if !reflect.DeepEqual(ids, []string{"prior", "ev-good", "ev-bad"}) {
		t.Fatalf("records after rerun = %v, want [prior ev-good ev-bad]", ids)
	}
}

// TestImporterMessagelogCancellationAndStreamingBatches 覆盖 #453 取消/恢复/
// 流式分批：批大小 2 触发行程分批；批 1 后取消只保留已提交批，重跑补全且不重复。
func TestImporterMessagelogCancellationAndStreamingBatches(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	seed := func(t *testing.T) *v1MsglogFixture {
		t.Helper()
		f := newV1MsglogFixture(t, "attachment_records", true)
		for i := 1; i <= 5; i++ {
			f.exec(t, `INSERT INTO message_records (id, timestamp, event_id, kind, chat_id, user_id, content) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				i, base.Add(time.Duration(i)*time.Second).UnixNano(), fmt.Sprintf("ev-%d", i),
				"GROUP_MESSAGE", "g", "u", fmt.Sprintf("row %d", i))
		}
		return f
	}
	for _, backend := range []string{"jsonl", "sqlite"} {
		t.Run(backend+"/streaming-batches", func(t *testing.T) {
			f := seed(t)
			dir := filepath.Join(t.TempDir(), "messages")
			batches := 0
			report, imported, err := importV1Messagelog(context.Background(), msglogImportOptions{
				sourcePath: f.path, targetDir: dir, targetBackend: backend, batchSize: 2,
				onBatch: func(int) error { batches++; return nil },
			})
			if err != nil {
				t.Fatalf("import: %v", err)
			}
			if imported != 5 || report.Mapped != 5 || batches != 3 {
				t.Fatalf("imported=%d mapped=%d batches=%d, want 5/5/3", imported, report.Mapped, batches)
			}
			if records := readStoredMsglogRecords(t, backend, dir); len(records) != 5 {
				t.Fatalf("stored records = %d, want 5", len(records))
			}
		})
		t.Run(backend+"/cancel-after-batch-then-rerun", func(t *testing.T) {
			f := seed(t)
			dir := filepath.Join(t.TempDir(), "messages")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			report, imported, err := importV1Messagelog(ctx, msglogImportOptions{
				sourcePath: f.path, targetDir: dir, targetBackend: backend, batchSize: 1,
				onBatch: func(index int) error {
					if index == 0 {
						cancel()
					}
					return nil
				},
			})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled import error = %v, want context.Canceled", err)
			}
			if imported != 1 || report.Mapped != 1 {
				t.Fatalf("after cancel imported=%d mapped=%d, want 1/1", imported, report.Mapped)
			}
			records := readStoredMsglogRecords(t, backend, dir)
			if len(records) != 1 || records[0].EventID != "ev-1" {
				t.Fatalf("records after cancel = %+v, want only ev-1", records)
			}
			report, imported, err = importV1Messagelog(context.Background(), msglogImportOptions{
				sourcePath: f.path, targetDir: dir, targetBackend: backend, batchSize: 2,
			})
			if err != nil {
				t.Fatalf("rerun after cancel: %v", err)
			}
			if imported != 4 || report.Skipped != 1 || report.Mapped != 4 {
				t.Fatalf("rerun report imported=%d mapped=%d skipped=%d, want 4/4/1", imported, report.Mapped, report.Skipped)
			}
			records = readStoredMsglogRecords(t, backend, dir)
			if len(records) != 5 {
				t.Fatalf("records after rerun = %d, want 5", len(records))
			}
			seen := map[string]bool{}
			for _, rec := range records {
				if seen[rec.EventID] {
					t.Fatalf("duplicate event id after rerun: %s", rec.EventID)
				}
				seen[rec.EventID] = true
			}
		})
	}

	t.Run("canceled context before import creates nothing", func(t *testing.T) {
		f := seed(t)
		dir := filepath.Join(t.TempDir(), "messages")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, _, err := importV1Messagelog(ctx, msglogImportOptions{
			sourcePath: f.path, targetDir: dir, targetBackend: "jsonl",
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-canceled import error = %v, want context.Canceled", err)
		}
		if _, statErr := os.Stat(dir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("pre-canceled import created target dir: %v", statErr)
		}
	})
}

func TestImporterMessagelogReadOnlySourceUnmodified(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	srcDir := t.TempDir()
	f := newV1MsglogFixtureAt(t, filepath.Join(srcDir, "messagelog.db"), "attachment_records", true)
	f.exec(t, `INSERT INTO message_records (id, timestamp, event_id, kind, chat_id, user_id, content) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		1, base.UnixNano(), "ev-ro", "GROUP_MESSAGE", "g", "u", "read only")
	f.exec(t, `INSERT INTO attachment_records (message_id, event_id, type, url, name, mime_type, size, media_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		1, "ev-ro", "image", "https://x/ro.png", "ro.png", "image/png", 5, "media-ro")
	before := fingerprintLegacyDir(t, srcDir)
	dir := filepath.Join(t.TempDir(), "messages")
	if stdout, stderr, err := runImportCLI(t, msglogImportCLIArgs(f, dir, "jsonl")...); err != nil {
		t.Fatalf("import: %v (stderr=%s stdout=%s)", err, stderr, stdout)
	}
	after := fingerprintLegacyDir(t, srcDir)
	if !maps.Equal(before, after) {
		t.Fatalf("read-only import modified v1 data:\nbefore=%v\nafter=%v", before, after)
	}
	for name := range after {
		if strings.HasSuffix(name, "-wal") || strings.HasSuffix(name, "-shm") || strings.HasSuffix(name, "-journal") {
			t.Fatalf("read-only import created SQLite sidecar %s", name)
		}
	}
}

func TestImporterMessagelogCLIContextCancellation(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	f := seedRichV1MsglogFixture(t, base)
	dir := filepath.Join(t.TempDir(), "messages")
	stateDir := filepath.Join(t.TempDir(), "state")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var stdout, stderr bytes.Buffer
	err := runWithContext(ctx, append(msglogImportCLIArgs(f, dir, "jsonl"), "-state-dir", stateDir), &stdout, &stderr)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled CLI error = %v, want context.Canceled (stderr=%s)", err, stderr.String())
	}
	if _, statErr := os.Stat(dir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("canceled CLI created target dir: %v", statErr)
	}
	if _, statErr := os.Stat(stateDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("canceled CLI created state dir: %v", statErr)
	}
}

// TestImporterMessagelogAllTypesCompatibility 覆盖 #453 兼容性：-types=all
// 同时导入既有 state 数据与 messagelog，既有类型行为不变。
func TestImporterMessagelogAllTypesCompatibility(t *testing.T) {
	f := newLegacyFixture(t)
	msglog := seedRichV1MsglogFixture(t, time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	dir := filepath.Join(t.TempDir(), "messages")
	stdout, stderr, err := runImportCLI(t, f.args("-msglog-db", msglog.path, "-msglog-dir", dir, "-msglog-backend", "jsonl")...)
	if err != nil {
		t.Fatalf("all-types import: %v (stderr=%s stdout=%s)", err, stderr, stdout)
	}
	for _, want := range []string{
		"types=permission,acl,welcome,customcommands,autoresponder,messagelog",
		"type=welcome total=2 mapped=2 unmapped=0 skipped=0",
		"type=messagelog total=3 mapped=3 unmapped=0 skipped=0",
		"permissions=1",
		"messagelog=3",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("all-types output missing %q:\n%s", want, stdout)
		}
	}
	state := readStateSnapshot(t, f.stateDir, "permission", "acl", typeWelcome, typeCustomCommands, typeAutoresponder)
	if len(state) == 0 || state[permissionNamespace+"/user:u1"] == "" || state[typeWelcome+"/global:welcome"] == "" {
		t.Fatalf("all-types state import missing: %v", state)
	}
	if records := readStoredMsglogRecords(t, "jsonl", dir); len(records) != 3 {
		t.Fatalf("all-types messagelog records = %d, want 3", len(records))
	}
}

func TestImporterMessagelogEmptyTables(t *testing.T) {
	for _, backend := range []string{"jsonl", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			f := newV1MsglogFixture(t, "attachment_records", true)
			dir := filepath.Join(t.TempDir(), "messages")
			stdout, stderr, err := runImportCLI(t, msglogImportCLIArgs(f, dir, backend)...)
			if err != nil {
				t.Fatalf("empty import: %v (stderr=%s stdout=%s)", err, stderr, stdout)
			}
			if !strings.Contains(stdout, "type=messagelog total=0 mapped=0 unmapped=0 skipped=0") ||
				!strings.Contains(stdout, "messagelog=0") {
				t.Fatalf("empty import output:\n%s", stdout)
			}
		})
	}
}

func TestImporterMessagelogMultiAccountIsolation(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	root := t.TempDir()
	t.Chdir(root)
	makeFixture := func(eventID, text string) *v1MsglogFixture {
		path := filepath.Join(t.TempDir(), "messagelog.db")
		f := newV1MsglogFixtureAt(t, path, "attachment_records", true)
		f.exec(t, `INSERT INTO message_records (id, timestamp, event_id, kind, chat_id, user_id, content) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			1, base.UnixNano(), eventID, "GROUP_MESSAGE", "g", "u", text)
		return f
	}
	fA := makeFixture("ev-a", "account A only")
	fB := makeFixture("ev-b", "account B only")
	if out, errOut, err := runImportCLI(t, "-account", "t/p/a", "-types", "messagelog", "-msglog-db", fA.path); err != nil {
		t.Fatalf("import account A: %v (stderr=%s stdout=%s)", err, errOut, out)
	}
	if out, errOut, err := runImportCLI(t, "-account", "t/p/b", "-types", "messagelog", "-msglog-db", fB.path); err != nil {
		t.Fatalf("import account B: %v (stderr=%s stdout=%s)", err, errOut, out)
	}
	dirA := filepath.Join("data", "t", "p", "a", "messages")
	dirB := filepath.Join("data", "t", "p", "b", "messages")
	recordsA := readStoredMsglogRecords(t, "jsonl", dirA)
	recordsB := readStoredMsglogRecords(t, "jsonl", dirB)
	if len(recordsA) != 1 || recordsA[0].EventID != "ev-a" || recordsA[0].Text != "account A only" {
		t.Fatalf("account A records = %+v", recordsA)
	}
	if len(recordsB) != 1 || recordsB[0].EventID != "ev-b" || recordsB[0].Text != "account B only" {
		t.Fatalf("account B records = %+v", recordsB)
	}
	if _, err := os.Stat(filepath.Join("data", "t", "p", "a", "state")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("messagelog-only import created state dir: %v", err)
	}
}

type msglogTestEmitter struct{ texts []string }

func (e *msglogTestEmitter) Emit(_ context.Context, eff effect.Effect) error {
	for _, seg := range eff.Message.Segments {
		e.texts = append(e.texts, seg.Text)
	}
	return nil
}

func (e *msglogTestEmitter) reply() string { return strings.Join(e.texts, "\n") }

func startMsglogTestHost(t *testing.T, dir, backend string) (*engine.Engine, *plugin.Host, func()) {
	t.Helper()
	reg := plugin.NewRegistry()
	if err := reg.Register(permission.New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	if err := reg.Register(messagelog.New); err != nil {
		t.Fatalf("Register messagelog: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: state.NewMemory(),
		Config: map[string]map[string]any{
			"messagelog": {"dir": dir, "backend": backend},
			"permission": {"admins": []any{"u"}},
		},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		if err := h.Stop(context.Background()); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	}
	t.Cleanup(stop)
	return eng, h, stop
}

func processMsglogCommand(t *testing.T, eng *engine.Engine, em *msglogTestEmitter, command string) string {
	t.Helper()
	eventKey := t.Name() + "|" + command
	ev := event.Event{
		ID:       "msglog-test/" + eventKey,
		DedupKey: "msglog-test/d/" + eventKey,
		Kind:     event.KindGroupMessage,
		Seq:      1,
		Tenant:   "t", Platform: "p", Account: "a",
		Chat:     event.Chat{ID: "admin-chat", IsGroup: true},
		Sender:   event.User{ID: "u", GroupRole: event.GroupRoleMember},
		Segments: []event.Segment{{Type: event.SegmentText, Text: command}},
	}
	em.texts = nil
	if err := eng.Process(engine.WithEmitter(context.Background(), em), ev); err != nil {
		t.Fatalf("Process(%q): %v", command, err)
	}
	return em.reply()
}

func seedTodayMsglogFixture(t *testing.T) (*v1MsglogFixture, time.Time) {
	t.Helper()
	now := time.Now().UTC()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	base := dayStart.Add(12 * time.Hour)
	f := newV1MsglogFixture(t, "attachment_records", true)
	f.exec(t, `INSERT INTO message_records (id, timestamp, event_id, kind, platform_message_id, chat_id, user_id, content) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		1, base.UnixNano(), "ev-today-1", "GROUP_MESSAGE", "native-t1", "g-int", "u1", "Hello Integration one")
	f.exec(t, `INSERT INTO message_records (id, timestamp, event_id, kind, platform_message_id, chat_id, user_id, content) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		2, base.Add(time.Minute).UnixNano(), "ev-today-2", "GROUP_MESSAGE", "native-t2", "g-int2", "u2", "second keyword world")
	f.exec(t, `INSERT INTO attachment_records (message_id, event_id, type, url, name, mime_type, size, media_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		1, "ev-today-1", "image", "https://x/a.png", "a.png", "image/png", 123, "media-1")
	f.base = base
	return f, dayStart
}

// TestImporterMessagelogPluginTailQueryStatsAndReopen 覆盖 #453 AC-4 集成：
// CLI 导入后通过 messagelog 插件 /msglog tail/query/stats 可查询，socket 重启
// （重新创建 Host）后数据仍在；JSONL 与 SQLite 两种后端均覆盖。
func TestImporterMessagelogPluginTailQueryStatsAndReopen(t *testing.T) {
	for _, backend := range []string{"jsonl", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			f, dayStart := seedTodayMsglogFixture(t)
			dir := filepath.Join(t.TempDir(), "messages")
			stdout, stderr, err := runImportCLI(t, msglogImportCLIArgs(f, dir, backend)...)
			if err != nil {
				t.Fatalf("import: %v (stderr=%s stdout=%s)", err, stderr, stdout)
			}
			eng, _, stop := startMsglogTestHost(t, dir, backend)
			em := &msglogTestEmitter{}
			if got := processMsglogCommand(t, eng, em, "/msglog tail 10"); !strings.Contains(got, "Hello Integration one") || !strings.Contains(got, "second keyword world") {
				t.Fatalf("tail = %q", got)
			}
			if got := processMsglogCommand(t, eng, em, "/msglog query chat=g-int"); !strings.Contains(got, "Hello Integration one") || strings.Contains(got, "second keyword world") {
				t.Fatalf("query chat = %q", got)
			}
			if got := processMsglogCommand(t, eng, em, "/msglog query user=u2"); !strings.Contains(got, "second keyword world") || strings.Contains(got, "Hello Integration one") {
				t.Fatalf("query user = %q", got)
			}
			if got := processMsglogCommand(t, eng, em, "/msglog query event=ev-today-1"); !strings.Contains(got, "Hello Integration one") ||
				!strings.Contains(got, "native=native-t1") || !strings.Contains(got, "attachments=[image:a.png(image/png) 123B]") {
				t.Fatalf("query event = %q", got)
			}
			if got := processMsglogCommand(t, eng, em, "/msglog query kw=INTEGRATION"); !strings.Contains(got, "Hello Integration one") || strings.Contains(got, "second keyword world") {
				t.Fatalf("query kw = %q", got)
			}
			today := dayStart.Format("2006-01-02")
			tomorrow := dayStart.AddDate(0, 0, 1).Format("2006-01-02")
			if got := processMsglogCommand(t, eng, em, "/msglog query since="+today+" until="+tomorrow+" limit=10"); !strings.Contains(got, "Hello Integration one") || !strings.Contains(got, "second keyword world") {
				t.Fatalf("query time = %q", got)
			}
			stats := processMsglogCommand(t, eng, em, "/msglog stats since="+today+" top=50 words=1")
			// 插件在线运行时会同时归档 /msglog 命令本身；导入记录的会话/用户计数仍应为 1。
			for _, want := range []string{"总计：", "g-int: 1", "g-int2: 1", "u1: 1", "u2: 1", "词频 TOP", "hello: 1"} {
				if !strings.Contains(stats, want) {
					t.Fatalf("stats missing %q:\n%s", want, stats)
				}
			}

			stop()
			eng2, _, stop2 := startMsglogTestHost(t, dir, backend)
			defer stop2()
			em2 := &msglogTestEmitter{}
			if got := processMsglogCommand(t, eng2, em2, "/msglog query event=ev-today-1"); !strings.Contains(got, "Hello Integration one") {
				t.Fatalf("query event after reopen = %q", got)
			}
			if got := processMsglogCommand(t, eng2, em2, "/msglog tail 10"); !strings.Contains(got, "Hello Integration one") || !strings.Contains(got, "second keyword world") {
				t.Fatalf("tail after reopen = %q", got)
			}
			stats2 := processMsglogCommand(t, eng2, em2, "/msglog stats since="+today+" top=5")
			for _, want := range []string{"总计：", "g-int: 1", "g-int2: 1", "u2: 1"} {
				if !strings.Contains(stats2, want) {
					t.Fatalf("stats after reopen missing %q:\n%s", want, stats2)
				}
			}
		})
	}
}

func TestImporterMessagelogPluginRetentionCleanup(t *testing.T) {
	now := time.Now().UTC()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	recent := dayStart.Add(12 * time.Hour)
	old := time.Date(2020, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, backend := range []string{"jsonl", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			f := newV1MsglogFixture(t, "attachment_records", true)
			f.exec(t, `INSERT INTO message_records (id, timestamp, event_id, kind, chat_id, user_id, content) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				1, old.UnixNano(), "old-retention", "GROUP_MESSAGE", "g-old", "u", "old message")
			f.exec(t, `INSERT INTO message_records (id, timestamp, event_id, kind, chat_id, user_id, content) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				2, recent.UnixNano(), "recent-retention", "GROUP_MESSAGE", "g-new", "u", "recent message")
			f.exec(t, `INSERT INTO attachment_records (message_id, event_id, type, url, name, mime_type, size, media_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				1, "old-retention", "image", "https://x/old.png", "old.png", "image/png", 1, "media-old")
			dir := filepath.Join(t.TempDir(), "messages")
			if out, errOut, err := runImportCLI(t, msglogImportCLIArgs(f, dir, backend)...); err != nil {
				t.Fatalf("import: %v (stderr=%s stdout=%s)", err, errOut, out)
			}
			// Host setup 执行一轮 retention 清理：旧导入记录与附件被删除，新记录保留。
			_, _, stop := startMsglogTestHost(t, dir, backend)
			stop()
			records := readStoredMsglogRecords(t, backend, dir)
			if len(records) != 1 || records[0].EventID != "recent-retention" || len(records[0].Attachments) != 0 {
				t.Fatalf("records after retention cleanup = %+v", records)
			}
			if backend == "sqlite" {
				db, err := sql.Open("sqlite", filepath.Join(dir, "messages.db"))
				if err != nil {
					t.Fatalf("open messages.db: %v", err)
				}
				defer func() { _ = db.Close() }()
				var attCount int
				if err := db.QueryRow(`SELECT COUNT(*) FROM attachments`).Scan(&attCount); err != nil {
					t.Fatalf("count attachments: %v", err)
				}
				if attCount != 0 {
					t.Fatalf("old attachment metadata survived retention cleanup: %d", attCount)
				}
			}
		})
	}
}
