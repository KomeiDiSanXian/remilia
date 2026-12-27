// Package scaffold 生成外部 WASM 插件项目骨架（#425）。
//
// 生成的项目只依赖官方 guest SDK（plugin/wasm/sdk），可在无 TinyGo/Rust/
// wat2wasm 的纯 Go 环境下离线构建出真实 WASM 模块；同时包含 manifest、
// ConfigSchema、fixtures、README 以及 lockfile/sign/verify 工作流说明。
package scaffold

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	core "github.com/KomeiDiSanXian/remilia/v2/plugin/core"
)

const (
	// ProjectSchema 是生成项目 plugin.yaml 的 schema 版本。
	ProjectSchema = 1
	// SDKModuleVersion 是生成项目 go.mod 中声明的 framework 版本（须与仓库根 version.json.framework 一致）。
	SDKModuleVersion = "v2.0.0"
	// DefaultVersion 是生成 manifest 的默认版本。
	DefaultVersion = "1.0.0"
	// DefaultScope 是生成 manifest 的默认作用域。
	DefaultScope = string(core.ScopeAccount)
	// TypeWASM 是 WASM SDK 插件项目类型（默认）。
	TypeWASM = "wasm"
	// TypeNative 是独立 Go module 的原生插件项目类型。
	TypeNative = "native"
)

// Options 控制 remilia plugin new 生成内容。
type Options struct {
	Name         string
	Version      string
	Scope        string
	Capabilities []string
	// Type 是项目类型：""/"wasm" 生成 WASM SDK 项目，"native" 生成原生 Go 插件项目。
	Type string
	// SDKPath 非空时在 go.mod 写入本地 replace（离线构建/测试使用）。
	SDKPath string
	// Force 允许覆盖已存在的非空目录中的同名生成文件。
	Force bool
}

// Result 是生成结果摘要。
type Result struct {
	Dir   string
	Name  string
	Files []string
}

// NormalizeOptions 校验并归一化生成选项。
func NormalizeOptions(opts Options) (Options, error) {
	name := strings.TrimSpace(opts.Name)
	if name == "" {
		return Options{}, errors.New("scaffold: plugin name is required")
	}
	if err := core.ValidatePluginName(name); err != nil {
		if strings.Contains(err.Error(), "reserved") {
			return Options{}, fmt.Errorf("scaffold: plugin name %q is reserved: %w", name, err)
		}
		return Options{}, fmt.Errorf("scaffold: invalid plugin name %q (want 1-%d chars: letter/digit first, then letters/digits/_/./-, no \"..\"): %w", opts.Name, core.MaxPluginNameLength, err)
	}
	version := strings.TrimSpace(opts.Version)
	if version == "" {
		version = DefaultVersion
	}
	if strings.HasPrefix(version, "v") || strings.ContainsAny(version, " \t\r\n") {
		return Options{}, fmt.Errorf("scaffold: invalid version %q (use semver like 1.0.0)", version)
	}
	scope := strings.TrimSpace(opts.Scope)
	if scope == "" {
		scope = DefaultScope
	}
	switch core.Scope(scope) {
	case core.ScopeAccount, core.ScopeNode, core.ScopeCluster:
	default:
		return Options{}, fmt.Errorf("scaffold: invalid scope %q (account|node|cluster)", opts.Scope)
	}
	projectType := strings.ToLower(strings.TrimSpace(opts.Type))
	if projectType == "" {
		projectType = TypeWASM
	}
	switch projectType {
	case TypeWASM, TypeNative:
	default:
		return Options{}, fmt.Errorf("scaffold: invalid type %q (want wasm|native)", opts.Type)
	}
	caps := opts.Capabilities
	if len(caps) == 0 {
		caps = []string{string(core.CapabilityConfig), string(core.CapabilityState)}
	}
	parsed, err := core.ParseCapabilities(caps)
	if err != nil {
		return Options{}, fmt.Errorf("scaffold: %w", err)
	}
	normalizedCaps := make([]string, len(parsed))
	for i, capability := range parsed {
		normalizedCaps[i] = string(capability)
	}
	sdkPath := strings.TrimSpace(opts.SDKPath)
	if sdkPath != "" {
		abs, err := filepath.Abs(sdkPath)
		if err != nil {
			return Options{}, fmt.Errorf("scaffold: resolve sdk path: %w", err)
		}
		info, err := os.Stat(abs)
		if err != nil {
			return Options{}, fmt.Errorf("scaffold: sdk path %s: %w", abs, err)
		}
		if !info.IsDir() {
			return Options{}, fmt.Errorf("scaffold: sdk path %s is not a directory", abs)
		}
		sdkPath = filepath.ToSlash(abs)
	}
	return Options{
		Name:         name,
		Version:      version,
		Scope:        scope,
		Capabilities: normalizedCaps,
		Type:         projectType,
		SDKPath:      sdkPath,
		Force:        opts.Force,
	}, nil
}

// Manifest 返回生成的插件 Manifest。
func Manifest(opts Options) core.Manifest {
	caps := make([]core.Capability, 0, len(opts.Capabilities))
	for _, capability := range opts.Capabilities {
		caps = append(caps, core.Capability(capability))
	}
	var manifest core.Manifest
	manifest.APIVersion = "v2"
	manifest.Name = opts.Name
	manifest.Version = opts.Version
	manifest.Scope = core.Scope(opts.Scope)
	if strings.TrimSpace(opts.Type) == TypeNative {
		manifest.Source = core.SourceNative
		manifest.Isolation = core.IsolationInProc
	} else {
		manifest.Source = core.SourceWASM
		manifest.Isolation = core.IsolationSandbox
	}
	manifest.Capabilities = caps
	return manifest
}

// SchemaFields 返回示例 ConfigSchema，演示 enum/pattern/min/max/secret/file_path
// 与 required_if 条件必填（#425）。
func SchemaFields(name string) []core.ConfigField {
	return []core.ConfigField{
		{
			Key:         "greeting",
			Type:        core.ConfigTypeString,
			Default:     "hello",
			Min:         new(float64(1)),
			Max:         new(float64(64)),
			Description: "回复前缀（1..64 字符）",
		},
		{
			Key:         "mode",
			Type:        core.ConfigTypeString,
			Default:     "echo",
			Enum:        []string{"echo", "quiet", "fallback"},
			Description: "运行模式",
		},
		{
			Key:         "max_reply_chars",
			Type:        core.ConfigTypeInt,
			Default:     64,
			Min:         new(float64(1)),
			Max:         new(float64(1000)),
			Description: "单条回复最大字符数",
		},
		{
			Key:         "state_namespace",
			Type:        core.ConfigTypeString,
			Default:     name,
			Pattern:     `^[a-z][a-z0-9_-]{0,63}$`,
			Description: "本地状态 namespace",
		},
		{
			Key:         "tags",
			Type:        core.ConfigTypeStringList,
			Default:     []string{"demo"},
			Min:         new(float64(0)),
			Max:         new(float64(8)),
			Description: "示例字符串列表（0..8 项）",
		},
		{
			Key:         "fallback_chat",
			Type:        core.ConfigTypeString,
			RequiredIf:  &core.ConfigCondition{Key: "mode", Op: "equals", Value: "fallback"},
			Pattern:     `^[A-Za-z0-9_.:-]+$`,
			Description: "mode=fallback 时必填的备用会话 ID",
		},
		{
			Key:         "api_token",
			Type:        core.ConfigTypeSecret,
			Secret:      true,
			Description: "可选敏感 token（错误/日志中脱敏）",
		},
		{
			Key:         "data_file",
			Type:        core.ConfigTypeFilePath,
			Description: "可选数据文件路径",
		},
	}
}

