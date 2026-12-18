package doctor

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func benchDoctorInput(b *testing.B) Input {
	b.Helper()
	root := b.TempDir()
	ref := identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "10001"}
	dir := filepath.Join(root, ref.Tenant, ref.Platform, ref.Account)
	account := Account{
		Ref:       ref,
		StateDir:  filepath.Join(dir, "state"),
		SpoolDir:  filepath.Join(dir, "spool"),
		OutboxDir: filepath.Join(dir, "outbox"),
	}
	for _, path := range []string{account.StateDir, account.SpoolDir, account.OutboxDir} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			b.Fatal(err)
		}
	}
	registry := plugin.NewRegistry()
	if err := registry.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{Manifest: plugin.Manifest{
			APIVersion: "v2", Name: "ping", Version: "1.0.0",
			Scope: plugin.ScopeAccount, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
		}}
	}); err != nil {
		b.Fatal(err)
	}
	return Input{
		Version: "test",
		Config: &Config{
			Node:   "node-a",
			State:  StateBackend{Backend: "memory"},
			Lease:  LeaseBackend{Backend: "memory"},
			Spool:  SpoolBackend{Backend: "wal"},
			Outbox: OutboxBackend{Backend: "file"},
			Admin:  AdminConfig{Listen: "127.0.0.1:8090"},
			Accounts: []Account{
				account,
			},
		},
		Registry: registry,
	}
}

// BenchmarkDoctorRunOffline 测量完整离线自检：单个 goroutine，1 个账号、
// 内存 state/lease、wal spool、file outbox 目录与 1 个已注册插件，执行全部
// 10 项检查（含目录可写探测与插件校验），测量一次 Run 的延迟与分配。
func BenchmarkDoctorRunOffline(b *testing.B) {
	in := benchDoctorInput(b)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		report := Run(ctx, in)
		if report.Summary.Fail != 0 {
			b.Fatalf("doctor failures: %+v", report.Summary)
		}
	}
}
