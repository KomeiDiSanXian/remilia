package pkgmgr

// Regression tests for #916: a failed rollback restore must retain the
// prepared transaction journal and every referenced old-* backup so Recover
// can complete after the transient fault clears.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func assertPendingJournalAndBackupsRetained916(t *testing.T, env *testEnv, wantOperation string, before map[string][]byte) (*journal, string) {
	t.Helper()
	j, err := loadJournal(env.stateDir)
	if err != nil {
		t.Fatalf("transaction journal missing after failed rollback: %v", err)
	}
	if j.Schema != JournalSchema || j.State != journalPrepared || j.Operation != wantOperation || j.Plugin != "weather" {
		t.Fatalf("pending journal = schema:%d state:%q operation:%q plugin:%q", j.Schema, j.State, j.Operation, j.Plugin)
	}
	stageDir := filepath.Join(env.stateDir, filepath.FromSlash(j.StageDir))
	info, statErr := os.Stat(stageDir)
	if statErr != nil || !info.IsDir() {
		t.Fatalf("transaction stage %s missing after failed rollback: %v", stageDir, statErr)
	}
	oldFiles := 0
	for _, op := range j.Ops {
		if !op.OldExists {
			continue
		}
		oldFiles++
		if op.OldFile == "" {
			t.Fatalf("journal op for %s has OldExists without OldFile", op.Path)
		}
		backup, readErr := os.ReadFile(filepath.Join(stageDir, op.OldFile))
		if readErr != nil {
			t.Fatalf("old backup %s for %s missing after failed rollback: %v", op.OldFile, op.Path, readErr)
		}
		if want, ok := before[op.Path]; ok && !bytes.Equal(backup, want) {
			t.Fatalf("old backup %s for %s does not match pre-transaction content", op.OldFile, op.Path)
		}
	}
	if oldFiles == 0 {
		t.Fatal("pending journal has no referenced old-* backups")
	}
	return j, stageDir
}

