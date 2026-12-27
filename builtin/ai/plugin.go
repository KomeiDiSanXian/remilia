// Package ai 是 v2 的账号级 AI 插件（#188）。
//
// 它把框架包 ai 的 Provider/Tool/MCP/KnowledgeBase 组装成 /ai 命令：
// 消息历史来自 messagelog 的 RecentHistory 服务，工具调用逐次经过
// engine.Authorizer（ai.use / admin / ai.tool.<server>.<name>），知识库
// 落在注入的 state.Store（或 kb.backend=file 的 filestore）。
//
// 默认不启用：只有显式配置 plugins.ai.provider 才会注册命令。provider=echo
// 完全离线；provider=openai 只访问配置的兼容端点。离线回放强制使用 echo，
// 且不连接任何 MCP 服务器。
package ai

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/messagelog"
	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const (
	permissionUse      = "ai.use"
	permissionAdmin    = "admin"
	kbSearchToolName   = "kb_search"
	kbSearchPermission = "ai.tool.kb.search"
)

// Plugin 是账号级 AI 插件实例。
type Plugin struct {
	enabled      bool
	provider     coreai.Provider
	providerName string
	model        string
	modelMu      sync.RWMutex

	maxTokens       int
	historyLimit    int
	historyChats    []string
	systemPrompt    string
	maxToolRounds   int
	stream          bool
	reasoningEffort string
	contentLimits   coreai.ContentLimits
	tools           toolsConfig
	// streamSupported 表示当前账号平台声明了原生流式能力；否则只发送最终
	// 快照（transport.StreamFallback 也会丢弃非 Final 分片）。
	streamSupported bool

	// timeout 用于预算预留过期时间（崩溃/挂起预留自动释放）。
	timeout  time.Duration
	retry    retryConfig
	registry *coreai.Registry
	kb       *coreai.KnowledgeBase
	media    media.Store

	engine     *engine.Engine
	store      state.Store
	audit      func(plugin.AuditRecord)
	logger     *slog.Logger
	now        func() time.Time
	httpClient func(string) *http.Client
	// retryWait 可在测试中注入确定性等待，替换生产计时器退避。
	retryWait func(ctx context.Context, d time.Duration) error
	// mcpRetryWait 可在测试中注入 MCP 重连等待；在 Setup 期间通过闭包捕获，
	// 运行期重连读取当前值。
	mcpRetryWait func(ctx context.Context, d time.Duration) error

	redactor *secretRedactor

	history        historyProvider
	resolveHistory func() historyProvider

	// 会话记忆、每会话策略与预算（#434）。
	sessionCfg      sessionConfig
	sessions        *SessionStore
	policies        *PolicyStore
	budgets         *BudgetStore
	quotaCfg        accountQuotaConfig
	quotas          *AccountQuotaStore
	cleanupInterval time.Duration
	cleanupStop     chan struct{}
	cleanupDone     chan struct{}
	cleanupStopOnce sync.Once
	runLocks        *keyedLock
	runSeq          atomic.Uint64
	toolQuotaSeq    atomic.Uint64
	activeMu        sync.Mutex
	activeRuns      map[string]map[string]context.CancelFunc
	logMu           sync.Mutex
	logWindows      map[string]logWindowState
	metrics         aiMetrics

	mcpMu          sync.Mutex
	mcpCtx         context.Context
	mcpCancel      context.CancelFunc
	mcpServers     []*mcpRuntime
	mcpWG          sync.WaitGroup
	mcpRegistryMu  sync.Mutex
	mcpCloseOnce   sync.Once
	mcpRefreshHook func(string, mcpRefreshMask)

	// 插件 AI 工具目录、执行限制与审批（#435）。
	toolHub           *coreai.ToolHub
	toolTimeout       time.Duration
	approvalTTL       time.Duration
	toolSem           chan struct{}
	toolTimeoutCtx    func(context.Context, time.Duration) (context.Context, context.CancelFunc)
	onToolSlotBlocked func()
	approvalMu        sync.Mutex
	approvalTokens    map[string]*approvalToken
	approvalSeq       uint64
}

func validateConfigHook(raw map[string]any) error {
	_, err := loadConfig(raw)
	return err
}

