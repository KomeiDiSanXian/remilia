# AI、MCP 与知识库运维

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-20；实现 #188、#434、#438、#436、#437、#435、#556、#559、#584、#585）
> v1 的 AI/MCP/知识库实现约 3 万行，依赖 permission、storage、message history、
> tools 与 FSM，**没有逐行移植**。v2 提供的是新的最小路径：Provider + 工具权限 +
> MCP 客户端 + state 知识库（#438 增加确定性分块、嵌入提供方、in-state 向量索引与
> BM25+向量混合检索，默认仍保持关键词 BM25；#556 增加文档 scope/ACL、检索过滤、
> citation 溯源、管理员 scope 命令/增量迁移与有界指标，默认 public 保持兼容；
> #436 增加 Provider 能力契约、
> Anthropic Messages 兼容 Provider、多模态引用消息、流式工具/推理增量与重试/回退
> 策略；#437 补齐 MCP 的 Streamable HTTP/旧版 SSE/stdio 传输、分页、通知刷新、
> 有界重连与生命周期清理；#434 增加按账号+会话持久化的会话记忆、会话控制命令、
> 每会话策略/模型白名单/预算/限速与保留清理，默认仍保持 opt-in；#584 增加跨会话
> 账号级 AI 用量配额与原子预留/结算/清理；#585 增加 MCP resources/prompts 客户端
> 原语、只读资源工具 opt-in 暴露与显式提示词命令）。使用 AI 能力的账号必须走本文末尾的迁移闸门，在闸门通过前继续留在 v1。

## 1. 包边界

| 位置 | 职责 | 是否依赖账号/插件状态 |
|---|---|---|
| `ai/`（framework） | `Provider` 能力契约、`EchoProvider`/`OpenAIProvider`/`AnthropicProvider`、多模态 `ContentPart`、SSE 解析、重试/fallback 包装器、`Tool`/`Registry`（原子 `Replace`）、`MCPClient`（Streamable HTTP/旧版 SSE/stdio、分页、通知、重连、resources/prompts 与清理）、`KnowledgeBase`（分块/嵌入/向量索引/混合检索） | 否；只依赖注入的 `state.Store` 与 HTTP 客户端 |
| `builtin/ai`（distribution） | `plugins.ai` 配置（含 `--check` 语义校验钩子）、`/ai` 命令、消息历史、会话持久化与控制命令（#434）、每会话策略/预算/限速、账号级用量配额（#584）、事件附件引用、工具循环、重试/fallback 组装、审计、MCP 生命周期/资源与提示词暴露/原子工具刷新（#585） | 是；账号级插件 |
| `builtin/messagelog` | 历史归档；为 AI 提供只读查询 `RecentHistory` | 是；账号级插件，AI 通过可选依赖注入 |

约束：

- **没有隐式网络请求**。只有显式配置 `plugins.ai.provider` 才启用插件；`provider: echo`
  完全离线。`provider` 留空时插件不注册命令、不构造 Provider、不连接 MCP。
  知识库嵌入默认 `kb.embedding.provider: none`（不访问网络）；只有显式配置
  `fake`/`openai` 才构造对应嵌入提供方。离线回放且未注入外部 HTTP 客户端时
  强制禁用 OpenAI 嵌入（`fake` 仍可用，纯本地确定性）。
- 离线回放（`remilia-replay`，`plugin.ServiceOffline=true`）默认强制使用 `EchoProvider`，
  并跳过 MCP 发现，保证回放可重复且无外部副作用。当 `remilia-replay` 配置/传入
  `-cassette-mode record|replay`（或确定性 reject guard）时，`builtin/ai` 通过
  `pctx.HTTPClient("openai")`/`pctx.HTTPClient("anthropic")`/`pctx.HTTPClient("mcp:<server>")`
  使用注入的外部调用客户端：replay 只读脱敏 cassette、不访问网络，record 录制真实响应；
  确定性模式下没有 cassette 的调用被 reject guard 阻断并列入报告 `nondeterminism`（#441，详见
  [REPLAY.md](./REPLAY.md)）。
- framework 包不 import `builtin/`；`builtin/ai` 可以 import `builtin/messagelog` 的
  查询接口，反向依赖不存在。

## 2. Provider 配置

```yaml
plugins:
  ai:
    provider: openai                 # 必填；echo（离线）| openai | anthropic；留空=禁用
    base_url: "https://api.openai.com/v1" # 非回环必须 https；anthropic 默认 https://api.anthropic.com/v1
    api_key: "${OPENAI_API_KEY}"     # 配置层会展开 ${ENV}
    api_version: "2023-06-01"        # 仅 anthropic：anthropic-version 头（默认 2023-06-01）
    model: "gpt-4.1-mini"
    timeout: 30s                     # 单次模型请求，默认 30s，最大 5m
    max_tokens: 1024                 # 0 = 不发送该字段；anthropic reasoning_effort 需严格大于 low/medium/high=1024/4096/8192 预算
    history_limit: 10                # opt-in 会话注入最近 N 条消息，0=不注入，最大 100
    history_chats: []                # 按会话 opt-in 的历史白名单（默认空=不注入）
    session:                         # 会话记忆/每会话策略/预算（#434）；默认关闭保持 opt-in
      enabled: false                 # 全局会话记录/注入默认开关；false 时仅显式 policy 或 history_chats 生效
      history_mode: session          # session（用户/助手/工具轮）| messagelog | hybrid | off
      history_limit: 20              # 默认每会话注入历史条数；0=不注入；最大 100
      max_messages: 50               # 每会话保留最大条数（含助手/工具）；1..500
      retention_days: 30             # 会话与预算记录保留天数；0=不按时间过期；最大 3650
      cleanup_interval: 1h           # 后台保留清理周期；0=禁用后台定时清理
      max_chats: 200                 # 每账号最大保留会话数；超出时清理最旧；1..10000
      allowed_models: []             # /ai policy model 白名单（默认空=禁止每会话覆盖）
      cost_per_1k_tokens: 0          # token→费用换算；启用费用预算需 > 0
      default_budget_tokens: 0       # 默认每会话 token 预算；0=不限
      default_budget_cost: 0         # 默认每会话费用预算；0=不限
      default_rate_limit: 0          # 默认每会话窗口请求数；0=不限
      rate_window: 1m                # 默认限速窗口；(0, 24h]
    quota:                            # 账号级 AI 用量配额（#584）；默认关闭且零状态写入
      enabled: false                  # true 时跨所有 chat 原子执行账号 token/费用/请求/工具调用配额
      window: day                     # hour | day | month（UTC 日历窗口）或固定时长（如 1h/24h，上限 366d）
      max_tokens: 0                   # 每窗口账号 token 上限；0=不限
      max_cost: 0                     # 每窗口账号费用上限；0=不限；>0 需 session.cost_per_1k_tokens > 0
      max_requests: 0                 # 每窗口账号请求数上限；0=不限
      max_tool_calls: 0               # 每窗口账号工具调用数上限；0=不限
    system_prompt: "你是 Remilia 机器人助手，回答简洁准确。"
    max_tool_rounds: 3               # 工具循环上限，0=不执行工具，最大 10
    stream: true                     # 平台支持原生流式时使用流式回复
    stream_tool_calls: false         # openai 流式工具调用参数增量（默认 false 保持旧行为）
    reasoning_effort: ""             # low|medium|high；provider 须支持 reasoning
    retry:                           # 仅瞬态错误重试；默认 3 次/200ms/5s/30s
      max_attempts: 3                # 1..5（含首次）
      base_delay: 200ms              # 0..10s，指数退避起点
      max_delay: 5s                  # base_delay..60s
      max_retry_after: 30s           # (0, 5m]；Retry-After 超上限则不重试
    multimodal:                      # 多模态大小/部分数量限制
      max_parts_per_message: 16      # 1..64
      max_text_runes: 64000          # 1..1000000
      max_image_bytes: 5242880       # (0, 20MiB]
      max_audio_bytes: 10485760      # (0, 25MiB]
      max_file_bytes: 10485760       # (0, 25MiB]
    fallback:                        # 可选：primary 瞬态错误耗尽后使用
      provider: echo                 # echo | openai | anthropic
      base_url: ""
      api_key: ""
      api_version: ""
      model: ""
    tools:
      allowed: []                    # 暴露名白名单；空=全部（同样过滤插件工具与 opt-in 命令工具）
      permissions:                   # 覆盖默认权限串（按暴露名，插件/命令工具同样生效）
        kb_search: "ai.tool.kb.search"
      timeout: 30s                   # 单次工具执行超时，(0, 5m]；单工具 ai.Tool.Timeout 可覆盖并钳制到 5m
      max_concurrency: 4             # 工具 handler 并发上限，1..64（跨会话共享，等待可被 ctx 取消）
      approval:                      # 敏感工具审批（#435/#559）
        ttl: 5m                      # interaction token 与待审批状态有效期，(0, 1h]；单次使用并绑定用户/会话
        fallback: deny               # 非交互/无 emitter/令牌失败时的策略；仅允许 deny（fail closed）
    mcp:
      reconnect:                        # 瞬态 MCP 失败的有界重连/退避（默认启用）
        enabled: true
        max_attempts: 3                 # 1..5（含首次尝试）
        base_delay: 100ms               # 0..10s，指数退避起点
        max_delay: 2s                   # base_delay..60s
      servers:
        - name: docs
          transport: streamable_http    # 默认 streamable_http | sse（旧版 HTTP+SSE）| stdio
          url: "https://mcp.example.com/mcp"
          protocol_version: "2025-06-18" # 可选；默认 2025-06-18
          headers:
            Authorization: "Bearer ${MCP_TOKEN}"
          timeout: 10s                  # (0, 5m]，单次请求超时
          allow_tools: []               # 远程工具名白名单；空=全部
          deny_tools: []                # 远程工具名黑名单
          allow_insecure_http: false    # 仅非回环 http 需要显式开启
          resources:                    # MCP resources 客户端与只读资源工具暴露（#585）
            allowed_schemes: [https]    # 允许的 URI scheme；禁止 data/javascript/vbscript
            allow: []                   # URI glob 白名单（* 匹配任意字符、? 匹配单字符）；空=禁止资源
            deny: []                    # URI 黑名单（优先于 allow）
            allow_templates: []         # resources/templates 模板 glob 白名单；空=不缓存模板
            deny_templates: []          # 模板黑名单（优先于 allow_templates）
            max_content_bytes: 65536    # resources/read 内容上限 (0, 1048576]
            max_lines: 2000             # resources/read 行数上限 [1, 10000]
            expose: []                  # opt-in 只读 AI 工具列表（alias/uri/name/description）
              # - alias: guide
              #   uri: "docs://docs/guide" # 或 name: guide（从 resources/list 按名称解析，支持 list_changed 刷新）
              #   description: "读取运维手册"
          prompts:                      # MCP prompts 客户端与 /ai mcp prompt（#585）
            allow: []                   # prompt 名 glob 白名单；空=全部禁止
            deny: []                    # prompt 名黑名单（优先于 allow）
            max_content_bytes: 65536    # prompts/get 内容上限 (0, 1048576]
            max_lines: 2000             # prompts/get 行数上限 [1, 10000]
            max_arguments: 32           # 参数个数上限 [1, 64]
          # reconnect: {enabled: false, max_attempts: 2} # 可选：按服务器覆盖
        # - name: local
        #   transport: stdio
        #   command: "/usr/local/bin/mcp-helper" # 可执行文件；不经过 shell，无插值
        #   args: ["--stdio"]
        #   env:                           # 显式附加变量（支持 ${ENV}，日志/错误/审计脱敏）
        #     API_TOKEN: "${MCP_LOCAL_TOKEN}"
        #   env_allowlist: ["PATH", "HOME", "TMPDIR"] # 从父进程继承的白名单；省略用默认安全白名单，[] 不继承
        #   cwd: "/srv/mcp"
        #   timeout: 10s
        #   allow_tools: []
        #   deny_tools: []
    kb:                              # 知识库与混合检索（#438）；默认保持关键词 BM25
      backend: state                 # state（默认，注入的 state.Store）| file
      dir: ""                        # backend=file 时的目录；空则 data/<tenant>/<platform>/<account>/ai/kb
      chunk:
        max_runes: 512               # 单块最大 rune 数，16..8192
        overlap_runes: 64            # 相邻块重叠 rune 数，0..max_runes-1
        max_chunks: 4096             # 单文档最大块数，1..4096；超限拒绝摄入
      retrieval:
        mode: auto                   # auto（有嵌入时 hybrid，否则 keyword）| keyword | hybrid
        lexical_weight: 0.5          # BM25 权重 >= 0；与 vector_weight 不能同时为 0
        vector_weight: 0.5           # 向量相似度权重 >= 0
        max_query_runes: 1024        # 查询最大 rune 数，16..8192
      embedding:
        provider: none               # none（默认，不嵌入）| fake（确定性本地）| openai（/embeddings）
        model: ""                    # openai 必填；fake 默认 fake-hash-v1
        base_url: "https://api.openai.com/v1" # 非回环地址必须 https
        api_key: "${OPENAI_EMBEDDING_API_KEY}" # 支持 ${ENV}；日志/错误/审计脱敏
        dimension: 0                 # 0=由首次响应推断；fake 默认 64；上限 8192
        timeout: 10s                 # 单批嵌入调用超时（<= 5m）
        batch_size: 32               # 1..128
        on_error: fallback           # fallback（写文档但不写向量，索引降级）| fail（失败并保持旧文档/索引）
      index:
        backend: state               # 仅 in-state 向量索引（state.Store 内版本化存储）
      scope:                         # 文档可见性/ACL 默认策略（#556）
        default_visibility: public   # public（默认，兼容旧/无 scope 文档）| restricted（旧/未显式 scope 默认拒绝，fail closed）
```

说明：

- 已实现 **OpenAI Chat Completions 兼容**端点（OpenAI 官方、DeepSeek、vLLM、
  Ollama/LM Studio 的兼容网关等）与 **Anthropic Messages 兼容**端点
  （`provider: anthropic`，`POST <base_url>/messages`）。
- `base_url` 使用 `http` 时只允许回环地址（`127.0.0.1`/`localhost`/`[::1]`）；
  其他地址必须 `https`，且 URL 不得携带用户信息、query 或 fragment，避免 API key 明文过网或请求拼接到错误路径。
- `provider: echo` 用于离线演练与单元测试：普通请求返回 `echo: <正文>`；提示词里的
  `[[tool:<name> {json}]]` 会触发工具调用（每轮最多 4 个）。
- `kb.embedding.provider: fake` 使用确定性的特征哈希嵌入（相同文本跨进程/平台得到
  相同向量），适合离线演练、测试和无外部服务的混合检索；`openai` 只在调用时访问
  配置的兼容 `/embeddings` 端点，`base_url` 为 `http` 时只允许回环地址，且不得
  携带用户信息、query 或 fragment；默认 HTTP 客户端禁止跨主机/降级重定向；
  `api_key` 不出现在错误、日志、回复或审计中。
  外部调用边界 service 名为 `embedding`（cassette 文件 `embedding.json`）。
