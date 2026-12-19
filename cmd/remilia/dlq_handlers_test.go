package main

// 回归 #553：对应修复/增强的确定性回归测试。

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/dlq"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/lease/filelease"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

func execDLQCLI(t *testing.T, ctx context.Context, args ...string) (int, string, string) {
	t.Helper()
	if ctx == nil {
		ctx = context.Background()
	}
	var stdout, stderr bytes.Buffer
	code := runDLQCommandContext(ctx, args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

type handlerDLQTestCodec struct{}

func (handlerDLQTestCodec) Decode(d transport.Delivery) (event.Event, error) {
	ev, err := event.Unmarshal(d.Raw.Payload)
	if err != nil {
		return event.Event{}, err
	}
	ev.DedupKey = string(d.Receipt)
	ev.Seq = d.Seq
	return ev, nil
}

func (handlerDLQTestCodec) Encode(e effect.Effect) (transport.RawCommand, error) {
	return transport.RawCommand{ChatID: e.Chat.ID}, nil
}

func waitDLQSignal(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s (deadlock guard)", what)
	}
}

func validDLQTestEvent(at time.Time) event.Event {
	return event.Event{
		Schema: event.SchemaVersion, ID: "ev-redrive-553", DedupKey: "orig-receipt", NativeID: "native-1",
		Tenant: "default", Platform: "onebot", Account: "10001", Kind: event.KindGroupMessage,
		OccurredAt: at, ReceivedAt: at, Chat: event.Chat{ID: "chat-1", IsGroup: true},
		Sender: event.User{ID: "u1"}, Segments: []event.Segment{{Type: event.SegmentText, Text: "hello-redrive"}},
	}
}

func TestHandlerDLQListRedriveRuntimeExactlyOnceAndAudit(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	dlqDir := filepath.Join(root, "dlq")
	auditPath := filepath.Join(root, "audit.jsonl")
	cfgPath := writeOpsConfig(t, opsTestConfigOptions{
		Root: root, DLQEnabled: true, DLQDir: dlqDir,
	})
	cfg := loadCLITestConfig(t, cfgPath)
	accountKey := "default/onebot/10001"
	ac := cliAccountByKey(t, cfg, accountKey)
	ref := ac.AccountRef()
	at := time.Date(2026, 12, 19, 7, 8, 9, 0, time.UTC)
	ev := validDLQTestEvent(at)
	payload, err := event.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}

	// 1) Runtime 处理原始 delivery，handler 失败写入 handler.jsonl，spool 保留 pending 原记录。
	sp, closeSpool, err := app.BuildSpool(ctx, cfg, ac)
	if err != nil {
		t.Fatalf("BuildSpool: %v", err)
	}
	originalDelivery := transport.Delivery{Receipt: "orig-receipt", Raw: transport.RawEvent{Payload: payload}}
	if _, err := sp.Append(ctx, originalDelivery); err != nil {
		t.Fatalf("append original: %v", err)
	}
	dlqFile, err := dlq.Open(cfg.AccountDLQFilePath(ac))
	if err != nil {
		t.Fatalf("dlq.Open: %v", err)
	}
	t.Cleanup(func() { _ = dlqFile.Close() })
	deadLettered := make(chan struct{}, 1)
	failures := 0
	rt, err := runtime.New(runtime.Config{
		Account: ref, Sources: []transport.Source{mock.NewSource(ref)},
		Codec: transport.WithRedrive(handlerDLQTestCodec{}), Spool: sp,
		Handler: runtime.HandlerFunc(func(context.Context, event.Event) error {
			failures++
			return errors.New("handler boom Authorization: Bearer SECRET-REDRIVE-553")
		}),
		DeadLetter: func(ctx context.Context, ev event.Event, cause error) error {
			if err := dlqFile.Append(ctx, ev, cause); err != nil {
				return err
			}
			select {
			case deadLettered <- struct{}{}:
			default:
			}
			return nil
		},
		ChatWorkers: 1, ChatQueueSize: 4, DispatchQueueSize: 8, ClaimTTL: time.Minute,
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("runtime.Start: %v", err)
	}
	waitDLQSignal(t, "handler dead letter", deadLettered)
	if err := rt.Stop(ctx); err != nil {
		t.Fatalf("runtime.Stop: %v", err)
	}
	if failures != 1 {
		t.Fatalf("failures = %d, want 1", failures)
	}
	if st := sp.Stats(); st.Pending != 1 {
		t.Fatalf("spool pending after handler failure = %d, want 1", st.Pending)
	}
	if err := closeSpool(); err != nil {
		t.Fatalf("closeSpool: %v", err)
	}

	// 2) list 流式读取并脱敏；记录 ID 非空。
	code, stdout, stderr := execDLQCLI(t, ctx, "handlers", "list", "--config", cfgPath, "--json")
	assertCode(t, code, 0, stdout, stderr)
	lines := nonEmptyLines(stdout)
	if len(lines) != 1 {
		t.Fatalf("list json lines = %d (%q), want 1", len(lines), stdout)
	}
	var listed dlq.Record
	if err := jsonx.Unmarshal([]byte(lines[0]), &listed); err != nil {
		t.Fatalf("decode listed record: %v", err)
	}
	if listed.ID == "" || listed.Event.ID != "ev-redrive-553" {
		t.Fatalf("listed record = %+v", listed)
	}
	if strings.Contains(stdout, "SECRET-REDRIVE-553") || !strings.Contains(stdout, "<redacted>") {
		t.Fatalf("list output not redacted: %s", stdout)
	}
	recordID := listed.ID

	// 3) dry-run 不写 spool/marker/audit。
	spoolHashesBefore := hashTree(t, filepath.Join(root, "account-spool"))
	code, stdout, stderr = execDLQCLI(t, ctx, "handlers", "redrive", "--config", cfgPath,
		"--id", recordID, "--dry-run", "--json", "--offline", "--audit-path", auditPath)
	assertCode(t, code, 0, stdout, stderr)
	var dryRes dlqRedriveResult
	if err := jsonx.Unmarshal([]byte(strings.TrimSpace(stdout)), &dryRes); err != nil {
		t.Fatalf("decode dry redrive result %q: %v", stdout, err)
	}
	if dryRes.Status != "planned" || !dryRes.DryRun || dryRes.Receipt != string(transport.RedriveReceipt(recordID)) {
		t.Fatalf("dry-run result = %+v", dryRes)
	}
	if got := hashTree(t, filepath.Join(root, "account-spool")); !equalHashMap(got, spoolHashesBefore) {
		t.Fatal("dry-run modified spool files")
	}
	if _, err := os.Stat(auditPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry-run created audit log: %v", err)
	}
	markerPath := dlq.RedriveMarkerPath(filepath.Dir(cfg.AccountDLQFilePath(ac)), recordID)
	if _, err := os.Stat(markerPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry-run created redrive marker: %v", err)
	}

	// 4) redrive：新 receipt 入 spool，原 pending receipt 被提交 supersede，写审计与标记。
	code, stdout, stderr = execDLQCLI(t, ctx, "handlers", "redrive", "--config", cfgPath,
		"--id", recordID, "--json", "--offline", "--audit-path", auditPath)
	assertCode(t, code, 0, stdout, stderr)
	var result dlqRedriveResult
	if err := jsonx.Unmarshal([]byte(strings.TrimSpace(stdout)), &result); err != nil {
		t.Fatalf("decode redrive result %q: %v", stdout, err)
	}
	if result.Status != "redriven" || result.SupersededCount != 1 || result.Receipt != string(transport.RedriveReceipt(recordID)) || result.SpoolSeq == 0 {
		t.Fatalf("redrive result = %+v", result)
	}
	marker, ok, err := dlq.ReadRedriveMarker(markerPath)
	if err != nil || !ok || marker.Status != dlq.RedriveStatusDone || marker.Receipt != result.Receipt {
		t.Fatalf("redrive marker = (%+v, %t, %v)", marker, ok, err)
	}
	auditLog, err := control.OpenFileAuditLog(auditPath)
	if err != nil {
		t.Fatalf("OpenFileAuditLog: %v", err)
	}
	events, err := auditLog.Query(control.AuditFilter{Action: "dlq.handler.redrive"})
	if err != nil || len(events) != 1 || events[0].Result != control.AuditResultSuccess || events[0].Account.Key() != accountKey {
		t.Fatalf("redrive audit = (%+v, %v)", events, err)
	}

	// 5) 重复 redrive 被拒绝（冲突退出码 3），不新增 spool delivery。
	code, stdout, stderr = execDLQCLI(t, ctx, "handlers", "redrive", "--config", cfgPath,
		"--id", recordID, "--json", "--offline", "--audit-path", auditPath)
	assertCode(t, code, 3, stdout, stderr)
	if !strings.Contains(strings.ToLower(stderr), "already redriven") {
		t.Fatalf("duplicate redrive stderr = %s", stderr)
	}

	// 6) 重启 runtime：只处理新 redrive delivery 一次，原 pending 不再重放。
	sp2, closeSpool2, err := app.BuildSpool(ctx, cfg, ac)
	if err != nil {
		t.Fatalf("BuildSpool after redrive: %v", err)
	}
	handled := make(chan event.Event, 2)
	var mu sync.Mutex
	var handledEvents []event.Event
	rt2, err := runtime.New(runtime.Config{
		Account: ref, Sources: []transport.Source{mock.NewSource(ref)},
		Codec: transport.WithRedrive(handlerDLQTestCodec{}), Spool: sp2,
		Handler: runtime.HandlerFunc(func(_ context.Context, ev event.Event) error {
			mu.Lock()
			handledEvents = append(handledEvents, ev)
			mu.Unlock()
			handled <- ev
			return nil
		}),
		ChatWorkers: 1, ChatQueueSize: 4, DispatchQueueSize: 8, ClaimTTL: time.Minute,
	})
	if err != nil {
		t.Fatalf("runtime2.New: %v", err)
	}
	if err := rt2.Start(ctx); err != nil {
		t.Fatalf("runtime2.Start: %v", err)
	}
	var got event.Event
	select {
	case got = <-handled:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for redriven event (deadlock guard)")
	}
	if err := rt2.Stop(ctx); err != nil {
		t.Fatalf("runtime2.Stop: %v", err)
	}
	if count := len(handledEvents); count != 1 {
		t.Fatalf("redriven handler executions = %d, want exactly 1: %+v", count, handledEvents)
	}
	if got.ID != "ev-redrive-553" || got.Segments[0].Text != "hello-redrive" || got.DedupKey != result.Receipt {
		t.Fatalf("redriven event = %+v, want fresh DedupKey %q", got, result.Receipt)
	}
	if st := sp2.Stats(); st.Pending != 0 {
		t.Fatalf("spool pending after redrive processed = %d, want 0", st.Pending)
	}
	if err := closeSpool2(); err != nil {
		t.Fatalf("closeSpool2: %v", err)
	}
}

func TestHandlerDLQRedriveConcurrentTwoCLIsSingleDelivery(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	cfgPath := writeOpsConfig(t, opsTestConfigOptions{Root: root, DLQEnabled: true, DLQDir: filepath.Join(root, "dlq")})
	cfg := loadCLITestConfig(t, cfgPath)
	ac := cliAccountByKey(t, cfg, "default/onebot/10001")
	dlqFile, err := dlq.Open(cfg.AccountDLQFilePath(ac))
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 19, 11, 0, 0, 0, time.UTC)
	if err := dlqFile.Append(ctx, validDLQTestEvent(at), errors.New("concurrent boom")); err != nil {
		t.Fatal(err)
	}
	_ = dlqFile.Close()
	records, _, err := dlq.ListFile(ctx, cfg.AccountDLQFilePath(ac), dlq.Filter{}, 0)
	if err != nil || len(records) != 1 {
		t.Fatalf("ListFile = (%+v, %v)", records, err)
	}
	recordID := records[0].ID
	auditPath := filepath.Join(root, "audit.jsonl")
	opts := dlqRedriveOptions{ConfigPath: cfgPath, IDs: []string{recordID}, Offline: true, AuditPath: auditPath}
	type outcome struct {
		results []dlqRedriveResult
		err     error
	}
	start := make(chan struct{})
	outCh := make(chan outcome, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			<-start
			results, err := executeHandlerDLQRedrive(ctx, cfg, opts, time.Time{}, time.Time{})
			outCh <- outcome{results: results, err: err}
		})
	}
	close(start)
	wg.Wait()
	close(outCh)
	redriven, conflicts := 0, 0
	for out := range outCh {
		if out.err == nil {
			redriven++
			if len(out.results) != 1 || out.results[0].Status != "redriven" {
				t.Fatalf("winner results = %+v", out.results)
			}
		} else if errors.Is(out.err, dlq.ErrAlreadyRedriven) {
			conflicts++
		} else {
			t.Fatalf("unexpected concurrent redrive error: %v (results=%+v)", out.err, out.results)
		}
	}
	if redriven != 1 || conflicts != 1 {
		t.Fatalf("concurrent outcomes redriven=%d conflicts=%d, want 1/1", redriven, conflicts)
	}
	sp, closeSpool, err := app.BuildSpool(ctx, cfg, ac)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = closeSpool() }()
	if stats := sp.Stats(); stats.Pending != 1 {
		t.Fatalf("spool pending after concurrent redrive = %d, want 1", stats.Pending)
	}
	marker, ok, err := dlq.ReadRedriveMarker(dlq.RedriveMarkerPath(filepath.Dir(cfg.AccountDLQFilePath(ac)), recordID))
	if err != nil || !ok || marker.Status != dlq.RedriveStatusDone {
		t.Fatalf("marker after concurrent redrive = (%+v, %t, %v)", marker, ok, err)
	}
}