// Generate 在 dir 生成完整插件项目；重复调用需要 Force，且生成内容确定一致。
func Generate(dir string, opts Options) (Result, error) {
	opts, err := NormalizeOptions(opts)
	if err != nil {
		return Result{}, err
	}
	if strings.TrimSpace(dir) == "" {
		dir = opts.Name
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return Result{}, fmt.Errorf("scaffold: resolve output directory: %w", err)
	}
	if info, statErr := os.Stat(abs); statErr == nil {
		if !info.IsDir() {
			return Result{}, fmt.Errorf("scaffold: output path %s exists and is not a directory", abs)
		}
		entries, readErr := os.ReadDir(abs)
		if readErr != nil {
			return Result{}, fmt.Errorf("scaffold: read output directory %s: %w", abs, readErr)
		}
		if len(entries) > 0 && !opts.Force {
			return Result{}, fmt.Errorf("scaffold: directory %s is not empty (use --force to overwrite generated files without touching other files)", abs)
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return Result{}, fmt.Errorf("scaffold: stat output directory %s: %w", abs, statErr)
	}
	var files map[string]string
	if opts.Type == TypeNative {
		files, err = renderNativeFiles(opts)
	} else {
		files, err = renderFiles(opts)
	}
	if err != nil {
		return Result{}, err
	}
	paths := make([]string, 0, len(files))
	for rel := range files {
		paths = append(paths, rel)
	}
	sort.Strings(paths)
	result := Result{Dir: abs, Name: opts.Name}
	for _, rel := range paths {
		full := filepath.Join(abs, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return Result{}, fmt.Errorf("scaffold: create %s: %w", filepath.Dir(full), err)
		}
		if err := os.WriteFile(full, []byte(files[rel]), 0o644); err != nil {
			return Result{}, fmt.Errorf("scaffold: write %s: %w", full, err)
		}
		result.Files = append(result.Files, rel)
	}
	return result, nil
}

func renderFiles(opts Options) (map[string]string, error) {
	name := opts.Name
	manifest := Manifest(opts)
	manifestJSON, err := jsonx.MarshalIndent(manifest)
	if err != nil {
		return nil, fmt.Errorf("scaffold: encode manifest: %w", err)
	}
	schema := SchemaFields(name)
	schemaJSON, err := jsonx.MarshalIndent(schema)
	if err != nil {
		return nil, fmt.Errorf("scaffold: encode config schema: %w", err)
	}
	replace := ""
	if opts.SDKPath != "" {
		replace = fmt.Sprintf("\nreplace github.com/KomeiDiSanXian/remilia/v2 => %s\n", opts.SDKPath)
	}
	goMod := fmt.Sprintf(`module example.com/%s

go 1.27

require github.com/KomeiDiSanXian/remilia/v2 %s
%s`, name, SDKModuleVersion, replace)

	defaultConfig := map[string]any{
		"greeting":        "hello",
		"mode":            "echo",
		"max_reply_chars": 64,
		"state_namespace": name,
		"tags":            []string{"demo"},
	}
	configYAML, err := yaml.Marshal(defaultConfig)
	if err != nil {
		return nil, fmt.Errorf("scaffold: encode config: %w", err)
	}
	remiliaYAML, err := renderRemiliaConfig(opts, schema, defaultConfig)
	if err != nil {
		return nil, err
	}
	files := map[string]string{
		"go.mod":             goMod,
		"manifest.json":      string(manifestJSON) + "\n",
		"config.schema.json": string(schemaJSON) + "\n",
		"config.yaml":        string(configYAML),
		"plugin.yaml":        renderPluginDescriptor(opts),
		"plugin.go":          renderPluginSource(opts),
		"main.go":            renderMainSource(opts),
		"plugin_test.go":     renderPluginTest(opts),
		"remilia.yaml":       remiliaYAML,
		"README.md":          renderReadme(opts),
		".gitignore":         "plugin.wasm\nkeys/\ndist/\n",
	}
	pingFixture, err := renderPingFixture(opts)
	if err != nil {
		return nil, err
	}
	deniedFixture, err := renderDeniedFixture(opts)
	if err != nil {
		return nil, err
	}
	files["fixtures/ping_emits_pong.json"] = pingFixture
	files["fixtures/state_denied.json"] = deniedFixture
	return files, nil
}

func renderPluginDescriptor(opts Options) string {
	return fmt.Sprintf(`schema: %d
name: %s
manifest: manifest.json
config_schema: config.schema.json
config: config.yaml
fixtures: fixtures
build:
  command: go
  args: ["run", ".", "-out"]
  output: plugin.wasm
`, ProjectSchema, opts.Name)
}

func renderPluginSource(opts Options) string {
	return fmt.Sprintf(`package main

import "github.com/KomeiDiSanXian/remilia/v2/plugin/wasm/sdk"

// guestModule 声明 guest 的行为：handle 时先读取经过 ConfigSchema 校验的配置，
// 再向账号/插件隔离的 state 写入 last_event=ping，最后返回一条 send 文本效果。
// 能力未授予时宿主会返回 capability_denied，fixture 可通过覆盖 capabilities 验证。
func guestModule() sdk.Module {
	return sdk.Module{
		Name: %q,
		HostCalls: []sdk.HostCall{
			sdk.ConfigCall(),
			sdk.StatePut(%q, "last_event", "ping"),
		},
		Effects: []sdk.Effect{
			sdk.TextEffect("pong"),
		},
	}
}
`, opts.Name, opts.Name)
}

func renderMainSource(opts Options) string {
	return fmt.Sprintf(`package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm/sdk"
)

func main() {
	out := flag.String("out", "plugin.wasm", "output path for the built WASM guest module")
	flag.Parse()
	if err := sdk.WriteModule(*out, guestModule()); err != nil {
		fmt.Fprintln(os.Stderr, "build %s:", err)
		os.Exit(1)
	}
	fmt.Printf("built %%s (plugin %s)\n", *out)
}
`, opts.Name, opts.Name)
}

func renderPluginTest(opts Options) string {
	const template = `package main

import (
	"bytes"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm/sdk"
)

const wantPluginName = "{{NAME}}"

func TestGuestModuleDeclaresConfigAndStateCalls(t *testing.T) {
	mod := guestModule()
	if mod.Name != wantPluginName {
		t.Fatalf("module name = %q, want %q", mod.Name, wantPluginName)
	}
	if len(mod.HostCalls) != 2 {
		t.Fatalf("host calls = %d, want 2 (config, state)", len(mod.HostCalls))
	}
	if mod.HostCalls[0].Function != sdk.FunctionConfig {
		t.Fatalf("first host call = %q, want host_config", mod.HostCalls[0].Function)
	}
	if mod.HostCalls[1].Function != sdk.FunctionState {
		t.Fatalf("second host call = %q, want host_state", mod.HostCalls[1].Function)
	}
	if len(mod.Effects) != 1 || mod.Effects[0].Action != sdk.SendAction {
		t.Fatalf("effects = %+v, want a single send effect", mod.Effects)
	}
	if len(mod.Effects[0].Message.Segments) != 1 || mod.Effects[0].Message.Segments[0].Type != "text" {
		t.Fatalf("segments = %+v, want one text segment", mod.Effects[0].Message.Segments)
	}
}

func TestBuildModuleProducesDeterministicWasm(t *testing.T) {
	first, err := sdk.BuildModule(guestModule())
	if err != nil {
		t.Fatalf("BuildModule: %v", err)
	}
	second, err := sdk.BuildModule(guestModule())
	if err != nil {
		t.Fatalf("BuildModule second: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("BuildModule output is not deterministic")
	}
	if len(first) < 8 || first[0] != 0x00 || first[1] != 0x61 || first[2] != 0x73 || first[3] != 0x6d {
		t.Fatalf("module is not a wasm binary: % x", first)
	}
}
`
	return strings.ReplaceAll(template, "{{NAME}}", opts.Name)
}
func renderRemiliaConfig(opts Options, schema []core.ConfigField, defaults map[string]any) (string, error) {
	var builder strings.Builder
	builder.WriteString("version: 1\n")
	builder.WriteString("node:\n  id: dev\n")
	builder.WriteString("logging:\n  level: info\n  format: text\n")
	builder.WriteString("accounts:\n")
	builder.WriteString("  - tenant: default\n")
	builder.WriteString("    platform: onebot\n")
	builder.WriteString("    account: \"10001\"\n")
	builder.WriteString("    onebot:\n      mode: reverse\n      listen: \"127.0.0.1:18080\"\n")
	builder.WriteString("    spool_dir: data/dev/spool\n    outbox_dir: data/dev/outbox\n    state_dir: data/dev/state\n")
	builder.WriteString("plugins:\n")
	configYAML, err := yaml.Marshal(defaults)
	if err != nil {
		return "", fmt.Errorf("scaffold: encode remilia config: %w", err)
	}
	for line := range strings.SplitSeq(strings.TrimRight(string(configYAML), "\n"), "\n") {
		builder.WriteString("  ")
		builder.WriteString(strings.TrimPrefix(line, ""))
		builder.WriteByte('\n')
	}
	builder.WriteString("  # ==== 签名后启用的信任策略（#239/#425）====\n")
	builder.WriteString("  # 生成密钥后把 public_key 替换为 keygen 输出的 public_key 并取消注释：\n")
	builder.WriteString("  # trust:\n")
	builder.WriteString("  #   keys:\n")
	builder.WriteString("  #     - id: dev\n")
	builder.WriteString("  #       public_key: \"REPLACE_WITH_BASE64_ED25519_PUBLIC_KEY\"\n")
	builder.WriteString("  #   revoked: []\n")
	builder.WriteString("  #   lockfile: plugin.lock\n")
	builder.WriteString("  #   require_signature: true\n")
	builder.WriteString("external_plugins:\n")
	builder.WriteString(fmt.Sprintf("  - name: %s\n", opts.Name))
	builder.WriteString("    path: ./plugin.wasm\n")
	builder.WriteString(fmt.Sprintf("    version: %s\n", opts.Version))
	builder.WriteString(fmt.Sprintf("    scope: %s\n", opts.Scope))
	builder.WriteString("    events: [group_message, private_message]\n")
	builder.WriteString("    capabilities: [" + strings.Join(opts.Capabilities, ", ") + "]\n")
	builder.WriteString("    config_schema:\n")
	schemaYAML, err := yaml.Marshal(schema)
	if err != nil {
		return "", fmt.Errorf("scaffold: encode config schema yaml: %w", err)
	}
	for line := range strings.SplitSeq(strings.TrimRight(string(schemaYAML), "\n"), "\n") {
		builder.WriteString("      ")
		builder.WriteString(line)
		builder.WriteByte('\n')
	}
	return builder.String(), nil
}

func fixtureExpectationMapCall() map[string]any {
	return map[string]any{
		"function": "host_config",
		"ok":       true,
		"response": map[string]any{
			"ok": true,
			"result": map[string]any{
				"greeting": "hello",
				"mode":     "echo",
			},
		},
	}
}

func renderPingFixture(opts Options) (string, error) {
	fixture := map[string]any{
		"schema": 1,
		"name":   "ping emits pong and mutates scoped state",
		"config": map[string]any{"greeting": "hello", "mode": "echo"},
		"event": map[string]any{
			"kind":      "group_message",
			"text":      "ping",
			"chat_id":   "20002",
			"sender_id": "30003",
		},
		"expect": map[string]any{
			"effects": []any{
				map[string]any{
					"action": "send",
					"message": map[string]any{
						"segments": []any{map[string]any{"type": "text", "text": "pong"}},
					},
				},
			},
			"host_calls": []any{
				fixtureExpectationMapCall(),
				map[string]any{
					"function": "host_state",
					"ok":       true,
					"request": map[string]any{
						"op":        "put",
						"namespace": opts.Name,
						"key":       "last_event",
						"value":     "ping",
					},
					"response": map[string]any{
						"ok":     true,
						"result": map[string]any{"stored": true},
					},
				},
			},
			"capability_denials": []any{},
			"state": []any{
				map[string]any{"namespace": opts.Name, "key": "last_event", "value": "ping"},
			},
		},
	}
	data, err := jsonx.MarshalIndent(fixture)
	if err != nil {
		return "", fmt.Errorf("scaffold: encode ping fixture: %w", err)
	}
	return string(data) + "\n", nil
}

func renderDeniedFixture(opts Options) (string, error) {
	fixture := map[string]any{
		"schema":       1,
		"name":         "state capability denial is surfaced",
		"capabilities": []string{string(core.CapabilityConfig)},
		"event": map[string]any{
			"kind":      "private_message",
			"text":      "ping",
			"chat_id":   "20003",
			"sender_id": "30004",
		},
		"expect": map[string]any{
			"effects": []any{
				map[string]any{
					"action": "send",
					"message": map[string]any{
						"segments": []any{map[string]any{"type": "text", "text": "pong"}},
					},
				},
			},
			"host_calls": []any{
				fixtureExpectationMapCall(),
				map[string]any{
					"function":   "host_state",
					"capability": "state",
					"ok":         false,
					"status":     2,
					"error_code": "capability_denied",
				},
			},
			"capability_denials": []any{
				map[string]any{"capability": "state", "function": "host_state"},
			},
			"state": []any{},
		},
	}
	data, err := jsonx.MarshalIndent(fixture)
	if err != nil {
		return "", fmt.Errorf("scaffold: encode denied fixture: %w", err)
	}
	return string(data) + "\n", nil
}

func renderReadme(opts Options) string {
	caps := slices.Clone(opts.Capabilities)
	var schemaLines []string
	for _, field := range SchemaFields(opts.Name) {
		schemaLines = append(schemaLines, fmt.Sprintf("- `%s` (%s): %s", field.Key, field.Type, field.Description))
	}
	const template = "# {{NAME}} — Remilia v2 WASM 插件\n\n" +
		"由 {{BT}}remilia plugin new{{BT}} 生成的官方 WASM 插件骨架（#425）。项目只依赖 Remilia Go guest SDK，\n" +
		"使用纯 Go 工具链即可生成真实 {{BT}}.wasm{{BT}} 模块，无需 TinyGo/Rust/wat2wasm，也不访问网络。\n\n" +
		"## 目录结构\n\n" +
		"| 文件 | 说明 |\n|---|---|\n" +
		"| {{BT}}manifest.json{{BT}} | 插件 Manifest（v2 / wasm / sandbox / capabilities: {{CAPS}}） |\n" +
		"| {{BT}}config.schema.json{{BT}} | plugins.{{NAME}} 的 ConfigSchema（enum/pattern/min/max/secret/file_path/required_if 示例） |\n" +
		"| {{BT}}config.yaml{{BT}} | 本地 dev/test 使用的插件配置 |\n" +
		"| {{BT}}plugin.go{{BT}} | guest 程序声明（SDK HostCalls + Effects）；修改后 dev 自动重建热重载 |\n" +
		"| {{BT}}main.go{{BT}} | 构建器：{{BT}}go run . -out plugin.wasm{{BT}} |\n" +
		"| {{BT}}plugin_test.go{{BT}} | 项目单元测试（模块声明与确定性 WASM 输出） |\n" +
		"| {{BT}}fixtures/*.json{{BT}} | 契约测试 fixture（效果、宿主调用、能力拒绝、状态变更） |\n" +
		"| {{BT}}plugin.yaml{{BT}} | 项目元数据（构建命令、fixture 目录） |\n" +
		"| {{BT}}remilia.yaml{{BT}} | 分发版宿主配置模板（含 external_plugins 与 plugins.{{NAME}}） |\n\n" +
		"## 快速开始\n\n" +
		"{{BT}}{{BT}}{{BT}}bash\n" +
		"# 1. 构建真实 WASM 模块（离线、纯 Go）\n" +
		"go run . -out plugin.wasm\n" +
		"go test ./...\n\n" +
		"# 2. 运行 fixture 契约测试（真实 wasm 沙箱 + 确定性 harness）\n" +
		"remilia plugin test --dir .\n" +
		"remilia plugin test --dir . --json\n\n" +
		"# 3. 本地热重载开发（重建/配置变化自动生效；mock 平台；无真实网络）\n" +
		"remilia plugin dev --dir .\n" +
		"# 可选：处理一条事件后退出\n" +
		"remilia plugin dev --dir . --event '{\"kind\":\"group_message\",\"text\":\"ping\"}'\n\n" +
		"# 4. 查看 manifest/配置 schema/fixtures 摘要\n" +
		"remilia plugin inspect --dir .\n" +
		"{{BT}}{{BT}}{{BT}}\n\n" +
		"## ConfigSchema 示例\n\n" +
		"{{SCHEMA}}\n\n" +
		"无效配置会被 {{BT}}remilia --check{{BT}}、{{BT}}plugin dev{{BT}} 与 {{BT}}plugin test{{BT}} 拒绝并给出字段路径；\n" +
		"{{BT}}secret{{BT}} 字段值不会出现在校验错误或日志中。\n\n" +
		"## 确定性测试 harness\n\n" +
		"- 虚拟时钟默认从 {{BT}}2026-01-01T00:00:00Z{{BT}} 开始，fixture 可用 {{BT}}clock.start{{BT}}/{{BT}}clock.advance_ms{{BT}} 控制；\n" +
		"- 事件 ID/NativeID 使用种子化 ID 生成器；fixture 未填 {{BT}}native_id{{BT}} 时固定为 {{BT}}msg-1{{BT}}；\n" +
		"- 状态通过账号+插件前缀隔离（{{BT}}wasm/<account>/<plugin>/<namespace>{{BT}}），fixture 的 {{BT}}state{{BT}} 断言使用 guest 可见 namespace；\n" +
		"- 默认 HTTP 客户端拒绝所有出站请求（{{BT}}ErrNetworkDisabled{{BT}}）；不会访问真实平台/用户数据；\n" +
		"- fixture {{BT}}expect{{BT}} 可断言 {{BT}}effects{{BT}}、{{BT}}host_calls{{BT}}、{{BT}}capability_denials{{BT}}、{{BT}}state{{BT}} 与 {{BT}}error_contains{{BT}}，\n" +
		"  失败时返回非零退出码与带路径的 diff。\n\n" +
		"## 签名 / lockfile / 校验工作流\n\n" +
		"在 Remilia 仓库根目录（或已安装 {{BT}}plugin-sign{{BT}}/{{BT}}pluginlint{{BT}} 的环境）执行：\n\n" +
		"{{BT}}{{BT}}{{BT}}bash\n" +
		"# 仅 lint（不需要签名）\n" +
		"go run ./tools/pluginlint <项目目录>\n\n" +
		"# 1. 生成开发签名密钥（私钥不要提交；keys/ 已在 .gitignore 中；已存在时默认拒绝覆盖，轮换需显式加 -force）\n" +
		"go run ./cmd/plugin-sign keygen -out keys/dev.json -id dev\n\n" +
		"# 2. 把 keys/dev.json 的 public_key 填入 remilia.yaml 的 plugins.trust.keys，\n" +
		"#    取消 plugins.trust 注释，并按需修改 lockfile 路径\n\n" +
		"# 3. 签名 manifest 与 .wasm，生成/更新 plugin.lock\n" +
		"go run ./cmd/plugin-sign sign -key keys/dev.json \\\n" +
		"  -manifest manifest.json -artifact plugin.wasm -lockfile plugin.lock\n\n" +
		"# 4. 离线校验签名、manifest 哈希与 artifact 哈希\n" +
		"go run ./cmd/plugin-sign verify -key keys/dev.json \\\n" +
		"  -manifest manifest.json -artifact plugin.wasm -lockfile plugin.lock\n\n" +
		"# 5. pluginlint 校验 manifest.json/fixture 目录与 lockfile/签名\n" +
		"go run ./tools/pluginlint -lockfile plugin.lock -trust-config remilia.yaml <项目目录>\n\n" +
		"# 6. 分发版配置预检（在项目目录执行，使相对路径 ./plugin.wasm / plugin.lock 生效）\n" +
		"remilia --config remilia.yaml --check\n" +
		"{{BT}}{{BT}}{{BT}}\n\n" +
		"启用 {{BT}}plugins.trust{{BT}} 后，宿主在编译/实例化前校验签名与哈希；修改 {{BT}}manifest.json{{BT}}\n" +
		"（含 capabilities）或 {{BT}}plugin.wasm{{BT}} 后必须重新执行 {{BT}}plugin-sign sign{{BT}}。\n\n" +
		"## 加载与事件调用\n\n" +
		"分发版通过 {{BT}}external_plugins{{BT}} 加载本项目（见 {{BT}}remilia.yaml{{BT}}）；Go 嵌入示例见\n" +
		"{{BT}}docs/06-plugins/wasm-plugin-development.md{{BT}}。fixture 覆盖：\n\n" +
		"- {{BT}}fixtures/ping_emits_pong.json{{BT}}：配置读取、state 写入、pong 效果与最终状态断言；\n" +
		"- {{BT}}fixtures/state_denied.json{{BT}}：覆盖 capabilities 去掉 {{BT}}state{{BT}}，断言 typed\n" +
		"  {{BT}}capability_denied{{BT}}、宿主调用记录、无状态变更。\n"
	replacer := strings.NewReplacer(
		"{{NAME}}", opts.Name,
		"{{CAPS}}", strings.Join(caps, ", "),
		"{{SCHEMA}}", strings.Join(schemaLines, "\n"),
		"{{BT}}", "`",
	)
	return replacer.Replace(template)
}

func renderNativeFiles(opts Options) (map[string]string, error) {
	pkg := nativeGoPackageName(opts.Name)
	goMod, goSum, err := renderNativeGoMod(opts)
	if err != nil {
		return nil, err
	}
	files := map[string]string{
		"go.mod":               goMod,
		"plugin.yaml":          fmt.Sprintf("schema: %d\nname: %s\ntype: %s\n", ProjectSchema, opts.Name, TypeNative),
		"config.go":            renderNativeConfigSource(opts, pkg),
		"plugin.go":            renderNativePluginSource(opts, pkg),
		"handler.go":           renderNativeHandlerSource(opts, pkg),
		"plugin_test.go":       renderNativePluginTest(opts, pkg),
		"examples/config.yaml": renderNativeExampleConfig(opts),
		"docs/README.md":       renderNativeReadme(opts, pkg),
		".gitignore":           "dist/\ncoverage.out\n*.test\n",
	}
	if goSum != "" {
		files["go.sum"] = goSum
	}
	return files, nil
}

func nativeGoPackageName(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	pkg := b.String()
	if pkg == "" || pkg[0] < 'a' || pkg[0] > 'z' {
		pkg = "plugin_" + pkg
	}
	if token.Lookup(pkg).IsKeyword() {
		pkg = "plugin_" + pkg
	}
	return pkg
}

func renderNativeGoMod(opts Options) (string, string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "module example.com/%s\n\ngo 1.27\n\nrequire github.com/KomeiDiSanXian/remilia/v2 %s\n", opts.Name, SDKModuleVersion)
	var goSum string
	if opts.SDKPath != "" {
		extras, err := sdkGoModRequires(opts.SDKPath)
		if err != nil {
			return "", "", err
		}
		if extras != "" {
			b.WriteString("\n")
			b.WriteString(extras)
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "\nreplace github.com/KomeiDiSanXian/remilia/v2 => %s\n", opts.SDKPath)
		sum, err := os.ReadFile(filepath.Join(opts.SDKPath, "go.sum"))
		if err == nil {
			goSum = strings.ReplaceAll(string(sum), "\r\n", "\n")
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", "", fmt.Errorf("scaffold: read SDK go.sum: %w", err)
		}
	}
	return b.String(), goSum, nil
}

