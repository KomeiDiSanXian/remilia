package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/messagelog"
)

const (
	typeMessagelog          = "messagelog"
	msglogImportBatchSize   = 200
	msglogDayFormat         = "2006-01-02"
	msglogSampleRowIDLimit  = 5
	msglogReadOnlyDSNQuery  = "?mode=ro&immutable=1"
	msglogNoSourceNoteLabel = "note: 未找到 v1 messagelog 数据库"
)

// msglogImportOptions 是 v1 messagelog 导入参数；runWith 与测试共用。
type msglogImportOptions struct {
	sourcePath      string
	targetDir       string
	targetBackend   string
	dryRun          bool
	batchSize       int
	missingSourceOK bool
	// onBatch 是测试钩子：每批成功提交后调用。
	onBatch func(batchIndex int) error
}

// msglogFieldStats 汇总 v1-only 字段的出现次数与样例行号（报告有界输出）。
type msglogFieldStats struct {
	RequestID  msglogFieldCounter
	ReplyChain msglogFieldCounter
	Recalled   msglogFieldCounter
	Edited     msglogFieldCounter
	SendStatus msglogFieldCounter
	Provenance msglogFieldCounter
}

type msglogFieldCounter struct {
	Count   int
	Samples []int64
}

func (c *msglogFieldCounter) add(id int64) {
	c.Count++
	if len(c.Samples) < msglogSampleRowIDLimit {
		c.Samples = append(c.Samples, id)
	}
}

func (s *msglogFieldStats) add(id int64, fields v1UnmappableFields) {
	if fields.RequestID {
		s.RequestID.add(id)
	}
	if fields.ReplyChain {
		s.ReplyChain.add(id)
	}
	if fields.Recalled {
		s.Recalled.add(id)
	}
	if fields.Edited {
		s.Edited.add(id)
	}
	if fields.SendStatus {
		s.SendStatus.add(id)
	}
	if fields.Provenance {
		s.Provenance.add(id)
	}
}

// v1MessageRow 是 v1 message_records 一行的可映射字段快照。
type v1MessageRow struct {
	ID                int64
	Timestamp         any
	EventID           string
	ChatID            string
	UserID            string
	Content           string
	Platform          string
	Kind              string
	PlatformMessageID string
	IsOutbound        int64
	RequestID         string
	ReplyToID         string
	ReplyToEventID    string
	ReplyToMessageID  string
	IsRecalled        int64
	RecalledAt        int64
	IsEdited          int64
	EditedAt          int64
	SendStatus        string
	LastError         string
	TriggeredBy       string
	RawType           string
	ChatName          string
	UserName          string
	UserRole          string
	ParentID          string
	CreatedAt         int64
}

// v1UnmappableFields 标记该行携带 v2 record schema 无法表达的 v1 字段。
type v1UnmappableFields struct {
	RequestID  bool
	ReplyChain bool
	Recalled   bool
	Edited     bool
	SendStatus bool
	Provenance bool
}

type convertedV1Message struct {
	Record     messagelog.ImportRecord
	SourceID   int64
	Unmappable v1UnmappableFields
}

// v1AttachmentRow 是 v1 message_attachments / attachment_records 一行的快照。
type v1AttachmentRow struct {
	ID        int64
	MessageID int64
	EventID   string
	Type      string
	URL       string
	Name      string
	MimeType  string
	Size      int64
	MediaID   string
}

// v1MsglogSource 是只读打开的 v1 messagelog SQLite 源。
type v1MsglogSource struct {
	db               *sql.DB
	messageQuery     string
	attachmentTable  string
	attachmentSelect string
	attachmentOrder  string
	attachmentMsgID  bool
	attachmentEvent  bool
	mentionsCount    int
}

