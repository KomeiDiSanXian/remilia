package messagelog

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

var fixedMessageLogTestNow = time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC)

type emitter struct{ texts []string }

func (e *emitter) Emit(_ context.Context, eff effect.Effect) error {
	for _, seg := range eff.Message.Segments {
		e.texts = append(e.texts, seg.Text)
	}
	return nil
}

func (e *emitter) reply() string { return strings.Join(e.texts, "\n") }

func ev(text string, role event.GroupRole) event.Event {
	return evID("e", text, role)
}

func evID(id, text string, role event.GroupRole) event.Event {
	return event.Event{
		ID: id, DedupKey: "d/" + id, Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: "g", IsGroup: true}, Sender: event.User{ID: "u", GroupRole: role},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func evInChat(id, chat, text string) event.Event {
	e := evID(id, text, event.GroupRoleMember)
	e.Chat.ID = chat
	return e
}

func startHost(t *testing.T, cfg map[string]any) (*engine.Engine, *plugin.Host, *emitter) {
	t.Helper()
	reg := plugin.NewRegistry()
	if err := reg.Register(permission.New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: state.NewMemory(),
		Config: map[string]map[string]any{"messagelog": cfg, "permission": {"admins": []any{"u"}}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	return eng, h, &emitter{}
}

func process(t *testing.T, eng *engine.Engine, em *emitter, e event.Event) {
	t.Helper()
	if err := eng.Process(engine.WithEmitter(context.Background(), em), e); err != nil {
		t.Fatalf("Process: %v", err)
	}
}

func TestMessageLogWritesAndTails(t *testing.T) {
	dir := t.TempDir()
	eng, _, em := startHost(t, map[string]any{"dir": dir})

	process(t, eng, em, ev("hello", event.GroupRoleMember))
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("dir = %v %v", entries, err)
	}
	found := false
	for _, entry := range entries {
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", entry.Name(), err)
		}
		if strings.Contains(string(raw), `"text":"hello"`) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("log does not contain hello: %v", entries)
	}

	em.texts = nil
	process(t, eng, em, ev("/msglog tail 5", event.GroupRoleMember))
	if !strings.Contains(em.reply(), "hello") {
		t.Fatalf("tail = %+v", em.texts)
	}
}

func TestMessageLogTailHonorsCount(t *testing.T) {
	eng, _, em := startHost(t, map[string]any{"dir": t.TempDir()})
	process(t, eng, em, evID("m1", "first", event.GroupRoleMember))
	process(t, eng, em, evID("m2", "second", event.GroupRoleMember))
	process(t, eng, em, evID("m3", "third", event.GroupRoleMember))

	em.texts = nil
	process(t, eng, em, evID("cmd", "/msglog tail 1", event.GroupRoleMember))
	reply := em.reply()
	if !strings.Contains(reply, "third") {
		t.Fatalf("tail 1 = %q", reply)
	}
	if strings.Contains(reply, "first") || strings.Contains(reply, "second") {
		t.Fatalf("tail 1 returned more than one record: %q", reply)
	}
}

func TestMessageLogQueryAndStatsCommands(t *testing.T) {
	eng, _, em := startHost(t, map[string]any{"dir": t.TempDir()})
	process(t, eng, em, evInChat("g1msg", "g1", "hello from g1"))

	em.texts = nil
	process(t, eng, em, evInChat("q1", "g", "/msglog query chat=g1"))
	if !strings.Contains(em.reply(), "hello from g1") {
		t.Fatalf("query = %q", em.reply())
	}

	em.texts = nil
	process(t, eng, em, evInChat("q2", "g", "/msglog stats"))
	if !strings.Contains(em.reply(), "总计：") {
		t.Fatalf("stats = %q", em.reply())
	}
}

func TestMessageLogCommandRejectsBadFilter(t *testing.T) {
	eng, _, em := startHost(t, map[string]any{"dir": t.TempDir()})
	for _, command := range []string{"/msglog query nope=1", "/msglog tail many", "/msglog bogus"} {
		em.texts = nil
		process(t, eng, em, evID("bad", command, event.GroupRoleMember))
		reply := em.reply()
		if !strings.Contains(reply, "用法") {
			t.Fatalf("%s reply = %q", command, reply)
		}
	}
}

func TestMessageLogSetupRetention(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "2000-01-01.jsonl")
	if err := os.WriteFile(old, []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("write old: %v", err)
	}
	startHost(t, map[string]any{"dir": dir})
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old file was not removed at setup: %v", err)
	}
}

