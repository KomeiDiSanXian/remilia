package nativedev

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

const runnerModulePath = "remilia.dev/nativerunner"

type goModEditJSON struct {
	Module struct {
		Path string `json:"Path"`
	} `json:"Module"`
	Go      string `json:"Go"`
	Require []struct {
		Path     string `json:"Path"`
		Version  string `json:"Version"`
		Indirect bool   `json:"Indirect"`
	} `json:"Require"`
	Replace []struct {
		Old struct {
			Path    string `json:"Path"`
			Version string `json:"Version"`
		} `json:"Old"`
		New struct {
			Path    string `json:"Path"`
			Version string `json:"Version"`
		} `json:"New"`
	} `json:"Replace"`
}

func writeRunnerModule(dir, pluginDir, pluginModule, pluginName string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("nativedev: create runner directory: %w", err)
	}
	modFile, err := readPluginGoMod(pluginDir)
	if err != nil {
		return err
	}
	goVersion := strings.TrimSpace(modFile.Go)
	if goVersion == "" {
		goVersion = "1.27"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "module %s\n\ngo %s\n\n", runnerModulePath, goVersion)
	requires := make(map[string]string, len(modFile.Require)+1)
	for _, req := range modFile.Require {
		if strings.TrimSpace(req.Path) == "" || strings.TrimSpace(req.Version) == "" {
			continue
		}
		requires[req.Path] = req.Version
	}
	requires[pluginModule] = "v0.0.0"
	paths := make([]string, 0, len(requires))
	for path := range requires {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	b.WriteString("require (\n")
	for _, path := range paths {
		fmt.Fprintf(&b, "\t%s %s\n", quoteGoModToken(path), requires[path])
	}
	b.WriteString(")\n\n")
	b.WriteString("replace (\n")
	fmt.Fprintf(&b, "\t%s => %s\n", quoteGoModToken(pluginModule), quoteGoModToken(pluginDir))
	for _, rep := range modFile.Replace {
		if strings.TrimSpace(rep.Old.Path) == "" || strings.TrimSpace(rep.New.Path) == "" {
			continue
		}
		if rep.Old.Path == pluginModule || (rep.Old.Path == pluginModule && rep.Old.Version == "") {
			continue
		}
		old := quoteGoModToken(rep.Old.Path)
		if rep.Old.Version != "" {
			old += " " + rep.Old.Version
		}
		newPath := rep.New.Path
		if rep.New.Version == "" && !filepath.IsAbs(newPath) {
			newPath = filepath.Join(pluginDir, newPath)
		}
		newToken := quoteGoModToken(newPath)
		if rep.New.Version != "" {
			newToken += " " + rep.New.Version
		}
		fmt.Fprintf(&b, "\t%s => %s\n", old, newToken)
	}
	b.WriteString(")\n")
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(b.String()), 0o644); err != nil {
		return fmt.Errorf("nativedev: write runner go.mod: %w", err)
	}
	if sum, err := os.ReadFile(filepath.Join(pluginDir, "go.sum")); err == nil {
		if err := os.WriteFile(filepath.Join(dir, "go.sum"), sum, 0o644); err != nil {
			return fmt.Errorf("nativedev: write runner go.sum: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("nativedev: read plugin go.sum: %w", err)
	}
	mainSource := fmt.Sprintf(`package main

import (
	target %s
	"github.com/KomeiDiSanXian/remilia/v2/plugin/nativedev"
)

func main() {
	nativedev.RunMain(target.New, %s)
}
`, strconv.Quote(pluginModule), strconv.Quote(pluginName))
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(mainSource), 0o644); err != nil {
		return fmt.Errorf("nativedev: write runner main.go: %w", err)
	}
	return nil
}

func readPluginGoMod(pluginDir string) (goModEditJSON, error) {
	var parsed goModEditJSON
	cmd := exec.Command("go", "mod", "edit", "-json")
	cmd.Dir = pluginDir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	var output, stderr bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		text := strings.TrimSpace(stderr.String())
		if text != "" {
			return parsed, fmt.Errorf("nativedev: read plugin go.mod: %v\n%s", err, text)
		}
		return parsed, fmt.Errorf("nativedev: read plugin go.mod: %w", err)
	}
	if err := jsonx.Unmarshal(output.Bytes(), &parsed); err != nil {
		return parsed, fmt.Errorf("nativedev: parse plugin go.mod JSON: %w", err)
	}
	return parsed, nil
}

func quoteGoModToken(value string) string {
	if value == "" {
		return `""`
	}
	if strings.ContainsAny(value, " \t\r\n\"") {
		return strconv.Quote(value)
	}
	return value
}

func buildRunner(ctx context.Context, moduleDir, outPath string, buildFunc func(context.Context, string, string) (string, error)) (string, error) {
	if buildFunc != nil {
		return buildFunc(ctx, moduleDir, outPath)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, "go", "build", "-o", outPath, ".")
	cmd.Dir = moduleDir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return output.String(), fmt.Errorf("nativedev: runner build canceled: %w", ctxErr)
		}
		text := strings.TrimSpace(output.String())
		if text != "" {
			return output.String(), fmt.Errorf("nativedev: runner build failed: %v\n%s", err, text)
		}
		return output.String(), fmt.Errorf("nativedev: runner build failed: %w", err)
	}
	if info, err := os.Stat(outPath); err != nil || info.IsDir() || info.Size() == 0 {
		if err == nil {
			err = errors.New("build output is empty")
		}
		return output.String(), fmt.Errorf("nativedev: runner build did not produce %s: %w", outPath, err)
	}
	return output.String(), nil
}

func runnerBinaryName(seq int) string {
	name := fmt.Sprintf("runner-%d", seq)
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return name
}