func (s *v1MsglogSource) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// importV1Messagelog 读取 v1 messagelog SQLite（只读/immutable）并流式写入
// v2 JSONL/SQLite 后端；返回导入报告与实际新写入记录数。
func importV1Messagelog(ctx context.Context, opts msglogImportOptions) (report *legacyReport, imported int, retErr error) {
	if ctx == nil {
		ctx = context.Background()
	}
	report = &legacyReport{Type: typeMessagelog, Path: opts.sourcePath}
	backend := strings.ToLower(strings.TrimSpace(opts.targetBackend))
	if backend == "" {
		backend = messagelog.ImportBackendJSONL
	}
	if backend != messagelog.ImportBackendJSONL && backend != messagelog.ImportBackendSQLite {
		return report, 0, fmt.Errorf("unsupported msglog backend %q (want jsonl or sqlite)", opts.targetBackend)
	}
	if strings.TrimSpace(opts.targetDir) == "" && !opts.dryRun {
		return report, 0, errors.New("msglog dir is required (set -msglog-dir)")
	}
	if opts.batchSize <= 0 {
		opts.batchSize = msglogImportBatchSize
	}
	if err := ctx.Err(); err != nil {
		return report, 0, err
	}

	source, err := openV1MessagelogSource(opts.sourcePath, opts.missingSourceOK)
	if err != nil {
		return nil, 0, err
	}
	if source == nil {
		report.Lines = append(report.Lines,
			fmt.Sprintf("%s %s，按无数据处理（该插件可能从未使用）", msglogNoSourceNoteLabel, opts.sourcePath))
		return report, 0, nil
	}
	defer func() { _ = source.Close() }()

	var (
		sink         *messagelog.Importer
		fieldStats   msglogFieldStats
		attachments  int
		orphans      int
		existingSkip int
	)
	if !opts.dryRun {
		defer func() {
			if sink != nil {
				if err := sink.Close(); err != nil && retErr == nil {
					retErr = err
				}
			}
		}()
	}
	defer func() {
		appendMsglogNotes(report, opts, backend, fieldStats, attachments, orphans, source.mentionsCount, existingSkip)
	}()

	ensureSink := func() error {
		if sink != nil {
			return nil
		}
		s, err := messagelog.OpenImporter(messagelog.ImportOptions{Dir: opts.targetDir, Backend: backend})
		if err != nil {
			return fmt.Errorf("open v2 messagelog target %s (%s): %w", opts.targetDir, backend, err)
		}
		sink = s
		return nil
	}

	rows, err := source.db.QueryContext(ctx, source.messageQuery)
	if err != nil {
		return report, 0, fmt.Errorf("query v1 message_records: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (
		batch          []messagelog.ImportRecord
		batchSourceIDs []int64
		batchDay       string
		batchSeen      map[string]bool
		batchIndex     int
	)
	flushBatch := func() error {
		if len(batch) == 0 {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		attached, orphan, err := loadV1BatchAttachments(ctx, source, batch, batchSourceIDs)
		if err != nil {
			return fmt.Errorf("load v1 attachments: %w", err)
		}
		attachments += attached
		orphans += orphan
		if opts.dryRun {
			report.Mapped += len(batch)
		} else {
			if err := ensureSink(); err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			res, err := sink.ImportBatch(ctx, batch)
			if err != nil {
				return fmt.Errorf("write v2 messagelog batch: %w", err)
			}
			report.Mapped += res.Inserted
			report.Skipped += res.Skipped
			existingSkip += res.Skipped
			imported += res.Inserted
			if opts.onBatch != nil {
				if err := opts.onBatch(batchIndex); err != nil {
					return err
				}
			}
		}
		batchIndex++
		batch = nil
		batchSourceIDs = nil
		batchDay = ""
		batchSeen = make(map[string]bool)
		return nil
	}

	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return report, imported, err
		}
		row, err := source.scanMessage(rows)
		if err != nil {
			return report, imported, fmt.Errorf("scan v1 message_records: %w", err)
		}
		report.Total++
		conv, err := convertV1MessageRow(row)
		if err != nil {
			report.addUnmapped("row id=%d: %v", row.ID, err)
			continue
		}
		fieldStats.add(conv.SourceID, conv.Unmappable)
		day := conv.Record.Time.UTC().Format(msglogDayFormat)
		if len(batch) > 0 && batchDay != day {
			if err := flushBatch(); err != nil {
				return report, imported, err
			}
		}
		if batchSeen == nil {
			batchSeen = make(map[string]bool)
		}
		if batchSeen[conv.Record.EventID] {
			report.Skipped++
			continue
		}
		batchSeen[conv.Record.EventID] = true
		if batchDay == "" {
			batchDay = day
		}
		batch = append(batch, conv.Record)
		batchSourceIDs = append(batchSourceIDs, conv.SourceID)
		if len(batch) >= opts.batchSize {
			if err := flushBatch(); err != nil {
				return report, imported, err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return report, imported, fmt.Errorf("iterate v1 message_records: %w", err)
	}
	if err := flushBatch(); err != nil {
		return report, imported, err
	}
	return report, imported, nil
}

func appendMsglogNotes(report *legacyReport, opts msglogImportOptions, backend string, stats msglogFieldStats, attachments, orphans, mentions, existingSkip int) {
	if report == nil {
		return
	}
	addCounter := func(field string, c msglogFieldCounter, detail string) {
		if c.Count == 0 {
			return
		}
		samples := make([]string, len(c.Samples))
		for i, id := range c.Samples {
			samples[i] = strconv.FormatInt(id, 10)
		}
		report.Lines = append(report.Lines, fmt.Sprintf(
			"note: unmappable v1 fields: %s=%d (%s; row ids: %s)",
			field, c.Count, detail, strings.Join(samples, ",")))
	}
	addCounter("request_id", stats.RequestID, "request_id; v2 record schema has no request chain field")
	addCounter("reply_chain", stats.ReplyChain, "reply_to_id/reply_to_event_id/reply_to_message_id; v2 record schema has no reply chain")
	addCounter("recalled", stats.Recalled, "is_recalled/recalled_at; v2 record schema has no recalled tombstone; record imported as normal")
	addCounter("edited", stats.Edited, "is_edited/edited_at; v2 record schema has no edit tombstone")
	addCounter("send_status", stats.SendStatus, "send_status/last_error/triggered_by; direction preserved, send status not representable")
	addCounter("provenance", stats.Provenance, "platform/raw_type/chat_name/user_name/user_role/parent_id/created_at; v2 record stores IDs and text only")
	if mentions > 0 {
		report.Lines = append(report.Lines, fmt.Sprintf(
			"note: unmappable v1 fields: mentions=%d (message_mentions table rows; v2 record schema has no mentions field; table not imported)",
			mentions))
	}
	if attachments > 0 {
		report.Lines = append(report.Lines, fmt.Sprintf(
			"note: v1 attachment metadata mapped=%d (metadata only; binary/status fields not imported)",
			attachments))
	}
	if orphans > 0 {
		report.Lines = append(report.Lines, fmt.Sprintf(
			"note: orphan v1 attachment rows skipped=%d (no matching message in batch)", orphans))
	}
	if existingSkip > 0 {
		report.Lines = append(report.Lines, fmt.Sprintf(
			"note: already present in v2 messagelog and skipped=%d (idempotent rerun)", existingSkip))
	}
	if opts.dryRun {
		report.Lines = append(report.Lines, fmt.Sprintf(
			"note: dry-run: planned records=%d attachments=%d backend=%s dir=%s",
			report.Mapped, attachments, backend, opts.targetDir))
	}
}

func convertV1MessageRow(row v1MessageRow) (convertedV1Message, error) {
	ts, err := parseV1Timestamp(row.Timestamp)
	if err != nil {
		return convertedV1Message{}, fmt.Errorf("malformed timestamp: %w", err)
	}
	eventID := row.EventID
	if strings.TrimSpace(eventID) == "" {
		eventID = deriveV1EventID(row, ts)
	}
	direction := "in"
	if row.IsOutbound != 0 {
		direction = "out"
	}
	rec := messagelog.ImportRecord{
		Time:      ts.UTC(),
		EventID:   eventID,
		NativeID:  row.PlatformMessageID,
		ChatID:    row.ChatID,
		UserID:    row.UserID,
		Kind:      strings.ToLower(strings.TrimSpace(row.Kind)),
		Direction: direction,
		Text:      row.Content,
	}
	unmappable := v1UnmappableFields{
		RequestID:  strings.TrimSpace(row.RequestID) != "",
		ReplyChain: row.ReplyToID != "" || row.ReplyToEventID != "" || row.ReplyToMessageID != "",
		Recalled:   row.IsRecalled != 0 || row.RecalledAt != 0,
		Edited:     row.IsEdited != 0 || row.EditedAt != 0,
		SendStatus: strings.TrimSpace(row.SendStatus) != "" || strings.TrimSpace(row.LastError) != "" || strings.TrimSpace(row.TriggeredBy) != "",
		Provenance: strings.TrimSpace(row.Platform) != "" || strings.TrimSpace(row.RawType) != "" ||
			strings.TrimSpace(row.ChatName) != "" || strings.TrimSpace(row.UserName) != "" ||
			strings.TrimSpace(row.UserRole) != "" || strings.TrimSpace(row.ParentID) != "" || row.CreatedAt != 0,
	}
	return convertedV1Message{Record: rec, SourceID: row.ID, Unmappable: unmappable}, nil
}

// parseV1Timestamp 解析 v1 的 UnixNano 整数时间戳；null/非整数/非正数视为 malformed。
func parseV1Timestamp(raw any) (time.Time, error) {
	var nanos int64
	switch v := raw.(type) {
	case int64:
		nanos = v
	case int:
		nanos = int64(v)
	case float64:
		if math.Trunc(v) != v || v > math.MaxInt64 || v < math.MinInt64 {
			return time.Time{}, fmt.Errorf("timestamp %v is not an integer", v)
		}
		nanos = int64(v)
	case []byte:
		text := strings.TrimSpace(string(v))
		parsed, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return time.Time{}, fmt.Errorf("timestamp %q is not a UnixNano integer", text)
		}
		nanos = parsed
	case string:
		text := strings.TrimSpace(v)
		parsed, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return time.Time{}, fmt.Errorf("timestamp %q is not a UnixNano integer", text)
		}
		nanos = parsed
	case nil:
		return time.Time{}, errors.New("timestamp is null")
	default:
		return time.Time{}, fmt.Errorf("unsupported timestamp type %T", raw)
	}
	if nanos <= 0 {
		return time.Time{}, fmt.Errorf("timestamp %d is not positive UnixNano", nanos)
	}
	return time.Unix(0, nanos).UTC(), nil
}

