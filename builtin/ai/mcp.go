package ai

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

type mcpRefreshMask uint8

const (
	mcpRefreshTools mcpRefreshMask = 1 << iota
	mcpRefreshResources
	mcpRefreshPrompts
	mcpRefreshAll = mcpRefreshTools | mcpRefreshResources | mcpRefreshPrompts
)

// mcpRuntime 管理一个 MCP 服务器的客户端、元数据缓存与刷新 worker。
type mcpRuntime struct {
	plugin     *Plugin
	cfg        mcpServerConfig
	client     *coreai.MCPClient
	refreshCh  chan struct{}
	refreshMu  sync.Mutex
	refreshSet mcpRefreshMask

	cacheMu   sync.RWMutex
	tools     []coreai.MCPTool
	resources []coreai.MCPResource
	templates []coreai.MCPResourceTemplate
	prompts   []coreai.MCPPrompt

	// registered 是当前注册表中属于本服务器的暴露工具名；由
	// Plugin.mcpRegistryMu 保护。
	registered []string
}

type mcpDiscoveryResult struct {
	runtime *mcpRuntime
	tools   []coreai.MCPTool
}

// resourcesListNeeded 报告是否需要 resources/list（显式资源允许或按名暴露）。
func (r *mcpRuntime) resourcesListNeeded() bool {
	if r == nil {
		return false
	}
	if len(r.cfg.resources.Allow) > 0 {
		return true
	}
	for _, entry := range r.cfg.resources.Expose {
		if strings.TrimSpace(entry.Name) != "" {
			return true
		}
	}
	return false
}

func (r *mcpRuntime) templatesEnabled() bool {
	return r != nil && len(r.cfg.resources.AllowTemplates) > 0
}

func (r *mcpRuntime) resourcesEnabled() bool {
	return r != nil && (r.resourcesListNeeded() || r.templatesEnabled())
}

func (r *mcpRuntime) promptsEnabled() bool {
	return r != nil && len(r.cfg.prompts.Allow) > 0
}

func (r *mcpRuntime) enabledRefreshMask() mcpRefreshMask {
	var mask mcpRefreshMask
	if r == nil {
		return mask
	}
	mask |= mcpRefreshTools
	if r.resourcesEnabled() {
		mask |= mcpRefreshResources
	}
	if r.promptsEnabled() {
		mask |= mcpRefreshPrompts
	}
	return mask
}

func (r *mcpRuntime) toolsSnapshot() []coreai.MCPTool {
	r.cacheMu.RLock()
	defer r.cacheMu.RUnlock()
	return append([]coreai.MCPTool(nil), r.tools...)
}

func (r *mcpRuntime) setTools(tools []coreai.MCPTool) {
	r.cacheMu.Lock()
	r.tools = append([]coreai.MCPTool(nil), tools...)
	r.cacheMu.Unlock()
}

func (r *mcpRuntime) resourceSnapshot() ([]coreai.MCPResource, []coreai.MCPResourceTemplate) {
	r.cacheMu.RLock()
	defer r.cacheMu.RUnlock()
	return append([]coreai.MCPResource(nil), r.resources...), append([]coreai.MCPResourceTemplate(nil), r.templates...)
}

func (r *mcpRuntime) setResourceCache(resources []coreai.MCPResource, templates []coreai.MCPResourceTemplate) {
	r.cacheMu.Lock()
	r.resources = append([]coreai.MCPResource(nil), resources...)
	r.templates = append([]coreai.MCPResourceTemplate(nil), templates...)
	r.cacheMu.Unlock()
}

func (r *mcpRuntime) promptSnapshot() []coreai.MCPPrompt {
	r.cacheMu.RLock()
	defer r.cacheMu.RUnlock()
	return append([]coreai.MCPPrompt(nil), r.prompts...)
}

func (r *mcpRuntime) setPromptCache(prompts []coreai.MCPPrompt) {
	r.cacheMu.Lock()
	r.prompts = append([]coreai.MCPPrompt(nil), prompts...)
	r.cacheMu.Unlock()
}

func (r *mcpRuntime) resourceURIByName(name string) string {
	r.cacheMu.RLock()
	defer r.cacheMu.RUnlock()
	for _, resource := range r.resources {
		if resource.Name == name {
			return resource.URI
		}
	}
	return ""
}