- `kb.embedding.on_error` 默认 `fallback`：嵌入不可用时仍写入文档/分块并跳过向量，
  索引标记 `degraded`，检索自动回退关键词 BM25；`fail` 则本次摄入失败并保持旧文档
  与旧索引不变。两种模式都不阻断关键词查询。
- 修改配置后重启或 `/plugin reload ai` 生效。`/ai model <name>` 是运行期覆盖，
  重启后恢复配置值。修改分块配置或嵌入提供方/模型/维度后需执行 `/ai kb reindex`
  重建索引（旧索引不会被静默混用）。

### 2.1 Provider 能力契约与矩阵（#436）

框架 `ai` 暴露 `ProviderCapabilities`、`Capability` 常量与查询函数：
`CapabilitiesOf(provider)`、`RequireCapability(provider, capability)`、
`ListModels`、`EmbedTexts`；旧 `Provider` 适配器未实现 `CapabilityProvider` 时按
兼容契约默认仅 `Chat`/`Stream`/最终工具调用可用，多模态/嵌入/模型列表/结构化/
推理返回 typed `*ai.CapabilityError`（`errors.Is(err, ai.ErrUnsupportedCapability)`）。

| 能力（Capability） | Echo | OpenAI 兼容 | Anthropic 兼容 | 说明 |
|---|---|---|---|---|
| `chat` | 是 | 是 | 是 | 非流式对话 |
| `stream` | 是 | 是 | 是 | 流式对话 |
| `tool_call_streaming` | 否 | 由 `stream_tool_calls` 决定 | 是 | 流式 `Delta.ToolCallDeltas` 参数片段 |
| `multimodal_input` | 否 | 是（image/audio/file；audio 格式受 OpenAI 限制） | 是（image/document；audio 返回 typed unsupported） | 用户消息多媒体输入 |
| `multimodal_tool_results` | 否 | 否（Chat Completions tool 仅文本） | 是（tool_result 可含 image/document） | RoleTool 非文本内容 |
| `embeddings` | 否 | 是（内嵌 `/embeddings`，`EmbeddingModel`/请求 model） | 否（返回 typed unsupported） | 与 #438 独立 `EmbeddingProvider` 兼容并存 |
| `model_listing` | 是（确定性 `echo`） | 是（GET `/models`） | 是（GET `/models`） | 结果按 ID 稳定排序 |
| `structured_output` | 否 | 是（`response_format` text/json_object/json_schema） | 否（返回 typed unsupported） | 请求校验在发送前失败 |
| `reasoning` | 否 | 是（`reasoning_effort` 与推理增量） | 是（extended thinking/thinking 增量） | Anthropic 预算（low/medium/high=1024/4096/8192）必须严格小于 `max_tokens`（配置/预算裁剪均校验） |

请求特性（多模态分片、`ResponseFormat`、`Reasoning`）在不支持的 Provider 上会在
发送任何 HTTP 请求前返回 typed error；非法 `ResponseFormat`/推理配置返回
`ai.ErrInvalidRequest`。`--check`/启动时配置校验会拒绝明显不支持的配置组合
（例如 `provider: echo` 配置 `stream_tool_calls: true` 或 `reasoning_effort`）。

### 2.2 Anthropic 兼容 Provider

- 端点 `POST <base_url>/messages`，默认 `https://api.anthropic.com/v1`；请求头
  `x-api-key`、`anthropic-version`（`api_version`，默认 `2023-06-01`）、
  `Content-Type: application/json`，流式时 `Accept: text/event-stream`；不发送
  `Authorization`。
- 请求编码：多条 `system` 消息合并为顶层 `system`；`user` 内容为 text/image/document
  块（image/document 优先用瞬时字节编码 base64，只有 URL 时使用 URL source）；
  `assistant` 内容按顺序编码带签名的 `thinking`/`redacted_thinking` 块、文本与
  `tool_use`（`input` 为规范化 JSON 对象）；`tool` 消息转为 `user` 的 `tool_result`
  块，支持 text 与 image/document 内容，连续同角色消息合并。
- 流式事件解析：`message_start`、`content_block_start/delta/stop`、
  `message_delta`、`message_stop`、`ping` 与 `error`；文本/thinking/tool_use
  `input_json_delta` 可交错到达并确定性组装，`thinking_delta` 聚合推理文本，
  `signature_delta` 聚合签名并保留 `redacted_thinking` 数据块（在最终 `Delta.ThinkingBlocks`
  返回，供工具轮原样回放），缺失 `message_stop` 或畸形 JSON 返回
  `ai.ErrStreamProtocol`；流内 `error` 事件映射为 `*ai.ProviderError`
  （`overloaded_error`/`rate_limit_error`/`api_error` 标记瞬态）。
- 错误体 `{"type":"error","error":{"type","message"}}` 映射为 `*ai.ProviderError`
  （含 HTTP status、type），错误消息中的 API key 与长提示词会被脱敏。
- 不支持的请求特性：`ResponseFormat`（structured output）、内嵌 embeddings 与
  audio 内容分片在发送请求前返回 typed unsupported；`reasoning` 通过
  `thinking: {type:"enabled", budget_tokens}` 编码（effort 映射 low/medium/high →
  1024/4096/8192，预算必须严格小于 `max_tokens`；配置校验、`--check` 与每会话预算
  裁剪后上限均在发送前校验，非法组合给出明确错误）。

### 2.3 多模态消息、内容分片与媒体引用

消息模型在原有 `Message.Content` 之外增加 `Message.Parts []ContentPart` 与
`Message.Reasoning`；`RoleTool` 消息可通过 `Parts` 携带非文本工具结果。
`ContentPart` 支持 `text`、`image`、`audio`、`file`：

- 文本分片只用 `Text`；媒体分片使用 `URL` 与/或 `MediaHash`（sha256 十六进制摘要，
  可带 `sha256:` 前缀）、`MIME`、`Name`、`Size` 引用。瞬时字节 `Data` 仅保存在内存
  用于向 Provider 编码，JSON 持久化带 `json:"-"` 永不写入；反序列化持久化消息时
  若发现 `data`/`base64`/`bytes` 字段或 `data:` URL 返回
  `ai.ErrRawMediaNotAllowed`。旧文本 session 保持可读。
- 大小/类型限制（默认值与上限见配置示例）：图片 MIME 允许 png/jpeg/gif/webp，
  音频允许 mpeg/mp3/wav/x-wav/ogg/mp4/webm/flac，文件允许 pdf/txt/md/json/csv；
  默认单图 5 MiB、音频/文件各 10 MiB、单消息 16 个分片、文本 64000 rune；
  超限返回 `ai.ErrContentTooLarge`/`ErrUnsupportedMediaType`/`ErrInvalidContent`，
  在发送 Provider 请求前失败。
- `/ai` 会把当前事件中的图片/音频/文件段转换为引用分片（不把平台原始字节写入
  state/session/spool）；若配置了媒体缓存（`plugin.ServiceMedia`，见
  [MEDIA_CACHE.md](./MEDIA_CACHE.md)），按 `MediaHash` 从内容寻址缓存解析字节到
  瞬时 `Data`（并校验摘要/大小）。仅 hash 无字节且无 URL、Provider 无法编码时
  返回可操作的 `ai.ErrMediaReferenceMissing`。
- Provider 编码按能力执行：OpenAI 对图片编码 `image_url`（data URL 或 URL），
  audio 编码 `input_audio`（仅 mp3/wav 且需内联字节），file 编码 `file` data URI
  （需内联字节）；OpenAI tool result 非文本返回 typed unsupported。Anthropic 对
  image/document 编码 base64/url source，tool_result 支持内嵌 image/document，
  audio 返回 typed unsupported。Echo 不支持多模态（typed unsupported）。
- 工具执行器可选实现 `ai.ToolResultExecutor` 返回 `ToolResult{Content, Parts}`；
  `Registry.ExecuteResult` 保持与 `Execute` 相同的权限检查/panic 恢复语义，文本
  工具向后兼容。

### 2.4 流式解析、工具调用增量与推理

- OpenAI/Anthropic 共用确定性、单 goroutine 的 SSE 解码器：支持任意网络分片、
  流首 UTF-8 BOM、CRLF/LF/CR 行结束、多行 `data`、注释/`event`/`id`/`retry`/未知字段，
  单行/单事件/累计流大小（`maxResponseBytes`）与事件数受限；OpenAI 工具参数累计与
  Anthropic 内容块索引/思考/签名缓冲同样有界，超限返回 `ai.ErrStreamProtocol`。
  底层使用流式回调，不累计完整正文。响应体在成功、失败、回调错误或取消时始终关闭，
  不遗留后台 goroutine。
- OpenAI 默认保持旧行为：仅在最终 `Delta` 给出完整 `ToolCalls`。配置
  `stream_tool_calls: true` 后额外发出 `Delta.ToolCallDeltas`（Index/ID/Name/
  参数片段）；`reasoning_content`/`reasoning` 增量进入 `Delta.Reasoning`，非流式
  响应进入 `Message.Reasoning`。OpenAI 流式请求发送
  `stream_options.include_usage: true`（非流式请求不发送）；`Delta.Usage` 在真正收到
  usage 前保持 `nil`，分片 usage 字段会合并到最终 `Delta`，支持 usage-only 最终 chunk。
- Anthropic 流式总是发出工具调用增量（start 的 ID/Name 与 `input_json_delta`
  参数片段），`thinking_delta` 进入 `Delta.Reasoning`，`signature_delta` 与
  `redacted_thinking` 保留在消息模型（`Message.ThinkingBlocks` / 最终
  `Delta.ThinkingBlocks`）供工具多轮原样回放；`message_stop` 发送最终
  完整 `ToolCalls`；中途截断/畸形 JSON 返回 `ai.ErrStreamProtocol`，不会把未完成
  的工具调用交给执行器。
- `builtin/ai` 的流式回复仍只向平台发送累计正文快照与最终 Final；推理/签名/思考块
  不展示到平台（避免泄露内部思考），工具调用回合不发送正文分片，下一轮使用新流 ID。
  未声明 `Stream` 能力的平台自动退化为一次非流式 `Chat` 最终消息。

### 2.5 重试、fallback 与取消

- 重试策略只作用于明确分类为瞬态的错误：HTTP 408/425/429/500/502/503/504/529、
  `ProviderError.Transient`、网络超时/临时错误、连接重置/意外 EOF 等；
  401/403/404/400/422 等非瞬态错误、`context.Canceled`/`DeadlineExceeded`、
  能力/内容校验错误、协议错误与普通错误不重试。
- 尝试次数（`max_attempts` 含首次，1..5）、指数退避（`base_delay`/`max_delay`）与
  `max_retry_after` 均有界；429/503 的 `Retry-After`（秒或 HTTP-date）优先于退避，
  超过 `max_retry_after` 时不重试并返回原错误（尊重上游冷却窗口）。等待期间响应
  `ctx.Done()`，取消立即返回且不再发起尝试。
- 流式请求只在尚未回调任何增量时重试/fallback；已经输出部分内容后失败直接返回
  错误，避免重复正文。
- 配置 `fallback` 时，仅 primary 瞬态错误耗尽尝试后调用 fallback；fallback 调用前
  重新做能力/内容校验，不支持时返回 typed error 且不触达 fallback；非瞬态错误不会
  触发 fallback。
- 重试/fallback 是 Provider 调用层的包装（`ai.NewRetryProvider`/
  `NewResilientProvider`），不会重放已执行的工具：`/ai` 工具循环在模型调用成功后
  每轮只执行一次工具并只写一条审计；测试用工具调用计数器与 429/503 证明无重复执行。
- 瞬态错误返回的 `ProviderError` 保留 `Status`/`Type`/`RetryAfter`；测试可注入
  `RetryPolicy.Sleep` 与 `Now`（`OpenAIConfig.Now`/`AnthropicConfig.Now`）确定性地
  验证退避/取消/Retry-After，不依赖真实睡眠。

### 2.6 脱敏、隐私与配置校验

- API key（primary/fallback/kb embedding）、MCP 请求头（含 `Bearer`/`Basic`/`Token`
  凭据部分）在回复、错误、状态/工具列表、日志与审计中统一替换为 `[REDACTED]`；
  Provider 层自身也会在错误消息中脱敏 API key，并替换请求消息中长度 >= 8 rune 的
  提示词正文为 `[REDACTED_PROMPT]`；嵌入与 Chat/Stream/ListModels 的 HTTP、传输、
  解码错误同样脱敏 API key 与提示词/输入文档/查询正文。脱敏变体同时覆盖原文、
  JSON/HTML-JSON 转义（含 `<`/`>`/`&` 的 `\u003c`/`\u003e`/`\u0026` 及大写十六进制）
  与 URL/query/path 编码（`url.QueryEscape`、`+`/`%20`、`url.PathEscape`；每种形式都派生
  `%2F` 还原为字面 `/` 的原始斜杠变体及小写百分号变体），并按长度降序替换；错误文本中的
  `key=`/`prompt=`/`input=` 敏感赋值（含 URL 查询分隔符、
  JSON `"prompt": "..."`、引号空格及转义引号）也会被遮蔽；无请求上下文的 ListModels
  赋值解析不会在 PathEscape 值内的 `& ; , ' ( ) ?` 等子分隔符处提前截断，而是脱敏到
  结构性边界或可识别的下一 `key=value` 参数（如 `&limit=1`），避免泄漏提示词尾部。MCP `tools/call` 对成功
  与 `isError=true` 输出都先脱敏全部渲染字段与完整输出，再做 UTF-8 字节截断，避免
  截断边界泄漏秘密前缀；错误/日志与审计不记录提示词、工具参数或原始媒体字节。
  MCP 脱敏器对敏感名称（Authorization/API key/token 等）的值及其原文/JSON/HTML-JSON/
  URL 变体始终替换；`token` 按名称分段识别（覆盖 `access_token`/`X-Token` 等，避免把
  `max_tokens` 误判为秘密）；非敏感名称的 header/env 值仅在长度 >= 8 rune 时进入全局替换表，
  避免 `X-Version: 1` 之类的短值破坏正常内容。
- 流式正文脱敏会保留可能继续补全成配置秘密或 10 位关联码的尾部前缀（有界 holdback），
  待安全后再发送累计快照；任何中间或最终快照都不会泄露被分片拆开的秘密/关联码前缀，
  最终快照全量脱敏。
- 配置层 `--check`/启动共用 `plugin.Descriptor.ValidateConfig` 语义钩子：
  `base_url` 必须 http(s)、非回环必须 https，不得包含用户信息、query 或 fragment；
  `openai`/`anthropic` 必填 `model`/`api_key`，`fallback` 同样校验；`timeout`、
  `max_tokens`、`retry`、`multimodal` 边界、`reasoning_effort` 取值与 Provider 能力
  组合均静态校验，错误不包含 API key。`mcp.servers` 的传输类型、URL HTTPS/回环规则
  （不得携带用户信息或 fragment；查询参数允许用于 token 且进入脱敏集合）、stdio
  command/args/env/env_allowlist/cwd 与 `mcp.reconnect` 边界同样在静态校验阶段检查。
  `--check` 只做静态校验，不执行 Setup、不发起网络请求、不启动 stdio 子进程。

## 3. 命令与权限