// deriveV1EventID 为缺少 event_id 的 v1 行生成确定性 v2 event_id。
func deriveV1EventID(row v1MessageRow, ts time.Time) string {
	h := sha256.New()
	for _, part := range []string{
		row.Platform,
		row.PlatformMessageID,
		row.ChatID,
		row.UserID,
		strconv.FormatInt(ts.UnixNano(), 10),
		row.Content,
	} {
		_, _ = h.Write([]byte(part))
		_, _ = h.Write([]byte{0})
	}
	sum := h.Sum(nil)
	return "v1-msg-" + hex.EncodeToString(sum[:12])
}

// sqliteFileHasTable 只读/immutable 探测 SQLite 文件是否包含指定表，用于
// -types messagelog 未显式指定 -msglog-db 时兼容单库夹具（表在 -db 中）。
func sqliteFileHasTable(path, table string) bool {
	path = strings.TrimSpace(path)
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() == 0 {
		return false
	}
	escaped := strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23", " ", "%20").Replace(filepath.ToSlash(path))
	db, err := sql.Open("sqlite", "file:"+escaped+msglogReadOnlyDSNQuery)
	if err != nil {
		return false
	}
	defer func() { _ = db.Close() }()
	ok, err := tableExists(db, table)
	return err == nil && ok
}

