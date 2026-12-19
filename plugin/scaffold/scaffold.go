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
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

const (
	// ProjectSchema 是生成项目 plugin.yaml 的 schema 版本。
	ProjectSchema = 1
	// SDKModuleVersion 是生成项目 go.mod 中声明的 framework 版本。
	SDKModuleVersion = "v2.7.0"
	// DefaultVersion 是生成 manifest 的默认版本。
	DefaultVersion = "1.0.0"
	// DefaultScope 是生成 manifest 的默认作用域。
	DefaultScope = string(plugin.ScopeAccount)
)

// Options 控制 remilia plugin new 生成内容。
type Options struct {
	Name         string
	Version      string
	Scope        string
	Capabilities []string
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

func validPluginName(name string) bool {
	if len(name) == 0 || len(name) > 63 || name[0] < 'a' || name[0] > 'z' {
		return false
	}
	for i := 1; i < len(name); i++ {
		c := name[i]
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

// NormalizeOptions 校验并归一化生成选项。
func NormalizeOptions(opts Options) (Options, error) {
	name := strings.TrimSpace(opts.Name)
	if name == "" {
		return Options{}, errors.New("scaffold: plugin name is required")
	}
	if !validPluginName(name) {
		return Options{}, fmt.Errorf("scaffold: invalid plugin name %q (want lowercase [a-z][a-z0-9_-]*, max 63 chars)", opts.Name)
	}
	if name == "trust" || name == "registry" {
		return Options{}, fmt.Errorf("scaffold: plugin name %q is reserved", name)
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
	switch plugin.Scope(scope) {
	case plugin.ScopeAccount, plugin.ScopeNode, plugin.ScopeCluster:
	default:
		return Options{}, fmt.Errorf("scaffold: invalid scope %q (account|node|cluster)", opts.Scope)
	}
	caps := opts.Capabilities
	if len(caps) == 0 {
		caps = []string{string(plugin.CapabilityConfig), string(plugin.CapabilityState)}
	}
	parsed, err := plugin.ParseCapabilities(caps)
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
		SDKPath:      sdkPath,
		Force:        opts.Force,
	}, nil
}

// Manifest 返回生成的插件 Manifest。
func Manifest(opts Options) plugin.Manifest {
	caps := make([]plugin.Capability, 0, len(opts.Capabilities))
	for _, capability := range opts.Capabilities {
		caps = append(caps, plugin.Capability(capability))
	}
	var manifest plugin.Manifest
	manifest.APIVersion = "v2"
	manifest.Name = opts.Name
	manifest.Version = opts.Version
	manifest.Scope = plugin.Scope(opts.Scope)
	manifest.Source = plugin.SourceWASM
	manifest.Isolation = plugin.IsolationSandbox
	manifest.Capabilities = caps
	return manifest
}

// SchemaFields 返回示例 ConfigSchema，演示 enum/pattern/min/max/secret/file_path
// 与 required_if 条件必填（#425）。
func SchemaFields(name string) []plugin.ConfigField {
	return []plugin.ConfigField{
		{
			Key:         "greeting",
			Type:        plugin.ConfigTypeString,
			Default:     "hello",
			Min:         new(float64(1)),
			Max:         new(float64(64)),
			Description: "回复前缀（1..64 字符）",
		},
		{
			Key:         "mode",
			Type:        plugin.ConfigTypeString,
			Default:     "echo",
			Enum:        []string{"echo", "quiet", "fallback"},
			Description: "运行模式",
		},
		{
			Key:         "max_reply_chars",
			Type:        plugin.ConfigTypeInt,
			Default:     64,
			Min:         new(float64(1)),
			Max:         new(float64(1000)),
			Description: "单条回复最大字符数",
		},
		{
			Key:         "state_namespace",
			Type:        plugin.ConfigTypeString,
			Default:     name,
			Pattern:     `^[a-z][a-z0-9_-]{0,63}$`,
			Description: "本地状态 namespace",
		},
		{
			Key:         "tags",
			Type:        plugin.ConfigTypeStringList,
			Default:     []string{"demo"},
			Min:         new(float64(0)),
			Max:         new(float64(8)),
			Description: "示例字符串列表（0..8 项）",
		},
		{
			Key:         "fallback_chat",
			Type:        plugin.ConfigTypeString,
			RequiredIf:  &plugin.ConfigCondition{Key: "mode", Op: "equals", Value: "fallback"},
			Pattern:     `^[A-Za-z0-9_.:-]+$`,
			Description: "mode=fallback 时必填的备用会话 ID",
		},
		{
			Key:         "api_token",
			Type:        plugin.ConfigTypeSecret,
			Secret:      true,
			Description: "可选敏感 token（错误/日志中脱敏）",
		},
		{
			Key:         "data_file",
			Type:        plugin.ConfigTypeFilePath,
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
	files, err := renderFiles(opts)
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
func renderRemiliaConfig(opts Options, schema []plugin.ConfigField, defaults map[string]any) (string, error) {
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
		"capabilities": []string{string(plugin.CapabilityConfig)},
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