func TestMessageLogSQLiteHostIntegration(t *testing.T) {
	dir := t.TempDir()
	eng, h, em := startHost(t, map[string]any{"dir": dir, "backend": "sqlite"})
	process(t, eng, em, evID("s1", "sqlite one", event.GroupRoleMember))
	process(t, eng, em, evID("s2", "sqlite two", event.GroupRoleMember))

	if _, err := os.Stat(filepath.Join(dir, "messages.db")); err != nil {
		t.Fatalf("sqlite db missing: %v", err)
	}
	instance, ok := h.Get("messagelog")
	if !ok {
		t.Fatal("messagelog instance missing")
	}
	p, ok := instance.(*Plugin)
	if !ok || p.backend != backendSQLite {
		t.Fatalf("instance = %T %+v", instance, instance)
	}

	em.texts = nil
	process(t, eng, em, evID("s3", "/msglog tail 1", event.GroupRoleMember))
	reply := em.reply()
	if !strings.Contains(reply, "sqlite two") || strings.Contains(reply, "sqlite one") {
		t.Fatalf("sqlite tail = %q", reply)
	}
}

func TestParseQueryArgs(t *testing.T) {
	date := func(month, day int) time.Time {
		return time.Date(2026, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	}
	tests := []struct {
		name    string
		args    []string
		want    queryFilter
		wantErr bool
	}{
		{
			name: "defaults",
			args: nil,
			want: queryFilter{Limit: defaultQueryLimit},
		},
		{
			name: "all filters",
			args: []string{"chat=g1", "user=u1", "event=e1", "kw=Hello", "since=2026-12-01", "until=2026-12-02", "limit=5"},
			want: queryFilter{
				ChatID: "g1", UserID: "u1", EventID: "e1", Keyword: "Hello",
				Since: date(12, 1), Until: date(12, 3), Limit: 5,
			},
		},
		{
			name: "rfc3339 normalizes to utc",
			args: []string{"since=2026-12-01T08:00:00+08:00"},
			want: queryFilter{Since: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), Limit: defaultQueryLimit},
		},
		{
			name: "limit is clamped",
			args: []string{"limit=1000"},
			want: queryFilter{Limit: maxQueryLimit},
		},
		{name: "unknown key", args: []string{"nope=1"}, wantErr: true},
		{name: "not key value", args: []string{"chat"}, wantErr: true},
		{name: "empty chat", args: []string{"chat="}, wantErr: true},
		{name: "bad limit", args: []string{"limit=0"}, wantErr: true},
		{name: "non numeric limit", args: []string{"limit=many"}, wantErr: true},
		{name: "bad time", args: []string{"since=tomorrow"}, wantErr: true},
		{name: "reversed range", args: []string{"since=2026-12-03", "until=2026-12-01"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseQueryArgs(tt.args)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("parseQueryArgs(%v) = %+v, want error", tt.args, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseQueryArgs(%v): %v", tt.args, err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("parseQueryArgs(%v) = %+v, want %+v", tt.args, got, tt.want)
			}
		})
	}
}

func TestParseTailArgs(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		want    int
		wantErr bool
	}{
		{name: "default", args: nil, want: defaultQueryLimit},
		{name: "explicit", args: []string{"7"}, want: 7},
		{name: "clamped", args: []string{"1000"}, want: maxQueryLimit},
		{name: "zero", args: []string{"0"}, wantErr: true},
		{name: "not a number", args: []string{"many"}, wantErr: true},
		{name: "too many", args: []string{"1", "2"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseTailArgs(tt.args)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("parseTailArgs(%v) = %d, want error", tt.args, got)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("parseTailArgs(%v) = %d, %v; want %d", tt.args, got, err, tt.want)
			}
		})
	}
}

