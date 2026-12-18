package messagelog

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// 导入后端标识；值域与 plugins.messagelog.backend 保持一致。
const (
	// ImportBackendJSONL 是默认的按日 JSONL 导入目标。
	ImportBackendJSONL = backendJSONL
	// ImportBackendSQLite 是 <dir>/messages.db SQLite 导入目标。
	ImportBackendSQLite = backendSQLite
)

// ImportAttachment 是外部导入器写入 v2 messagelog 的附件元数据（#453）。
//
// 字段与 [attachment] 的 JSON/SQLite 列一致，只保存元数据，不下载二进制。
type ImportAttachment struct {
	Type    string `json:"type"`
	URL     string `json:"url,omitempty"`
	MIME    string `json:"mime,omitempty"`
	Name    string `json:"name,omitempty"`
	Size    int64  `json:"size,omitempty"`
	MediaID string `json:"media_id,omitempty"`
}

// ImportRecord 是外部导入器写入 v2 messagelog 的单条记录（#453）。
//
// JSON 字段与 JSONL 后端的落盘记录一致；Time 会归一化为 UTC，EventID 必填，
// 并作为导入幂等键。Direction 为空时按 "in" 处理（v1 导入的出站记录可写 "out"）。
type ImportRecord struct {
	Time        time.Time          `json:"time"`
	EventID     string             `json:"event_id"`
	NativeID    string             `json:"native_id,omitempty"`
	ChatID      string             `json:"chat_id"`
	UserID      string             `json:"user_id"`
	Kind        string             `json:"kind"`
	Direction   string             `json:"direction,omitempty"`
	Text        string             `json:"text,omitempty"`
	Attachments []ImportAttachment `json:"attachments,omitempty"`
}

// ImportOptions 配置 v2 messagelog 导入目标。
//
// Dir 语义与 plugins.messagelog.dir 相同：jsonl 写入 <Dir>/YYYY-MM-DD.jsonl，
// sqlite 打开 <Dir>/messages.db。
type ImportOptions struct {
	Dir     string
	Backend string // jsonl（默认）| sqlite
}

// ImportBatchResult 汇总一次 ImportBatch 的结果。
type ImportBatchResult struct {
	// Inserted 是新写入的记录数（含附件元数据）。
	Inserted int
	// Skipped 是因 event_id 已存在或批内重复而跳过的记录数。
	Skipped int
}

// Importer 把导入记录以原子批次写入现有 v2 JSONL/SQLite messagelog 布局（#453）。
//
// 导入器离线运行：不做保留清理、不下载附件、不修改 v2 记录 schema。
// 每批写入具有原子性（失败/取消不留下半批记录），重复导入按 event_id 幂等。
type Importer struct {
	backend string
	jsonl   *jsonlStore
	sqlite  *sqliteStore

	// 测试钩子：每条记录写入前调用；返回错误或取消 ctx 可模拟失败/取消。
	beforeRecord func() error
	// 测试钩子：JSONL 日文件原子替换；nil 使用 os.Rename。
	renameFile func(oldpath, newpath string) error
}

// OpenImporter 打开或初始化 v2 messagelog 导入目标。
//
// jsonl 会创建目标目录；sqlite 会创建目标目录与 messages.db 表结构。
// dry-run 调用方不得调用本函数（保证不产生任何目标侧写入）。
func OpenImporter(opts ImportOptions) (*Importer, error) {
	if strings.TrimSpace(opts.Dir) == "" {
		return nil, errors.New("messagelog: import dir is required")
	}
	backend := strings.ToLower(strings.TrimSpace(opts.Backend))
	if backend == "" {
		backend = backendJSONL
	}
	switch backend {
	case backendJSONL:
		store, err := newJSONLStore(opts.Dir, defaultRetentionDays, time.Now)
		if err != nil {
			return nil, err
		}
		return &Importer{backend: backend, jsonl: store}, nil
	case backendSQLite:
		store, err := newSQLiteStore(filepath.Join(opts.Dir, "messages.db"), defaultRetentionDays, time.Now)
		if err != nil {
			return nil, err
		}
		return &Importer{backend: backend, sqlite: store}, nil
	default:
		return nil, fmt.Errorf("messagelog: unknown import backend %q (want jsonl|sqlite)", opts.Backend)
	}
}

