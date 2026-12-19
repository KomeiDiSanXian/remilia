package ai

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
)

const (
	providerEcho      = "echo"
	providerOpenAI    = "openai"
	providerAnthropic = "anthropic"

	defaultBaseURL          = "https://api.openai.com/v1"
	defaultAnthropicBaseURL = "https://api.anthropic.com/v1"
	defaultAnthropicVersion = "2023-06-01"
	defaultTimeout          = 30 * time.Second
	defaultMaxTokens        = 1024
	defaultHistoryLimit     = 10
	defaultMaxToolRounds    = 3
	defaultMCPTimeout       = 10 * time.Second
	defaultKBBackend        = "state"
	maxHistoryLimit         = 100
	maxToolRoundsLimit      = 10
	maxRequestTokens        = 32768
	maxProviderTimeout      = 5 * time.Minute
	maxMCPServers           = 32
	defaultSystemPromptMax  = 4000
	maxMCPArgs              = 128

	// 工具执行限制与审批默认值/边界（#435）。
	defaultToolTimeout        = 30 * time.Second
	maxToolTimeout            = 5 * time.Minute
	defaultToolMaxConcurrency = 4
	maxToolMaxConcurrency     = 64
	defaultToolApprovalTTL    = 5 * time.Minute
	maxToolApprovalTTL        = time.Hour
	approvalFallbackDeny      = "deny"

	// MCP 重连默认值与边界（#437）。
	defaultMCPReconnectAttempts = 3
	defaultMCPReconnectBase     = 100 * time.Millisecond
	defaultMCPReconnectMax      = 2 * time.Second
	maxMCPReconnectAttempts     = 5
	maxMCPReconnectBase         = 10 * time.Second
	maxMCPReconnectMax          = 60 * time.Second

	// 重试与多模态配置默认值与边界（#436）。
	defaultRetryMaxAttempts   = 3
	defaultRetryBaseDelay     = 200 * time.Millisecond
	defaultRetryMaxDelay      = 5 * time.Second
	defaultRetryMaxRetryAfter = 30 * time.Second
	maxRetryAttempts          = 5
	maxRetryBaseDelay         = 10 * time.Second
	maxRetryMaxDelay          = 60 * time.Second
	maxRetryAfterLimit        = 5 * time.Minute
	maxMultimodalParts        = 64
	maxMultimodalTextRunes    = 1_000_000
	maxMultimodalImageBytes   = 20 << 20
	maxMultimodalAudioBytes   = 25 << 20
	maxMultimodalFileBytes    = 25 << 20

	// 知识库增量配置默认值与边界（#438）。
	defaultKBChunkMaxRunes      = 512
	defaultKBChunkOverlapRunes  = 64
	defaultKBChunkMaxChunks     = 4096
	minKBChunkMaxRunes          = 16
	maxKBChunkMaxRunes          = 8192
	maxKBChunkMaxChunks         = 4096
	defaultKBEmbeddingProvider  = "none"
	defaultKBEmbeddingFakeModel = "fake-hash-v1"
	defaultKBEmbeddingFakeDim   = 64
	defaultKBEmbeddingTimeout   = 10 * time.Second
	defaultKBEmbeddingBatchSize = 32
	defaultKBEmbeddingOnError   = "fallback"
	maxKBEmbeddingDimension     = 8192
	maxKBEmbeddingBatchSize     = 128
	defaultKBRetrievalMode      = "auto"
	defaultKBRetrievalLexical   = 0.5
	defaultKBRetrievalVector    = 0.5
	defaultKBRetrievalMaxQuery  = 1024
	minKBRetrievalMaxQuery      = 16
	maxKBRetrievalMaxQuery      = 8192
	defaultKBIndexBackend       = "state"
	defaultKBScopeVisibility    = "public"

	// 会话记忆、保留与每会话策略默认值与边界（#434）。
	defaultSessionHistoryMode     = HistoryModeSession
	defaultSessionHistoryLimit    = 20
	defaultSessionMaxMessages     = 50
	maxSessionMaxMessages         = 500
	defaultSessionRetentionDays   = 30
	maxSessionRetentionDays       = 3650
	defaultSessionCleanupInterval = time.Hour
	maxSessionCleanupInterval     = 24 * time.Hour
	defaultSessionMaxChats        = 200
	maxSessionMaxChats            = 10000
	maxSessionAllowedModels       = 64
	maxSessionModelNameRunes      = 128
	defaultSessionRateWindow      = time.Minute
	maxSessionRateWindow          = 24 * time.Hour
	maxSessionRateLimit           = 1_000_000
	maxSessionBudgetTokens        = 1_000_000_000_000
	maxSessionCostPer1KTokens     = 1_000_000
	maxSessionBudgetCost          = 1_000_000_000
)

// pluginConfig 是 plugins.ai 的解析结果。
type pluginConfig struct {
	enabled         bool
	provider        string
	baseURL         string
	apiKey          string
	apiVersion      string
	model           string
	timeout         time.Duration
	maxTokens       int
	historyLimit    int
	historyChats    []string
	systemPrompt    string
	maxToolRounds   int
	stream          bool
	streamToolCalls bool
	reasoningEffort string
	contentLimits   coreai.ContentLimits
	retry           retryConfig
	fallback        *fallbackConfig
	tools           toolsConfig
	mcp             mcpConfig
	kb              kbConfig
	session         sessionConfig
	quota           accountQuotaConfig
}

// sessionConfig 是 plugins.ai.session 的解析结果（#434）。
type sessionConfig struct {
	enabled            bool
	historyMode        string
	historyLimit       int
	maxMessages        int
	retentionDays      int
	cleanupInterval    time.Duration
	maxChats           int
	allowedModels      []string
	costPer1KTokens    float64
	defaultBudgetToken int64
	defaultBudgetCost  float64
	defaultRateLimit   int
	rateWindow         time.Duration
}

func defaultSessionConfig() sessionConfig {
	return sessionConfig{
		historyMode:     defaultSessionHistoryMode,
		historyLimit:    defaultSessionHistoryLimit,
		maxMessages:     defaultSessionMaxMessages,
		retentionDays:   defaultSessionRetentionDays,
		cleanupInterval: defaultSessionCleanupInterval,
		maxChats:        defaultSessionMaxChats,
		rateWindow:      defaultSessionRateWindow,
	}
}

type retryConfig struct {
	maxAttempts   int
	baseDelay     time.Duration
	maxDelay      time.Duration
	maxRetryAfter time.Duration
}

type fallbackConfig struct {
	provider   string
	baseURL    string
	apiKey     string
	apiVersion string
	model      string
}

func defaultRetryConfig() retryConfig {
	return retryConfig{
		maxAttempts:   defaultRetryMaxAttempts,
		baseDelay:     defaultRetryBaseDelay,
		maxDelay:      defaultRetryMaxDelay,
		maxRetryAfter: defaultRetryMaxRetryAfter,
	}
}

type toolsConfig struct {
	allowed          []string
	permissions      map[string]string
	timeout          time.Duration
	maxConcurrency   int
	approvalTTL      time.Duration
	approvalFallback string
}

func defaultToolsConfig() toolsConfig {
	return toolsConfig{
		timeout:          defaultToolTimeout,
		maxConcurrency:   defaultToolMaxConcurrency,
		approvalTTL:      defaultToolApprovalTTL,
		approvalFallback: approvalFallbackDeny,
	}
}

type mcpConfig struct {
	servers   []mcpServerConfig
	reconnect mcpReconnectConfig
}

type mcpReconnectConfig struct {
	enabled     bool
	maxAttempts int
	baseDelay   time.Duration
	maxDelay    time.Duration
}

func defaultMCPReconnectConfig() mcpReconnectConfig {
	return mcpReconnectConfig{
		enabled:     true,
		maxAttempts: defaultMCPReconnectAttempts,
		baseDelay:   defaultMCPReconnectBase,
		maxDelay:    defaultMCPReconnectMax,
	}
}

type mcpServerConfig struct {
	name              string
	transport         string
	url               string
	headers           map[string]string
	timeout           time.Duration
	allowTools        []string
	denyTools         []string
	allowInsecureHTTP bool
	command           string
	args              []string
	env               map[string]string
	envAllowlist      []string
	cwd               string
	protocolVersion   string
	reconnect         *mcpReconnectConfig
	resources         mcpResourcesConfig
	prompts           mcpPromptsConfig
}

// mcpResourceExposeConfig 配置将允许的资源只读暴露为 AI 工具（#585）。
type mcpResourceExposeConfig struct {
	Alias       string
	URI         string
	Name        string
	Description string
}

// mcpResourcesConfig 是 MCP resources 暴露与安全限制（#585）。
type mcpResourcesConfig struct {
	AllowedSchemes  []string
	Allow           []string
	Deny            []string
	AllowTemplates  []string
	DenyTemplates   []string
	MaxContentBytes int64
	MaxLines        int
	Expose          []mcpResourceExposeConfig
}

