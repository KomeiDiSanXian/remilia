package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/all"
)

// TestDocsBuiltinPluginInventoryMatchesFactories763 回归 #763：
// 当前用户文档声明的内置插件数量与清单必须与 builtin/all 工厂列表一致，
// docs/v2/builtin-plugins.md 表格必须覆盖全部 manifest 名，且当前文档不得
// 残留旧的 29 个 builtin 声明。
func TestDocsBuiltinPluginInventoryMatchesFactories763(t *testing.T) {
	factories := all.Factories()
	if len(factories) != 30 {
		t.Fatalf("all.Factories() count = %d, want 30 builtin plugins (update docs if changed intentionally)", len(factories))
	}
	names := make(map[string]struct{}, len(factories))
	for _, factory := range factories {
		if factory == nil {
			t.Fatal("nil factory in builtin/all.Factories()")
		}
		descriptor := factory()
		if descriptor == nil {
			t.Fatal("factory returned nil descriptor")
		}
		name := strings.TrimSpace(descriptor.Manifest.Name)
		if name == "" {
			t.Fatalf("factory %T returned empty manifest name", factory)
		}
		if _, dup := names[name]; dup {
			t.Fatalf("duplicate builtin manifest name %q", name)
		}
		names[name] = struct{}{}
	}

	doc := readRepoFile(t, "docs", "v2", "builtin-plugins.md")
	if !strings.Contains(doc, fmt.Sprintf("共 **%d** 个", len(names))) {
		t.Fatalf("docs/v2/builtin-plugins.md must state count %d builtin plugins", len(names))
	}
	rowRE := regexp.MustCompile("(?m)^\\|\\s*`([a-z0-9_.-]+)`")
	documented := make(map[string]struct{})
	for _, match := range rowRE.FindAllStringSubmatch(doc, -1) {
		documented[match[1]] = struct{}{}
	}
	for name := range names {
		if _, ok := documented[name]; !ok {
			t.Errorf("docs/v2/builtin-plugins.md table missing builtin plugin %q", name)
		}
	}
	for name := range documented {
		if _, ok := names[name]; !ok {
			t.Errorf("docs/v2/builtin-plugins.md table lists unknown builtin plugin %q", name)
		}
	}
	if len(documented) != len(names) {
		t.Fatalf("docs/v2/builtin-plugins.md table has %d plugins, want %d", len(documented), len(names))
	}

	staleRE := regexp.MustCompile(`(?i)(29\s*个?\s*(?:builtin|内置|built-in)|(?:builtin|内置|built-in)[^\n]{0,16}\b29\b|当前\s*(?:\*\*)?29(?:\*\*)?\s*个)`)
	docsRoot := filepath.Join("..", "..", "docs")
	err := filepath.WalkDir(docsRoot, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if entry.Name() == "notes" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.EqualFold(filepath.Ext(path), ".md") {
			return nil
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if loc := staleRE.FindIndex(raw); loc != nil {
			rel, _ := filepath.Rel(filepath.Join("..", ".."), path)
			t.Errorf("%s still contains stale builtin count near %q", filepath.ToSlash(rel), string(raw[loc[0]:loc[1]]))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("scan docs for stale builtin counts: %v", err)
	}
	readme := readRepoFile(t, "README.md")
	if loc := staleRE.FindIndex([]byte(readme)); loc != nil {
		t.Errorf("README.md still contains stale builtin count near %q", readme[loc[0]:loc[1]])
	}
}

// TestReleaseDocsRunbookAndFAQMatchImplementation763 回归 #763：发布 runbook 的
// Distribution 产物与 nightly 版本公式必须和 goreleaser/nightly workflow 一致；
// FAQ 必须说明已实现的 v1 messagelog 导入及已知映射限制。
func TestReleaseDocsRunbookAndFAQMatchImplementation763(t *testing.T) {
	runbook := readRepoFile(t, "docs", "04-operations", "RELEASE_RUNBOOK.md")
	distributionRow := ""
	for line := range strings.SplitSeq(runbook, "\n") {
		if strings.HasPrefix(line, "| Distribution |") {
			distributionRow = line
			break
		}
	}
	if distributionRow == "" {
		t.Fatal("RELEASE_RUNBOOK.md missing Distribution row")
	}
	for _, artifact := range []string{"remilia", "remilia-dlq", "remilia-import", "remilia-replay"} {
		if !strings.Contains(distributionRow, artifact) {
			t.Errorf("RELEASE_RUNBOOK.md Distribution artifacts missing %q: %s", artifact, distributionRow)
		}
	}
	for _, want := range []string{
		"remilia-<latest-stable-framework-tag>-nightly.<UTC YYYYMMDD>",
		"remilia-v2.0.0-nightly.20261227",
	} {
		if !strings.Contains(runbook, want) {
			t.Errorf("RELEASE_RUNBOOK.md missing nightly convention %q", want)
		}
	}
	if strings.Contains(runbook, "remilia-v<latest-stable-framework-tag>") {
		t.Fatal("RELEASE_RUNBOOK.md still contains double-v nightly formula")
	}
	nightlyWorkflow := readRepoFile(t, ".github", "workflows", "nightly.yml")
	if !strings.Contains(nightlyWorkflow, `version="remilia-${base}-nightly.${date}"`) {
		t.Fatal(".github/workflows/nightly.yml nightly version formula changed; align RELEASE_RUNBOOK.md")
	}

	faq := readRepoFile(t, "docs", "FAQ.md")
	for _, want := range []string{
		"remilia-import -types messagelog",
		"V2_MIGRATION.md",
		"CHANGELOG.md",
		"request/reply",
		"墓碑",
		"direction=out",
	} {
		if !strings.Contains(faq, want) {
			t.Errorf("docs/FAQ.md missing messagelog import statement %q", want)
		}
	}
	for _, stale := range []string{
		"v1 messagelog 导入未包含",
		"需手工导出 JSONL",
		"相关 scope 决定见 #167",
	} {
		if strings.Contains(faq, stale) {
			t.Errorf("docs/FAQ.md still contains stale messagelog claim %q", stale)
		}
	}
}

// TestConfigExampleAndQuickrefDrift763 回归 #763：config.example.yaml 必须展示
// 已实现的 lease/QQ/placement 字段并修正重复注释；quickref 的 state 默认目录
// 说明必须与当前 internal/app 代码一致。
func TestConfigExampleAndQuickrefDrift763(t *testing.T) {
	raw := readRepoFile(t, "config.example.yaml")
	for _, field := range []string{
		"# allow_unsafe_redis: true",
		"# namespace: default",
		"match_account_labels:",
		"accounts:",
		"labels:",
	} {
		if !strings.Contains(raw, field) {
			t.Errorf("config.example.yaml missing documented field/example %q", field)
		}
	}
	qqStart := strings.Index(raw, "# QQ 官方机器人")
	qqEnd := strings.Index(raw, "# 企业微信智能机器人")
	if qqStart < 0 || qqEnd < 0 || qqEnd <= qqStart {
		t.Fatal("config.example.yaml missing QQ example block")
	}
	qqBlock := raw[qqStart:qqEnd]
	for _, field := range []string{
		"base_url:",
		"token_url:",
		"intents:",
	} {
		if !strings.Contains(qqBlock, field) {
			t.Errorf("config.example.yaml QQ example block missing %q", field)
		}
	}
	leaseStart := strings.Index(raw, "\n  lease:\n")
	if leaseStart < 0 {
		t.Fatal("config.example.yaml missing ha.lease block")
	}
	leaseEnd := strings.Index(raw[leaseStart:], "\n  spool:")
	if leaseEnd < 0 {
		t.Fatal("config.example.yaml missing ha.spool block after ha.lease")
	}
	leaseBlock := raw[leaseStart : leaseStart+leaseEnd]
	for _, field := range []string{"allow_unsafe_redis", "namespace:"} {
		if !strings.Contains(leaseBlock, field) {
			t.Errorf("config.example.yaml ha.lease block missing %q", field)
		}
	}
	if strings.Contains(raw, "（<=10000）（<=10000）") {
		t.Fatal("config.example.yaml still contains duplicated （<=10000） comment typo")
	}

	quickref := readRepoFile(t, "docs", "02-user-guides", "CONFIGURATION_QUICKREF.md")
	for _, want := range []string{
		"data/v2/<tenant>/<platform>/<account>/state",
		"<state_dir>/state.db",
		`# dir: ""`,
	} {
		if !strings.Contains(quickref, want) {
			t.Errorf("CONFIGURATION_QUICKREF.md missing current state default/path description %q", want)
		}
	}
	if strings.Contains(quickref, "# dir: data/v2/state") {
		t.Fatal("CONFIGURATION_QUICKREF.md still claims data/v2/state is the file/sqlite default")
	}
}

// TestBackupCLIUsageListsImplementedFlags763 回归 #763：`remilia backup` 顶层
// usage 与各子命令 --help 必须列出 parseBackup*Args 已实现的 flags。
func TestBackupCLIUsageListsImplementedFlags763(t *testing.T) {
	var stdout, stderr strings.Builder
	code := runBackupCommand([]string{"--help"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("backup --help exit = %d, want 0 (stderr=%s)", code, stderr.String())
	}
	usage := stdout.String()
	lines := make(map[string]string)
	for line := range strings.SplitSeq(usage, "\n") {
		switch {
		case strings.HasPrefix(line, "  remilia backup create "):
			lines["create"] = line
		case strings.HasPrefix(line, "  remilia backup verify "):
			lines["verify"] = line
		case strings.HasPrefix(line, "  remilia backup restore "):
			lines["restore"] = line
		}
	}
	wants := map[string][]string{
		"create":  {"--include-plugin-scope"},
		"verify":  {"--json"},
		"restore": {"--audit-path"},
	}
	for subcommand, flags := range wants {
		line, ok := lines[subcommand]
		if !ok {
			t.Errorf("backup --help missing %s usage line", subcommand)
			continue
		}
		for _, flag := range flags {
			if !strings.Contains(line, flag) {
				t.Errorf("backup --help %s line missing %s: %s", subcommand, flag, line)
			}
		}
	}

	for _, tc := range []struct {
		subcommand string
		args       []string
		flag       string
	}{
		{"create", []string{"create", "--help"}, "--include-plugin-scope"},
		{"verify", []string{"verify", "--help"}, "--json"},
		{"restore", []string{"restore", "--help"}, "--audit-path"},
	} {
		t.Run(tc.subcommand, func(t *testing.T) {
			var out, errOut strings.Builder
			if code := runBackupCommand(tc.args, &out, &errOut); code != 0 {
				t.Fatalf("backup %s --help exit = %d, want 0 (stderr=%s)", tc.subcommand, code, errOut.String())
			}
			combined := out.String() + errOut.String()
			if !strings.Contains(combined, "usage: remilia backup "+tc.subcommand) {
				t.Fatalf("backup %s --help missing usage line: %s", tc.subcommand, combined)
			}
			if !strings.Contains(combined, tc.flag) {
				t.Fatalf("backup %s --help missing %s: %s", tc.subcommand, tc.flag, combined)
			}
		})
	}
}