// historyProvider 是 builtin/messagelog 提供的只读历史查询。
type historyProvider interface {
	RecentHistory(ctx context.Context, chatID string, limit int) ([]messagelog.HistoryEntry, error)
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:      "v2",
			Name:            "ai",
			Version:         "2.2.0",
			Description:     "AI 对话、工具权限、账号配额、MCP 客户端（含资源/提示词）、可恢复审批与知识库（/ai）",
			Scope:           plugin.ScopeAccount,
			Source:          plugin.SourceBuiltin,
			Isolation:       plugin.IsolationInProc,
			StateNamespaces: []string{"ai.session", "ai.policy", "ai.budget", "ai.kb", "ai.quota"},
			OptionalDeps:    []string{"messagelog"},
		},
		ConfigSchema: []plugin.ConfigField{
			{Key: "provider", Type: plugin.ConfigTypeString, Description: "echo|openai|anthropic；留空=禁用"},
			{Key: "base_url", Type: plugin.ConfigTypeString, Description: "兼容端点（非回环地址必须 https）"},
			{Key: "api_key", Type: plugin.ConfigTypeString, Description: "API key（支持 ${ENV}）"},
			{Key: "api_version", Type: plugin.ConfigTypeString, Description: "Anthropic 兼容 API 版本（默认 2023-06-01）"},
			{Key: "model", Type: plugin.ConfigTypeString, Description: "模型名"},
			{Key: "timeout", Type: plugin.ConfigTypeDuration, Description: "单次模型请求超时（(0, 5m]）"},
			{Key: "max_tokens", Type: plugin.ConfigTypeInt, Description: "回复 token 上限（[0, 32768]）"},
			{Key: "history_limit", Type: plugin.ConfigTypeInt, Description: "历史消息条数，0=不注入"},
			{Key: "history_chats", Type: plugin.ConfigTypeStringList, Description: "允许注入历史的会话 ID 列表（按会话 opt-in；默认空=不注入）"},
			{Key: "system_prompt", Type: plugin.ConfigTypeString, Description: "系统提示词"},
			{Key: "max_tool_rounds", Type: plugin.ConfigTypeInt, Description: "工具调用最大轮数"},
			{Key: "stream", Type: plugin.ConfigTypeBool, Description: "平台支持时使用流式回复"},
			{Key: "stream_tool_calls", Type: plugin.ConfigTypeBool, Description: "OpenAI 流式响应发出工具调用参数增量（默认 false）"},
			{Key: "reasoning_effort", Type: plugin.ConfigTypeString, Description: "推理强度 low|medium|high（provider 须支持 reasoning）"},
			{Key: "retry", Type: plugin.ConfigTypeAny, Description: "瞬态错误重试策略 max_attempts/base_delay/max_delay/max_retry_after"},
			{Key: "multimodal", Type: plugin.ConfigTypeAny, Description: "多模态内容限制 max_parts_per_message/max_text_runes/max_image_bytes/max_audio_bytes/max_file_bytes"},
			{Key: "fallback", Type: plugin.ConfigTypeAny, Description: "可选 fallback provider（provider/base_url/api_key/api_version/model）"},
			{Key: "tools", Type: plugin.ConfigTypeAny, Description: "allowed 白名单、permissions 覆盖、timeout、max_concurrency 与 approval.ttl/fallback（#435）"},
			{Key: "mcp", Type: plugin.ConfigTypeAny, Description: "mcp.servers（streamable_http|sse|stdio、stdio command/args/env/env_allowlist/cwd、headers、reconnect、allow/deny_tools）外部工具服务器"},
			{Key: "kb", Type: plugin.ConfigTypeAny, Description: "kb.backend/dir/chunk/retrieval/embedding/index/scope 知识库、混合检索与 scope 策略配置"},
			{Key: "session", Type: plugin.ConfigTypeAny, Description: "会话记忆/policy：enabled/history_mode/history_limit/max_messages/retention_days/cleanup_interval/max_chats/allowed_models/cost_per_1k_tokens/default_budget_tokens/default_budget_cost/default_rate_limit/rate_window"},
			{Key: "quota", Type: plugin.ConfigTypeAny, Description: "账号级 AI 用量配额（#584）：enabled/window（hour|day|month|duration）/max_tokens/max_cost/max_requests/max_tool_calls"},
		},
		ValidateConfig: validateConfigHook,
		Setup:          setup,
	}
}