// mcpPromptsConfig 是 MCP prompts 允许列表与内容限制（#585）。
type mcpPromptsConfig struct {
	Allow           []string
	Deny            []string
	MaxContentBytes int64
	MaxLines        int
	MaxArguments    int
}

func (c mcpServerConfig) effectiveReconnect(global mcpReconnectConfig) mcpReconnectConfig {
	if c.reconnect != nil {
		return *c.reconnect
	}
	return global
}

// toolAllowed 报告暴露名是否在白名单内；空白名单表示全部允许。
func (c mcpServerConfig) toolAllowed(name string) bool {
	if len(c.allowTools) > 0 && !slices.Contains(c.allowTools, name) {
		return false
	}
	return !slices.Contains(c.denyTools, name)
}

type kbConfig struct {
	backend   string
	dir       string
	chunk     kbChunkConfig
	embedding kbEmbeddingConfig
	retrieval kbRetrievalConfig
	index     kbIndexConfig
	scope     kbScopeConfig
}

type kbScopeConfig struct {
	defaultVisibility string
}

type kbChunkConfig struct {
	maxRunes     int
	overlapRunes int
	maxChunks    int
}

type kbEmbeddingConfig struct {
	provider  string
	model     string
	baseURL   string
	apiKey    string
	dimension int
	timeout   time.Duration
	batchSize int
	onError   string
}

type kbRetrievalConfig struct {
	mode          string
	lexicalWeight float64
	vectorWeight  float64
	maxQueryRunes int
}

type kbIndexConfig struct {
	backend string
}

func defaultKBChunkConfig() kbChunkConfig {
	return kbChunkConfig{
		maxRunes:     defaultKBChunkMaxRunes,
		overlapRunes: defaultKBChunkOverlapRunes,
		maxChunks:    defaultKBChunkMaxChunks,
	}
}

func defaultKBEmbeddingConfig() kbEmbeddingConfig {
	return kbEmbeddingConfig{
		provider:  defaultKBEmbeddingProvider,
		timeout:   defaultKBEmbeddingTimeout,
		batchSize: defaultKBEmbeddingBatchSize,
		onError:   defaultKBEmbeddingOnError,
	}
}

func defaultKBRetrievalConfig() kbRetrievalConfig {
	return kbRetrievalConfig{
		mode:          defaultKBRetrievalMode,
		lexicalWeight: defaultKBRetrievalLexical,
		vectorWeight:  defaultKBRetrievalVector,
		maxQueryRunes: defaultKBRetrievalMaxQuery,
	}
}

func defaultKBScopeConfig() kbScopeConfig {
	return kbScopeConfig{defaultVisibility: defaultKBScopeVisibility}
}

func defaultKBConfig() kbConfig {
	return kbConfig{
		backend:   defaultKBBackend,
		chunk:     defaultKBChunkConfig(),
		embedding: defaultKBEmbeddingConfig(),
		retrieval: defaultKBRetrievalConfig(),
		index:     kbIndexConfig{backend: defaultKBIndexBackend},
		scope:     defaultKBScopeConfig(),
	}
}

