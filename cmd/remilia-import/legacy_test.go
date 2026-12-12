package main

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/syndtr/goleveldb/leveldb"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/autoresponder"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/customcommands"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

// writeLegacyLevelDB 创建 v1 插件风格的 LevelDB，并把快照写入 "state" 键。
func writeLegacyLevelDB(t *testing.T, dir string, value any) {
	t.Helper()
	raw, err := jsonx.Marshal(value)
	if err != nil {
		t.Fatalf("marshal v1 state: %v", err)
	}
	writeLegacyLevelDBRaw(t, dir, raw)
}

// writeLegacyLevelDBRaw 写入任意原始快照，便于构造损坏数据。
func writeLegacyLevelDBRaw(t *testing.T, dir string, raw []byte) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	db, err := leveldb.OpenFile(dir, nil)
	if err != nil {
		t.Fatalf("open v1 leveldb %s: %v", dir, err)
	}
	if err := db.Put([]byte(legacyStateKey), raw, nil); err != nil {
		_ = db.Close()
		t.Fatalf("put v1 state: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close v1 leveldb: %v", err)
	}
}

// runImportCLI 运行导入器并返回注入的输出，便于断言报告内容。
func runImportCLI(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	err := runWith(args, &stdout, &stderr)
	return stdout.String(), stderr.String(), err
}

// legacyFixture 是一个带 permission/ACL SQLite 与三个 v1 插件 LevelDB 的迁移现场。
type legacyFixture struct {
	root     string
	dbPath   string
	stateDir string
}

func newLegacyFixture(t *testing.T) *legacyFixture {
	t.Helper()
	base := t.TempDir()
	f := &legacyFixture{
		root:     filepath.Join(base, "v1"),
		dbPath:   filepath.Join(base, "bot.db"),
		stateDir: filepath.Join(base, "state"),
	}
	db := testDBAt(t, f.dbPath)
	if err := db.Close(); err != nil {
		t.Fatalf("close v1 db: %v", err)
	}
	created := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	writeLegacyLevelDB(t, filepath.Join(f.root, typeWelcome), map[string]*legacyGroupConfig{
		legacyGlobalGroupID: {WelcomeMessage: "全局欢迎 {user}", WelcomeEnabled: true, WelcomeSet: true},
		"g1": {
			WelcomeMessage:  "本群欢迎 {user}",
			WelcomeEnabled:  true,
			WelcomeSet:      true,
			FarewellMessage: "再见，{user}",
			FarewellEnabled: true,
			FarewellSet:     true,
		},
	})
	writeLegacyLevelDB(t, filepath.Join(f.root, typeCustomCommands), map[string]legacyCommand{
		"greet": {Name: "greet", Response: "你好 {user}", AuthorID: "42", Created: created},
	})
	writeLegacyLevelDB(t, filepath.Join(f.root, typeAutoresponder), legacyAutoresponderState{
		NextID: 2,
		Rules: []autoresponder.LegacyRule{
			{ID: "1", Keyword: "ping", Response: "pong", Mode: 1, CreatedAt: created},
		},
	})
	return f
}

func (f *legacyFixture) args(extra ...string) []string {
	base := []string{
		"-db", f.dbPath,
		"-account", "t/p/a",
		"-state-dir", f.stateDir,
		"-v1-kv-root", f.root,
	}
	return append(base, extra...)
}

// readStateSnapshot 返回 namespace/key -> value 的完整快照（按 t/p/a 账号作用域）。
func readStateSnapshot(t *testing.T, dir string, namespaces ...string) map[string]string {
	t.Helper()
	store, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	scoped := state.Scoped(store, "t/p/a")
	ctx := context.Background()
	out := make(map[string]string)
	for _, namespace := range namespaces {
		items, err := scoped.List(ctx, namespace, "", 0)
		if err != nil {
			t.Fatalf("list %s state: %v", namespace, err)
		}
		for _, item := range items {
			out[namespace+"/"+item.Key] = string(item.Value)
		}
	}
	return out
}

