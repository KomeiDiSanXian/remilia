package harness

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// ProjectSchema 是 plugin.yaml 项目描述文件的当前 schema 版本。
const ProjectSchema = 1

// ProjectDescriptor 是 scaffold 生成的 plugin.yaml 项目描述。
type ProjectDescriptor struct {
	Schema       int          `yaml:"schema"`
	Name         string       `yaml:"name"`
	Manifest     string       `yaml:"manifest"`
	ConfigSchema string       `yaml:"config_schema"`
	Config       string       `yaml:"config"`
	Fixtures     string       `yaml:"fixtures"`
	Build        ProjectBuild `yaml:"build"`
}

// ProjectBuild 描述如何把 guest 源码构建为 .wasm（输出路径会追加到 args 末尾）。
type ProjectBuild struct {
	Command string   `yaml:"command"`
	Args    []string `yaml:"args"`
	Output  string   `yaml:"output"`
}

// Project 是已加载的外部 WASM 插件项目。
type Project struct {
	Dir          string
	Descriptor   ProjectDescriptor
	Manifest     plugin.Manifest
	ManifestPath string
	Schema       []plugin.ConfigField
	SchemaPath   string
	Config       map[string]any
	ConfigPath   string
	FixturesDir  string
	BuildOutput  string
}

// LoadProject 读取项目目录（plugin.yaml/manifest.json/config.schema.json/config.yaml）。
//
// 缺少 plugin.yaml 时按 scaffold 默认布局推断；所有相对路径必须位于项目目录内。
func LoadProject(dir string) (*Project, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("harness: project directory is required")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("harness: resolve project directory %s: %w", dir, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, fmt.Errorf("harness: project directory %s: %w", abs, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("harness: project path %s is not a directory", abs)
	}
	desc := ProjectDescriptor{Schema: ProjectSchema}
	descPath := filepath.Join(abs, "plugin.yaml")
	if data, err := os.ReadFile(descPath); err == nil {
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(true)
		if err := dec.Decode(&desc); err != nil {
			return nil, fmt.Errorf("harness: parse %s: %w", descPath, err)
		}
		if desc.Schema == 0 {
			desc.Schema = ProjectSchema
		}
		if desc.Schema != ProjectSchema {
			return nil, fmt.Errorf("harness: %s: unsupported schema %d (want %d)", descPath, desc.Schema, ProjectSchema)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("harness: read %s: %w", descPath, err)
	}
	if strings.TrimSpace(desc.Manifest) == "" {
		desc.Manifest = "manifest.json"
	}
	if strings.TrimSpace(desc.Config) == "" {
		desc.Config = "config.yaml"
	}
	if strings.TrimSpace(desc.ConfigSchema) == "" {
		if _, err := os.Stat(filepath.Join(abs, "config.schema.json")); err == nil {
			desc.ConfigSchema = "config.schema.json"
		}
	}
	if strings.TrimSpace(desc.Fixtures) == "" {
		desc.Fixtures = "fixtures"
	}
	if strings.TrimSpace(desc.Build.Command) == "" {
		if _, err := os.Stat(filepath.Join(abs, "go.mod")); err == nil {
			desc.Build = ProjectBuild{Command: "go", Args: []string{"run", ".", "-out"}, Output: "plugin.wasm"}
		}
	}
	if strings.TrimSpace(desc.Build.Output) == "" {
		desc.Build.Output = "plugin.wasm"
	}

	manifestPath, err := safeProjectPath(abs, desc.Manifest)
	if err != nil {
		return nil, fmt.Errorf("harness: manifest path: %w", err)
	}
	manifest, err := LoadManifestFile(manifestPath)
	if err != nil {
		return nil, err
	}
	if desc.Name != "" && desc.Name != manifest.Name {
		return nil, fmt.Errorf("harness: plugin.yaml name %q does not match manifest name %q", desc.Name, manifest.Name)
	}
	project := &Project{
		Dir:          abs,
		Descriptor:   desc,
		Manifest:     manifest,
		ManifestPath: manifestPath,
		ConfigPath:   filepath.Join(abs, "config.yaml"),
		FixturesDir:  filepath.Join(abs, "fixtures"),
		BuildOutput:  desc.Build.Output,
	}
	if strings.TrimSpace(desc.Config) != "" {
		configPath, err := safeProjectPath(abs, desc.Config)
		if err != nil {
			return nil, fmt.Errorf("harness: config path: %w", err)
		}
		project.ConfigPath = configPath
	}
	if desc.Fixtures != "" {
		fixturesDir, err := safeProjectPath(abs, desc.Fixtures)
		if err != nil {
			return nil, fmt.Errorf("harness: fixtures path: %w", err)
		}
		project.FixturesDir = fixturesDir
	}
	if strings.TrimSpace(desc.ConfigSchema) != "" {
		schemaPath, err := safeProjectPath(abs, desc.ConfigSchema)
		if err != nil {
			return nil, fmt.Errorf("harness: config_schema path: %w", err)
		}
		schema, err := LoadConfigSchemaFile(schemaPath)
		if err != nil {
			return nil, err
		}
		project.Schema = schema
		project.SchemaPath = schemaPath
	}
	config, err := LoadPluginConfigFile(project.ConfigPath)
	if err != nil {
		return nil, err
	}
	project.Config = config
	return project, nil
}

func safeProjectPath(root, rel string) (string, error) {
	clean := filepath.Clean(strings.TrimSpace(rel))
	if clean == "" || clean == "." {
		return "", fmt.Errorf("path %q is empty", rel)
	}
	if filepath.IsAbs(clean) {
		return "", fmt.Errorf("path %q must be relative to project directory", rel)
	}
	full := filepath.Join(root, clean)
	relBack, err := filepath.Rel(root, full)
	if err != nil || relBack == ".." || strings.HasPrefix(relBack, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes project directory", rel)
	}
	return full, nil
}

// LoadManifestFile 读取并校验外部插件 manifest JSON。
func LoadManifestFile(path string) (manifest plugin.Manifest, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return manifest, fmt.Errorf("harness: read manifest %s: %w", path, err)
	}
	if err := jsonx.Unmarshal(data, &manifest); err != nil {
		return manifest, fmt.Errorf("harness: parse manifest %s: %w", path, err)
	}
	if err := manifest.Validate(); err != nil {
		return manifest, fmt.Errorf("harness: manifest %s: %w", path, err)
	}
	if manifest.APIVersion != plugin.APIVersion {
		return manifest, fmt.Errorf("harness: manifest %s: api_version %q, want %s", path, manifest.APIVersion, plugin.APIVersion)
	}
	if manifest.Source != plugin.SourceWASM || manifest.Isolation != plugin.IsolationSandbox {
		return manifest, fmt.Errorf("harness: manifest %s: source/isolation must be wasm/sandbox", path)
	}
	return manifest, nil
}

// LoadConfigSchemaFile 读取并校验 config.schema.json（[]plugin.ConfigField）。
func LoadConfigSchemaFile(path string) ([]plugin.ConfigField, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("harness: read config schema %s: %w", path, err)
	}
	var schema []plugin.ConfigField
	if err := jsonx.Unmarshal(data, &schema); err != nil {
		return nil, fmt.Errorf("harness: parse config schema %s: %w", path, err)
	}
	if err := plugin.ValidateConfigSchema(schema); err != nil {
		return nil, fmt.Errorf("harness: config schema %s: %w", path, err)
	}
	return schema, nil
}