func setup(pctx *plugin.Context) (any, error) {
	if pctx.Engine == nil {
		return nil, errors.New("ai: engine is required")
	}
	cfg, err := loadConfig(pctx.Config)
	if err != nil {
		return nil, err
	}
	logger := pctx.Logger
	if logger == nil {
		logger = slog.Default()
	}
	stateStore := pctx.State
	if stateStore == nil {
		stateStore = state.NewMemory()
	}
	p := &Plugin{
		enabled:         cfg.enabled,
		providerName:    cfg.provider,
		model:           cfg.model,
		maxTokens:       cfg.maxTokens,
		historyLimit:    cfg.historyLimit,
		historyChats:    cfg.historyChats,
		systemPrompt:    cfg.systemPrompt,
		maxToolRounds:   cfg.maxToolRounds,
		stream:          cfg.stream,
		reasoningEffort: cfg.reasoningEffort,
		contentLimits:   cfg.contentLimits,
		tools:           cfg.tools,
		toolTimeout:     cfg.tools.timeout,
		approvalTTL:     cfg.tools.approvalTTL,
		toolSem:         make(chan struct{}, max(1, cfg.tools.maxConcurrency)),
		approvalTokens:  make(map[string]*approvalToken),
		timeout:         cfg.timeout,
		retry:           cfg.retry,
		engine:          pctx.Engine,
		store:           stateStore,
		audit:           pctx.Audit,
		logger:          logger,
		now:             pctx.Now,
		httpClient:      pctx.HTTPClient,
		redactor:        newSecretRedactor(cfg),
		sessionCfg:      cfg.session,
		quotaCfg:        cfg.quota,
		cleanupInterval: cfg.session.cleanupInterval,
		runLocks:        newKeyedLock(),
		activeRuns:      make(map[string]map[string]context.CancelFunc),
		logWindows:      make(map[string]logWindowState),
	}
	if cache, ok := plugin.OptionalService[*media.Cache](pctx, plugin.ServiceMedia); ok && cache.Store != nil {
		p.media = cache.Store
	} else if store, ok := plugin.OptionalService[media.Store](pctx, plugin.ServiceMedia); ok {
		p.media = store
	}
	if hub, ok := plugin.OptionalService[*coreai.ToolHub](pctx, plugin.ServiceAITools); ok {
		p.toolHub = hub
	}
	if !cfg.enabled {
		return p, nil
	}
	offline, _ := plugin.OptionalService[bool](pctx, plugin.ServiceOffline)
	_, injectedHTTP := plugin.OptionalService[any](pctx, plugin.ServiceHTTPClient)
	platform, _ := plugin.OptionalService[any](pctx, "platform")
	p.streamSupported = platformSupportsStream(platform)
	provider, err := buildProvider(cfg, pctx)
	if err != nil {
		return nil, err
	}
	p.provider = provider
	fallback, err := buildFallbackProvider(cfg, pctx)
	if err != nil {
		return nil, err
	}
	if offline && !injectedHTTP {
		// 离线回放且未注入外部调用边界（cassette/guard）时禁止访问模型/MCP；
		// echo 保证回放可重复且无网络副作用。
		p.provider = coreai.NewEchoProvider()
		fallback = nil
		logger.Warn("ai: offline replay forces echo provider", "configured", cfg.provider)
	}
	policy := coreai.RetryPolicy{
		MaxAttempts:   cfg.retry.maxAttempts,
		BaseDelay:     cfg.retry.baseDelay,
		MaxDelay:      cfg.retry.maxDelay,
		MaxRetryAfter: cfg.retry.maxRetryAfter,
		Sleep: func(ctx context.Context, d time.Duration) error {
			if p.retryWait != nil {
				return p.retryWait(ctx, d)
			}
			return coreai.WaitRetry(ctx, d)
		},
	}
	resilient, err := coreai.NewResilientProvider(p.provider, fallback, policy)
	if err != nil {
		return nil, fmt.Errorf("ai: retry policy: %w", err)
	}
	p.provider = resilient
	if p.kb, err = openKnowledgeBase(pctx, cfg.kb, offline); err != nil {
		return nil, err
	}
	p.registry = coreai.NewRegistry()
	p.registerKnowledgeTool(cfg)
	if !offline || injectedHTTP {
		p.setupMCP(pctx.Ctx, cfg)
	}
	if err := p.initSessionStores(pctx); err != nil {
		return nil, err
	}
	p.bindHistory(pctx)
	p.registerCommands(pctx.Engine)
	if pctx.Metrics != nil {
		if err := p.registerMetrics(pctx.Metrics); err != nil && p.logger != nil {
			p.logger.Warn("ai: register session metrics failed", "error", p.redactError(err))
		}
	}
	_, _ = p.CleanupExpired(context.Background())
	p.startCleanupLoop()
	p.registerApprovalHandler()
	return p, nil
}