func openV1MessagelogSource(path string, missingOK bool) (*v1MsglogSource, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("v1 messagelog db path is empty (set -msglog-db)")
	}
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		if missingOK {
			return nil, nil
		}
		return nil, fmt.Errorf("open v1 messagelog db %s: file does not exist; check -msglog-db (importer opens v1 data read-only and never creates a new database)", path)
	}
	if err != nil {
		return nil, fmt.Errorf("open v1 messagelog db %s: %w", path, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("open v1 messagelog db %s: path is a directory, want a SQLite database file", path)
	}
	if info.Size() == 0 {
		return nil, fmt.Errorf("open v1 messagelog db %s: file is empty (0 bytes); check -msglog-db or copy the complete v1 messagelog.db", path)
	}
	escaped := strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23", " ", "%20").Replace(filepath.ToSlash(path))
	db, err := sql.Open("sqlite", "file:"+escaped+msglogReadOnlyDSNQuery)
	if err != nil {
		return nil, fmt.Errorf("open v1 messagelog db %s read-only: %w", path, err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = db.Close()
		}
	}()
	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("open v1 messagelog db %s read-only: %w", path, err)
	}
	var masterCount int
	if err := db.QueryRow("SELECT count(*) FROM sqlite_master").Scan(&masterCount); err != nil {
		return nil, fmt.Errorf("inspect v1 messagelog db %s: %w", path, err)
	}
	hasRecords, err := tableExists(db, "message_records")
	if err != nil {
		return nil, fmt.Errorf("inspect v1 messagelog db %s: %w", path, err)
	}
	if !hasRecords {
		return nil, fmt.Errorf("v1 messagelog db %s contains no message_records table; check -msglog-db", path)
	}
	recordCols, err := tableColumns(db, "message_records")
	if err != nil {
		return nil, fmt.Errorf("inspect v1 messagelog db %s: %w", path, err)
	}
	required := []string{"id", "timestamp", "event_id", "chat_id", "user_id", "content"}
	var missing []string
	for _, col := range required {
		if !recordCols[col] {
			missing = append(missing, col)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("v1 messagelog table message_records is missing required column(s): %s", strings.Join(missing, ", "))
	}
	var recordCount int
	if err := db.QueryRow("SELECT count(*) FROM message_records").Scan(&recordCount); err != nil {
		return nil, fmt.Errorf("inspect v1 messagelog db %s: %w", path, err)
	}

	source := &v1MsglogSource{db: db}
	source.messageQuery = buildV1MessageQuery(recordCols)

	attTable, err := firstExistingTable(db, "message_attachments", "attachment_records")
	if err != nil {
		return nil, fmt.Errorf("inspect v1 messagelog db %s: %w", path, err)
	}
	if attTable != "" {
		if err := configureV1AttachmentSource(source, attTable); err != nil {
			return nil, err
		}
	}

	hasMentions, err := tableExists(db, "message_mentions")
	if err != nil {
		return nil, fmt.Errorf("inspect v1 messagelog db %s: %w", path, err)
	}
	if hasMentions {
		mentionCols, err := tableColumns(db, "message_mentions")
		if err != nil {
			return nil, fmt.Errorf("inspect v1 messagelog db %s: %w", path, err)
		}
		var missingMention []string
		for _, col := range []string{"event_id", "mention_id"} {
			if !mentionCols[col] {
				missingMention = append(missingMention, col)
			}
		}
		if len(missingMention) > 0 {
			return nil, fmt.Errorf("v1 messagelog table message_mentions is missing required column(s): %s", strings.Join(missingMention, ", "))
		}
		if err := db.QueryRow("SELECT count(*) FROM message_mentions").Scan(&source.mentionsCount); err != nil {
			return nil, fmt.Errorf("inspect v1 messagelog db %s: %w", path, err)
		}
	}
	ok = true
	return source, nil
}

