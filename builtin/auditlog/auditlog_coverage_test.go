package auditlog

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

func auditSecrets() []string {
	return []string{
		"ABCDEFGH23",
		"XYZ2345678",
		"hunter2-secret",
		"tok-secret-123",
		"p@ssw0rd-value",
		"sess-secret-456",
		"sess-id-789",
		"nested-token-000",
		"inline-secret-999",
		"bearer-token-xyz",
		"中文密码123",
		"QRST234567",
	}
}

func assertNoSecretBytes(t *testing.T, label string, raw []byte, secrets []string) {
	t.Helper()
	for _, secret := range secrets {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("%s persisted raw secret %q: %s", label, secret, raw)
		}
	}
}

func assertNoSecretInFiles(t *testing.T, dir string, secrets []string) {
	t.Helper()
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
		assertNoSecretBytes(t, entry.Name(), raw, secrets)
	}
}

func secretMeta() map[string]any {
	return map[string]any{
		"token":          "tok-secret-123",
		"password":       "p@ssw0rd-value",
		"session_secret": "sess-secret-456",
		"session_id":     "sess-id-789",
		"nested": map[string]any{
			"access_token": "nested-token-000",
			"note":         "api_key=inline-secret-999",
		},
		"list": []any{
			"Bearer bearer-token-xyz",
			"plain ok",
			"密码：中文密码123",
		},
		"code":        "ABCDEFGH23",
		"invite_code": "QRST234567",
		"code_prefix": "ABCD",
	}
}

func TestAuditRedactionPersistedJSONL(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	env := newTestEnv(t, map[string]any{"backend": "jsonl", "path": path})

	env.process(t, "/link redeem ABCDEFGH23")

	meta := secretMeta()
	env.audit(t, Record{
		UserID: "u", ChatID: "g", Action: "permission.code.redeem",
		Content: "/perm code redeem XYZ2345678",
	})
	env.audit(t, Record{
		UserID: "u", ChatID: "g", Action: "permission.grant",
		Content: "/perm grant u2 admin", Meta: meta,
	})
	env.audit(t, Record{
		UserID: "u", ChatID: "g", Action: "auth.login",
		Content: "/login alice hunter2-secret",
	})
	if meta["token"] != "tok-secret-123" {
		t.Fatalf("caller meta mutated: %+v", meta)
	}
	if nested, _ := meta["nested"].(map[string]any); nested["access_token"] != "nested-token-000" {
		t.Fatalf("caller nested meta mutated: %+v", meta)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read audit.jsonl: %v", err)
	}
	secrets := auditSecrets()
	assertNoSecretBytes(t, "audit.jsonl", raw, secrets)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 4 {
		t.Fatalf("jsonl lines = %d, want 4: %s", len(lines), raw)
	}
	var grant *Record
	for _, line := range lines {
		var rec Record
		if err := jsonx.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decode persisted line: %v (%s)", err, line)
		}
		if rec.Action == "permission.grant" {
			copyRec := rec
			grant = &copyRec
		}
		switch rec.Action {
		case ActionCommand:
			// 命令内容保留可读上下文，仅替换凭据与一次性码。
			if rec.Content != "/link redeem <redacted>" {
				t.Fatalf("command content = %q", rec.Content)
			}
		case "permission.code.redeem":
			if rec.Content != "/perm code redeem <redacted>" {
				t.Fatalf("permission code content = %q", rec.Content)
			}
		case "auth.login":
			if !strings.Contains(rec.Content, "<redacted>") || strings.Contains(rec.Content, "hunter2-secret") {
				t.Fatalf("login content = %q", rec.Content)
			}
		}
	}
	if grant == nil {
		t.Fatal("permission.grant record missing")
	}
	if grant.Content != "/perm grant u2 admin" {
		t.Fatalf("non-sensitive content changed: %q", grant.Content)
	}
	if grant.Meta["token"] != "<redacted>" || grant.Meta["password"] != "<redacted>" ||
		grant.Meta["session_secret"] != "<redacted>" || grant.Meta["session_id"] != "<redacted>" ||
		grant.Meta["code"] != "<redacted>" || grant.Meta["invite_code"] != "<redacted>" {
		t.Fatalf("meta not redacted: %+v", grant.Meta)
	}
	if grant.Meta["code_prefix"] != "ABCD" {
		t.Fatalf("allowed code_prefix lost: %+v", grant.Meta)
	}
	nested, _ := grant.Meta["nested"].(map[string]any)
	if nested["access_token"] != "<redacted>" || nested["note"] != "api_key=<redacted>" {
		t.Fatalf("nested meta = %+v", nested)
	}
	list, _ := grant.Meta["list"].([]any)
	if len(list) != 3 || list[0] != "Bearer <redacted>" || list[1] != "plain ok" || list[2] != "密码：<redacted>" {
		t.Fatalf("list meta = %+v", list)
	}

	// 查询返回的是已脱敏的持久化记录。
	recs, err := env.plugin.ByAction(context.Background(), "permission.grant", 10)
	if err != nil || len(recs) != 1 {
		t.Fatalf("ByAction = %+v, %v", recs, err)
	}
	for _, secret := range secrets {
		if strings.Contains(fmt.Sprint(recs[0]), secret) {
			t.Fatalf("queried record leaked %q: %+v", secret, recs[0])
		}
	}
}