func TestParseStatsArgs(t *testing.T) {
	f, err := parseStatsArgs(nil)
	if err != nil || !f.Since.IsZero() || f.Top != 0 || f.Words {
		t.Fatalf("parseStatsArgs(nil) = %+v, %v", f, err)
	}
	f, err = parseStatsArgs([]string{"since=2026-12-01"})
	if err != nil {
		t.Fatalf("parseStatsArgs: %v", err)
	}
	if want := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC); !f.Since.Equal(want) {
		t.Fatalf("since = %v, want %v", f.Since, want)
	}
	f, err = parseStatsArgs([]string{"top=3", "words=1"})
	if err != nil || f.Top != 3 || !f.Words {
		t.Fatalf("parseStatsArgs(top/words) = %+v, %v", f, err)
	}
	f, err = parseStatsArgs([]string{"top=999"})
	if err != nil || f.Top != maxStatsTop {
		t.Fatalf("parseStatsArgs(top clamp) = %+v, %v", f, err)
	}
	for _, arg := range []string{"until=2026-12-01", "since=", "since=bad", "top=0", "top=x", "words=maybe", "bogus"} {
		if _, err := parseStatsArgs([]string{arg}); err == nil {
			t.Fatalf("parseStatsArgs(%q) accepted invalid filter", arg)
		}
	}
}

func TestRecordFromEventAttachmentMetadata(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	e := event.Event{
		ID: "ev1", NativeID: "native-1", Kind: event.KindGroupMessage,
		Chat: event.Chat{ID: "g1"}, Sender: event.User{ID: "u1"},
		Segments: []event.Segment{
			{Type: event.SegmentText, Text: "look"},
			{Type: event.SegmentImage, URL: "https://x/a.png", MIME: "image/png", Name: "a.png", Size: 123, MediaID: "media-1"},
			{Type: event.SegmentFile, URL: "https://x/b.pdf", MIME: "application/pdf", Name: "b.pdf", Size: 456},
			{Type: event.SegmentReply, ReplyToID: "r1"},
		},
	}
	rec := recordFromEvent(e, now)
	if rec.EventID != "ev1" || rec.NativeID != "native-1" || rec.Direction != directionIn {
		t.Fatalf("record = %+v", rec)
	}
	if rec.Text != "look" || !rec.Time.Equal(now) {
		t.Fatalf("record text/time = %q %v", rec.Text, rec.Time)
	}
	want := []attachment{
		{Type: "image", URL: "https://x/a.png", MIME: "image/png", Name: "a.png", Size: 123, MediaID: "media-1"},
		{Type: "file", URL: "https://x/b.pdf", MIME: "application/pdf", Name: "b.pdf", Size: 456},
	}
	if !reflect.DeepEqual(rec.Attachments, want) {
		t.Fatalf("attachments = %+v, want %+v", rec.Attachments, want)
	}
}

func TestJSONLTailHonorsCount(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	st, err := newJSONLStore(dir, 7, func() time.Time { return now })
	if err != nil {
		t.Fatalf("newJSONLStore: %v", err)
	}
	defer func() { _ = st.Close() }()
	for i := 1; i <= 5; i++ {
		rec := record{
			Time: now.Add(time.Duration(i) * time.Minute), EventID: "e" + strconv.Itoa(i),
			ChatID: "g", UserID: "u", Kind: "group_message", Text: "m" + strconv.Itoa(i),
		}
		if err := st.Append(context.Background(), rec); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	for _, tt := range []struct {
		n    int
		want []string
	}{
		{2, []string{"m4", "m5"}},
		{100, []string{"m1", "m2", "m3", "m4", "m5"}},
		{1, []string{"m5"}},
	} {
		recs, err := st.Tail(context.Background(), tt.n)
		if err != nil {
			t.Fatalf("Tail(%d): %v", tt.n, err)
		}
		if got := textsOf(recs); !reflect.DeepEqual(got, tt.want) {
			t.Fatalf("Tail(%d) = %v, want %v", tt.n, got, tt.want)
		}
	}
}

func TestJSONLQuerySkipsCorruptLines(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	st, err := newJSONLStore(dir, 7, func() time.Time { return now })
	if err != nil {
		t.Fatalf("newJSONLStore: %v", err)
	}
	defer func() { _ = st.Close() }()
	good, err := jsonx.Marshal(record{Time: now, EventID: "e1", ChatID: "g", UserID: "u", Text: "good"})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	path := filepath.Join(dir, now.Format(dayFormat)+".jsonl")
	content := string(good) + "\n{broken\n" + string(good) + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	recs, err := st.Query(context.Background(), queryFilter{Limit: 10})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("Query returned %d records, want 2", len(recs))
	}
}