// setupMCP 在插件 Setup 期间并发发现所有配置的 MCP 服务器（每个请求仍受
// 单服务器超时约束），失败的服务器只记录警告、不影响其他服务器或插件启动。
// 初始化成功后再按配置顺序原子注册工具并启动刷新 worker。
func (p *Plugin) setupMCP(ctx context.Context, cfg pluginConfig) {
	if p == nil || len(cfg.mcp.servers) == 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	mcpCtx, cancel := context.WithCancel(context.Background())
	p.mcpMu.Lock()
	p.mcpCtx = mcpCtx
	p.mcpCancel = cancel
	p.mcpMu.Unlock()

	results := make([]mcpDiscoveryResult, len(cfg.mcp.servers))
	var wg sync.WaitGroup
	for i, server := range cfg.mcp.servers {
		results[i].runtime = &mcpRuntime{
			plugin:    p,
			cfg:       server,
			refreshCh: make(chan struct{}, 1),
		}
		wg.Add(1)
		go func(i int, r *mcpRuntime) {
			defer wg.Done()
			tools, ok := p.discoverMCPServer(ctx, cfg, r)
			if !ok {
				results[i].runtime = nil
				return
			}
			results[i].tools = tools
		}(i, results[i].runtime)
	}
	wg.Wait()

	var active []*mcpRuntime
	for i := range results {
		r := results[i].runtime
		if r == nil {
			continue
		}
		if ctx.Err() != nil {
			_ = r.client.Close()
			continue
		}
		count, err := p.replaceMCPTools(r, results[i].tools)
		if err != nil {
			if p.logger != nil {
				p.logger.Warn("ai: mcp tool registration failed", "server", r.cfg.name, "error", p.redactError(err))
			}
			_ = r.client.Close()
			continue
		}
		active = append(active, r)
		if p.logger != nil {
			p.logger.Info("ai: mcp server discovered", "server", r.cfg.name, "tools", count)
		}
	}
	if len(active) == 0 {
		return
	}
	p.mcpMu.Lock()
	p.mcpServers = append(p.mcpServers, active...)
	p.mcpMu.Unlock()
	for _, r := range active {
		p.mcpWG.Add(1)
		go r.run()
	}
}

