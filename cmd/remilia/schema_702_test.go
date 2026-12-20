package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/backup"
)

func TestCheckAcceptsResolvableReservedTenants702(t *testing.T) {
	for _, tenant := range []string{"plugin", "wasm", "connector", "@tenant"} {
		t.Run(tenant, func(t *testing.T) {
			root := t.TempDir()
			cfgPath := writeCLIBackupConfig(t, root, cliTestConfigOptions{
				Accounts:     []cliTestAccount{{Tenant: tenant, Platform: "onebot", Account: "10001"}},
				StateBackend: "file",
			})
			var stdout, stderr bytes.Buffer
			if err := runWith(context.Background(), []string{"--check", "--config", cfgPath}, &stdout, &stderr); err != nil {
				t.Fatalf("--check rejected resolvable tenant %q: %v (stderr=%s)", tenant, err, stderr.String())
			}
		})
	}
}

func TestCheckAndDoctorRejectReservedNodeClusterTenants702(t *testing.T) {
	for _, tenant := range []string{"@node", "@cluster"} {
		t.Run(tenant, func(t *testing.T) {
			root := t.TempDir()
			cfgPath := writeCLIBackupConfig(t, root, cliTestConfigOptions{
				Accounts:     []cliTestAccount{{Tenant: tenant, Platform: "onebot", Account: "10001"}},
				StateBackend: "file",
			})
			var stdout, stderr bytes.Buffer
			err := runWith(context.Background(), []string{"--check", "--config", cfgPath}, &stdout, &stderr)
			if err == nil {
				t.Fatalf("--check accepted reserved tenant %q", tenant)
			}
			for _, want := range []string{"identity: invalid account ref", tenant, "reserved", "node/cluster", "choose a different tenant"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("--check reserved tenant %q error missing %q: %v", tenant, want, err)
				}
			}

			stdout.Reset()
			stderr.Reset()
			code := runDoctorCommand([]string{"--config", cfgPath, "--json"}, &stdout, &stderr)
			if code != 1 {
				t.Fatalf("doctor reserved tenant %q exit = %d, want 1 (stdout=%s stderr=%s)", tenant, code, stdout.String(), stderr.String())
			}
			report := stdout.String()
			for _, want := range []string{tenant, "reserved", "config is invalid"} {
				if !strings.Contains(report, want) {
					t.Fatalf("doctor reserved tenant %q report missing %q: %s", tenant, want, report)
				}
			}
		})
	}
}

func TestBackupAndMigratePreflightFailClosedForReservedTenantAccounts702(t *testing.T) {
	ctx := context.Background()
	for _, tenant := range []string{"plugin", "wasm", "connector", "@tenant"} {
		accountKey := tenant + "/onebot/10001"
		cases := []struct {
			name      string
			logical   string
			key       string
			raw       []byte
			supported int
			reason    string
			wantErr   string
		}{
			{
				name: "future", logical: "fsm", key: "form/future",
				raw: []byte(`{"schema_version":99,"machine":"future"}`), supported: 1, reason: "incompatible",
				wantErr: "unsupported future schema version",
			},
			{
				name: "corrupt", logical: "ai.session", key: "chat:null",
				raw: []byte("null"), supported: 1, reason: "corrupt",
				wantErr: "corrupt record",
			},
		}
		for _, tc := range cases {
			t.Run(tenant+"/"+tc.name, func(t *testing.T) {
				root := t.TempDir()
				srcCfg := writeCLIBackupConfig(t, filepath.Join(root, "src"), cliTestConfigOptions{
					Accounts:     []cliTestAccount{{Tenant: tenant, Platform: "onebot", Account: "10001"}},
					StateBackend: "file",
				})
				seedCLIAccountEntries(t, srcCfg, accountKey, []cliSeedEntry{
					{Namespace: tc.logical, Key: tc.key, Value: tc.raw},
				})
				srcBefore := snapshotAccountValues649(t, snapshotCLIAccountRaw(t, srcCfg, accountKey))

				archive := filepath.Join(root, "schema702.rbk")
				code, out, errOut := execBackupCLI(t, ctx, "backup", "create", "--config", srcCfg, "--out", archive, "--offline")
				assertCode(t, code, 0, out, errOut)
				manifest, err := backup.InspectFile(archive)
				if err != nil {
					t.Fatalf("InspectFile: %v", err)
				}
				if len(manifest.StateSchemaIssues) != 1 {
					t.Fatalf("manifest schema issues = %+v, want 1", manifest.StateSchemaIssues)
				}
				issue := manifest.StateSchemaIssues[0]
				if issue.Namespace != accountKey+"/"+tc.logical || issue.Key != tc.key ||
					issue.Supported != tc.supported || issue.Reason != tc.reason {
					t.Fatalf("manifest issue = %+v, want %s/%s supported=%d reason=%s", issue, accountKey+"/"+tc.logical, tc.key, tc.supported, tc.reason)
				}

				code, out, errOut = execBackupCLI(t, ctx, "backup", "verify", "--archive", archive, "--config", srcCfg)
				if code == 0 {
					t.Fatalf("backup verify accepted %s record under tenant %q: %s", tc.name, tenant, out)
				}
				assertContainsFold(t, errOut+out, tc.wantErr)

				dstRoot := filepath.Join(root, "dst")
				dstCfg := writeCLIBackupConfig(t, dstRoot, cliTestConfigOptions{
					Accounts:     []cliTestAccount{{Tenant: tenant, Platform: "onebot", Account: "10001"}},
					StateBackend: "file",
				})
				seedCLIAccountEntries(t, dstCfg, accountKey, []cliSeedEntry{
					{Namespace: "state", Key: "marker", Value: []byte("target-keep")},
				})
				dstBefore := snapshotAccountValues649(t, snapshotCLIAccountRaw(t, dstCfg, accountKey))
				code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", dstCfg, "--archive", archive, "--offline", "--overwrite")
				if code == 0 {
					t.Fatalf("backup restore accepted %s record under tenant %q: %s", tc.name, tenant, out)
				}
				assertContainsFold(t, errOut+out, tc.wantErr)
				assertAccountSnapshotEqual649(t, dstBefore, snapshotAccountValues649(t, snapshotCLIAccountRaw(t, dstCfg, accountKey)))

				migrateRoot := filepath.Join(root, "migrate")
				code, out, errOut = execStateCLI(t, ctx, "state", "migrate", "--config", srcCfg,
					"--to-backend", "sqlite", "--to-dir", migrateRoot, "--offline")
				if code == 0 {
					t.Fatalf("state migrate accepted %s record under tenant %q: %s", tc.name, tenant, out)
				}
				assertContainsFold(t, errOut+out, tc.wantErr)
				dbPath := filepath.Join(migrateRoot, tenant, "onebot", "10001", "state.db")
				if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("failed migrate created destination db %s: %v", dbPath, err)
				}
				assertAccountSnapshotEqual649(t, srcBefore, snapshotAccountValues649(t, snapshotCLIAccountRaw(t, srcCfg, accountKey)))
			})
		}
	}
}