// initSessionStores 初始化会话/策略/预算存储；默认配置也允许管理员按会话
// 显式启用策略，但不会自动记录或注入任何历史。
func (p *Plugin) initSessionStores(pctx *plugin.Context) error {
	if p == nil || pctx == nil {
		return errors.New("ai: plugin context is required")
	}
	store := pctx.State
	if store == nil {
		store = state.NewMemory()
	}
	sessions, err := NewSessionStore(store, SessionStoreConfig{
		MaxMessages: p.sessionCfg.maxMessages,
		Now:         p.nowTime,
	})
	if err != nil {
		return err
	}
	defaults := p.defaultPolicy()
	policies, err := NewPolicyStore(store, defaults, PolicyStoreConfig{Now: p.nowTime})
	if err != nil {
		return err
	}
	budgets, err := NewBudgetStore(store, BudgetStoreConfig{Now: p.nowTime})
	if err != nil {
		return err
	}
	quotas, err := NewAccountQuotaStore(store, p.quotaCfg.policy(), AccountQuotaStoreConfig{Now: p.nowTime})
	if err != nil {
		return err
	}
	p.sessions = sessions
	p.policies = policies
	p.budgets = budgets
	p.quotas = quotas
	return nil
}

func buildProvider(cfg pluginConfig, pctx *plugin.Context) (coreai.Provider, error) {
	switch cfg.provider {
	case providerEcho:
		return coreai.NewEchoProvider(), nil
	case providerOpenAI:
		return coreai.NewOpenAIProvider(coreai.OpenAIConfig{
			BaseURL:         cfg.baseURL,
			APIKey:          cfg.apiKey,
			Model:           cfg.model,
			Timeout:         cfg.timeout,
			MaxTokens:       cfg.maxTokens,
			StreamToolCalls: cfg.streamToolCalls,
			ReasoningEffort: cfg.reasoningEffort,
			ContentLimits:   &cfg.contentLimits,
			HTTPClient:      pctx.HTTPClient("openai"),
		})
	case providerAnthropic:
		return coreai.NewAnthropicProvider(coreai.AnthropicConfig{
			BaseURL:       cfg.baseURL,
			APIKey:        cfg.apiKey,
			APIVersion:    cfg.apiVersion,
			Model:         cfg.model,
			Timeout:       cfg.timeout,
			MaxTokens:     cfg.maxTokens,
			ContentLimits: &cfg.contentLimits,
			HTTPClient:    pctx.HTTPClient("anthropic"),
		})
	default:
		return nil, fmt.Errorf("ai: unsupported provider %q", cfg.provider)
	}
}

func buildFallbackProvider(cfg pluginConfig, pctx *plugin.Context) (coreai.Provider, error) {
	if cfg.fallback == nil {
		return nil, nil
	}
	fallback := *cfg.fallback
	switch fallback.provider {
	case providerEcho:
		return coreai.NewEchoProvider(), nil
	case providerOpenAI:
		base := fallback.baseURL
		if base == "" {
			base = defaultBaseURL
		}
		return coreai.NewOpenAIProvider(coreai.OpenAIConfig{
			BaseURL:       base,
			APIKey:        fallback.apiKey,
			Model:         fallback.model,
			Timeout:       cfg.timeout,
			MaxTokens:     cfg.maxTokens,
			ContentLimits: &cfg.contentLimits,
			HTTPClient:    pctx.HTTPClient("openai"),
		})
	case providerAnthropic:
		base := fallback.baseURL
		if base == "" {
			base = defaultAnthropicBaseURL
		}
		version := fallback.apiVersion
		if version == "" {
			version = defaultAnthropicVersion
		}
		return coreai.NewAnthropicProvider(coreai.AnthropicConfig{
			BaseURL:       base,
			APIKey:        fallback.apiKey,
			APIVersion:    version,
			Model:         fallback.model,
			Timeout:       cfg.timeout,
			MaxTokens:     cfg.maxTokens,
			ContentLimits: &cfg.contentLimits,
			HTTPClient:    pctx.HTTPClient("anthropic"),
		})
	default:
		return nil, fmt.Errorf("ai: unsupported fallback provider %q", fallback.provider)
	}
}

func openKnowledgeBase(pctx *plugin.Context, cfg kbConfig, offline bool) (*coreai.KnowledgeBase, error) {
	store := pctx.State
	if cfg.backend == "file" && !offline {
		dir := cfg.dir
		if dir == "" && pctx.Account != nil {
			dir = filepath.Join("data", pctx.Account.Tenant, pctx.Account.Platform, pctx.Account.Account, "ai", "kb")
		}
		if dir == "" {
			return nil, errors.New("ai: kb.dir is required when kb.backend=file")
		}
		fileStore, err := filestore.Open(filestore.Config{Dir: dir})
		if err != nil {
			return nil, fmt.Errorf("ai: open kb store: %w", err)
		}
		store = fileStore
		if pctx.Account != nil {
			store = state.Scoped(store, pctx.Account.Key())
		}
	}
	// #345：离线回放不复用文件知识库目录，避免在 Prepare 阶段触碰生产数据。
	if store == nil {
		store = state.NewMemory()
	}
	kbCfg, err := buildKnowledgeConfig(pctx, cfg, offline)
	if err != nil {
		return nil, err
	}
	return coreai.NewKnowledgeBaseWithConfig(store, coreai.DefaultKnowledgeNamespace, kbCfg)
}