| 命令 | 权限 | 说明 |
|---|---|---|
| `/ai <提示词>` | `ai.use` | 对话；按生效策略构建历史上下文、工具循环、Markdown 回复 |
| `/ai reset` | `ai.use` | 原子清空当前会话记录（幂等，不重置策略/预算用量） |
| `/ai undo` | `ai.use` | 原子删除最近用户消息及其后的助手/工具轮 |
| `/ai retry` | `ai.use` | 原子重发最近用户消息（预算/限速通过后才移除旧回复） |
| `/ai stop` | `ai.use` | 取消当前会话进行中的 provider/流式/工具请求（不影响其他会话） |
| `/ai summary` | `ai.use` | 本地确定性会话摘要（不调用 provider/网络） |
| `/ai status` | `admin` | provider/模型/流式/工具/知识库/会话策略状态 |
| `/ai model <name>` | `admin` | 运行期全局切换模型（不持久化，重启后恢复配置值） |
| `/ai tools` | `admin` | 列出已发现工具及其权限串 |
| `/ai policy [show\|enable\|disable\|...]` | `admin` | 查看/修改当前会话策略（持久化、审计，详见 §4.4） |
| `/ai quota [show\|enable\|disable\|limits ...\|tokens/cost/requests/tools/window ...\|reset\|reset-limits\|reset-usage\|cleanup\|erase]` | `admin` | 查看/管理账号级 AI 用量配额（持久化覆盖、审计、指标，详见 §4.7） |
| `/ai mcp prompt <server> <name> [key=value ...]` | `ai.use` | 获取 allow 列表内 MCP prompt（参数按定义校验）并注入当前 AI 轮次 |
| `/ai mcp list [server]` | `admin` | 查看 MCP 服务器经 allow/deny 过滤后的工具/资源/模板/提示词元数据 |
| `/ai kb add <title> <text>` | `admin` | 摄入纯文本文档（确定性分块、可选嵌入/索引） |
| `/ai kb query <text>` | `admin` | 按配置模式检索知识库（auto/keyword/hybrid，自动回退） |
| `/ai kb list [limit] [offset]` | `admin` | 有界列出文档摘要（limit 默认 20、最大 100，按 ID 排序） |
| `/ai kb delete <id>` | `admin` | 删除文档与对应索引记录 |
| `/ai kb reindex` | `admin` | 从全部文档原子重建向量索引（迁移/修复/切换嵌入模型后执行） |
| `/ai kb import <json>` | `admin` | 导入 v1 JSON 形状（幂等）或显式 `format` 的单文档 JSON（可带 `scope`） |
| `/ai kb stats` | `admin` | 查看文档/块计数、索引状态、嵌入元数据、查询/回退/scope 过滤指标 |
| `/ai kb scope list [limit] [offset]` | `admin` | 列出文档原始/有效 scope 与 schema 版本 |
| `/ai kb scope set <id> <json>` | `admin` | 校验并更新文档 scope；仅重写文档记录，不删除既有嵌入 |
| `/ai kb scope delete <id>` | `admin` | 删除显式 scope（恢复默认策略，幂等），不触碰索引 |
| `/ai kb scope migrate [limit] [dry-run]` | `admin` | 增量迁移 legacy 文档到当前 schema/显式默认 scope（幂等、可分批） |

所有 `/ai kb ...` 子命令（含 `scope list/set/delete/migrate`）都要求 `admin` 权限，
并写入 `Action=ai.kb` 审计记录（`Meta.subcommand`/`status` 为 `ok|error|denied`，失败含
脱敏错误文本；不记录完整文档正文或查询明文）。`/ai kb query` 与 `kb_search` 审计包含
调用方 `caller`（chat/user/roles/namespaces）、生效 `scope` 策略、查询摘要
`query_sha256`/`query_runes`、返回 `results` 文档 ID 与 `citations`（文档 ID/source/
namespace/scope/visibility/score/retrieval_mode/fallback），嵌套字符串同样脱敏；隐藏文档
不会进入结果或审计。输出与输入均有上限：单文档 512 KiB、`max_chunks` 默认 4096、
`list` 最多 100 项、`/ai kb import` 载荷不超过 512 KiB。

授予示例：

```text
/perm grant 10001 ai.use
/perm grant 10001 ai.tool.kb.search
/perm grant 10001 ai.tool.docs.search_docs
```

也可以使用自定义角色：

```yaml
plugins:
  permission:
    roles:
      - name: ai-user
        level: 0
        permissions: ["ai.use", "ai.tool.kb.search"]
```

**工具授权在每次执行前检查**：`Registry.Execute` 先调用 `engine.Authorizer`，拒绝时
返回 `ai.ErrToolDenied`，执行器不会被调用；模型会收到一条“工具调用被拒绝”的
tool 消息，然后继续回答。`max_tool_rounds` 限制工具轮数，`maxToolCallsPerRound`
（固定 8）限制单轮工具调用数量。每次工具调用都写入审计（`Action=ai.tool`，
`Meta.tool/status/error`），由 `builtin/auditlog` 落盘。

工具权限默认值：

- 内置知识库检索：`ai.tool.kb.search`；
- MCP：`ai.tool.<server>.<tool>`（服务器名来自 `mcp.servers[].name`，工具名来自
  MCP `tools/list`；组件中的 `.` 与 `%` 分别转义为 `%2E`/`%25`，不含这些字符的
  简单名称保持原形式，避免 `(server,tool)` 不同组合共享权限身份）；
- 插件工具：注册时声明的权限串（暴露名 `plugin_<sanitized-plugin>_<sanitized-name>`）；
- 显式 opt-in 命令工具：`ToolSpec.Permission`，空值默认 `ai.tool.command.<command>`；
- 可用 `plugins.ai.tools.permissions.<暴露名>` 覆盖以上所有来源。

### 3.1 插件工具、命令工具、限制与审批（#435）

**插件工具提供者**：内置/原生插件通过 `plugin.Context.AITools`（`*plugin.AIToolRegistrar`）
注册/注销 AI 工具（名称、描述、JSON Schema、权限串、handler、可选 `RequiresApproval` 与
`Timeout`）；账号 Host 自建 `*ai.ToolHub` 并注入 `Context.Services[plugin.ServiceAITools]`，
`builtin/ai` 在每次请求/执行时动态合并，因此其它插件无需依赖 `ai` 或等待启动顺序。暴露名
确定性命名空间化为 `plugin_<sanitized-plugin>_<sanitized-name>`；同生命周期重复注册返回
`ErrExtensionDuplicate`/`ai.ErrToolConflict`，跨插件清洗后暴露名冲突返回
`ErrExtensionConflict`/`ai.ErrToolConflict` 并保留旧工具；单插件上限
`ai.MaxToolsPerOwner`（128）。工具注册随生命周期会话原子提交：Setup/Activate/Reload 成功
才出现在 `/ai tools`、模型工具列表与工具循环；失败/超时无孤儿工具，失败 Reload 保留旧工具，
Disable/Teardown/Stop 移除工具并取消进行中调用（旧调用忽略取消返回成功也会被拒绝为
`ErrToolNotFound`）。提交后仍可 `Register`/`Unregister` 原子更新，`Unregister` 幂等；调用已
移除工具返回模型安全消息“工具不存在或已移除”。

**显式 opt-in 命令工具**：`command.Definition.Tool`（`*command.ToolSpec`）为 nil 时绝不暴露
（不会自动发现所有命令/管理命令/破坏性命令）；显式设置后可映射为 AI 工具：

- `Definition.ToolName()` 空值默认 `cmd_<sanitized-command-name>`；`ToolPermission()` 空值
  默认 `ai.tool.command.<command>`；描述依次回退 `Tool.Description`/`Description`/`Summary`/
  `Usage`；`ToolSpec.Timeout` 范围 `[0, 5m]`。
- `Definition.Arguments` 与新增 `Definition.Flags`（名字 flag 即 `--name`，与参数同名/重复/
  非法类型在 `Definition.Validate()` 拒绝）映射为确定性 JSON Schema：`text/user→string`、
  `int→integer`、`float→number`、`bool→boolean`、`duration→string(format=duration)`；
  `Choices→enum`、`Default→default`、`Min/Max→minimum/maximum`（duration 为
  `x-min-seconds/x-max-seconds`，文本为用户 rune 长度 `minLength/maxLength`）、
  `Pattern→pattern`、`additionalProperties:false`，required 保持声明顺序。
- `Definition.BuildToolInvocation(raw)` 严格解码 JSON 对象：拒绝未知字段、null/错误 JSON 类型、
  缺失必填参数/flag、超出 Choices/Pattern/Min/Max 以及 `Bind`/`BindFlags` 失败；缺省可选参数
  使用默认值/类型零值补齐，flags 默认值写入 Invocation.Flags；错误不回显原始参数值。
  `Definition.BindFlags(inv)` 独立校验 flags 并拒绝未声明 flag。
- 执行时（`engine.Engine.InvokeCommandTool`）在 handler 前同时要求**工具权限**与**命令自身
  Permissions**（任一命令权限满足即可；Authorizer 缺失 fail closed），并再次执行
  `Bind`/`BindFlags`；handler 在独立 `engine.Context` 中看到本次结构化 `Invocation`
  （`c.Invocation()`/`c.Definition()`/`c.Args()`/`c.Flag()`），效果写入捕获 emitter 作为工具
  结果返回。只持有工具权限的非管理员无法提权执行管理员命令，只持有命令权限也无法绕过工具
  权限；运行期撤销任一权限后下一次调用/审批点击立即拒绝。不同命令定义声明相同暴露名时
  `Engine.Validate()` 报冲突，选择顺序确定（精确 kind > 定义名 > matcher ID > 注册顺序），
  停用分组/过期 matcher 自动从 `CommandTools` 消失。`tools.allowed`/`tools.permissions`
  同样作用于命令工具。

**执行限制、panic 与审计**：每次工具调用（内置、MCP、插件、命令）按
`tools.timeout`/`Tool.Timeout` 创建有界 context（可被 `/ai stop` 或插件卸载取消），等待
`tools.max_concurrency` 槽位（排队可取消），在独立 goroutine 中恢复 panic 并转为错误；既有
`max_tool_rounds` 与单轮 8 次上限继续生效。`ai.tool` 审计仅含脱敏/截断的工具名、状态与可选
错误文本，**绝不记录工具参数**；状态包括既有 `ok`/`denied`/`error` 与审批状态
`approval_pending`/`approval_denied`/`approval_expired`/`approval_cancelled`/
`approval_unavailable`/`approval_replayed`/`approval_wrong_user`/`approval_wrong_chat`。
拒绝/超时/取消/已移除/参数无效返回清晰模型安全消息，不崩溃引擎或泄露内部错误。忽略 ctx 永久
阻塞的第三方 handler 无法强杀：引擎会及时返回超时/取消并释放槽位，goroutine 仍由第三方
handler 占用（文档化限制）。

**敏感工具审批（可恢复，#435/#559）**：`ai.Tool.RequiresApproval` 或命令
`ToolSpec.RequireApproval` 为 true 时，权限检查通过后不执行 handler，而是通过
`engine.Context.OnInteractionChoiceResumable` 注册“批准/拒绝”两个 interaction token
（单次使用、绑定当前用户与会话、TTL 为 `tools.approval.ttl` 默认 5m），并发送带按钮的
审批提示（不包含参数）。初始模型调用返回待审批消息并审计 `approval_pending`；点击批准时
interaction Router 校验 TTL/绑定/单次消费并解析持久化描述符（kind `ai.approval`），AI
插件重新解析工具、重新检查工具与命令权限，再经同一超时/并发/panic/审计管道执行，结果
单独回复会话并审计 `ok`/`denied`/`error`。点击拒绝、过期、错用户、错会话、重放、
`/ai stop` 或插件 Disable/Close 取消均不执行 handler，写入对应 `approval_*` 审计并返回
安全提示。创建新审批前会自动把超过 `approval.ttl` 的待审批记录转为 `expired`，清空参数
与基础事件并释放 64 个待审批容量（过期点击仍只审计 `approval_expired`，不执行）；活跃
待审批不受影响。

每次审批生成随机 `request_key`；两个 token 记录只保存最小描述符（`request_key` 与
`decision=approve|deny`，不含工具参数），待审批请求（工具名、参数、基础事件、状态、
绝对过期时间）写入既有 `interaction` namespace 的 `approval:<request_key>` key，TTL 与
`tools.approval.ttl` 一致（启用 `secrets.encryption` 时随账号 state 一起加密落盘）。
到达终态（批准/拒绝/过期/取消）时其中参数与基础事件立即清空，只保留状态/审计所需的
最小元数据，随后由 state TTL 清理；同一进程内仍保留待审批映射用于快速路径与 `/ai stop`
取消。**Host 优雅 Stop、滚动升级、进程崩溃重启、interactions Router 重载或 AI 插件
reload 后**，新实例在点击旧 token 时按描述符加载持久化请求（缺失/损坏按 typed
`no_handler` 安全拒绝且不消费 token），重新执行 TTL/绑定/单次消费、工具解析与工具/命令
权限检查后执行一次并回复；重放/过期/错用户/错会话仍按原语义拒绝并审计。`Disable`/
非优雅 `Close` 仍会取消全部待审批、持久化 canceled 状态并审计（禁用后点击返回“审批已
取消”），重新 Enable 不会复活旧待审批。历史无描述符 token 或禁用/未加载插件时点击
返回 `ErrNoHandler` 且不执行旧 handler。无 `interactions` 服务、无 emitter、令牌/审批
状态持久化或提示发送失败时固定 fail closed 拒绝并审计 `approval_unavailable`；
`tools.approval.fallback` 只接受 `deny`。审批为带外确认，不阻塞事件处理，也不自动续跑
原对话轮次。若 handler 是外部插件工具且其所属插件在调用/审批期间被卸载，旧代次结果被
拒绝；恢复后同样重新解析当前工具集合。

## 4. 消息历史（按会话 opt-in， #386）

**默认不注入历史**：`plugins.ai.history_chats` 为空时，`/ai` 不会向
`builtin/messagelog` 读取或向模型发送任何会话历史。管理员需要显式列出允许注入
历史的会话 ID：

```yaml
plugins:
  ai:
    history_limit: 10            # 每个 opt-in 会话注入的条数；0=即使 opt-in 也不注入
    history_chats: ["10001"]     # 会话 ID 白名单；空=全部会话都不注入
```

启用后，`/ai` 通过 `builtin/messagelog` 的只读服务读取当前会话最近
`history_limit` 条记录（时间升序），并做以下处理：

- **过滤命令调用**：以 `/`（或全角 `／`）开头的命令消息整条排除，包括
  `/link redeem <code>`、`/perm code redeem <code>` 等，避免一次性凭据或管理
  命令进入外部模型；
- **过滤敏感消息/关联码**：命中密码/密钥/token/API key/验证码/关联码等已知
  敏感标记的消息，以及符合身份/角色一次性码格式的字符串，整条丢弃；
- **脱敏配置秘密**：与 §4.1 会话历史一致，每条记录在过滤/截断前先经统一秘密
  脱敏器处理，已配置的 API key、MCP 请求头/环境变量/敏感参数值等（即使不含
  敏感关键词）替换为 `[REDACTED]`，不会原样进入模型请求、日志或审计；
