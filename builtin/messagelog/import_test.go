package messagelog

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func importTestRecord(id, text string, at time.Time) ImportRecord {
	return ImportRecord{
		Time:        at,
		EventID:     id,
		NativeID:    "native-" + id,
		ChatID:      "g1",
		UserID:      "u1",
		Kind:        "group_message",
		Direction:   directionIn,
		Text:        text,
		Attachments: []ImportAttachment{{Type: "image", URL: "https://x/" + id + ".png", MIME: "image/png", Name: id + ".png", Size: 123, MediaID: "media-" + id}},
	}
}

func openImportedStore(t *testing.T, backend, dir string, now func() time.Time) historyStore {
	t.Helper()
	switch backend {
	case ImportBackendSQLite:
		st, err := newSQLiteStore(filepath.Join(dir, "messages.db"), 7, now)
		if err != nil {
			t.Fatalf("newSQLiteStore: %v", err)
		}
		return st
	default:
		st, err := newJSONLStore(dir, 7, now)
		if err != nil {
			t.Fatalf("newJSONLStore: %v", err)
		}
		return st
	}
}

// TestImporterWritesBothBackendsAndReopens 覆盖 #453 组件契约：JSONL 与 SQLite
// 导入目标都能保存完整记录/附件元数据，关闭后重新打开 query/tail/stats 结果一致。
func TestImporterWritesBothBackendsAndReopens(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	queryNow := func() time.Time { return base.Add(time.Hour) }
	records := []ImportRecord{
		importTestRecord("imp-1", "imported hello", base),
		{
			Time: base.Add(time.Minute), EventID: "imp-2", NativeID: "native-2",
			ChatID: "g2", UserID: "u2", Kind: "outbound", Direction: "out",
			Text: "outbound reply",
			Attachments: []ImportAttachment{
				{Type: "file", URL: "https://x/report.pdf", MIME: "application/pdf", Name: "report.pdf", Size: 456, MediaID: "media-report"},
			},
		},
	}
	for _, backend := range []string{ImportBackendJSONL, ImportBackendSQLite} {
		t.Run(backend, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "messages")
			imp, err := OpenImporter(ImportOptions{Dir: dir, Backend: backend})
			if err != nil {
				t.Fatalf("OpenImporter: %v", err)
			}
			res, err := imp.ImportBatch(context.Background(), records)
			if err != nil {
				t.Fatalf("ImportBatch: %v", err)
			}
			if res.Inserted != 2 || res.Skipped != 0 {
				t.Fatalf("result = %+v, want inserted=2 skipped=0", res)
			}
			if err := imp.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			st := openImportedStore(t, backend, dir, queryNow)
			defer func() { _ = st.Close() }()
			got, err := st.Query(context.Background(), queryFilter{Since: base.Add(-time.Hour), Limit: 20})
			if err != nil {
				t.Fatalf("Query: %v", err)
			}
			if len(got) != 2 {
				t.Fatalf("Query returned %d records, want 2: %+v", len(got), got)
			}
			first, second := got[0], got[1]
			if first.EventID != "imp-1" || first.NativeID != "native-imp-1" || first.ChatID != "g1" || first.UserID != "u1" ||
				first.Kind != "group_message" || first.Direction != directionIn || first.Text != "imported hello" ||
				!first.Time.Equal(base) {
				t.Fatalf("first record = %+v", first)
			}
			wantAtt := attachment{Type: "image", URL: "https://x/imp-1.png", MIME: "image/png", Name: "imp-1.png", Size: 123, MediaID: "media-imp-1"}
			if len(first.Attachments) != 1 || first.Attachments[0] != wantAtt {
				t.Fatalf("first attachments = %+v, want %+v", first.Attachments, wantAtt)
			}
			if second.EventID != "imp-2" || second.Direction != "out" || second.ChatID != "g2" || second.Text != "outbound reply" {
				t.Fatalf("second record = %+v", second)
			}
			wantSecondAtt := attachment{Type: "file", URL: "https://x/report.pdf", MIME: "application/pdf", Name: "report.pdf", Size: 456, MediaID: "media-report"}
			if len(second.Attachments) != 1 || second.Attachments[0] != wantSecondAtt {
				t.Fatalf("second attachments = %+v, want %+v", second.Attachments, wantSecondAtt)
			}
			matched, err := st.Query(context.Background(), queryFilter{EventID: "imp-2", Since: base.Add(-time.Hour), Limit: 10})
			if err != nil || len(matched) != 1 || matched[0].Text != "outbound reply" {
				t.Fatalf("Query event=imp-2 = %+v %v", matched, err)
			}
			stats, err := st.Stats(context.Background(), statsFilter{Since: base.Add(-time.Hour)})
			if err != nil {
				t.Fatalf("Stats: %v", err)
			}
			if stats.Total != 2 || !reflect.DeepEqual(stats.Chats, []countRow{{ID: "g1", Count: 1}, {ID: "g2", Count: 1}}) {
				t.Fatalf("Stats = %+v", stats)
			}
			if err := st.Close(); err != nil {
				t.Fatalf("first close: %v", err)
			}
			reopened := openImportedStore(t, backend, dir, queryNow)
			defer func() { _ = reopened.Close() }()
			gotAfter, err := reopened.Query(context.Background(), queryFilter{Since: base.Add(-time.Hour), Limit: 20})
			if err != nil || len(gotAfter) != 2 || gotAfter[0].Text != "imported hello" || gotAfter[1].Attachments[0].MediaID != "media-report" {
				t.Fatalf("reopened Query = %+v %v", gotAfter, err)
			}
		})
	}
}