func (p *Plugin) discoverMCPServer(ctx context.Context, cfg pluginConfig, r *mcpRuntime) ([]coreai.MCPTool, bool) {
	server := r.cfg
	var injectedHTTP *http.Client
	if p.httpClient != nil {
		injectedHTTP = p.httpClient("mcp:" + server.name)
	}
	reconnect := server.effectiveReconnect(cfg.mcp.reconnect)
	reconnectCfg := coreai.MCPReconnectConfig{
		Enabled:     reconnect.enabled,
		MaxAttempts: reconnect.maxAttempts,
		BaseDelay:   reconnect.baseDelay,
		MaxDelay:    reconnect.maxDelay,
		Sleep: func(waitCtx context.Context, d time.Duration) error {
			return p.waitMCPRetry(waitCtx, d)
		},
	}
	mcpCfg := coreai.MCPConfig{
		Name:              server.name,
		Transport:         server.transport,
		URL:               server.url,
		Headers:           server.headers,
		Timeout:           server.timeout,
		AllowInsecureHTTP: server.allowInsecureHTTP,
		Command:           server.command,
		Args:              server.args,
		Env:               server.env,
		EnvAllowlist:      server.envAllowlist,
		Cwd:               server.cwd,
		ProtocolVersion:   server.protocolVersion,
		ClientVersion:     "v2",
		Reconnect:         reconnectCfg,
		MaxResourceBytes:  server.resources.MaxContentBytes,
		MaxResourceLines:  server.resources.MaxLines,
		MaxPromptBytes:    server.prompts.MaxContentBytes,
		MaxPromptLines:    server.prompts.MaxLines,
	}
	if injectedHTTP != nil {
		mcpCfg.HTTPClient = injectedHTTP
	}
	client, err := coreai.NewMCPClient(mcpCfg)
	if err != nil {
		if p.logger != nil {
			p.logger.Warn("ai: mcp server config rejected", "server", server.name, "error", p.redactError(err))
		}
		return nil, false
	}
	r.client = client
	client.SetToolsChangedHandler(func() { r.scheduleRefresh(mcpRefreshTools) })
	if r.resourcesEnabled() {
		client.SetResourcesChangedHandler(func() { r.scheduleRefresh(mcpRefreshResources) })
	}
	if r.promptsEnabled() {
		client.SetPromptsChangedHandler(func() { r.scheduleRefresh(mcpRefreshPrompts) })
	}
	client.SetReconnectHandler(func() { r.scheduleRefresh(mcpRefreshAll) })
	if _, err := client.Initialize(ctx); err != nil {
		if p.logger != nil {
			p.logger.Warn("ai: mcp initialize failed", "server", server.name, "error", p.redactError(err))
		}
		_ = client.Close()
		return nil, false
	}
	tools, err := client.Tools(ctx)
	if err != nil {
		if p.logger != nil {
			p.logger.Warn("ai: mcp tools/list failed", "server", server.name, "error", p.redactError(err))
		}
		_ = client.Close()
		return nil, false
	}
	if r.resourcesEnabled() {
		resources, templates, rerr := p.fetchMCPResourceMetadata(ctx, r)
		if rerr != nil {
			if p.logger != nil && ctx.Err() == nil {
				p.logger.Warn("ai: mcp resources/list failed", "server", server.name, "error", p.redactError(rerr))
			}
		} else {
			r.setResourceCache(resources, templates)
		}
	}
	if r.promptsEnabled() {
		prompts, perr := p.fetchMCPPromptMetadata(ctx, r)
		if perr != nil {
			if p.logger != nil && ctx.Err() == nil {
				p.logger.Warn("ai: mcp prompts/list failed", "server", server.name, "error", p.redactError(perr))
			}
		} else {
			r.setPromptCache(prompts)
		}
	}
	if ctx.Err() != nil {
		_ = client.Close()
		return nil, false
	}
	return tools, true
}

func (p *Plugin) fetchMCPResourceMetadata(ctx context.Context, r *mcpRuntime) ([]coreai.MCPResource, []coreai.MCPResourceTemplate, error) {
	var resources []coreai.MCPResource
	if r.resourcesListNeeded() {
		items, err := r.client.Resources(ctx)
		if err != nil {
			return nil, nil, err
		}
		resources = make([]coreai.MCPResource, 0, len(items))
		for _, item := range items {
			if mcpResourceURIAllowed(r.cfg.resources, item.URI) {
				resources = append(resources, item)
			}
		}
	}
	var templates []coreai.MCPResourceTemplate
	if r.templatesEnabled() {
		items, err := r.client.ResourceTemplates(ctx)
		if err != nil {
			return nil, nil, err
		}
		templates = make([]coreai.MCPResourceTemplate, 0, len(items))
		for _, item := range items {
			if mcpResourceTemplateAllowed(r.cfg.resources, item.URITemplate) {
				templates = append(templates, item)
			}
		}
	}
	return resources, templates, nil
}

func (p *Plugin) fetchMCPPromptMetadata(ctx context.Context, r *mcpRuntime) ([]coreai.MCPPrompt, error) {
	items, err := r.client.Prompts(ctx)
	if err != nil {
		return nil, err
	}
	prompts := make([]coreai.MCPPrompt, 0, len(items))
	for _, item := range items {
		if mcpPromptAllowed(r.cfg.prompts, item.Name) {
			prompts = append(prompts, item)
		}
	}
	return prompts, nil
}

// scheduleRefresh 合并刷新信号（位集合+单槽通知）；在插件关闭后是安全的空操作。
func (r *mcpRuntime) scheduleRefresh(kind mcpRefreshMask) {
	if r == nil || r.plugin == nil || kind == 0 {
		return
	}
	ctx := r.plugin.mcpContext()
	if ctx == nil || ctx.Err() != nil {
		return
	}
	r.refreshMu.Lock()
	r.refreshSet |= kind
	r.refreshMu.Unlock()
	select {
	case r.refreshCh <- struct{}{}:
	default:
	}
}