// TestJSONLReverseScanLargeFile 覆盖跨 64KiB 块的反向扫描与半行处理。
func TestJSONLReverseScanLargeFile(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	st, err := newJSONLStore(dir, 7, func() time.Time { return now })
	if err != nil {
		t.Fatalf("newJSONLStore: %v", err)
	}
	defer func() { _ = st.Close() }()
	const total = 5000
	for i := range total {
		rec := record{
			Time: now.Add(time.Duration(i) * time.Second), EventID: "e" + strconv.Itoa(i),
			ChatID: "g", UserID: "u", Kind: "group_message", Text: "m" + strconv.Itoa(i),
		}
		if err := st.Append(context.Background(), rec); err != nil {
			t.Fatalf("Append(%d): %v", i, err)
		}
	}
	recs, err := st.Query(context.Background(), queryFilter{Limit: 3})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	want := []string{"m4997", "m4998", "m4999"}
	if got := textsOf(recs); !reflect.DeepEqual(got, want) {
		t.Fatalf("Query = %v, want %v", got, want)
	}
	tailed, err := st.Tail(context.Background(), 3)
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	if got := textsOf(tailed); !reflect.DeepEqual(got, want) {
		t.Fatalf("Tail = %v, want %v", got, want)
	}
}

type backendCase struct {
	name string
	open func(t *testing.T, now func() time.Time) historyStore
}

func storeBackends() []backendCase {
	return []backendCase{
		{
			name: "jsonl",
			open: func(t *testing.T, now func() time.Time) historyStore {
				t.Helper()
				st, err := newJSONLStore(t.TempDir(), 7, now)
				if err != nil {
					t.Fatalf("newJSONLStore: %v", err)
				}
				return st
			},
		},
		{
			name: "sqlite",
			open: func(t *testing.T, now func() time.Time) historyStore {
				t.Helper()
				st, err := newSQLiteStore(filepath.Join(t.TempDir(), "messages.db"), 7, now)
				if err != nil {
					t.Fatalf("newSQLiteStore: %v", err)
				}
				return st
			},
		},
	}
}

func textsOf(recs []record) []string {
	out := make([]string, 0, len(recs))
	for _, rec := range recs {
		out = append(out, rec.Text)
	}
	return out
}

func eventIDsOf(recs []record) []string {
	if len(recs) == 0 {
		return nil
	}
	out := make([]string, 0, len(recs))
	for _, rec := range recs {
		out = append(out, rec.EventID)
	}
	return out
}

