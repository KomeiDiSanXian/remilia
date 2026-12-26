package archtest

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// 回归 #751：docs/v2/api-stability.md 的包清单必须覆盖当前所有生产顶层包组；
// 新增顶层包未归类时测试失败。
func TestAPIDocCoversTopLevelPackages751(t *testing.T) {
	docPath := filepath.Join(repoRoot(t), "docs", "v2", "api-stability.md")
	raw, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatalf("read %s: %v", docPath, err)
	}
	doc := string(raw)

	out := goList(t, "-f", "{{.ImportPath}}", "./...")
	groups := map[string]bool{}
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		rel := strings.TrimPrefix(line, modulePath)
		rel = strings.TrimPrefix(rel, "/")
		if rel == "" {
			continue
		}
		group, _, _ := strings.Cut(rel, "/")
		groups[group] = true
	}
	if len(groups) == 0 {
		t.Fatal("go list returned no package groups")
	}
	rowLevels := map[string]string{}
	rowRe := regexp.MustCompile("(?m)^\\|\\s*`([a-z0-9_-]+)`\\s*\\|\\s*([^|]+?)\\s*\\|")
	for _, match := range rowRe.FindAllStringSubmatch(doc, -1) {
		rowLevels[match[1]] = strings.TrimSpace(match[2])
	}
	allowed := map[string]bool{
		"Public API":       true,
		"Extension API":    true,
		"Experimental API": true,
		"Internal API":     true,
	}
	var missing []string
	for group := range groups {
		level, ok := rowLevels[group]
		if !ok {
			missing = append(missing, group)
			continue
		}
		if !allowed[level] {
			t.Errorf("package group %q has invalid stability level %q", group, level)
		}
	}
	slices.Sort(missing)
	if len(missing) > 0 {
		t.Fatalf("docs/v2/api-stability.md missing top-level package groups: %v", missing)
	}
	var stale []string
	for group := range rowLevels {
		if !groups[group] {
			stale = append(stale, group)
		}
	}
	slices.Sort(stale)
	if len(stale) > 0 {
		t.Fatalf("docs/v2/api-stability.md lists unknown package groups: %v", stale)
	}
}