// loadConfig 解析 plugins.ai。
//
// provider 缺省/为空表示不启用：插件不注册命令、不构造 Provider、不访问
// 网络。显式 provider: echo 可用于完全离线的演练/测试。
func loadConfig(values map[string]any) (pluginConfig, error) {
	cfg := pluginConfig{
		timeout:       defaultTimeout,
		maxTokens:     defaultMaxTokens,
		historyLimit:  defaultHistoryLimit,
		maxToolRounds: defaultMaxToolRounds,
		stream:        true,
		contentLimits: coreai.DefaultContentLimits(),
		retry:         defaultRetryConfig(),
		tools:         defaultToolsConfig(),
		kb:            defaultKBConfig(),
		session:       defaultSessionConfig(),
		quota:         defaultAccountQuotaConfig(),
	}
	provider, ok := values["provider"].(string)
	if !ok || strings.TrimSpace(provider) == "" {
		return cfg, nil
	}
	cfg.provider = strings.ToLower(strings.TrimSpace(provider))
	cfg.enabled = true

	var err error
	if cfg.baseURL, err = optionalString(values, "base_url"); err != nil {
		return cfg, err
	}
	if cfg.apiKey, err = optionalString(values, "api_key"); err != nil {
		return cfg, err
	}
	if cfg.apiVersion, err = optionalString(values, "api_version"); err != nil {
		return cfg, err
	}
	if cfg.model, err = optionalString(values, "model"); err != nil {
		return cfg, err
	}
	if cfg.systemPrompt, err = optionalString(values, "system_prompt"); err != nil {
		return cfg, err
	}
	if cfg.timeout, err = optionalDuration(values, "timeout", defaultTimeout); err != nil {
		return cfg, err
	}
	if cfg.timeout <= 0 || cfg.timeout > maxProviderTimeout {
		return cfg, fmt.Errorf("ai: timeout must be in (0, %s]", maxProviderTimeout)
	}
	if cfg.maxTokens, err = optionalInt(values, "max_tokens", defaultMaxTokens); err != nil {
		return cfg, err
	}
	if cfg.maxTokens < 0 || cfg.maxTokens > maxRequestTokens {
		return cfg, fmt.Errorf("ai: max_tokens must be in [0, %d]", maxRequestTokens)
	}
	if cfg.historyLimit, err = optionalInt(values, "history_limit", defaultHistoryLimit); err != nil {
		return cfg, err
	}
	if cfg.historyLimit < 0 || cfg.historyLimit > maxHistoryLimit {
		return cfg, fmt.Errorf("ai: history_limit must be in [0, %d]", maxHistoryLimit)
	}
	if cfg.historyChats, err = parseHistoryChats(values["history_chats"]); err != nil {
		return cfg, err
	}
	if cfg.maxToolRounds, err = optionalInt(values, "max_tool_rounds", defaultMaxToolRounds); err != nil {
		return cfg, err
	}
	if cfg.maxToolRounds < 0 || cfg.maxToolRounds > maxToolRoundsLimit {
		return cfg, fmt.Errorf("ai: max_tool_rounds must be in [0, %d]", maxToolRoundsLimit)
	}
	if raw, exists := values["stream"]; exists && raw != nil {
		stream, ok := raw.(bool)
		if !ok {
			return cfg, fmt.Errorf("ai: stream must be a bool, got %T", raw)
		}
		cfg.stream = stream
	}
	if cfg.streamToolCalls, err = optionalBool(values, "stream_tool_calls", false); err != nil {
		return cfg, err
	}
	if cfg.reasoningEffort, err = optionalString(values, "reasoning_effort"); err != nil {
		return cfg, err
	}
	cfg.reasoningEffort = strings.ToLower(strings.TrimSpace(cfg.reasoningEffort))
	switch cfg.reasoningEffort {
	case "", "low", "medium", "high":
	default:
		return cfg, fmt.Errorf("ai: reasoning_effort must be low|medium|high, got %q", cfg.reasoningEffort)
	}
	if cfg.contentLimits, err = parseMultimodal(values["multimodal"]); err != nil {
		return cfg, err
	}
	if cfg.retry, err = parseRetry(values["retry"]); err != nil {
		return cfg, err
	}
	if cfg.fallback, err = parseFallback(values["fallback"]); err != nil {
		return cfg, err
	}
	if len([]rune(cfg.systemPrompt)) > defaultSystemPromptMax {
		return cfg, fmt.Errorf("ai: system_prompt exceeds %d characters", defaultSystemPromptMax)
	}
	switch cfg.provider {
	case providerEcho:
		if cfg.streamToolCalls {
			return cfg, fmt.Errorf("ai: stream_tool_calls unsupported for provider echo: %w", coreai.ErrUnsupportedCapability)
		}
		if cfg.reasoningEffort != "" {
			return cfg, fmt.Errorf("ai: reasoning_effort unsupported for provider echo: %w", coreai.ErrUnsupportedCapability)
		}
		if cfg.model == "" {
			cfg.model = "echo"
		}
	case providerOpenAI:
		if cfg.baseURL == "" {
			cfg.baseURL = defaultBaseURL
		}
		if strings.TrimSpace(cfg.model) == "" {
			return cfg, fmt.Errorf("ai: model is required for provider openai")
		}
		if strings.TrimSpace(cfg.apiKey) == "" {
			return cfg, fmt.Errorf("ai: api_key is required for provider openai")
		}
		if _, err := coreai.NewOpenAIProvider(coreai.OpenAIConfig{
			BaseURL:         cfg.baseURL,
			APIKey:          cfg.apiKey,
			Model:           cfg.model,
			Timeout:         cfg.timeout,
			MaxTokens:       cfg.maxTokens,
			StreamToolCalls: cfg.streamToolCalls,
			ReasoningEffort: cfg.reasoningEffort,
			ContentLimits:   &cfg.contentLimits,
		}); err != nil {
			return cfg, err
		}
	case providerAnthropic:
		if cfg.baseURL == "" {
			cfg.baseURL = defaultAnthropicBaseURL
		}
		if cfg.apiVersion == "" {
			cfg.apiVersion = defaultAnthropicVersion
		}
		if strings.TrimSpace(cfg.model) == "" {
			return cfg, fmt.Errorf("ai: model is required for provider anthropic")
		}
		if strings.TrimSpace(cfg.apiKey) == "" {
			return cfg, fmt.Errorf("ai: api_key is required for provider anthropic")
		}
		if cfg.reasoningEffort != "" {
			budget := coreai.AnthropicReasoningBudget(cfg.reasoningEffort, 0)
			effectiveMax := cfg.maxTokens
			if effectiveMax <= 0 {
				effectiveMax = defaultMaxTokens
			}
			if budget >= effectiveMax {
				return cfg, fmt.Errorf("ai: reasoning_effort %q requires max_tokens > %d (thinking budget %d) for provider anthropic", cfg.reasoningEffort, budget, budget)
			}
		}
		if _, err := coreai.NewAnthropicProvider(coreai.AnthropicConfig{
			BaseURL:       cfg.baseURL,
			APIKey:        cfg.apiKey,
			APIVersion:    cfg.apiVersion,
			Model:         cfg.model,
			Timeout:       cfg.timeout,
			MaxTokens:     cfg.maxTokens,
			ContentLimits: &cfg.contentLimits,
		}); err != nil {
			return cfg, err
		}
	default:
		return cfg, fmt.Errorf("ai: unknown provider %q (want echo|openai|anthropic)", cfg.provider)
	}
	if cfg.fallback != nil {
		if err := validateFallbackConfig(*cfg.fallback, cfg); err != nil {
			return cfg, err
		}
	}
	if cfg.tools, err = parseTools(values["tools"]); err != nil {
		return cfg, err
	}
	if cfg.mcp, err = parseMCP(values["mcp"]); err != nil {
		return cfg, err
	}
	if cfg.kb, err = parseKB(values["kb"]); err != nil {
		return cfg, err
	}
	if cfg.session, err = parseSession(values["session"]); err != nil {
		return cfg, err
	}
	if cfg.quota, err = parseQuota(values["quota"], cfg); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func optionalBool(values map[string]any, key string, fallback bool) (bool, error) {
	raw, ok := values[key]
	if !ok || raw == nil {
		return fallback, nil
	}
	value, ok := raw.(bool)
	if !ok {
		return false, fmt.Errorf("ai: %s must be a bool, got %T", key, raw)
	}
	return value, nil
}

func parseRetry(raw any) (retryConfig, error) {
	out := defaultRetryConfig()
	if raw == nil {
		return out, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return out, fmt.Errorf("ai: retry must be a map, got %T", raw)
	}
	for key, value := range values {
		var err error
		switch key {
		case "max_attempts":
			out.maxAttempts, err = optionalIntValue(value, "max_attempts", out.maxAttempts)
		case "base_delay":
			out.baseDelay, err = durationValue(value)
		case "max_delay":
			out.maxDelay, err = durationValue(value)
		case "max_retry_after":
			out.maxRetryAfter, err = durationValue(value)
		default:
			return out, fmt.Errorf("ai: retry has unknown key %q (want max_attempts|base_delay|max_delay|max_retry_after)", key)
		}
		if err != nil {
			return out, fmt.Errorf("ai: retry.%s: %w", key, err)
		}
	}
	if out.maxAttempts < 1 || out.maxAttempts > maxRetryAttempts {
		return out, fmt.Errorf("ai: retry.max_attempts must be in [1, %d], got %d", maxRetryAttempts, out.maxAttempts)
	}
	if out.baseDelay < 0 || out.baseDelay > maxRetryBaseDelay {
		return out, fmt.Errorf("ai: retry.base_delay must be in [0, %s], got %s", maxRetryBaseDelay, out.baseDelay)
	}
	if out.maxDelay < out.baseDelay || out.maxDelay > maxRetryMaxDelay {
		return out, fmt.Errorf("ai: retry.max_delay must be in [base_delay, %s], got %s", maxRetryMaxDelay, out.maxDelay)
	}
	if out.maxRetryAfter <= 0 || out.maxRetryAfter > maxRetryAfterLimit {
		return out, fmt.Errorf("ai: retry.max_retry_after must be in (0, %s], got %s", maxRetryAfterLimit, out.maxRetryAfter)
	}
	return out, nil
}

func parseMultimodal(raw any) (coreai.ContentLimits, error) {
	out := coreai.DefaultContentLimits()
	if raw == nil {
		return out, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return coreai.ContentLimits{}, fmt.Errorf("ai: multimodal must be a map, got %T", raw)
	}
	for key, value := range values {
		var err error
		switch key {
		case "max_parts_per_message":
			out.MaxPartsPerMessage, err = optionalIntValue(value, "max_parts_per_message", out.MaxPartsPerMessage)
		case "max_text_runes":
			out.MaxTextRunes, err = optionalIntValue(value, "max_text_runes", out.MaxTextRunes)
		case "max_image_bytes":
			out.MaxImageBytes, err = int64Value(value, "max_image_bytes", out.MaxImageBytes)
		case "max_audio_bytes":
			out.MaxAudioBytes, err = int64Value(value, "max_audio_bytes", out.MaxAudioBytes)
		case "max_file_bytes":
			out.MaxFileBytes, err = int64Value(value, "max_file_bytes", out.MaxFileBytes)
		default:
			return coreai.ContentLimits{}, fmt.Errorf("ai: multimodal has unknown key %q (want max_parts_per_message|max_text_runes|max_image_bytes|max_audio_bytes|max_file_bytes)", key)
		}
		if err != nil {
			return coreai.ContentLimits{}, fmt.Errorf("ai: multimodal.%s: %w", key, err)
		}
	}
	switch {
	case out.MaxPartsPerMessage < 1 || out.MaxPartsPerMessage > maxMultimodalParts:
		return coreai.ContentLimits{}, fmt.Errorf("ai: multimodal.max_parts_per_message must be in [1, %d], got %d", maxMultimodalParts, out.MaxPartsPerMessage)
	case out.MaxTextRunes < 1 || out.MaxTextRunes > maxMultimodalTextRunes:
		return coreai.ContentLimits{}, fmt.Errorf("ai: multimodal.max_text_runes must be in [1, %d], got %d", maxMultimodalTextRunes, out.MaxTextRunes)
	case out.MaxImageBytes <= 0 || out.MaxImageBytes > maxMultimodalImageBytes:
		return coreai.ContentLimits{}, fmt.Errorf("ai: multimodal.max_image_bytes must be in (0, %d], got %d", maxMultimodalImageBytes, out.MaxImageBytes)
	case out.MaxAudioBytes <= 0 || out.MaxAudioBytes > maxMultimodalAudioBytes:
		return coreai.ContentLimits{}, fmt.Errorf("ai: multimodal.max_audio_bytes must be in (0, %d], got %d", maxMultimodalAudioBytes, out.MaxAudioBytes)
	case out.MaxFileBytes <= 0 || out.MaxFileBytes > maxMultimodalFileBytes:
		return coreai.ContentLimits{}, fmt.Errorf("ai: multimodal.max_file_bytes must be in (0, %d], got %d", maxMultimodalFileBytes, out.MaxFileBytes)
	}
	if _, err := coreai.NormalizeContentLimits(out); err != nil {
		return coreai.ContentLimits{}, err
	}
	return out, nil
}

func int64Value(raw any, name string, fallback int64) (int64, error) {
	if raw == nil {
		return fallback, nil
	}
	switch value := raw.(type) {
	case int:
		return int64(value), nil
	case int64:
		return value, nil
	case float64:
		if value != float64(int64(value)) {
			return 0, fmt.Errorf("%s must be an integer", name)
		}
		return int64(value), nil
	default:
		return 0, fmt.Errorf("%s must be an integer, got %T", name, raw)
	}
}

func parseFallback(raw any) (*fallbackConfig, error) {
	if raw == nil {
		return nil, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("ai: fallback must be a map, got %T", raw)
	}
	out := &fallbackConfig{}
	for key, value := range values {
		var err error
		switch key {
		case "provider":
			out.provider, err = stringValue(value)
		case "base_url":
			out.baseURL, err = stringValue(value)
		case "api_key":
			out.apiKey, err = stringValue(value)
		case "api_version":
			out.apiVersion, err = stringValue(value)
		case "model":
			out.model, err = stringValue(value)
		default:
			return nil, fmt.Errorf("ai: fallback has unknown key %q (want provider|base_url|api_key|api_version|model)", key)
		}
		if err != nil {
			return nil, fmt.Errorf("ai: fallback.%s: %w", key, err)
		}
	}
	out.provider = strings.ToLower(strings.TrimSpace(out.provider))
	if out.provider == "" {
		return nil, fmt.Errorf("ai: fallback.provider is required")
	}
	switch out.provider {
	case providerEcho:
		if out.model == "" {
			out.model = "echo"
		}
	case providerOpenAI, providerAnthropic:
	default:
		return nil, fmt.Errorf("ai: fallback.provider must be echo|openai|anthropic, got %q", out.provider)
	}
	return out, nil
}

func validateFallbackConfig(fallback fallbackConfig, cfg pluginConfig) error {
	switch fallback.provider {
	case providerEcho:
		return nil
	case providerOpenAI:
		base := fallback.baseURL
		if base == "" {
			base = defaultBaseURL
		}
		if strings.TrimSpace(fallback.model) == "" {
			return fmt.Errorf("ai: fallback.model is required for provider openai")
		}
		if strings.TrimSpace(fallback.apiKey) == "" {
			return fmt.Errorf("ai: fallback.api_key is required for provider openai")
		}
		if _, err := coreai.NewOpenAIProvider(coreai.OpenAIConfig{
			BaseURL:       base,
			APIKey:        fallback.apiKey,
			Model:         fallback.model,
			Timeout:       cfg.timeout,
			MaxTokens:     cfg.maxTokens,
			ContentLimits: &cfg.contentLimits,
		}); err != nil {
			return fmt.Errorf("ai: fallback: %w", err)
		}
	case providerAnthropic:
		base := fallback.baseURL
		if base == "" {
			base = defaultAnthropicBaseURL
		}
		if strings.TrimSpace(fallback.model) == "" {
			return fmt.Errorf("ai: fallback.model is required for provider anthropic")
		}
		if strings.TrimSpace(fallback.apiKey) == "" {
			return fmt.Errorf("ai: fallback.api_key is required for provider anthropic")
		}
		version := fallback.apiVersion
		if version == "" {
			version = defaultAnthropicVersion
		}
		if _, err := coreai.NewAnthropicProvider(coreai.AnthropicConfig{
			BaseURL:       base,
			APIKey:        fallback.apiKey,
			APIVersion:    version,
			Model:         fallback.model,
			Timeout:       cfg.timeout,
			MaxTokens:     cfg.maxTokens,
			ContentLimits: &cfg.contentLimits,
		}); err != nil {
			return fmt.Errorf("ai: fallback: %w", err)
		}
	}
	return nil
}

// parseHistoryChats 解析按会话 opt-in 的历史白名单（#386）。
//
// 缺省或空列表表示不向任何会话注入历史；每项必须是去空白后非空的会话 ID，
// 重复项去重，非法类型/空白项直接报错。
func parseHistoryChats(raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	var values []string
	switch list := raw.(type) {
	case []string:
		values = list
	case []any:
		values = make([]string, 0, len(list))
		for i, item := range list {
			value, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("ai: history_chats[%d]: expected string, got %T", i, item)
			}
			values = append(values, value)
		}
	default:
		return nil, fmt.Errorf("ai: history_chats must be a string list, got %T", raw)
	}
	if len(values) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for i, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			return nil, fmt.Errorf("ai: history_chats[%d]: chat id is empty", i)
		}
		if seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out, nil
}