func TestStoreAppendAndQuery(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	queryNow := base.AddDate(0, 0, 2).Add(2 * time.Hour)
	seeds := []record{
		{Time: base, EventID: "e1", ChatID: "g1", UserID: "u1", Kind: "group_message", Text: "hello world"},
		{Time: base.Add(time.Hour), EventID: "e2", ChatID: "g1", UserID: "u2", Kind: "group_message", Text: "hello again", Attachments: []attachment{
			{Type: "image", URL: "https://x/a.png", MIME: "image/png", Name: "a.png", Size: 123, MediaID: "media-1"},
		}},
		{Time: base.AddDate(0, 0, 1), EventID: "e3", ChatID: "g2", UserID: "u1", Kind: "private_message", Text: "other"},
		{Time: base.AddDate(0, 0, 2), EventID: "e4", ChatID: "g2", UserID: "u2", Kind: "group_message", Text: "HELLO upper"},
	}
	tests := []struct {
		name string
		f    queryFilter
		want []string
	}{
		{name: "all", f: queryFilter{Limit: 100}, want: []string{"e1", "e2", "e3", "e4"}},
		{name: "limit", f: queryFilter{Limit: 2}, want: []string{"e3", "e4"}},
		{name: "chat", f: queryFilter{ChatID: "g1", Limit: 20}, want: []string{"e1", "e2"}},
		{name: "user", f: queryFilter{UserID: "u1", Limit: 20}, want: []string{"e1", "e3"}},
		{name: "event", f: queryFilter{EventID: "e2", Limit: 20}, want: []string{"e2"}},
		{name: "keyword case insensitive", f: queryFilter{Keyword: "hello", Limit: 20}, want: []string{"e1", "e2", "e4"}},
		{name: "since date", f: queryFilter{Since: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC), Limit: 20}, want: []string{"e3", "e4"}},
		{name: "until date inclusive", f: queryFilter{Until: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC), Limit: 20}, want: []string{"e1", "e2"}},
		{
			name: "since and until",
			f:    queryFilter{Since: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC), Until: time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC), Limit: 20},
			want: []string{"e3"},
		},
		{name: "combined", f: queryFilter{ChatID: "g1", Keyword: "again", Limit: 20}, want: []string{"e2"}},
		{name: "no match", f: queryFilter{Keyword: "zzz", Limit: 20}, want: nil},
	}
	for _, backend := range storeBackends() {
		t.Run(backend.name, func(t *testing.T) {
			st := backend.open(t, func() time.Time { return queryNow })
			defer func() { _ = st.Close() }()
			for _, seed := range seeds {
				if err := st.Append(context.Background(), seed); err != nil {
					t.Fatalf("Append(%s): %v", seed.EventID, err)
				}
			}
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					recs, err := st.Query(context.Background(), tt.f)
					if err != nil {
						t.Fatalf("Query: %v", err)
					}
					if got := eventIDsOf(recs); !reflect.DeepEqual(got, tt.want) {
						t.Fatalf("Query = %v, want %v", got, tt.want)
					}
					for _, rec := range recs {
						if rec.Direction != directionIn {
							t.Fatalf("record %s direction = %q, want %q", rec.EventID, rec.Direction, directionIn)
						}
					}
				})
			}
			// 附件元数据在两种后端都可查询。
			recs, err := st.Query(context.Background(), queryFilter{EventID: "e2", Limit: 20})
			if err != nil {
				t.Fatalf("Query attachment: %v", err)
			}
			if len(recs) != 1 || len(recs[0].Attachments) != 1 {
				t.Fatalf("attachments = %+v", recs)
			}
			wantAtt := attachment{Type: "image", URL: "https://x/a.png", MIME: "image/png", Name: "a.png", Size: 123, MediaID: "media-1"}
			if recs[0].Attachments[0] != wantAtt {
				t.Fatalf("attachment = %+v, want %+v", recs[0].Attachments[0], wantAtt)
			}
			// 统计结果按数量降序，同数量按 ID 升序。
			stats, err := st.Stats(context.Background(), statsFilter{Since: base})
			if err != nil {
				t.Fatalf("Stats: %v", err)
			}
			if stats.Total != 4 {
				t.Fatalf("Stats.Total = %d, want 4", stats.Total)
			}
			if !reflect.DeepEqual(stats.Chats, []countRow{{ID: "g1", Count: 2}, {ID: "g2", Count: 2}}) {
				t.Fatalf("Stats.Chats = %+v", stats.Chats)
			}
			if !reflect.DeepEqual(stats.Users, []countRow{{ID: "u1", Count: 2}, {ID: "u2", Count: 2}}) {
				t.Fatalf("Stats.Users = %+v", stats.Users)
			}
		})
	}
}

func TestSQLitePersistsAcrossReopen(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	now := func() time.Time { return base }
	path := filepath.Join(t.TempDir(), "messages.db")
	st, err := newSQLiteStore(path, 7, now)
	if err != nil {
		t.Fatalf("newSQLiteStore: %v", err)
	}
	rec := record{
		Time: base, EventID: "e1", ChatID: "g1", UserID: "u1", Kind: "group_message", Text: "persisted",
		Attachments: []attachment{{Type: "image", Name: "a.png", Size: 7}},
	}
	if err := st.Append(context.Background(), rec); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := newSQLiteStore(path, 7, now)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	recs, err := reopened.Query(context.Background(), queryFilter{EventID: "e1", Limit: 20})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(recs) != 1 || recs[0].Text != "persisted" {
		t.Fatalf("reopened Query = %+v", recs)
	}
	if len(recs[0].Attachments) != 1 || recs[0].Attachments[0].Name != "a.png" {
		t.Fatalf("reopened attachments = %+v", recs[0].Attachments)
	}
}