// sdkGoModRequires 提取 SDK 根模块 go.mod 的 require 条目，使独立 Native 插件
// 模块在本地 replace + GOWORK=off 下无需 go mod tidy 即可离线编译/测试。
func sdkGoModRequires(sdkPath string) (string, error) {
	data, err := os.ReadFile(filepath.Join(sdkPath, "go.mod"))
	if err != nil {
		return "", fmt.Errorf("scaffold: native SDK path %s requires readable go.mod: %w", sdkPath, err)
	}
	content := strings.ReplaceAll(string(data), "\r\n", "\n")
	lines := strings.Split(content, "\n")
	var blocks []string
	for i := 0; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if strings.HasPrefix(trimmed, "require (") {
			var block strings.Builder
			block.WriteString("require (\n")
			for i++; i < len(lines); i++ {
				entry := strings.TrimSpace(lines[i])
				if entry == ")" {
					block.WriteString(")\n")
					break
				}
				if entry != "" {
					block.WriteString("\t")
					block.WriteString(entry)
					block.WriteString("\n")
				}
			}
			blocks = append(blocks, strings.TrimRight(block.String(), "\n"))
			continue
		}
		if strings.HasPrefix(trimmed, "require ") && !strings.Contains(trimmed, "(") {
			blocks = append(blocks, trimmed)
		}
	}
	return strings.Join(blocks, "\n\n"), nil
}

