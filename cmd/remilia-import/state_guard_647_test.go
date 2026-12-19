package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/acl"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

func writeImportV2Config(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.v2.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write v2 config: %v", err)
	}
	return path
}

func importerConfigForAccount(stateBlock, stateDir string) string {
	spoolDir := stateDir + "-spool"
	outboxDir := stateDir + "-outbox"
	return fmt.Sprintf(`version: 1
node:
  id: import-guard-test
state:
%s
accounts:
  - tenant: t
    platform: onebot
    account: a
    onebot:
      mode: reverse
      listen: "127.0.0.1:18080"
      path: "/"
    spool_dir: %s
    outbox_dir: %s
    state_dir: %s
`, stateBlock, filepath.ToSlash(spoolDir), filepath.ToSlash(outboxDir), filepath.ToSlash(stateDir))
}

// TestImporterRejectsStateDirBackendConflicts647 回归 #647：目录中已有
// state.db 时默认 file 后端必须拒绝导入；sqlite 后端遇到已有 file-state JSON
// 快照时同样拒绝；dry-run/正式导入都不产生任何写入。
func TestImporterRejectsStateDirBackendConflicts647(t *testing.T) {
	t.Run("file-into-existing-sqlite-dir", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			args []string
		}{
			{name: "default-file", args: nil},
			{name: "explicit-file", args: []string{"-state-backend", "file"}},
		} {
			for _, dryRun := range []bool{false, true} {
				t.Run(tc.name+"/dry-run="+fmt.Sprint(dryRun), func(t *testing.T) {
					f := newLegacyFixture(t)
					stateDir := filepath.Join(t.TempDir(), "state")
					if err := os.MkdirAll(stateDir, 0o700); err != nil {
						t.Fatalf("mkdir: %v", err)
					}
					if err := os.WriteFile(filepath.Join(stateDir, "state.db"), []byte("sqlite-state-sentinel"), 0o600); err != nil {
						t.Fatalf("write state.db: %v", err)
					}
					f.stateDir = stateDir
					before := snapshotStateDir(t, stateDir)
					args := f.args(tc.args...)
					if dryRun {
						args = append(args, "-dry-run")
					}
					stdout, _, err := runImportCLI(t, args...)
					if err == nil {
						t.Fatalf("import into sqlite dir with file backend succeeded:\n%s", stdout)
					}
					for _, want := range []string{"state backend mismatch", "state.db", "-state-backend sqlite"} {
						if !strings.Contains(err.Error(), want) {
							t.Fatalf("error = %q, want substring %q", err, want)
						}
					}
					if after := snapshotStateDir(t, stateDir); !maps.Equal(before, after) {
						t.Fatalf("rejected mismatch modified state dir:\nbefore=%v\nafter=%v", before, after)
					}
				})
			}
		}
	})

	t.Run("sqlite-into-existing-file-state-dir", func(t *testing.T) {
		for _, dryRun := range []bool{false, true} {
			t.Run("dry-run="+fmt.Sprint(dryRun), func(t *testing.T) {
				f := newLegacyFixture(t)
				stateDir := filepath.Join(t.TempDir(), "state")
				fileStore, err := filestore.Open(filestore.Config{Dir: stateDir})
				if err != nil {
					t.Fatalf("open file state: %v", err)
				}
				if err := state.Scoped(fileStore, "t/p/a").Put(context.Background(), permissionNamespace, "user:u1", []byte(`["admin"]`)); err != nil {
					t.Fatalf("seed file state: %v", err)
				}
				f.stateDir = stateDir
				before := snapshotStateDir(t, stateDir)
				args := f.args("-state-backend", "sqlite")
				if dryRun {
					args = append(args, "-dry-run")
				}
				stdout, _, err := runImportCLI(t, args...)
				if err == nil {
					t.Fatalf("sqlite import into file-state dir succeeded:\n%s", stdout)
				}
				for _, want := range []string{"state backend mismatch", "file-state snapshot", "-state-backend file"} {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("error = %q, want substring %q", err, want)
					}
				}
				if after := snapshotStateDir(t, stateDir); !maps.Equal(before, after) {
					t.Fatalf("rejected mismatch modified state dir:\nbefore=%v\nafter=%v", before, after)
				}
				if _, statErr := os.Stat(filepath.Join(stateDir, "state.db")); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("rejected sqlite import created state.db: %v", statErr)
				}
			})
		}
	})
}