func TestAuditRedactionPersistedSQLite(t *testing.T) {
	dir := t.TempDir()
	env := newTestEnv(t, map[string]any{"dir": dir})

	env.process(t, "/link redeem ABCDEFGH23")
	meta := secretMeta()
	env.audit(t, Record{
		UserID: "u", ChatID: "g", Action: "permission.code.redeem",
		Content: "/perm code redeem XYZ2345678",
	})
	env.audit(t, Record{
		UserID: "u", ChatID: "g", Action: "permission.grant",
		Content: "/perm grant u2 admin", Meta: meta,
	})
	env.audit(t, Record{
		UserID: "u", ChatID: "g", Action: "auth.login",
		Content: "/login alice hunter2-secret",
	})
	if err := env.plugin.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	dbPath := filepath.Join(dir, "audit.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	rows, err := db.Query(`SELECT action, content, meta FROM audit ORDER BY id`)
	if err != nil {
		t.Fatalf("query rows: %v", err)
	}
	defer func() { _ = rows.Close() }()
	secrets := auditSecrets()
	count := 0
	foundGrant := false
	for rows.Next() {
		count++
		var action, content, metaRaw string
		if err := rows.Scan(&action, &content, &metaRaw); err != nil {
			t.Fatalf("scan row: %v", err)
		}
		rowText := action + "\x00" + content + "\x00" + metaRaw
		for _, secret := range secrets {
			if strings.Contains(rowText, secret) {
				t.Fatalf("sqlite row leaked %q: %s", secret, rowText)
			}
		}
		if action == "permission.grant" {
			foundGrant = true
			if content != "/perm grant u2 admin" {
				t.Fatalf("grant content = %q", content)
			}
			var parsed map[string]any
			if err := jsonx.Unmarshal([]byte(metaRaw), &parsed); err != nil {
				t.Fatalf("decode meta: %v raw=%s", err, metaRaw)
			}
			if parsed["token"] != "<redacted>" || parsed["code"] != "<redacted>" {
				t.Fatalf("redacted meta = %+v", parsed)
			}
		}
		if action == "auth.login" && (!strings.Contains(content, "<redacted>") || strings.Contains(content, "hunter2-secret")) {
			t.Fatalf("login content = %q", content)
		}
		if action == "permission.code.redeem" && content != "/perm code redeem <redacted>" {
			t.Fatalf("permission code content = %q", content)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows.Err: %v", err)
	}
	if count != 4 || !foundGrant {
		t.Fatalf("rows = %d foundGrant=%v, want 4/true", count, foundGrant)
	}
	// 包括 WAL/SHM 在内的持久化文件都不应出现原始秘密或一次性码。
	assertNoSecretInFiles(t, dir, secrets)
}

func TestAuditConcurrentWritesReadsAndRetention(t *testing.T) {
	for _, backend := range []string{backendSQLite, backendJSONL} {
		t.Run(backend, func(t *testing.T) {
			dir := t.TempDir()
			env := newTestEnv(t, map[string]any{"dir": dir, "backend": backend})
			ctx := context.Background()
			base := fixedAuditTestNow.UTC()
			oldBase := base.AddDate(0, 0, -2)
			freshBase := base.Add(-2 * time.Hour)
			cutoff := base.AddDate(0, 0, -1)

			for i := range 5 {
				env.audit(t, Record{
					Time:   oldBase.Add(time.Duration(i) * time.Second),
					UserID: "old", ChatID: "g", Action: "old.action",
					Content: fmt.Sprintf("/old-%d", i),
				})
			}

			const (
				writers = 4
				perW    = 10
				readers = 4
				reads   = 8
				total   = writers * perW
			)
			start := make(chan struct{})
			errCh := make(chan error, writers+readers+1)
			var wg sync.WaitGroup
			for w := range writers {
				wg.Add(1)
				go func(w int) {
					defer wg.Done()
					<-start
					for i := range perW {
						rec := Record{
							Time:   freshBase.Add(time.Duration(w*perW+i) * time.Millisecond),
							UserID: fmt.Sprintf("u%d", w), ChatID: "g", Action: "command",
							Content: fmt.Sprintf("/fresh-%d-%d", w, i),
						}
						if err := env.plugin.Audit(rec); err != nil {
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
						recs, err := env.plugin.Search(ctx, Filter{Since: oldBase.Add(-time.Hour), Limit: maxQueryLimit})
						if err != nil {
							errCh <- fmt.Errorf("reader %d search %d: %w", r, i, err)
							return
						}
						if len(recs) > total+5 {
							errCh <- fmt.Errorf("reader %d search returned %d > %d", r, len(recs), total+5)
							return
						}
						for _, rec := range recs {
							if rec.Action == "" || rec.Content == "" {
								errCh <- fmt.Errorf("reader %d got incomplete snapshot: %+v", r, rec)
								return
							}
						}
						if _, err := env.plugin.Recent(ctx, maxQueryLimit); err != nil {
							errCh <- fmt.Errorf("reader %d recent: %w", r, err)
							return
						}
						if st, err := env.plugin.Stats(ctx, oldBase.Add(-time.Hour)); err != nil {
							errCh <- fmt.Errorf("reader %d stats: %w", r, err)
							return
						} else if st.Total < 0 || st.Total > total+5 {
							errCh <- fmt.Errorf("reader %d stats total = %d", r, st.Total)
							return
						}
					}
				}(r)
			}
			type cleanupResult struct {
				removed int
				err     error
			}
			cleanupCh := make(chan cleanupResult, 1)
			wg.Go(func() {
				<-start
				removed, err := env.plugin.store.Cleanup(ctx, cutoff)
				cleanupCh <- cleanupResult{removed: removed, err: err}
			})

			close(start)
			wg.Wait()
			close(errCh)
			for err := range errCh {
				t.Fatal(err)
			}
			res := <-cleanupCh
			if res.err != nil {
				t.Fatalf("Cleanup: %v", res.err)
			}
			if res.removed != 5 {
				t.Fatalf("Cleanup removed %d, want 5", res.removed)
			}

			recs, err := env.plugin.Search(ctx, Filter{Since: oldBase.Add(-time.Hour), Limit: maxQueryLimit})
			if err != nil {
				t.Fatalf("final Search: %v", err)
			}
			if len(recs) != total {
				t.Fatalf("final records = %d, want %d", len(recs), total)
			}
			seen := make(map[string]bool, total)
			for _, rec := range recs {
				if rec.Action != "command" || !strings.HasPrefix(rec.Content, "/fresh-") {
					t.Fatalf("unexpected final record: %+v", rec)
				}
				if seen[rec.Content] {
					t.Fatalf("duplicate final record: %s", rec.Content)
				}
				seen[rec.Content] = true
			}
			st, err := env.plugin.Stats(ctx, cutoff)
			if err != nil {
				t.Fatalf("Stats: %v", err)
			}
			if st.Total != total {
				t.Fatalf("Stats.Total = %d, want %d", st.Total, total)
			}

			switch backend {
			case backendJSONL:
				raw, err := os.ReadFile(filepath.Join(dir, "audit.jsonl"))
				if err != nil {
					t.Fatalf("read audit.jsonl: %v", err)
				}
				if strings.Contains(string(raw), "/old-") {
					t.Fatalf("jsonl still contains old records: %s", raw)
				}
				for i := range total {
					want := fmt.Sprintf("/fresh-%d-%d", i/perW, i%perW)
					if !strings.Contains(string(raw), want) {
						t.Fatalf("jsonl missing %s", want)
					}
				}
			case backendSQLite:
				db, err := sql.Open("sqlite", filepath.Join(dir, "audit.db"))
				if err != nil {
					t.Fatalf("sql.Open: %v", err)
				}
				defer func() { _ = db.Close() }()
				var oldCount, freshCount int
				if err := db.QueryRow(`SELECT COUNT(*) FROM audit WHERE action = 'old.action'`).Scan(&oldCount); err != nil {
					t.Fatalf("count old: %v", err)
				}
				if err := db.QueryRow(`SELECT COUNT(*) FROM audit WHERE action = 'command'`).Scan(&freshCount); err != nil {
					t.Fatalf("count fresh: %v", err)
				}
				if oldCount != 0 || freshCount != total {
					t.Fatalf("sqlite old=%d fresh=%d, want 0/%d", oldCount, freshCount, total)
				}
			}
		})
	}
}

func TestAuditMalformedJSONLAndCleanupPreservesCorruptLine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	now := fixedAuditTestNow.UTC()
	oldLine := mustMarshalLine(t, Record{
		Time: now.AddDate(0, 0, -2), UserID: "old", ChatID: "g", Action: "command", Content: "/old",
	})
	freshLine := mustMarshalLine(t, Record{
		Time: now.Add(-time.Hour), UserID: "u", ChatID: "g", Action: "command", Content: "/fresh",
	})
	content := oldLine + "{broken\n" + freshLine
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write audit.jsonl: %v", err)
	}
	env := newTestEnv(t, map[string]any{"backend": "jsonl", "path": path})
	ctx := context.Background()

	recs, err := env.plugin.Recent(ctx, 10)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("Recent = %+v, want 2 valid records", recs)
	}
	search, err := env.plugin.Search(ctx, Filter{Keyword: "fresh", Since: now.AddDate(0, 0, -3), Limit: 10})
	if err != nil || len(search) != 1 || search[0].Content != "/fresh" {
		t.Fatalf("Search = %+v, %v", search, err)
	}
	st, err := env.plugin.Stats(ctx, now.AddDate(0, 0, -3))
	if err != nil || st.Total != 2 {
		t.Fatalf("Stats = %+v, %v", st, err)
	}

	removed, err := env.plugin.store.Cleanup(ctx, now.AddDate(0, 0, -1))
	if err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if removed != 1 {
		t.Fatalf("Cleanup removed = %d, want 1", removed)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read after cleanup: %v", err)
	}
	if !strings.Contains(string(raw), "{broken") {
		t.Fatalf("cleanup deleted corrupt line: %s", raw)
	}
	if strings.Contains(string(raw), "/old") || !strings.Contains(string(raw), "/fresh") {
		t.Fatalf("cleanup kept wrong records: %s", raw)
	}
	env.audit(t, Record{UserID: "u2", Action: "command", Content: "/after"})
	recs, err = env.plugin.Recent(ctx, 10)
	if err != nil {
		t.Fatalf("Recent after append: %v", err)
	}
	if len(recs) != 2 || recs[0].Content != "/fresh" || recs[1].Content != "/after" {
		t.Fatalf("recent after append = %+v", recs)
	}
}