func nativeScopeConst(scope string) string {
	switch core.Scope(scope) {
	case core.ScopeNode:
		return "plugin.ScopeNode"
	case core.ScopeCluster:
		return "plugin.ScopeCluster"
	default:
		return "plugin.ScopeAccount"
	}
}

func nativeCapabilitiesLiteral(capabilities []string) string {
	known := map[string]string{
		string(core.CapabilityState):     "plugin.CapabilityState",
		string(core.CapabilityConfig):    "plugin.CapabilityConfig",
		string(core.CapabilityScheduler): "plugin.CapabilityScheduler",
		string(core.CapabilityAudit):     "plugin.CapabilityAudit",
		string(core.CapabilityHTTP):      "plugin.CapabilityHTTP",
		string(core.CapabilityMedia):     "plugin.CapabilityMedia",
		string(core.CapabilityI18N):      "plugin.CapabilityI18N",
	}
	parts := make([]string, 0, len(capabilities))
	for _, capability := range capabilities {
		if name, ok := known[capability]; ok {
			parts = append(parts, name)
		} else {
			parts = append(parts, fmt.Sprintf("%q", capability))
		}
	}
	return strings.Join(parts, ", ")
}

func nativeTemplate(template string, replacements ...string) string {
	return strings.NewReplacer(replacements...).Replace(template)
}

