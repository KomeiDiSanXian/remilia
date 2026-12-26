package plugin

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func aiToolTestFactory(name string, setup func(*Context) (any, error)) Factory {
	return func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest(name, ScopeAccount),
			Setup:    setup,
		}
	}
}

func aiToolTestEvent(name string) (coreai.Tool, coreai.ToolExecutor) {
	return coreai.Tool{
		Name:       name,
		Schema:     jsonx.RawMessage(`{"type":"object"}`),
		Permission: "ai.tool." + name,
	}, coreai.ToolExecutorFunc(func(_ context.Context, args jsonx.RawMessage) (string, error) {
		return name + ":" + string(args), nil
	})
}

func aiToolTestAuthorizer(allow ...string) coreai.Authorizer {
	set := make(map[string]bool, len(allow))
	for _, p := range allow {
		set[p] = true
	}
	return coreai.AuthorizerFunc(func(_ context.Context, permission string) bool { return set[permission] })
}

func TestHostAIToolsSetupCommitDisableEnableTeardown(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	var capturedRegistrar *AIToolRegistrar
	var capturedHub *coreai.ToolHub
	if err := reg.Register(aiToolTestFactory("toolp", func(pctx *Context) (any, error) {
		capturedRegistrar = pctx.AITools
		capturedHub, _ = pctx.Services[ServiceAITools].(*coreai.ToolHub)
		tool, exec := aiToolTestEvent("lookup")
		if err := pctx.AITools.Register(tool, exec); err != nil {
			return nil, err
		}
		return "toolp-instance", nil
	})); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{
		Scope: ScopeAccount, Account: &account, Registry: reg,
		Config: map[string]map[string]any{"toolp": {}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if capturedHub == nil || capturedHub != h.AITools() {
		t.Fatalf("Context.Services[ServiceAITools] = %p, Host.AITools = %p", capturedHub, h.AITools())
	}
	exposed := coreai.PluginToolName("toolp", "lookup")
	if !h.AITools().Has(exposed) {
		t.Fatalf("hub missing %q: %+v", exposed, h.AITools().List())
	}
	if capturedRegistrar == nil || len(capturedRegistrar.List()) != 1 || capturedRegistrar.List()[0].Name != exposed {
		t.Fatalf("registrar List = %+v", capturedRegistrar.List())
	}
	out, err := h.AITools().ExecuteResult(ctx, exposed, jsonx.RawMessage(`{"q":1}`), aiToolTestAuthorizer("ai.tool.lookup"))
	if err != nil || out.Content != `lookup:{"q":1}` {
		t.Fatalf("ExecuteResult = (%+v, %v)", out, err)
	}
	if _, err := h.AITools().ExecuteResult(ctx, exposed, nil, aiToolTestAuthorizer("ai.tool.other")); !errors.Is(err, coreai.ErrToolDenied) {
		t.Fatalf("denied error = %v, want ErrToolDenied", err)
	}

	if err := h.DisablePlugin(ctx, "toolp"); err != nil {
		t.Fatalf("DisablePlugin: %v", err)
	}
	if h.AITools().Has(exposed) {
		t.Fatalf("tool survived disable: %+v", h.AITools().List())
	}
	if err := h.EnablePlugin(ctx, "toolp"); err != nil {
		t.Fatalf("EnablePlugin: %v", err)
	}
	if !h.AITools().Has(exposed) {
		t.Fatalf("tool missing after enable: %+v", h.AITools().List())
	}
	if _, err := h.AITools().ExecuteResult(ctx, exposed, nil, aiToolTestAuthorizer("ai.tool.lookup")); err != nil {
		t.Fatalf("Execute after enable: %v", err)
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if len(h.AITools().List()) != 0 {
		t.Fatalf("tools survived Stop: %+v", h.AITools().List())
	}
}

func TestHostAIToolsSetupFailureAndStartRollbackLeaveNoOrphans(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	if err := reg.Register(aiToolTestFactory("a-good", func(pctx *Context) (any, error) {
		tool, exec := aiToolTestEvent("good")
		return "good", pctx.AITools.Register(tool, exec)
	})); err != nil {
		t.Fatalf("Register good: %v", err)
	}
	if err := reg.Register(aiToolTestFactory("b-bad", func(pctx *Context) (any, error) {
		tool, exec := aiToolTestEvent("orphan")
		if err := pctx.AITools.Register(tool, exec); err != nil {
			return nil, err
		}
		return nil, errors.New("setup boom")
	})); err != nil {
		t.Fatalf("Register bad: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err == nil || !strings.Contains(err.Error(), "setup boom") {
		t.Fatalf("Start error = %v, want setup boom", err)
	}
	if len(h.AITools().List()) != 0 {
		t.Fatalf("failed start left orphan tools: %+v", h.AITools().List())
	}
	if _, ok := h.Get("a-good"); ok {
		t.Fatal("rolled back plugin instance still present")
	}
}

func TestHostAIToolsReloadInPlaceFailurePreservesOldAndSuccessReplaces(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	version := "v1"
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("reloadable", ScopeAccount),
			ConfigSchema: []ConfigField{
				{Key: "fail", Type: ConfigTypeBool, Default: false},
			},
			Setup: func(pctx *Context) (any, error) {
				tool, exec := aiToolTestEvent("tool")
				if err := pctx.AITools.Register(tool, exec); err != nil {
					return nil, err
				}
				return &struct{ V string }{V: version}, nil
			},
			Reload: func(prev any, pctx *Context) (any, error) {
				fail, _ := pctx.Config["fail"].(bool)
				tool, _ := aiToolTestEvent("tool")
				exec := coreai.ToolExecutorFunc(func(_ context.Context, _ jsonx.RawMessage) (string, error) {
					if fail {
						return "v2-failed", nil
					}
					return "v2", nil
				})
				if err := pctx.AITools.Register(tool, exec); err != nil {
					return nil, err
				}
				if fail {
					return nil, errors.New("reload boom")
				}
				return &struct{ V string }{V: "v2"}, nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{
		Scope: ScopeAccount, Account: &account, Registry: reg,
		Config: map[string]map[string]any{"reloadable": {"fail": false}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	exposed := coreai.PluginToolName("reloadable", "tool")
	auth := aiToolTestAuthorizer("ai.tool.tool")
	if !h.AITools().Has(exposed) {
		t.Fatal("initial tool missing")
	}
	out, err := h.AITools().ExecuteResult(ctx, exposed, nil, auth)
	if err != nil || out.Content != "tool:{}" {
		t.Fatalf("initial tool = (%q, %v), want tool:{}", out.Content, err)
	}

	// 失败 Reload：暂存的 v2 注册不发布，旧工具保留且可调用。
	if err := h.ReloadPluginConfig(ctx, "reloadable", map[string]any{"fail": true}); err == nil || !strings.Contains(err.Error(), "reload boom") {
		t.Fatalf("failed ReloadPluginConfig error = %v", err)
	}
	if !h.AITools().Has(exposed) {
		t.Fatalf("failed reload lost old tool: %+v", h.AITools().List())
	}
	out, err = h.AITools().ExecuteResult(ctx, exposed, nil, auth)
	if err != nil {
		t.Fatalf("old tool after failed reload: %v", err)
	}
	if strings.Contains(out.Content, "v2-failed") {
		t.Fatalf("failed reload published staged handler: %q", out.Content)
	}

	// 成功 Reload：原子替换为 v2 handler。
	if err := h.ReloadPluginConfig(ctx, "reloadable", map[string]any{"fail": false}); err != nil {
		t.Fatalf("ReloadPluginConfig success: %v", err)
	}
	if !h.AITools().Has(exposed) {
		t.Fatalf("tool missing after successful reload: %+v", h.AITools().List())
	}
	out, err = h.AITools().ExecuteResult(ctx, exposed, nil, auth)
	if err != nil || out.Content != "v2" {
		t.Fatalf("reloaded tool = (%q, %v), want v2", out.Content, err)
	}
	_ = h.Stop(ctx)
}

func TestHostAIToolsFailedTeardownReloadRestoresOldToolWithoutOrphan(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	var setupAttempts atomic.Int32
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("restorep", ScopeAccount),
			Setup: func(pctx *Context) (any, error) {
				attempt := setupAttempts.Add(1)
				switch {
				case attempt == 1 || attempt >= 3:
					tool, _ := aiToolTestEvent("stable")
					if err := pctx.AITools.Register(tool, coreai.ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
						return "stable", nil
					})); err != nil {
						return nil, err
					}
					return "stable-instance", nil
				default:
					tool, _ := aiToolTestEvent("orphan")
					if err := pctx.AITools.Register(tool, coreai.ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
						return "orphan", nil
					})); err != nil {
						return nil, err
					}
					return nil, errors.New("new setup boom")
				}
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	// 无 Reload 钩子走 Teardown + Setup；第二次 Setup 失败后 Host 应恢复旧插件（第三次 Setup）。
	if err := h.ReloadPlugin(ctx, "restorep"); err != nil {
		t.Fatalf("ReloadPlugin should restore old plugin: %v", err)
	}
	if setupAttempts.Load() != 3 {
		t.Fatalf("setup attempts = %d, want 3", setupAttempts.Load())
	}
	if !h.AITools().Has(coreai.PluginToolName("restorep", "stable")) {
		t.Fatalf("stable tool lost after restored reload: %+v", h.AITools().List())
	}
	if h.AITools().Has(coreai.PluginToolName("restorep", "orphan")) {
		t.Fatalf("orphan tool left after failed reload: %+v", h.AITools().List())
	}
	out, err := h.AITools().ExecuteResult(ctx, coreai.PluginToolName("restorep", "stable"), nil, aiToolTestAuthorizer("ai.tool.stable"))
	if err != nil || out.Content != "stable" {
		t.Fatalf("restored tool = (%+v, %v)", out, err)
	}
	_ = h.Stop(ctx)
}

func TestHostAIToolsEnableFailureLeavesNoOrphanAndRetries(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	var attempts atomic.Int32
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("toggle", ScopeAccount),
			Setup: func(pctx *Context) (any, error) {
				if attempts.Add(1) == 1 {
					tool, exec := aiToolTestEvent("orphan")
					if err := pctx.AITools.Register(tool, exec); err != nil {
						return nil, err
					}
					return nil, errors.New("enable boom")
				}
				tool, exec := aiToolTestEvent("good")
				if err := pctx.AITools.Register(tool, exec); err != nil {
					return nil, err
				}
				return "ok", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{
		Scope: ScopeAccount, Account: &account, Registry: reg,
		Disabled: map[string]bool{"toggle": true},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start disabled: %v", err)
	}
	if len(h.AITools().List()) != 0 {
		t.Fatalf("disabled plugin exposed tools: %+v", h.AITools().List())
	}
	if err := h.EnablePlugin(ctx, "toggle"); err == nil || !strings.Contains(err.Error(), "enable boom") {
		t.Fatalf("EnablePlugin error = %v", err)
	}
	if len(h.AITools().List()) != 0 {
		t.Fatalf("failed enable left orphan tools: %+v", h.AITools().List())
	}
	if !h.Disabled("toggle") {
		t.Fatal("failed enable did not keep plugin disabled")
	}
	if err := h.EnablePlugin(ctx, "toggle"); err != nil {
		t.Fatalf("EnablePlugin retry: %v", err)
	}
	if !h.AITools().Has(coreai.PluginToolName("toggle", "good")) {
		t.Fatalf("retry enable missing tool: %+v", h.AITools().List())
	}
	if h.AITools().Has(coreai.PluginToolName("toggle", "orphan")) {
		t.Fatalf("failed enable orphan survived: %+v", h.AITools().List())
	}
	_ = h.Stop(ctx)
}

func TestHostAIToolsNamespacingConflictAndLiveRegisterUnregister(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	var registrar *AIToolRegistrar
	if err := reg.Register(aiToolTestFactory("alpha", func(pctx *Context) (any, error) {
		registrar = pctx.AITools
		tool, exec := aiToolTestEvent("lookup")
		if err := pctx.AITools.Register(tool, exec); err != nil {
			return nil, err
		}
		return "alpha", nil
	})); err != nil {
		t.Fatalf("Register alpha: %v", err)
	}
	if err := reg.Register(aiToolTestFactory("beta", func(pctx *Context) (any, error) {
		tool, exec := aiToolTestEvent("lookup")
		if err := pctx.AITools.Register(tool, exec); err != nil {
			return nil, err
		}
		return "beta", nil
	})); err != nil {
		t.Fatalf("Register beta: %v", err)
	}
	// 两个插件名清洗后碰撞（a.b 与 a_b 都得到 plugin_a_b_c）；冲突在 Enable 时拒绝并保留旧工具。
	if err := reg.Register(aiToolTestFactory("a_b", func(pctx *Context) (any, error) {
		tool, exec := aiToolTestEvent("c")
		if err := pctx.AITools.Register(tool, exec); err != nil {
			return nil, err
		}
		return "a_b", nil
	})); err != nil {
		t.Fatalf("Register a_b: %v", err)
	}
	if err := reg.Register(aiToolTestFactory("a.b", func(pctx *Context) (any, error) {
		tool, exec := aiToolTestEvent("c")
		if err := pctx.AITools.Register(tool, exec); err != nil {
			return nil, err
		}
		return "a.b", nil
	})); err != nil {
		t.Fatalf("Register a.b: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{
		Scope: ScopeAccount, Account: &account, Registry: reg,
		Disabled: map[string]bool{"a.b": true},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	alphaName := coreai.PluginToolName("alpha", "lookup")
	betaName := coreai.PluginToolName("beta", "lookup")
	if !h.AITools().Has(alphaName) || !h.AITools().Has(betaName) || alphaName == betaName {
		t.Fatalf("namespaced tools = %+v", h.AITools().List())
	}
	out, err := h.AITools().ExecuteResult(ctx, alphaName, nil, aiToolTestAuthorizer("ai.tool.lookup"))
	if err != nil || out.Content != "lookup:{}" {
		t.Fatalf("alpha lookup = (%q, %v), want lookup:{}", out.Content, err)
	}

	if err := h.EnablePlugin(ctx, "a.b"); err == nil || (!errors.Is(err, ErrExtensionConflict) && !errors.Is(err, coreai.ErrToolConflict)) {
		t.Fatalf("conflicting EnablePlugin error = %v", err)
	}
	exposedCollision := coreai.PluginToolName("a_b", "c")
	if !h.AITools().Has(exposedCollision) {
		t.Fatalf("existing owner tool lost after conflict: %+v", h.AITools().List())
	}
	if h.Disabled("a.b") == false {
		t.Fatal("conflicting plugin should stay disabled")
	}
	// 冲突插件的暂存工具不得出现（同一暴露名仍属于 a_b handler）。
	collisionOut, err := h.AITools().ExecuteResult(ctx, exposedCollision, nil, aiToolTestAuthorizer("ai.tool.c"))
	if err != nil || !strings.HasPrefix(collisionOut.Content, "c:") {
		t.Fatalf("existing collision tool = (%+v, %v)", collisionOut, err)
	}

	// 同一生命周期重复注册同名工具返回冲突且原工具仍可用。
	tool, exec := aiToolTestEvent("lookup")
	if err := registrar.Register(tool, exec); !errors.Is(err, ErrExtensionDuplicate) || !errors.Is(err, coreai.ErrToolConflict) {
		t.Fatalf("duplicate Register error = %v", err)
	}
	if !h.AITools().Has(alphaName) {
		t.Fatal("duplicate register removed original tool")
	}

	// 提交后 Register/Unregister 即时生效，Unregister 幂等。
	extraTool, extraExec := aiToolTestEvent("extra")
	if err := registrar.Register(extraTool, extraExec); err != nil {
		t.Fatalf("live Register: %v", err)
	}
	extraName := coreai.PluginToolName("alpha", "extra")
	if !h.AITools().Has(extraName) {
		t.Fatalf("live registered tool missing: %+v", h.AITools().List())
	}
	if err := registrar.Unregister("extra"); err != nil {
		t.Fatalf("live Unregister: %v", err)
	}
	if h.AITools().Has(extraName) {
		t.Fatalf("live unregistered tool still present: %+v", h.AITools().List())
	}
	if err := registrar.Unregister("extra"); err != nil {
		t.Fatalf("idempotent Unregister: %v", err)
	}
	if err := registrar.Unregister("never"); err != nil {
		t.Fatalf("missing Unregister: %v", err)
	}
	// 超过每插件上限被拒绝且不影响既有工具。
	for i := range coreai.MaxToolsPerOwner - 1 {
		bulkTool, bulkExec := aiToolTestEvent("bulk" + strings.Repeat("x", i%3) + string(rune('a'+i%26)) + string(rune('A'+i/26)))
		if err := registrar.Register(bulkTool, bulkExec); err != nil {
			t.Fatalf("bulk register %d: %v", i, err)
		}
	}
	overflowTool, overflowExec := aiToolTestEvent("overflow")
	if err := registrar.Register(overflowTool, overflowExec); !errors.Is(err, ErrExtensionInvalid) {
		t.Fatalf("over-limit Register error = %v, want ErrExtensionInvalid", err)
	}
	if !h.AITools().Has(alphaName) {
		t.Fatal("over-limit register changed existing tools")
	}
	_ = h.Stop(ctx)
}

type aiToolTestBarrier struct {
	started  chan struct{}
	finished chan struct{}
	once     sync.Once
}

func (b *aiToolTestBarrier) executor() coreai.ToolExecutor {
	return coreai.ToolExecutorFunc(func(ctx context.Context, _ jsonx.RawMessage) (string, error) {
		b.once.Do(func() { close(b.started) })
		<-ctx.Done()
		close(b.finished)
		return "", ctx.Err()
	})
}

func TestHostAIToolsDisableAndReloadCancelInFlightCalls(t *testing.T) {
	// #729：在途工具调用取消与 Reload 代次检查在 synctest 气泡内验证。
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		reg := NewRegistry()
		barriers := make(chan *aiToolTestBarrier, 4)
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("blocker", ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					barrier := &aiToolTestBarrier{started: make(chan struct{}), finished: make(chan struct{})}
					barriers <- barrier
					tool := coreai.Tool{Name: "block", Permission: "ai.tool.block"}
					if err := pctx.AITools.Register(tool, barrier.executor()); err != nil {
						return nil, err
					}
					return "blocker", nil
				},
				Reload: func(prev any, pctx *Context) (any, error) {
					tool := coreai.Tool{Name: "block", Permission: "ai.tool.block"}
					exec := coreai.ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
						return "new-handler", nil
					})
					if err := pctx.AITools.Register(tool, exec); err != nil {
						return nil, err
					}
					return prev, nil
				},
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		account := identityForTest()
		h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		if err := h.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		firstBarrier := <-barriers
		exposed := coreai.PluginToolName("blocker", "block")
		t.Cleanup(func() { _ = h.Stop(context.Background()) })

		errCh := make(chan error, 1)
		go func() {
			_, err := h.AITools().ExecuteResult(ctx, exposed, nil, aiToolTestAuthorizer("ai.tool.block"))
			errCh <- err
		}()
		waitPluginSignal(t, firstBarrier.started, "tool handler started")
		if err := h.DisablePlugin(ctx, "blocker"); err != nil {
			t.Fatalf("DisablePlugin: %v", err)
		}
		select {
		case err := <-errCh:
			if !errors.Is(err, coreai.ErrToolNotFound) {
				t.Fatalf("in-flight disable error = %v, want ErrToolNotFound", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("in-flight call did not return after DisablePlugin")
		}
		waitPluginSignal(t, firstBarrier.finished, "handler canceled on disable")
		if h.AITools().Has(exposed) {
			t.Fatal("tool still present after DisablePlugin")
		}

		// 重新启用并验证 Reload 原地替换也会取消旧代次调用、拒绝旧结果。
		if err := h.EnablePlugin(ctx, "blocker"); err != nil {
			t.Fatalf("EnablePlugin: %v", err)
		}
		secondBarrier := <-barriers
		errCh2 := make(chan error, 1)
		go func() {
			_, err := h.AITools().ExecuteResult(ctx, exposed, nil, aiToolTestAuthorizer("ai.tool.block"))
			errCh2 <- err
		}()
		waitPluginSignal(t, secondBarrier.started, "second tool handler started")
		if err := h.ReloadPlugin(ctx, "blocker"); err != nil {
			t.Fatalf("ReloadPlugin: %v", err)
		}
		select {
		case err := <-errCh2:
			if !errors.Is(err, coreai.ErrToolNotFound) {
				t.Fatalf("in-flight reload error = %v, want ErrToolNotFound", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("in-flight call did not return after ReloadPlugin")
		}
		waitPluginSignal(t, secondBarrier.finished, "handler canceled on reload")
		out, err := h.AITools().ExecuteResult(ctx, exposed, nil, aiToolTestAuthorizer("ai.tool.block"))
		if err != nil || out.Content != "new-handler" {
			t.Fatalf("reloaded handler = (%+v, %v)", out, err)
		}
	})
}

func waitPluginSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestHostAIToolsLateSetupTimeoutLeavesNoOrphan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		reg := NewRegistry()
		started := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseNow := func() { releaseOnce.Do(func() { close(release) }) }
		lateErr := make(chan error, 1)
		if err := reg.Register(aiToolTestFactory("slow", func(pctx *Context) (any, error) {
			tool, exec := aiToolTestEvent("staged")
			if err := pctx.AITools.Register(tool, exec); err != nil {
				return nil, err
			}
			close(started)
			<-release
			lateTool, lateExec := aiToolTestEvent("late")
			lateErr <- pctx.AITools.Register(lateTool, lateExec)
			return "slow", nil
		})); err != nil {
			t.Fatalf("Register: %v", err)
		}
		hooks, cancels := manualTimeoutHook()
		account := identityForTest()
		h, err := newHostWithHooks(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg}, hooks)
		if err != nil {
			t.Fatalf("newHostWithHooks: %v", err)
		}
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
		startErr := make(chan error, 1)
		go func() { startErr <- h.Start(ctx) }()
		waitPluginSignal(t, started, "slow setup started")
		cancel := <-cancels
		cancel()
		select {
		case err := <-startErr:
			if err == nil || !errors.Is(err, context.Canceled) {
				t.Fatalf("Start timeout error = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Start did not time out")
		}
		if len(h.AITools().List()) != 0 {
			t.Fatalf("timed out setup exposed staged tool: %+v", h.AITools().List())
		}
		releaseNow()
		select {
		case err := <-lateErr:
			if !errors.Is(err, ErrExtensionClosed) {
				t.Fatalf("late Register error = %v, want ErrExtensionClosed", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("late setup did not finish")
		}
		if len(h.AITools().List()) != 0 {
			t.Fatalf("late registration leaked tool: %+v", h.AITools().List())
		}
	})
}