func firstExistingTable(db *sql.DB, names ...string) (string, error) {
	for _, name := range names {
		ok, err := tableExists(db, name)
		if err != nil {
			return "", err
		}
		if ok {
			return name, nil
		}
	}
	return "", nil
}

func tableColumns(db *sql.DB, table string) (map[string]bool, error) {
	rows, err := db.Query("SELECT name FROM pragma_table_info(?)", table)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	cols := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return cols, nil
}

func v1ColumnString(cols map[string]bool, name string) string {
	if cols[name] {
		return fmt.Sprintf("CAST(COALESCE(%s, '') AS TEXT)", name)
	}
	return "''"
}

func v1ColumnInt(cols map[string]bool, name string) string {
	if cols[name] {
		return fmt.Sprintf("CAST(COALESCE(%s, 0) AS INTEGER)", name)
	}
	return "0"
}

func v1ColumnRaw(cols map[string]bool, name string) string {
	if cols[name] {
		return name
	}
	return "NULL"
}

func buildV1MessageQuery(cols map[string]bool) string {
	selects := []string{
		v1ColumnInt(cols, "id"),
		v1ColumnRaw(cols, "timestamp"),
		v1ColumnString(cols, "event_id"),
		v1ColumnString(cols, "chat_id"),
		v1ColumnString(cols, "user_id"),
		v1ColumnString(cols, "content"),
		v1ColumnString(cols, "platform"),
		v1ColumnString(cols, "kind"),
		v1ColumnString(cols, "platform_message_id"),
		v1ColumnInt(cols, "is_outbound"),
		v1ColumnString(cols, "request_id"),
		v1ColumnString(cols, "reply_to_id"),
		v1ColumnString(cols, "reply_to_event_id"),
		v1ColumnString(cols, "reply_to_message_id"),
		v1ColumnInt(cols, "is_recalled"),
		v1ColumnInt(cols, "recalled_at"),
		v1ColumnInt(cols, "is_edited"),
		v1ColumnInt(cols, "edited_at"),
		v1ColumnString(cols, "send_status"),
		v1ColumnString(cols, "last_error"),
		v1ColumnString(cols, "triggered_by"),
		v1ColumnString(cols, "raw_type"),
		v1ColumnString(cols, "chat_name"),
		v1ColumnString(cols, "user_name"),
		v1ColumnString(cols, "user_role"),
		v1ColumnString(cols, "parent_id"),
		v1ColumnInt(cols, "created_at"),
	}
	timestampOrder := "CAST(COALESCE(timestamp, 0) AS INTEGER)"
	return "SELECT " + strings.Join(selects, ", ") +
		" FROM message_records ORDER BY " + timestampOrder + " ASC, " + v1ColumnInt(cols, "id") + " ASC"
}