// LoadPluginConfigFile 读取 YAML 插件配置（plugins.<name> 的扁平 map）；文件不存在返回空 map。
func LoadPluginConfigFile(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]any{}, nil
		}
		return nil, fmt.Errorf("harness: read config %s: %w", path, err)
	}
	var raw map[string]any
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("harness: parse config %s: %w", path, err)
	}
	if raw == nil {
		raw = map[string]any{}
	}
	return raw, nil
}

// ValidateConfig 按项目 config schema 校验插件配置（返回填充默认值后的独立 map）。
func (p *Project) ValidateConfig(raw map[string]any) (map[string]any, error) {
	if p == nil {
		return nil, errors.New("harness: nil project")
	}
	if len(p.Schema) == 0 {
		if raw == nil {
			return map[string]any{}, nil
		}
		return cloneMap(raw), nil
	}
	validated, err := plugin.ValidateConfig(p.Schema, raw)
	if err != nil {
		return nil, fmt.Errorf("harness: config for plugin %q: %w", p.Manifest.Name, err)
	}
	return validated, nil
}

// Build 使用项目 build 配置构建 .wasm 到 outPath，返回构建输出。
func (p *Project) Build(ctx context.Context, outPath string) (string, error) {
	if p == nil {
		return "", errors.New("harness: nil project")
	}
	if strings.TrimSpace(p.Descriptor.Build.Command) == "" {
		return "", fmt.Errorf("harness: project %s has no build command configured (set plugin.yaml build.command or pass --artifact/--no-build)", p.Dir)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	args := append([]string(nil), p.Descriptor.Build.Args...)
	args = append(args, outPath)
	cmd := exec.CommandContext(ctx, p.Descriptor.Build.Command, args...)
	cmd.Dir = p.Dir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return output.String(), fmt.Errorf("harness: build canceled: %w", ctxErr)
		}
		text := strings.TrimSpace(output.String())
		if text != "" {
			return output.String(), fmt.Errorf("harness: build failed (%s %s): %v\n%s", p.Descriptor.Build.Command, strings.Join(args, " "), err, text)
		}
		return output.String(), fmt.Errorf("harness: build failed (%s %s): %w", p.Descriptor.Build.Command, strings.Join(args, " "), err)
	}
	info, err := os.Stat(outPath)
	if err != nil {
		return output.String(), fmt.Errorf("harness: build did not produce %s: %w", outPath, err)
	}
	if info.Size() < 8 {
		return output.String(), fmt.Errorf("harness: build output %s is too small to be a wasm module", outPath)
	}
	file, err := os.Open(outPath)
	if err != nil {
		return output.String(), fmt.Errorf("harness: open build output %s: %w", outPath, err)
	}
	defer func() { _ = file.Close() }()
	var magic [4]byte
	if _, err := file.Read(magic[:]); err != nil || !bytes.Equal(magic[:], []byte{0x00, 0x61, 0x73, 0x6d}) {
		return output.String(), fmt.Errorf("harness: build output %s is not a wasm module", outPath)
	}
	return output.String(), nil
}