// Close 释放底层存储句柄。
func (imp *Importer) Close() error {
	if imp == nil {
		return nil
	}
	if imp.jsonl != nil {
		return imp.jsonl.Close()
	}
	if imp.sqlite != nil {
		return imp.sqlite.Close()
	}
	return nil
}

// ImportBatch 校验并把一组记录以原子批次写入目标后端。
//
// JSONL 后端按 UTC 日期分组，每个日文件通过同目录临时文件 + rename 原子替换；
// SQLite 后端在同一事务内插入消息与附件。批内/已存在的 event_id 会被跳过；
// 任一记录校验、写入失败或 context 取消时，当前批次不提交且返回错误。
func (imp *Importer) ImportBatch(ctx context.Context, records []ImportRecord) (ImportBatchResult, error) {
	if imp == nil {
		return ImportBatchResult{}, errors.New("messagelog: importer is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ImportBatchResult{}, err
	}
	if len(records) == 0 {
		return ImportBatchResult{}, nil
	}
	converted := make([]record, 0, len(records))
	for _, item := range records {
		rec, err := item.toRecord()
		if err != nil {
			return ImportBatchResult{}, err
		}
		converted = append(converted, rec)
	}
	switch imp.backend {
	case backendSQLite:
		return imp.importSQLiteBatch(ctx, converted)
	case backendJSONL:
		return imp.importJSONLBatch(ctx, converted)
	default:
		return ImportBatchResult{}, fmt.Errorf("messagelog: unsupported importer backend %q", imp.backend)
	}
}

func (in ImportRecord) toRecord() (record, error) {
	if strings.TrimSpace(in.EventID) == "" {
		return record{}, errors.New("messagelog: import record event_id is required")
	}
	if in.Time.IsZero() {
		return record{}, fmt.Errorf("messagelog: import record %q time is required", in.EventID)
	}
	direction := strings.TrimSpace(in.Direction)
	if direction == "" {
		direction = directionIn
	}
	rec := record{
		Time:      in.Time.UTC(),
		EventID:   in.EventID,
		NativeID:  in.NativeID,
		ChatID:    in.ChatID,
		UserID:    in.UserID,
		Kind:      in.Kind,
		Direction: direction,
		Text:      in.Text,
	}
	if len(in.Attachments) > 0 {
		rec.Attachments = make([]attachment, len(in.Attachments))
		for i, att := range in.Attachments {
			rec.Attachments[i] = attachment(att)
		}
	}
	return redactRecord(rec), nil
}

func (imp *Importer) importSQLiteBatch(ctx context.Context, recs []record) (ImportBatchResult, error) {
	tx, err := imp.sqlite.db.BeginTx(ctx, nil)
	if err != nil {
		return ImportBatchResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var result ImportBatchResult
	for _, rec := range recs {
		if err := ctx.Err(); err != nil {
			return ImportBatchResult{}, err
		}
		if imp.beforeRecord != nil {
			if err := imp.beforeRecord(); err != nil {
				return ImportBatchResult{}, err
			}
			if err := ctx.Err(); err != nil {
				return ImportBatchResult{}, err
			}
		}
		args := []any{
			rec.Time.UTC().UnixNano(), rec.EventID, rec.NativeID, rec.ChatID,
			rec.UserID, rec.Kind, rec.Direction, rec.Text,
		}
		res, err := tx.ExecContext(ctx, sqliteInsertMessage, args...)
		if err != nil {
			return ImportBatchResult{}, err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return ImportBatchResult{}, err
		}
		if affected == 0 {
			result.Skipped++
			continue
		}
		messageID, err := res.LastInsertId()
		if err != nil {
			return ImportBatchResult{}, err
		}
		for _, att := range rec.Attachments {
			if _, err := tx.ExecContext(ctx, sqliteInsertAttachment,
				messageID, rec.EventID, att.Type, att.URL, att.MIME, att.Name, att.Size, att.MediaID); err != nil {
				return ImportBatchResult{}, err
			}
		}
		result.Inserted++
	}
	if err := ctx.Err(); err != nil {
		return ImportBatchResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return ImportBatchResult{}, err
	}
	return result, nil
}

func (imp *Importer) importJSONLBatch(ctx context.Context, recs []record) (ImportBatchResult, error) {
	// JSONL 查询依赖日文件内的记录顺序；稳定按时间排序，同一时间保持调用方顺序。
	sort.SliceStable(recs, func(i, j int) bool {
		return recs[i].Time.Before(recs[j].Time)
	})
	var total ImportBatchResult
	for start := 0; start < len(recs); {
		day := recs[start].Time.UTC().Format(dayFormat)
		end := start + 1
		for end < len(recs) && recs[end].Time.UTC().Format(dayFormat) == day {
			end++
		}
		res, err := imp.importJSONLDay(ctx, day, recs[start:end])
		if err != nil {
			return total, err
		}
		total.Inserted += res.Inserted
		total.Skipped += res.Skipped
		start = end
	}
	return total, nil
}

type jsonlImportLine struct {
	raw   []byte
	rec   record
	valid bool
}

func (imp *Importer) importJSONLDay(ctx context.Context, day string, recs []record) (ImportBatchResult, error) {
	if err := ctx.Err(); err != nil {
		return ImportBatchResult{}, err
	}
	path := filepath.Join(imp.jsonl.dir, day+".jsonl")
	existingIDs := make(map[string]bool)
	entries := make([]jsonlImportLine, 0, len(recs))
	if err := readJSONLImportLines(ctx, path, &entries, existingIDs); err != nil {
		return ImportBatchResult{}, err
	}

	var result ImportBatchResult
	for i := range recs {
		if err := ctx.Err(); err != nil {
			return ImportBatchResult{}, err
		}
		if imp.beforeRecord != nil {
			if err := imp.beforeRecord(); err != nil {
				return ImportBatchResult{}, err
			}
			if err := ctx.Err(); err != nil {
				return ImportBatchResult{}, err
			}
		}
		rec := recs[i]
		if existingIDs[rec.EventID] {
			result.Skipped++
			continue
		}
		raw, err := jsonx.Marshal(rec)
		if err != nil {
			return ImportBatchResult{}, err
		}
		existingIDs[rec.EventID] = true
		entries = append(entries, jsonlImportLine{raw: raw, rec: rec, valid: true})
		result.Inserted++
	}
	if result.Inserted == 0 {
		return result, nil
	}
	if err := ctx.Err(); err != nil {
		return ImportBatchResult{}, err
	}

	valid := make([]jsonlImportLine, 0, len(entries))
	invalid := make([]jsonlImportLine, 0, len(entries))
	for _, entry := range entries {
		if entry.valid {
			valid = append(valid, entry)
		} else {
			invalid = append(invalid, entry)
		}
	}
	sort.SliceStable(valid, func(i, j int) bool {
		return valid[i].rec.Time.Before(valid[j].rec.Time)
	})
	ordered := append(valid, invalid...)

	tmp, err := os.CreateTemp(imp.jsonl.dir, ".import-"+day+"-*.tmp")
	if err != nil {
		return ImportBatchResult{}, err
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	writer := bufio.NewWriterSize(tmp, 64*1024)
	for _, entry := range ordered {
		if err := ctx.Err(); err != nil {
			return ImportBatchResult{}, err
		}
		if _, err := writer.Write(entry.raw); err != nil {
			return ImportBatchResult{}, err
		}
		if err := writer.WriteByte('\n'); err != nil {
			return ImportBatchResult{}, err
		}
	}
	if err := writer.Flush(); err != nil {
		return ImportBatchResult{}, err
	}
	if err := tmp.Sync(); err != nil {
		return ImportBatchResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return ImportBatchResult{}, err
	}
	if err := tmp.Close(); err != nil {
		return ImportBatchResult{}, err
	}
	rename := imp.renameFile
	if rename == nil {
		rename = os.Rename
	}
	if err := rename(tmpName, path); err != nil {
		return ImportBatchResult{}, err
	}
	committed = true
	return result, nil
}

func readJSONLImportLines(ctx context.Context, path string, entries *[]jsonlImportLine, existingIDs map[string]bool) error {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	reader := bufio.NewReaderSize(f, 64*1024)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, readErr := reader.ReadBytes('\n')
		raw := bytes.TrimSuffix(line, []byte{'\n'})
		if len(bytes.TrimSpace(raw)) > 0 {
			var rec record
			if err := jsonx.Unmarshal(bytes.TrimSpace(raw), &rec); err == nil {
				if rec.EventID != "" {
					existingIDs[rec.EventID] = true
				}
				*entries = append(*entries, jsonlImportLine{
					raw:   append([]byte(nil), raw...),
					rec:   rec,
					valid: true,
				})
			} else {
				*entries = append(*entries, jsonlImportLine{
					raw:   append([]byte(nil), raw...),
					valid: false,
				})
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
	}
}