func (r *mcpRuntime) takeRefresh() mcpRefreshMask {
	r.refreshMu.Lock()
	defer r.refreshMu.Unlock()
	mask := r.refreshSet
	r.refreshSet = 0
	return mask
}

func (p *Plugin) mcpContext() context.Context {
	if p == nil {
		return nil
	}
	p.mcpMu.Lock()
	defer p.mcpMu.Unlock()
	return p.mcpCtx
}

func (p *Plugin) setMCPRetryWait(fn func(context.Context, time.Duration) error) {
	if p == nil {
		return
	}
	p.mcpMu.Lock()
	p.mcpRetryWait = fn
	p.mcpMu.Unlock()
}

func (p *Plugin) waitMCPRetry(ctx context.Context, d time.Duration) error {
	if p == nil {
		return coreai.WaitRetry(ctx, d)
	}
	p.mcpMu.Lock()
	fn := p.mcpRetryWait
	p.mcpMu.Unlock()
	if fn != nil {
		return fn(ctx, d)
	}
	return coreai.WaitRetry(ctx, d)
}

func (r *mcpRuntime) run() {
	p := r.plugin
	defer p.mcpWG.Done()
	ctx := p.mcpContext()
	if ctx == nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.refreshCh:
			mask := r.takeRefresh() & r.enabledRefreshMask()
			if mask != 0 {
				p.refreshMCPServer(ctx, r, mask)
			}
		}
	}
}

func (p *Plugin) setMCPRefreshHook(hook func(string, mcpRefreshMask)) {
	if p == nil {
		return
	}
	p.mcpMu.Lock()
	p.mcpRefreshHook = hook
	p.mcpMu.Unlock()
}

func (p *Plugin) notifyMCPRefresh(server string, kind mcpRefreshMask) {
	if p == nil || kind == 0 {
		return
	}
	p.mcpMu.Lock()
	hook := p.mcpRefreshHook
	p.mcpMu.Unlock()
	if hook != nil {
		hook(server, kind)
	}
}

func (p *Plugin) refreshMCPServer(ctx context.Context, r *mcpRuntime, mask mcpRefreshMask) {
	if ctx.Err() != nil || r == nil || r.client == nil {
		return
	}
	if mask&mcpRefreshTools != 0 {
		tools, err := r.client.Tools(ctx)
		if err != nil {
			if ctx.Err() == nil && p.logger != nil {
				p.logger.Warn("ai: mcp tools refresh failed", "server", r.cfg.name, "error", p.redactError(err))
			}
		} else {
			count, rerr := p.replaceMCPTools(r, tools)
			if rerr != nil {
				if p.logger != nil {
					p.logger.Warn("ai: mcp tools refresh failed", "server", r.cfg.name, "error", p.redactError(rerr))
				}
			} else if p.logger != nil {
				p.logger.Info("ai: mcp tools refreshed", "server", r.cfg.name, "tools", count)
			}
		}
		p.notifyMCPRefresh(r.cfg.name, mcpRefreshTools)
	}
	if mask&mcpRefreshResources != 0 {
		if err := p.refreshMCPResources(ctx, r); err != nil {
			if ctx.Err() == nil && p.logger != nil {
				p.logger.Warn("ai: mcp resources refresh failed", "server", r.cfg.name, "error", p.redactError(err))
			}
		} else if p.logger != nil {
			p.logger.Info("ai: mcp resources refreshed", "server", r.cfg.name)
		}
		p.notifyMCPRefresh(r.cfg.name, mcpRefreshResources)
	}
	if mask&mcpRefreshPrompts != 0 {
		if err := p.refreshMCPPrompts(ctx, r); err != nil {
			if ctx.Err() == nil && p.logger != nil {
				p.logger.Warn("ai: mcp prompts refresh failed", "server", r.cfg.name, "error", p.redactError(err))
			}
		} else if p.logger != nil {
			p.logger.Info("ai: mcp prompts refreshed", "server", r.cfg.name)
		}
		p.notifyMCPRefresh(r.cfg.name, mcpRefreshPrompts)
	}
}