func renderNativeConfigSource(opts Options, pkg string) string {
	const template = `package {{PKG}}

import "time"

// Config 是本插件唯一的配置定义：结构体字段 + plugin 标签同时派生 ConfigSchema，
// Host Setup、Reload、--check 与 plugin.DecodeConfig 使用同一套校验规则。
//
// 在 Distribution 配置中对应 plugins.{{NAME}}（见 examples/config.yaml）。
type Config struct {
	Greeting string        {{BT}}yaml:"greeting" plugin:"default=hello;description=回复前缀"{{BT}}
	Count    int           {{BT}}yaml:"count" plugin:"default=3;min=1;max=10;description=状态计数上限示例"{{BT}}
	Timeout  time.Duration {{BT}}yaml:"timeout" plugin:"default=5s;description=可选操作超时"{{BT}}
}
`
	return nativeTemplate(template, "{{PKG}}", pkg, "{{NAME}}", opts.Name, "{{BT}}", "`")
}

func renderNativePluginSource(opts Options, pkg string) string {
	const template = `package {{PKG}}

import (
	"context"
	"fmt"
	"sync"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	PluginName = "{{NAME}}"
	Version    = "{{VERSION}}"
)

// Plugin 是插件运行期实例；所有可变配置通过 mu 保护，支持原位 Reload。
type Plugin struct {
	mu        sync.RWMutex
	cfg       Config
	state     state.Store
	resources *plugin.Resources
}

// New 返回原生插件 Descriptor。模板只使用公共扩展 API（plugin/engine/event/command/state）。
func New() *plugin.Descriptor {
	var current *Plugin
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:  "v2",
			Name:        PluginName,
			Version:     Version,
			Description: "Remilia v2 原生插件模板（/hello [name]）",
			Scope:       {{SCOPE}},
			Source:      plugin.SourceNative,
			Isolation:   plugin.IsolationInProc,
			// 声明必选/可选依赖（名称需与同 scope 已注册/启用的插件一致）：
			// Deps:         []string{"storage"},
			// OptionalDeps: []string{"metrics"},
			Capabilities: []plugin.Capability{{{CAPS}}},
		},
		ConfigSchema: plugin.MustSchemaFor[Config](),
		Setup: func(pctx *plugin.Context) (any, error) {
			cfg, err := pctx.DecodeConfig[Config]()
			if err != nil {
				return nil, err
			}
			// Setup 只登记资源，不启动后台任务（standby 安全）。
			resources := plugin.NewResources(pctx)
			resources.Go(func(ctx context.Context) {
				<-ctx.Done()
			})
			current = &Plugin{cfg: cfg, state: pctx.State, resources: resources}
			def := command.Definition{
				Name:     "hello",
				Usage:    "/hello [name]",
				Summary:  "与插件打招呼",
				Category: "示例",
			}
			if err := plugin.RegisterCommand(pctx, def, current.handleHello, event.KindGroupMessage, event.KindPrivateMessage); err != nil {
				return nil, err
			}
			// 可选依赖/服务示例（声明依赖后使用）：
			// if storage, ok := pctx.OptionalService[Storage]("storage"); ok { ... }
			// storage, err := pctx.WatchDependency[Storage]("storage")
			return current, nil
		},
		Activate: func(pctx *plugin.Context) error {
			if current == nil {
				return nil
			}
			return current.resources.Start(pctx.Ctx)
		},
		Deactivate: func(pctx *plugin.Context) error {
			if current == nil {
				return nil
			}
			return current.resources.Stop(pctx.Ctx)
		},
		Teardown: func(pctx *plugin.Context) error {
			if current == nil {
				return nil
			}
			return current.resources.Close(pctx.Ctx)
		},
		// 原位 Reload：重新解码并校验配置，成功才替换；失败时 Host 保留旧配置/实例。
		Reload: func(prev any, pctx *plugin.Context) (any, error) {
			p, ok := prev.(*Plugin)
			if !ok {
				return nil, fmt.Errorf("{{NAME}}: unexpected instance type %T", prev)
			}
			cfg, err := pctx.DecodeConfig[Config]()
			if err != nil {
				return nil, err
			}
			p.setConfig(cfg)
			return p, nil
		},
	}
}

func (p *Plugin) config() Config {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.cfg
}

func (p *Plugin) setConfig(cfg Config) {
	p.mu.Lock()
	p.cfg = cfg
	p.mu.Unlock()
}
`
	return nativeTemplate(template,
		"{{PKG}}", pkg,
		"{{NAME}}", opts.Name,
		"{{VERSION}}", opts.Version,
		"{{SCOPE}}", nativeScopeConst(opts.Scope),
		"{{CAPS}}", nativeCapabilitiesLiteral(opts.Capabilities),
	)
}

