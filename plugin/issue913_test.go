package plugin

// #913 回归测试：插件原位重载旧实例关闭、旧扩展会话 AI 工具变更后继转发、
// 健康原因入库脱敏以及配置 secret 轮换时旧健康 secret 的保留/轮换语义。

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

type issue913Closer struct {
	id         string
	closeCalls atomic.Int32
	closeErr   error
}

func (c *issue913Closer) Close() error {
	c.closeCalls.Add(1)
	return c.closeErr
}

type issue913GracefulCloser struct {
	closeCalls    atomic.Int32
	gracefulCalls atomic.Int32
}

func (c *issue913GracefulCloser) Close() error {
	c.closeCalls.Add(1)
	return nil
}

func (c *issue913GracefulCloser) CloseGraceful() error {
	c.gracefulCalls.Add(1)
	return nil
}

func issue913ToolEvent(name string) (coreai.Tool, coreai.ToolExecutor) {
	return coreai.Tool{
		Name:       name,
		Schema:     jsonx.RawMessage(`{"type":"object"}`),
		Permission: "ai.tool." + name,
	}, coreai.ToolExecutorFunc(func(_ context.Context, args jsonx.RawMessage) (string, error) {
		return name + ":" + string(args), nil
	})
}

func issue913AllowAllAuthorizer() coreai.Authorizer {
	return coreai.AuthorizerFunc(func(context.Context, string) bool { return true })
}

func TestInPlaceReloadClosesReplacedInstance913(t *testing.T) {
	ctx := context.Background()
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	reg := NewRegistry()
	var first, second, third, fourth, failed *issue913Closer
	var mode atomic.Int32
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("swapclose", ScopeNode),
			Setup: func(*Context) (any, error) {
				first = &issue913Closer{id: "v1"}
				return first, nil
			},
			Reload: func(prev any, _ *Context) (any, error) {
				switch mode.Load() {
				case 1:
					second = &issue913Closer{id: "v2"}
					return second, nil
				case 2:
					return prev, nil
				case 3:
					third = &issue913Closer{id: "v3"}
					return third, nil
				case 4:
					failed = &issue913Closer{id: "failed"}
					return failed, errors.New("reload boom")
				case 5:
					fourth = &issue913Closer{id: "v4"}
					return fourth, nil
				default:
					return prev, nil
				}
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	h, err := NewHost(HostConfig{Scope: ScopeNode, Registry: reg, Logger: logger})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })

	// 返回同一实例的幂等 Reload 不关闭实例。
	mode.Store(2)
	if err := h.ReloadPlugin(ctx, "swapclose"); err != nil {
		t.Fatalf("same-instance ReloadPlugin: %v", err)
	}
	if got, ok := h.Get("swapclose"); !ok || got != first {
		t.Fatalf("same-instance reload instance = %#v/%v, want v1", got, ok)
	}
	if first.closeCalls.Load() != 0 {
		t.Fatalf("same-instance reload closed instance: calls=%d", first.closeCalls.Load())
	}

	// 新实例替换成功提交后必须关闭旧实例。
	mode.Store(1)
	if err := h.ReloadPlugin(ctx, "swapclose"); err != nil {
		t.Fatalf("replacement ReloadPlugin: %v", err)
	}
	if got, ok := h.Get("swapclose"); !ok || got != second {
		t.Fatalf("instance after replacement = %#v/%v, want v2", got, ok)
	}
	if first.closeCalls.Load() != 1 {
		t.Fatalf("old instance close calls = %d, want 1", first.closeCalls.Load())
	}
	if second.closeCalls.Load() != 0 {
		t.Fatalf("new active instance was closed: calls=%d", second.closeCalls.Load())
	}

	// 再返回当前实例仍不关闭。
	mode.Store(2)
	if err := h.ReloadPlugin(ctx, "swapclose"); err != nil {
		t.Fatalf("same-instance reload after replacement: %v", err)
	}
	if second.closeCalls.Load() != 0 {
		t.Fatalf("same-instance reload closed current instance: calls=%d", second.closeCalls.Load())
	}

	// 旧实例关闭失败只记录告警，不回滚已经生效的新实例。
	second.closeErr = errors.New("close boom 913")
	mode.Store(3)
	if err := h.ReloadPlugin(ctx, "swapclose"); err != nil {
		t.Fatalf("ReloadPlugin with old close error = %v, want nil", err)
	}
	if got, ok := h.Get("swapclose"); !ok || got != third {
		t.Fatalf("instance after close-error reload = %#v/%v, want v3", got, ok)
	}
	if second.closeCalls.Load() != 1 {
		t.Fatalf("second close calls = %d, want 1", second.closeCalls.Load())
	}
	if !strings.Contains(logBuf.String(), "close boom 913") {
		t.Fatalf("close error not logged: %s", logBuf.String())
	}

	// 失败/回滚路径保持不变：失败结果关闭、旧实例保留。
	mode.Store(4)
	if err := h.ReloadPlugin(ctx, "swapclose"); err == nil || !strings.Contains(err.Error(), "reload boom") {
		t.Fatalf("failed harness reload err = %v, want reload boom", err)
	}
	if failed == nil || failed.closeCalls.Load() != 1 {
		t.Fatalf("failed reload instance close calls = %v, want 1", failed)
	}
	if third.closeCalls.Load() != 0 {
		t.Fatalf("failed reload closed old instance: calls=%d", third.closeCalls.Load())
	}
	if got, ok := h.Get("swapclose"); !ok || got != third {
		t.Fatalf("instance after failed reload = %#v/%v, want v3", got, ok)
	}

	// 下一次成功替换继续关闭当前旧实例。
	mode.Store(5)
	if err := h.ReloadPlugin(ctx, "swapclose"); err != nil {
		t.Fatalf("second replacement ReloadPlugin: %v", err)
	}
	if got, ok := h.Get("swapclose"); !ok || got != fourth {
		t.Fatalf("instance after second replacement = %#v/%v, want v4", got, ok)
	}
	if third.closeCalls.Load() != 1 {
		t.Fatalf("third close calls = %d, want 1", third.closeCalls.Load())
	}
	if fourth.closeCalls.Load() != 0 {
		t.Fatalf("fourth active instance closed: calls=%d", fourth.closeCalls.Load())
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if fourth.closeCalls.Load() != 1 {
		t.Fatalf("active instance close calls after Stop = %d, want 1", fourth.closeCalls.Load())
	}
}