func configureV1AttachmentSource(source *v1MsglogSource, table string) error {
	cols, err := tableColumns(source.db, table)
	if err != nil {
		return fmt.Errorf("inspect v1 messagelog table %s: %w", table, err)
	}
	if !cols["type"] {
		return fmt.Errorf("v1 messagelog table %s is missing required column(s): type", table)
	}
	hasMessageID := cols["message_id"]
	hasEventID := cols["event_id"]
	if !hasMessageID && !hasEventID {
		return fmt.Errorf("v1 messagelog table %s is missing required column(s): message_id or event_id", table)
	}
	mimeExpr := "''"
	for _, name := range []string{"mime_type", "mime", "mimetype"} {
		if cols[name] {
			mimeExpr = v1ColumnString(cols, name)
			break
		}
	}
	idExpr := "rowid"
	if cols["id"] {
		idExpr = "id"
	}
	selects := []string{
		fmt.Sprintf("CAST(COALESCE(%s, 0) AS INTEGER)", idExpr),
		v1ColumnInt(cols, "message_id"),
		v1ColumnString(cols, "event_id"),
		v1ColumnString(cols, "type"),
		v1ColumnString(cols, "url"),
		v1ColumnString(cols, "name"),
		mimeExpr,
		v1ColumnInt(cols, "size"),
		v1ColumnString(cols, "media_id"),
	}
	source.attachmentTable = table
	source.attachmentSelect = strings.Join(selects, ", ")
	source.attachmentMsgID = hasMessageID
	source.attachmentEvent = hasEventID
	source.attachmentOrder = fmt.Sprintf("%s, %s, CAST(COALESCE(%s, 0) AS INTEGER)",
		v1ColumnInt(cols, "message_id"), v1ColumnString(cols, "event_id"), idExpr)
	var count int
	if err := source.db.QueryRow("SELECT count(*) FROM " + table).Scan(&count); err != nil {
		return fmt.Errorf("inspect v1 messagelog table %s: %w", table, err)
	}
	return nil
}

func (s *v1MsglogSource) scanMessage(rows *sql.Rows) (v1MessageRow, error) {
	var row v1MessageRow
	err := rows.Scan(
		&row.ID, &row.Timestamp, &row.EventID, &row.ChatID, &row.UserID, &row.Content,
		&row.Platform, &row.Kind, &row.PlatformMessageID, &row.IsOutbound,
		&row.RequestID, &row.ReplyToID, &row.ReplyToEventID, &row.ReplyToMessageID,
		&row.IsRecalled, &row.RecalledAt, &row.IsEdited, &row.EditedAt,
		&row.SendStatus, &row.LastError, &row.TriggeredBy, &row.RawType,
		&row.ChatName, &row.UserName, &row.UserRole, &row.ParentID, &row.CreatedAt,
	)
	return row, err
}