// toolAllowed 报告暴露给模型的工具是否在白名单内；空白名单表示全部允许。
func (c pluginConfig) toolAllowed(name string) bool {
	if len(c.tools.allowed) > 0 && !slices.Contains(c.tools.allowed, name) {
		return false
	}
	return true
}

// toolPermission 返回配置覆盖后的权限串。
func (c pluginConfig) toolPermission(name, fallback string) string {
	if permission := strings.TrimSpace(c.tools.permissions[name]); permission != "" {
		return permission
	}
	return fallback
}

func parseTools(raw any) (toolsConfig, error) {
	out := defaultToolsConfig()
	if raw == nil {
		return out, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return out, fmt.Errorf("ai: tools must be a map, got %T", raw)
	}
	for key := range values {
		switch key {
		case "allowed", "permissions", "timeout", "max_concurrency", "approval":
		default:
			return out, fmt.Errorf("ai: tools has unknown key %q (want allowed|permissions|timeout|max_concurrency|approval)", key)
		}
	}
	var err error
	if out.allowed, err = stringList(values["allowed"]); err != nil {
		return out, fmt.Errorf("ai: tools.allowed: %w", err)
	}
	if out.permissions, err = stringMap(values["permissions"]); err != nil {
		return out, fmt.Errorf("ai: tools.permissions: %w", err)
	}
	if rawTimeout, ok := values["timeout"]; ok && rawTimeout != nil {
		out.timeout, err = durationValue(rawTimeout)
		if err != nil {
			return out, fmt.Errorf("ai: tools.timeout: %w", err)
		}
	}
	if out.timeout <= 0 || out.timeout > maxToolTimeout {
		return out, fmt.Errorf("ai: tools.timeout must be in (0, %s], got %s", maxToolTimeout, out.timeout)
	}
	if out.maxConcurrency, err = optionalIntValue(values["max_concurrency"], "max_concurrency", out.maxConcurrency); err != nil {
		return out, fmt.Errorf("ai: tools.max_concurrency: %w", err)
	}
	if out.maxConcurrency < 1 || out.maxConcurrency > maxToolMaxConcurrency {
		return out, fmt.Errorf("ai: tools.max_concurrency must be in [1, %d], got %d", maxToolMaxConcurrency, out.maxConcurrency)
	}
	if rawApproval, ok := values["approval"]; ok && rawApproval != nil {
		approval, ok := rawApproval.(map[string]any)
		if !ok {
			return out, fmt.Errorf("ai: tools.approval must be a map, got %T", rawApproval)
		}
		for key := range approval {
			switch key {
			case "ttl", "fallback":
			default:
				return out, fmt.Errorf("ai: tools.approval has unknown key %q (want ttl|fallback)", key)
			}
		}
		if rawTTL, ok := approval["ttl"]; ok && rawTTL != nil {
			out.approvalTTL, err = durationValue(rawTTL)
			if err != nil {
				return out, fmt.Errorf("ai: tools.approval.ttl: %w", err)
			}
		}
		if rawFallback, ok := approval["fallback"]; ok && rawFallback != nil {
			fallback, err := stringValue(rawFallback)
			if err != nil {
				return out, fmt.Errorf("ai: tools.approval.fallback: %w", err)
			}
			out.approvalFallback = strings.ToLower(fallback)
		}
	}
	if out.approvalTTL <= 0 || out.approvalTTL > maxToolApprovalTTL {
		return out, fmt.Errorf("ai: tools.approval.ttl must be in (0, %s], got %s", maxToolApprovalTTL, out.approvalTTL)
	}
	if out.approvalFallback == "" {
		out.approvalFallback = approvalFallbackDeny
	}
	if out.approvalFallback != approvalFallbackDeny {
		return out, fmt.Errorf("ai: tools.approval.fallback must be %q (sensitive tools fail closed without interaction tokens), got %q", approvalFallbackDeny, out.approvalFallback)
	}
	return out, nil
}