func TestParseImportTypes(t *testing.T) {
	all, err := parseImportTypes("all")
	if err != nil {
		t.Fatalf("parse all: %v", err)
	}
	if !all.all || len(all.names()) != len(allImportTypes) {
		t.Fatalf("all = %+v names=%v", all, all.names())
	}

	filtered, err := parseImportTypes(" welcome , permission ")
	if err != nil {
		t.Fatalf("parse filter: %v", err)
	}
	if filtered.all || !filtered.has(typeWelcome) || !filtered.has(typePermission) || filtered.has(typeACL) {
		t.Fatalf("filtered = %+v", filtered)
	}
	if got := strings.Join(filtered.names(), ","); got != "permission,welcome" {
		t.Fatalf("names = %q", got)
	}

	if _, err := parseImportTypes("welcome,nope"); err == nil || !strings.Contains(err.Error(), "unknown -types value") {
		t.Fatalf("unknown type error = %v", err)
	}
	empty, err := parseImportTypes(" ")
	if err != nil || !empty.all {
		t.Fatalf("blank types should mean all: %+v %v", empty, err)
	}
}

func TestPlanWelcomeMapsGlobalAndChats(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "welcome")
	writeLegacyLevelDB(t, dir, map[string]*legacyGroupConfig{
		legacyGlobalGroupID: {
			WelcomeMessage:  "全局欢迎 {user}",
			WelcomeEnabled:  true,
			WelcomeSet:      true,
			FarewellMessage: "全局告别",
			FarewellEnabled: false,
			FarewellSet:     true,
		},
		"g1": {
			WelcomeMessage:  "本群欢迎",
			WelcomeEnabled:  true,
			WelcomeSet:      true,
			FarewellMessage: "本群告别",
			FarewellEnabled: true,
			FarewellSet:     true,
		},
		"g2":    {FarewellMessage: "走好", FarewellEnabled: true, FarewellSet: true},
		"g3":    {WelcomeMessage: "旧数据欢迎", WelcomeEnabled: true}, // 无 *_set：v1 会补标为已设置
		"empty": {},
	})
	report, err := planWelcome(legacySource{path: dir, explicit: true})
	if err != nil {
		t.Fatalf("planWelcome: %v", err)
	}
	if report.Total != 5 || report.Mapped != 4 || report.Unmapped != 0 || report.Skipped != 1 {
		t.Fatalf("report = %+v", report)
	}
	writes := make(map[string]string, len(report.Writes))
	for _, write := range report.Writes {
		if write.Namespace != typeWelcome {
			t.Fatalf("write namespace = %q", write.Namespace)
		}
		writes[write.Key] = string(write.Value)
	}
	want := map[string]string{
		"global:welcome":           "全局欢迎 {user}",
		"global:enabled":           "true",
		"global:farewell":          "全局告别",
		"global:farewell_enabled":  "false",
		"chat:g1:welcome":          "本群欢迎",
		"chat:g1:enabled":          "true",
		"chat:g1:farewell":         "本群告别",
		"chat:g1:farewell_enabled": "true",
		"chat:g2:farewell":         "走好",
		"chat:g2:farewell_enabled": "true",
		"chat:g3:welcome":          "旧数据欢迎",
		"chat:g3:enabled":          "true",
	}
	if !maps.Equal(writes, want) {
		t.Fatalf("writes = %v, want %v", writes, want)
	}
	for key := range writes {
		if strings.Contains(key, "chat:"+legacyGlobalGroupID) {
			t.Fatalf("global entry must not be written as a chat key: %q", key)
		}
	}
	if len(report.Lines) != 1 || !strings.Contains(report.Lines[0], "未显式设置") {
		t.Fatalf("skip lines = %v", report.Lines)
	}
}