type v1AttachmentKey struct {
	Type    string
	URL     string
	MIME    string
	Name    string
	Size    int64
	MediaID string
}

func convertV1AttachmentRow(row v1AttachmentRow) messagelog.ImportAttachment {
	return messagelog.ImportAttachment{
		Type:    row.Type,
		URL:     row.URL,
		MIME:    row.MimeType,
		Name:    row.Name,
		Size:    row.Size,
		MediaID: row.MediaID,
	}
}

func loadV1BatchAttachments(ctx context.Context, source *v1MsglogSource, batch []messagelog.ImportRecord, sourceIDs []int64) (int, int, error) {
	if source == nil || source.attachmentTable == "" || len(batch) == 0 {
		return 0, 0, nil
	}
	idToIndex := make(map[int64]int, len(batch))
	eventToIndex := make(map[string]int, len(batch))
	seenIDs := make(map[int64]bool, len(batch))
	seenEvents := make(map[string]bool, len(batch))
	uniqueIDs := make([]any, 0, len(batch))
	uniqueEvents := make([]any, 0, len(batch))
	for i := range batch {
		sid := sourceIDs[i]
		idToIndex[sid] = i
		if !seenIDs[sid] {
			seenIDs[sid] = true
			uniqueIDs = append(uniqueIDs, sid)
		}
		if eventID := batch[i].EventID; eventID != "" {
			if _, exists := eventToIndex[eventID]; !exists {
				eventToIndex[eventID] = i
			}
			if !seenEvents[eventID] {
				seenEvents[eventID] = true
				uniqueEvents = append(uniqueEvents, eventID)
			}
		}
	}
	var (
		where []string
		args  []any
	)
	if source.attachmentMsgID && len(uniqueIDs) > 0 {
		where = append(where, "message_id IN ("+sqlPlaceholders(len(uniqueIDs))+")")
		args = append(args, uniqueIDs...)
	}
	if source.attachmentEvent && len(uniqueEvents) > 0 {
		where = append(where, "event_id IN ("+sqlPlaceholders(len(uniqueEvents))+")")
		args = append(args, uniqueEvents...)
	}
	if len(where) == 0 {
		return 0, 0, nil
	}
	query := "SELECT " + source.attachmentSelect + " FROM " + source.attachmentTable +
		" WHERE " + strings.Join(where, " OR ") + " ORDER BY " + source.attachmentOrder
	rows, err := source.db.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = rows.Close() }()
	seenByRecord := make([]map[v1AttachmentKey]bool, len(batch))
	attached, orphans := 0, 0
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}
		var row v1AttachmentRow
		if err := rows.Scan(&row.ID, &row.MessageID, &row.EventID, &row.Type,
			&row.URL, &row.Name, &row.MimeType, &row.Size, &row.MediaID); err != nil {
			return 0, 0, err
		}
		target := -1
		if row.MessageID != 0 {
			if idx, ok := idToIndex[row.MessageID]; ok {
				target = idx
			}
		}
		if target == -1 && row.EventID != "" {
			if idx, ok := eventToIndex[row.EventID]; ok {
				target = idx
			}
		}
		if target == -1 {
			orphans++
			continue
		}
		att := convertV1AttachmentRow(row)
		key := v1AttachmentKey{
			Type: att.Type, URL: att.URL, MIME: att.MIME,
			Name: att.Name, Size: att.Size, MediaID: att.MediaID,
		}
		if seenByRecord[target] == nil {
			seenByRecord[target] = make(map[v1AttachmentKey]bool)
		}
		if seenByRecord[target][key] {
			continue
		}
		seenByRecord[target][key] = true
		batch[target].Attachments = append(batch[target].Attachments, att)
		attached++
	}
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	return attached, orphans, nil
}

func sqlPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}