func parseMCP(raw any) (mcpConfig, error) {
	out := mcpConfig{reconnect: defaultMCPReconnectConfig()}
	if raw == nil {
		return out, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return out, fmt.Errorf("ai: mcp must be a map, got %T", raw)
	}
	for key := range values {
		if key != "servers" && key != "reconnect" {
			return out, fmt.Errorf("ai: mcp has unknown key %q (want servers|reconnect)", key)
		}
	}
	if rawReconnect, ok := values["reconnect"]; ok && rawReconnect != nil {
		reconnect, err := parseMCPReconnect(rawReconnect, defaultMCPReconnectConfig())
		if err != nil {
			return out, fmt.Errorf("ai: mcp.reconnect: %w", err)
		}
		out.reconnect = reconnect
	}
	serversRaw, ok := values["servers"]
	if !ok || serversRaw == nil {
		return out, nil
	}
	items, ok := serversRaw.([]any)
	if !ok {
		return out, fmt.Errorf("ai: mcp.servers must be a list, got %T", serversRaw)
	}
	if len(items) > maxMCPServers {
		return out, fmt.Errorf("ai: mcp.servers exceeds %d entries", maxMCPServers)
	}
	seen := make(map[string]bool, len(items))
	for i, item := range items {
		values, ok := item.(map[string]any)
		if !ok {
			return out, fmt.Errorf("ai: mcp.servers[%d] must be a map, got %T", i, item)
		}
		server := mcpServerConfig{
			timeout:   defaultMCPTimeout,
			resources: defaultMCPResourcesConfig(),
			prompts:   defaultMCPPromptsConfig(),
		}
		allowlistSet := false
		for key, value := range values {
			switch key {
			case "name", "transport", "url", "headers", "timeout", "allow_tools", "deny_tools",
				"allow_insecure_http", "command", "args", "env", "env_allowlist", "cwd", "protocol_version", "reconnect",
				"resources", "prompts":
			default:
				return out, fmt.Errorf("ai: mcp.servers[%d] has unknown key %q", i, key)
			}
			var err error
			switch key {
			case "name":
				server.name, err = stringValue(value)
			case "resources":
				server.resources, err = parseMCPResources(value)
			case "prompts":
				server.prompts, err = parseMCPPrompts(value)
			case "transport":
				server.transport, err = stringValue(value)
			case "url":
				server.url, err = stringValue(value)
			case "timeout":
				server.timeout, err = durationValue(value)
			case "allow_tools":
				server.allowTools, err = stringList(value)
			case "deny_tools":
				server.denyTools, err = stringList(value)
			case "allow_insecure_http":
				var flag bool
				flag, ok = value.(bool)
				if !ok {
					err = fmt.Errorf("expected bool, got %T", value)
				}
				server.allowInsecureHTTP = flag
			case "headers":
				server.headers, err = stringMap(value)
			case "command":
				server.command, err = stringValue(value)
			case "cwd":
				server.cwd, err = stringValue(value)
			case "protocol_version":
				server.protocolVersion, err = stringValue(value)
			case "args":
				server.args, err = stringListExact(value)
				if err == nil && len(server.args) > maxMCPArgs {
					err = fmt.Errorf("exceeds %d args", maxMCPArgs)
				}
			case "env":
				server.env, err = stringMap(value)
			case "env_allowlist":
				allowlistSet = true
				server.envAllowlist, err = stringList(value)
				if err == nil && server.envAllowlist == nil {
					server.envAllowlist = []string{}
				}
			case "reconnect":
				if value == nil {
					continue
				}
				var merged mcpReconnectConfig
				merged, err = parseMCPReconnect(value, out.reconnect)
				if err == nil {
					server.reconnect = &merged
				}
			}
			if err != nil {
				return out, fmt.Errorf("ai: mcp.servers[%d].%s: %w", i, key, err)
			}
		}
		server.name = strings.TrimSpace(server.name)
		server.url = strings.TrimSpace(server.url)
		server.command = strings.TrimSpace(server.command)
		server.cwd = strings.TrimSpace(server.cwd)
		if server.name == "" {
			return out, fmt.Errorf("ai: mcp.servers[%d].name is required", i)
		}
		if seen[server.name] {
			return out, fmt.Errorf("ai: duplicate mcp server name %q", server.name)
		}
		if server.timeout <= 0 || server.timeout > maxProviderTimeout {
			return out, fmt.Errorf("ai: mcp server %s: timeout must be in (0, %s]", server.name, maxProviderTimeout)
		}
		if !allowlistSet {
			server.envAllowlist = nil
		}
		if err := validateMCPResourcesForServer(server.name, &server.resources); err != nil {
			return out, fmt.Errorf("ai: mcp.servers[%d]: %w", i, err)
		}
		if err := validateBuiltinMCPServer(server, out.reconnect); err != nil {
			return out, fmt.Errorf("ai: mcp.servers[%d]: %w", i, err)
		}
		seen[server.name] = true
		out.servers = append(out.servers, server)
	}
	return out, nil
}

func validateBuiltinMCPServer(server mcpServerConfig, globalReconnect mcpReconnectConfig) error {
	reconnect := server.effectiveReconnect(globalReconnect)
	cfg := coreai.MCPConfig{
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
		Reconnect: coreai.MCPReconnectConfig{
			Enabled:     reconnect.enabled,
			MaxAttempts: reconnect.maxAttempts,
			BaseDelay:   reconnect.baseDelay,
			MaxDelay:    reconnect.maxDelay,
		},
		MaxResourceBytes: server.resources.MaxContentBytes,
		MaxResourceLines: server.resources.MaxLines,
		MaxPromptBytes:   server.prompts.MaxContentBytes,
		MaxPromptLines:   server.prompts.MaxLines,
	}
	return coreai.ValidateMCPConfig(cfg)
}

func parseMCPResources(raw any) (mcpResourcesConfig, error) {
	out := defaultMCPResourcesConfig()
	if raw == nil {
		return out, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return out, fmt.Errorf("resources must be a map, got %T", raw)
	}
	for key, value := range values {
		var err error
		switch key {
		case "allowed_schemes":
			var schemes []string
			schemes, err = stringListExact(value)
			if err == nil {
				if len(schemes) == 0 {
					err = fmt.Errorf("must list at least one scheme")
				} else if len(schemes) > 16 {
					err = fmt.Errorf("exceeds 16 schemes")
				} else {
					seen := make(map[string]bool, len(schemes))
					normalized := make([]string, 0, len(schemes))
					for i, rawScheme := range schemes {
						scheme, serr := normalizeMCPScheme(rawScheme)
						if serr != nil {
							err = fmt.Errorf("element %d: %v", i, serr)
							break
						}
						if seen[scheme] {
							continue
						}
						seen[scheme] = true
						normalized = append(normalized, scheme)
					}
					if err == nil {
						out.AllowedSchemes = normalized
					}
				}
			}
		case "allow":
			var list []string
			list, err = stringListExact(value)
			if err == nil {
				out.Allow, err = normalizeMCPPatternList(list, maxMCPResourcePatternLen, maxMCPResourcePatterns, "allow")
			}
		case "deny":
			var list []string
			list, err = stringListExact(value)
			if err == nil {
				out.Deny, err = normalizeMCPPatternList(list, maxMCPResourcePatternLen, maxMCPResourcePatterns, "deny")
			}
		case "allow_templates":
			var list []string
			list, err = stringListExact(value)
			if err == nil {
				out.AllowTemplates, err = normalizeMCPPatternList(list, maxMCPResourcePatternLen, maxMCPResourcePatterns, "allow_templates")
			}
		case "deny_templates":
			var list []string
			list, err = stringListExact(value)
			if err == nil {
				out.DenyTemplates, err = normalizeMCPPatternList(list, maxMCPResourcePatternLen, maxMCPResourcePatterns, "deny_templates")
			}
		case "max_content_bytes":
			out.MaxContentBytes, err = int64ValueStrict(value, "max_content_bytes")
		case "max_lines":
			out.MaxLines, err = optionalIntValue(value, "max_lines", out.MaxLines)
		case "expose":
			out.Expose, err = parseMCPResourceExpose(value)
		default:
			return out, fmt.Errorf("resources has unknown key %q (want allowed_schemes|allow|deny|allow_templates|deny_templates|max_content_bytes|max_lines|expose)", key)
		}
		if err != nil {
			return out, fmt.Errorf("%s: %w", key, err)
		}
	}
	if out.MaxContentBytes <= 0 || out.MaxContentBytes > maxMCPContentBytesLimit {
		return out, fmt.Errorf("max_content_bytes must be in (0, %d], got %d", int64(maxMCPContentBytesLimit), out.MaxContentBytes)
	}
	if out.MaxLines < 1 || out.MaxLines > maxMCPContentLinesLimit {
		return out, fmt.Errorf("max_lines must be in [1, %d], got %d", maxMCPContentLinesLimit, out.MaxLines)
	}
	return out, nil
}

func parseMCPResourceExpose(raw any) ([]mcpResourceExposeConfig, error) {
	if raw == nil {
		return nil, nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("expose must be a list, got %T", raw)
	}
	if len(items) > maxMCPResourceExpose {
		return nil, fmt.Errorf("expose exceeds %d entries", maxMCPResourceExpose)
	}
	out := make([]mcpResourceExposeConfig, 0, len(items))
	for i, item := range items {
		values, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("expose[%d] must be a map, got %T", i, item)
		}
		var entry mcpResourceExposeConfig
		for key, value := range values {
			var err error
			switch key {
			case "alias":
				entry.Alias, err = stringValue(value)
			case "uri":
				entry.URI, err = stringValue(value)
			case "name":
				entry.Name, err = stringValue(value)
			case "description":
				entry.Description, err = stringValue(value)
			default:
				return nil, fmt.Errorf("expose[%d] has unknown key %q (want alias|uri|name|description)", i, key)
			}
			if err != nil {
				return nil, fmt.Errorf("expose[%d].%s: %w", i, key, err)
			}
		}
		out = append(out, entry)
	}
	return out, nil
}