func TestImporterValidatesRecordsAtomically(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	for _, backend := range []string{ImportBackendJSONL, ImportBackendSQLite} {
		t.Run(backend, func(t *testing.T) {
			if _, err := OpenImporter(ImportOptions{Dir: t.TempDir(), Backend: "bogus"}); err == nil || !strings.Contains(err.Error(), "unknown import backend") {
				t.Fatalf("unknown backend error = %v", err)
			}
			if _, err := OpenImporter(ImportOptions{Dir: "  "}); err == nil {
				t.Fatal("empty dir should fail")
			}
			var nilImp *Importer
			if _, err := nilImp.ImportBatch(context.Background(), nil); err == nil {
				t.Fatal("nil importer should fail")
			}
			dir := filepath.Join(t.TempDir(), "messages")
			imp, err := OpenImporter(ImportOptions{Dir: dir, Backend: backend})
			if err != nil {
				t.Fatalf("OpenImporter: %v", err)
			}
			defer func() { _ = imp.Close() }()

			badRecords := []ImportRecord{
				{EventID: "", Time: base, ChatID: "g", UserID: "u", Text: "missing id"},
				{EventID: "zero-time", Time: time.Time{}, ChatID: "g", UserID: "u", Text: "zero time"},
			}
			for _, bad := range badRecords {
				if _, err := imp.ImportBatch(context.Background(), []ImportRecord{importTestRecord("good", "good", base), bad}); err == nil {
					t.Fatalf("ImportBatch(%+v) succeeded, want validation error", bad)
				}
			}
			st := openImportedStore(t, backend, dir, func() time.Time { return base })
			defer func() { _ = st.Close() }()
			recs, err := st.Query(context.Background(), queryFilter{Since: base.Add(-time.Hour), Limit: 20})
			if err != nil || len(recs) != 0 {
				t.Fatalf("invalid batch wrote records: %+v %v", recs, err)
			}
		})
	}
}