func renderNativeHandlerSource(opts Options, pkg string) string {
	const template = `package {{PKG}}

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// handleHello 实现 /hello [name]：读取当前配置、更新插件命名空间状态并回复消息。
func (p *Plugin) handleHello(c *engine.Context) error {
	name := "world"
	if args := c.Args(); len(args) > 0 && args[0] != "" {
		name = args[0]
	}
	cfg := p.config()
	if p.state != nil {
		ctx := c.Context()
		count := 0
		raw, err := p.state.Get(ctx, PluginName, "count")
		switch {
		case err == nil:
			if parsed, parseErr := strconv.Atoi(string(raw)); parseErr == nil {
				count = parsed
			}
		case errors.Is(err, state.ErrNotFound):
		default:
			return fmt.Errorf("{{NAME}}: read state: %w", err)
		}
		if err := p.state.Put(ctx, PluginName, "count", []byte(strconv.Itoa(count+1))); err != nil {
			return fmt.Errorf("{{NAME}}: write state: %w", err)
		}
	}
	return c.Reply(event.Segment{Type: event.SegmentText, Text: cfg.Greeting + ", " + name})
}
`
	return nativeTemplate(template, "{{PKG}}", pkg, "{{NAME}}", opts.Name)
}

func renderNativePluginTest(opts Options, pkg string) string {
	const template = `package {{PKG}}

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/plugintest"
)

func TestManifestAndConfigDefaults(t *testing.T) {
	desc := New()
	if err := desc.Manifest.Validate(); err != nil {
		t.Fatalf("manifest invalid: %v", err)
	}
	if desc.Manifest.APIVersion != plugin.APIVersion ||
		desc.Manifest.Source != plugin.SourceNative ||
		desc.Manifest.Isolation != plugin.IsolationInProc ||
		len(desc.Manifest.Capabilities) == 0 {
		t.Fatalf("manifest = %+v, want native/inproc with declared capability", desc.Manifest)
	}
	if err := plugin.ValidateConfigSchema(plugin.MustSchemaFor[Config]()); err != nil {
		t.Fatalf("ConfigSchema invalid: %v", err)
	}
	cfg, err := plugin.DecodeConfig[Config](map[string]any{})
	if err != nil {
		t.Fatalf("DecodeConfig defaults: %v", err)
	}
	if cfg.Greeting != "hello" || cfg.Count != 3 || cfg.Timeout != 5*time.Second {
		t.Fatalf("defaults = %+v, want hello/3/5s", cfg)
	}
	cfg, err = plugin.DecodeConfig[Config](map[string]any{"greeting": "hi", "count": 7, "timeout": "2s"})
	if err != nil {
		t.Fatalf("DecodeConfig override: %v", err)
	}
	if cfg.Greeting != "hi" || cfg.Count != 7 || cfg.Timeout != 2*time.Second {
		t.Fatalf("override = %+v, want hi/7/2s", cfg)
	}
}

func TestPluginIntegrationReplyStateAndReload(t *testing.T) {
	env := plugintest.New(t, plugintest.WithConfig(PluginName, map[string]any{"greeting": "hi"}))
	if err := env.Install(New()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if err := env.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := env.SendMessage("/hello Remilia"); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	env.AssertReply("hi, Remilia")

	store := env.PluginState(PluginName)
	raw, err := store.Get(context.Background(), PluginName, "count")
	if err != nil || string(raw) != "1" {
		t.Fatalf("state count = %q, %v, want 1", raw, err)
	}

	env.Outbox().Reset()
	if err := env.ReloadConfig(PluginName, map[string]any{"greeting": "welcome"}); err != nil {
		t.Fatalf("ReloadConfig: %v", err)
	}
	if err := env.SendMessage("/hello"); err != nil {
		t.Fatalf("SendMessage after reload: %v", err)
	}
	env.AssertReply("welcome, world")
	raw, err = store.Get(context.Background(), PluginName, "count")
	if err != nil || string(raw) != "2" {
		t.Fatalf("state count after reload = %q, %v, want 2", raw, err)
	}

	// 非法配置 Reload 必须失败并保留旧配置；状态继续累积。
	env.Outbox().Reset()
	if err := env.ReloadConfig(PluginName, map[string]any{"greeting": 123}); err == nil {
		t.Fatal("ReloadConfig with wrong config type unexpectedly succeeded")
	}
	if err := env.SendMessage("/hello Remilia"); err != nil {
		t.Fatalf("SendMessage after failed reload: %v", err)
	}
	env.AssertReply("welcome, Remilia")
	raw, err = store.Get(context.Background(), PluginName, "count")
	if err != nil || string(raw) != "3" {
		t.Fatalf("state count after failed reload = %q, %v, want 3", raw, err)
	}
	if err := env.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestInvalidConfigRejectedAtStart(t *testing.T) {
	env := plugintest.New(t, plugintest.WithConfig(PluginName, map[string]any{"greeting": 123}))
	if err := env.Install(New()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	err := env.Start()
	if err == nil || !strings.Contains(err.Error(), ` + "`config key \"greeting\"`" + `) {
		t.Fatalf("Start invalid config err = %v, want config key greeting", err)
	}
}
`
	return nativeTemplate(template, "{{PKG}}", pkg, "{{NAME}}", opts.Name)
}