func TestStoreRetentionDeletesRecordsAndAttachments(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	cutoff := retentionCutoff(now, 7)
	seeds := []record{
		{Time: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), EventID: "old1", ChatID: "g", UserID: "u", Text: "old1", Attachments: []attachment{{Type: "image", Name: "old.png"}}},
		{Time: time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC), EventID: "old2", ChatID: "g", UserID: "u", Text: "old2"},
		{Time: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC), EventID: "edge", ChatID: "g", UserID: "u", Text: "edge"},
		{Time: time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC), EventID: "new", ChatID: "g", UserID: "u", Text: "new"},
	}
	for _, backend := range storeBackends() {
		t.Run(backend.name, func(t *testing.T) {
			st := backend.open(t, func() time.Time { return now })
			defer func() { _ = st.Close() }()
			for _, seed := range seeds {
				if err := st.Append(context.Background(), seed); err != nil {
					t.Fatalf("Append(%s): %v", seed.EventID, err)
				}
			}
			removed, err := st.Cleanup(context.Background(), cutoff)
			if err != nil {
				t.Fatalf("Cleanup: %v", err)
			}
			if removed != 2 {
				t.Fatalf("Cleanup removed %d records, want 2", removed)
			}
			recs, err := st.Query(context.Background(), queryFilter{Limit: 100})
			if err != nil {
				t.Fatalf("Query: %v", err)
			}
			if got := eventIDsOf(recs); !reflect.DeepEqual(got, []string{"edge", "new"}) {
				t.Fatalf("after cleanup = %v, want [edge new]", got)
			}
			if got := textsOf(recs); !reflect.DeepEqual(got, []string{"edge", "new"}) {
				t.Fatalf("after cleanup texts = %v", got)
			}
			switch store := st.(type) {
			case *jsonlStore:
				if _, err := os.Stat(filepath.Join(store.dir, "2026-12-03.jsonl")); err != nil {
					t.Fatalf("boundary day file missing: %v", err)
				}
				for _, day := range []string{"2026-12-01", "2026-12-02"} {
					if _, err := os.Stat(filepath.Join(store.dir, day+".jsonl")); !os.IsNotExist(err) {
						t.Fatalf("%s day file still exists: %v", day, err)
					}
				}
			case *sqliteStore:
				var count int
				if err := store.db.QueryRow(`SELECT COUNT(*) FROM attachments`).Scan(&count); err != nil {
					t.Fatalf("count attachments: %v", err)
				}
				if count != 0 {
					t.Fatalf("attachments after cleanup = %d, want 0", count)
				}
			}
		})
	}
}

type manualRetentionTicker struct {
	ticks   chan time.Time
	stopped chan struct{}
	once    sync.Once
}

func newManualRetentionTicker() *manualRetentionTicker {
	return &manualRetentionTicker{ticks: make(chan time.Time, 8), stopped: make(chan struct{})}
}

func (m *manualRetentionTicker) source(time.Duration) (<-chan time.Time, func()) {
	return m.ticks, func() { m.once.Do(func() { close(m.stopped) }) }
}

func (m *manualRetentionTicker) Tick() {
	m.ticks <- time.Time{}
}

func (m *manualRetentionTicker) Stopped() <-chan struct{} {
	return m.stopped
}

func TestRetentionLoopStopsOnClose(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	st, err := newJSONLStore(dir, 1, clock)
	if err != nil {
		t.Fatalf("newJSONLStore: %v", err)
	}
	ticker := newManualRetentionTicker()
	p := &Plugin{
		backend:           backendJSONL,
		retention:         1,
		retentionInterval: time.Hour,
		now:               clock,
		logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
		store:             st,
		newTicker:         ticker.source,
	}
	var runs atomic.Int64
	ran := make(chan struct{}, 1)
	p.onRetention = func() {
		runs.Add(1)
		select {
		case ran <- struct{}{}:
		default:
		}
	}

	old := filepath.Join(dir, "2000-01-01.jsonl")
	if err := os.WriteFile(old, []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("write old: %v", err)
	}
	p.startRetention(context.Background())
	ticker.Tick()
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("retention loop did not run (deadlock guard)")
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old file was not removed by periodic retention: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	select {
	case <-ticker.Stopped():
	case <-time.After(5 * time.Second):
		t.Fatal("retention ticker was not stopped")
	}
	afterClose := runs.Load()

	late := filepath.Join(dir, "2000-01-02.jsonl")
	if err := os.WriteFile(late, []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("write late: %v", err)
	}
	ticker.Tick()
	select {
	case <-ran:
		t.Fatalf("retention loop still running after Close: %d -> %d", afterClose, runs.Load())
	default:
	}
	if _, err := os.Stat(late); err != nil {
		t.Fatalf("late file removed after Close: %v", err)
	}
}