func TestPlanCustomCommandsMapsAndReportsUnmappable(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "customcommands")
	created := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	writeLegacyLevelDB(t, dir, map[string]legacyCommand{
		"greet":  {Name: "greet", Response: "你好 {user}", AuthorID: "42", Created: created},
		"bad!":   {Name: "bad!", Response: "hi"},
		"help":   {Name: "help", Response: "hi"}, // v2 保留名
		"blank ": {Name: "blank", Response: "  "},
	})
	report, err := planCustomCommands(legacySource{path: dir, explicit: true})
	if err != nil {
		t.Fatalf("planCustomCommands: %v", err)
	}
	if report.Total != 4 || report.Mapped != 1 || report.Unmapped != 3 || report.Skipped != 0 {
		t.Fatalf("report = %+v", report)
	}
	if len(report.Writes) != 1 {
		t.Fatalf("writes = %+v", report.Writes)
	}
	write := report.Writes[0]
	if write.Namespace != typeCustomCommands || !strings.HasPrefix(write.Key, "rule:cc-legacy-") {
		t.Fatalf("write = %+v", write)
	}
	var rule customcommands.Rule
	if err := jsonx.Unmarshal(write.Value, &rule); err != nil {
		t.Fatalf("decode rule: %v", err)
	}
	if rule.ID != strings.TrimPrefix(write.Key, "rule:") {
		t.Fatalf("rule ID %q does not match key %q", rule.ID, write.Key)
	}
	if rule.Name != "greet" || rule.Response != "你好 {user}" || rule.CreatedBy != "42" || !rule.CreatedAt.Equal(created) {
		t.Fatalf("rule = %+v", rule)
	}
}

func TestPlanCustomCommandsDeduplicatesNormalizedNames(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "customcommands")
	writeLegacyLevelDB(t, dir, map[string]legacyCommand{
		"/greet": {Name: "/greet", Response: "first"},
		"greet":  {Name: "greet", Response: "second"},
	})
	report, err := planCustomCommands(legacySource{path: dir, explicit: true})
	if err != nil {
		t.Fatalf("planCustomCommands: %v", err)
	}
	if report.Total != 2 || report.Mapped != 1 || report.Unmapped != 0 || report.Skipped != 1 {
		t.Fatalf("report = %+v", report)
	}
	if len(report.Writes) != 1 {
		t.Fatalf("writes = %+v", report.Writes)
	}
	var rule customcommands.Rule
	if err := jsonx.Unmarshal(report.Writes[0].Value, &rule); err != nil {
		t.Fatalf("decode rule: %v", err)
	}
	// 排序后 "/greet" 在 "greet" 之前，保留先出现的规则。
	if rule.Name != "greet" || rule.Response != "first" {
		t.Fatalf("dedupe kept %+v, want first rule", rule)
	}
}