func renderNativeExampleConfig(opts Options) string {
	const template = `# 将以下片段合并到 Distribution 配置的 plugins 段（plugins.{{NAME}}）。
# 配置键由 config.go 的 Config 结构体与 plugin 标签唯一决定；修改后 Host Reload
# 会重新校验并触发插件的 Reload 钩子。
plugins:
  {{NAME}}:
    greeting: hello
    count: 3
    timeout: 5s
`
	return nativeTemplate(template, "{{NAME}}", opts.Name)
}

func renderNativeReadme(opts Options, pkg string) string {
	const template = `# {{NAME}} — Remilia v2 原生 Go 插件

由 {{BT}}remilia plugin new {{NAME}} --type native{{BT}} 生成的官方 Native 插件骨架。
项目是**独立 Go module**，只依赖 Remilia 公共扩展 API，不导入 {{BT}}internal/{{BT}} / {{BT}}cmd/{{BT}}，
也不需要阅读 Host 内部实现。

## 目录结构

| 文件 | 说明 |
|---|---|
| {{BT}}go.mod{{BT}} / {{BT}}go.sum{{BT}} | 独立 Go module（可选本地 SDK replace 与离线校验和） |
| {{BT}}plugin.go{{BT}} | Descriptor：Manifest（native/inproc）、Setup/Activate/Deactivate/Teardown/Reload |
| {{BT}}config.go{{BT}} | 唯一的类型化 Config 结构体（yaml + plugin 标签派生 ConfigSchema） |
| {{BT}}handler.go{{BT}} | {{BT}}/hello [name]{{BT}} 命令处理器：读取配置、写 State、Reply 回复 |
| {{BT}}plugin_test.go{{BT}} | 单元测试 + {{BT}}plugin/plugintest{{BT}} 集成测试（默认值/覆盖、回复、状态、Reload 与失败回滚） |
| {{BT}}plugin.yaml{{BT}} | 项目元数据：schema/name/type: native（不重复定义 Manifest 或 schema） |
| {{BT}}examples/config.yaml{{BT}} | Distribution {{BT}}plugins.{{NAME}}{{BT}} 配置示例 |
| {{BT}}docs/README.md{{BT}} | 本 Quick Start |
| {{BT}}.gitignore{{BT}} | 本地构建/覆盖率忽略项 |

## Quick Start

{{BT}}{{BT}}{{BT}}bash
# 1. 创建原生插件（--sdk 指向本地 Remilia 仓库可离线编译；也可用 --type wasm 创建 WASM 项目）
remilia plugin new {{NAME}} --type native --sdk /path/to/remilia
# 等价别名：remilia plugin init {{NAME}} --type native --sdk /path/to/remilia

cd {{NAME}}

# 2. 修改配置：编辑 config.go 的 Config 与 examples/config.yaml（键只定义一次）

# 3. 运行测试（不需要 Redis/etcd，也不会连接真实平台）
GOWORK=off go test ./...

# 4. 本地开发反馈循环（自动编译临时 Runner、装载插件并注入模拟事件；--type 可省略自动识别）
remilia plugin dev --dir . --event '{"kind":"group_message","text":"/hello Remilia"}'
remilia plugin dev --dir . --event '{"kind":"group_message","text":"/hello Remilia"}' --json

# 5. 交付前校验（Manifest/导入边界/go test；失败会给出 stage/reason/修复建议）
remilia plugin validate --dir .
remilia plugin validate --dir . --json
{{BT}}{{BT}}{{BT}}

## 本地开发调试

{{BT}}remilia plugin dev{{BT}} 会生成临时独立 Go module Runner（不使用 Go 标准库 plugin 动态加载），
编译并启动子进程，以本地 mock 账号（{{BT}}default/onebot/10001{{BT}}）装载本插件并处理
{{BT}}--event{{BT}}/stdin JSON 事件。源码或配置变化时自动重建/重启；构建、配置校验或候选启动失败会
保留此前可用的 Runner 与配置；{{BT}}examples/config.yaml{{BT}} 的 {{BT}}plugins.{{NAME}}{{BT}} 片段与直接
配置 map 均可使用（{{BT}}--config{{BT}} 可覆盖）。状态默认保存在本次会话临时目录并在重启间保留，
{{BT}}--state-dir{{BT}} 可跨会话保留测试数据。插件日志输出到 stderr，{{BT}}--json{{BT}} 输出与 WASM dev
一致的结构化结果。Native Runner 运行的是进程内可信代码，**不是** WASM 沙箱，不会强制隔离网络或能力。

## 配置

{{BT}}config.go{{BT}} 是配置的唯一权威定义；{{BT}}plugin.MustSchemaFor[Config](){{BT}} 生成
ConfigSchema，Setup/Reload 通过 {{BT}}pctx.DecodeConfig[Config](){{BT}} 解码，不再手写
{{BT}}pctx.Config["key"].(T){{BT}} 断言。示例：

{{BT}}{{BT}}{{BT}}yaml
plugins:
  {{NAME}}:
    greeting: hello   # default=hello
    count: 3          # default=3; min=1; max=10
    timeout: 5s       # default=5s
{{BT}}{{BT}}{{BT}}

非法配置会在 {{BT}}remilia plugin validate{{BT}}、Distribution {{BT}}--check{{BT}} 与 Host Setup/Reload
时被同一规则拒绝；{{BT}}secret{{BT}} 字段不会出现在错误或日志中。

## 在 Distribution 中运行

Native 插件是**编译期集成**的同进程插件（不是动态安装的 {{BT}}.wasm{{BT}}）：

1. 在 Distribution 的 Go module 中 {{BT}}require{{BT}} 本插件模块（本地开发可加 {{BT}}replace{{BT}} 指向本目录）。
2. 在装配入口使用公共 API 注册构造器 {{BT}}{{PKG}}.New{{BT}}；Host 会按 {{BT}}plugins.{{NAME}}{{BT}}
   配置执行 ConfigSchema 校验、Setup/Activate 与事件路由：

{{BT}}{{BT}}{{BT}}go
import (
    "github.com/KomeiDiSanXian/remilia/v2/plugin"
    {{PKG}} "example.com/{{NAME}}"
)

reg := plugin.NewRegistry()
if err := reg.Register({{PKG}}.New); err != nil {
    return err
}
{{BT}}{{BT}}{{BT}}

3. 将 {{BT}}examples/config.yaml{{BT}} 中的 {{BT}}plugins.{{NAME}}{{BT}} 片段合并到 Distribution 配置；
   启动后向账号发送 {{BT}}/hello Remilia{{BT}}（群聊或私聊）即可收到 {{BT}}hello, Remilia{{BT}}。
4. 修改 {{BT}}plugins.{{NAME}}.{{BT}} 配置（如 {{BT}}greeting{{BT}}）并通过 Distribution/{{BT}}plugin.ReloadConfig{{BT}}
   触发受支持的 Reload：模板使用原位 Reload，校验成功才替换配置；校验失败保留旧实例/旧配置。
   测试里可直接用 {{BT}}env.ReloadConfig(PluginName, map[string]any{"greeting": "welcome"}){{BT}} 验证。

## 依赖、能力与生命周期

- 声明依赖：在 {{BT}}plugin.go{{BT}} 的 Manifest 中取消注释 {{BT}}Deps: []string{"storage"}{{BT}}
  （必选）或 {{BT}}OptionalDeps{{BT}}（可选）；用 {{BT}}pctx.RequireService[T]("storage"){{BT}}
  读取一次快照，或用 {{BT}}pctx.WatchDependency[T]("storage"){{BT}} 跟随依赖 Reload/Disable/Enable。
- 模板 Manifest 已声明 {{BT}}Capabilities: [{{CAPS}}]{{BT}}。**Native 与 WASM 的能力模型不同**：
  Native/Builtin 是进程内可信代码，{{BT}}Manifest.Capabilities{{BT}} 只作声明元数据，**不会**提供沙箱级权限隔离；
  只有 WASM 沙箱会默认拒绝未声明的能力调用。需要能力隔离时请使用 WASM 插件。
- 生命周期：{{BT}}Setup{{BT}} 解析配置并登记资源（{{BT}}plugin.NewResources(pctx){{BT}}）；{{BT}}Activate{{BT}} 调用
  {{BT}}resources.Start{{BT}} 启动后台 worker；{{BT}}Deactivate{{BT}} 调用 {{BT}}Stop{{BT}} 取消并等待退出；
  {{BT}}Teardown{{BT}} 调用 {{BT}}Close{{BT}} 按 LIFO 释放 closer/cleanup。Reload 失败时旧实例与资源保持可用。
- 命令注册使用 {{BT}}plugin.RegisterCommand{{BT}} 同时绑定群聊/私聊，复杂 matcher 仍可直接使用完整 Engine API。

## 相关文档

- {{BT}}docs/v2/plugin-quickstart.md{{BT}}（Quick Start）
- {{BT}}docs/v2/plugin-development.md{{BT}}（生命周期、Reload 与开发指南）
- {{BT}}docs/v2/plugin-api.md{{BT}}（API 参考）
- {{BT}}docs/v2/plugin-validation.md{{BT}}（{{BT}}remilia plugin validate{{BT}}）
`
	return nativeTemplate(template,
		"{{NAME}}", opts.Name,
		"{{PKG}}", pkg,
		"{{CAPS}}", strings.Join(opts.Capabilities, ", "),
		"{{BT}}", "`",
	)
}

// FileDigest 返回生成文件集合的确定性摘要（用于幂等性测试/报告）。
func FileDigest(files map[string]string) string {
	keys := make([]string, 0, len(files))
	for key := range files {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	hash := sha256.New()
	for _, key := range keys {
		hash.Write([]byte(key))
		hash.Write([]byte{0})
		hash.Write([]byte(files[key]))
		hash.Write([]byte{0})
	}
	return hex.EncodeToString(hash.Sum(nil))
}
