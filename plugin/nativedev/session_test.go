package nativedev_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/plugin/nativedev"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/scaffold"
)

func nativedevRepoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

func generateNativeProject(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if _, err := scaffold.Generate(dir, scaffold.Options{
		Name:    name,
		Version: "1.0.0",
		Type:    "native",
		SDKPath: nativedevRepoRoot(t),
	}); err != nil {
		t.Fatalf("generate native scaffold: %v", err)
	}
	return dir
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func resultTexts(r nativedev.Result) []string {
	out := make([]string, 0, len(r.Effects))
	for _, eff := range r.Effects {
		var b strings.Builder
		for _, seg := range eff.Message.Segments {
			if seg.Type == "text" {
				b.WriteString(seg.Text)
			}
		}
		out = append(out, b.String())
	}
	return out
}

func stateValue(r nativedev.Result, namespace, key string) (string, bool) {
	for _, entry := range r.State {
		if entry.Namespace == namespace && entry.Key == key {
			return entry.Value, true
		}
	}
	return "", false
}

func TestLoadPluginConfigSources820(t *testing.T) {
	dir := t.TempDir()
	fragment := filepath.Join(dir, "fragment.yaml")
	writeFile(t, fragment, "plugins:\n  demo:\n    greeting: hi\n    count: 2\n")
	cfg, err := nativedev.LoadPluginConfig(fragment, "demo")
	if err != nil {
		t.Fatalf("LoadPluginConfig fragment: %v", err)
	}
	if cfg["greeting"] != "hi" || cfg["count"] != 2 {
		t.Fatalf("fragment config = %+v", cfg)
	}
	if cfg, err := nativedev.LoadPluginConfig(fragment, "other"); err != nil || len(cfg) != 0 {
		t.Fatalf("missing plugin fragment = %+v/%v, want empty/nil", cfg, err)
	}
	direct := filepath.Join(dir, "direct.yaml")
	writeFile(t, direct, "greeting: direct\n")
	cfg, err = nativedev.LoadPluginConfig(direct, "demo")
	if err != nil || cfg["greeting"] != "direct" {
		t.Fatalf("direct config = %+v/%v", cfg, err)
	}
	if cfg, err := nativedev.LoadPluginConfig(filepath.Join(dir, "missing.yaml"), "demo"); err != nil || len(cfg) != 0 {
		t.Fatalf("missing config = %+v/%v, want empty/nil", cfg, err)
	}
	badPlugins := filepath.Join(dir, "bad.yaml")
	writeFile(t, badPlugins, "plugins: [1,2]\n")
	if _, err := nativedev.LoadPluginConfig(badPlugins, "demo"); err == nil {
		t.Fatal("invalid plugins mapping accepted")
	}
}

func TestLoadProjectRejectsNonNative820(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "wasm-demo")
	writeFile(t, filepath.Join(dir, "plugin.yaml"), "schema: 1\nname: wasm-demo\ntype: wasm\n")
	if _, err := nativedev.LoadProject(dir); err == nil || !strings.Contains(err.Error(), "not native") {
		t.Fatalf("LoadProject wasm err = %v, want not native", err)
	}
	writeFile(t, filepath.Join(dir, "plugin.yaml"), "schema: 1\nname: wasm-demo\ntype: native\n")
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.com/wasm-demo\n\ngo 1.27\n")
	project, err := nativedev.LoadProject(dir)
	if err != nil {
		t.Fatalf("LoadProject missing config: %v", err)
	}
	if project.Module != "example.com/wasm-demo" || project.ConfigPath != "" {
		t.Fatalf("project = %+v", project)
	}
}

type fakeWatcher820 struct {
	changes chan struct{}
	closed  chan struct{}
	once    sync.Once
}

func newFakeWatcher820() *fakeWatcher820 {
	return &fakeWatcher820{changes: make(chan struct{}, 1), closed: make(chan struct{})}
}

func (w *fakeWatcher820) Changes() <-chan struct{} { return w.changes }
func (w *fakeWatcher820) Close() error {
	w.once.Do(func() { close(w.closed) })
	return nil
}