func TestPlanAutoresponderMapsAndReportsUnmappable(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "autoresponder")
	created := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	writeLegacyLevelDB(t, dir, legacyAutoresponderState{
		NextID: 8,
		Rules: []autoresponder.LegacyRule{
			{ID: "1", Keyword: "hello", Response: "hi", Mode: 0, CreatedAt: created, AuthorID: "1", Cooldown: 5},
			{ID: "2", Keyword: "ping", Response: "pong", Mode: 1},
			{ID: "3", Keyword: "!", Response: "bang", Mode: 2},
			{ID: "4", Keyword: "^hi$", Response: "hello", Mode: 3},
			{ID: "5", Keyword: "[", Response: "bad", Mode: 3},
			{ID: "6", Keyword: "bad", Response: "bad", Mode: 9},
			{ID: "7", Keyword: "  ", Response: "x", Mode: 0},
		},
	})
	report, err := planAutoresponder(legacySource{path: dir, explicit: true})
	if err != nil {
		t.Fatalf("planAutoresponder: %v", err)
	}
	if report.Total != 7 || report.Mapped != 4 || report.Unmapped != 3 || report.Skipped != 0 {
		t.Fatalf("report = %+v", report)
	}
	modes := make(map[autoresponder.Mode]string, len(report.Writes))
	for _, write := range report.Writes {
		if write.Namespace != typeAutoresponder || !strings.HasPrefix(write.Key, "rule:auto-legacy-") {
			t.Fatalf("write = %+v", write)
		}
		var rule autoresponder.Rule
		if err := jsonx.Unmarshal(write.Value, &rule); err != nil {
			t.Fatalf("decode rule: %v", err)
		}
		if rule.ID != strings.TrimPrefix(write.Key, "rule:") {
			t.Fatalf("rule ID %q does not match key %q", rule.ID, write.Key)
		}
		if !rule.Enabled {
			t.Fatalf("v1 rules have no disabled state, want Enabled: %+v", rule)
		}
		modes[rule.Mode] = rule.Pattern
		if rule.Mode == autoresponder.ModeExact && (rule.CooldownSeconds != 5 || rule.CreatedBy != "1" || !rule.CreatedAt.Equal(created)) {
			t.Fatalf("exact rule metadata = %+v", rule)
		}
	}
	wantModes := map[autoresponder.Mode]string{
		autoresponder.ModeExact:    "hello",
		autoresponder.ModeContains: "ping",
		autoresponder.ModePrefix:   "!",
		autoresponder.ModeRegex:    "^hi$",
	}
	if !maps.Equal(modes, wantModes) {
		t.Fatalf("modes = %v, want %v", modes, wantModes)
	}
	foundNextIDNote := false
	for _, line := range report.Lines {
		if strings.Contains(line, "next_id=8") {
			foundNextIDNote = true
		}
	}
	if !foundNextIDNote {
		t.Fatalf("missing next_id note: %v", report.Lines)
	}
}

func TestPlanLegacyMalformedSnapshots(t *testing.T) {
	cases := []struct {
		name string
		plan func(legacySource) (*legacyReport, error)
	}{
		{typeWelcome, planWelcome},
		{typeCustomCommands, planCustomCommands},
		{typeAutoresponder, planAutoresponder},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), tc.name)
			writeLegacyLevelDBRaw(t, dir, []byte(`{"broken":`))
			report, err := tc.plan(legacySource{path: dir, explicit: true})
			if err != nil {
				t.Fatalf("malformed snapshot should be reported, not fatal: %v", err)
			}
			if report.Total != 1 || report.Mapped != 0 || report.Unmapped != 1 {
				t.Fatalf("report = %+v", report)
			}
			if len(report.Lines) != 1 || !strings.Contains(report.Lines[0], "快照无法解析") ||
				!strings.Contains(report.Lines[0], dir) {
				t.Fatalf("lines = %v", report.Lines)
			}
			err = legacyUnmappedError([]*legacyReport{report})
			if err == nil || !strings.Contains(err.Error(), tc.name+"=1") {
				t.Fatalf("unmapped error = %v", err)
			}
		})
	}
}