// TestImporterIdempotentBatchAndRerun 覆盖 #453 幂等：批内重复、重跑同批都
// 不产生重复记录/附件，结果计数明确区分 inserted/skipped。
func TestImporterIdempotentBatchAndRerun(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	for _, backend := range []string{ImportBackendJSONL, ImportBackendSQLite} {
		t.Run(backend, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "messages")
			imp, err := OpenImporter(ImportOptions{Dir: dir, Backend: backend})
			if err != nil {
				t.Fatalf("OpenImporter: %v", err)
			}
			batch := []ImportRecord{
				importTestRecord("dup-1", "first", base),
				importTestRecord("dup-1", "duplicate changed text", base.Add(time.Second)),
				importTestRecord("dup-2", "second", base.Add(2*time.Second)),
			}
			res, err := imp.ImportBatch(context.Background(), batch)
			if err != nil {
				t.Fatalf("first ImportBatch: %v", err)
			}
			if res.Inserted != 2 || res.Skipped != 1 {
				t.Fatalf("first result = %+v, want inserted=2 skipped=1", res)
			}
			res, err = imp.ImportBatch(context.Background(), batch)
			if err != nil {
				t.Fatalf("rerun ImportBatch: %v", err)
			}
			if res.Inserted != 0 || res.Skipped != 3 {
				t.Fatalf("rerun result = %+v, want inserted=0 skipped=3", res)
			}
			if err := imp.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			st := openImportedStore(t, backend, dir, func() time.Time { return base.Add(time.Hour) })
			defer func() { _ = st.Close() }()
			recs, err := st.Query(context.Background(), queryFilter{Since: base.Add(-time.Hour), Limit: 20})
			if err != nil {
				t.Fatalf("Query: %v", err)
			}
			if len(recs) != 2 {
				t.Fatalf("records after idempotent rerun = %d, want 2: %+v", len(recs), recs)
			}
			if got := eventIDsOf(recs); !reflect.DeepEqual(got, []string{"dup-1", "dup-2"}) {
				t.Fatalf("event ids = %v", got)
			}
			if recs[0].Text != "first" {
				t.Fatalf("duplicate changed original text: %q", recs[0].Text)
			}
			for _, rec := range recs {
				if len(rec.Attachments) != 1 {
					t.Fatalf("record %s attachments = %+v, want 1", rec.EventID, rec.Attachments)
				}
			}
			if backend == ImportBackendSQLite {
				var count int
				if err := st.(*sqliteStore).db.QueryRow(`SELECT COUNT(*) FROM attachments`).Scan(&count); err != nil {
					t.Fatalf("count attachments: %v", err)
				}
				if count != 2 {
					t.Fatalf("sqlite attachments count = %d, want 2", count)
				}
			}
		})
	}
}