// buildKnowledgeConfig 把插件配置映射为框架 KnowledgeConfig，并按配置构造
// 嵌入提供方。离线回放且未注入外部 HTTP 客户端时强制禁用 OpenAI 嵌入，
// 避免 Prepare 阶段触碰网络；fake/none 为纯本地模式可继续使用。
func buildKnowledgeConfig(pctx *plugin.Context, cfg kbConfig, offline bool) (coreai.KnowledgeConfig, error) {
	kbCfg := coreai.DefaultKnowledgeConfig()
	kbCfg.Chunk = coreai.ChunkConfig{
		MaxRunes:     cfg.chunk.maxRunes,
		OverlapRunes: cfg.chunk.overlapRunes,
		MaxChunks:    cfg.chunk.maxChunks,
	}
	kbCfg.Retrieval = coreai.RetrievalConfig{
		Mode: coreai.RetrievalMode(cfg.retrieval.mode),
		Weights: coreai.RetrievalWeights{
			Lexical: cfg.retrieval.lexicalWeight,
			Vector:  cfg.retrieval.vectorWeight,
		},
		MaxQueryRunes: cfg.retrieval.maxQueryRunes,
	}
	kbCfg.Embedding.BatchSize = cfg.embedding.batchSize
	kbCfg.Embedding.Timeout = cfg.embedding.timeout
	kbCfg.Embedding.OnError = coreai.EmbeddingOnError(cfg.embedding.onError)
	visibility := coreai.ScopeVisibility(cfg.scope.defaultVisibility)
	if visibility == "" {
		visibility = coreai.ScopeVisibilityPublic
	}
	kbCfg.Scope = coreai.ScopePolicy{DefaultVisibility: visibility}

	switch cfg.embedding.provider {
	case "", "none":
		kbCfg.Embedding.Provider = coreai.NewDisabledEmbeddingProvider()
	case "fake":
		kbCfg.Embedding.Provider = coreai.NewFakeEmbeddingProvider(cfg.embedding.model, cfg.embedding.dimension)
	case "openai":
		client := pctx.HTTPClient("embedding")
		if offline && client == nil {
			if pctx.Logger != nil {
				pctx.Logger.Warn("ai: offline replay disables openai embedding provider")
			}
			kbCfg.Embedding.Provider = coreai.NewDisabledEmbeddingProvider()
			break
		}
		provider, err := coreai.NewOpenAIEmbeddingProvider(coreai.OpenAIEmbeddingConfig{
			BaseURL:    cfg.embedding.baseURL,
			APIKey:     cfg.embedding.apiKey,
			Model:      cfg.embedding.model,
			Dimension:  cfg.embedding.dimension,
			Timeout:    cfg.embedding.timeout,
			HTTPClient: client,
		})
		if err != nil {
			return coreai.KnowledgeConfig{}, fmt.Errorf("ai: kb.embedding: %w", err)
		}
		kbCfg.Embedding.Provider = provider
	default:
		return coreai.KnowledgeConfig{}, fmt.Errorf("ai: unsupported embedding provider %q", cfg.embedding.provider)
	}
	return kbCfg, nil
}