// TestImporterConfigAwareBackendAndDirGuard647 回归 #647：-config 必须能
// 推断/校验运行时 state.backend 与账号 state dir；显式不匹配、redis/memory
// 或不存在的账号都要非零失败且不写任何 state，成功时写入配置指定的 state.db。
func TestImporterConfigAwareBackendAndDirGuard647(t *testing.T) {
	accountArgs := func(f *legacyFixture, stateDir string, extra ...string) []string {
		args := []string{
			"-db", f.dbPath,
			"-account", "t/onebot/a",
			"-v1-kv-root", f.root,
			"-state-dir", stateDir,
		}
		return append(args, extra...)
	}

	t.Run("config-infers-sqlite-dir", func(t *testing.T) {
		f := newLegacyFixture(t)
		stateDir := filepath.Join(t.TempDir(), "state")
		cfgPath := writeImportV2Config(t, importerConfigForAccount("  backend: sqlite", stateDir))

		before := snapshotStateDir(t, stateDir)
		stdout, stderr, err := runImportCLI(t, accountArgs(f, stateDir, "-config", cfgPath, "-dry-run")...)
		if err != nil {
			t.Fatalf("config-aware dry-run: %v (stderr=%s stdout=%s)", err, stderr, stdout)
		}
		for _, want := range []string{
			"state_backend=sqlite",
			"state_dir=" + stateDir,
			"dry-run: state backend=sqlite dir=" + stateDir,
			"dry-run: no state written",
		} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("dry-run stdout missing %q:\n%s", want, stdout)
			}
		}
		if after := snapshotStateDir(t, stateDir); !maps.Equal(before, after) {
			t.Fatalf("dry-run wrote files:\nbefore=%v\nafter=%v", before, after)
		}

		stdout, stderr, err = runImportCLI(t, accountArgs(f, stateDir, "-config", cfgPath)...)
		if err != nil {
			t.Fatalf("config-aware import: %v (stderr=%s stdout=%s)", err, stderr, stdout)
		}
		if !strings.Contains(stdout, "state_backend=sqlite") || !strings.Contains(stdout, "state="+stateDir) {
			t.Fatalf("import stdout missing target state info:\n%s", stdout)
		}
		if info, statErr := os.Stat(filepath.Join(stateDir, "state.db")); statErr != nil || info.Size() == 0 {
			t.Fatalf("config-aware import did not create state.db: info=%v err=%v", info, statErr)
		}
	})

	t.Run("config-inferred-dir-when-state-dir-omitted", func(t *testing.T) {
		f := newLegacyFixture(t)
		stateDir := filepath.Join(t.TempDir(), "from-config")
		cfgPath := writeImportV2Config(t, importerConfigForAccount("  backend: sqlite", stateDir))
		args := []string{"-db", f.dbPath, "-account", "t/onebot/a", "-v1-kv-root", f.root, "-config", cfgPath, "-dry-run"}
		stdout, stderr, err := runImportCLI(t, args...)
		if err != nil {
			t.Fatalf("config-aware dry-run without -state-dir: %v (stderr=%s stdout=%s)", err, stderr, stdout)
		}
		if !strings.Contains(stdout, "state_dir="+stateDir) {
			t.Fatalf("stdout does not show inferred config state dir %q:\n%s", stateDir, stdout)
		}
	})

	t.Run("explicit-backend-mismatch-rejected", func(t *testing.T) {
		f := newLegacyFixture(t)
		stateDir := filepath.Join(t.TempDir(), "state")
		cfgPath := writeImportV2Config(t, importerConfigForAccount("  backend: sqlite", stateDir))
		before := snapshotStateDir(t, stateDir)
		stdout, _, err := runImportCLI(t, accountArgs(f, stateDir, "-state-backend", "file", "-config", cfgPath)...)
		if err == nil {
			t.Fatalf("explicit mismatched backend succeeded:\n%s", stdout)
		}
		for _, want := range []string{"state backend mismatch", "-state-backend=file", "state.backend=sqlite"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %q, want substring %q", err, want)
			}
		}
		if after := snapshotStateDir(t, stateDir); !maps.Equal(before, after) {
			t.Fatalf("rejected config mismatch wrote files:\nbefore=%v\nafter=%v", before, after)
		}
	})

	t.Run("explicit-dir-mismatch-rejected", func(t *testing.T) {
		f := newLegacyFixture(t)
		configDir := filepath.Join(t.TempDir(), "config-state")
		otherDir := filepath.Join(t.TempDir(), "other-state")
		cfgPath := writeImportV2Config(t, importerConfigForAccount("  backend: sqlite", configDir))
		stdout, _, err := runImportCLI(t, accountArgs(f, otherDir, "-state-backend", "sqlite", "-config", cfgPath)...)
		if err == nil {
			t.Fatalf("explicit mismatched state dir succeeded:\n%s", stdout)
		}
		for _, want := range []string{"state dir mismatch", otherDir, configDir} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %q, want substring %q", err, want)
			}
		}
		if snap := snapshotStateDir(t, otherDir); len(snap) != 0 {
			t.Fatalf("rejected dir mismatch wrote files: %v", snap)
		}
	})

	t.Run("global-state-dir-path", func(t *testing.T) {
		f := newLegacyFixture(t)
		root := t.TempDir()
		expectedDir := filepath.Join(root, "t", "onebot", "a")
		cfgPath := writeImportV2Config(t, fmt.Sprintf(`version: 1
node:
  id: import-guard-test
state:
  backend: sqlite
  dir: %s
accounts:
  - tenant: t
    platform: onebot
    account: a
    onebot:
      mode: reverse
      listen: "127.0.0.1:18080"
      path: "/"
    spool_dir: %s
    outbox_dir: %s
    state_dir: %s
`, filepath.ToSlash(root), filepath.ToSlash(filepath.Join(root, "spool")), filepath.ToSlash(filepath.Join(root, "outbox")), filepath.ToSlash(filepath.Join(root, "unused"))))
		args := []string{"-db", f.dbPath, "-account", "t/onebot/a", "-v1-kv-root", f.root, "-config", cfgPath}
		stdout, stderr, err := runImportCLI(t, append(append([]string(nil), args...), "-dry-run")...)
		if err != nil {
			t.Fatalf("global state.dir dry-run: %v (stderr=%s stdout=%s)", err, stderr, stdout)
		}
		if !strings.Contains(stdout, "state_dir="+expectedDir) {
			t.Fatalf("global state.dir expected dir %q not reported:\n%s", expectedDir, stdout)
		}
		stdout, stderr, err = runImportCLI(t, args...)
		if err != nil {
			t.Fatalf("global state.dir import: %v (stderr=%s stdout=%s)", err, stderr, stdout)
		}
		if info, statErr := os.Stat(filepath.Join(expectedDir, "state.db")); statErr != nil || info.Size() == 0 {
			t.Fatalf("global state.dir import state.db missing: info=%v err=%v", info, statErr)
		}
		if snap := snapshotStateDir(t, filepath.Join(root, "unused")); len(snap) != 0 {
			t.Fatalf("global state.dir import wrote account state_dir instead: %v", snap)
		}
	})

	for _, backend := range []string{"redis", "memory"} {
		t.Run("unsupported-runtime-backend-"+backend, func(t *testing.T) {
			f := newLegacyFixture(t)
			stateDir := filepath.Join(t.TempDir(), "state")
			stateBlock := "  backend: " + backend
			if backend == "redis" {
				stateBlock += "\n  addr: redis.internal:6379"
			}
			cfgPath := writeImportV2Config(t, importerConfigForAccount(stateBlock, stateDir))
			stdout, _, err := runImportCLI(t, accountArgs(f, stateDir, "-config", cfgPath, "-dry-run")...)
			if err == nil {
				t.Fatalf("config with state.backend=%s was accepted:\n%s", backend, stdout)
			}
			if !strings.Contains(err.Error(), "state.backend") || !strings.Contains(err.Error(), backend) {
				t.Fatalf("error = %q, want state.backend %s refusal", err, backend)
			}
			if snap := snapshotStateDir(t, stateDir); len(snap) != 0 {
				t.Fatalf("unsupported runtime backend wrote files: %v", snap)
			}
		})
	}
}