// TestImporterSQLiteBatchRollsBackOnWriteFailure 覆盖 #453 原子批次：批内
// 第二条写入失败时整批回滚，既有记录保持完整，修复后重跑成功。
func TestImporterSQLiteBatchRollsBackOnWriteFailure(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	dir := filepath.Join(t.TempDir(), "messages")
	imp, err := OpenImporter(ImportOptions{Dir: dir, Backend: ImportBackendSQLite})
	if err != nil {
		t.Fatalf("OpenImporter: %v", err)
	}
	if _, err := imp.ImportBatch(context.Background(), []ImportRecord{importTestRecord("prior", "prior", base)}); err != nil {
		t.Fatalf("seed ImportBatch: %v", err)
	}
	if _, err := imp.sqlite.db.Exec(`
CREATE TRIGGER fail_import_bad BEFORE INSERT ON messages
WHEN NEW.event_id = 'bad'
BEGIN SELECT RAISE(ABORT, 'injected write failure'); END;`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	res, err := imp.ImportBatch(context.Background(), []ImportRecord{
		importTestRecord("good-in-failed-batch", "must rollback", base.Add(time.Second)),
		importTestRecord("bad", "fails", base.Add(2*time.Second)),
	})
	if err == nil || !strings.Contains(err.Error(), "injected write failure") {
		t.Fatalf("ImportBatch error = %v, want injected failure", err)
	}
	if res.Inserted != 0 || res.Skipped != 0 {
		t.Fatalf("failed batch result = %+v, want zero", res)
	}
	check := openImportedStore(t, ImportBackendSQLite, dir, func() time.Time { return base.Add(time.Hour) })
	recs, err := check.Query(context.Background(), queryFilter{Since: base.Add(-time.Hour), Limit: 20})
	if err != nil {
		t.Fatalf("Query after rollback: %v", err)
	}
	if got := eventIDsOf(recs); !reflect.DeepEqual(got, []string{"prior"}) {
		t.Fatalf("records after rollback = %v, want [prior]", got)
	}
	var attCount int
	if err := check.(*sqliteStore).db.QueryRow(`SELECT COUNT(*) FROM attachments`).Scan(&attCount); err != nil {
		t.Fatalf("count attachments: %v", err)
	}
	if attCount != 1 {
		t.Fatalf("attachments after rollback = %d, want 1 (prior only)", attCount)
	}
	if err := check.Close(); err != nil {
		t.Fatalf("close check store: %v", err)
	}
	if _, err := imp.sqlite.db.Exec(`DROP TRIGGER fail_import_bad`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	res, err = imp.ImportBatch(context.Background(), []ImportRecord{
		importTestRecord("good-in-failed-batch", "must rollback", base.Add(time.Second)),
		importTestRecord("bad", "fails", base.Add(2*time.Second)),
	})
	if err != nil || res.Inserted != 2 {
		t.Fatalf("rerun after trigger drop = %+v, %v; want inserted=2", res, err)
	}
	if err := imp.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestImporterJSONLAtomicReplaceFailureKeepsOriginal 覆盖 #453 JSONL 原子替换：
// rename 失败时原日文件字节不变、临时文件清理，后续重跑成功且幂等。
func TestImporterJSONLAtomicReplaceFailureKeepsOriginal(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	dir := filepath.Join(t.TempDir(), "messages")
	imp, err := OpenImporter(ImportOptions{Dir: dir, Backend: ImportBackendJSONL})
	if err != nil {
		t.Fatalf("OpenImporter: %v", err)
	}
	defer func() { _ = imp.Close() }()
	if _, err := imp.ImportBatch(context.Background(), []ImportRecord{importTestRecord("prior", "prior", base)}); err != nil {
		t.Fatalf("seed ImportBatch: %v", err)
	}
	dayPath := filepath.Join(dir, base.Format(dayFormat)+".jsonl")
	before, err := os.ReadFile(dayPath)
	if err != nil {
		t.Fatalf("read original day file: %v", err)
	}
	imp.renameFile = func(string, string) error { return errors.New("injected rename failure") }
	res, err := imp.ImportBatch(context.Background(), []ImportRecord{importTestRecord("new", "new", base.Add(time.Minute))})
	if err == nil || !strings.Contains(err.Error(), "injected rename failure") {
		t.Fatalf("ImportBatch error = %v, want injected rename failure", err)
	}
	if res.Inserted != 0 || res.Skipped != 0 {
		t.Fatalf("failed JSONL batch result = %+v, want zero", res)
	}
	after, err := os.ReadFile(dayPath)
	if err != nil {
		t.Fatalf("read day file after failure: %v", err)
	}
	if string(before) != string(after) {
		t.Fatalf("failed JSONL import modified existing file:\nbefore=%s\nafter=%s", before, after)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read target dir: %v", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".import-") {
			t.Fatalf("leftover temp file after failed import: %s", entry.Name())
		}
	}
	imp.renameFile = nil
	res, err = imp.ImportBatch(context.Background(), []ImportRecord{importTestRecord("new", "new", base.Add(time.Minute))})
	if err != nil || res.Inserted != 1 {
		t.Fatalf("rerun after clearing failure = %+v, %v; want inserted=1", res, err)
	}
	st := openImportedStore(t, ImportBackendJSONL, dir, func() time.Time { return base.Add(time.Hour) })
	defer func() { _ = st.Close() }()
	recs, err := st.Query(context.Background(), queryFilter{Since: base.Add(-time.Hour), Limit: 20})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if got := eventIDsOf(recs); !reflect.DeepEqual(got, []string{"prior", "new"}) {
		t.Fatalf("records = %v, want [prior new]", got)
	}
}

// TestImporterCancellationMidBatchRollsBack 覆盖 #453 取消：批内取消回滚
// 整个未提交批次（不留半批），重跑可完整导入。
func TestImporterCancellationMidBatchRollsBack(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	for _, backend := range []string{ImportBackendJSONL, ImportBackendSQLite} {
		t.Run(backend, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "messages")
			imp, err := OpenImporter(ImportOptions{Dir: dir, Backend: backend})
			if err != nil {
				t.Fatalf("OpenImporter: %v", err)
			}
			defer func() { _ = imp.Close() }()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			imp.beforeRecord = func() error {
				calls++
				if calls == 2 {
					cancel()
				}
				return nil
			}
			res, err := imp.ImportBatch(ctx, []ImportRecord{
				importTestRecord("c-1", "one", base),
				importTestRecord("c-2", "two", base.Add(time.Second)),
				importTestRecord("c-3", "three", base.Add(2*time.Second)),
			})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("ImportBatch canceled error = %v, want context.Canceled", err)
			}
			if res.Inserted != 0 || res.Skipped != 0 {
				t.Fatalf("canceled batch result = %+v, want zero", res)
			}
			imp.beforeRecord = nil
			st := openImportedStore(t, backend, dir, func() time.Time { return base.Add(time.Hour) })
			recs, err := st.Query(context.Background(), queryFilter{Since: base.Add(-time.Hour), Limit: 20})
			if err != nil || len(recs) != 0 {
				t.Fatalf("canceled batch left records: %+v %v", recs, err)
			}
			_ = st.Close()
			res, err = imp.ImportBatch(context.Background(), []ImportRecord{
				importTestRecord("c-1", "one", base),
				importTestRecord("c-2", "two", base.Add(time.Second)),
				importTestRecord("c-3", "three", base.Add(2*time.Second)),
			})
			if err != nil || res.Inserted != 3 || res.Skipped != 0 {
				t.Fatalf("rerun after cancel = %+v, %v; want inserted=3", res, err)
			}
		})
	}
}