func TestFailedRollbackRestoreRetainsJournalBackupsAndRecovers916(t *testing.T) {
	cases := []struct {
		name          string
		prepare       func(t *testing.T) (*testEnv, int)
		run           func(context.Context, *Manager) error
		wantOperation string
		wantVersion   string
	}{
		{
			name: "install",
			prepare: func(t *testing.T) (*testEnv, int) {
				env := newTestEnv(t)
				reg := env.newRegistry()
				reg.addWasm(env.key, "weather", "1.0.0", "", "", minimalWasm("916-install"))
				return env, 0
			},
			run: func(ctx context.Context, mgr *Manager) error {
				_, err := mgr.Install(ctx, InstallRequest{Name: "weather"})
				return err
			},
			wantOperation: "install",
		},
		{
			name: "update",
			prepare: func(t *testing.T) (*testEnv, int) {
				env := newTestEnv(t)
				reg := env.newRegistry()
				reg.addWasm(env.key, "weather", "1.0.0", "", "", minimalWasm("916-update-1.0"))
				if _, err := env.manager().Install(context.Background(), InstallRequest{Name: "weather"}); err != nil {
					t.Fatalf("install: %v", err)
				}
				reg.addWasm(env.key, "weather", "1.1.0", "", "", minimalWasm("916-update-1.1"))
				return env, 2
			},
			run: func(ctx context.Context, mgr *Manager) error {
				_, err := mgr.Update(ctx, UpdateRequest{Name: "weather"})
				return err
			},
			wantOperation: "update",
			wantVersion:   "1.0.0",
		},
		{
			name: "remove",
			prepare: func(t *testing.T) (*testEnv, int) {
				env, _ := installOneForTest(t)
				return env, 2
			},
			run: func(ctx context.Context, mgr *Manager) error {
				_, err := mgr.Remove(ctx, "weather")
				return err
			},
			wantOperation: "remove",
			wantVersion:   "1.0.0",
		},
		{
			name: "rollback",
			prepare: func(t *testing.T) (*testEnv, int) {
				env := newTestEnv(t)
				reg := env.newRegistry()
				reg.addWasm(env.key, "weather", "1.0.0", "", "", minimalWasm("916-rollback-1.0"))
				mgr := env.manager()
				if _, err := mgr.Install(context.Background(), InstallRequest{Name: "weather"}); err != nil {
					t.Fatalf("install: %v", err)
				}
				reg.addWasm(env.key, "weather", "1.1.0", "", "", minimalWasm("916-rollback-1.1"))
				if _, err := mgr.Update(context.Background(), UpdateRequest{Name: "weather"}); err != nil {
					t.Fatalf("update: %v", err)
				}
				return env, 2
			},
			run: func(ctx context.Context, mgr *Manager) error {
				_, err := mgr.Rollback(ctx, "weather")
				return err
			},
			wantOperation: "rollback",
			wantVersion:   "1.1.0",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env, faultIndex := tc.prepare(t)
			paths := []string{
				ManagedArtifactPath(env.installDir, "weather"),
				ManagedManifestPath(env.installDir, "weather"),
				env.configPath,
				env.lockPath,
				statePath(env.stateDir),
			}
			before := snapshotPaths(t, paths...)

			mgr := env.manager()
			var sabotageErr error
			mgr.txnHook = func(event string, index int, _ string) error {
				if event != "after-op" || index != faultIndex {
					return nil
				}
				// Turn the config target into a directory so restoring it fails
				// deterministically while all old-* backups remain untouched.
				if err := os.Remove(env.configPath); err != nil {
					sabotageErr = fmt.Errorf("remove config for fault injection: %w", err)
					return sabotageErr
				}
				if err := os.Mkdir(env.configPath, 0o700); err != nil {
					sabotageErr = fmt.Errorf("create config directory for fault injection: %w", err)
					return sabotageErr
				}
				return errors.New("disk full simulated")
			}

			err := tc.run(context.Background(), mgr)
			if sabotageErr != nil {
				t.Fatalf("fault injection setup failed: %v", sabotageErr)
			}
			if err == nil {
				t.Fatal("double fault unexpectedly succeeded")
			}
			if !errors.Is(err, ErrTransactionPending) {
				t.Fatalf("double fault err = %v, want ErrTransactionPending", err)
			}
			if !strings.Contains(err.Error(), "disk full simulated") || !strings.Contains(err.Error(), "rollback failed") {
				t.Fatalf("double fault err = %v, want cause and rollback failure", err)
			}
			if !strings.Contains(err.Error(), journalPath(env.stateDir)) {
				t.Fatalf("double fault err = %v, want retained journal path", err)
			}

			j, stageDir := assertPendingJournalAndBackupsRetained916(t, env, tc.wantOperation, before)

			// While the fault persists, Recover must fail honestly and keep all
			// recovery material intact for a later attempt.
			pending, recoverErr := env.manager().Recover(context.Background())
			if recoverErr == nil || !errors.Is(recoverErr, ErrTransactionPending) {
				t.Fatalf("Recover while fault persists = %+v err=%v, want ErrTransactionPending", pending, recoverErr)
			}
			j2, stageDir2 := assertPendingJournalAndBackupsRetained916(t, env, tc.wantOperation, before)
			if j2.ID != j.ID || stageDir2 != stageDir {
				t.Fatalf("pending transaction changed: id %q->%q stage %q->%q", j.ID, j2.ID, stageDir, stageDir2)
			}

			// Clear the transient fault: Recover must restore pre-transaction
			// artifacts, config, lockfile and state.
			if err := os.Remove(env.configPath); err != nil {
				t.Fatalf("clear restore fault: %v", err)
			}
			result, err := env.manager().Recover(context.Background())
			if err != nil || !result.Recovered || result.Action != "rolled-back" || result.Operation != tc.wantOperation || result.Plugin != "weather" {
				t.Fatalf("Recover after fault cleared = %+v err=%v", result, err)
			}
			if _, statErr := os.Stat(journalPath(env.stateDir)); !os.IsNotExist(statErr) {
				t.Fatalf("journal remains after recovery: %v", statErr)
			}
			if _, statErr := os.Stat(stageDir); !os.IsNotExist(statErr) {
				t.Fatalf("stage remains after recovery: %v", statErr)
			}
			assertSnapshotEqual(t, before, paths...)

			verify, err := env.manager().Verify(context.Background(), VerifyRequest{})
			if err != nil || !verify.OK {
				t.Fatalf("verify after recovery = %+v err=%v", verify, err)
			}
			if tc.wantVersion == "" {
				if len(verify.Plugins) != 0 {
					t.Fatalf("verify after install recovery = %+v, want no plugins", verify.Plugins)
				}
			} else if len(verify.Plugins) != 1 || verify.Plugins[0].Version != tc.wantVersion {
				t.Fatalf("verify after recovery = %+v, want version %s", verify.Plugins, tc.wantVersion)
			}

			// Repeated recovery is a no-op and does not touch restored files.
			again, err := env.manager().Recover(context.Background())
			if err != nil || again.Recovered {
				t.Fatalf("second Recover = %+v err=%v, want no-op", again, err)
			}
			assertSnapshotEqual(t, before, paths...)
		})
	}
}

func TestCleanupStagePreservesBackupsWhileJournalExists916(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	stageDir := filepath.Join(stateDir, "tmp", "txn-916")
	writeTestFile(t, filepath.Join(stageDir, "old-0"), []byte("old-content"))
	j := &journal{
		Schema: JournalSchema, ID: "txn-916", Operation: "update", Plugin: "weather",
		State: journalPrepared, StageDir: "tmp/txn-916",
		Ops: []fileOp{{
			Path: filepath.Join(t.TempDir(), "plugin.wasm"), Mode: 0o600,
			OldExists: true, OldFile: "old-0",
		}},
	}
	if err := saveJournal(stateDir, j); err != nil {
		t.Fatalf("saveJournal: %v", err)
	}
	tx := &txn{stateDir: stateDir, stageDir: stageDir}
	tx.cleanupStage()
	tx.cleanupStage()
	if _, err := os.Stat(filepath.Join(stageDir, "old-0")); err != nil {
		t.Fatalf("cleanupStage deleted backup while journal exists: %v", err)
	}
	if _, err := os.Stat(journalPath(stateDir)); err != nil {
		t.Fatalf("cleanupStage removed journal: %v", err)
	}
	if err := os.Remove(journalPath(stateDir)); err != nil {
		t.Fatalf("remove journal: %v", err)
	}
	tx.cleanupStage()
	if _, err := os.Stat(stageDir); !os.IsNotExist(err) {
		t.Fatalf("cleanupStage kept stage without journal: %v", err)
	}
	tx.cleanupStage()
}