func validateMCPResourcesForServer(serverName string, resources *mcpResourcesConfig) error {
	if resources == nil {
		return nil
	}
	seenNames := make(map[string]bool, len(resources.Expose))
	for i := range resources.Expose {
		entry := &resources.Expose[i]
		if err := validateMCPResourceExposeEntry(serverName, *resources, entry); err != nil {
			return fmt.Errorf("resources.expose[%d]: %w", i, err)
		}
		toolName := resourceExposeToolName(serverName, *entry)
		if seenNames[toolName] {
			return fmt.Errorf("resources.expose[%d]: duplicate exposed tool name %q", i, toolName)
		}
		seenNames[toolName] = true
	}
	return nil
}

func parseMCPPrompts(raw any) (mcpPromptsConfig, error) {
	out := defaultMCPPromptsConfig()
	if raw == nil {
		return out, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return out, fmt.Errorf("prompts must be a map, got %T", raw)
	}
	for key, value := range values {
		var err error
		switch key {
		case "allow":
			var list []string
			list, err = stringListExact(value)
			if err == nil {
				out.Allow, err = normalizeMCPPatternList(list, maxMCPPromptPatternLen, maxMCPPromptPatterns, "allow")
			}
		case "deny":
			var list []string
			list, err = stringListExact(value)
			if err == nil {
				out.Deny, err = normalizeMCPPatternList(list, maxMCPPromptPatternLen, maxMCPPromptPatterns, "deny")
			}
		case "max_content_bytes":
			out.MaxContentBytes, err = int64ValueStrict(value, "max_content_bytes")
		case "max_lines":
			out.MaxLines, err = optionalIntValue(value, "max_lines", out.MaxLines)
		case "max_arguments":
			out.MaxArguments, err = optionalIntValue(value, "max_arguments", out.MaxArguments)
		default:
			return out, fmt.Errorf("prompts has unknown key %q (want allow|deny|max_content_bytes|max_lines|max_arguments)", key)
		}
		if err != nil {
			return out, fmt.Errorf("%s: %w", key, err)
		}
	}
	if out.MaxContentBytes <= 0 || out.MaxContentBytes > maxMCPContentBytesLimit {
		return out, fmt.Errorf("max_content_bytes must be in (0, %d], got %d", int64(maxMCPContentBytesLimit), out.MaxContentBytes)
	}
	if out.MaxLines < 1 || out.MaxLines > maxMCPContentLinesLimit {
		return out, fmt.Errorf("max_lines must be in [1, %d], got %d", maxMCPContentLinesLimit, out.MaxLines)
	}
	if out.MaxArguments < 1 || out.MaxArguments > maxMCPPromptArgumentsLimit {
		return out, fmt.Errorf("max_arguments must be in [1, %d], got %d", maxMCPPromptArgumentsLimit, out.MaxArguments)
	}
	return out, nil
}

func parseMCPReconnect(raw any, base mcpReconnectConfig) (mcpReconnectConfig, error) {
	out := base
	values, ok := raw.(map[string]any)
	if !ok {
		return out, fmt.Errorf("must be a map, got %T", raw)
	}
	for key, value := range values {
		var err error
		switch key {
		case "enabled":
			flag, ok := value.(bool)
			if !ok {
				return out, fmt.Errorf("enabled must be a bool, got %T", value)
			}
			out.enabled = flag
		case "max_attempts":
			out.maxAttempts, err = optionalIntValue(value, "max_attempts", out.maxAttempts)
		case "base_delay":
			out.baseDelay, err = durationValue(value)
		case "max_delay":
			out.maxDelay, err = durationValue(value)
		default:
			return out, fmt.Errorf("unknown key %q (want enabled|max_attempts|base_delay|max_delay)", key)
		}
		if err != nil {
			return out, fmt.Errorf("%s: %w", key, err)
		}
	}
	if out.maxAttempts < 1 || out.maxAttempts > maxMCPReconnectAttempts {
		return out, fmt.Errorf("max_attempts must be in [1, %d], got %d", maxMCPReconnectAttempts, out.maxAttempts)
	}
	if out.baseDelay < 0 || out.baseDelay > maxMCPReconnectBase {
		return out, fmt.Errorf("base_delay must be in [0, %s], got %s", maxMCPReconnectBase, out.baseDelay)
	}
	if out.maxDelay < out.baseDelay || out.maxDelay > maxMCPReconnectMax {
		return out, fmt.Errorf("max_delay must be in [base_delay, %s], got %s", maxMCPReconnectMax, out.maxDelay)
	}
	return out, nil
}

func stringListExact(raw any) ([]string, error) {
	if raw == nil {
		return []string{}, nil
	}
	switch values := raw.(type) {
	case []string:
		return append([]string{}, values...), nil
	case []any:
		out := make([]string, 0, len(values))
		for i, item := range values {
			value, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("element %d: expected string, got %T", i, item)
			}
			out = append(out, value)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("expected string list, got %T", raw)
	}
}

func parseKB(raw any) (kbConfig, error) {
	out := defaultKBConfig()
	if raw == nil {
		return out, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return out, fmt.Errorf("ai: kb must be a map, got %T", raw)
	}
	for key, value := range values {
		var err error
		switch key {
		case "backend":
			out.backend, err = stringValue(value)
		case "dir":
			out.dir, err = stringValue(value)
		case "chunk":
			out.chunk, err = parseKBChunk(value)
		case "embedding":
			out.embedding, err = parseKBEmbedding(value)
		case "retrieval":
			out.retrieval, err = parseKBRetrieval(value)
		case "index":
			out.index, err = parseKBIndex(value)
		case "scope":
			out.scope, err = parseKBScope(value)
		default:
			return out, fmt.Errorf("ai: kb has unknown key %q (want backend|dir|chunk|embedding|retrieval|index|scope)", key)
		}
		if err != nil {
			return out, fmt.Errorf("ai: kb.%s: %w", key, err)
		}
	}
	out.backend = strings.ToLower(strings.TrimSpace(out.backend))
	if out.backend == "" {
		out.backend = defaultKBBackend
	}
	switch out.backend {
	case "state", "file":
	default:
		return out, fmt.Errorf("ai: kb.backend must be state|file, got %q", out.backend)
	}
	out.dir = strings.TrimSpace(out.dir)
	return out, nil
}

func parseKBChunk(raw any) (kbChunkConfig, error) {
	out := defaultKBChunkConfig()
	if raw == nil {
		return out, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return out, fmt.Errorf("chunk must be a map, got %T", raw)
	}
	overlapSet := false
	for key, value := range values {
		var err error
		switch key {
		case "max_runes":
			out.maxRunes, err = optionalIntValue(value, "max_runes", out.maxRunes)
		case "overlap_runes":
			overlapSet = true
			out.overlapRunes, err = optionalIntValue(value, "overlap_runes", out.overlapRunes)
		case "max_chunks":
			out.maxChunks, err = optionalIntValue(value, "max_chunks", out.maxChunks)
		default:
			return out, fmt.Errorf("chunk has unknown key %q (want max_runes|overlap_runes|max_chunks)", key)
		}
		if err != nil {
			return out, fmt.Errorf("%s: %w", key, err)
		}
	}
	if out.maxRunes < minKBChunkMaxRunes || out.maxRunes > maxKBChunkMaxRunes {
		return out, fmt.Errorf("chunk.max_runes must be in [%d, %d], got %d", minKBChunkMaxRunes, maxKBChunkMaxRunes, out.maxRunes)
	}
	if !overlapSet && out.maxRunes <= out.overlapRunes {
		out.overlapRunes = out.maxRunes / 2
	}
	if out.overlapRunes < 0 || out.overlapRunes >= out.maxRunes {
		return out, fmt.Errorf("chunk.overlap_runes must be in [0, max_runes), got %d (max_runes=%d)", out.overlapRunes, out.maxRunes)
	}
	if out.maxChunks < 1 || out.maxChunks > maxKBChunkMaxChunks {
		return out, fmt.Errorf("chunk.max_chunks must be in [1, %d], got %d", maxKBChunkMaxChunks, out.maxChunks)
	}
	return out, nil
}