func TestNativeDevSessionConfigOverrideAndMissingConfig820(t *testing.T) {
	dir := generateNativeProject(t, "native-dev-config")
	if err := os.Remove(filepath.Join(dir, "examples", "config.yaml")); err != nil {
		t.Fatalf("remove default config: %v", err)
	}
	writeFile(t, filepath.Join(dir, "custom.yaml"), "greeting: custom\n")
	dev, err := nativedev.NewSession(context.Background(), nativedev.Options{
		Dir:        dir,
		ConfigPath: "custom.yaml",
	})
	if err != nil {
		t.Fatalf("NewSession override config: %v", err)
	}
	if cfg := dev.Config(); cfg["greeting"] != "custom" || fmt.Sprint(cfg["count"]) != "3" {
		t.Fatalf("override effective config = %+v, want greeting=custom count=3 default", cfg)
	}
	res, err := dev.ProcessEventSpec(context.Background(), nativedev.EventSpec{Text: "/hello Remilia"})
	if err != nil {
		t.Fatalf("ProcessEventSpec override config: %v", err)
	}
	if got := resultTexts(res); len(got) != 1 || got[0] != "custom, Remilia" {
		t.Fatalf("override replies = %v", got)
	}
	if err := dev.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if err := os.Remove(filepath.Join(dir, "custom.yaml")); err != nil {
		t.Fatal(err)
	}
	dev, err = nativedev.NewSession(context.Background(), nativedev.Options{Dir: dir})
	if err != nil {
		t.Fatalf("NewSession missing config: %v", err)
	}
	defer func() { _ = dev.Close() }()
	if cfg := dev.Config(); cfg["greeting"] != "hello" {
		t.Fatalf("missing config defaults = %+v, want greeting=hello", cfg)
	}
	res, err = dev.ProcessEventSpec(context.Background(), nativedev.EventSpec{Text: "/hello"})
	if err != nil || !strings.Contains(strings.Join(resultTexts(res), "\n"), "hello, world") {
		t.Fatalf("missing config reply = %+v/%v", res, err)
	}
}

