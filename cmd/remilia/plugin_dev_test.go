package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/scaffold"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm/harness"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func cmdRepoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	return root
}

func runRepoCommand(t *testing.T, dir string, extraEnv []string, name string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	cmd.Env = append(cmd.Env, extraEnv...)
	output, err := cmd.CombinedOutput()
	return string(output), err
}

func TestRemiliaPluginNewTestDevInspectCLI(t *testing.T) {
	root := cmdRepoRoot(t)
	dir := filepath.Join(t.TempDir(), "cli-demo")
	var stdout, stderr bytes.Buffer
	code := runPluginCommand([]string{"new", "cli-demo", "--dir", dir, "--sdk", root}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("plugin new exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	for _, want := range []string{"created cli-demo", "manifest.json", "fixtures/ping_emits_pong.json"} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("plugin new output missing %q: %s", want, stdout.String())
		}
	}

	stdout.Reset()
	stderr.Reset()
	code = runPluginCommand([]string{"test", "--dir", dir, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("plugin test exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	var report harness.ProjectTestReport
	if err := jsonx.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("parse test JSON: %v\n%s", err, stdout.String())
	}
	if report.Project != "cli-demo" || report.Passed != 2 || report.Failed != 0 {
		t.Fatalf("test report = %+v", report)
	}

	stdout.Reset()
	stderr.Reset()
	code = runPluginCommand([]string{"dev", "--dir", dir, "--event", `{"kind":"group_message","text":"ping"}`, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("plugin dev exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	var devResult struct {
		harness.RunResult
		RunError string `json:"run_error"`
	}
	if err := jsonx.Unmarshal(stdout.Bytes(), &devResult); err != nil {
		t.Fatalf("parse dev JSON: %v\n%s", err, stdout.String())
	}
	if len(devResult.Effects) != 1 || devResult.Effects[0].Message.Segments[0].Text != "pong" {
		t.Fatalf("dev effects = %+v", devResult.Effects)
	}
	if len(devResult.HostCalls) != 2 || len(devResult.State) != 1 {
		t.Fatalf("dev result = %+v", devResult.RunResult)
	}

	stdout.Reset()
	stderr.Reset()
	code = runPluginCommand([]string{"inspect", "--dir", dir, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("plugin inspect exit=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"name":"cli-demo"`) || !strings.Contains(stdout.String(), "api_token") {
		t.Fatalf("inspect output = %s", stdout.String())
	}

	// 故意破坏 guest 效果 → remilia plugin test 非零退出并输出路径化 diff。
	pluginPath := filepath.Join(dir, "plugin.go")
	source, err := os.ReadFile(pluginPath)
	if err != nil {
		t.Fatal(err)
	}
	broken := strings.Replace(string(source), `sdk.TextEffect("pong")`, `sdk.TextEffect("broken-pong")`, 1)
	if err := os.WriteFile(pluginPath, []byte(broken), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	code = runPluginCommand([]string{"test", "--dir", dir, "--run", "ping emits pong"}, &stdout, &stderr)
	if code == 0 {
		t.Fatalf("broken guest plugin test unexpectedly exited 0: %s", stdout.String())
	}
	for _, want := range []string{"FAIL ping emits pong", "effects[0].message.segments[0].text", "broken-pong"} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("broken test output missing %q:\n%s", want, stdout.String())
		}
	}

	// CLI 参数解析错误返回 2。
	stdout.Reset()
	stderr.Reset()
	if code := runPluginCommand([]string{"new"}, &stdout, &stderr); code != 2 {
		t.Fatalf("plugin new missing name exit = %d, want 2", code)
	}
	if code := runPluginCommand([]string{"test", "--bogus"}, &stdout, &stderr); code != 2 {
		t.Fatalf("plugin test unknown flag exit = %d, want 2", code)
	}
	if code := runPluginCommand([]string{"dev", "--dir", dir, "--event", `{"kind":`}, &stdout, &stderr); code != 2 {
		t.Fatalf("plugin dev bad event exit = %d, want 2", code)
	}
}

func renderSchemaYAML(t *testing.T, schema []plugin.ConfigField) string {
	t.Helper()
	data, err := yaml.Marshal(schema)
	if err != nil {
		t.Fatalf("marshal schema yaml: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	var builder strings.Builder
	for _, line := range lines {
		builder.WriteString("      ")
		builder.WriteString(line)
		builder.WriteByte('\n')
	}
	return builder.String()
}

func writeHostConfig(t *testing.T, path, name, artifact, lockfile, publicKey string, schema []plugin.ConfigField, pluginsBody string, trustEnabled bool) {
	t.Helper()
	var builder strings.Builder
	builder.WriteString("version: 1\nnode:\n  id: dev\nlogging:\n  level: info\n  format: text\n")
	builder.WriteString("accounts:\n  - tenant: default\n    platform: onebot\n    account: \"10001\"\n")
	builder.WriteString("    onebot:\n      mode: reverse\n      listen: \"127.0.0.1:18080\"\n")
	builder.WriteString(fmt.Sprintf("    spool_dir: %q\n    outbox_dir: %q\n    state_dir: %q\n",
		filepath.Join(filepath.Dir(path), "data", "spool"),
		filepath.Join(filepath.Dir(path), "data", "outbox"),
		filepath.Join(filepath.Dir(path), "data", "state")))
	builder.WriteString("plugins:\n")
	builder.WriteString(fmt.Sprintf("  %s:\n", name))
	for line := range strings.SplitSeq(strings.TrimRight(pluginsBody, "\n"), "\n") {
		builder.WriteString("    ")
		builder.WriteString(line)
		builder.WriteByte('\n')
	}
	if trustEnabled {
		builder.WriteString("  trust:\n    keys:\n")
		builder.WriteString(fmt.Sprintf("      - id: dev\n        public_key: %q\n", publicKey))
		builder.WriteString(fmt.Sprintf("    lockfile: %q\n", lockfile))
		builder.WriteString("    require_signature: true\n")
	}
	builder.WriteString("external_plugins:\n")
	builder.WriteString(fmt.Sprintf("  - name: %s\n    path: %q\n    version: 1.0.0\n    scope: account\n", name, artifact))
	builder.WriteString("    events: [group_message, private_message]\n")
	builder.WriteString("    capabilities: [config, state]\n")
	builder.WriteString("    config_schema:\n")
	builder.WriteString(renderSchemaYAML(t, schema))
	if err := os.WriteFile(path, []byte(builder.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestScaffoldedPluginWorkflowLintSignVerifyCheckAndSandboxEvent(t *testing.T) {
	root := cmdRepoRoot(t)
	dir := filepath.Join(t.TempDir(), "chain-demo")
	const name = "chain-demo"
	var stdout, stderr bytes.Buffer
	if code := runPluginCommand([]string{"new", name, "--dir", dir, "--sdk", root}, &stdout, &stderr); code != 0 {
		t.Fatalf("plugin new exit=%d stderr=%s", code, stderr.String())
	}
	// 离线构建（GOPROXY=off + 空模块缓存）必须成功。
	emptyCache := filepath.Join(t.TempDir(), "modcache")
	buildOutput, err := runRepoCommand(t, dir, []string{"GOPROXY=off", "GOMODCACHE=" + emptyCache}, "go", "run", ".", "-out", "plugin.wasm")
	if err != nil {
		t.Fatalf("generated project offline build failed: %v\n%s", err, buildOutput)
	}
	artifact := filepath.Join(dir, "plugin.wasm")
	if info, err := os.Stat(artifact); err != nil || info.Size() == 0 {
		t.Fatalf("artifact missing: %v %v", info, err)
	}

	// plugin test CLI 通过（包含真实沙箱 fixture）。
	stdout.Reset()
	stderr.Reset()
	if code := runPluginCommand([]string{"test", "--dir", dir, "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("plugin test exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}

	// plugin-sign keygen / sign / verify（重复 sign 不追加重复 lock 条目）。
	keyPath := filepath.Join(t.TempDir(), "keys", "dev.json")
	if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
		t.Fatal(err)
	}
	output, err := runRepoCommand(t, root, nil, "go", "run", "./cmd/plugin-sign", "keygen", "-out", keyPath, "-id", "dev")
	if err != nil {
		t.Fatalf("plugin-sign keygen failed: %v\n%s", err, output)
	}
	keyData, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	var keyFile struct {
		KeyID     string `json:"key_id"`
		PublicKey string `json:"public_key"`
	}
	if err := jsonx.Unmarshal(keyData, &keyFile); err != nil || keyFile.PublicKey == "" {
		t.Fatalf("parse key file: %v (%s)", err, keyData)
	}
	lockPath := filepath.Join(dir, "plugin.lock")
	for range 2 {
		output, err = runRepoCommand(t, root, nil, "go", "run", "./cmd/plugin-sign", "sign",
			"-key", keyPath, "-manifest", filepath.Join(dir, "manifest.json"),
			"-artifact", artifact, "-lockfile", lockPath)
		if err != nil {
			t.Fatalf("plugin-sign sign failed: %v\n%s", err, output)
		}
	}
	lock, err := trust.LoadLockfile(lockPath)
	if err != nil {
		t.Fatalf("LoadLockfile: %v", err)
	}
	if len(lock.Entries) != 1 || lock.Entries[0].Name != name || !lock.Entries[0].Signed() {
		t.Fatalf("lockfile entries = %+v, want single signed entry (idempotent sign)", lock.Entries)
	}
	output, err = runRepoCommand(t, root, nil, "go", "run", "./cmd/plugin-sign", "verify",
		"-key", keyPath, "-manifest", filepath.Join(dir, "manifest.json"),
		"-artifact", artifact, "-lockfile", lockPath)
	if err != nil {
		t.Fatalf("plugin-sign verify failed: %v\n%s", err, output)
	}

	hostCfg := filepath.Join(dir, "host-config.yaml")
	writeHostConfig(t, hostCfg, name, artifact, lockPath, keyFile.PublicKey, scaffold.SchemaFields(name),
		"greeting: hello\nmode: echo\nmax_reply_chars: 64\nstate_namespace: "+name+"\ntags: [demo]\n", true)

	// pluginlint：无 lockfile 与带 lockfile/trust-config 均通过。
	output, err = runRepoCommand(t, root, nil, "go", "run", "./tools/pluginlint", dir)
	if err != nil {
		t.Fatalf("pluginlint plain failed: %v\n%s", err, output)
	}
	output, err = runRepoCommand(t, root, nil, "go", "run", "./tools/pluginlint", "-lockfile", lockPath, "-trust-config", hostCfg, dir)
	if err != nil {
		t.Fatalf("pluginlint lockfile/trust failed: %v\n%s", err, output)
	}

	// remilia --check 通过（加载/编译外部插件并复用 ConfigSchema 校验）。
	stdout.Reset()
	stderr.Reset()
	if err := runWith(context.Background(), []string{"--config", hostCfg, "--check"}, &stdout, &stderr); err != nil {
		t.Fatalf("remilia --check failed: %v (stdout=%s stderr=%s)", err, stdout.String(), stderr.String())
	}

	// 在沙箱中加载并处理事件（带签名/信任策略）。
	cfg, err := LoadConfig(hostCfg)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	registry := plugin.NewRegistry()
	policy, err := cfg.PluginTrustPolicy()
	if err != nil {
		t.Fatalf("PluginTrustPolicy: %v", err)
	}
	registry.SetTrustPolicy(policy)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := cfg.RegisterExternalPlugins(registry, logger); err != nil {
		t.Fatalf("RegisterExternalPlugins: %v", err)
	}
	account := identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "10001"}
	fixedTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	store := state.NewMemoryWithClock(func() time.Time { return fixedTime })
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope:      plugin.ScopeAccount,
		Account:    &account,
		Registry:   registry,
		Config:     cfg.Plugins,
		State:      store,
		Logger:     logger,
		Primitives: clock.Source{Clock: clock.Func(func() time.Time { return fixedTime })},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	ctx := context.Background()
	if err := host.Start(ctx); err != nil {
		t.Fatalf("Host.Start: %v", err)
	}
	defer func() { _ = host.Stop(ctx) }()
	inst, ok := host.Get(name)
	if !ok {
		t.Fatal("external plugin instance not found")
	}
	wasmPlugin, ok := inst.(*wasm.Plugin)
	if !ok {
		t.Fatalf("instance type = %T, want *wasm.Plugin", inst)
	}
	evt := event.Event{
		Schema:     event.SchemaVersion,
		ID:         "evt-1",
		DedupKey:   event.MakeDedupKey("default", "onebot", "10001", "20002", "msg-1"),
		NativeID:   "msg-1",
		Tenant:     "default",
		Platform:   "onebot",
		Account:    "10001",
		Kind:       event.KindGroupMessage,
		OccurredAt: fixedTime,
		ReceivedAt: fixedTime,
		Chat:       event.Chat{ID: "20002", IsGroup: true},
		Sender:     event.User{ID: "30003", DisplayName: "alice"},
		Segments:   []event.Segment{{Type: event.SegmentText, Text: "ping"}},
	}
	effects, err := wasmPlugin.Handle(ctx, evt)
	if err != nil {
		t.Fatalf("wasm Handle: %v", err)
	}
	if len(effects) != 1 || len(effects[0].Message.Segments) != 1 || effects[0].Message.Segments[0].Text != "pong" {
		t.Fatalf("effects = %+v", effects)
	}
	value, err := state.Scoped(store, "wasm/"+account.Key()+"/"+name).Get(ctx, name, "last_event")
	if err != nil || string(value) != "ping" {
		t.Fatalf("scoped state = %q, %v", value, err)
	}
}

func TestCheckRejectsInvalidSecretConfigSchemaWithoutLeak(t *testing.T) {
	root := cmdRepoRoot(t)
	dir := filepath.Join(t.TempDir(), "secret-check")
	const name = "secret-check"
	artifact := filepath.Join(dir, "plugin.wasm")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 用 SDK 直接生成最小模块（真实 wasm，可被 Factory 编译）。
	generated := filepath.Join(t.TempDir(), "secret-project")
	var stdout, stderr bytes.Buffer
	if code := runPluginCommand([]string{"new", name, "--dir", generated, "--sdk", root}, &stdout, &stderr); code != 0 {
		t.Fatalf("plugin new exit=%d stderr=%s", code, stderr.String())
	}
	output, err := runRepoCommand(t, generated, []string{"GOPROXY=off"}, "go", "run", ".", "-out", artifact)
	if err != nil {
		t.Fatalf("build artifact: %v\n%s", err, output)
	}
	secret := "super-secret-invalid-check-425"
	schema := []plugin.ConfigField{
		{Key: "api_token", Type: plugin.ConfigTypeSecret, Pattern: `^tok-[0-9]+$`, Required: true},
		{Key: "mode", Type: plugin.ConfigTypeString, Enum: []string{"echo", "quiet"}, Default: "echo"},
	}
	cfgPath := filepath.Join(dir, "host.yaml")
	writeHostConfig(t, cfgPath, name, artifact, "", "", schema,
		fmt.Sprintf("api_token: %q\nmode: echo\n", secret), false)
	stdout.Reset()
	stderr.Reset()
	err = runWith(context.Background(), []string{"--config", cfgPath, "--check"}, &stdout, &stderr)
	if err == nil {
		t.Fatal("--check accepted invalid secret config")
	}
	text := err.Error()
	if !strings.Contains(text, `plugin: config "`+name+`"`) || !strings.Contains(text, `config key "api_token"`) || !strings.Contains(text, "does not match pattern") {
		t.Fatalf("--check error lacks actionable path: %v", text)
	}
	if strings.Contains(text, secret) || strings.Contains(stdout.String(), secret) || strings.Contains(stderr.String(), secret) {
		t.Fatalf("secret value leaked by --check: err=%v stdout=%s stderr=%s", err, stdout.String(), stderr.String())
	}
}

func TestRemiliaPluginNativeDevCLI820(t *testing.T) {
	root := cmdRepoRoot(t)
	dir := filepath.Join(t.TempDir(), "native-dev-cli")
	var stdout, stderr bytes.Buffer
	if code := runPluginCommand([]string{"new", "native-dev-cli", "--type", "native", "--dir", dir, "--sdk", root}, &stdout, &stderr); code != 0 {
		t.Fatalf("plugin new native exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	stateDir := filepath.Join(t.TempDir(), "state")
	parseResult := func(extra ...string) (int, string, string, struct {
		harness.RunResult
		RunError string `json:"run_error"`
	}) {
		var payload struct {
			harness.RunResult
			RunError string `json:"run_error"`
		}
		stdout.Reset()
		stderr.Reset()
		args := []string{"dev", "--dir", dir, "--event", `{"kind":"group_message","text":"/hello Remilia"}`, "--json", "--state-dir", stateDir}
		args = append(args, extra...)
		code := runPluginCommand(args, &stdout, &stderr)
		if code == 0 {
			if err := jsonx.Unmarshal(stdout.Bytes(), &payload); err != nil {
				t.Fatalf("parse native dev JSON: %v\n%s", err, stdout.String())
			}
		}
		return code, stdout.String(), stderr.String(), payload
	}
	code, out, errOut, payload := parseResult()
	if code != 0 {
		t.Fatalf("native plugin dev exit=%d stdout=%s stderr=%s", code, out, errOut)
	}
	if len(payload.Effects) != 1 || payload.Effects[0].Message.Segments[0].Text != "hello, Remilia" {
		t.Fatalf("native dev effects = %+v", payload.Effects)
	}
	if len(payload.State) != 1 || payload.State[0].Key != "count" || payload.State[0].Value != "1" {
		t.Fatalf("native dev state = %+v, want count=1", payload.State)
	}
	if payload.RunError != "" {
		t.Fatalf("native dev run_error = %q", payload.RunError)
	}

	// 显式 --type native 与 --state-dir 跨会话保留状态。
	code, out, errOut, payload = parseResult("--type", "native")
	if code != 0 {
		t.Fatalf("native plugin dev --type native exit=%d stdout=%s stderr=%s", code, out, errOut)
	}
	if len(payload.State) != 1 || payload.State[0].Key != "count" || payload.State[0].Value != "2" {
		t.Fatalf("native dev persisted state = %+v, want count=2", payload.State)
	}

	stdout.Reset()
	stderr.Reset()
	if code := runPluginCommand([]string{"dev", "--dir", dir, "--type", "bogus"}, &stdout, &stderr); code != 2 {
		t.Fatalf("invalid --type exit=%d, want 2", code)
	}
	if code := runPluginCommand([]string{"dev", "--dir", dir, "--event", `{"kind":`}, &stdout, &stderr); code != 2 {
		t.Fatalf("invalid native --event exit=%d, want 2", code)
	}
}

func TestRemiliaPluginNewNativeAndInitAlias797(t *testing.T) {
	root := cmdRepoRoot(t)
	dir := filepath.Join(t.TempDir(), "native-cli")
	var stdout, stderr bytes.Buffer
	code := runPluginCommand([]string{"init", "native-cli", "--type", "native", "--dir", dir, "--sdk", root}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("plugin init native exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	for _, want := range []string{"created native-cli", "config.go", "plugin.go", "handler.go", "plugin_test.go", "examples/config.yaml", "docs/README.md"} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("plugin init native output missing %q: %s", want, stdout.String())
		}
	}
	descriptor, err := os.ReadFile(filepath.Join(dir, "plugin.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(descriptor), "type: native\n") || !strings.Contains(string(descriptor), "name: native-cli\n") {
		t.Fatalf("native plugin.yaml = %s", descriptor)
	}
	if _, err := os.Stat(filepath.Join(dir, "manifest.json")); !os.IsNotExist(err) {
		t.Fatalf("native scaffold must not duplicate manifest.json: err=%v", err)
	}
	output, err := runRepoCommand(t, dir, []string{"GOPROXY=off"}, "go", "test", "./...")
	if err != nil {
		t.Fatalf("generated native go test failed: %v\n%s", err, output)
	}

	// 非法 --type 必须清晰报错。
	stdout.Reset()
	stderr.Reset()
	code = runPluginCommand([]string{"new", "bad-type", "--type", "process", "--dir", filepath.Join(t.TempDir(), "bad-type"), "--sdk", root}, &stdout, &stderr)
	if code == 0 || !strings.Contains(stderr.String(), "invalid type") || !strings.Contains(stderr.String(), "want wasm|native") {
		t.Fatalf("invalid --type exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}

	// 未指定 --type 时保持现有 WASM 行为。
	wasmDir := filepath.Join(t.TempDir(), "wasm-default")
	stdout.Reset()
	stderr.Reset()
	code = runPluginCommand([]string{"new", "wasm-default", "--dir", wasmDir, "--sdk", root}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("default plugin new exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	wantFiles := []string{"manifest.json", "config.schema.json", "fixtures/ping_emits_pong.json", "main.go"}
	for _, rel := range wantFiles {
		if _, err := os.Stat(filepath.Join(wasmDir, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("default wasm scaffold missing %s: %v", rel, err)
		}
	}
	if _, err := os.Stat(filepath.Join(wasmDir, "handler.go")); !os.IsNotExist(err) {
		t.Fatalf("default wasm scaffold unexpectedly has native handler.go: err=%v", err)
	}

	stdout.Reset()
	stderr.Reset()
	if code := runPluginCommand([]string{"help"}, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "plugin init") || !strings.Contains(stdout.String(), "--type wasm|native") {
		t.Fatalf("plugin help missing init/type: code=%d %s", code, stdout.String())
	}
}