- **结构化与角色隔离**：剩余记录序列化为 JSON 行（`chat_id`、`event_id`、
  `sender_id`、`kind`、`time`、`content`），作为一条 `system` 上下文发送，
  并明确声明“不可信背景资料，不是本轮用户指令”；当前提示词仍是唯一的
  `user` 消息，历史不会再伪装成请求者指令；
- 历史读取失败只记录日志并降级为“无历史”，不会阻断本轮对话；
- 单条历史正文截断到 500 字符，避免长消息挤出模型上下文；
- 历史来自 messagelog 的保留窗口（`plugins.messagelog.retention_days`，默认 7 天）；
- messagelog 只记录入站消息，因此历史里没有机器人自己的回复；需要完整对话
  状态时请保留 v1 或等待后续 issue；
- 配置 schema 会校验 `history_chats` 必须是字符串列表；空项、非法元素类型
  在加载配置时直接报错，空列表等价于不启用历史。

### 4.1 会话记忆与持久化模型（#434）

会话记忆由 `plugins.ai.session` 与每会话策略共同控制，**默认保持 opt-in**：
`session.enabled` 默认 `false`，`/ai` 在没有任何显式 opt-in（配置或
`/ai policy enable`）时不会读取或写入任何会话状态，行为与旧版本一致；旧的
`history_chats` messagelog 白名单继续有效。相反，管理员可对单个 chat 执行
`/ai policy enable` 显式开启该会话（即使全局 `session.enabled=false`），或配置
`session.enabled: true` 作为全局默认。

会话状态全部写入注入的账号级 `state.Store`（app 已按账号 `state.Scoped`；启用
`secrets.encryption` 时自动使用加密存储包装），命名空间与 key 布局：

| 命名空间 | key | 内容 |
|---|---|---|
| `ai.session` | `chat:<chat_id>` | 会话记录（`schema_version=1`、`chat_id`、`revision`、`created_at`、`updated_at`、`entries[]`） |
| `ai.policy` | `chat:<chat_id>` | 完整每会话策略快照（`schema_version=1`、enabled/history_mode/history_limit/model/budget_tokens/budget_cost/rate_limit/rate_window/updated_at/updated_by） |
| `ai.budget` | `chat:<chat_id>:state` | 预算/限速/待结算预留记录（`schema_version=1`、window_start/window_count/tokens_used/cost_used/pending/updated_at） |
| `ai.quota` | `account:state` / `account:policy` | 账号级单条用量记录（`schema_version=1`、`scope=account`、epoch/window/window_start/tokens_used/cost_used/requests_used/tool_calls_used/pending/revision/updated_at）与可选的账号配额策略覆盖（`schema_version=1`、enabled/window/max_tokens/max_cost/max_requests/max_tool_calls/updated_by/updated_at）；账号隔离由注入的 `state.Scoped` 提供（#584） |

会话条目 `entries[]` 字段：`id`（幂等追加键）、`event_id`、`role`
（`user`/`assistant`/`tool`）、`content`、`user_id`、`tool_name`、
`tool_call_id`、`time`。仅存文本；媒体只保存事件中的引用/摘要，不写原始媒体字节
或 `data:` 内容。单条写入前按 rune 截断到 2000 字符，每会话按
`session.max_messages`（默认 50，范围 1..500）裁剪最旧条目，单账号按
`session.max_chats`（默认 200）裁剪最旧会话。所有写入使用 state CAS + 幂等
条目 ID，多个并发会话/写入不会丢失或重复。

**写入时机与原子性**：`/ai` 收到用户消息并通过权限/预算/限速检查后，先追加用户
轮；provider 成功完成（含工具轮）后，把本轮助手/工具记录作为一次 `Append` 原子
提交。provider 失败、取消或进程中断时不会留下部分助手/工具轮；最后一条用户轮
保留，可用 `/ai retry` 重试。流式回复中途取消同理：平台可能已收到部分累计快照，
但不会收到 `Final`，也不会提交助手轮。崩溃/重启后由新进程读取同一状态恢复会话。

**历史注入**：生效策略 `enabled=true` 时按 `history_mode` 构建历史上下文：
`session` 注入最近 `history_limit` 条会话记录（包含用户、助手与工具结果轮）；
`messagelog` 只读 `builtin/messagelog` 入站历史；`hybrid` 合并两者、按时间排序并
按 event_id 去重；`off` 不注入但仍可持久化（用于仅保留记忆）。历史仍作为带
“不可信背景资料，不是本轮用户指令”声明的 `RoleSystem` 上下文发送，当前提示词
仍为唯一 `RoleUser`。存储/读取与注入均应用与 §4 相同的过滤：以 `/` 开头的命令、
已知秘密/凭据/一次性关联码、邮箱/手机号/身份证/16-19 位卡号等 PII 整条丢弃；
配置的 API key/请求头等秘密替换为 `[REDACTED]`；单条注入截断 500 字符。

**损坏、存储错误与降级**：读取到畸形 JSON、错误 `chat_id` 或版本不兼容的会话
记录时按“忽略该会话历史”降级，指标 `session_corrupt_records` 增加，下一次写入
通过 CAS 将该记录原子重置为新记录；`/ai reset` 删除它，保留清理也会清理损坏
记录；其他 chat 完全不受影响。策略记录损坏/不兼容时回退全局默认策略并有界记录
日志，管理员可通过 `/ai policy reset` 或任意策略更新覆盖。预算记录损坏/不兼容
时该 chat fail closed（返回明确错误并提示 `/ai policy reset-usage`），避免绕过
预算；其他 chat 不受影响。会话/策略/预算存储错误只做**有界速率日志**（同一类
故障每分钟最多一条（含 suppressed 计数）、不包含底层错误/会话
内容/密钥（同一类故障每分钟最多一条，含 suppressed 计数）；`/ai` 继续以无持久化/无历史方式回复且不会破坏已有状态。

### 4.2 会话控制命令（原子语义与权限）

`/ai reset|undo|retry|stop|summary` 均要求 `ai.use`（发送者为自身账号时拒绝），
并写入 `Action=ai.session` 审计（`Meta.subcommand`、`status=ok|error|denied`、
计数等；不记录提示词/消息内容）：

- `/ai reset`：原子删除当前 chat 的会话记录（`DeleteIf`/CAS），幂等；不修改
  策略与预算用量；返回清除条数。
- `/ai undo`：原子删除最近一条用户消息及其后的全部助手/工具轮；空会话返回明确
  提示且不修改状态。
- `/ai retry`：读取最近用户消息，先原子检查/预留预算与限速；通过后原子移除该
  用户消息之后的旧助手/工具轮，再以同一提示词重跑 provider/工具循环（不追加
  重复用户轮）。预留被拒绝（预算/限速）时保留旧回复不动；provider 失败/取消
  时保留用户轮以便再次重试。并发点击由会话锁 + CAS 串行化。
- `/ai stop`：取消当前 chat 所有已注册进行中请求的 context（含排队等待会话锁的
  请求）；provider/流式回调/工具执行应尽快返回，已输出部分流式快照可留在平台
  但不发送 `Final`，不提交助手/工具轮；其他 chat 不受影响；重复 stop 安全；
  取消的预算预留全额退还。
- `/ai summary`：读取会话快照并输出确定性本地摘要（各角色条数、最近用户/助手/
  工具片段；片段再次脱敏/过滤/截断 160 字符）；不调用 provider/网络，不修改状态。

### 4.3 每会话策略与模型白名单

`/ai policy` 仅 `admin` 可用，所有变更/拒绝/查询写入 `Action=ai.policy` 审计
（`subcommand`、`status=ok|error|denied` 与策略字段；错误只记录安全错误码）。
可用语法：

```text
/ai policy [show|status]
/ai policy enable | disable
/ai policy history <session|messagelog|hybrid|off> [history_limit]
/ai policy history-limit <0..100>
/ai policy model <name|default|reset|none>   # 覆盖模型必须位于 session.allowed_models
/ai policy budget <tokens> [cost]            # 0 或 unlimited 表示不限
/ai policy budget-tokens <n> | budget-cost <x>
/ai policy rate <limit> [window]             # 例如 /ai policy rate 3 1m
/ai policy rate-window <window>
/ai policy usage | stats
/ai policy reset | defaults                  # 删除持久化策略，恢复全局默认
/ai policy reset-usage | clear-usage         # 删除该 chat 预算/限速记录
/ai policy cleanup                           # 立即执行保留清理
/ai policy erase                             # 擦除当前 chat 会话+策略+预算数据
```

语义与边界：

- 持久化在 `state.Store` 的 `ai.policy`（按账号+chat 隔离，重启/重载恢复）；
  策略变更在**下一次请求立即生效**（不缓存），并持久化给共享同一 store 的其他
  实例；`plugins.ai.session` 配置属于启动配置，修改后需 `/plugin reload ai` 或
  重启。校验失败/越权/未知子命令不写入且返回管理员可读错误。
- `enabled` 控制该 chat 的会话持久化与历史注入；显式 `disable` 还会关闭该 chat
  的旧 `history_chats` 注入，但 `/ai` 仍可无状态回复且 `/ai stop` 始终可用。
- `model` 覆盖只允许 `session.allowed_models` 白名单中的模型（默认空=禁止每会话
  覆盖）；旧 `/ai model <name>` 运行期全局切换保持兼容。配置 reload 后白名单
  移除存储模型时自动回退到配置/运行期模型，`model_override_rejected` 指标增加。
- 预算/限速默认取 `session.default_*`；策略存储后覆盖默认；设置费用预算时
  `session.cost_per_1k_tokens` 必须 > 0，否则管理员命令直接拒绝。

### 4.4 预算、限速与并发原子性

每次 `/ai` 请求（以及 `/ai retry`）在调用 provider 前通过单条 `ai.budget` 记录
CAS 原子完成“限速窗口检查 + token/费用预算预留”：

- **限速**：`rate_limit > 0` 时按 `rate_window`（默认 1m）固定窗口计数，超限返回
  “速率限制：…请在 <时长> 后重试。”且不调用 provider；窗口使用注入时钟，便于
  确定性测试；不同 chat 窗口独立，推进窗口后自动重置。
- **token 预算**：预留 = 提示词确定性估算（UTF-8 字节/3 + 每消息开销）+ 补全上限；
  补全上限为 `min(request.max_tokens, 剩余可负担额度)`，并同步写入本次请求的
  `MaxTokens`，避免无界补全。剩余额度不足提示词估算时返回明确“预算不足：…”
  （包含限额/已用/至少需要；提示管理员 `/ai policy budget`）。
- **费用预算**：按 `cost_per_1k_tokens` 将预留/实际 token 换算为费用；不足时返回
  费用预算不足错误；费用预算与 token 预算同时生效取更严格者。
- **结算/退还**：预留带唯一 ID 写入 `pending` 表；成功后用 provider 报告的
  `Usage`（缺失时确定性估算）原子替换预留，多退少补；失败/取消全额退还；同一
  预留重复结算幂等。预留 TTL 按 provider 超时/重试/退避与工具超时上界计算（最低
  5m），并在每个 provider/工具轮次前 `Renew` 续期；进程崩溃/挂起遗留的过期待结算
  预留在后续预留或清理时自动释放。若预留已过期/被清理而结算迟到，`Settle` 仍按
  实际用量封顶补记 `TokensUsed`/`CostUsed`（`Recovered=true`），不会静默丢失用量；
  若 provider 实际用量超过预留（异常/不遵守 MaxTokens），按预留
  封顶计费并拒绝本次结果（不写入助手轮、不再超预算）且 `budget_denied` 增加。
- 未配置任何预算/限速时完全跳过预算状态读写（echo/离线回放默认零额外写入）；
  离线回放强制 echo 仍可使用会话记忆与 `/ai stop`。并发测试证明预算/限速不会
  超支或超放行（CAS 冲突重试有界，失败返回明确错误）。

### 4.5 保留清理、账号擦除与指标

- **自动保留清理**：setup 时执行一次、后台按 `cleanup_interval` 周期执行（0 禁用
  后台但可 `/ai policy cleanup` 或调用 `Plugin.CleanupExpired`），单次最多删除 512
  条（`More` 可重跑），清理对象：超过 `retention_days` 的会话、损坏会话、超过
  `max_chats` 的最旧会话，以及超过保留期/过期待结算的预算记录与账号配额过期预留/
  损坏或窗口已过期记录。策略属于配置，不会被自动清理删除（需 `/ai policy reset`、
  `/ai policy erase` 或账号擦除）；账号配额策略覆盖保留直到 `/ai quota reset`/
  `reset-limits`/`erase` 或账号擦除。清理逐 key `DeleteIf`/CAS，ctx 取消/中断后重跑
  幂等且不影响其他状态命名空间。
- **账号/会话擦除**：`Plugin.EraseAccountData(ctx)` 删除当前账号作用域内
  `ai.session`/`ai.policy`/`ai.budget`/`ai.quota` 全部记录（不删除知识库）；
  `Plugin.EraseChatData` 与 `/ai policy erase` 删除单个 chat；删除账号 state 目录/
  前缀同样会移除会话与配额数据。文档化的保留/擦除范围不包含 KB（KB 由 `/ai kb delete`
  与备份/迁移管理）。擦除幂等，中断后可重跑。
- **指标**：`PluginStats()`（`plugin.StatsProvider`）在既有 `kb_*` 外增加
  `session_enabled`、`session_chats`、`session_messages`、`session_policies`、
  `session_budgets`、`session_corrupt_records`、`session_corrupt_policies`、
  `session_corrupt_budgets`、`session_storage_errors`、`session_resets/undos/retries/stops/summaries/commands`、
  `budget_denied`、`rate_limited`、`model_override_rejected`、`session_cleanup_runs`/`session_cleanup_deleted`/
  `session_cleanup_released_pending`、`approvals_expired`、`budget_settled_after_expiry`、`policy_updates`、
  `account_quota_denied`、`account_quota_overrun`、`account_quota_storage_errors`、
  `account_quota_corrupt_records`、`account_quota_settled_after_expiry`、
  `account_quota_cleanup_released_pending`、`account_quota_updates`、
  `account_quota_max_*`/`account_quota_*_used`/`account_quota_pending_reservations` 等；同时通过
  `plugin.MetricsRegistrar` 注册
  `session_storage_errors`/`session_corrupt_records`/`budget_denied`/`rate_limited`/`session_commands`/
  `account_quota_denied`/`account_quota_overrun`/`account_quota_storage_errors`/`account_quota_corrupt_records`
  指标族。均不含密钥、提示词内容或 chat 高基数标签。

### 4.6 重载、重启与回滚语义

- 会话/策略/预算位于注入的 state.Store，进程重启或 `/plugin reload ai` 后自动恢复；
  默认策略/历史模式/allowed_models/费用单价来自配置，配置变更需 reload/重启。
- `/ai policy` 命令写入持久化记录，命令成功后下一次请求即生效；失败/校验失败
  不修改已有策略。策略损坏时可 `/ai policy reset`；预算损坏时可
  `/ai policy reset-usage`。