// TestImporterRetentionCleanupOnImportedRecords 覆盖 #453 恢复/保留：导入的
// 旧记录在保留清理中与附件一并删除，新记录保留；JSONL 旧日文件与 SQLite
// 旧行/附件行两种后端都生效。
func TestImporterRetentionCleanupOnImportedRecords(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	old := now.AddDate(0, 0, -10)
	recent := now.Add(-time.Hour)
	for _, backend := range []string{ImportBackendJSONL, ImportBackendSQLite} {
		t.Run(backend, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "messages")
			imp, err := OpenImporter(ImportOptions{Dir: dir, Backend: backend})
			if err != nil {
				t.Fatalf("OpenImporter: %v", err)
			}
			if _, err := imp.ImportBatch(context.Background(), []ImportRecord{
				importTestRecord("old-1", "old", old),
				importTestRecord("recent-1", "recent", recent),
			}); err != nil {
				t.Fatalf("ImportBatch: %v", err)
			}
			if err := imp.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			st := openImportedStore(t, backend, dir, func() time.Time { return now })
			cutoff := retentionCutoff(now, 7)
			removed, err := st.Cleanup(context.Background(), cutoff)
			if err != nil {
				t.Fatalf("Cleanup: %v", err)
			}
			if removed != 1 {
				t.Fatalf("Cleanup removed %d records, want 1", removed)
			}
			recs, err := st.Query(context.Background(), queryFilter{Since: cutoff, Limit: 20})
			if err != nil {
				t.Fatalf("Query: %v", err)
			}
			if got := eventIDsOf(recs); !reflect.DeepEqual(got, []string{"recent-1"}) {
				t.Fatalf("records after cleanup = %v, want [recent-1]", got)
			}
			if len(recs[0].Attachments) != 1 {
				t.Fatalf("recent attachments = %+v", recs[0].Attachments)
			}
			if backend == ImportBackendJSONL {
				if _, err := os.Stat(filepath.Join(dir, old.Format(dayFormat)+".jsonl")); !os.IsNotExist(err) {
					t.Fatalf("old JSONL day file still present: %v", err)
				}
			} else {
				var oldAtt, recentAtt int
				sqlStore := st.(*sqliteStore)
				if err := sqlStore.db.QueryRow(`SELECT COUNT(*) FROM attachments WHERE event_id = 'old-1'`).Scan(&oldAtt); err != nil {
					t.Fatalf("count old attachments: %v", err)
				}
				if err := sqlStore.db.QueryRow(`SELECT COUNT(*) FROM attachments WHERE event_id = 'recent-1'`).Scan(&recentAtt); err != nil {
					t.Fatalf("count recent attachments: %v", err)
				}
				if oldAtt != 0 || recentAtt != 1 {
					t.Fatalf("attachments after cleanup old=%d recent=%d, want 0/1", oldAtt, recentAtt)
				}
			}
			if err := st.Close(); err != nil {
				t.Fatalf("Close check store: %v", err)
			}
		})
	}
}