func TestAuditMalformedRecordMetaDoesNotPersistPartialRow(t *testing.T) {
	for _, backend := range []string{backendSQLite, backendJSONL} {
		t.Run(backend, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "audit.jsonl")
			cfg := map[string]any{"dir": dir, "backend": backend}
			if backend == backendJSONL {
				cfg["path"] = path
			}
			env := newTestEnv(t, cfg)
			env.audit(t, Record{UserID: "u", Action: "command", Content: "/before"})
			err := env.plugin.Audit(Record{
				UserID: "u", Action: "bad.meta", Content: "/bad",
				Meta: map[string]any{"bad": make(chan int)},
			})
			if err == nil {
				t.Fatal("Audit with unmarshalable Meta succeeded")
			}
			recs, err := env.plugin.Recent(context.Background(), 10)
			if err != nil {
				t.Fatalf("Recent: %v", err)
			}
			if len(recs) != 1 || recs[0].Content != "/before" {
				t.Fatalf("partial row persisted: %+v", recs)
			}
			if backend == backendJSONL {
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatalf("read jsonl: %v", err)
				}
				if lines := strings.Split(strings.TrimSpace(string(raw)), "\n"); len(lines) != 1 {
					t.Fatalf("jsonl has %d lines, want 1: %s", len(lines), raw)
				}
			} else {
				db, err := sql.Open("sqlite", filepath.Join(dir, "audit.db"))
				if err != nil {
					t.Fatalf("sql.Open: %v", err)
				}
				defer func() { _ = db.Close() }()
				var count int
				if err := db.QueryRow(`SELECT COUNT(*) FROM audit`).Scan(&count); err != nil {
					t.Fatalf("count rows: %v", err)
				}
				if count != 1 {
					t.Fatalf("sqlite rows = %d, want 1", count)
				}
			}
		})
	}
}

