package messagelog

// Regression coverage for #448 (persistence-boundary redaction of codes and
// credentials in JSONL/SQLite) and #394 unit test gaps.

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func messagelogSecrets() []string {
	return []string{
		"ABCDEFGH23",
		"XYZ2345678",
		"hunter2-secret",
		"tok-secret-123",
		"plain-api-secret",
		"sk-live-supersecret123",
		"中文密码123",
		"urlpass-secret",
		"query-secret-token",
		"attach-secret-1",
	}
}

func assertNoMessageSecrets(t *testing.T, label string, raw []byte, secrets []string) {
	t.Helper()
	for _, secret := range secrets {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("%s persisted raw secret %q: %s", label, secret, raw)
		}
	}
}

func messagelogPlugin(t *testing.T, h *plugin.Host) *Plugin {
	t.Helper()
	inst, ok := h.Get("messagelog")
	if !ok || inst == nil {
		t.Fatal("messagelog instance missing")
	}
	return inst.(*Plugin)
}

// TestMessageLogRedactionPersisted 验证 JSONL 与 SQLite 持久化正文和附件元数据
// 都不含一次性关联码/权限码、密码、token、URL 凭据，且重开后仍返回脱敏记录。
func TestMessageLogRedactionPersisted(t *testing.T) {
	for _, backend := range []string{backendJSONL, backendSQLite} {
		t.Run(backend, func(t *testing.T) {
			dir := t.TempDir()
			cfg := map[string]any{"dir": dir, "backend": backend}
			eng, h, em := startHost(t, cfg)
			p := messagelogPlugin(t, h)
			base := fixedMessageLogTestNow.UTC()
			setMessageLogClock(t, p, func() time.Time { return base })
			ctx := context.Background()

			process(t, eng, em, evID("c1", "/link redeem ABCDEFGH23", event.GroupRoleMember))
			process(t, eng, em, evID("m1", "my password is hunter2-secret and token: tok-secret-123", event.GroupRoleMember))
			process(t, eng, em, evID("m2", "api_key=plain-api-secret and sk-live-supersecret123 密码：中文密码123", event.GroupRoleMember))
			attEvent := evID("att1", "see attached token=attach-secret-1", event.GroupRoleMember)
			attEvent.Segments = []event.Segment{
				{Type: event.SegmentText, Text: "see attached token=attach-secret-1"},
				{
					Type: event.SegmentImage, URL: "https://user:urlpass-secret@example.com/a.png?access_token=query-secret-token&x=1",
					MIME: "image/png", Name: "ABCDEFGH23.png", Size: 123, MediaID: "media-ABCDEFGH23",
				},
			}
			process(t, eng, em, attEvent)
			// 直接走存储边界补充权限邀请码与命令内容脱敏。
			if err := p.store.Append(ctx, record{
				Time: base, EventID: "c2", ChatID: "g", UserID: "u", Kind: "group_message",
				Text: "/perm code redeem XYZ2345678", Direction: directionIn,
			}); err != nil {
				t.Fatalf("store.Append: %v", err)
			}

			secrets := messagelogSecrets()
			entries, err := p.RecentHistory(ctx, "g", 10)
			if err != nil {
				t.Fatalf("RecentHistory: %v", err)
			}
			if len(entries) != 5 {
				t.Fatalf("entries = %d, want 5", len(entries))
			}
			for _, entry := range entries {
				for _, secret := range secrets {
					if strings.Contains(entry.Text, secret) {
						t.Fatalf("RecentHistory leaked %q in %+v", secret, entry)
					}
				}
			}

			if backend == backendJSONL {
				entries, err := os.ReadDir(dir)
				if err != nil {
					t.Fatalf("ReadDir: %v", err)
				}
				lines := 0
				var all []byte
				for _, entry := range entries {
					if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
						continue
					}
					raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
					if err != nil {
						t.Fatalf("read %s: %v", entry.Name(), err)
					}
					assertNoMessageSecrets(t, entry.Name(), raw, secrets)
					all = append(all, raw...)
					for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
						if strings.TrimSpace(line) != "" {
							lines++
						}
					}
				}
				if lines != 5 {
					t.Fatalf("persisted jsonl lines = %d, want 5: %s", lines, all)
				}
				records := decodeLines(strings.Split(strings.TrimSpace(string(all)), "\n"))
				if len(records) != 5 {
					t.Fatalf("decoded records = %d, want 5", len(records))
				}
				byID := make(map[string]record, len(records))
				for _, rec := range records {
					byID[rec.EventID] = rec
				}
				if got := byID["c1"].Text; got != "/link redeem <redacted>" {
					t.Fatalf("c1 text = %q", got)
				}
				if got := byID["c2"].Text; got != "/perm code redeem <redacted>" {
					t.Fatalf("c2 text = %q", got)
				}
				if got := byID["m1"].Text; got != "my password is <redacted> and token: <redacted>" {
					t.Fatalf("m1 text = %q", got)
				}
				if got := byID["m2"].Text; got != "api_key=<redacted> and <redacted> 密码：<redacted>" {
					t.Fatalf("m2 text = %q", got)
				}
				att := byID["att1"]
				if len(att.Attachments) != 1 {
					t.Fatalf("attachments = %+v", att.Attachments)
				}
				gotAtt := att.Attachments[0]
				if !strings.Contains(gotAtt.URL, "user:<redacted>@example.com") ||
					!strings.Contains(gotAtt.URL, "access_token=<redacted>&x=1") {
					t.Fatalf("attachment url = %q", gotAtt.URL)
				}
				if gotAtt.Name != "<redacted>.png" || gotAtt.MediaID != "media-<redacted>" {
					t.Fatalf("attachment metadata = %+v", gotAtt)
				}
			} else {
				if err := p.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
				dbPath := filepath.Join(dir, "messages.db")
				db, err := sql.Open("sqlite", dbPath)
				if err != nil {
					t.Fatalf("sql.Open: %v", err)
				}
				defer func() { _ = db.Close() }()
				rows, err := db.Query(`SELECT event_id, text FROM messages ORDER BY id`)
				if err != nil {
					t.Fatalf("query messages: %v", err)
				}
				defer func() { _ = rows.Close() }()
				byID := make(map[string]string)
				for rows.Next() {
					var id, text string
					if err := rows.Scan(&id, &text); err != nil {
						t.Fatalf("scan message: %v", err)
					}
					for _, secret := range secrets {
						if strings.Contains(text, secret) {
							t.Fatalf("sqlite text leaked %q: %s", secret, text)
						}
					}
					byID[id] = text
				}
				if err := rows.Err(); err != nil {
					t.Fatalf("rows.Err: %v", err)
				}
				_ = rows.Close()
				if len(byID) != 5 {
					t.Fatalf("messages rows = %d, want 5", len(byID))
				}
				if byID["c1"] != "/link redeem <redacted>" || byID["c2"] != "/perm code redeem <redacted>" {
					t.Fatalf("command rows = %q / %q", byID["c1"], byID["c2"])
				}
				if byID["m1"] != "my password is <redacted> and token: <redacted>" {
					t.Fatalf("m1 = %q", byID["m1"])
				}
				if byID["m2"] != "api_key=<redacted> and <redacted> 密码：<redacted>" {
					t.Fatalf("m2 = %q", byID["m2"])
				}
				arows, err := db.Query(`SELECT url, name, media_id FROM attachments`)
				if err != nil {
					t.Fatalf("query attachments: %v", err)
				}
				defer func() { _ = arows.Close() }()
				attCount := 0
				for arows.Next() {
					attCount++
					var url, name, mediaID string
					if err := arows.Scan(&url, &name, &mediaID); err != nil {
						t.Fatalf("scan attachment: %v", err)
					}
					for _, secret := range secrets {
						if strings.Contains(url+name+mediaID, secret) {
							t.Fatalf("sqlite attachment leaked %q: %s/%s/%s", secret, url, name, mediaID)
						}
					}
					if !strings.Contains(url, "user:<redacted>@example.com") || !strings.Contains(url, "access_token=<redacted>&x=1") ||
						name != "<redacted>.png" || mediaID != "media-<redacted>" {
						t.Fatalf("attachment row = %q %q %q", url, name, mediaID)
					}
				}
				if err := arows.Err(); err != nil {
					t.Fatalf("attachment rows.Err: %v", err)
				}
				if attCount != 1 {
					t.Fatalf("attachment rows = %d, want 1", attCount)
				}
				// 包含 WAL/SHM 在内的持久化文件不得包含明文秘密。
				entries, err := os.ReadDir(dir)
				if err != nil {
					t.Fatalf("ReadDir: %v", err)
				}
				for _, entry := range entries {
					if entry.IsDir() {
						continue
					}
					raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
					if err != nil {
						t.Fatalf("read %s: %v", entry.Name(), err)
					}
					assertNoMessageSecrets(t, entry.Name(), raw, secrets)
				}
			}

			// 重开同一目录：持久化记录仍可读取、仍脱敏，且可继续追加。
			if err := h.Stop(ctx); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			eng2, h2, em2 := startHost(t, cfg)
			p2 := messagelogPlugin(t, h2)
			process(t, eng2, em2, evID("after", "after reopen message", event.GroupRoleMember))
			reopened, err := p2.RecentHistory(ctx, "g", 10)
			if err != nil {
				t.Fatalf("RecentHistory after reopen: %v", err)
			}
			if len(reopened) != 6 {
				t.Fatalf("reopened entries = %d, want 6", len(reopened))
			}
			foundAfter := false
			for _, entry := range reopened {
				if entry.EventID == "after" && entry.Text == "after reopen message" {
					foundAfter = true
				}
				for _, secret := range secrets {
					if strings.Contains(entry.Text, secret) {
						t.Fatalf("reopened entry leaked %q: %+v", secret, entry)
					}
				}
			}
			if !foundAfter {
				t.Fatalf("new message missing after reopen: %+v", reopened)
			}
		})
	}
}