func (p *Plugin) registerKnowledgeTool(cfg pluginConfig) {
	if !cfg.toolAllowed(kbSearchToolName) {
		return
	}
	spec := coreai.Tool{
		Name:        kbSearchToolName,
		Description: "检索本账号知识库，返回最相关的文档标题与片段",
		Schema: jsonx.RawMessage(`{
			"type":"object",
			"properties":{
				"query":{"type":"string","description":"检索词"},
				"limit":{"type":"integer","minimum":1,"maximum":10,"description":"返回条数"}
			},
			"required":["query"]
		}`),
		Permission: cfg.toolPermission(kbSearchToolName, kbSearchPermission),
	}
	exec := coreai.ToolExecutorFunc(func(ctx context.Context, raw jsonx.RawMessage) (string, error) {
		var args struct {
			Query string `json:"query"`
			Limit int    `json:"limit"`
		}
		if err := jsonx.Unmarshal(raw, &args); err != nil {
			return "", fmt.Errorf("ai: kb_search arguments: %w", err)
		}
		if p.kb == nil {
			return "", coreai.ErrKnowledgeBaseUnavailable
		}
		callerScope := coreai.ScopeContext{}
		if call := kbCallStateFromContext(ctx); call != nil {
			callerScope = call.scope
		}
		hits, err := p.kb.QueryWithOptions(ctx, coreai.QueryOptions{
			Text:  args.Query,
			Limit: args.Limit,
			Scope: &callerScope,
		})
		if err != nil {
			return "", err
		}
		if call := kbCallStateFromContext(ctx); call != nil && call.capture != nil {
			call.capture.recordQuery(args.Query, hits)
		}
		if len(hits) == 0 {
			return "知识库没有匹配结果。", nil
		}
		var b strings.Builder
		for i, hit := range hits {
			fmt.Fprintf(&b, "[%d] %s（score=%.3f）\n%s\n%s\n",
				i+1, hit.Document.Title, hit.Score, hit.Citation.Trace(), truncateRunes(hit.Document.Text, 300))
		}
		return strings.TrimSpace(b.String()), nil
	})
	if err := p.registry.Register(spec, exec); err != nil {
		p.logger.Warn("ai: register kb tool failed", "error", p.redactError(err))
	}
}

func (p *Plugin) bindHistory(pctx *plugin.Context) {
	if source, ok := plugin.OptionalService[historyProvider](pctx, "messagelog"); ok {
		p.history = source
	}
	// 可选依赖可能被 reload/disable；每次请求经 WatchDependency 解析当前可用实例。
	if handle, err := plugin.WatchDependency[historyProvider](pctx, "messagelog"); err == nil {
		p.resolveHistory = func() historyProvider {
			source, _ := handle.Current()
			return source
		}
		return
	}
	p.resolveHistory = func() historyProvider {
		if instance, ok := pctx.ResolveDep("messagelog"); ok {
			if source, ok := instance.Value.(historyProvider); ok {
				return source
			}
		}
		return nil
	}
}

func (p *Plugin) registerCommands(eng *engine.Engine) {
	def := command.Definition{
		Name:        "ai",
		Usage:       "/ai <提示词> | /ai reset|undo|retry|stop|summary|status|model <name>|tools|policy ...|quota ...|mcp ...|kb ...",
		Summary:     "AI 对话（ai.use）；会话控制（ai.use）；管理命令/策略/配额/提示词需要权限",
		Category:    "AI",
		Description: "对话历史按会话 opt-in（messagelog 或 session 策略）；工具调用逐次检查 ai.tool.<server>.<name> 权限；/ai stop 取消进行中请求。",
		Subcommands: []command.Subcommand{
			{Name: "reset", Usage: "/ai reset", Summary: "重置当前会话记录（ai.use）"},
			{Name: "undo", Usage: "/ai undo", Summary: "撤销最近一轮对话（ai.use）"},
			{Name: "retry", Usage: "/ai retry", Summary: "重试最近一条用户消息（ai.use）"},
			{Name: "stop", Usage: "/ai stop", Summary: "停止当前会话进行中的请求（ai.use）"},
			{Name: "summary", Usage: "/ai summary", Summary: "查看当前会话的确定性本地摘要（ai.use）"},
			{Name: "status", Usage: "/ai status", Summary: "查看 provider/模型/工具/知识库/会话状态（admin）"},
			{Name: "model", Usage: "/ai model <name>", Summary: "切换当前模型（admin，重启后恢复配置）"},
			{Name: "tools", Usage: "/ai tools", Summary: "列出已发现工具及权限（admin）"},
			{Name: "policy", Usage: "/ai policy ...", Summary: "查看/管理当前会话策略：开关、历史模式/上限、模型白名单、预算/限速（admin）"},
			{Name: "quota", Usage: "/ai quota ...", Summary: "查看/管理账号级 AI 用量配额：开关、窗口、token/费用/请求/工具调用限额与重置（admin）"},
			{Name: "mcp", Usage: "/ai mcp prompt <server> <name> [key=value ...] | list [server]", Summary: "MCP 资源/提示词：注入允许的提示词（ai.use）与查看服务器元数据（admin）"},
			{Name: "kb", Usage: "/ai kb add|query|list|delete|reindex|import|stats ...", Summary: "知识库管理与混合检索（admin）"},
		},
		Examples: []string{
			"/ai 总结一下今天的讨论",
			"/ai reset",
			"/ai retry",
			"/ai stop",
			"/ai model gpt-4.1-mini",
			"/ai policy enable",
			"/ai policy history session 20",
			"/ai policy budget 10000 0.5",
			"/ai kb add 部署 运行 remilia --check 校验配置",
			"/ai kb list 20 0",
			"/ai kb import <v1 或 v2 JSON>",
		},
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		eng.OnDefinition(kind, def).
			ID("ai/" + string(kind)).
			Block().
			Handle(p.handleCommand)
	}
	// 审批 token 的拒绝（过期/错用户/错会话/重放）由交互路由静默处理；
	// 本观察者在交互路由（-900）之后对属于 AI 工具的 token 做安全审计。
	eng.On(event.KindInteraction).
		ID("ai/approval-observe").
		Priority(-800).
		Handle(p.observeApprovalInteraction)
}

