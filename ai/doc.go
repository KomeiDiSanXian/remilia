// Package ai 提供 v2 的 AI 基础设施原语（#188）。
//
// 该包只放框架级、与账号/插件无关的能力，不读取配置、不注册命令、不持有
// 账号状态，也不发起任何隐式网络请求：
//
//   - [Provider]：Chat/Stream 抽象与 [ProviderCapabilities] 能力矩阵；
//     [EchoProvider] 完全离线，[OpenAIProvider] 与 [AnthropicProvider] 只在被显式
//     调用时访问配置的兼容端点；多模态 [ContentPart]、SSE 解码、[RetryPolicy]/
//     [ResilientProvider] 重试/fallback 与 typed unsupported 错误；
//   - [ModelLister]/[TextEmbedder]：可选模型列表与 Provider 内嵌嵌入能力；
//   - [Tool] / [Registry]：工具发现、权限检查与执行；执行前必须通过
//     [Authorizer]，拒绝的工具不会运行；
//   - [MCPClient]：JSON-RPC 2.0 over Streamable HTTP、旧版 HTTP+SSE 与 stdio
//     的 MCP 客户端，负责 initialize / 分页 tools/list / tools/call、通知
//     （tools/list_changed）、有界重连与清理，并把远程工具暴露为带
//     [ToolPermission]（ai.tool.<server>.<name>，特殊字符可逆转义）权限的 [Tool]；
//   - [KnowledgeBase]：基于 state.Store 的文档存储、确定性分块、
//     关键词/混合检索（BM25 近似 + 可选嵌入向量）；默认无嵌入保持兼容，
//     向量不可用时自动回退关键词；
//   - [EmbeddingProvider] 与 [VectorIndex]：嵌入提供方（禁用/确定性 fake/
//     OpenAI 兼容）与 in-state 版本化向量索引后端接口（#438）。
//
// 账号级配置、命令、消息历史上下文和审计由分发版插件 builtin/ai 组装。
// 该分层保证框架 API 可独立测试，且永远只依赖注入的 state.Store/HTTP 客户端。
package ai