func (p *Plugin) refreshMCPResources(ctx context.Context, r *mcpRuntime) error {
	oldResources, oldTemplates := r.resourceSnapshot()
	resources, templates, err := p.fetchMCPResourceMetadata(ctx, r)
	if err != nil {
		return err
	}
	r.setResourceCache(resources, templates)
	if _, err := p.replaceMCPTools(r, r.toolsSnapshot()); err != nil {
		r.setResourceCache(oldResources, oldTemplates)
		return err
	}
	return nil
}

func (p *Plugin) refreshMCPPrompts(ctx context.Context, r *mcpRuntime) error {
	prompts, err := p.fetchMCPPromptMetadata(ctx, r)
	if err != nil {
		return err
	}
	r.setPromptCache(prompts)
	return nil
}

func (p *Plugin) toolAllowedName(name string) bool {
	if p == nil {
		return false
	}
	if len(p.tools.allowed) > 0 && !slices.Contains(p.tools.allowed, name) {
		return false
	}
	return true
}

func (p *Plugin) toolPermissionFor(name, fallback string) string {
	if p != nil && p.tools.permissions != nil {
		if permission := strings.TrimSpace(p.tools.permissions[name]); permission != "" {
			return permission
		}
	}
	return fallback
}

// replaceMCPTools 在插件注册表锁内规划并原子替换单个服务器的工具集合
// （远程工具 + 显式 opt-in 暴露的只读资源工具）；失败保留旧集合。
func (p *Plugin) replaceMCPTools(r *mcpRuntime, tools []coreai.MCPTool) (int, error) {
	p.mcpRegistryMu.Lock()
	defer p.mcpRegistryMu.Unlock()

	old := append([]string(nil), r.registered...)
	oldSet := make(map[string]bool, len(old))
	for _, name := range old {
		oldSet[name] = true
	}
	used := make(map[string]bool)
	if p.registry != nil {
		for _, tool := range p.registry.List() {
			if !oldSet[tool.Name] {
				used[tool.Name] = true
			}
		}
	}
	sorted := append([]coreai.MCPTool(nil), tools...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Name != sorted[j].Name {
			return sorted[i].Name < sorted[j].Name
		}
		return sorted[i].Description < sorted[j].Description
	})
	registrations := make([]coreai.ToolRegistration, 0, len(sorted)+len(r.cfg.resources.Expose))
	newNames := make([]string, 0, len(sorted)+len(r.cfg.resources.Expose))
	for _, tool := range sorted {
		if !r.cfg.toolAllowed(tool.Name) {
			continue
		}
		spec := tool.AsTool(r.cfg.name)
		exposed := uniqueMCPToolName(spec.Name, used)
		if !p.toolAllowedName(exposed) {
			continue
		}
		spec.Name = exposed
		spec.Permission = p.toolPermissionFor(exposed, spec.Permission)
		registrations = append(registrations, coreai.ToolRegistration{
			Tool:     spec,
			Executor: r.client.ToolExecutor(tool.Name),
		})
		newNames = append(newNames, exposed)
		used[exposed] = true
	}
	resources, _ := r.resourceSnapshot()
	for _, entry := range r.cfg.resources.Expose {
		entryCopy := entry
		uri := resourceExposeEntryURI(entryCopy, resources)
		if uri == "" || !mcpResourceURIAllowed(r.cfg.resources, uri) {
			continue
		}
		alias := resourceExposeAlias(entryCopy)
		exposed := uniqueMCPToolName(resourceExposeToolName(r.cfg.name, entryCopy), used)
		if !p.toolAllowedName(exposed) {
			continue
		}
		description := strings.TrimSpace(entryCopy.Description)
		if description == "" {
			description = resourceExposeEntryDescription(entryCopy, resources, uri)
		}
		spec := coreai.Tool{
			Name:        exposed,
			Description: p.redact(truncateRunes(description, 512)),
			Schema:      jsonx.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
			Permission:  p.toolPermissionFor(exposed, coreai.ToolPermission("mcp."+r.cfg.name, "resource."+alias)),
		}
		registrations = append(registrations, coreai.ToolRegistration{
			Tool: spec,
			Executor: coreai.ToolExecutorFunc(func(ctx context.Context, _ jsonx.RawMessage) (string, error) {
				return p.executeMCPResourceTool(ctx, r, entryCopy)
			}),
		})
		newNames = append(newNames, exposed)
		used[exposed] = true
	}
	if p.registry == nil {
		return 0, fmt.Errorf("ai: tool registry is not initialized")
	}
	if err := p.registry.Replace(old, registrations); err != nil {
		return 0, err
	}
	r.registered = newNames
	r.setTools(tools)
	return len(newNames), nil
}