func TestInPlaceReloadPrefersGracefulClose913(t *testing.T) {
	ctx := context.Background()
	oldInstance := &issue913GracefulCloser{}
	newInstance := &issue913GracefulCloser{}
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("swapgraceful", ScopeNode),
			Setup:    func(*Context) (any, error) { return oldInstance, nil },
			Reload: func(prev any, _ *Context) (any, error) {
				if prev != oldInstance {
					t.Errorf("Reload prev = %#v, want old", prev)
				}
				return newInstance, nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	h, err := NewHost(HostConfig{Scope: ScopeNode, Registry: reg})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	if err := h.ReloadPlugin(ctx, "swapgraceful"); err != nil {
		t.Fatalf("ReloadPlugin: %v", err)
	}
	if oldInstance.gracefulCalls.Load() != 1 || oldInstance.closeCalls.Load() != 0 {
		t.Fatalf("old graceful=%d close=%d, want 1/0", oldInstance.gracefulCalls.Load(), oldInstance.closeCalls.Load())
	}
	if newInstance.closeCalls.Load() != 0 || newInstance.gracefulCalls.Load() != 0 {
		t.Fatalf("new instance was closed: close=%d graceful=%d",
			newInstance.closeCalls.Load(), newInstance.gracefulCalls.Load())
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if newInstance.gracefulCalls.Load() != 1 || newInstance.closeCalls.Load() != 0 {
		t.Fatalf("new instance Stop graceful=%d close=%d, want 1/0",
			newInstance.gracefulCalls.Load(), newInstance.closeCalls.Load())
	}
}

func TestStaleSetupAIToolsSessionForwardsToActiveSession913(t *testing.T) {
	ctx := context.Background()
	ext := NewExtensionRegistry()
	reg := NewRegistry()
	var setupRegistrar, reloadRegistrar *AIToolRegistrar
	var reloadMode atomic.Int32
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("toolforward", ScopeAccount),
			Setup: func(pctx *Context) (any, error) {
				setupRegistrar = pctx.AITools
				for _, name := range []string{"setup", "removed"} {
					tool, exec := issue913ToolEvent(name)
					if err := pctx.AITools.Register(tool, exec); err != nil {
						return nil, err
					}
				}
				return "v1", nil
			},
			Activate: func(pctx *Context) error {
				if err := pctx.AITools.Unregister("removed"); err != nil {
					return err
				}
				tool, exec := issue913ToolEvent("active")
				return pctx.AITools.Register(tool, exec)
			},
			Reload: func(prev any, pctx *Context) (any, error) {
				reloadRegistrar = pctx.AITools
				if reloadMode.Load() == 1 {
					return "v2", nil
				}
				return prev, nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg, Extensions: ext})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })

	exposed := func(name string) string { return coreai.PluginToolName("toolforward", name) }
	hubNames := func() []string {
		tools := h.AITools().List()
		names := make([]string, 0, len(tools))
		for _, tool := range tools {
			names = append(names, tool.Name)
		}
		return names
	}
	if !h.AITools().Has(exposed("setup")) || !h.AITools().Has(exposed("active")) || h.AITools().Has(exposed("removed")) {
		t.Fatalf("tools after Activate = %v, want setup+active and no removed", hubNames())
	}

	// 旧 Setup 句柄在 Activate 之后注册新工具：必须落到当前会话，不能丢弃 active。
	lateTool, lateExec := issue913ToolEvent("late")
	if err := setupRegistrar.Register(lateTool, lateExec); err != nil {
		t.Fatalf("stale Setup Register after Activate: %v", err)
	}
	for _, want := range []string{"setup", "active", "late"} {
		if !h.AITools().Has(exposed(want)) {
			t.Fatalf("missing tool %q after stale register: %v", want, hubNames())
		}
	}
	if h.AITools().Has(exposed("removed")) {
		t.Fatalf("stale register resurrected removed tool: %v", hubNames())
	}
	if out, err := h.AITools().ExecuteResult(ctx, exposed("active"), jsonx.RawMessage(`{}`), issue913AllowAllAuthorizer()); err != nil || !strings.HasPrefix(out.Content, "active:") {
		t.Fatalf("active tool call after stale register = (%+v, %v)", out, err)
	}

	// 旧 Setup 句柄注销当前工具：不能复活已移除工具或恢复自己的旧快照。
	if err := setupRegistrar.Unregister("active"); err != nil {
		t.Fatalf("stale Setup Unregister after Activate: %v", err)
	}
	if h.AITools().Has(exposed("active")) || h.AITools().Has(exposed("removed")) {
		t.Fatalf("stale unregister left removed/active tool: %v", hubNames())
	}
	if !h.AITools().Has(exposed("setup")) || !h.AITools().Has(exposed("late")) {
		t.Fatalf("stale unregister dropped current tools: %v", hubNames())
	}
	if err := setupRegistrar.Unregister("removed"); err != nil {
		t.Fatalf("idempotent stale Unregister: %v", err)
	}
	list := setupRegistrar.List()
	if len(list) != 2 {
		t.Fatalf("stale List = %+v, want current setup+late", list)
	}
	for _, tool := range list {
		if tool.Name != exposed("setup") && tool.Name != exposed("late") {
			t.Fatalf("stale List included unexpected tool %q", tool.Name)
		}
	}

	// 同实例原位 Reload 继续把旧句柄变更转发到新会话。
	reloadMode.Store(0)
	if err := h.ReloadPlugin(ctx, "toolforward"); err != nil {
		t.Fatalf("same-instance ReloadPlugin: %v", err)
	}
	afterReloadTool, afterReloadExec := issue913ToolEvent("after-same-reload")
	if err := setupRegistrar.Register(afterReloadTool, afterReloadExec); err != nil {
		t.Fatalf("stale Setup Register after same-instance reload: %v", err)
	}
	for _, want := range []string{"setup", "late", "after-same-reload"} {
		if !h.AITools().Has(exposed(want)) {
			t.Fatalf("missing tool %q after same-instance reload mutation: %v", want, hubNames())
		}
	}
	if err := setupRegistrar.Unregister("late"); err != nil {
		t.Fatalf("stale Setup Unregister after same-instance reload: %v", err)
	}
	if h.AITools().Has(exposed("late")) {
		t.Fatalf("stale unregister after same-instance reload left late: %v", hubNames())
	}

	// 新实例替换关闭旧会话后，旧句柄必须拒绝变更且不能改动当前工具目录。
	reloadMode.Store(1)
	if err := h.ReloadPlugin(ctx, "toolforward"); err != nil {
		t.Fatalf("replacement ReloadPlugin: %v", err)
	}
	if got, _ := h.Get("toolforward"); got != "v2" {
		t.Fatalf("instance after replacement = %#v, want v2", got)
	}
	ghostTool, ghostExec := issue913ToolEvent("ghost")
	if err := setupRegistrar.Register(ghostTool, ghostExec); !errors.Is(err, ErrExtensionClosed) {
		t.Fatalf("stale Setup Register after replacement error = %v, want ErrExtensionClosed", err)
	}
	if err := setupRegistrar.Unregister("setup"); !errors.Is(err, ErrExtensionClosed) {
		t.Fatalf("stale Setup Unregister after replacement error = %v, want ErrExtensionClosed", err)
	}
	if h.AITools().Has(exposed("ghost")) || !h.AITools().Has(exposed("setup")) || !h.AITools().Has(exposed("after-same-reload")) {
		t.Fatalf("stale handle mutated current catalog after replacement: %v", hubNames())
	}
	if reloadRegistrar == nil {
		t.Fatal("Reload hook did not capture AITools registrar")
	}
	postTool, postExec := issue913ToolEvent("post")
	if err := reloadRegistrar.Register(postTool, postExec); err != nil {
		t.Fatalf("new instance registrar Register: %v", err)
	}
	if !h.AITools().Has(exposed("post")) || !h.AITools().Has(exposed("after-same-reload")) {
		t.Fatalf("new instance tools after register = %v, want inherited+post", hubNames())
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if len(h.AITools().List()) != 0 {
		t.Fatalf("tools survived Stop: %v", hubNames())
	}
}