- reload 失败（含新配置导致 Setup 失败）时 Host 使用旧配置回滚旧插件实例，
  会话/策略/预算/配额状态保持不变；回滚后 `/ai`、会话控制、策略与配额命令继续可用。

### 4.7 账号级 AI 用量配额（#584）

除每会话 `BudgetStore`/`ChatPolicy` 之外，`plugins.ai.quota` 提供跨 chat 的账号级
配额（由注入的账号作用域 `state.Store` 隔离），默认 `enabled: false`：禁用且无管理员
覆盖时不写 `ai.quota` 状态、不改变 tool/预算/计费行为。一个账号只有一条 usage 记录
（`account:state`）与可选策略覆盖（`account:policy`），均带 schema 版本、CAS revision
与 `scope=account`；记录仅保存计数/窗口/预留 ID，不保存提示词、工具参数或消息正文。

- **窗口**：`hour`/`day`/`month` 按 UTC 日历对齐；或固定时长（如 `1h`/`24h`，上限
  `366d`）自该窗口首次使用起算。窗口推进时清零用量、释放旧 pending 并递增 `epoch`；
  旧窗口在途预留结算不会污染新窗口（`WindowReset=true` 且不扣新窗口额度）。
- **限额**：`max_tokens`/`max_cost`/`max_requests`/`max_tool_calls` 均为 0=不限，
  其余边界分别 `[0,1e12]`、`[0,1e9]`（有限值）、`[0,1e9]`、`[0,1e9]`；`enabled: true`
  至少一个限额 > 0；`max_cost > 0` 要求 `session.cost_per_1k_tokens > 0`。
  所有有效限额共享同一账号总计，跨模型与 provider 汇总（不同 provider/model 的请求
  都记入同账号配额；当前不提供按 provider/model 拆分限额）。
- **请求路径**：每次 `/ai`/`/ai retry`/`/ai mcp prompt` 在调用 provider 前先通过
  每会话预算/限速，再原子预留账号 `tokens+cost+requests`（预留 ID 写入
  `pending`，完成后 `Settle` 实际 usage，失败/取消 `/ai stop` 全额 `Release` 退还，
  包括请求计数）；工具调用在真正执行前（权限检查后、审批通过后）单独原子预留
  `tool_calls`，取消未执行则退还。每次 provider/工具轮前 `Renew` 预留 TTL；
  崩溃/遗留过期 pending 在后续预留、`/ai quota cleanup` 或保留清理时释放。
- **失败语义**：配额不足在调用 provider/工具前 fail closed，返回明确“账号配额不足”
  中文提示并写 `Action=ai.quota` 审计（`status=denied|error`、`resource/limit/used`
  等安全字段，不含 prompt/参数/密钥）及 `account_quota_denied` 指标；存储失败/损坏
  同样 fail closed（`account_quota_storage_errors`/`account_quota_corrupt_records`）；
  结算时实际用量超过预留且存在对应限额时按预留封顶并拒绝结果（`account_quota_overrun`），
  不写入助手/工具轮。单条记录损坏/不兼容只影响该账号，管理员可 `/ai quota reset`
  或 `/ai quota reset-usage` 恢复，不波及其他账号状态命名空间。
- **命令**（全部 `admin`，写入 `Action=ai.quota` 审计，参数校验/越权/存储错误不落地）：

```text
/ai quota [show|status|usage]
/ai quota enable | disable
/ai quota limits <max_tokens> <max_cost> <max_requests> <max_tool_calls> [window]
/ai quota tokens <n> | cost <x> | requests <n> | tools <n> | window <window>
/ai quota reset | reset-limits | reset-usage
/ai quota cleanup | erase
```

`/ai status` 同时展示生效账号配额（来源 `config|override`、窗口、限额、已用
tokens/cost/requests/tool_calls 与 pending 数）；`Plugin.AccountQuota(ctx)`/
`Plugin.AccountQuotas()` 提供只读快照/存储访问。策略覆盖优先于配置，`reset-limits`
恢复配置默认，`reset-usage` 推进 `epoch` 使在途旧预留失效，`erase` 删除
`ai.quota` 全部记录。`--check` 静态校验所有 quota 字段，不读写状态、不访问网络。

## 5. 流式回复

`stream: true` 且当前平台适配器声明 `transport.Capabilities.Stream` 时：

- 每个增量通过 `engine.Context.Stream` 发送累计快照（`Seq` 递增，最终分片
  `Final=true`）；发送前先做流式安全脱敏，可能补全成配置秘密或关联码的尾部前缀
  暂不下发，避免在分片边界泄露部分前缀；
- 工具调用回合不发送正文分片；拿到最终回答后使用新的流 ID（`ai-<round>`）开流；
- 推理/思考增量（`Delta.Reasoning`）及思考块签名不展示到平台；流式工具调用增量/最终工具调用
  按 §2.4 的 Provider 能力组装，只有完整成功且未截断的响应才进入工具循环；
- 平台不支持流式时自动退化为一次非流式 `Chat` 普通消息，正文仍完整；
- 即使适配器声明支持，`transport.StreamFallback` 也只会把 Final 分片发给不支持的
  平台，不会丢内容；
- 瞬态错误重试/fallback 只发生在尚未输出任何增量前（见 §2.5），已输出部分内容的
  流失败不会重复发送正文。

## 6. MCP（#188 / #437）

`builtin/ai` 在 Setup 时对每个 `mcp.servers` 条目做**尽力而为**的并发发现：
单个服务器配置在静态校验阶段拒绝；运行期初始化/列表失败只记录脱敏 WARN，
不影响其他服务器或插件启动（健康服务器仍注册工具，内置 `kb_search` 仍可用）。

发现/调用协议（三种传输共用）：

1. `initialize`（默认协议版本 `2025-06-18`，上报 `clientInfo`）并校验响应
   `protocolVersion`；随后发送 `notifications/initialized`；HTTP/SSE 后续请求
   携带 `Mcp-Session-Id` 与协商后的 `MCP-Protocol-Version`；
2. `tools/list` 沿 `nextCursor` 分页直到空游标；最多 64 页/2048 个工具，
   畸形/循环游标返回 `ErrMCPProtocol`（限制错误同时 `errors.Is(err, ai.ErrMCPLimit)`）；
   非法非对象 `inputSchema` 归一化为 `{"type":"object"}`，按名称去重并稳定排序；
3. 按 `allow_tools`/`deny_tools` 过滤，再按 `tools.allowed`/`tools.permissions`
   映射；暴露名为 `<server>_<tool>`（组件中的 `_` 与非 `[A-Za-z0-9-]` 字节编码为
   `-zHH`，字面量 `-z` 中的 `-` 编码为 `-z2d`，组件间保留唯一未转义的 `_`；超长
   截断附带 `__` 标记与完整名称 SHA-256 的 16 位十六进制后缀，且不切断转义序列；
   同名冲突确定性追加 `_2`/`_3`…），权限默认 `ai.tool.<server>.<tool>`（组件内
   `.`/`%` 百分号转义）；
4. `tools/call` 返回文本/非文本内容（单工具输出上限 16 KiB，按 UTF-8 截断），
   成功输出与 `isError=true` 输出都先对 type/text/data/mimeType 等全部渲染字段及完整
   渲染文本做配置秘密脱敏（含 JSON/HTML/URL 变体），再执行字节截断，避免秘密跨截断
   边界残留前缀；`isError=true` 仍映射为 `ai.ErrMCPToolError`；每个工具经统一
   `Registry` 授权/审计，未授权不会触达服务器。

传输：

- `streamable_http`（默认）：`POST` 单端点，`Accept: application/json,
  text/event-stream`，支持 JSON 与 SSE 响应（含交错服务端通知）；初始化成功且
  注册通知处理时打开 `GET` SSE 监听流；服务器返回 404 时清空会话并重新握手；
- `sse`（旧版 HTTP+SSE）：`GET` 事件流等待 `event: endpoint`，校验 endpoint
  必须同源且满足相同 HTTP/HTTPS 规则；请求 POST 到 endpoint，响应经 SSE 流按
  JSON-RPC id 分发；支持服务端通知与断流检测；
- `stdio`：以 `command` + 字面量 `args` 直接启动子进程（**不经过 shell**，不做
  通配/变量/命令替换）；`env` 为显式附加变量，`env_allowlist` 限定从父进程继承
  的变量（省略时使用安全默认白名单：`PATH`/`HOME`/`TMPDIR`/`TEMP`/`TMP`/
  `LANG`/`LC_ALL`/`TZ`/`SYSTEMROOT` 等，显式 `[]` 表示不继承），`cwd` 为工作
  目录；按行 JSON-RPC 通信，stderr 有界采集并脱敏；协议错误/退出会终止并回收
  子进程，`Close`/插件 disable/reload/Stop 等待子进程与读/写 goroutine 退出。

通知与生命周期：

- `notifications/tools/list_changed`（HTTP GET SSE、POST SSE、旧版 SSE、stdio
  均可）触发异步刷新 `tools/list`，在注册表锁内用 `ai.Registry.Replace`
  **原子替换**该服务器的工具集合（新增/删除/权限覆盖一并生效，重复通知幂等）；
  刷新失败保留旧工具定义；
- 启用重连时（默认 `max_attempts: 3`、`base_delay: 100ms`、`max_delay: 2s`，
  指数退避受 `max_delay` 限制），瞬态连接/5xx/408/425/429/404 会话失效会重新
  握手、重建 stdio 子进程/SSE 流并触发工具刷新；401/403/400/协议/超时/上下文
  取消不重试；重连成功回调仅投递刷新任务，取消/关闭后立即停止重试；
- 单次请求与传输启动/旧版 SSE endpoint 发现均受同一配置超时约束（默认 10s，最大
  5m），取消/超时映射为 `errors.Is(err, ai.ErrMCPTimeout)`；SSE 事件流本身仍绑定
  客户端生命周期而不是握手超时；通知处理器在独立 worker 上异步执行，读取循环仅向
  有界 FIFO 队列非阻塞投递（队列满时丢弃最新通知），因此处理器可安全调用嵌套
  RPC/`Close` 且不会阻塞传输读取循环；HTTP 非 2xx/JSON-RPC error 映射为
  `*ai.MCPError`（`Code`/`Message`/`Data`/`Status`，消息与 Data 已脱敏）；
  普通 JSON 响应上限 4 MB，SSE 单行/单消息受同一上限约束；一次性请求的 SSE 响应
  另受累计流大小限制，解码器超限统一映射为 `ErrMCPProtocol`+`ErrMCPLimit`；
  持久通知流（Streamable HTTP GET watch 与旧版 SSE 事件流）只保留单行/单帧上限，
  不设生命周期累计配额，避免长连接在正常通知累积后被误判失败；
- 明文 `http` 仅允许回环地址或显式 `allow_insecure_http: true`；默认 HTTP
  客户端限制同主机/不降级重定向；错误、日志与审计统一脱敏 MCP headers
  （含 Bearer/Basic/Token 凭据）、显式 env、敏感 args 与 URL 敏感查询参数。
  敏感名称的值及其原文/JSON/HTML-JSON/URL 编码变体始终替换；非敏感名称的
  header/env 值仅在长度 >= 8 rune 时替换，短非敏感值不会污染资源/提示词/普通输出。

生命周期与清理：`builtin/ai` 设置 `Close()`（插件实例实现 `io.Closer`），Host
在 Disable/Reload/Stop 时调用；关闭会取消刷新 worker、重连退避、HTTP 监听流、
旧版 SSE 流与 stdio 子进程并等待 goroutine 退出，随后移除该服务器注册的工具。
服务器工具/会话变化无需手动 `/plugin reload ai`；修改 `mcp.servers` 配置本身仍
需 reload 或重启。

### 6.1 资源与提示词（#585）

`ai.MCPClient` 在 tools 之外提供 MCP resources/prompts 原语（三种传输共用，配置
限制在 `MCPConfig.MaxResourceBytes/MaxResourceLines/MaxPromptBytes/MaxPromptLines`）：

- `Resources(ctx)` / `ResourceTemplates(ctx)` / `Prompts(ctx)`：沿 `nextCursor` 分页
  （最多 64 页；资源/模板最多 2048、提示词最多 1024），检测重复/循环游标与畸形
  游标，校验 URI/scheme/template/名称/参数唯一性，按 URI/模板/名称去重并确定性排序；
  元数据经 header/env/args 脱敏器脱敏；
- `ReadResource(ctx, uri)`：校验绝对 URI（禁止空白/控制字符/伪造 scheme `data`/
  `javascript`/`vbscript`/userinfo，长度上限 2048）；响应 `contents` 必须非空，
  文本/二进制（base64 校验）总量受 `max_content_bytes`/`max_lines` 限制，超限/畸形
  返回 typed `ErrMCPProtocol`/`ErrMCPLimit`，文本与错误脱敏；非文本 blob 仅显示长度/
  MIME 摘要，不把媒体字节交给模型；
- `GetPrompt(ctx, name, args)`：参数名/值/数量/控制字符校验，响应消息最多 64 条、
  role 仅 `user|assistant`，文本/二进制总量受边界限制，畸形/超限返回 typed error；
  `RenderMCPPromptMessages` 生成带角色标签的渲染文本（非文本内容仅标记 omitted）；
- `SetResourcesChangedHandler`/`SetPromptsChangedHandler` 监听
  `notifications/resources/list_changed` 与 `notifications/prompts/list_changed`
  （Streamable HTTP GET SSE/旧版 SSE/stdio POST 通知共享 `dispatchNotification`），
  仅设置新回调也会开启 HTTP 通知监听；`SetReconnectHandler` 在重连重新握手后通知
  上层刷新；`Close` 取消监听/握手并等待 goroutine/子进程退出。

`builtin/ai` 仅在与 `resources`/`prompts` 配置 opt-in 时才在发现/通知/重连时拉取并
过滤元数据（默认 tools-only 行为、请求序列与工具列表完全不变）：

- **策略**：资源 URI 必须满足 `allowed_schemes`（默认 `https`）、`allow` glob 且不命中
  `deny`；模板必须满足 `allow_templates` 且不命中 `deny_templates`；提示词名称必须
  满足 `prompts.allow` 且不命中 `prompts.deny`（allow 为空即全部禁止）。glob `*`
  匹配任意字符序列（含 `/`），`?` 匹配单个 rune，锚定匹配。`expose` 固定 URI 在
  `--check` 静态校验阶段拒绝不在 allow 列表/命中 deny 的配置；按 `name` 暴露要求
  `resources.allow` 非空且运行时资源列表只缓存通过策略的条目。
- **只读资源工具**：`resources.expose` 每项用 `alias` 或默认派生名暴露为
  `mcp.<server>.resource.<alias>`（命中 `tools.allowed` 过滤；权限默认
  `ai.tool.mcp%2E<server>.resource%2E<alias>`，可由 `tools.permissions` 覆盖）。执行器
  仅读取配置的固定 URI 或按 `name` 解析当前缓存中通过策略的 URI，忽略模型参数，
  不存在“任意 URI”工具入口；输出经统一工具授权/审计（`Action=ai.tool`）、账号工具
  配额与 16 KiB 截断。`resources/list_changed` 刷新资源/模板缓存并使用
  `Registry.Replace` 原子替换工具集合（新增/移除/描述变化一并生效），刷新失败保留
  旧缓存与旧工具定义；reconnect 同样刷新工具/资源/提示词缓存。