func TestAuditRecordMetaSnapshotIsolation(t *testing.T) {
	for _, backend := range []string{backendSQLite, backendJSONL} {
		t.Run(backend, func(t *testing.T) {
			env := newTestEnv(t, map[string]any{"backend": backend, "dir": t.TempDir()})
			meta := map[string]any{
				"token":  "raw-token-value",
				"nested": map[string]any{"password": "raw-password"},
			}
			env.audit(t, Record{UserID: "u", Action: "snap", Content: "token=raw-token-value", Meta: meta})
			if meta["token"] != "raw-token-value" {
				t.Fatalf("caller meta mutated: %+v", meta)
			}
			recs, err := env.plugin.Recent(context.Background(), 1)
			if err != nil || len(recs) != 1 {
				t.Fatalf("Recent = %+v, %v", recs, err)
			}
			if recs[0].Content != "token=<redacted>" || recs[0].Meta["token"] != "<redacted>" {
				t.Fatalf("stored snapshot = %+v", recs[0])
			}
			recs[0].Meta["token"] = "mutated"
			recs[0].Content = "mutated"
			if nested, _ := recs[0].Meta["nested"].(map[string]any); nested != nil {
				nested["password"] = "mutated"
			}
			again, err := env.plugin.Recent(context.Background(), 1)
			if err != nil || len(again) != 1 {
				t.Fatalf("Recent again = %+v, %v", again, err)
			}
			if again[0].Content != "token=<redacted>" || again[0].Meta["token"] != "<redacted>" {
				t.Fatalf("snapshot aliasing detected: %+v", again[0])
			}
			if nested, _ := again[0].Meta["nested"].(map[string]any); nested == nil || nested["password"] != "<redacted>" {
				t.Fatalf("nested snapshot aliasing detected: %+v", again[0].Meta)
			}
		})
	}
}