// ProjectTestOptions 配置 remilia plugin test 的项目级执行。
type ProjectTestOptions struct {
	Dir          string
	FixtureDir   string
	ArtifactPath string // 显式复用已有 .wasm（跳过构建）
	NoBuild      bool   // 使用插件项目已构建的 build.output
	Filters      []string
	Concurrency  int
	TempBaseDir  string
	// Base 提供 Logging/Seed/HTTPPolicy/CallTimeout 等执行选项；Manifest/Config/
	// ArtifactPath 由项目与构建结果覆盖。
	Base Options
}

// ProjectTestReport 是项目 fixture 测试的汇总结果。
type ProjectTestReport struct {
	Project     string          `json:"project"`
	Artifact    string          `json:"artifact,omitempty"`
	BuildOutput string          `json:"build_output,omitempty"`
	Fixtures    []FixtureResult `json:"fixtures"`
	Passed      int             `json:"passed"`
	Failed      int             `json:"failed"`
}

// RunProjectTests 构建项目（或复用 artifact）、加载 fixtures 并以隔离 sandbox 执行。
//
// 临时构建目录在任何返回路径（包括构建失败/取消）都会清理。
func RunProjectTests(ctx context.Context, opts ProjectTestOptions) (report ProjectTestReport, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	project, err := LoadProject(opts.Dir)
	if err != nil {
		return report, err
	}
	report.Project = project.Manifest.Name
	baseConfig, err := project.ValidateConfig(project.Config)
	if err != nil {
		return report, err
	}
	artifact := strings.TrimSpace(opts.ArtifactPath)
	var tempDir string
	defer func() {
		if tempDir == "" {
			return
		}
		if removeErr := os.RemoveAll(tempDir); removeErr != nil {
			if err == nil {
				err = fmt.Errorf("harness: cleanup temp directory %s: %w", tempDir, removeErr)
			} else {
				err = errors.Join(err, fmt.Errorf("harness: cleanup temp directory %s: %w", tempDir, removeErr))
			}
		}
	}()
	switch {
	case artifact != "":
		if _, statErr := os.Stat(artifact); statErr != nil {
			return report, fmt.Errorf("harness: artifact %s: %w", artifact, statErr)
		}
	case opts.NoBuild:
		artifact = filepath.Join(project.Dir, project.BuildOutput)
		if _, statErr := os.Stat(artifact); statErr != nil {
			return report, fmt.Errorf("harness: --no-build artifact %s: %w (build the project first)", artifact, statErr)
		}
	default:
		tempDir, err = os.MkdirTemp(opts.TempBaseDir, "remilia-plugin-test-*")
		if err != nil {
			return report, fmt.Errorf("harness: create temp build directory: %w", err)
		}
		artifact = filepath.Join(tempDir, "plugin.wasm")
		output, buildErr := project.Build(ctx, artifact)
		if buildErr != nil {
			return report, buildErr
		}
		report.BuildOutput = strings.TrimSpace(output)
	}
	report.Artifact = artifact
	fixtureDir := strings.TrimSpace(opts.FixtureDir)
	if fixtureDir == "" {
		fixtureDir = project.FixturesDir
	}
	fixtures, err := LoadFixtures(fixtureDir)
	if err != nil {
		return report, err
	}
	if len(fixtures) == 0 {
		return report, fmt.Errorf("harness: no fixtures found in %s", fixtureDir)
	}
	fixtures = FilterFixtures(fixtures, opts.Filters)
	if len(fixtures) == 0 {
		return report, fmt.Errorf("harness: no fixtures matched filters %s", strings.Join(opts.Filters, ", "))
	}
	base := opts.Base
	base.Manifest = project.Manifest
	base.ConfigSchema = project.Schema
	base.Config = baseConfig
	base.ArtifactPath = artifact
	if base.Logger == nil {
		base.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	results := RunFixtures(ctx, base, fixtures, opts.Concurrency)
	report.Fixtures = results
	for _, result := range results {
		if result.Passed {
			report.Passed++
		} else {
			report.Failed++
		}
	}
	return report, nil
}
