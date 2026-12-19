package doctor

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

func addSecondSharedAccount646(t *testing.T, in Input) (string, Account) {
	t.Helper()
	first := in.Config.Accounts[0]
	second := testAccount(t, t.TempDir(), identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "10002"})
	second.StateDir = first.StateDir
	second.OutboxDir = first.OutboxDir
	second.SpoolDir = first.SpoolDir
	in.Config.Accounts = append(in.Config.Accounts, second)
	return second.Ref.Key(), second
}

// TestDoctorReportsDirectoryAndListenCollisions646 回归 #646：即使没有
// ConfigErr，doctor 也必须报告重叠账号目录与重复监听（不再静默 dedup），
// 错误/detail 点名双方账号、字段与路径/地址；显式 unsafe opt-in 仅放行
// 对应目录冲突并记录 acknowledgement。
func TestDoctorReportsDirectoryAndListenCollisions646(t *testing.T) {
	in := baseInput(t)
	_, second := addSecondSharedAccount646(t, in)
	report := Run(context.Background(), in)
	if !report.Failed() {
		t.Fatalf("doctor did not fail on shared dirs: %+v", report.Summary)
	}
	configCheck := findCheck(t, report, "config")
	if configCheck.Status != StatusFail {
		t.Fatalf("config check = %+v, want fail", configCheck)
	}
	for _, want := range []string{
		"directory collision",
		"default/onebot/10001",
		second.Ref.Key(),
		"spool_dir",
		in.Config.Accounts[0].SpoolDir,
	} {
		if !strings.Contains(configCheck.Message, want) {
			t.Fatalf("config check message = %q, want substring %q", configCheck.Message, want)
		}
	}
	if details := fmt.Sprint(configCheck.Details); !strings.Contains(details, "topology_collisions") || !strings.Contains(details, "allowed:false") {
		t.Fatalf("config check details = %v, want unallowed topology collision", configCheck.Details)
	}
	// 原实现 data-dir 静默去重；现在也必须失败并报告冲突。
	dataDir := findCheck(t, report, "data-dir")
	if dataDir.Status != StatusFail {
		t.Fatalf("data-dir check = %+v, want fail on overlapping dirs", dataDir)
	}
	if !strings.Contains(dataDir.Message, "directory collision") {
		t.Fatalf("data-dir message = %q, want directory collision", dataDir.Message)
	}

	// 显式 opt-in：config/data-dir 通过并记录豁免。
	inAllow := baseInput(t)
	addSecondSharedAccount646(t, inAllow)
	inAllow.Config.AllowUnsafeSharedDirs = true
	allowReport := Run(context.Background(), inAllow)
	if allowReport.Failed() {
		t.Fatalf("doctor with allow_unsafe_shared_dirs failed: %+v", allowReport.Checks)
	}
	allowConfig := findCheck(t, allowReport, "config")
	if allowConfig.Status != StatusPass ||
		!strings.Contains(allowConfig.Message, "unsafe opt-in enabled") ||
		!strings.Contains(allowConfig.Message, "ha.allow_unsafe_shared_dirs") {
		t.Fatalf("opt-in config check = %+v, want acknowledgement", allowConfig)
	}
	if details := fmt.Sprint(allowConfig.Details); !strings.Contains(details, "allowed:true") {
		t.Fatalf("opt-in config details = %v, want allowed collision recorded", allowConfig.Details)
	}
	allowDataDir := findCheck(t, allowReport, "data-dir")
	if allowDataDir.Status == StatusFail {
		t.Fatalf("opt-in data-dir check = %+v, want pass/skip", allowDataDir)
	}

	// 监听冲突不属于目录 unsafe opt-in 可放行范围。
	inListen := baseInput(t)
	inListen.Config.AllowUnsafeSharedDirs = true
	inListen.Config.Listeners = []Listener{
		{Owner: "admin.listen", Address: "0.0.0.0:18090"},
		{Owner: "account[0] (default/onebot/10001) onebot.listen", Address: "127.0.0.1:18090"},
	}
	listenReport := Run(context.Background(), inListen)
	if !listenReport.Failed() {
		t.Fatalf("doctor did not fail on listener collision: %+v", listenReport.Summary)
	}
	listenCheck := findCheck(t, listenReport, "config")
	if listenCheck.Status != StatusFail ||
		!strings.Contains(listenCheck.Message, "listen address collision") ||
		!strings.Contains(listenCheck.Message, "admin.listen") ||
		!strings.Contains(listenCheck.Message, "account[0]") {
		t.Fatalf("listener config check = %+v, want actionable collision", listenCheck)
	}
}

// TestDoctorReportsNodeFileOutboxAndUnsafeOptIn646 回归 #646：doctor 对
// ha.mode=node + file outbox 默认失败；显式 ha.outbox.allow_unsafe_file
// 通过并在 config 检查中确认 opt-in。
func TestDoctorReportsNodeFileOutboxAndUnsafeOptIn646(t *testing.T) {
	in := baseInput(t)
	in.Config.HAMode = "node"
	in.Config.Outbox.Backend = "file"
	report := Run(context.Background(), in)
	if !report.Failed() {
		t.Fatal("doctor did not fail on node+file outbox")
	}
	check := findCheck(t, report, "config")
	if check.Status != StatusFail ||
		!strings.Contains(check.Message, "ha.mode node") ||
		!strings.Contains(check.Message, "allow_unsafe_file") {
		t.Fatalf("node+file config check = %+v, want actionable failure", check)
	}

	inAllow := baseInput(t)
	inAllow.Config.HAMode = "node"
	inAllow.Config.Outbox.Backend = "file"
	inAllow.Config.AllowUnsafeFileOutbox = true
	allowReport := Run(context.Background(), inAllow)
	if allowReport.Failed() {
		t.Fatalf("doctor node+file opt-in failed: %+v", allowReport.Checks)
	}
	allowCheck := findCheck(t, allowReport, "config")
	if allowCheck.Status != StatusPass ||
		!strings.Contains(allowCheck.Message, "ha.outbox.allow_unsafe_file") ||
		!strings.Contains(allowCheck.Message, "unsafe opt-in enabled") {
		t.Fatalf("node+file opt-in config check = %+v, want acknowledgement", allowCheck)
	}
}