func TestWriteLegacyReportsKeepsExistingUntilForced(t *testing.T) {
	ctx := context.Background()
	store := state.NewMemory()
	if err := store.Put(ctx, typeWelcome, "global:welcome", []byte("v2 欢迎")); err != nil {
		t.Fatalf("seed v2 state: %v", err)
	}
	report := &legacyReport{Type: typeWelcome, Writes: []legacyWrite{
		{Namespace: typeWelcome, Key: "global:welcome", Value: []byte("v1 欢迎"), Record: "global"},
		{Namespace: typeWelcome, Key: "global:enabled", Value: []byte("true"), Record: "global"},
	}}
	counts, err := writeLegacyReports(ctx, store, []*legacyReport{report}, false)
	if err != nil {
		t.Fatalf("writeLegacyReports: %v", err)
	}
	if report.Conflicts != 1 || counts[typeWelcome] != 1 {
		t.Fatalf("conflicts=%d counts=%v lines=%v", report.Conflicts, counts, report.Lines)
	}
	got, _ := store.Get(ctx, typeWelcome, "global:welcome")
	if string(got) != "v2 欢迎" {
		t.Fatalf("default write must keep v2 value, got %q", got)
	}
	got, _ = store.Get(ctx, typeWelcome, "global:enabled")
	if string(got) != "true" {
		t.Fatalf("non-conflicting key not written: %q", got)
	}
	if !containsLine(report.Lines, "conflict: welcome/global:welcome") {
		t.Fatalf("missing conflict line: %v", report.Lines)
	}

	counts, err = writeLegacyReports(ctx, store, []*legacyReport{report}, true)
	if err != nil {
		t.Fatalf("forced writeLegacyReports: %v", err)
	}
	if report.Conflicts != 0 || counts[typeWelcome] != 1 {
		t.Fatalf("forced conflicts=%d counts=%v", report.Conflicts, counts)
	}
	got, _ = store.Get(ctx, typeWelcome, "global:welcome")
	if string(got) != "v1 欢迎" {
		t.Fatalf("-force should overwrite, got %q", got)
	}

	onlyConflict := &legacyReport{Type: typeWelcome, Writes: []legacyWrite{
		{Namespace: typeWelcome, Key: "global:welcome", Value: []byte("v1 新值"), Record: "global"},
	}}
	counts, err = writeLegacyReports(ctx, store, []*legacyReport{onlyConflict}, false)
	if err != nil {
		t.Fatalf("conflict-only write: %v", err)
	}
	if counts[typeWelcome] != 0 || onlyConflict.Conflicts != 1 {
		t.Fatalf("conflict-only counts=%v conflicts=%d", counts, onlyConflict.Conflicts)
	}
}

func containsLine(lines []string, want string) bool {
	for _, line := range lines {
		if strings.Contains(line, want) {
			return true
		}
	}
	return false
}

func TestJobReportIsUnmapped(t *testing.T) {
	report := jobLegacyReport()
	if report.Total != 1 || report.Unmapped != 1 || report.Mapped != 0 {
		t.Fatalf("job report = %+v", report)
	}
	if len(report.Lines) != 1 || !strings.Contains(report.Lines[0], "/job") ||
		!strings.Contains(report.Lines[0], "不能从配置导入") {
		t.Fatalf("job lines = %v", report.Lines)
	}
	if err := legacyUnmappedError([]*legacyReport{report}); err != nil {
		t.Fatalf("synthetic job report must not fail the run: %v", err)
	}
}

func TestRunDryRunReportsLegacyPlans(t *testing.T) {
	f := newLegacyFixture(t)
	stdout, stderr, err := runImportCLI(t, f.args("-dry-run")...)
	if err != nil {
		t.Fatalf("dry-run: %v (stderr=%s)", err, stderr)
	}
	for _, want := range []string{
		"account=t/p/a types=permission,acl,welcome,customcommands,autoresponder",
		"type=welcome total=2 mapped=2 unmapped=0 skipped=0",
		"plan: namespace=welcome key=global:welcome",
		"plan: namespace=welcome key=chat:g1:farewell_enabled",
		"type=customcommands total=1 mapped=1 unmapped=0 skipped=0",
		"plan: namespace=customcommands key=rule:cc-legacy-",
		"type=autoresponder total=1 mapped=1 unmapped=0 skipped=0",
		"plan: namespace=autoresponder key=rule:auto-legacy-",
		"type=job total=1 mapped=0 unmapped=1 skipped=0",
		"unmapped: v1 的定时任务",
		"dry-run: no state written",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("dry-run report missing %q:\n%s", want, stdout)
		}
	}
	if entries, err := filepath.Glob(filepath.Join(f.stateDir, "*.json")); err != nil || len(entries) != 0 {
		t.Fatalf("dry-run wrote state files: %v %v", entries, err)
	}
}