func (p *Plugin) handleCommand(c *engine.Context) error {
	if p == nil || !p.enabled {
		return nil
	}
	args := c.Args()
	if len(args) == 0 {
		return p.replyText(c, "用法："+defUsage(c))
	}
	switch strings.ToLower(args[0]) {
	case "reset", "undo", "retry", "stop", "summary":
		return p.handleSessionCommand(c, strings.ToLower(args[0]))
	case "status", "model", "tools", "kb", "policy", "quota":
		return p.handleAdmin(c, args)
	case "mcp":
		return p.handleMCP(c, args[1:])
	case "help":
		return p.replyText(c, "用法："+defUsage(c))
	default:
		return p.handleChat(c, strings.Join(args, " "))
	}
}

func (p *Plugin) handleAdmin(c *engine.Context, args []string) error {
	if !p.allowed(c, permissionAdmin) {
		switch strings.ToLower(args[0]) {
		case "kb":
			sub := "unknown"
			if len(args) > 1 {
				sub = strings.ToLower(strings.TrimSpace(args[1]))
			}
			p.auditKB(c, sub, "denied", nil)
		case "policy":
			sub := "show"
			if len(args) > 1 {
				sub = strings.ToLower(strings.TrimSpace(args[1]))
			}
			p.auditPolicy(c, sub, "denied", map[string]any{"reason": "permission"})
		case "quota":
			sub := "show"
			if len(args) > 1 {
				sub = strings.ToLower(strings.TrimSpace(args[1]))
			}
			p.auditQuota(c, sub, "denied", map[string]any{"reason": "permission"})
		}
		return p.replyText(c, "权限不足：需要 admin 权限。")
	}
	switch strings.ToLower(args[0]) {
	case "status":
		return p.handleStatus(c)
	case "quota":
		return p.handleQuota(c, args[1:])
	case "model":
		if len(args) < 2 {
			return p.replyText(c, "用法：/ai model <name>")
		}
		name := strings.TrimSpace(args[1])
		if name == "" || len([]rune(name)) > 128 {
			return p.replyText(c, "模型名无效。")
		}
		p.modelMu.Lock()
		p.model = name
		p.modelMu.Unlock()
		return p.replyText(c, "已切换模型："+name+"（重启后恢复配置值）")
	case "tools":
		return p.handleTools(c)
	case "kb":
		return p.handleKB(c, args[1:])
	case "policy":
		return p.handlePolicy(c, args[1:])
	default:
		return p.replyText(c, "未知管理子命令："+args[0])
	}
}