// TestImporterHelpAndDryRunReportTargetBackend647 回归 #647：help 与 dry-run
// 必须明确显示目标后端；目标 backend 写入输出摘要。
func TestImporterHelpAndDryRunReportTargetBackend647(t *testing.T) {
	var helpOut, helpErr strings.Builder
	err := runWith([]string{"-h"}, &helpOut, &helpErr)
	if !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("runWith(-h) error = %v, want flag.ErrHelp", err)
	}
	for _, want := range []string{"-state-backend", "file | sqlite", "state.backend", "-config"} {
		if !strings.Contains(helpErr.String(), want) {
			t.Fatalf("help output missing %q:\n%s", want, helpErr.String())
		}
	}
	if !strings.Contains(helpErr.String(), `default "file"`) {
		t.Fatalf("help output should show default file:\n%s", helpErr.String())
	}

	f := newLegacyFixture(t)
	stateDir := filepath.Join(t.TempDir(), "state")
	f.stateDir = stateDir
	stdout, stderr, err := runImportCLI(t, f.args("-state-backend", "sqlite", "-dry-run")...)
	if err != nil {
		t.Fatalf("sqlite dry-run: %v (stderr=%s)", err, stderr)
	}
	for _, want := range []string{"state_backend=sqlite", "state_dir=" + stateDir, "dry-run: state backend=sqlite", "dry-run: no state written"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("sqlite dry-run output missing %q:\n%s", want, stdout)
		}
	}
}