func TestNativeDevSessionLifecycleReloadAndRollback820(t *testing.T) {
	dir := generateNativeProject(t, "native-dev-test")
	watcher := newFakeWatcher820()
	var (
		logMu     sync.Mutex
		logs      []string
		logNotify = make(chan struct{}, 1)
	)
	onLog := func(line string) {
		logMu.Lock()
		logs = append(logs, line)
		logMu.Unlock()
		select {
		case logNotify <- struct{}{}:
		default:
		}
	}
	reloads := make(chan error, 4)
	dev, err := nativedev.NewSession(context.Background(), nativedev.Options{
		Dir:      dir,
		Watcher:  watcher,
		Seed:     7,
		OnLog:    onLog,
		OnReload: func(_ nativedev.ReloadResult, err error) { reloads <- err },
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { _ = dev.Close() })
	project := dev.Project()
	if project == nil || project.Manifest.Name != "native-dev-test" || project.Manifest.Scope != "account" {
		t.Fatalf("project = %+v", project)
	}
	if cfg := dev.Config(); cfg["greeting"] != "hello" {
		t.Fatalf("effective config = %+v, want greeting hello", cfg)
	}

	res, err := dev.ProcessEventSpec(context.Background(), nativedev.EventSpec{Kind: "group_message", Text: "/hello Remilia"})
	if err != nil {
		t.Fatalf("ProcessEventSpec initial: %v", err)
	}
	if got := resultTexts(res); len(got) != 1 || got[0] != "hello, Remilia" {
		t.Fatalf("initial replies = %v", got)
	}
	if count, ok := stateValue(res, "plugin/native-dev-test/native-dev-test", "count"); !ok || count != "1" {
		t.Fatalf("state after initial = %+v, want count=1", res.State)
	}

	// 配置热更新：重启子进程但保留 file state 与有效配置。
	writeFile(t, filepath.Join(dir, "examples", "config.yaml"), "plugins:\n  native-dev-test:\n    greeting: welcome\n    count: 3\n    timeout: 5s\n")
	reloadRes, err := dev.Reload(context.Background())
	if err != nil {
		t.Fatalf("Reload config: %v", err)
	}
	if !reloadRes.Changed || !reloadRes.ConfigReloaded || reloadRes.SourceRebuilt {
		t.Fatalf("config reload result = %+v", reloadRes)
	}
	if cfg := dev.Config(); cfg["greeting"] != "welcome" {
		t.Fatalf("config after reload = %+v", cfg)
	}
	res, err = dev.ProcessEventSpec(context.Background(), nativedev.EventSpec{Text: "/hello Remilia"})
	if err != nil {
		t.Fatalf("ProcessEventSpec after config reload: %v", err)
	}
	if got := resultTexts(res); len(got) != 1 || got[0] != "welcome, Remilia" {
		t.Fatalf("replies after config reload = %v", got)
	}
	if count, ok := stateValue(res, "plugin/native-dev-test/native-dev-test", "count"); !ok || count != "2" {
		t.Fatalf("state after config reload = %+v, want count=2", res.State)
	}

	// 非法配置被拒绝，旧 Runner/配置继续可用；同一指纹不重复尝试。
	writeFile(t, filepath.Join(dir, "examples", "config.yaml"), "plugins:\n  native-dev-test:\n    greeting: 123\n")
	if _, err := dev.Reload(context.Background()); err == nil || !strings.Contains(err.Error(), `config key "greeting"`) {
		t.Fatalf("invalid config reload err = %v", err)
	}
	if retry, err := dev.Reload(context.Background()); err != nil || retry.Changed {
		t.Fatalf("unchanged failed reload = %+v/%v, want no-op", retry, err)
	}
	res, err = dev.ProcessEventSpec(context.Background(), nativedev.EventSpec{Text: "/hello Remilia"})
	if err != nil || !strings.Contains(strings.Join(resultTexts(res), "\n"), "welcome, Remilia") {
		t.Fatalf("old runner after invalid config = %+v/%v", res, err)
	}
	if count, ok := stateValue(res, "plugin/native-dev-test/native-dev-test", "count"); !ok || count != "3" {
		t.Fatalf("state after invalid config = %+v, want count=3", res.State)
	}

	// 恢复合法配置后再做源码热重建：修改 handler 并加入 stdout 日志，
	// 验证 stdout 不污染协议且日志被捕获。
	writeFile(t, filepath.Join(dir, "examples", "config.yaml"), "plugins:\n  native-dev-test:\n    greeting: welcome\n    count: 3\n    timeout: 5s\n")
	handlerPath := filepath.Join(dir, "handler.go")
	handlerRaw, err := os.ReadFile(handlerPath)
	if err != nil {
		t.Fatal(err)
	}
	handlerText := string(handlerRaw)
	handlerText = strings.Replace(handlerText,
		`return c.Reply(event.Segment{Type: event.SegmentText, Text: cfg.Greeting + ", " + name})`,
		`fmt.Println("native-dev-log-line")
	return c.Reply(event.Segment{Type: event.SegmentText, Text: "rebuilt " + cfg.Greeting + ", " + name})`, 1)
	writeFile(t, handlerPath, handlerText)
	reloadRes, err = dev.Reload(context.Background())
	if err != nil {
		t.Fatalf("Reload source: %v", err)
	}
	if !reloadRes.Changed || !reloadRes.SourceRebuilt || !reloadRes.ConfigReloaded {
		t.Fatalf("source reload result = %+v", reloadRes)
	}
	res, err = dev.ProcessEventSpec(context.Background(), nativedev.EventSpec{Text: "/hello Remilia"})
	if err != nil {
		t.Fatalf("ProcessEventSpec after source reload: %v", err)
	}
	if got := resultTexts(res); len(got) != 1 || got[0] != "rebuilt welcome, Remilia" {
		t.Fatalf("replies after source reload = %v", got)
	}
	if count, ok := stateValue(res, "plugin/native-dev-test/native-dev-test", "count"); !ok || count != "4" {
		t.Fatalf("state after source reload = %+v, want count=4", res.State)
	}
	// #873：插件 stdout 与协议响应走独立管道，日志由后台 goroutine 异步转发；
	// 用 OnLog 通知等待目标日志到达，避免依赖调度顺序造成偶发失败。
	logDeadline := time.NewTimer(5 * time.Second)
	defer logDeadline.Stop()
	for {
		logMu.Lock()
		logJoined := strings.Join(logs, "\n")
		logMu.Unlock()
		if strings.Contains(logJoined, "native-dev-log-line") {
			break
		}
		select {
		case <-logNotify:
		case <-logDeadline.C:
			t.Fatalf("runner logs missing plugin stdout line: %q", logJoined)
		}
	}

	// 构建失败保留旧 Runner 与状态。
	brokenHandler := strings.Replace(handlerText, "return c.Reply(", "return c.Reply(BROKEN", 1)
	writeFile(t, handlerPath, brokenHandler)
	if _, err := dev.Reload(context.Background()); err == nil || !strings.Contains(err.Error(), "runner build failed") {
		t.Fatalf("broken build reload err = %v", err)
	}
	res, err = dev.ProcessEventSpec(context.Background(), nativedev.EventSpec{Text: "/hello Remilia"})
	if err != nil || !strings.Contains(strings.Join(resultTexts(res), "\n"), "rebuilt welcome, Remilia") {
		t.Fatalf("old runner after build failure = %+v/%v", res, err)
	}
	if count, ok := stateValue(res, "plugin/native-dev-test/native-dev-test", "count"); !ok || count != "5" {
		t.Fatalf("state after build failure = %+v, want count=5", res.State)
	}

	// 修复源码但让 Setup 失败：新二进制构建成功但启动失败，必须恢复旧 Runner。
	writeFile(t, handlerPath, handlerText)
	pluginPath := filepath.Join(dir, "plugin.go")
	pluginRaw, err := os.ReadFile(pluginPath)
	if err != nil {
		t.Fatal(err)
	}
	brokenPlugin := strings.Replace(string(pluginRaw), "return current, nil", `return nil, fmt.Errorf("%s: setup boom", PluginName)`, 1)
	if brokenPlugin == string(pluginRaw) {
		t.Fatal("plugin template return current, nil not found")
	}
	writeFile(t, pluginPath, brokenPlugin)
	if _, err := dev.Reload(context.Background()); err == nil || !strings.Contains(err.Error(), "setup boom") {
		t.Fatalf("setup failure reload err = %v", err)
	}
	res, err = dev.ProcessEventSpec(context.Background(), nativedev.EventSpec{Text: "/hello Remilia"})
	if err != nil || !strings.Contains(strings.Join(resultTexts(res), "\n"), "rebuilt welcome, Remilia") {
		t.Fatalf("old runner after candidate startup failure = %+v/%v", res, err)
	}
	if count, ok := stateValue(res, "plugin/native-dev-test/native-dev-test", "count"); !ok || count != "6" {
		t.Fatalf("state after startup failure = %+v, want count=6", res.State)
	}

	// watcher 信号触发 Reload，并验证 Close 幂等且停止 watcher/子进程。
	writeFile(t, pluginPath, string(pluginRaw))
	writeFile(t, filepath.Join(dir, "examples", "config.yaml"), "plugins:\n  native-dev-test:\n    greeting: watched\n    count: 3\n    timeout: 5s\n")
	if err := dev.StartWatcher(context.Background()); err != nil {
		t.Fatalf("StartWatcher: %v", err)
	}
	select {
	case watcher.changes <- struct{}{}:
	default:
		t.Fatal("send watcher signal failed")
	}
	select {
	case err := <-reloads:
		if err != nil {
			t.Fatalf("watcher reload err: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for watcher reload")
	}
	res, err = dev.ProcessEventSpec(context.Background(), nativedev.EventSpec{Text: "/hello Remilia"})
	if err != nil || !strings.Contains(strings.Join(resultTexts(res), "\n"), "rebuilt watched, Remilia") {
		t.Fatalf("watcher reloaded reply = %+v/%v", res, err)
	}
	if err := dev.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := dev.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	select {
	case <-watcher.closed:
	default:
		t.Fatal("watcher was not closed")
	}
	if _, err := dev.ProcessEventSpec(context.Background(), nativedev.EventSpec{Text: "/hello"}); err == nil {
		t.Fatal("ProcessEventSpec after Close unexpectedly succeeded")
	}
}