func TestHealthReasonRedactedRotatedAcrossReload913(t *testing.T) {
	ctx := context.Background()
	ext := NewExtensionRegistry()
	reg := NewRegistry()
	var healthHandle *HealthRegistrar
	const (
		oldSecret  = "OLD-SECRET-AAA-913"
		newSecret  = "NEW-SECRET-BBB-913"
		failSecret = "FAIL-SECRET-CCC-913"
	)
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("healthrotate", ScopeNode),
			ConfigSchema: []ConfigField{
				{Key: "auth_value", Type: ConfigTypeSecret},
			},
			Setup: func(pctx *Context) (any, error) {
				healthHandle = pctx.Health
				secret, _ := pctx.Config["auth_value"].(string)
				return "v1", pctx.Health.Set(HealthUnhealthy, "auth failed for "+secret)
			},
			Reload: func(prev any, pctx *Context) (any, error) {
				secret, _ := pctx.Config["auth_value"].(string)
				if secret == failSecret {
					return prev, errors.New("reload secret failure")
				}
				return prev, nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	h, err := NewHost(HostConfig{
		Scope: ScopeNode, Registry: reg, Extensions: ext,
		Config: map[string]map[string]any{"healthrotate": {"auth_value": oldSecret}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })

	entryFor := func() (PluginHealth, bool) {
		entries := ext.Health()
		if len(entries) != 1 {
			t.Fatalf("health entries = %+v, want 1", entries)
		}
		return entries[0], true
	}
	secretsContain := func(values []string, target string) bool {
		return slices.Contains(values, target)
	}

	entry, _ := entryFor()
	if strings.Contains(entry.Reason, oldSecret) || !strings.Contains(entry.Reason, "<redacted>") {
		t.Fatalf("initial health reason not redacted at ingest: %q", entry.Reason)
	}
	if !secretsContain(entry.Secrets, oldSecret) || !secretsContain(ext.Secrets(), oldSecret) {
		t.Fatalf("initial secrets = entry %v ext %v, want %q", entry.Secrets, ext.Secrets(), oldSecret)
	}

	// 配置轮换到新 secret；Reload 不刷新健康，旧健康负载应继续脱敏并保留旧 secret。
	if err := h.ReloadPluginConfig(ctx, "healthrotate", map[string]any{"auth_value": newSecret}); err != nil {
		t.Fatalf("ReloadPluginConfig: %v", err)
	}
	entry, _ = entryFor()
	if strings.Contains(entry.Reason, oldSecret) || strings.Contains(entry.Reason, newSecret) || !strings.Contains(entry.Reason, "<redacted>") {
		t.Fatalf("health reason after config reload leaked secret: %q", entry.Reason)
	}
	if !secretsContain(entry.Secrets, oldSecret) || !secretsContain(entry.Secrets, newSecret) {
		t.Fatalf("retained health secrets after reload = %v, want old+new", entry.Secrets)
	}
	if !secretsContain(ext.Secrets(), oldSecret) || !secretsContain(ext.Secrets(), newSecret) {
		t.Fatalf("Extensions.Secrets after reload = %v, want old+new", ext.Secrets())
	}
	if _, globalSecrets := ext.HealthWithSecrets(); !secretsContain(globalSecrets, oldSecret) || !secretsContain(globalSecrets, newSecret) {
		t.Fatalf("HealthWithSecrets global secrets after reload = %v, want old+new", globalSecrets)
	}

	// 旧实例保存的 Health 句柄仍可上报；新原因入库脱敏并在替换旧负载后轮换掉旧 secret。
	if err := healthHandle.Set(HealthDegraded, "degraded with "+newSecret); err != nil {
		t.Fatalf("health handle Set after reload: %v", err)
	}
	entry, _ = entryFor()
	if strings.Contains(entry.Reason, newSecret) || strings.Contains(entry.Reason, oldSecret) || !strings.Contains(entry.Reason, "<redacted>") {
		t.Fatalf("health reason after payload replacement leaked secret: %q", entry.Reason)
	}
	if secretsContain(entry.Secrets, oldSecret) || !secretsContain(entry.Secrets, newSecret) {
		t.Fatalf("health secrets after payload replacement = %v, want only new", entry.Secrets)
	}
	if secretsContain(ext.Secrets(), oldSecret) || !secretsContain(ext.Secrets(), newSecret) {
		t.Fatalf("Extensions.Secrets after payload replacement = %v, want only new", ext.Secrets())
	}

	// 失败配置重载回滚保留当前健康负载、脱敏与 secret 集合。
	if err := h.ReloadPluginConfig(ctx, "healthrotate", map[string]any{"auth_value": failSecret}); err == nil || !strings.Contains(err.Error(), "reload secret failure") {
		t.Fatalf("failed ReloadPluginConfig err = %v, want reload secret failure", err)
	}
	entry, _ = entryFor()
	if strings.Contains(entry.Reason, failSecret) || strings.Contains(entry.Reason, oldSecret) || strings.Contains(entry.Reason, newSecret) {
		t.Fatalf("health reason after failed reload leaked secret: %q", entry.Reason)
	}
	if secretsContain(ext.Secrets(), failSecret) || secretsContain(ext.Secrets(), oldSecret) || !secretsContain(ext.Secrets(), newSecret) {
		t.Fatalf("Extensions.Secrets after failed reload = %v, want only current new", ext.Secrets())
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestHealthSecretRotationShorterAndEmpty913(t *testing.T) {
	ctx := context.Background()
	ext := NewExtensionRegistry()
	reg := NewRegistry()
	var healthHandle *HealthRegistrar
	const (
		longSecret  = "LONG-OLD-SECRET-913-AAAA"
		shortSecret = "SHORT-913"
	)
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("healthshort", ScopeNode),
			ConfigSchema: []ConfigField{
				{Key: "auth_value", Type: ConfigTypeSecret},
			},
			Setup: func(pctx *Context) (any, error) {
				healthHandle = pctx.Health
				secret, _ := pctx.Config["auth_value"].(string)
				return "v1", pctx.Health.Set(HealthUnhealthy, "failed for "+secret)
			},
			Reload: func(prev any, _ *Context) (any, error) { return prev, nil },
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	h, err := NewHost(HostConfig{
		Scope: ScopeNode, Registry: reg, Extensions: ext,
		Config: map[string]map[string]any{"healthshort": {"auth_value": longSecret}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })

	// 轮换到更短的 secret：旧健康负载仍在，保留长 secret 并避免短 secret 替换后残留长串片段。
	if err := h.ReloadPluginConfig(ctx, "healthshort", map[string]any{"auth_value": shortSecret}); err != nil {
		t.Fatalf("ReloadPluginConfig shorter secret: %v", err)
	}
	entry := ext.Health()[0]
	if strings.Contains(entry.Reason, longSecret) || strings.Contains(entry.Reason, shortSecret) {
		t.Fatalf("reason after shorter secret rotation leaked: %q", entry.Reason)
	}
	if !containsString(entry.Secrets, longSecret) || !containsString(entry.Secrets, shortSecret) {
		t.Fatalf("secrets after shorter rotation = %v, want long+short", entry.Secrets)
	}
	if err := healthHandle.Set(HealthDegraded, "both "+longSecret+" and "+shortSecret); err != nil {
		t.Fatalf("health Set with both secrets: %v", err)
	}
	entry = ext.Health()[0]
	if strings.Contains(entry.Reason, longSecret) || strings.Contains(entry.Reason, shortSecret) || !strings.Contains(entry.Reason, "<redacted>") {
		t.Fatalf("reason after payload replacement leaked: %q", entry.Reason)
	}
	if containsString(entry.Secrets, longSecret) || !containsString(entry.Secrets, shortSecret) {
		t.Fatalf("secrets after shorter payload replacement = %v, want only short", entry.Secrets)
	}

	// 轮换到空 secret：旧负载保留先前 secret 直到下一次健康上报替换；随后清空。
	if err := h.ReloadPluginConfig(ctx, "healthshort", map[string]any{"auth_value": ""}); err != nil {
		t.Fatalf("ReloadPluginConfig empty secret: %v", err)
	}
	entry = ext.Health()[0]
	if strings.Contains(entry.Reason, shortSecret) || !strings.Contains(entry.Reason, "<redacted>") {
		t.Fatalf("reason after empty rotation leaked: %q", entry.Reason)
	}
	if !containsString(entry.Secrets, shortSecret) {
		t.Fatalf("retained secret after empty rotation = %v, want %q", entry.Secrets, shortSecret)
	}
	if err := healthHandle.Set(HealthHealthy, "recovered without secret"); err != nil {
		t.Fatalf("health Set after empty rotation: %v", err)
	}
	entry = ext.Health()[0]
	if strings.Contains(entry.Reason, shortSecret) || len(entry.Secrets) != 0 || len(ext.Secrets()) != 0 {
		t.Fatalf("secrets after empty payload replacement = entry %v ext %v, want empty", entry.Secrets, ext.Secrets())
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestReloadDisabledPluginConfigUsesNewSecretOnEnable913(t *testing.T) {
	ctx := context.Background()
	ext := NewExtensionRegistry()
	reg := NewRegistry()
	const (
		oldSecret = "OLD-DISABLED-SECRET-913"
		newSecret = "NEW-DISABLED-SECRET-913"
	)
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("disabledsecret", ScopeNode),
			ConfigSchema: []ConfigField{
				{Key: "auth_value", Type: ConfigTypeSecret},
			},
			Setup: func(pctx *Context) (any, error) {
				secret, _ := pctx.Config["auth_value"].(string)
				return "inst", pctx.Health.Set(HealthUnhealthy, "failed for "+secret)
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	h, err := NewHost(HostConfig{
		Scope: ScopeNode, Registry: reg, Extensions: ext,
		Disabled: map[string]bool{"disabledsecret": true},
		Config:   map[string]map[string]any{"disabledsecret": {"auth_value": oldSecret}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start disabled: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	if len(ext.Secrets()) != 0 || len(ext.Health()) != 0 {
		t.Fatalf("disabled plugin installed extensions: secrets=%v health=%v", ext.Secrets(), ext.Health())
	}
	if err := h.ReloadPluginConfig(ctx, "disabledsecret", map[string]any{"auth_value": newSecret}); err != nil {
		t.Fatalf("ReloadPluginConfig disabled: %v", err)
	}
	if len(ext.Secrets()) != 0 || len(ext.Health()) != 0 {
		t.Fatalf("disabled config reload installed extensions: secrets=%v health=%v", ext.Secrets(), ext.Health())
	}
	if err := h.EnablePlugin(ctx, "disabledsecret"); err != nil {
		t.Fatalf("EnablePlugin: %v", err)
	}
	entry := ext.Health()[0]
	if strings.Contains(entry.Reason, newSecret) || !strings.Contains(entry.Reason, "<redacted>") {
		t.Fatalf("enabled health reason leaked new secret: %q", entry.Reason)
	}
	if containsString(ext.Secrets(), oldSecret) || !containsString(ext.Secrets(), newSecret) {
		t.Fatalf("enabled secrets = %v, want only new %q", ext.Secrets(), newSecret)
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestReloadConcurrentAIToolsHealthMutationsPreserved913(t *testing.T) {
	t.Run("mutations during in-place reload hook are preserved", func(t *testing.T) {
		ctx := context.Background()
		ext := NewExtensionRegistry()
		reg := NewRegistry()
		const secret = "CONCURRENT-SECRET-913"
		var setupRegistrar *AIToolRegistrar
		var healthHandle *HealthRegistrar
		started := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseNow := func() { releaseOnce.Do(func() { close(release) }) }
		var reloadCalls atomic.Int32
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("concurrentreload", ScopeAccount),
				ConfigSchema: []ConfigField{
					{Key: "auth_value", Type: ConfigTypeSecret},
				},
				Setup: func(pctx *Context) (any, error) {
					setupRegistrar = pctx.AITools
					healthHandle = pctx.Health
					tool, exec := issue913ToolEvent("base")
					if err := pctx.AITools.Register(tool, exec); err != nil {
						return nil, err
					}
					value, _ := pctx.Config["auth_value"].(string)
					if err := pctx.Health.Set(HealthHealthy, "boot "+value); err != nil {
						return nil, err
					}
					return "v1", nil
				},
				Activate: func(pctx *Context) error {
					tool, exec := issue913ToolEvent("active")
					return pctx.AITools.Register(tool, exec)
				},
				Reload: func(prev any, _ *Context) (any, error) {
					if reloadCalls.Add(1) == 1 {
						close(started)
						<-release
					}
					return prev, nil
				},
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		account := identityForTest()
		h, err := NewHost(HostConfig{
			Scope: ScopeAccount, Account: &account, Registry: reg, Extensions: ext,
			Config: map[string]map[string]any{"concurrentreload": {"auth_value": secret}},
		})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		if err := h.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(func() {
			releaseNow()
			_ = h.Stop(context.Background())
		})

		reloadErr := make(chan error, 1)
		go func() { reloadErr <- h.ReloadPlugin(ctx, "concurrentreload") }()
		<-started

		// Reload 的暂存会话已在前台快照完成并阻塞在钩子中；此时旧 Setup 句柄
		// 与健康句柄的并发变更必须被最终提交保留。
		lateTool, lateExec := issue913ToolEvent("during-reload")
		if err := setupRegistrar.Register(lateTool, lateExec); err != nil {
			t.Fatalf("stale Setup Register during reload: %v", err)
		}
		if err := healthHandle.Set(HealthDegraded, "during reload "+secret); err != nil {
			t.Fatalf("health Set during reload: %v", err)
		}
		releaseNow()
		if err := <-reloadErr; err != nil {
			t.Fatalf("ReloadPlugin: %v", err)
		}

		exposed := func(name string) string { return coreai.PluginToolName("concurrentreload", name) }
		for _, want := range []string{"base", "active", "during-reload"} {
			if !h.AITools().Has(exposed(want)) {
				t.Fatalf("tool %q dropped by concurrent reload: %+v", want, h.AITools().List())
			}
		}
		entries := ext.Health()
		if len(entries) != 1 || strings.Contains(entries[0].Reason, secret) ||
			!strings.Contains(entries[0].Reason, "during reload") ||
			!strings.Contains(entries[0].Reason, "<redacted>") {
			t.Fatalf("health during reload not preserved/redacted: %+v", entries)
		}
		if err := h.Stop(ctx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	})

	t.Run("concurrent reload tool mutations and health reads are race-free", func(t *testing.T) {
		ctx := context.Background()
		ext := NewExtensionRegistry()
		reg := NewRegistry()
		const secret = "RACE-SECRET-913"
		var setupRegistrar *AIToolRegistrar
		var healthHandle *HealthRegistrar
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("racetools", ScopeAccount),
				ConfigSchema: []ConfigField{
					{Key: "auth_value", Type: ConfigTypeSecret},
				},
				Setup: func(pctx *Context) (any, error) {
					setupRegistrar = pctx.AITools
					healthHandle = pctx.Health
					tool, exec := issue913ToolEvent("base")
					if err := pctx.AITools.Register(tool, exec); err != nil {
						return nil, err
					}
					value, _ := pctx.Config["auth_value"].(string)
					return "v1", pctx.Health.Set(HealthHealthy, "boot "+value)
				},
				Activate: func(pctx *Context) error {
					tool, exec := issue913ToolEvent("active")
					return pctx.AITools.Register(tool, exec)
				},
				Reload: func(prev any, _ *Context) (any, error) { return prev, nil },
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		account := identityForTest()
		h, err := NewHost(HostConfig{
			Scope: ScopeAccount, Account: &account, Registry: reg, Extensions: ext,
			Config: map[string]map[string]any{"racetools": {"auth_value": secret}},
		})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		if err := h.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(func() { _ = h.Stop(context.Background()) })

		exposed := func(name string) string { return coreai.PluginToolName("racetools", name) }
		const (
			workers    = 4
			iterations = 20
		)
		start := make(chan struct{})
		errCh := make(chan error, workers*iterations*4)
		var wg sync.WaitGroup
		for worker := range workers {
			wg.Add(1)
			go func(worker int) {
				defer wg.Done()
				<-start
				for i := range iterations {
					name := fmt.Sprintf("race_%d_%d", worker, i)
					tool, exec := issue913ToolEvent(name)
					if err := setupRegistrar.Register(tool, exec); err != nil {
						errCh <- fmt.Errorf("worker %d register %s: %w", worker, name, err)
						return
					}
					if !h.AITools().Has(exposed(name)) {
						errCh <- fmt.Errorf("worker %d registered tool %s immediately disappeared", worker, name)
						return
					}
					if err := setupRegistrar.Unregister(name); err != nil {
						errCh <- fmt.Errorf("worker %d unregister %s: %w", worker, name, err)
						return
					}
					if h.AITools().Has(exposed(name)) {
						errCh <- fmt.Errorf("worker %d unregistered tool %s survived", worker, name)
						return
					}
				}
			}(worker)
		}
		wg.Go(func() {
			<-start
			for range iterations {
				if err := h.ReloadPlugin(ctx, "racetools"); err != nil {
					errCh <- fmt.Errorf("ReloadPlugin: %w", err)
					return
				}
			}
		})
		wg.Go(func() {
			<-start
			for i := range iterations {
				if err := healthHandle.Set(HealthDegraded, fmt.Sprintf("health-%d %s", i, secret)); err != nil {
					errCh <- fmt.Errorf("health Set %d: %w", i, err)
					return
				}
			}
		})

		stopReaders := make(chan struct{})
		var readerWG sync.WaitGroup
		readerWG.Go(func() {
			for {
				select {
				case <-stopReaders:
					return
				default:
				}
				for _, entry := range ext.Health() {
					if strings.Contains(entry.Reason, secret) {
						errCh <- fmt.Errorf("health read leaked secret: %q", entry.Reason)
						return
					}
				}
				_, _ = ext.HealthWithSecrets()
				_ = ext.Secrets()
			}
		})

		close(start)
		wg.Wait()
		close(stopReaders)
		readerWG.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
		for _, want := range []string{"base", "active"} {
			if !h.AITools().Has(exposed(want)) {
				t.Fatalf("baseline tool %q lost under concurrent reload: %+v", want, h.AITools().List())
			}
		}
		for _, tool := range h.AITools().List() {
			if strings.HasPrefix(tool.Name, exposed("race_")) {
				t.Fatalf("concurrent race tool leaked after unregister: %q", tool.Name)
			}
		}
		if err := h.Stop(ctx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	})
}

func TestCanceledInPlaceReloadPreservesOldInstanceToolsAndHealth913(t *testing.T) {
	ctx := context.Background()
	oldInstance := &issue913Closer{id: "old"}
	reloadInstances := make(chan *issue913Closer, 2)
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseNow := func() { releaseOnce.Do(func() { close(release) }) }
	hookDone := make(chan struct{})
	lateRegisterErr := make(chan error, 1)
	var reloadCalls atomic.Int32
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("cancelreload", ScopeNode),
			Setup: func(pctx *Context) (any, error) {
				tool, exec := issue913ToolEvent("base")
				if err := pctx.AITools.Register(tool, exec); err != nil {
					return nil, err
				}
				if err := pctx.Health.Set(HealthHealthy, "old healthy"); err != nil {
					return nil, err
				}
				return oldInstance, nil
			},
			Reload: func(_ any, pctx *Context) (any, error) {
				inst := &issue913Closer{id: "reloaded"}
				reloadInstances <- inst
				if reloadCalls.Add(1) != 1 {
					return inst, nil
				}
				tool, exec := issue913ToolEvent("staged")
				if err := pctx.AITools.Register(tool, exec); err != nil {
					return nil, err
				}
				if err := pctx.Health.Set(HealthUnhealthy, "staged unhealthy"); err != nil {
					return nil, err
				}
				close(started)
				<-release
				lateTool, lateExec := issue913ToolEvent("late")
				lateRegisterErr <- pctx.AITools.Register(lateTool, lateExec)
				close(hookDone)
				return inst, nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	hooks, cancels := manualTimeoutHook()
	h, err := newHostWithHooks(HostConfig{
		Scope: ScopeNode, Registry: reg, SetupTimeout: 20 * time.Millisecond,
	}, hooks)
	if err != nil {
		t.Fatalf("newHostWithHooks: %v", err)
	}
	cleared := make(chan string, 1)
	h.onLateSetupClear = func(name string) { cleared <- name }
	t.Cleanup(func() {
		releaseNow()
		for {
			select {
			case cancel := <-cancels:
				cancel()
			default:
				_ = h.Stop(context.Background())
				return
			}
		}
	})
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	// 消费 Setup 阶段产生的超时 context cancel。
	(<-cancels)()
	exposed := func(name string) string { return coreai.PluginToolName("cancelreload", name) }
	if !h.AITools().Has(exposed("base")) {
		t.Fatalf("base tool missing after Start: %+v", h.AITools().List())
	}
	if got := h.Extensions().Health(); len(got) != 1 || got[0].Reason != "old healthy" {
		t.Fatalf("initial health = %+v", got)
	}

	reloadErr := make(chan error, 1)
	go func() { reloadErr <- h.ReloadPlugin(ctx, "cancelreload") }()
	<-started
	reloaded := <-reloadInstances
	if h.AITools().Has(exposed("staged")) {
		t.Fatalf("staged tool exposed before commit: %+v", h.AITools().List())
	}
	if got := h.Extensions().Health(); len(got) != 1 || got[0].Reason != "old healthy" {
		t.Fatalf("staged health exposed before commit: %+v", got)
	}
	(<-cancels)()
	if err := <-reloadErr; err == nil || !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "reload") {
		t.Fatalf("ReloadPlugin err = %v, want reload context.Canceled", err)
	}
	if got, ok := h.Get("cancelreload"); !ok || got != oldInstance {
		t.Fatalf("instance after canceled reload = %#v/%v, want old", got, ok)
	}
	if oldInstance.closeCalls.Load() != 0 {
		t.Fatalf("old instance closed by canceled reload: calls=%d", oldInstance.closeCalls.Load())
	}
	if h.AITools().Has(exposed("staged")) || !h.AITools().Has(exposed("base")) {
		t.Fatalf("tools after canceled reload = %+v, want base only", h.AITools().List())
	}
	if got := h.Extensions().Health(); len(got) != 1 || got[0].Reason != "old healthy" {
		t.Fatalf("health after canceled reload = %+v, want old healthy", got)
	}

	releaseNow()
	<-hookDone
	if err := <-lateRegisterErr; !errors.Is(err, ErrExtensionClosed) {
		t.Fatalf("late staged Register err = %v, want ErrExtensionClosed", err)
	}
	if name := <-cleared; name != "cancelreload" {
		t.Fatalf("late setup cleared name = %q", name)
	}
	if reloaded.closeCalls.Load() != 1 {
		t.Fatalf("late reload instance close calls = %d, want 1", reloaded.closeCalls.Load())
	}
	if h.AITools().Has(exposed("staged")) || h.AITools().Has(exposed("late")) || !h.AITools().Has(exposed("base")) {
		t.Fatalf("late reload tools leaked: %+v", h.AITools().List())
	}
	if got := h.Extensions().Health(); len(got) != 1 || got[0].Reason != "old healthy" {
		t.Fatalf("late reload health overwritten: %+v", got)
	}
	// 取消/超时清理后旧实例仍可用并可重试成功替换。
	if err := h.ReloadPlugin(ctx, "cancelreload"); err != nil {
		t.Fatalf("retry ReloadPlugin: %v", err)
	}
	reloaded2 := <-reloadInstances
	if got, ok := h.Get("cancelreload"); !ok || got != reloaded2 {
		t.Fatalf("instance after retry = %#v/%v, want retry instance", got, ok)
	}
	if oldInstance.closeCalls.Load() != 1 {
		t.Fatalf("old instance close calls after retry = %d, want 1", oldInstance.closeCalls.Load())
	}
	if reloaded.closeCalls.Load() != 1 {
		t.Fatalf("timed-out reload instance close calls changed = %d, want 1", reloaded.closeCalls.Load())
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if reloaded2.closeCalls.Load() != 1 {
		t.Fatalf("active retry instance close calls after Stop = %d, want 1", reloaded2.closeCalls.Load())
	}
}