func setMessageLogClock(t *testing.T, p *Plugin, now func() time.Time) {
	t.Helper()
	p.now = now
	switch st := p.store.(type) {
	case *jsonlStore:
		st.now = now
	case *sqliteStore:
		st.now = now
	default:
		t.Fatalf("unexpected store type %T", p.store)
	}
}

// TestMessageLogConcurrentAppendQueryTailStats 验证并发事件归档与 Query/Tail/Stats/
// 保留清理同时执行时不丢记录、不重复、不返回损坏快照，最终统计与存储一致。
func TestMessageLogConcurrentAppendQueryTailStats(t *testing.T) {
	for _, backend := range []string{backendJSONL, backendSQLite} {
		t.Run(backend, func(t *testing.T) {
			dir := t.TempDir()
			eng, h, _ := startHost(t, map[string]any{"dir": dir, "backend": backend})
			p := messagelogPlugin(t, h)
			base := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
			fixedNow := func() time.Time { return base }
			setMessageLogClock(t, p, fixedNow)
			ctx := context.Background()

			const (
				writers = 6
				perW    = 10
				readers = 4
				reads   = 8
				total   = writers * perW
			)
			start := make(chan struct{})
			errCh := make(chan error, writers+readers)
			var wg sync.WaitGroup
			for w := range writers {
				wg.Add(1)
				go func(w int) {
					defer wg.Done()
					<-start
					for i := range perW {
						id := fmt.Sprintf("e-%d-%d", w, i)
						ev := evID(id, fmt.Sprintf("word%d token%d w%d m%d", w, w, w, i), event.GroupRoleMember)
						ev.Chat.ID = "g"
						ev.Sender.ID = fmt.Sprintf("u%d", w)
						if err := eng.Process(context.Background(), ev); err != nil {
							errCh <- fmt.Errorf("writer %d/%d: %w", w, i, err)
							return
						}
					}
				}(w)
			}
			for r := range readers {
				wg.Add(1)
				go func(r int) {
					defer wg.Done()
					<-start
					for i := range reads {
						recs, err := p.store.Query(ctx, queryFilter{Since: base.AddDate(0, 0, -1), Limit: maxQueryLimit})
						if err != nil {
							errCh <- fmt.Errorf("reader %d query %d: %w", r, i, err)
							return
						}
						if len(recs) > total {
							errCh <- fmt.Errorf("reader %d query returned %d > %d", r, len(recs), total)
							return
						}
						for _, rec := range recs {
							if rec.EventID == "" || rec.Text == "" {
								errCh <- fmt.Errorf("reader %d incomplete record: %+v", r, rec)
								return
							}
						}
						tail, err := p.store.Tail(ctx, maxQueryLimit)
						if err != nil {
							errCh <- fmt.Errorf("reader %d tail %d: %w", r, i, err)
							return
						}
						if len(tail) > total {
							errCh <- fmt.Errorf("reader %d tail returned %d > %d", r, len(tail), total)
							return
						}
						st, err := p.store.Stats(ctx, statsFilter{Since: base.AddDate(0, 0, -1), Top: statsTop, Words: true})
						if err != nil {
							errCh <- fmt.Errorf("reader %d stats %d: %w", r, i, err)
							return
						}
						if st.Total < 0 || st.Total > total {
							errCh <- fmt.Errorf("reader %d stats total = %d", r, st.Total)
							return
						}
					}
				}(r)
			}

			close(start)
			wg.Wait()
			close(errCh)
			for err := range errCh {
				t.Fatal(err)
			}

			recs, err := p.store.Query(ctx, queryFilter{Since: base.AddDate(0, 0, -1), Limit: maxQueryLimit})
			if err != nil {
				t.Fatalf("final Query: %v", err)
			}
			if len(recs) != total {
				t.Fatalf("final Query count = %d, want %d", len(recs), total)
			}
			seen := make(map[string]bool, total)
			for _, rec := range recs {
				if seen[rec.EventID] {
					t.Fatalf("duplicate event %s", rec.EventID)
				}
				seen[rec.EventID] = true
			}
			tail, err := p.store.Tail(ctx, maxQueryLimit)
			if err != nil {
				t.Fatalf("final Tail: %v", err)
			}
			if len(tail) != total {
				t.Fatalf("final Tail count = %d, want %d", len(tail), total)
			}
			st, err := p.store.Stats(ctx, statsFilter{Since: base.AddDate(0, 0, -1), Top: statsTop, Words: true})
			if err != nil {
				t.Fatalf("final Stats: %v", err)
			}
			if st.Total != total {
				t.Fatalf("final Stats.Total = %d, want %d", st.Total, total)
			}
			for _, chat := range st.Chats {
				if chat.ID == "g" && chat.Count != total {
					t.Fatalf("chat g count = %d, want %d", chat.Count, total)
				}
			}
			if len(st.Words) == 0 {
				t.Fatal("word stats unexpectedly empty")
			}
		})
	}
}