func TestAuditConfigValidationAndReload(t *testing.T) {
	t.Run("load-config", func(t *testing.T) {
		def, err := loadConfig(&plugin.Context{Config: map[string]any{}})
		if err != nil {
			t.Fatalf("loadConfig defaults: %v", err)
		}
		if def.backend != backendSQLite || def.retentionDays != defaultRetentionDays ||
			def.retentionInterval != defaultRetentionInterval || def.path != filepath.Join("data", "audit.db") {
			t.Fatalf("defaults = %+v", def)
		}
		strDays, err := loadConfig(&plugin.Context{Config: map[string]any{"retention_days": "7"}})
		if err != nil || strDays.retentionDays != 7 {
			t.Fatalf("string retention_days = %+v, %v", strDays, err)
		}
		jsonlPath, err := loadConfig(&plugin.Context{Config: map[string]any{"path": "x/audit.jsonl"}})
		if err != nil || jsonlPath.backend != backendJSONL || jsonlPath.path != "x/audit.jsonl" {
			t.Fatalf("jsonl path config = %+v, %v", jsonlPath, err)
		}
		ignored, err := loadConfig(&plugin.Context{Config: map[string]any{
			"retention_days": -1, "dir": "   ",
		}})
		if err != nil || ignored.retentionDays != defaultRetentionDays || ignored.dir != "data" {
			t.Fatalf("malformed retention_days/dir = %+v, %v", ignored, err)
		}
		bad := []map[string]any{
			{"backend": "bogus"},
			{"retention_days": int64(maxRetentionDays + 1)},
			{"retention_interval": "soon"},
			{"retention_interval": "0s"},
			{"retention_interval": "-1s"},
		}
		for _, cfg := range bad {
			if _, err := loadConfig(&plugin.Context{Config: cfg}); err == nil {
				t.Fatalf("loadConfig accepted invalid config %+v", cfg)
			}
		}
	})

	t.Run("setup-rejects-malformed-config", func(t *testing.T) {
		dir := t.TempDir()
		inst, err := setup(&plugin.Context{
			Ctx: context.Background(), Engine: engine.New(),
			Config: map[string]any{"backend": "bogus", "dir": dir},
		})
		if err == nil || inst != nil {
			t.Fatalf("setup = %#v, %v; want error", inst, err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 0 {
			t.Fatalf("malformed config created files: %v, %v", entries, err)
		}
	})

	t.Run("runtime-reload", func(t *testing.T) {
		dir := t.TempDir()
		cfg := map[string]any{"dir": dir, "backend": backendSQLite, "retention_days": 7}
		reg := plugin.NewRegistry()
		if err := reg.Register(permission.New); err != nil {
			t.Fatalf("Register permission: %v", err)
		}
		if err := reg.Register(New); err != nil {
			t.Fatalf("Register auditlog: %v", err)
		}
		eng := engine.New()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
		h, err := plugin.NewHost(plugin.HostConfig{
			Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: state.NewMemory(),
			Config: map[string]map[string]any{"auditlog": cfg, "permission": {"admins": []any{"u"}}},
		})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		if err := h.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(func() { _ = h.Stop(context.Background()) })
		inst1, _ := h.Get("auditlog")
		p1 := inst1.(*Plugin)
		p1.now = func() time.Time { return fixedAuditTestNow }
		if err := p1.Audit(Record{
			Time: fixedAuditTestNow.UTC().Add(-time.Hour), UserID: "u", Action: "command", Content: "/before",
		}); err != nil {
			t.Fatalf("Audit: %v", err)
		}

		cfg["retention_days"] = 3
		cfg["retention_interval"] = "2h"
		if err := h.ReloadPlugin(context.Background(), "auditlog"); err != nil {
			t.Fatalf("ReloadPlugin: %v", err)
		}
		inst2, _ := h.Get("auditlog")
		p2 := inst2.(*Plugin)
		p2.now = func() time.Time { return fixedAuditTestNow }
		if p2 == p1 {
			t.Fatal("reload did not create a new auditlog instance")
		}
		if p2.retention != 3 || p2.retentionInterval != 2*time.Hour {
			t.Fatalf("reloaded config = retention %d interval %v", p2.retention, p2.retentionInterval)
		}
		recs, err := p2.Recent(context.Background(), 10)
		if err != nil || len(recs) != 1 || recs[0].Content != "/before" {
			t.Fatalf("records after reload = %+v, %v", recs, err)
		}
		em := &emitter{}
		if err := eng.Process(engine.WithEmitter(context.Background(), em), ev("/ping", event.GroupRoleMember)); err != nil {
			t.Fatalf("Process /ping: %v", err)
		}
		recs, err = p2.Recent(context.Background(), 10)
		if err != nil || len(recs) != 2 || recs[1].Content != "/ping" {
			t.Fatalf("records after process = %+v, %v", recs, err)
		}
	})
}