func TestRunImportsLegacyIdempotently(t *testing.T) {
	f := newLegacyFixture(t)
	ctx := context.Background()
	store, err := filestore.Open(filestore.Config{Dir: f.stateDir})
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	sentinel := []byte(`{"id":"auto-user","mode":"exact","pattern":"keep","reply":"keep","enabled":true}`)
	if err := state.Scoped(store, "t/p/a").Put(ctx, typeAutoresponder, "rule:auto-user", sentinel); err != nil {
		t.Fatalf("seed unrelated state: %v", err)
	}

	firstOut, firstErrOut, err := runImportCLI(t, f.args()...)
	if err != nil {
		t.Fatalf("first import: %v (stderr=%s)", err, firstErrOut)
	}
	first := readStateSnapshot(t, f.stateDir, "permission", "acl", typeWelcome, typeCustomCommands, typeAutoresponder)
	secondOut, secondErrOut, err := runImportCLI(t, f.args()...)
	if err != nil {
		t.Fatalf("second import: %v (stderr=%s)", err, secondErrOut)
	}
	second := readStateSnapshot(t, f.stateDir, "permission", "acl", typeWelcome, typeCustomCommands, typeAutoresponder)
	if firstOut != secondOut {
		t.Fatalf("rerun output changed:\nfirst:\n%s\nsecond:\n%s", firstOut, secondOut)
	}
	if !maps.Equal(first, second) {
		t.Fatalf("rerun changed state:\nfirst=%v\nsecond=%v", first, second)
	}
	if !strings.Contains(firstOut, "welcome=2 customcommands=1 autoresponder=1") {
		t.Fatalf("summary missing legacy counts:\n%s", firstOut)
	}
	if !strings.Contains(firstOut, "permissions=1") || !strings.Contains(firstOut, "acl_users=1") {
		t.Fatalf("summary lost permission/acl counts:\n%s", firstOut)
	}
	if string(first[typeWelcome+"/global:welcome"]) != "全局欢迎 {user}" {
		t.Fatalf("global welcome = %q", first[typeWelcome+"/global:welcome"])
	}
	if string(first[typeWelcome+"/chat:g1:farewell_enabled"]) != "true" {
		t.Fatalf("chat farewell flag = %q", first[typeWelcome+"/chat:g1:farewell_enabled"])
	}
	if string(first[typeAutoresponder+"/rule:auto-user"]) != string(sentinel) {
		t.Fatalf("unrelated v2 state was modified: %q", first[typeAutoresponder+"/rule:auto-user"])
	}

	var customRule customcommands.Rule
	foundCustom := false
	var autoRule autoresponder.Rule
	foundAuto := false
	for key, value := range first {
		if strings.HasPrefix(key, typeCustomCommands+"/rule:cc-legacy-") {
			if err := jsonx.Unmarshal([]byte(value), &customRule); err != nil {
				t.Fatalf("decode customcommands state: %v", err)
			}
			foundCustom = true
		}
		if strings.HasPrefix(key, typeAutoresponder+"/rule:auto-legacy-") {
			if err := jsonx.Unmarshal([]byte(value), &autoRule); err != nil {
				t.Fatalf("decode autoresponder state: %v", err)
			}
			foundAuto = true
		}
	}
	if !foundCustom || customRule.Name != "greet" || customRule.Response != "你好 {user}" {
		t.Fatalf("customcommands state = %+v found=%v", customRule, foundCustom)
	}
	if !foundAuto || autoRule.Pattern != "ping" || autoRule.Mode != autoresponder.ModeContains {
		t.Fatalf("autoresponder state = %+v found=%v", autoRule, foundAuto)
	}
}