type importTestEmitter647 struct{ effects []effect.Effect }

func (e *importTestEmitter647) Emit(_ context.Context, eff effect.Effect) error {
	e.effects = append(e.effects, eff)
	return nil
}

func importTestEvent647(user, text string) event.Event {
	return event.Event{
		ID: "e-647", DedupKey: "d-647", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat:     event.Chat{ID: "g", IsGroup: true},
		Sender:   event.User{ID: user, GroupRole: event.GroupRoleMember},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

// TestImporterSQLiteStateReadableByV2RuntimePermissionAndACL647 回归 #647：
// 用 --state-backend sqlite 导入后，v2 运行时的 permission 与 ACL 插件必须
// 从 state.db 读到迁移的权限/ACL（admin 授权、精确授权与 blacklist 拦截）。
func TestImporterSQLiteStateReadableByV2RuntimePermissionAndACL647(t *testing.T) {
	f := newLegacyFixture(t)
	stdout, stderr, err := runImportCLI(t, f.args("-state-backend", "sqlite")...)
	if err != nil {
		t.Fatalf("sqlite import: %v (stderr=%s stdout=%s)", err, stderr, stdout)
	}
	store, closeStore := openTestStateStore(t, "sqlite", f.stateDir)
	defer closeStore()

	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	scoped := state.Scoped(store, account.Key())
	reg := plugin.NewRegistry()
	for _, factory := range []plugin.Factory{permission.New, acl.New} {
		if err := reg.Register(factory); err != nil {
			t.Fatalf("register plugin: %v", err)
		}
	}
	eng := engine.New()
	eng.OnCommand(event.KindGroupMessage, "ping").ID("ping-647").Handle(func(c *engine.Context) error {
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "pong"})
	})
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeAccount,
		Account:  &account,
		Registry: reg,
		Engine:   eng,
		State:    scoped,
		Config:   map[string]map[string]any{"acl": {}, "permission": {}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(context.Background()); err != nil {
		t.Fatalf("Host.Start: %v", err)
	}
	t.Cleanup(func() { _ = host.Stop(context.Background()) })

	inst, ok := host.Get("permission")
	if !ok {
		t.Fatal("permission plugin instance missing")
	}
	perm := inst.(*permission.Plugin)
	ctx := context.Background()
	u1 := event.Event{Sender: event.User{ID: "u1"}}
	for _, want := range []string{"admin", "command:weather:run"} {
		if !perm.Authorize(ctx, u1, want) {
			t.Fatalf("imported sqlite permission for u1 does not authorize %q", want)
		}
	}
	if perm.Authorize(ctx, u1, "owner") {
		t.Fatal("imported v1 admin unexpectedly authorized owner")
	}

	emitter := &importTestEmitter647{}
	runCtx := engine.WithEmitter(ctx, emitter)
	if err := eng.Process(runCtx, importTestEvent647("u1", "/ping")); err != nil {
		t.Fatalf("process u1: %v", err)
	}
	if len(emitter.effects) != 1 {
		t.Fatalf("allowed u1 effects = %d, want 1", len(emitter.effects))
	}
	emitter.effects = nil
	if err := eng.Process(runCtx, importTestEvent647("u2", "/ping")); err != nil {
		t.Fatalf("process u2: %v", err)
	}
	if len(emitter.effects) != 0 {
		t.Fatalf("imported blacklist user u2 was not blocked; effects=%+v", emitter.effects)
	}
}