// TestImporterJSONLMaintainsChronologicalOrder 覆盖 #453 确定性排序：导入的
// 历史记录与已存在的同日记录合并后按时间升序落盘，JSONL Query 顺序正确。
func TestImporterJSONLMaintainsChronologicalOrder(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	dir := filepath.Join(t.TempDir(), "messages")
	imp, err := OpenImporter(ImportOptions{Dir: dir, Backend: ImportBackendJSONL})
	if err != nil {
		t.Fatalf("OpenImporter: %v", err)
	}
	defer func() { _ = imp.Close() }()
	if _, err := imp.ImportBatch(context.Background(), []ImportRecord{importTestRecord("late", "late", base.Add(2*time.Hour))}); err != nil {
		t.Fatalf("seed late record: %v", err)
	}
	// 新批按乱序时间传入，JSONL 导入器应按时间合并排序。
	if _, err := imp.ImportBatch(context.Background(), []ImportRecord{
		importTestRecord("early", "early", base),
		importTestRecord("middle", "middle", base.Add(time.Hour)),
	}); err != nil {
		t.Fatalf("import out-of-order batch: %v", err)
	}
	st := openImportedStore(t, ImportBackendJSONL, dir, func() time.Time { return base.Add(3 * time.Hour) })
	defer func() { _ = st.Close() }()
	recs, err := st.Query(context.Background(), queryFilter{Since: base.Add(-time.Hour), Limit: 20})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if got := eventIDsOf(recs); !reflect.DeepEqual(got, []string{"early", "middle", "late"}) {
		t.Fatalf("JSONL order = %v, want [early middle late]", got)
	}
}

func TestImporterJSONLHandlesMultipleDaysInOneBatch(t *testing.T) {
	day1 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	day2 := day1.AddDate(0, 0, 1)
	dir := filepath.Join(t.TempDir(), "messages")
	imp, err := OpenImporter(ImportOptions{Dir: dir, Backend: ImportBackendJSONL})
	if err != nil {
		t.Fatalf("OpenImporter: %v", err)
	}
	defer func() { _ = imp.Close() }()
	// 混合日期且乱序，验证按日分组与时间排序。
	res, err := imp.ImportBatch(context.Background(), []ImportRecord{
		importTestRecord("d2", "day two", day2.Add(time.Hour)),
		importTestRecord("d1", "day one", day1),
	})
	if err != nil || res.Inserted != 2 || res.Skipped != 0 {
		t.Fatalf("ImportBatch mixed days = %+v, %v", res, err)
	}
	for _, day := range []time.Time{day1, day2} {
		if _, err := os.Stat(filepath.Join(dir, day.Format(dayFormat)+".jsonl")); err != nil {
			t.Fatalf("missing JSONL day file for %s: %v", day.Format(dayFormat), err)
		}
	}
	st := openImportedStore(t, ImportBackendJSONL, dir, func() time.Time { return day2.Add(2 * time.Hour) })
	defer func() { _ = st.Close() }()
	recs, err := st.Query(context.Background(), queryFilter{Since: day1.Add(-time.Hour), Limit: 20})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if got := eventIDsOf(recs); !reflect.DeepEqual(got, []string{"d1", "d2"}) {
		t.Fatalf("records across days = %v, want [d1 d2]", got)
	}
}

func TestImporterRedactsSensitiveFieldsLikeLiveAppend(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	dir := filepath.Join(t.TempDir(), "messages")
	imp, err := OpenImporter(ImportOptions{Dir: dir, Backend: ImportBackendJSONL})
	if err != nil {
		t.Fatalf("OpenImporter: %v", err)
	}
	defer func() { _ = imp.Close() }()
	rec := ImportRecord{
		Time: base, EventID: "redact-1", ChatID: "g", UserID: "u", Kind: "group_message",
		Text:        "/perm code redeem ABCDEFGH23",
		Attachments: []ImportAttachment{{Type: "image", URL: "https://user:pass@example.com/a.png?token=secret", Name: "a.png", MediaID: "sk-1234567890"}},
	}
	if _, err := imp.ImportBatch(context.Background(), []ImportRecord{rec}); err != nil {
		t.Fatalf("ImportBatch: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, base.Format(dayFormat)+".jsonl"))
	if err != nil {
		t.Fatalf("read JSONL: %v", err)
	}
	var stored record
	if err := jsonx.Unmarshal(raw, &stored); err != nil {
		t.Fatalf("decode JSONL: %v (%s)", err, raw)
	}
	if strings.Contains(stored.Text, "ABCDEFGH23") || !strings.Contains(stored.Text, redactedValue) {
		t.Fatalf("text was not redacted: %q", stored.Text)
	}
	if len(stored.Attachments) != 1 || strings.Contains(stored.Attachments[0].URL, "pass@") ||
		strings.Contains(stored.Attachments[0].MediaID, "1234567890") ||
		!strings.Contains(stored.Attachments[0].URL, redactedValue) {
		t.Fatalf("attachment was not redacted: %+v", stored.Attachments)
	}
}