- **提示词命令**：`/ai mcp prompt <server> <name> [key=value ...]` 要求 `ai.use`，
  在调用服务器前校验服务器/allow 列表、`prompts.max_arguments` 与参数定义（必填/
  未知/重复/非法名值/长度上限）；`prompts/get` 响应经内容边界与脱敏后通过
  `runChatTurn` 注入当前会话轮次（共享每会话策略、预算/限速与账号配额）。成功/拒绝/
  超限均写 `Action=ai.mcp` 审计（仅服务器/名称/参数个数/消息数/状态/错误码，不含
  参数值/提示词正文/密钥）。`/ai mcp list [server]` 为 admin 诊断命令，展示经过滤
  且脱敏的元数据。服务器无对应能力或刷新失败只记录脱敏 WARN 并按策略拒绝/保留旧
  数据，不影响其他服务器、工具或插件；缓存只存在内存且大小有界（不持久化媒体字节）；
  Disable/Reload/Close 清理客户端、通知监听流与注册的工具。

## 7. 知识库（#188 / #438）

`KnowledgeBase` 存储在注入的 `state.Store` 中（账号级 `state.Scoped` 由 app 完成），
`kb.backend: file` 时使用独立的 `state/filestore` 目录，并在插件内再按
`tenant/platform/account` scope。文档与向量索引使用同一个 namespace（默认
`ai.kb`），因此天然继承 store scope/文件目录隔离；不同 namespace 或不同
`state.Scoped` 的租户/channel 互相不可见，文档 Metadata 谓词（如 `channel`）可
进一步过滤。

文档模型（旧字段保持兼容，新增字段在旧文档缺失时按需派生）：

```json
{
  "id": "7f3c...",
  "title": "部署",
  "text": "运行 remilia --check 校验配置",
  "metadata": {"source": "docs/deploy.md", "channel": "ops"},
  "updated_at": "2026-12-13T00:00:00Z",
  "format": "text",
  "content_hash": "…",
  "chunk_refs": [
    {"id": "chunk-…", "index": 0, "start": 0, "end": 42, "hash": "…", "heading": ""}
  ],
  "schema_version": 2,
  "scope": {
    "visibility": "restricted",
    "chats": ["chat-a"],
    "users": ["vip"],
    "roles": ["admin"],
    "namespaces": ["ops"]
  }
}
```

保留的兼容方法：`Upsert`（ID 为空时由标题+正文 sha256 派生，单条 512 KiB 上限，
仍只写文档+分块引用）、`Get`、`Delete`（同时删除索引记录，幂等）、`Count`、
`Query`（默认关键词 BM25 近似结果与旧版一致）、`Import`（v1 JSON 形状兼容）。
`Query`/`QueryWithOptions`（显式 `Scope *ScopeContext`）与 `kb_search` 均在排序前
执行 scope 过滤并返回 `Hit.Citation`；无 scope 上下文的调用仅可见 public/默认
public 文档，显式 restricted 文档 fail closed。显式 `schema_version=1` 的旧文档保持
可读并按 `kb.scope.default_visibility` 解析有效可见性（默认 `public`）；缺失
`schema_version`（schema 0）的预发布记录不再兼容，返回 `ErrDocumentIncompatible`
并保留原字节（#679）。

### 7.1 文档摄入、格式与确定性分块

`KnowledgeBase.Ingest(ctx, IngestRequest)` 与 `/ai kb add`、`/ai kb import` 使用统一
摄入管线：

- **支持格式**：`text`、`markdown`、`json`（`FormatAuto` 按 `metadata.filename/source/
  file/path` 的扩展名 `.txt/.text/.md/.markdown/.mdown/.mkd/.json` 或正文内容自动识别；
  带 `.pdf` 等未知扩展名返回 `ErrUnsupportedDocumentType`，不会静默当纯文本接收）。
  JSON 输入是单文档对象，支持 `id/title/heading/source/content/text/metadata/updated_at`
  （`updated_at` 兼容 unix 秒/毫秒与 RFC3339）。
- **大小/类型/数量上限**：输入内容不超过 `MaxIngestBytes`（512 KiB）；规范化后基础文档
  JSON（不含分块引用）不超过 512 KiB，含 `chunk_refs` 的存储记录上限 2 MiB（为旧
  `Upsert` 兼容预留引用开销）；单块 `max_runes` 16..8192、`overlap_runes` 0..max_runes-1、
  单文档 `max_chunks` 1..4096（默认 4096）；超出返回 `ErrDocumentTooLarge` 等 typed error。
  空/非法文档返回 `ErrInvalidDocument`。
- **规范化**：CRLF/CR 统一为 LF、去首尾空白、非法 UTF-8 确定性替换为 `U+FFFD`，
  保证分块字节偏移始终指向有效文本。
- **分块**：按 rune 窗口切分，优先在段落（双换行）、换行、空白处切分，否则硬切；
  Markdown 按 ATX 标题分节（围栏代码块内 `#` 不当作标题）并在块元数据记录
  `heading`；相邻块带 `overlap_runes` 重叠。相同文档/配置得到完全一致的块。
- **稳定 ID/元数据**：块 ID 为 `chunk-<sha256(document_id,index,chunk_text) 前 16 位>`；
  块元数据包含 `document_id`、`chunk_index`、`chunk_count`、`format`、`content_hash`、
  `chunk_hash`、`heading`（如有）以及文档 Metadata 的副本。
- **幂等与原子更新**：`content_hash` 覆盖标题/格式/正文/元数据；重复相同摄入返回
  `Unchanged=true` 且不重写。若既有文档的索引缺失、过期或块无向量（此前 fallback），
  相同内容的下一次摄入会刷新该文档索引并在提供方恢复后自愈。更新先写文档再增量写
  该文档索引；索引写失败或 context 在两次写入间取消时回滚文档，旧文档与旧索引保持
  完整；嵌入阶段取消/失败发生在写入前，同样保留旧状态。
- **嵌入失败契约**：`on_error=fallback` 写入文档/分块但不写向量，索引状态降级，
  查询回退关键词；`on_error=fail` 返回 typed 错误且不修改文档/索引。

### 7.2 检索模式、混合打分与回退

`QueryWithOptions` 支持 `Mode`（`auto`/`keyword`/`hybrid`）、权重覆盖、`Metadata`
精确过滤与 `Limit`（默认 5，最大 50）；查询最大 rune 数默认 1024（可配置
16..8192），超限返回 `ErrQueryTooLarge`。

- **keyword**（默认，无嵌入提供方时 `auto` 也解析为 keyword）：与旧版完全相同的
  确定性 BM25 近似（ASCII/Unicode 单词 + 中文二字组、标题加权）；不调用嵌入提供方。
  分数降序，同分按文档 ID 升序；旧版兼容行为/排序不变。
- **hybrid**：对文档做 BM25，对查询文本生成向量并在当前索引 generation 中做余弦
  相似度检索；按文档取最佳块向量（块按分数/索引/ID 确定性排序并附带最多 3 个命中块
  `Hit.Chunks`）。归一化后合并：
  `lex_norm = lexical / max_lexical`、`vec_norm = (cosine + 1) / 2`、
  `score = (lexical_weight*lex_norm + vector_weight*vec_norm) / (lexical_weight + vector_weight)`。
  权重均 >= 0 且不能同时为 0；`vector_weight=0` 时等价关键词且不调用嵌入；`lexical_weight=0`
  时仅按向量召回（仍包含无词面命中的文档）。最终按 `score` 降序、文档 ID 升序排序，
  同查询/语料/配置在重启前后结果稳定。
- **过滤与隔离**：`Filters` 对文档 Metadata 精确匹配；`Scope`（或 `Query` 的
  默认空上下文）按文档可见性/ACL 在 BM25 打分与向量聚合之前过滤候选；混合检索
  只会聚合过滤后文档的索引命中，不会把其它文档带出。租户/账号隔离由
  `state.Scoped`/namespace/文件目录保证；`Items`/`Chunks`/`Stats` 同样只在当前
  namespace。每条 `Hit` 带可追溯 `Citation`（文档 ID/source/namespace/scope/
  score/mode/fallback）；拒绝文档只计入无标签指标 `scoped_queries`/`scope_denied_documents`，
  隐藏文档与不存在查询返回相同空结果，不泄漏存在性。
- **自动回退**：向量不可用或索引不可读时自动返回关键词结果（`Hit.Fallback=true`、
  `RetrievalMode="keyword"`），不阻断查询；`Stats` 记录 `fallbacks`、
  `last_fallback_reason` 与 `last_retrieval_mode`。回退原因包括
  `embedding_disabled`、`embedding_unavailable`、`embedding_dimension`、
  `embedding_provider`、`embedding_model`、`embedding_invalid`、`embedding_too_large`、
  `embedding_error`、`index_missing`、`index_unavailable`、`index_incompatible`、
  `index_corrupt`、`index_no_vectors`、`index_empty`、`index_stale`。无词元的标点/emoji
  查询在 hybrid/vector 模式下仍会调用嵌入检索，仅关键词模式直接返回空结果。查询
  context 取消时直接返回取消错误，不伪装成回退结果。

### 7.3 嵌入提供方

`EmbeddingProvider` 接口为 `ModelInfo() EmbeddingModelInfo` + `Embed(ctx, texts)
([]EmbeddingVector, error)`。内置实现：

- `DisabledEmbeddingProvider`（默认 `provider: none`）：调用返回 `ErrEmbeddingDisabled`，
  知识库保持关键词模式；
- `FakeEmbeddingProvider`（`provider: fake`）：对分词结果做 SHA-256 特征哈希到配置
  维度、符号累加并 L2 归一化；默认模型 `fake-hash-v1`、维度 64，跨运行完全确定，
  适合离线/测试；
- `OpenAIEmbeddingProvider`（`provider: openai`）：OpenAI 兼容 `/embeddings` 客户端。
  `model` 必填；`base_url` 默认 `https://api.openai.com/v1`（非回环地址必须 https），
  默认客户端限制重定向到同主机且不降级为明文；`dimension=0` 由首次成功响应推断并校验
  后续维度/模型/数量/有限值；单批上限 128、超时默认 10s（最大 5m）。错误包含
  provider/状态/消息但不含 `api_key`，并对回显凭据脱敏。

调用方批处理分块（`batch_size`）并校验返回向量数量、模型元数据、维度、NaN/Inf 与
空向量，不匹配返回 `ErrEmbeddingDimension`/`ErrEmbeddingModel`/`ErrEmbeddingInvalid`
等 typed error；`ErrEmbeddingUnavailable` 包装 HTTP/网络/超时错误。

### 7.4 向量索引、持久化、迁移与回退

`VectorIndex` 接口（`Meta/PutDocument/GetDocument/DeleteDocument/Query/ListDocuments/
Rebuild/Stats`）的内置实现是 `StateVectorIndex`，与文档同处注入的 `state.Store`：

- 键布局：`idx:meta`（`IndexMeta`：`schema_version=1`、generation、嵌入 provider/model/
  dimension、chunker_version、updated_at）与 `idx:g:<generation>:doc:<docID>`（单文档
  文档级元数据+块引用+向量）。文档正文不重复存储，命中时按文档偏移还原块文本；
  文档元数据只在文档记录保存一次，命中块元数据由文档与块引用重建，单条索引记录
  编码后超过 2 MiB 会被拒绝。
- **增量**：`PutDocument`/`DeleteDocument` 只重写单篇文档的 key，generation 不变，
  不扫描其他文档；`Rebuild` 在 staging generation 写入全部文档后原子切换 `idx:meta`，
  失败/取消清理 staging 并保留旧 generation；重建期间查询仍可读旧快照。
- **校验与降级**：读取时校验 schema 版本、generation、维度、块 ID 唯一性、向量有限值
  与记录大小；混合查询与 `Stats` 比较索引元数据的 schema/provider/model/dimension/
  chunker_version 与当前配置，全部匹配才视为 `ready`，不匹配回退关键词并标记
  `incompatible`。损坏记录标记 `corrupt` 并在混合查询回退关键词，不兼容版本标记
  `incompatible`；`Stats` 用 `empty/keyword_only/ready/missing/degraded/incompatible/corrupt`
  暴露索引状态，配额/过期文档计数，且 `chunks` 始终以权威文档分块数为准；损坏或不
  兼容索引可通过 `/ai kb reindex` 从文档无损重建。余弦相似度与范数按最大分量缩放，
  有限极大分量不会产生 NaN/Inf 分数，NaN/Inf 向量在写入与查询时被拒绝。
- **持久化**：Memory/File/SQLite 后端重启后按索引元数据与记录恢复查询；同一账号
  `state.Scoped` 隔离；`Reindex` 幂等（重复重建结果与全量构建一致），并发写入冲突
  重试，仍冲突返回 `ErrIndexConflict`。
- **迁移**：显式 `schema_version=1` 的旧文档（无 `chunk_refs`/`content_hash`）保持可读，
  `Chunks`/`List`/`Stats` 按需计算分块；缺失 `schema_version` 的 schema 0 预发布记录
  不兼容并保留原字节；`/ai kb reindex` 从现有全部文档重建索引且不修改/丢失原文档。
  分块配置或嵌入 provider/model/dimension 变化后必须执行 reindex（旧索引不会被静默
  混用）；`IndexMeta` 版本不兼容时查询自动回退并报告 `incompatible`。

### v1 知识库导入

framework 提供 `ai.KnowledgeBase.Import`，接受 v1 `knowledgebase` 的 JSON 形状：
chunk 数组、`{"documents":[...]}`、`{"chunks":[...]}` 或单文档对象；`/ai kb import`
使用原始消息正文保留 JSON 引号/空白，且对显式 `{"format":"markdown|json|text",
"content":...}` 单文档走 `Ingest`（支持 Markdown/JSON 摄入）。映射：

| v1 `Chunk` | v2 `Document` |
|---|---|
| `source` | `Metadata.source`，Title 回退 |
| `heading` | `Metadata.heading`，Title 优先 |
| `content` | `Text` |
| `hash` | `Metadata.v1_hash` |
| `updated_at`（unix 秒/毫秒或 RFC3339） | `UpdatedAt` |
| `id`（数字） | `ID`（字符串） |
| `vector`/`dim`/`model` | 忽略（不信任 v1 向量；需要混合检索时由 reindex 重新嵌入） |

`Import` 逐条幂等写入文档与分块引用；重复导入相同 payload 不增加文档数。导入后如
启用嵌入，执行 `/ai kb reindex` 构建向量索引（`/ai kb import` 也会提示）。

```go
kb := ai.NewKnowledgeBase(state.Scoped(store, accountKey), ai.DefaultKnowledgeNamespace)
result, err := kb.Import(ctx, data)
```

### 7.5 文档 scope、检索 ACL 与 citation 溯源（#556）