func resourceExposeEntryURI(entry mcpResourceExposeConfig, resources []coreai.MCPResource) string {
	if uri := strings.TrimSpace(entry.URI); uri != "" {
		return uri
	}
	name := strings.TrimSpace(entry.Name)
	for _, resource := range resources {
		if resource.Name == name {
			return resource.URI
		}
	}
	return ""
}

func resourceExposeEntryDescription(entry mcpResourceExposeConfig, resources []coreai.MCPResource, uri string) string {
	if name := strings.TrimSpace(entry.Name); name != "" {
		for _, resource := range resources {
			if resource.Name != name {
				continue
			}
			if desc := strings.TrimSpace(resource.Description); desc != "" {
				return desc
			}
			if title := strings.TrimSpace(resource.Title); title != "" {
				return title
			}
			return "读取 MCP 资源 " + resource.Name
		}
	}
	if title := strings.TrimSpace(entry.Name); title != "" {
		return "读取 MCP 资源 " + title
	}
	return "读取 MCP 资源 " + uri
}

// uniqueMCPToolName 在已占用集合中为工具分配确定性的唯一暴露名：基础名冲突时
// 依次追加 _2、_3…（仍受 128 字符上限约束）。
func uniqueMCPToolName(base string, used map[string]bool) string {
	if len(base) > 128 {
		base = base[:128]
	}
	if !used[base] {
		return base
	}
	for n := 2; n <= 1000000; n++ {
		suffix := "_" + strconv.Itoa(n)
		prefix := base
		if len(prefix)+len(suffix) > 128 {
			prefix = prefix[:128-len(suffix)]
		}
		candidate := prefix + suffix
		if !used[candidate] {
			return candidate
		}
	}
	return base
}

// Close 关闭所有 MCP 客户端、停止会话保留清理循环与进行中请求，并等待刷新
// worker 退出；作为 io.Closer 由插件 Host 在 Teardown/Disable/Reload/Stop 时调用。
// 非优雅关闭（Disable/失败清理）会取消全部待审批并持久化 canceled 状态。
func (p *Plugin) Close() error {
	return p.close(false)
}

// CloseGraceful 在宿主优雅 Stop/Reload 时替代 Close：保留已持久化的待审批请求，
// 使 rolling upgrade/重启后仍可由新实例恢复点击处理（#559）；其它资源照常关闭。
func (p *Plugin) CloseGraceful() error {
	return p.close(true)
}

func (p *Plugin) close(graceful bool) error {
	if p == nil {
		return nil
	}
	p.mcpCloseOnce.Do(func() {
		p.stopCleanupLoop()
		if !graceful {
			p.cancelAllApprovals()
		}
		p.unregisterApprovalTokenHandlers()
		p.cancelAllActiveRuns()
		p.mcpMu.Lock()
		servers := append([]*mcpRuntime(nil), p.mcpServers...)
		p.mcpServers = nil
		cancel := p.mcpCancel
		p.mcpCancel = nil
		p.mcpCtx = nil
		p.mcpMu.Unlock()
		if cancel != nil {
			cancel()
		}
		for _, r := range servers {
			if r != nil && r.client != nil {
				_ = r.client.Close()
			}
		}
		p.mcpWG.Wait()
		p.mcpRegistryMu.Lock()
		var remove []string
		for _, r := range servers {
			if r == nil {
				continue
			}
			remove = append(remove, r.registered...)
			r.registered = nil
			r.setResourceCache(nil, nil)
			r.setPromptCache(nil)
			r.setTools(nil)
		}
		if p.registry != nil && len(remove) > 0 {
			_ = p.registry.Replace(remove, nil)
		}
		p.mcpRegistryMu.Unlock()
	})
	return nil
}

// 编译期断言插件实例实现 io.Closer（Host Teardown 自动调用）。
var _ interface{ Close() error } = (*Plugin)(nil)