func parseKBEmbedding(raw any) (kbEmbeddingConfig, error) {
	out := defaultKBEmbeddingConfig()
	if raw == nil {
		return out, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return out, fmt.Errorf("embedding must be a map, got %T", raw)
	}
	for key, value := range values {
		var err error
		switch key {
		case "provider":
			out.provider, err = stringValue(value)
		case "model":
			out.model, err = stringValue(value)
		case "base_url":
			out.baseURL, err = stringValue(value)
		case "api_key":
			out.apiKey, err = stringValue(value)
		case "dimension":
			out.dimension, err = optionalIntValue(value, "dimension", out.dimension)
		case "timeout":
			out.timeout, err = durationValue(value)
		case "batch_size":
			out.batchSize, err = optionalIntValue(value, "batch_size", out.batchSize)
		case "on_error":
			out.onError, err = stringValue(value)
		default:
			return out, fmt.Errorf("embedding has unknown key %q (want provider|model|base_url|api_key|dimension|timeout|batch_size|on_error)", key)
		}
		if err != nil {
			return out, fmt.Errorf("%s: %w", key, err)
		}
	}
	out.provider = strings.ToLower(strings.TrimSpace(out.provider))
	if out.provider == "" || out.provider == "disabled" || out.provider == "off" {
		out.provider = defaultKBEmbeddingProvider
	}
	out.onError = strings.ToLower(strings.TrimSpace(out.onError))
	if out.onError == "" {
		out.onError = defaultKBEmbeddingOnError
	}
	switch out.onError {
	case "fail", "fallback":
	default:
		return out, fmt.Errorf("embedding.on_error must be fail|fallback, got %q", out.onError)
	}
	if out.batchSize < 1 || out.batchSize > maxKBEmbeddingBatchSize {
		return out, fmt.Errorf("embedding.batch_size must be in [1, %d], got %d", maxKBEmbeddingBatchSize, out.batchSize)
	}
	if out.timeout <= 0 || out.timeout > maxProviderTimeout {
		return out, fmt.Errorf("embedding.timeout must be in (0, %s], got %s", maxProviderTimeout, out.timeout)
	}
	if out.dimension < 0 || out.dimension > maxKBEmbeddingDimension {
		return out, fmt.Errorf("embedding.dimension must be in [0, %d], got %d", maxKBEmbeddingDimension, out.dimension)
	}
	switch out.provider {
	case "none":
		out.model = ""
		out.baseURL = ""
		out.apiKey = ""
		out.dimension = 0
	case "fake":
		if out.model == "" {
			out.model = defaultKBEmbeddingFakeModel
		}
		if out.dimension == 0 {
			out.dimension = defaultKBEmbeddingFakeDim
		}
	case "openai":
		if out.baseURL == "" {
			out.baseURL = defaultBaseURL
		}
		if out.model == "" {
			return out, fmt.Errorf("embedding.model is required for provider openai")
		}
		if out.apiKey == "" {
			return out, fmt.Errorf("embedding.api_key is required for provider openai")
		}
		if _, err := coreai.NewOpenAIEmbeddingProvider(coreai.OpenAIEmbeddingConfig{
			BaseURL:   out.baseURL,
			APIKey:    out.apiKey,
			Model:     out.model,
			Dimension: out.dimension,
			Timeout:   out.timeout,
		}); err != nil {
			return out, err
		}
	default:
		return out, fmt.Errorf("embedding.provider must be none|fake|openai, got %q", out.provider)
	}
	return out, nil
}

func parseKBRetrieval(raw any) (kbRetrievalConfig, error) {
	out := defaultKBRetrievalConfig()
	if raw == nil {
		return out, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return out, fmt.Errorf("retrieval must be a map, got %T", raw)
	}
	lexicalSet, vectorSet := false, false
	for key, value := range values {
		var err error
		switch key {
		case "mode":
			out.mode, err = stringValue(value)
		case "lexical_weight":
			lexicalSet = true
			out.lexicalWeight, err = optionalFloatValue(value, "lexical_weight", out.lexicalWeight)
		case "vector_weight":
			vectorSet = true
			out.vectorWeight, err = optionalFloatValue(value, "vector_weight", out.vectorWeight)
		case "max_query_runes":
			out.maxQueryRunes, err = optionalIntValue(value, "max_query_runes", out.maxQueryRunes)
		default:
			return out, fmt.Errorf("retrieval has unknown key %q (want mode|lexical_weight|vector_weight|max_query_runes)", key)
		}
		if err != nil {
			return out, fmt.Errorf("%s: %w", key, err)
		}
	}
	out.mode = strings.ToLower(strings.TrimSpace(out.mode))
	if out.mode == "" {
		out.mode = defaultKBRetrievalMode
	}
	switch out.mode {
	case "auto", "keyword", "hybrid":
	default:
		return out, fmt.Errorf("retrieval.mode must be auto|keyword|hybrid, got %q", out.mode)
	}
	if lexicalSet && vectorSet && out.lexicalWeight == 0 && out.vectorWeight == 0 {
		return out, fmt.Errorf("retrieval.lexical_weight and vector_weight cannot both be zero")
	}
	if math.IsNaN(out.lexicalWeight) || math.IsInf(out.lexicalWeight, 0) || out.lexicalWeight < 0 || out.lexicalWeight > 1e6 {
		return out, fmt.Errorf("retrieval.lexical_weight must be finite and >= 0")
	}
	if math.IsNaN(out.vectorWeight) || math.IsInf(out.vectorWeight, 0) || out.vectorWeight < 0 || out.vectorWeight > 1e6 {
		return out, fmt.Errorf("retrieval.vector_weight must be finite and >= 0")
	}
	if out.lexicalWeight+out.vectorWeight <= 0 {
		return out, fmt.Errorf("retrieval.lexical_weight and vector_weight cannot both be zero")
	}
	if out.maxQueryRunes < minKBRetrievalMaxQuery || out.maxQueryRunes > maxKBRetrievalMaxQuery {
		return out, fmt.Errorf("retrieval.max_query_runes must be in [%d, %d], got %d", minKBRetrievalMaxQuery, maxKBRetrievalMaxQuery, out.maxQueryRunes)
	}
	return out, nil
}

func parseKBScope(raw any) (kbScopeConfig, error) {
	out := defaultKBScopeConfig()
	if raw == nil {
		return out, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return out, fmt.Errorf("scope must be a map, got %T", raw)
	}
	for key, value := range values {
		if key != "default_visibility" {
			return out, fmt.Errorf("scope has unknown key %q (want default_visibility)", key)
		}
		visibility, err := stringValue(value)
		if err != nil {
			return out, fmt.Errorf("default_visibility: %w", err)
		}
		out.defaultVisibility = strings.ToLower(strings.TrimSpace(visibility))
	}
	if out.defaultVisibility == "" {
		out.defaultVisibility = defaultKBScopeVisibility
	}
	switch out.defaultVisibility {
	case "public", "restricted":
	default:
		return out, fmt.Errorf("scope.default_visibility must be public|restricted, got %q", out.defaultVisibility)
	}
	return out, nil
}

func parseKBIndex(raw any) (kbIndexConfig, error) {
	out := kbIndexConfig{backend: defaultKBIndexBackend}
	if raw == nil {
		return out, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return out, fmt.Errorf("index must be a map, got %T", raw)
	}
	for key, value := range values {
		if key != "backend" {
			return out, fmt.Errorf("index has unknown key %q (want backend)", key)
		}
		backend, err := stringValue(value)
		if err != nil {
			return out, fmt.Errorf("backend: %w", err)
		}
		out.backend = strings.ToLower(strings.TrimSpace(backend))
	}
	if out.backend == "" {
		out.backend = defaultKBIndexBackend
	}
	if out.backend != "state" {
		return out, fmt.Errorf("index.backend must be state (in-state implementation), got %q", out.backend)
	}
	return out, nil
}

func optionalIntValue(raw any, name string, fallback int) (int, error) {
	if raw == nil {
		return fallback, nil
	}
	value, err := optionalInt(map[string]any{name: raw}, name, fallback)
	if err != nil {
		return 0, err
	}
	return value, nil
}

func optionalFloatValue(raw any, name string, fallback float64) (float64, error) {
	if raw == nil {
		return fallback, nil
	}
	switch value := raw.(type) {
	case float64:
		return value, nil
	case float32:
		return float64(value), nil
	case int:
		return float64(value), nil
	case int64:
		return float64(value), nil
	default:
		return 0, fmt.Errorf("%s must be a number, got %T", name, raw)
	}
}

func optionalString(values map[string]any, key string) (string, error) {
	raw, ok := values[key]
	if !ok || raw == nil {
		return "", nil
	}
	return stringValue(raw)
}

func optionalInt(values map[string]any, key string, fallback int) (int, error) {
	raw, ok := values[key]
	if !ok || raw == nil {
		return fallback, nil
	}
	switch value := raw.(type) {
	case int:
		return value, nil
	case int64:
		return int(value), nil
	case float64:
		if value != float64(int(value)) {
			return 0, fmt.Errorf("%s must be an integer", key)
		}
		return int(value), nil
	default:
		return 0, fmt.Errorf("%s must be an integer, got %T", key, raw)
	}
}

func optionalDuration(values map[string]any, key string, fallback time.Duration) (time.Duration, error) {
	raw, ok := values[key]
	if !ok || raw == nil {
		return fallback, nil
	}
	return durationValue(raw)
}

func durationValue(raw any) (time.Duration, error) {
	switch value := raw.(type) {
	case time.Duration:
		return value, nil
	case string:
		parsed, err := time.ParseDuration(strings.TrimSpace(value))
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q", value)
		}
		return parsed, nil
	default:
		return 0, fmt.Errorf("expected duration, got %T", raw)
	}
}