func (p *Plugin) handleStatus(c *engine.Context) error {
	tools := p.listTools(c.Event().Kind)
	var b strings.Builder
	fmt.Fprintf(&b, "AI 状态\nprovider=%s\nmodel=%s\nstream=%t（平台支持=%t）\n",
		p.providerName, p.currentModel(), p.stream, p.streamSupported)
	fmt.Fprintf(&b, "history=messagelog limit=%d chats=%d (opt-in)\nmax_tool_rounds=%d\n",
		p.historyLimit, len(p.historyChats), p.maxToolRounds)
	policy, stored := p.effectivePolicy(c.Context(), c.Event().Chat.ID)
	fmt.Fprintf(&b, "session.enabled=%t session.mode=%s session.limit=%d stored_policy=%t\n",
		p.sessionCfg.enabled, p.sessionCfg.historyMode, p.sessionCfg.historyLimit, stored)
	fmt.Fprintf(&b, "chat.policy.enabled=%t chat.history_mode=%s chat.history_limit=%d chat.model=%s\n",
		policy.Enabled, policy.HistoryMode, policy.HistoryLimit, displayOrDash(policy.Model))
	if status, err := p.AccountQuota(c.Context()); err == nil {
		fmt.Fprintf(&b, "account_quota.enabled=%t account_quota.source=%s account_quota.window=%s\n",
			status.Policy.Enabled, status.PolicySource, status.Policy.Window)
		fmt.Fprintf(&b, "account_quota.max_tokens=%d account_quota.max_cost=%.4f account_quota.max_requests=%d account_quota.max_tool_calls=%d\n",
			status.Policy.MaxTokens, status.Policy.MaxCost, status.Policy.MaxRequests, status.Policy.MaxToolCalls)
		fmt.Fprintf(&b, "account_quota.usage_tokens=%d account_quota.usage_cost=%.4f account_quota.usage_requests=%d account_quota.usage_tool_calls=%d account_quota.pending=%d\n",
			status.Usage.TokensUsed, status.Usage.CostUsed, status.Usage.RequestsUsed, status.Usage.ToolCallsUsed, status.Usage.PendingCount)
	} else {
		b.WriteString("account_quota=unavailable\n")
	}
	fmt.Fprintf(&b, "tools=%d\n", len(tools))
	if stats, err := p.kb.Stats(c.Context()); err == nil {
		fmt.Fprintf(&b, "kb_documents=%d kb_chunks=%d kb_index_state=%s\n",
			stats.Documents, stats.Chunks, stats.IndexState)
		fmt.Fprintf(&b, "kb_embedding=%s/%s dim=%d kb_retrieval_mode=%s\n",
			stats.EmbeddingProvider, stats.EmbeddingModel, stats.EmbeddingDimension, stats.RetrievalMode)
		fmt.Fprintf(&b, "kb_queries=%d kb_hybrid_queries=%d kb_fallbacks=%d kb_last_query_ms=%.3f\n",
			stats.Queries, stats.HybridQueries, stats.Fallbacks, stats.LastQueryLatencyMS)
		fmt.Fprintf(&b, "kb_scoped_queries=%d kb_scope_denied_documents=%d kb_scope_default_visibility=%s\n",
			stats.ScopedQueries, stats.ScopeDenied, p.kbPolicyVisibility())
	} else if count, err := p.kb.Count(c.Context()); err == nil {
		fmt.Fprintf(&b, "kb_documents=%d\n", count)
	} else {
		b.WriteString("kb_documents=?\n")
	}
	for _, tool := range tools {
		fmt.Fprintf(&b, "  %s (%s)\n", tool.Name, tool.Permission)
	}
	return p.replyText(c, strings.TrimSpace(b.String()))
}

func (p *Plugin) handleTools(c *engine.Context) error {
	tools := p.listTools(c.Event().Kind)
	if len(tools) == 0 {
		return p.replyText(c, "未发现任何工具。配置 mcp.servers、启用 kb_search 或由插件/命令显式暴露工具。")
	}
	var b strings.Builder
	b.WriteString("可用工具：")
	for _, tool := range tools {
		fmt.Fprintf(&b, "\n%s  permission=%s", tool.Name, tool.Permission)
		if tool.RequiresApproval {
			b.WriteString(" approval=required")
		}
		if tool.Description != "" {
			fmt.Fprintf(&b, "\n  %s", p.redact(tool.Description))
		}
	}
	return p.replyText(c, b.String())
}

// KnowledgeBase 返回插件持有的只读知识库服务实例，供其他同进程组件查询统计。
func (p *Plugin) KnowledgeBase() *coreai.KnowledgeBase {
	if p == nil {
		return nil
	}
	return p.kb
}

func (p *Plugin) allowed(c *engine.Context, permission string) bool {
	if p.engine == nil {
		return false
	}
	ev := c.Event()
	if ev.Sender.IsSelf {
		return false
	}
	return p.engine.Authorize(c.Context(), ev, permission)
}

func (p *Plugin) currentModel() string {
	p.modelMu.RLock()
	defer p.modelMu.RUnlock()
	return p.model
}

func (p *Plugin) replyText(c *engine.Context, text string) error {
	return c.Reply(event.Segment{Type: event.SegmentText, Text: p.redact(text)})
}

func (p *Plugin) replyMarkdown(c *engine.Context, text string) error {
	text = p.redact(text)
	if strings.TrimSpace(text) == "" {
		text = "（模型没有返回内容）"
	}
	return c.Emit(effect.ActionSend, effect.Message{Markdown: text})
}

func defUsage(c *engine.Context) string {
	if def, ok := c.Definition(); ok && def.Usage != "" {
		return def.Usage
	}
	return "/ai <提示词>"
}

func platformSupportsStream(service any) bool {
	reporter, ok := service.(transport.CapabilityReporter)
	if !ok || reporter == nil {
		return false
	}
	return reporter.Capabilities().Stream
}