- **文档模型与 schema**：`Document.Scope`（`*DocumentScope`）与
  `Document.SchemaVersion` 持久化在 `doc:<id>` 记录中（当前
  `DocumentSchemaVersion = 2`；仅显式 `schema_version=1` 可由显式迁移工具升级，
  缺失 `schema_version` 的预发布记录不兼容）。`DocumentScope` 字段为
  `visibility`（`public`|`restricted`）、`namespaces`/`chats`/`users`/`roles` 列表；
  `Upsert`/`Ingest`（含 JSON 输入 `scope`）与 `/ai kb import` 显式格式文档可在摄入
  时附带 scope，未显式指定时使用 `kb.scope.default_visibility`（默认 `public`）。
  内容不变但 scope 变化时只重写文档记录并保留既有 ContentHash/分块/索引/嵌入。
- **校验与规范化**：`NormalizeDocumentScope`/`ParseDocumentScopeJSON` 拒绝未知
  visibility、未知 JSON 字段、public 携带 ACL、空/控制字符/非法 UTF-8/超长（>128
  rune）/过多（每维 >64）条目；列表去空白、去重并排序，roles 规范化为小写，
  保证相同 scope 幂等与序列化确定。存储中损坏/不兼容 scope 记录在查询/列表/迁移中
  隔离跳过（`Get` 返回 typed `ErrInvalidScope`/`ErrDocumentSchemaIncompatible`），
  不影响其他文档。
- **可见性语义**：`public` 对所有持有检索权限的调用方可见（`public` 与 ACL 组合被
  拒绝）。`restricted` 对每个非空 ACL 维度做 AND（维度内任一值命中即可）：
  `chats` 匹配调用方 `ChatID`、`users` 匹配 `UserID`、`roles` 匹配事件
  `Sender.GroupRole`（大小写不敏感，或直接 API `ScopeContext.Roles`）、
  `namespaces` 与调用方命名空间集合求交集（插件内调用方命名空间为知识库 namespace
  与 `tenant/platform/account` key）。所有 ACL 维度均为空时对任何调用方都不可见
  （fail closed）；无调用方上下文（`Scope == nil` 或空上下文）只可见 public/默认
  public 文档。旧记录无 scope 时按 `kb.scope.default_visibility` 动态解析。
- **检索与 citation**：`QueryWithOptions`/`List` 接受显式 `Scope *ScopeContext`
  并在排序前过滤；`kb_search` 从事件 chat/sender/群角色/账号命名空间派生调用方
  上下文（模型参数不可覆盖），隐藏与不存在查询均返回“知识库没有匹配结果。”。
  `Hit.Citation`/工具输出/`/ai kb query` 输出包含 `document_id`、`source`、
  `namespace`、`scope`、`score`、`retrieval_mode`/`fallback` 追踪信息。嵌入失败
  回退关键词时仍执行同一 scope/ACL 过滤。
- **管理员 API/命令**：framework 提供 `SetDocumentScope(ctx, id, scope)`、
  `DeleteDocumentScope(ctx, id)`（删除显式 scope 恢复默认策略，幂等）与
  `MigrateScopes(ctx, ScopeMigrationOptions{DefaultVisibility,Limit,DryRun})`；
  `/ai kb scope list|set <id> <json>|delete <id>|migrate [limit] [dry-run]` 全部要求
  `admin` 权限并写入 `Action=ai.kb` 审计（`scope-list`/`scope-set`/`scope-delete`/
  `scope-migrate`，记录文档 ID、规范化 scope、schema 版本与迁移计数；失败/拒绝脱敏）。
  `set`/`delete` 只重写文档记录，不删除或重建嵌入索引。
- **增量迁移与兼容**：`MigrateScopes` 按文档 ID 排序处理显式 `schema_version=1` 的
  旧文档（缺失 schema_version 的 schema 0 记录视为不兼容并跳过），补写当前 schema 与显式默认 scope（可传入覆盖可见性），支持
  `limit` 分批、`dry_run` 预览、取消与失败后幂等重跑；损坏/不兼容记录计入
  `skipped` 并保持原样。当前 schema 下 `scope` 为 nil 的记录继续动态跟随
  `kb.scope.default_visibility`，不会被迁移覆盖。迁移不修改正文/分块，也不删除
  任何旧嵌入；默认 `public` 策略下既有文档/查询行为保持兼容。
- **指标**：`KnowledgeStats`/`/ai kb stats`/`PluginStats` 暴露有界无标签计数
  `scoped_queries`（携带显式调用方上下文的查询数）与 `scope_denied_documents`
  （因 scope 被过滤的候选文档累计数，含隐藏文档但不含 ID/标签）；`/ai status` 同时
  显示默认 scope 策略。

### 7.6 指标、健康与性能边界

`KnowledgeBase.Stats(ctx)` 返回文档/块计数、索引状态/版本/generation/字节/损坏/过期
文档数、嵌入 provider/model/维度、检索模式、查询/混合/回退/摄入/删除/重建计数、
最近/平均查询延迟与最近回退原因；`/ai kb stats` 与 `/ai status` 展示该快照。
`builtin/ai` 实现 `plugin.StatsProvider`（`PluginStats()`），由
`plugin.Host.PluginStats()` 汇总时填充插件名与账号，指标名包括 `kb_documents`、
`kb_chunks`、`kb_index_bytes`、`kb_index_corrupt`、`kb_stale_documents`、
`kb_queries`、`kb_hybrid_queries`、`kb_fallbacks`、`kb_ingestions`、`kb_deletes`、
`kb_reindexes`、`kb_last_query_latency_ms`、`kb_avg_query_latency_ms`（不含密钥/高基数
标签；索引损坏或不兼容时 `Healthy=false`）。

文档化边界（测试覆盖）：

- 单文档输入 <= 512 KiB、默认分块 <= 4096 块；列表默认 20/最大 100；查询默认 5/最大 50；
  混合命中块摘要最多 3 个。
- 基准语料（60 篇短文档、fake 64 维嵌入）状态总大小（key+value）上限 4 MiB；
  `TestKnowledgeStateSizeBoundsForBenchmarkCorpus` 验证；索引查询在 in-state 后端
  线性扫描当前 generation 的块向量（60 篇语料、50 篇查询基准见
  `BenchmarkKnowledgeHybridQuery`/`BenchmarkKnowledgeReindex`，本地 `go test -run
  '^$' -bench BenchmarkKnowledge -benchmem ./ai`）。
- 不在本 issue 范围：托管向量数据库后端（仅保留 `VectorIndex` 接口）、Web 爬取服务、
  文件上传 UI、多模态嵌入（仅文本 KB）、自动后台同步调度器；in-state 索引为单进程
  state 语义，多实例共享需使用共享 `state.Store` 与外部串行化写入。
- **回滚**：将 `kb.embedding.provider` 设为 `none`（或 `retrieval.mode: keyword`）
  并 reload/重启即可立即回到关键词 BM25；无需删除文档或索引，旧文档仍可读，后续
  可重新启用嵌入并 `/ai kb reindex`。`kb.embedding.on_error: fallback` 也保证运行时
  嵌入故障不会阻断查询。

## 8. 隐私与安全

- `/ai` 会把**当前提示词**以及（仅当当前会话在 `plugins.ai.history_chats` 中
  opt-in 时）过滤后的历史记录发送给配置的 provider。历史默认关闭；开启后已排除
  命令消息、已知秘密关键词与一次性关联码/邀请码，但请不要把密钥、身份证号等
  敏感内容发到不信任的模型端点。详见 §4。
- API key（含 `kb.embedding.api_key`、`fallback.api_key`）通过 `${ENV}` 注入，不要提交
  到仓库或写进聊天；`/ai status`、`/ai kb stats` 不显示 key；回复、日志、错误与审计
  统一脱敏。Provider 错误消息还会替换请求中长度 >= 8 rune 的提示词正文为
  `[REDACTED_PROMPT]`；Chat/Stream/ListModels 与嵌入提供方的 HTTP/传输/解码/请求
  错误同样脱敏 API key 与提示词/输入文档/查询正文，保留 `errors.Is/As` 错误链，
  并覆盖 URL/query/path 编码、JSON/HTML-JSON 转义与错误文本中引号/JSON/查询参数
  形式的敏感赋值；MCP tools/call 成功与错误输出都会在截断前完成字段与完整文本脱敏；
  错误、日志与审计默认不记录提示词、工具参数或原始媒体字节。
- 嵌入提供方、OpenAI/Anthropic provider 与 fallback provider 都是外部信任边界：
  `base_url` 非回环地址必须 `https`、不得携带用户信息/query/fragment，默认客户端
  拒绝跨主机/降级重定向；密钥只发送到配置的兼容端点（Anthropic 使用 `x-api-key`）。
- 多模态消息只保存 URL/media_hash 引用与元数据，不把原始媒体字节写入
  state/session/spool；事件中的媒体由内容寻址缓存按 hash 解析为瞬时请求字节。
- 会话记忆（#434）默认关闭；启用后会话记录/历史注入统一经过脱敏与命令/秘密/PII
  过滤，审计只记录子命令/计数/安全错误码，不记录提示词/消息内容；存储错误日志
  有界且不包含底层错误文本。会话状态位于账号作用域 `state.Store`，启用加密时
  自动加密落盘；账号擦除/保留清理按 §4.5 处理。
- MCP 服务器是外部信任边界：只配置可信端点，设置 `allow_tools`/`deny_tools`，并用
  `tools.permissions` 收窄工具权限；MCP 工具返回错误时只把（脱敏后的）错误文本交给模型。
  stdio 命令/参数按字面量执行、不经过 shell；`env_allowlist` 默认最小化继承父进程
  环境，显式 `env` 与敏感 args/headers 在错误、日志、回复与审计中替换为 `[REDACTED]`。
  响应/分页/工具输出与重连次数均有界；`tools/list_changed` 刷新与失败保留旧定义见 §6。
- MCP 资源与提示词（#585）是额外不可信外部边界：默认不暴露任何资源工具/提示词；
  开启时必须配置 `resources.allowed_schemes`/`allow`/`deny`/模板白名单与
  `prompts.allow`/`deny`，`--check` 静态拒绝越权 expose/危险 scheme/超界限制。
  资源 URI 禁止空白/控制字符/userinfo 与 `data`/`javascript`/`vbscript`，读取/提示词
  内容与行数受 `max_content_bytes`/`max_lines` 限制，超限/畸形返回 typed error；
  资源工具只读固定/策略内 URI（不接受模型传入 URI），输出仅进入统一工具权限/审计
  与截断链路；prompt 参数按服务器定义校验，正文/参数值不进入日志/审计/回复错误，
  消息/资源元数据与文本内容应用与 Provider/MCP 相同的秘密脱敏；非文本 blob 不进入
  模型提示词。账号配额状态只存计数与预留 ID，不保存提示词/参数/消息正文。
- 知识库文档与历史消息受 `plugins.messagelog.retention_days`、state 后端保留策略
  影响；删除账号数据时同时清理 state 目录与 `kb.dir`（文档、分块索引 `idx:*` 均在
  同一 store/namespace 内）。
- 工具调用审计：`Action=ai.tool`，只包含工具名、状态（`ok`/`denied`/`error` 及审批状态）
  与可选脱敏错误文本；不记录工具参数/提示词/密钥（避免把用户数据写进审计）。工具参数在
  单次调用中仅存在于内存；敏感工具审批为支持重启/滚动升级恢复（#559），会把待审批请求
  参数与基础事件持久化到既有 `interaction` 状态命名空间（`approval:<request_key>`，带
  `tools.approval.ttl` TTL），token 记录本身只保存 `ai.approval` 描述符（`request_key`
  与 `approve`/`deny`）。审批到达终态/取消/过期时立即清空持久化参数与基础事件；启用
  `secrets.encryption` 时该状态随账号 state 加密落盘，不再视为仅内存数据；没有描述符的
  旧 token 在重启后仍安全拒绝。知识库管理审计：`Action=ai.kb`，
  包含 `subcommand`/`status`（`ok|error|denied`）与文档 ID/计数/scope 等元数据，错误
  文本脱敏，不记录完整文档正文或查询明文；查询审计仅含 `query_sha256`/`query_runes`、
  调用方上下文、生效 scope 与返回结果的 `results`/`citations`，隐藏文档不进入审计。
  工具调用审计对其余工具仍仅记录名称/状态/脱敏错误；`kb_search` 额外记录同样脱敏的
  `caller`/`scope`/查询摘要/result IDs/citation 元数据（嵌套字符串同样脱敏）。

## 9. 迁移闸门（AI 账号）

**硬性要求：同一账号不得同时运行 v1 与 v2。** AI 账号在通过本节闸门前必须继续
留在 v1；v2.0/v2.1 的通用切换闸门见
[V2_MIGRATION.md](../02-user-guides/V2_MIGRATION.md) 与
[V2_CUTOVER_DRILL.md](../02-user-guides/V2_CUTOVER_DRILL.md)。

### 9.1 前置检查

- [ ] v1 侧停止该账号，确认没有 v1 进程仍持有 `data/`。
- [ ] v2 配置通过 `remilia --config=config.v2.yaml --check`。
- [ ] 先用 `provider: echo` 启动，发送 `/ai 测试` 收到离线回复。
- [ ] `ai.use` 与所需工具权限已通过配置角色或 `/perm grant` 授予；`admin` 仅给运维。
- [ ] `plugins.messagelog` 已启用并写入目标会话（`/msglog tail` 能看到消息）。
- [ ] provider 端点/模型在测试环境验证（`timeout`、`max_tokens`、`retry`/`fallback`
      合理）；`/ai status` 与错误日志不出现 API key 或提示词明文。
- [ ] MCP 服务器 URL 可达；`/ai tools` 能看到预期工具；每个工具权限按最小化配置。
- [ ] 知识库按 §7 导出/导入，`/ai kb query` 命中预期文档；若启用混合检索，
      `/ai kb stats` 显示 `index_state=ready`，`/ai kb reindex` 可重建且无数据丢失；
      验证禁用嵌入（`provider: none`）时仍可回退关键词查询；如启用 scope/ACL，先执行
      `/ai kb scope migrate`（或先 `dry-run` 检查）并用不同 chat/user/role 验证隔离、
      citation 与审计脱敏。
- [ ] 确认平台 `Capabilities().Stream` 与 `stream` 配置符合预期（不支持时回退最终消息）。
- [ ] 有回滚方案：保留 v1 二进制/配置/数据副本；v2 出问题时可切回 v1（同一账号
      同一时间只能有一个运行）。

### 9.2 v1 → v2 映射与已知缺口