func TestRunTypesFiltering(t *testing.T) {
	f := newLegacyFixture(t)

	t.Run("welcome only", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "absent.db")
		stateDir := filepath.Join(t.TempDir(), "state")
		stdout, stderr, err := runImportCLI(t,
			"-types", "welcome",
			"-db", dbPath,
			"-account", "t/p/a",
			"-state-dir", stateDir,
			"-v1-kv-root", f.root,
		)
		if err != nil {
			t.Fatalf("welcome-only import: %v (stderr=%s)", err, stderr)
		}
		for _, unwanted := range []string{"type=customcommands", "type=autoresponder", "type=job", "type=permission"} {
			if strings.Contains(stdout, unwanted) {
				t.Fatalf("welcome-only output contains %q:\n%s", unwanted, stdout)
			}
		}
		if !strings.Contains(stdout, "acl_mode=not-selected") ||
			!strings.Contains(stdout, "welcome=2 customcommands=0 autoresponder=0") {
			t.Fatalf("welcome-only summary:\n%s", stdout)
		}
		if _, err := os.Stat(dbPath); !os.IsNotExist(err) {
			t.Fatalf("welcome-only import must not open/create the v1 SQLite db: %v", err)
		}
		snapshot := readStateSnapshot(t, stateDir, typeWelcome, typeCustomCommands, typeAutoresponder)
		if len(snapshot) != 6 {
			t.Fatalf("welcome-only state = %v", snapshot)
		}
		for key := range snapshot {
			if !strings.HasPrefix(key, typeWelcome+"/") {
				t.Fatalf("unexpected namespace written: %q", key)
			}
		}
	})

	t.Run("permission only", func(t *testing.T) {
		stateDir := filepath.Join(t.TempDir(), "state")
		stdout, stderr, err := runImportCLI(t,
			"-types", "permission",
			"-db", f.dbPath,
			"-account", "t/p/a",
			"-state-dir", stateDir,
		)
		if err != nil {
			t.Fatalf("permission-only import: %v (stderr=%s)", err, stderr)
		}
		if strings.Contains(stdout, "type=welcome") || strings.Contains(stdout, "type=job") {
			t.Fatalf("permission-only output contains legacy data:\n%s", stdout)
		}
		if !strings.Contains(stdout, "users=1") ||
			!strings.Contains(stdout, "welcome=0 customcommands=0 autoresponder=0") {
			t.Fatalf("permission-only summary:\n%s", stdout)
		}
		snapshot := readStateSnapshot(t, stateDir, "permission", "acl", typeWelcome)
		if len(snapshot) != 1 || snapshot["permission/user:u1"] == "" {
			t.Fatalf("permission-only state = %v", snapshot)
		}
	})

	t.Run("missing kv under root is not fatal", func(t *testing.T) {
		emptyRoot := t.TempDir()
		stdout, stderr, err := runImportCLI(t,
			"-types", "welcome",
			"-account", "t/p/a",
			"-state-dir", filepath.Join(t.TempDir(), "state"),
			"-v1-kv-root", emptyRoot,
			"-dry-run",
		)
		if err != nil {
			t.Fatalf("missing subdir should be reported, not fatal: %v (stderr=%s)", err, stderr)
		}
		if !strings.Contains(stdout, "未找到 v1 welcome 数据目录") ||
			!strings.Contains(stdout, "type=welcome total=0 mapped=0 unmapped=0 skipped=0") {
			t.Fatalf("missing subdir report:\n%s", stdout)
		}
	})
}

func TestRunExplicitMissingKVFails(t *testing.T) {
	t.Run("missing override", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "does-not-exist")
		_, _, err := runImportCLI(t,
			"-types", "welcome",
			"-account", "t/p/a",
			"-state-dir", filepath.Join(t.TempDir(), "state"),
			"-v1-welcome-kv", missing,
			"-dry-run",
		)
		if err == nil || !strings.Contains(err.Error(), "v1 welcome kv") {
			t.Fatalf("explicit missing kv error = %v", err)
		}
	})

	t.Run("missing root", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "does-not-exist")
		_, _, err := runImportCLI(t,
			"-types", "welcome",
			"-account", "t/p/a",
			"-state-dir", filepath.Join(t.TempDir(), "state"),
			"-v1-kv-root", missing,
			"-dry-run",
		)
		if err == nil || !strings.Contains(err.Error(), "v1 kv root") {
			t.Fatalf("missing kv root error = %v", err)
		}
	})
}