func TestHandlerDLQListTornTailMalformedAndFilters(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	filePath := filepath.Join(root, "handler.jsonl")
	at := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	rec1 := dlq.Record{Time: at, Event: validDLQTestEvent(at), Error: "first Authorization: Bearer LIST-SECRET-553"}
	rec2 := dlq.Record{Time: at.Add(time.Hour), Event: validDLQTestEvent(at.Add(time.Hour)), Error: "second boom"}
	rec2.Event.Platform, rec2.Event.Account = "telegram", "20002"
	raw1, _ := jsonx.Marshal(rec1)
	raw2, _ := jsonx.Marshal(rec2)
	torn := []byte(`{"time":"2026-12-19T09:00:00Z","event":{"id":"torn"`)
	if err := os.WriteFile(filePath, append(append(append(append(raw1, '\n'), raw2...), '\n'), torn...), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := execDLQCLI(t, ctx, "handlers", "list", "--file", filePath, "--json", "--since", at.Format(time.RFC3339), "--until", at.Add(30*time.Minute).Format(time.RFC3339), "--kind", "group_message", "--error", "first")
	assertCode(t, code, 0, stdout, stderr)
	if !strings.Contains(stderr, "torn tail") {
		t.Fatalf("torn tail warning missing: %s", stderr)
	}
	lines := nonEmptyLines(stdout)
	if len(lines) != 1 || strings.Contains(stdout, "LIST-SECRET-553") || !strings.Contains(stdout, "<redacted>") {
		t.Fatalf("filtered list output = %q stderr=%s", stdout, stderr)
	}
	// 无过滤应列出 2 条完整记录（撕裂尾部不隐藏之前的有效记录）。
	code, stdout, stderr = execDLQCLI(t, ctx, "handlers", "list", "--file", filePath, "--json")
	assertCode(t, code, 0, stdout, stderr)
	if got := len(nonEmptyLines(stdout)); got != 2 {
		t.Fatalf("list with torn tail records = %d (%q), want 2", got, stdout)
	}
	// 完整但畸形的行返回带行号错误。
	badPath := filepath.Join(root, "bad.jsonl")
	if err := os.WriteFile(badPath, append(append(raw1, '\n'), []byte("{broken\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, stderr = execDLQCLI(t, ctx, "handlers", "list", "--file", badPath, "--json")
	assertCode(t, code, 1, "", stderr)
	if !strings.Contains(stderr, "line 2") || !strings.Contains(strings.ToLower(stderr), "malformed") {
		t.Fatalf("malformed list stderr = %s", stderr)
	}
}

func TestHandlerDLQRedriveLeaseHeldAndQuotaFailureRollback(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	leaseDir := filepath.Join(root, "leases")
	dlqDir := filepath.Join(root, "dlq")
	cfgPath := writeOpsConfig(t, opsTestConfigOptions{
		Root: root, DLQEnabled: true, DLQDir: dlqDir,
		LeaseBackend: "file", LeaseDir: leaseDir,
	})
	cfg := loadCLITestConfig(t, cfgPath)
	accountKey := "default/onebot/10001"
	ac := cliAccountByKey(t, cfg, accountKey)
	at := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	dlqFile, err := dlq.Open(cfg.AccountDLQFilePath(ac))
	if err != nil {
		t.Fatal(err)
	}
	if err := dlqFile.Append(ctx, validDLQTestEvent(at), errors.New("quota test boom")); err != nil {
		t.Fatal(err)
	}
	_ = dlqFile.Close()
	records, _, err := dlq.ListFile(ctx, cfg.AccountDLQFilePath(ac), dlq.Filter{}, 0)
	if err != nil || len(records) != 1 {
		t.Fatalf("ListFile = (%+v, %v)", records, err)
	}
	recordID := records[0].ID
	auditPath := filepath.Join(root, "audit.jsonl")
	markerPath := dlq.RedriveMarkerPath(filepath.Dir(cfg.AccountDLQFilePath(ac)), recordID)

	// 租约被其它 owner 持有：拒绝并返回冲突退出码 3。
	assigner, err := filelease.Open(filelease.Config{Dir: leaseDir, Owner: "other-owner"})
	if err != nil {
		t.Fatal(err)
	}
	held, err := assigner.Acquire(ctx, "account/"+accountKey, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = assigner.Release(context.Background(), held); _ = assigner.Close() })
	code, stdout, stderr := execDLQCLI(t, ctx, "handlers", "redrive", "--config", cfgPath,
		"--id", recordID, "--json", "--lease-protected", "--audit-path", auditPath)
	assertCode(t, code, 3, stdout, stderr)
	if !strings.Contains(strings.ToLower(stderr), "actively owned") && !strings.Contains(strings.ToLower(stderr), "held") {
		t.Fatalf("lease refusal stderr = %s", stderr)
	}
	if _, err := os.Stat(markerPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lease refusal created marker: %v", err)
	}
	if _, err := os.Stat(auditPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lease refusal created audit log: %v", err)
	}
	if err := assigner.Release(ctx, held); err != nil {
		t.Fatal(err)
	}

	// spool 配额失败：结果失败、marker 回滚、无部分写入；重试成功。
	quotaErr := fmt.Errorf("%w: injected quota", wal.ErrQuotaExceeded)
	fake := &quotaFailSpool{appendErr: quotaErr}
	opts := dlqRedriveOptions{
		ConfigPath: cfgPath, IDs: []string{recordID}, Offline: true, AuditPath: auditPath,
	}
	opts.openSpool = func(context.Context, *app.Config, app.AccountConfig) (spool.Spool, func() error, error) {
		return fake, func() error { return nil }, nil
	}
	results, err := executeHandlerDLQRedrive(ctx, cfg, opts, time.Time{}, time.Time{})
	if err == nil || !errors.Is(err, wal.ErrQuotaExceeded) {
		t.Fatalf("quota redrive error = %v, want ErrQuotaExceeded (results=%+v)", err, results)
	}
	if len(results) != 1 || results[0].Status != "failed" {
		t.Fatalf("quota results = %+v", results)
	}
	if _, err := os.Stat(markerPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("quota failure left marker residue: %v", err)
	}
	auditLog, err := control.OpenFileAuditLog(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	failAudits, err := auditLog.Query(control.AuditFilter{Action: "dlq.handler.redrive", Result: control.AuditResultFailure})
	if err != nil || len(failAudits) != 1 {
		t.Fatalf("quota failure audit = (%+v, %v)", failAudits, err)
	}
	// 修正后重试成功。
	opts.openSpool = nil
	results, err = executeHandlerDLQRedrive(ctx, cfg, opts, time.Time{}, time.Time{})
	if err != nil || len(results) != 1 || results[0].Status != "redriven" {
		t.Fatalf("retry after quota = (%+v, %v)", results, err)
	}
}

type quotaFailSpool struct {
	appendErr error
}

func (f *quotaFailSpool) Append(context.Context, transport.Delivery) (spool.Stored, error) {
	return spool.Stored{}, f.appendErr
}
func (f *quotaFailSpool) Read(context.Context, transport.Pos) ([]transport.Delivery, error) {
	return nil, nil
}
func (f *quotaFailSpool) Commit(context.Context, transport.Receipt) error { return nil }
func (f *quotaFailSpool) Replay(ctx context.Context) (<-chan transport.Delivery, error) {
	ch := make(chan transport.Delivery)
	close(ch)
	return ch, nil
}
func (f *quotaFailSpool) Stats() spool.Stats { return spool.Stats{} }

func nonEmptyLines(s string) []string {
	var out []string
	for line := range strings.SplitSeq(s, "\n") {
		if strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}

func hashTree(t *testing.T, root string) map[string][32]byte {
	t.Helper()
	out := make(map[string][32]byte)
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		out[path] = hashFile(t, path)
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("walk %s: %v", root, err)
	}
	return out
}

func equalHashMap(a, b map[string][32]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}
