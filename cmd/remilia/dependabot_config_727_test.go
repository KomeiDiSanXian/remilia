package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// 回归 #727：.github/dependabot.yml 只能引用仓库实际存在的目录/清单，
// 保留根 gomod 与 github-actions 每周更新配置。
func TestDependabotConfigDirectoriesExist727(t *testing.T) {
	raw := readRepoFile(t, ".github", "dependabot.yml")
	var cfg struct {
		Version int `yaml:"version"`
		Updates []struct {
			PackageEcosystem string `yaml:"package-ecosystem"`
			Directory        string `yaml:"directory"`
		} `yaml:"updates"`
	}
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("parse .github/dependabot.yml: %v", err)
	}
	if cfg.Version != 2 {
		t.Fatalf("dependabot version = %d, want 2", cfg.Version)
	}
	ecosystems := map[string]bool{}
	for _, update := range cfg.Updates {
		ecosystems[update.PackageEcosystem] = true
		for _, forbidden := range []string{"dashboard", "desktop", "desktop/src-tauri"} {
			if strings.Trim(update.Directory, "/") == forbidden {
				t.Fatalf("dependabot still references missing directory %q", update.Directory)
			}
		}
		dir := filepath.Join("..", "..", filepath.FromSlash(strings.TrimPrefix(update.Directory, "/")))
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			t.Fatalf("dependabot directory %q does not exist: %v", update.Directory, err)
		}
		switch update.PackageEcosystem {
		case "gomod":
			if _, err := os.Stat(filepath.Join(dir, "go.mod")); err != nil {
				t.Fatalf("gomod manifest missing in %q: %v", update.Directory, err)
			}
		case "github-actions":
			if wf, err := os.Stat(filepath.Join(dir, ".github", "workflows")); err != nil || !wf.IsDir() {
				t.Fatalf("github-actions workflows directory missing in %q: %v", update.Directory, err)
			}
		}
	}
	if !ecosystems["gomod"] || !ecosystems["github-actions"] {
		t.Fatalf("dependabot ecosystems = %v, want gomod and github-actions", ecosystems)
	}
	if strings.Contains(raw, "/dashboard") || strings.Contains(raw, "/desktop") {
		t.Fatal(".github/dependabot.yml still references removed dashboard/desktop applications")
	}
}