func TestRunMalformedSnapshotFailsAfterReporting(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "v1")
	writeLegacyLevelDBRaw(t, filepath.Join(root, "welcome"), []byte(`{"broken":`))
	stateDir := filepath.Join(base, "state")
	stdout, stderr, err := runImportCLI(t,
		"-types", "welcome",
		"-account", "t/p/a",
		"-state-dir", stateDir,
		"-v1-kv-root", root,
	)
	if err == nil || !strings.Contains(err.Error(), "welcome=1") || !strings.Contains(err.Error(), "无法映射") {
		t.Fatalf("malformed snapshot error = %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, "type=welcome total=1 mapped=0 unmapped=1 skipped=0") ||
		!strings.Contains(stdout, "快照无法解析") {
		t.Fatalf("malformed snapshot report:\n%s", stdout)
	}
	snapshot := readStateSnapshot(t, stateDir, typeWelcome)
	if len(snapshot) != 0 {
		t.Fatalf("malformed snapshot must not write partial welcome state: %v", snapshot)
	}
}

func TestRunForceOverwritesConflictingWelcome(t *testing.T) {
	f := newLegacyFixture(t)
	ctx := context.Background()
	store, err := filestore.Open(filestore.Config{Dir: f.stateDir})
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	if err := state.Scoped(store, "t/p/a").Put(ctx, typeWelcome, "global:welcome", []byte("v2 手工欢迎")); err != nil {
		t.Fatalf("seed conflicting welcome: %v", err)
	}

	stdout, stderr, err := runImportCLI(t, f.args("-types", "welcome")...)
	if err != nil {
		t.Fatalf("import without -force: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, "conflict: welcome/global:welcome") {
		t.Fatalf("missing conflict report:\n%s", stdout)
	}
	if got := readStateSnapshot(t, f.stateDir, typeWelcome)[typeWelcome+"/global:welcome"]; got != "v2 手工欢迎" {
		t.Fatalf("default import must keep v2 value, got %q", got)
	}

	stdout, stderr, err = runImportCLI(t, f.args("-types", "welcome", "-force")...)
	if err != nil {
		t.Fatalf("import with -force: %v (stderr=%s)", err, stderr)
	}
	if strings.Contains(stdout, "conflict: welcome/global:welcome") {
		t.Fatalf("-force still reports the key as conflict:\n%s", stdout)
	}
	if got := readStateSnapshot(t, f.stateDir, typeWelcome)[typeWelcome+"/global:welcome"]; got != "全局欢迎 {user}" {
		t.Fatalf("-force should write the v1 value, got %q", got)
	}
}

// legacyFileStamp 记录 v1 数据库文件的内容、大小与 mtime。
type legacyFileStamp struct {
	size    int64
	modTime time.Time
	body    string
}

func fingerprintLegacyDir(t *testing.T, dir string) map[string]legacyFileStamp {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read v1 dir: %v", err)
	}
	out := make(map[string]legacyFileStamp, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		info, err := entry.Info()
		if err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		out[entry.Name()] = legacyFileStamp{size: info.Size(), modTime: info.ModTime(), body: fmt.Sprintf("%x", body)}
	}
	return out
}

func TestReadOnlyKVOpenDoesNotModifyV1Data(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "welcome")
	writeLegacyLevelDB(t, dir, map[string]*legacyGroupConfig{
		legacyGlobalGroupID: {WelcomeMessage: "全局欢迎 {user}", WelcomeEnabled: true, WelcomeSet: true},
	})
	before := fingerprintLegacyDir(t, dir)
	report, err := planWelcome(legacySource{path: dir, explicit: true})
	if err != nil {
		t.Fatalf("planWelcome: %v", err)
	}
	if report.Mapped != 1 || len(report.Writes) != 2 {
		t.Fatalf("report = %+v", report)
	}
	after := fingerprintLegacyDir(t, dir)
	if !maps.Equal(before, after) {
		t.Fatalf("read-only import modified v1 data:\nbefore=%v\nafter=%v", before, after)
	}
}