type appendFailStore struct {
	err     error
	appends int
}

func (s *appendFailStore) Append(context.Context, record) error {
	s.appends++
	return s.err
}
func (s *appendFailStore) Tail(context.Context, int) ([]record, error) { return nil, nil }
func (s *appendFailStore) Query(context.Context, queryFilter) ([]record, error) {
	return nil, nil
}
func (s *appendFailStore) Stats(context.Context, statsFilter) (historyStats, error) {
	return historyStats{}, nil
}
func (s *appendFailStore) Cleanup(context.Context, time.Time) (int, error) { return 0, nil }
func (s *appendFailStore) Close() error                                    { return nil }

// TestMessageLogAppendStoreFailureDoesNotFailEvent 覆盖 #346：消息归档存储
// 失败只上报一次，append handler 返回 nil，不得让业务事件失败。
func TestMessageLogAppendStoreFailureDoesNotFailEvent(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"disk full", errors.New("disk full")},
		{"sqlite busy", errors.New("SQLITE_BUSY")},
		{"read-only", errors.New("read-only file system")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
			store := &appendFailStore{err: tc.err}
			eng := engine.New()
			p := &Plugin{
				backend:   backendJSONL,
				retention: defaultRetentionDays,
				now:       func() time.Time { return fixedMessageLogTestNow },
				logger:    logger,
				store:     store,
				engine:    eng,
			}
			eng.On(event.KindGroupMessage).
				ID("messagelog/test").
				Priority(4000).
				Handle(p.append)
			em := &emitter{}
			if err := eng.Process(engine.WithEmitter(context.Background(), em),
				ev("hello", event.GroupRoleMember)); err != nil {
				t.Fatalf("append store failure failed event: %v", err)
			}
			if store.appends != 1 {
				t.Fatalf("store appends = %d, want 1", store.appends)
			}
			if got := strings.Count(logs.String(), "messagelog: append failed"); got != 1 {
				t.Fatalf("append failure log count = %d, want 1: %s", got, logs.String())
			}
		})
	}
}

func TestLoadConfig(t *testing.T) {
	defaults, err := loadConfig(&plugin.Context{Config: map[string]any{}})
	if err != nil {
		t.Fatalf("loadConfig defaults: %v", err)
	}
	if defaults.backend != backendJSONL || defaults.retentionDays != defaultRetentionDays {
		t.Fatalf("defaults = %+v", defaults)
	}
	if defaults.dir != filepath.Join("data", "messages") {
		t.Fatalf("default dir = %q", defaults.dir)
	}
	if defaults.retentionInterval != defaultRetentionInterval {
		t.Fatalf("default interval = %v", defaults.retentionInterval)
	}

	custom, err := loadConfig(&plugin.Context{Config: map[string]any{
		"dir": "custom", "backend": "SQLite", "retention_days": 3, "retention_interval": "2h",
	}})
	if err != nil {
		t.Fatalf("loadConfig custom: %v", err)
	}
	if custom.backend != backendSQLite || custom.retentionDays != 3 || custom.retentionInterval != 2*time.Hour {
		t.Fatalf("custom = %+v", custom)
	}
	if custom.dbPath != filepath.Join("custom", "messages.db") {
		t.Fatalf("custom dbPath = %q", custom.dbPath)
	}

	if _, err := loadConfig(&plugin.Context{Config: map[string]any{"backend": "bogus"}}); err == nil {
		t.Fatal("loadConfig accepted unknown backend")
	}
	if _, err := loadConfig(&plugin.Context{Config: map[string]any{"retention_interval": "soon"}}); err == nil {
		t.Fatal("loadConfig accepted invalid retention_interval")
	}
}