func stringValue(raw any) (string, error) {
	value, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("expected string, got %T", raw)
	}
	return strings.TrimSpace(value), nil
}

func stringList(raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	switch values := raw.(type) {
	case []string:
		return append([]string(nil), values...), nil
	case []any:
		out := make([]string, 0, len(values))
		for i, item := range values {
			value, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("element %d: expected string, got %T", i, item)
			}
			if value = strings.TrimSpace(value); value != "" {
				out = append(out, value)
			}
		}
		return out, nil
	default:
		return nil, fmt.Errorf("expected string list, got %T", raw)
	}
}

func stringMap(raw any) (map[string]string, error) {
	if raw == nil {
		return nil, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("expected map, got %T", raw)
	}
	out := make(map[string]string, len(values))
	for key, item := range values {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		value, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("key %q: expected string, got %T", key, item)
		}
		out[key] = value
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// parseSession 解析会话记忆、保留、预算/限速默认与模型白名单（#434）。
func parseSession(raw any) (sessionConfig, error) {
	out := defaultSessionConfig()
	if raw == nil {
		return out, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return out, fmt.Errorf("ai: session must be a map, got %T", raw)
	}
	for key, value := range values {
		var err error
		switch key {
		case "enabled":
			out.enabled, err = boolValue(value, "enabled")
		case "history_mode":
			var mode string
			mode, err = stringValue(value)
			if err == nil {
				out.historyMode, err = normalizeHistoryMode(mode)
			}
		case "history_limit":
			out.historyLimit, err = optionalIntValue(value, "history_limit", out.historyLimit)
		case "max_messages":
			out.maxMessages, err = optionalIntValue(value, "max_messages", out.maxMessages)
		case "retention_days":
			out.retentionDays, err = optionalIntValue(value, "retention_days", out.retentionDays)
		case "cleanup_interval":
			out.cleanupInterval, err = durationValue(value)
		case "max_chats":
			out.maxChats, err = optionalIntValue(value, "max_chats", out.maxChats)
		case "allowed_models":
			out.allowedModels, err = parseSessionModels(value)
		case "cost_per_1k_tokens":
			out.costPer1KTokens, err = floatValue(value, "cost_per_1k_tokens")
		case "default_budget_tokens":
			out.defaultBudgetToken, err = int64ValueStrict(value, "default_budget_tokens")
		case "default_budget_cost":
			out.defaultBudgetCost, err = floatValue(value, "default_budget_cost")
		case "default_rate_limit":
			out.defaultRateLimit, err = optionalIntValue(value, "default_rate_limit", out.defaultRateLimit)
		case "rate_window":
			out.rateWindow, err = durationValue(value)
		default:
			return out, fmt.Errorf("ai: session has unknown key %q (want enabled|history_mode|history_limit|max_messages|retention_days|cleanup_interval|max_chats|allowed_models|cost_per_1k_tokens|default_budget_tokens|default_budget_cost|default_rate_limit|rate_window)", key)
		}
		if err != nil {
			return out, fmt.Errorf("ai: session.%s: %w", key, err)
		}
	}
	out.historyMode = strings.ToLower(strings.TrimSpace(out.historyMode))
	if out.historyMode == "" {
		out.historyMode = defaultSessionHistoryMode
	}
	if out.historyMode != HistoryModeSession && out.historyMode != HistoryModeMessagelog &&
		out.historyMode != HistoryModeHybrid && out.historyMode != HistoryModeOff {
		return out, fmt.Errorf("ai: session.history_mode must be session|messagelog|hybrid|off, got %q", out.historyMode)
	}
	if out.historyLimit < 0 || out.historyLimit > maxHistoryLimit {
		return out, fmt.Errorf("ai: session.history_limit must be in [0, %d]", maxHistoryLimit)
	}
	if out.maxMessages < 1 || out.maxMessages > maxSessionMaxMessages {
		return out, fmt.Errorf("ai: session.max_messages must be in [1, %d]", maxSessionMaxMessages)
	}
	if out.retentionDays < 0 || out.retentionDays > maxSessionRetentionDays {
		return out, fmt.Errorf("ai: session.retention_days must be in [0, %d]", maxSessionRetentionDays)
	}
	if out.cleanupInterval < 0 || out.cleanupInterval > maxSessionCleanupInterval {
		return out, fmt.Errorf("ai: session.cleanup_interval must be in [0, %s]", maxSessionCleanupInterval)
	}
	if out.maxChats < 1 || out.maxChats > maxSessionMaxChats {
		return out, fmt.Errorf("ai: session.max_chats must be in [1, %d]", maxSessionMaxChats)
	}
	if math.IsNaN(out.costPer1KTokens) || math.IsInf(out.costPer1KTokens, 0) ||
		out.costPer1KTokens < 0 || out.costPer1KTokens > maxSessionCostPer1KTokens {
		return out, fmt.Errorf("ai: session.cost_per_1k_tokens must be finite and in [0, %v]", maxSessionCostPer1KTokens)
	}
	if out.defaultBudgetToken < 0 || out.defaultBudgetToken > maxSessionBudgetTokens {
		return out, fmt.Errorf("ai: session.default_budget_tokens must be in [0, %d]", int64(maxSessionBudgetTokens))
	}
	if math.IsNaN(out.defaultBudgetCost) || math.IsInf(out.defaultBudgetCost, 0) ||
		out.defaultBudgetCost < 0 || out.defaultBudgetCost > maxSessionBudgetCost {
		return out, fmt.Errorf("ai: session.default_budget_cost must be finite and in [0, %v]", maxSessionBudgetCost)
	}
	if out.defaultBudgetCost > 0 && out.costPer1KTokens <= 0 {
		return out, fmt.Errorf("ai: session.default_budget_cost requires session.cost_per_1k_tokens > 0")
	}
	if out.defaultRateLimit < 0 || out.defaultRateLimit > maxSessionRateLimit {
		return out, fmt.Errorf("ai: session.default_rate_limit must be in [0, %d]", maxSessionRateLimit)
	}
	if out.rateWindow <= 0 || out.rateWindow > maxSessionRateWindow {
		return out, fmt.Errorf("ai: session.rate_window must be in (0, %s]", maxSessionRateWindow)
	}
	return out, nil
}

// normalizeHistoryMode 归一化历史模式并拒绝未知值。
func normalizeHistoryMode(raw string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(raw))
	switch mode {
	case "", HistoryModeSession:
		return HistoryModeSession, nil
	case HistoryModeMessagelog, "message_log", "msglog":
		return HistoryModeMessagelog, nil
	case HistoryModeHybrid, "both":
		return HistoryModeHybrid, nil
	case HistoryModeOff, "none", "disabled":
		return HistoryModeOff, nil
	default:
		return "", fmt.Errorf("history_mode must be session|messagelog|hybrid|off, got %q", raw)
	}
}

func parseSessionModels(raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	var values []string
	switch list := raw.(type) {
	case []string:
		values = list
	case []any:
		values = make([]string, 0, len(list))
		for i, item := range list {
			value, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("allowed_models[%d]: expected string, got %T", i, item)
			}
			values = append(values, value)
		}
	default:
		return nil, fmt.Errorf("allowed_models must be a string list, got %T", raw)
	}
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for i, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			return nil, fmt.Errorf("allowed_models[%d]: model name is empty", i)
		}
		if len([]rune(value)) > maxSessionModelNameRunes {
			return nil, fmt.Errorf("allowed_models[%d]: model name exceeds %d characters", i, maxSessionModelNameRunes)
		}
		if seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	if len(out) > maxSessionAllowedModels {
		return nil, fmt.Errorf("allowed_models exceeds %d entries", maxSessionAllowedModels)
	}
	return out, nil
}

func boolValue(raw any, name string) (bool, error) {
	value, ok := raw.(bool)
	if !ok {
		return false, fmt.Errorf("%s must be a bool, got %T", name, raw)
	}
	return value, nil
}

func floatValue(raw any, name string) (float64, error) {
	switch value := raw.(type) {
	case float64:
		return value, nil
	case float32:
		return float64(value), nil
	case int:
		return float64(value), nil
	case int64:
		return float64(value), nil
	default:
		return 0, fmt.Errorf("%s must be a number, got %T", name, raw)
	}
}

func int64ValueStrict(raw any, name string) (int64, error) {
	switch value := raw.(type) {
	case int:
		return int64(value), nil
	case int64:
		return value, nil
	case float64:
		if math.IsNaN(value) || math.IsInf(value, 0) || value != math.Trunc(value) {
			return 0, fmt.Errorf("%s must be an integer", name)
		}
		return int64(value), nil
	default:
		return 0, fmt.Errorf("%s must be an integer, got %T", name, raw)
	}
}