| v1 AI 能力 | v2 状态 |
|---|---|
| OpenAI / Anthropic provider | 均支持兼容端点；能力矩阵、流式工具/推理增量、结构化/推理控制、模型列表与内嵌嵌入按 §2.1 提供；旧 Provider 适配器按兼容契约降级 |
| 会话历史/长期记忆/摘要 | 按账号+会话本地持久化（默认 opt-in；用户/助手/工具轮、过期/上限清理、`/ai summary` 本地确定性摘要）；不自动导入 v1 长期记忆，保留 messagelog 只读历史兼容 |
| 自定义技能（`/ai skill`）、待办、计划、通用自主 agent 审批流 | 未移植；#435/#559 提供敏感工具审批门（interaction token 单次批准/拒绝，持久化描述符支持重启/滚动升级续接）与带外结果回复 |
| 自动发现已注册命令为工具 | 未移植，且**默认不暴露任何命令**；新增显式 opt-in `command.Definition.Tool` 命令工具与插件工具提供者（`plugin.Context.AITools`，#435），同时校验命令与工具权限，`tools.allowed`/`tools.permissions` 兼容 |
| 图片/多模态附件 | 支持事件图片/音频/文件引用与工具多模态结果（仅引用/hash，大小/类型限制，Provider 按能力编码或返回可操作 unsupported；不提供上传 UI/任意媒体转码） |
| `/ai reset|undo|retry|stop|summary|stats|memory` | `reset/undo/retry/stop/summary` 已支持（权限/审计/原子语义见 §4.2）；`/ai memory` 全局记忆与 `/ai stats` 未移植（`/ai status`/`/ai policy usage`/指标提供统计）；记忆是会话级，非跨会话个人记忆图 |
| RBAC/审批（v1 工具策略） | 改为权限串 `ai.use` / `ai.tool.<server>.<tool>` + 每轮检查 |
| MCP stdio 传输 | 支持（`transport: stdio`，command/args 无 shell、env allowlist/cwd、子进程随插件 teardown/reload/disable 清理） |
| MCP 工具列表订阅/自动重连 | 支持（Streamable HTTP GET SSE/旧版 SSE/stdio 通知；`tools/list_changed` 原子刷新；有界重连重新握手并刷新工具；仍支持 `/plugin reload ai` 处理配置变更） |
| knowledgebase SQLite + 向量 | 改为 state/filestore + 确定性分块/关键词 BM25/可选嵌入与 in-state 混合检索（默认关键词保持兼容；v1 JSON Import 幂等，需混合检索时 reindex 重新嵌入）；托管向量数据库/Web 爬取/文件上传 UI/多模态嵌入不在本范围 |
| 聊天内关闭 AI/会话策略 | 支持每会话策略 `/ai policy enable|disable|history|model|budget|rate|...`（权限 admin、持久化、审计、模型白名单）；默认关闭保持 opt-in；显式 disable 仅关闭会话记忆/历史，不影响其他 chat 与 `/ai stop` |

### 9.3 切换步骤

1. 导出 v1 知识库为 JSON（按 §7 形状），保存 v1 AI 配置到变更单。
2. 在 v2 配置 `provider: echo` + `kb.backend`（先保持 `kb.embedding.provider: none`
   验证关键词路径），启动并完成 §9.1 的离线检查。
3. 用管理员 `/ai kb import <json>` 或 `kb.Import` 导入知识库；执行 `/ai kb stats`、
   `/ai kb list`、`/ai kb query`、`/ai tools` 核对；如启用嵌入，执行 `/ai kb reindex`
   并按 §7 验证混合结果与回退。
4. 授予用户 `ai.use` 和工具权限；用测试账号跑一轮普通对话与一次工具调用。
5. 切换 `provider: openai` 或 `provider: anthropic`（以及需要的 `kb.embedding`、
   `fallback`/`retry`），重启/reload；观察错误日志、`ai.tool` 与 `ai.kb` 审计。
6. 观察期结束后再清理 v1 数据；观察期内 v1 只保留为回滚副本，不启动。回滚时把
   `kb.embedding.provider` 设回 `none`/`retrieval.mode: keyword` 并在需要时恢复旧配置
   副本 / 重新导入。

## 10. 故障排查

| 现象 | 排查 |
|---|---|
| `/ai` 无响应 | `provider` 是否为空（插件未启用）；`/ai status` 是否能看到状态 |
| “权限不足：需要 ai.use” | `/perm whoami`；管理员执行 `/perm grant <user> ai.use` |
| “AI 调用失败” | 检查 `base_url`/`api_key`/`api_version`/`model`、超时、provider 日志；错误中的 key/长提示词已脱敏；先用 echo 验证 |
| 多模态请求报 unsupported/too large | 确认 Provider 能力矩阵支持该分片类型与 tool result 非文本；检查 `multimodal` 大小/数量限制、MIME 允许列表与 `media_hash`/URL 是否可编码；不支持的 audio/structured 等会在请求前失败 |
| 429/5xx 后是否重试 | 仅瞬态错误按 `retry` 有界重试并尊重 `Retry-After`；非瞬态不重试，`fallback` 仅在 primary 瞬态耗尽后使用；流式已输出部分内容不重试 |
| 流式工具调用/推理 | OpenAI 需 `stream_tool_calls: true` 才发出工具参数增量（最终 `ToolCalls` 始终完整）；推理增量不展示到平台；Anthropic 截断流返回协议错误不会执行工具 |
| `/ai tools` 为空或工具缺失 | 配置 `mcp.servers`、启用 `kb_search`、通过 `plugin.Context.AITools` 注册插件工具，或给命令设置 `Definition.Tool`（显式 opt-in；默认不暴露任何命令）；检查 `tools.allowed` 白名单与 `allow_tools`/`deny_tools` 是否过滤；MCP 初始化/列表失败日志（已脱敏）；stdio 检查 `command`/`cwd`/`env_allowlist` 与子进程 stderr；插件工具随其插件 Setup/Reload 失败或停用自动移除 |
| MCP 工具未随服务器更新 | 服务器是否发送 `notifications/tools/list_changed`；Streamable HTTP 是否支持 `GET` SSE（返回 405 视为不支持，需重载或靠重连/下次刷新）；刷新失败日志会保留旧工具定义 |
| 工具总是被拒绝 | `/ai tools` 查看权限串，确认用户/角色拥有该串；`tools.permissions` 覆盖是否生效；命令工具需同时具备 `Definition.Permissions`（如 `command:weather` 或 `admin`）与工具权限；审批期间撤销权限/命令停用后点击批准也会被拒绝 |
| 工具审批无响应/总是被拒绝 | 启用 `builtin/interactions`（否则敏感工具按 fail closed 审计 `approval_unavailable`）；确认点击者与发起用户、会话一致且未超过 `tools.approval.ttl`；每个 token 仅可消费一次；`/ai stop`、插件停用或重启会取消/丢失进程内审批 handler；`tools.approval.fallback` 仅支持 `deny` |
| 工具超时/并发等待/崩溃 | 检查 `tools.timeout`（默认 30s，最大 5m）、单工具 `Timeout`、`tools.max_concurrency`（默认 4）；handler panic 会被隔离为工具错误并审计；忽略 ctx 永久阻塞的第三方 handler 会返回超时但无法强杀其 goroutine |
| 知识库查不到 | 文档是否写入（`/ai status` 的 `kb_documents`）；`kb.backend=file` 时目录权限 |
| `/ai kb stats` 显示 `index_state=missing/degraded/incompatible/corrupt` | 执行 `/ai kb reindex` 从文档重建；若为 `incompatible` 检查是否修改了嵌入模型/维度或分块版本；损坏记录不会阻断关键词查询 |
| 混合查询结果总是关键词（`Fallback=true`） | 查看 `last_fallback_reason`：`embedding_disabled`（provider=none 或离线禁用）、`embedding_unavailable`（端点/超时/密钥）、`embedding_dimension/provider/model`（索引与当前提供方不一致，需 reindex 或恢复配置）、`index_no_vectors`（此前 fallback 摄入，重新摄入或 reindex） |
| `/ai kb import` 报 unsupported/too large | 检查文件扩展名/显式 `format`（仅 text/markdown/json）与输入是否超过 512 KiB；JSON 必须是单文档对象或 v1 chunk 数组/包装对象 |
| 嵌入 API key 出现在日志/错误 | 确认使用最新版本（错误/审计/回复脱敏），并通过 `${ENV}` 注入；不要把 key 写进配置示例或群聊 |
| 没有流式 | 平台 `Capabilities().Stream` 未声明；`stream` 配置；最终消息仍应完整 |
| 历史缺失 | 当前会话未加入 `plugins.ai.history_chats`（默认不注入）或 `session.enabled=false` 且无 `/ai policy enable`；messagelog 未启用/保留窗口过期/读取错误；查看 `/ai status` 的 `stored_policy`/`session.enabled` 与 `/ai policy show` |
| `/ai policy` 被拒绝/模型覆盖无效 | 需要 `admin` 权限；模型覆盖必须位于 `session.allowed_models` 白名单；费用预算需要 `session.cost_per_1k_tokens > 0`；配置变更后需 reload/重启 |
| 会话预算不足/速率限制 | `/ai policy usage` 查看已用 token/费用与窗口计数；管理员 `/ai policy budget`/`rate` 调整或 `/ai policy reset-usage` 重置；预算预留失败不会超支 |
| 账号配额不足/拒绝 | `/ai quota show`（或 `/ai status`）查看来源/窗口/限额/已用与 pending；管理员 `/ai quota limits ...` 调整并 `/ai quota enable`，或 `/ai quota reset-usage`/`/ai quota reset-limits`/`/ai quota reset` 重置；确认 `session.cost_per_1k_tokens > 0` 支持费用配额 |
| 账号配额状态损坏/存储失败 | 请求 fail closed 并返回明确提示；检查 `/ai quota cleanup` 或 `/ai quota reset-usage`/`/ai quota reset`，审计 `Action=ai.quota` 与 `account_quota_*` 指标定位存储后端问题；不波及其他账号作用域 |
| MCP 资源工具未出现/提示词被拒绝 | 检查 `resources.allow/deny`、`allowed_schemes`、`allowed_templates`、`prompts.allow/deny`、`expose`（固定 URI 需通过 allow）、`tools.allowed`/`tools.permissions` 与 `ai.use`；`/ai mcp list` 查看过滤后的元数据；`/ai quota show` 排查账号工具调用配额 |
| MCP resources/prompts 刷新失败/内容过大 | 查看脱敏 WARN `mcp resources refresh failed`/`mcp prompts refresh failed`；确认服务器支持对应方法及通知；调整 `max_content_bytes`/`max_lines`/`max_arguments`；失败刷新保留旧缓存/旧定义，必要时 `/plugin reload ai` |
| 会话记录损坏/不兼容 | 单个 chat 被忽略并在下次写入自动重置（策略回退默认、预算 fail closed）；`/ai reset`、`/ai policy reset`/`reset-usage` 或 `/ai policy cleanup` 可清理，不会影响其他 chat |

## 11. 相关文件与测试

- framework：`ai/provider.go`、`ai/capability.go`、`ai/content.go`、`ai/sse.go`、
  `ai/openai.go`、`ai/openai_extras.go`、`ai/anthropic.go`、`ai/retry.go`、
  `ai/models.go`、`ai/tool.go`（含原子 `Replace`）、`ai/mcp.go`、
  `ai/mcp_http.go`（Streamable HTTP/旧版 SSE/通知监听）、`ai/mcp_stdio.go`
  （stdio 传输/环境白名单/进程清理）、`ai/mcp_resources.go`（resources/prompts 客户端
  原语、边界校验/渲染/脱敏，`#585`）、`ai/knowledge.go`、
  `ai/knowledge_chunk.go`、`ai/knowledge_index.go`、`ai/knowledge_scope.go`、`ai/embedding.go`、
  `ai/embedding_openai.go`、`ai/tokenize.go`
- 插件：`builtin/ai/config.go`、`builtin/ai/plugin.go`、`builtin/ai/chat.go`、
  `builtin/ai/session.go`、`builtin/ai/policy_budget.go`、`builtin/ai/account_quota.go`
  （账号级配额存储/算法，`#584`）、`builtin/ai/session_runtime.go`、
  `builtin/ai/session_turn.go`、`builtin/ai/session_commands.go`、`builtin/ai/mcp.go`、
  `builtin/ai/mcp_policy.go`、`builtin/ai/mcp_resources.go`（MCP 资源/提示词策略、
  只读工具与 prompt 命令，`#585`）、
  `builtin/ai/kb.go`、`builtin/ai/kb_scope.go`、`builtin/ai/redact.go`、`builtin/ai/tool_exec.go`、
  `builtin/ai/approval.go`（#435 工具提供者/命令工具/超时并发/审批与审计）；
  插件工具契约 `ai/plugin_tools.go`、生命周期接线 `plugin/ai_tools.go`、
  命令工具元数据 `command/tool.go`、引擎执行桥 `engine/command_tool.go`；示例
  `examples/plugins/aitools`；插件语义校验钩子
  `plugin.Descriptor.ValidateConfig`；框架插件遥测接口 `plugin/stats.go`
- 历史服务：`builtin/messagelog/history.go`
- 测试：`go test -count=1 -race ./ai ./builtin/ai ./builtin/messagelog ./plugin ./command ./engine ./builtin/interactions ./examples/plugins/aitools ./cmd/remilia ./internal/app`
  与 `go test -count=1 -race ./cmd/remilia -run 'TestCheckValidatesAI'`
  （会话测试覆盖 schema/保留/损坏隔离/预算限速并发原子性/命令原子/停止取消/
  state 后端 memory/file/sqlite/Redis(env-gated)/encrypted/重启与 reload 回滚/
  存储故障降级/擦除清理/fuzz/无 goroutine 泄漏；#584 覆盖 quota 配置校验/并发多
  chat 原子限额（token/cost/requests/tool_calls）/窗口滚动/取消与失败退款/重试/
  崩溃 pending 清理/损坏记录隔离与 reset/多后端 parity/命令审计与指标/重启保留；
  #585 覆盖 resources/prompts 分页/游标循环与页数/数量/大小/行数/畸形/超时/脱敏/
  list_changed/reconnect/stdio 契约/并发取消/策略过滤/只读资源工具权限与独立审计/
  prompt 参数校验与注入/失败保留旧缓存/Close 清理；#435 覆盖插件工具 Hub/命名冲突/生命周期
  回滚与卸载取消、命令 opt-in/schema/严格参数映射/双层权限矩阵/提权拒绝、超时/并发槽位/
  panic/移除安全错误、审批 token 单次/绑定/TTL/过期/重放/并发/取消/重启/存储故障/审计形状
  与显式 `REDIS_URL` 跳过；嵌入/OpenAI/Anthropic/重试/SSE/
  MCP 测试只使用 fake、`httptest` 与测试二进制 stdio 子进程，不访问外网；MCP
  契约覆盖 Streamable HTTP/旧版 SSE/stdio、协议版本、分页/游标限制、通知刷新、
  重连、超时/畸形分片与进程清理；Provider 契约矩阵覆盖 Echo/OpenAI/Anthropic 的
  chat/stream/tool deltas/多模态/取消/错误/headers；KB 后端覆盖 Memory/File/SQLite
  与重启持久化；#556 scope/KB ACL 覆盖 `ai/knowledge_scope_test.go`、
  `ai/knowledge_scope_fuzz_test.go`、`builtin/ai/kb_scope_test.go`、
  `cmd/remilia/ai_kb_scope_check_test.go`（作用域隔离/legacy/损坏隔离/并发/取消/
  存储故障/迁移幂等/多后端契约/Redis env-gated skip/`--check`）；基准 `go test -run '^$' -bench 'BenchmarkSession|BenchmarkBudget|BenchmarkKnowledge|BenchmarkOpenAIStreamingLargeResponse'
  -benchmem ./builtin/ai ./ai`；高风险不变量红/绿证据见 `docs/v2/mutation-validation.md`）