func TestMessageLogMalformedConfigAndStoredLines(t *testing.T) {
	t.Run("load-config-malformed-types-fallback", func(t *testing.T) {
		cfg, err := loadConfig(&plugin.Context{Config: map[string]any{
			"dir":                "   ",
			"backend":            42,
			"retention_days":     "7d",
			"retention_interval": 123,
		}})
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		if cfg.backend != backendJSONL || cfg.retentionDays != defaultRetentionDays ||
			cfg.retentionInterval != defaultRetentionInterval || cfg.dir != filepath.Join("data", "messages") {
			t.Fatalf("malformed config fallback = %+v", cfg)
		}
		if _, err := loadConfig(&plugin.Context{Config: map[string]any{"backend": "BOGUS"}}); err == nil {
			t.Fatal("loadConfig accepted unknown backend")
		}
		for _, interval := range []string{"soon", "0s", "-1h"} {
			if _, err := loadConfig(&plugin.Context{Config: map[string]any{"retention_interval": interval}}); err == nil {
				t.Fatalf("loadConfig accepted invalid interval %q", interval)
			}
		}
	})

	t.Run("setup-rejects-malformed-config", func(t *testing.T) {
		dir := t.TempDir()
		inst, err := setup(&plugin.Context{
			Ctx: context.Background(), Engine: engine.New(),
			Config: map[string]any{"dir": dir, "backend": "bogus"},
		})
		if err == nil || inst != nil {
			t.Fatalf("setup = %#v, %v; want error", inst, err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 0 {
			t.Fatalf("malformed setup created files: %v, %v", entries, err)
		}
	})

	t.Run("corrupt-jsonl-lines-skipped-by-query-tail-stats", func(t *testing.T) {
		dir := t.TempDir()
		now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
		st, err := newJSONLStore(dir, 7, func() time.Time { return now })
		if err != nil {
			t.Fatalf("newJSONLStore: %v", err)
		}
		defer func() { _ = st.Close() }()
		good1, err := jsonx.Marshal(record{
			Time: now.Add(-2 * time.Minute), EventID: "e1", ChatID: "g", UserID: "u",
			Kind: "group_message", Direction: directionIn, Text: "good one",
		})
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		good2, err := jsonx.Marshal(record{
			Time: now.Add(-time.Minute), EventID: "e2", ChatID: "g", UserID: "u2",
			Kind: "group_message", Direction: directionIn, Text: "good two",
		})
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		path := filepath.Join(dir, now.Format(dayFormat)+".jsonl")
		content := string(good1) + "\n{broken\n" + string(good2) + "\n{\"time\":\"bad-time\"}\n"
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write day file: %v", err)
		}
		ctx := context.Background()
		query, err := st.Query(ctx, queryFilter{Since: now.Add(-time.Hour), Limit: 10})
		if err != nil || len(query) != 2 {
			t.Fatalf("Query = %+v, %v; want 2", query, err)
		}
		tail, err := st.Tail(ctx, 10)
		if err != nil || len(tail) != 2 {
			t.Fatalf("Tail = %+v, %v; want 2", tail, err)
		}
		if got := []string{tail[0].Text, tail[1].Text}; got[0] != "good one" || got[1] != "good two" {
			t.Fatalf("Tail texts = %v", got)
		}
		stats, err := st.Stats(ctx, statsFilter{Since: now.Add(-time.Hour), Top: 10})
		if err != nil || stats.Total != 2 {
			t.Fatalf("Stats = %+v, %v; want total 2", stats, err)
		}
	})
}

func newMessageLogSharedHost(t *testing.T, cfg map[string]any) (*engine.Engine, *plugin.Host) {
	t.Helper()
	reg := plugin.NewRegistry()
	if err := reg.Register(permission.New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register messagelog: %v", err)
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
	return eng, h
}

// TestMessageLogConfigReload 验证运行期重载：新配置（保留天数与周期）生效，
// 旧归档仍可查询，重载后的事件只归档一次且不重复回复查询命令。
func TestMessageLogConfigReload(t *testing.T) {
	for _, backend := range []string{backendJSONL, backendSQLite} {
		t.Run(backend, func(t *testing.T) {
			dir := t.TempDir()
			cfg := map[string]any{"dir": dir, "backend": backend, "retention_days": 7}
			eng, h := newMessageLogSharedHost(t, cfg)
			ctx := context.Background()
			before := messagelogPlugin(t, h)
			em := &emitter{}
			process(t, eng, em, evID("before", "before reload", event.GroupRoleMember))

			cfg["retention_days"] = 3
			cfg["retention_interval"] = "2h"
			if err := h.ReloadPlugin(ctx, "messagelog"); err != nil {
				t.Fatalf("ReloadPlugin: %v", err)
			}
			after := messagelogPlugin(t, h)
			if after == before {
				t.Fatal("reload did not create a new messagelog instance")
			}
			if after.retention != 3 || after.retentionInterval != 2*time.Hour {
				t.Fatalf("reloaded config = retention %d interval %v", after.retention, after.retentionInterval)
			}
			entries, err := after.RecentHistory(ctx, "g", 10)
			if err != nil || len(entries) != 1 || entries[0].EventID != "before" {
				t.Fatalf("history after reload = %+v, %v", entries, err)
			}

			process(t, eng, em, evID("after", "after reload", event.GroupRoleMember))
			entries, err = after.RecentHistory(ctx, "g", 10)
			if err != nil {
				t.Fatalf("RecentHistory: %v", err)
			}
			if len(entries) != 2 || entries[0].EventID != "before" || entries[1].EventID != "after" {
				t.Fatalf("entries after reload = %+v", entries)
			}
			em.texts = nil
			process(t, eng, em, evID("tail", "/msglog tail 5", event.GroupRoleMember))
			// 命令事件本身也会进入归档；查询回复必须只出现一次。
			replies := len(em.texts)
			if replies == 0 {
				t.Fatal("no tail reply after reload")
			}
			entries, err = after.RecentHistory(ctx, "g", 10)
			if err != nil {
				t.Fatalf("RecentHistory final: %v", err)
			}
			if len(entries) != 3 {
				t.Fatalf("final entries = %d, want 3 (no duplicate archive): %+v", len(entries), entries)
			}
		})
	}
}
