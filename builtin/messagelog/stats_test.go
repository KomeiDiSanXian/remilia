package messagelog

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
)

func TestTokenizeRules(t *testing.T) {
	tests := []struct {
		name string
		text string
		want []string
	}{
		{
			name: "ascii lowercase and duplicates",
			text: "Hello, HELLO world!",
			want: []string{"hello", "hello", "world"},
		},
		{
			name: "stopwords and single chars removed",
			text: "the and a b c you are here",
			want: nil,
		},
		{
			name: "han bigrams",
			text: "你好世界",
			want: []string{"你好", "好世", "世界"},
		},
		{
			name: "han punctuation break",
			text: "你好，世界",
			want: []string{"你好", "世界"},
		},
		{
			name: "mixed ascii han digits",
			text: "Go 语言 2026",
			want: []string{"go", "语言", "2026"},
		},
		{
			name: "chinese stopword bigram",
			text: "我们 这个",
			want: nil,
		},
		{
			name: "non ascii non han is separator",
			text: "привет hello こんにちは",
			want: []string{"hello"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tokenize(tt.text); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("tokenize(%q) = %v, want %v", tt.text, got, tt.want)
			}
		})
	}
}

func openStatsStore(t *testing.T, backend, dir string, now func() time.Time) historyStore {
	t.Helper()
	switch backend {
	case backendSQLite:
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

func seedStatsRecords(t *testing.T, st historyStore, base time.Time) {
	t.Helper()
	ctx := context.Background()
	records := []record{
		{Time: base, EventID: "e1", ChatID: "g1", UserID: "u1", Kind: "group_message", Text: "Hello hello world"},
		{Time: base.Add(time.Second), EventID: "e2", ChatID: "g1", UserID: "u2", Kind: "group_message", Text: "世界世界"},
		{Time: base.Add(2 * time.Second), EventID: "e3", ChatID: "g2", UserID: "u1", Kind: "group_message", Text: "the and a"},
		{Time: base.Add(-48 * time.Hour), EventID: "old", ChatID: "gold", UserID: "uold", Kind: "group_message", Text: "hello old"},
	}
	for _, rec := range records {
		if err := st.Append(ctx, rec); err != nil {
			t.Fatalf("Append %s: %v", rec.EventID, err)
		}
	}
}

func TestStatsWordsOnBackends(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	for _, backend := range []string{backendJSONL, backendSQLite} {
		t.Run(backend, func(t *testing.T) {
			dir := t.TempDir()
			st := openStatsStore(t, backend, dir, func() time.Time { return base })
			seedStatsRecords(t, st, base)
			ctx := context.Background()

			stats, err := st.Stats(ctx, statsFilter{Since: base, Top: 3, Words: true})
			if err != nil {
				t.Fatalf("Stats: %v", err)
			}
			if stats.Total != 3 {
				t.Fatalf("Total = %d, want 3 (since must exclude old record)", stats.Total)
			}
			wantDays := []countRow{{ID: "2026-12-10", Count: 3}}
			if !reflect.DeepEqual(stats.Days, wantDays) {
				t.Fatalf("Days = %+v, want %+v", stats.Days, wantDays)
			}
			wantChats := []countRow{{ID: "g1", Count: 2}, {ID: "g2", Count: 1}}
			if !reflect.DeepEqual(stats.Chats, wantChats) {
				t.Fatalf("Chats = %+v, want %+v", stats.Chats, wantChats)
			}
			wantUsers := []countRow{{ID: "u1", Count: 2}, {ID: "u2", Count: 1}}
			if !reflect.DeepEqual(stats.Users, wantUsers) {
				t.Fatalf("Users = %+v, want %+v", stats.Users, wantUsers)
			}
			// 数量降序、同数量按 ID 升序：hello 与 世界 都是 2，hello 字节序更小。
			wantWords := []countRow{{ID: "hello", Count: 2}, {ID: "世界", Count: 2}, {ID: "world", Count: 1}}
			if !reflect.DeepEqual(stats.Words, wantWords) {
				t.Fatalf("Words = %+v, want %+v", stats.Words, wantWords)
			}

			// top=1 只返回每个维度第一条，结果确定。
			stats, err = st.Stats(ctx, statsFilter{Since: base, Top: 1})
			if err != nil {
				t.Fatalf("Stats top=1: %v", err)
			}
			if len(stats.Chats) != 1 || stats.Chats[0].ID != "g1" {
				t.Fatalf("Chats top=1 = %+v", stats.Chats)
			}
			if stats.Words != nil {
				t.Fatalf("Words without words=1 = %+v", stats.Words)
			}
			if err := st.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
		})
	}
}

func TestStatsRebuildAfterRestart(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	for _, backend := range []string{backendJSONL, backendSQLite} {
		t.Run(backend, func(t *testing.T) {
			dir := t.TempDir()
			now := func() time.Time { return base }
			st := openStatsStore(t, backend, dir, now)
			seedStatsRecords(t, st, base)
			before, err := st.Stats(context.Background(), statsFilter{Since: base, Top: 3, Words: true})
			if err != nil {
				t.Fatalf("Stats before restart: %v", err)
			}
			if err := st.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			reopened := openStatsStore(t, backend, dir, now)
			t.Cleanup(func() { _ = reopened.Close() })
			after, err := reopened.Stats(context.Background(), statsFilter{Since: base, Top: 3, Words: true})
			if err != nil {
				t.Fatalf("Stats after restart: %v", err)
			}
			if !reflect.DeepEqual(before, after) {
				t.Fatalf("stats changed after restart:\nbefore %+v\nafter  %+v", before, after)
			}
		})
	}
}

func TestStatsCommandWordsAndTop(t *testing.T) {
	for _, backend := range []string{backendJSONL, backendSQLite} {
		t.Run(backend, func(t *testing.T) {
			eng, _, em := startHost(t, map[string]any{"dir": t.TempDir(), "backend": backend})
			process(t, eng, em, evID("w1", "hello hello world", event.GroupRoleMember))
			process(t, eng, em, evID("w2", "世界世界", event.GroupRoleMember))

			em.texts = nil
			process(t, eng, em, evID("c1", "/msglog stats words=1 top=2", event.GroupRoleMember))
			reply := em.reply()
			if !strings.Contains(reply, "词频 TOP") {
				t.Fatalf("words stats missing section: %q", reply)
			}
			if !strings.Contains(reply, "hello: 2") || !strings.Contains(reply, "世界: 2") {
				t.Fatalf("words stats = %q", reply)
			}
			if !strings.Contains(reply, "会话 TOP：\n  g: 2") {
				t.Fatalf("top chats = %q", reply)
			}

			em.texts = nil
			process(t, eng, em, evID("c2", "/msglog stats top=1", event.GroupRoleMember))
			if strings.Contains(em.reply(), "词频 TOP") {
				t.Fatalf("words section without words=1: %q", em.reply())
			}
		})
	}
}
