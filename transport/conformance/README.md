# transport/conformance

适配器一致性套件与能力矩阵数据源（#240）。

平台适配器用 `transport.CapabilityReporter` 声明能力，用 `transport.Codec` 编解码，
用 `transport/management.go` 的可选接口提供平台 API。三者之间没有任何机制保证一致：
声明了 `CapDelete` 却没有 `delete` 编码路径、声明了 `GroupFiles` 却没实现
`GroupFileManager`、或者平台不支持时返回了无法用 `errors.Is` 识别的错误，都只会在
线上以“命令发出去了但平台拒绝/丢弃”的形式暴露。

本包把“声明 ⇒ 有可执行路径”变成可执行的断言，并从同一份描述符生成
[docs/notes/44-capability-matrix.md](../../docs/notes/44-capability-matrix.md)，
让 8 个平台、约 20 个能力位的表格不再靠手工维护。

## 本地运行

```bash
go test -count=1 -race ./transport/conformance/...   # 一致性套件
go run ./cmd/transport-matrix                        # 重新生成 docs/notes/44-capability-matrix.md
go run ./cmd/transport-matrix -check                 # 只校验文件是否最新（CI 同款）
go run ./cmd/transport-matrix -out -                 # 输出到 stdout

make conformance                                     # 套件
make matrix                                          # 重新生成矩阵
```

套件完全离线：`127.0.0.1:1` 之类的地址在 `New()` 阶段不会拨号；需要真实 HTTP/WS
交互的路径由 `httptest` + `gorilla/websocket` 起的本地 mock 提供。测试必须快、
确定、可 `-race`，不得访问任何真实平台 API。

## 套件断言

| 测试 | 锁定什么 |
|---|---|
| `TestDeclaredActionsHaveWorkingPath` | `Capabilities().Actions` 里置位的动作必须能被 `Encode` 完成；声明的动作不得返回 `ErrNotSupported` |
| `TestUndeclaredActionsSnapshot` | “`Encode` 能完成但未声明能力位”的动作集合必须与 `knownUndeclared` 快照一致，防止声明继续漂移 |
| `TestCapabilityPaths` | 每个布尔能力位都必须有可执行路径（编码结果里出现平台字段，或实现了对应可选接口） |
| `TestCapabilityCoverage` | 新增能力位不能绕过套件：没有检查就必须在 `Adapter.Unverified` 里说明；被动窗口/ack 期限必须显式登记 |
| `TestDecodeFixtures` | 每个模式至少一条真实 wire 样本，解码后的事件类型/会话/发送者/消息段符合预期 |
| `TestDecodeEncodeReplyRoundTrip` | 入站样本解出的 receipt 能作为被动回复凭据编码一次发送 |
| `TestTypedUnsupportedManagement` | 平台明确不支持的管理调用必须能用 `errors.Is(err, transport.ErrNotSupported)` 识别 |
| `TestWeChatModeDependence` | WeChat ws/webhook 的媒体上传、流式、被动回复差异按模式分别验证 |
| `TestDiscordInteractionRoundTrip` | interactions 模式解码交互后能编码 followup，且 `Ephemeral` 进入载荷 |
| `TestMatrixRows` | 矩阵覆盖 8 个平台、每个模式一行、两次生成结果一致 |

Telegram、WeChat、Terminal 没有登记 typed-unsupported：它们没有“平台明确不支持”的
管理接口调用（Terminal 没有可选接口；Telegram 的可选接口要么完整实现，要么失败原因是
平台业务错误；WeChat 的 `UploadMedia` 在 webhook 模式返回普通错误，见“已知缺口”）。

能力位与验证方式：

| 能力位 | 套件如何验证 |
|---|---|
| `MediaUpload` | `Encode` 发送图片段，编码结果（payload 或 headers）必须出现媒体 URL；`MediaUploader` 是可选的预上传接口，不强制实现 |
| `MultiMedia` | 一次编码两个媒体 URL，两个都要出现在编码结果里 |
| `Buttons` / `Embeds` / `Ephemeral` | 按钮标签、Embed 标题、`"ephemeral":true` 必须出现在编码结果里 |
| `Markdown` / `ARK` | Markdown 正文 / ARK 字段必须出现在编码结果里 |
| `Materials` | 实现 `transport.MaterialManager` |
| `ChannelReactions` | 频道消息的 `ActionReact` 能编码；普通群聊必须返回 `ErrNotSupported` |
| `Shardable` | `Shard()` 返回值自洽（`total >= 1`；报告分片时 `total >= 2`）；是否已连上 gateway 由平台决定 |
| `Forward` | 实现 `transport.ForwardResolver`，或合并转发正文出现在编码结果里 |
| `Stream` | 流式分片编码结果带 stream 标记与正文 |
| `GroupFiles` / `GroupFolders` | 实现 `GroupFileManager` / `GroupFolderManager`（`GroupFolders` 还要求 `GroupFileMover`） |
| `GuildRoles` | 实现 `RoleManager` |
| `ProxyFetch` / `MetaAPI` / `InternalAPI` / `OCR` | 分别实现 `ProxyFetcher` / `MetaProvider` / `InternalCaller` / `OCRService` |
| `QuoteEnrich` | 依赖平台 `get_msg` 回查，只能在 `Unverified` 中说明后跳过（默认配置下为 false） |
| `Actions.CapTyping` | 没有对应的 `effect.Action`，由 `transport.TypingNotifier` 承担；声明即要求实现该接口 |
| `Passive` / `AckDeadline` | 数值声明，mock 只能验证 ticket 存在；必须在 `Unverified` 里说明平台侧语义 |

## 新增适配器清单

新增平台或新增接入模式时，按顺序完成：

1. **登记描述符**：在 `conformance.go` 的 `Adapters()` 加一行 `Adapter`。
   - 每个能力声明不同的模式各占一行（例如 Discord gateway/interactions、WeChat ws/webhook）。
   - `New` 只做构造：不监听端口、不拨号、不读环境变量；不可达端点写 `127.0.0.1:1`。
   - 能力依赖 mock 端点的模式用 `Env.URL` 注入地址，`Matrix()` 会以零值调用。
2. **补入站样本**：每个模式至少一条 `Fixture`，payload 用真实 wire 形状，
   断言 `Kind`、`ChatID`/`IsGroup`/`ParentID`、`Sender`、段数与首段类型。
3. **补能力路径**：声明的每个布尔能力位都必须在 `capabilityChecks` 里有检查；
   `TestCapabilityCoverage` 会拦住漏掉的能力位。
4. **补 typed unsupported**：平台明确不支持的 `GroupManager`/`AutoModerator`/
   `GroupInfoProvider`/`RoleManager`/`MaterialManager` 等调用，登记到
   `TestTypedUnsupportedManagement`；需要 404/501 的用 `httptest` mock。
5. **处理未声明动作**：`Encode` 实现了但 `Capabilities()` 不声明时，登记到
   `knownUndeclared` 并在 `Adapter.Note` 写明原因；能声明就直接声明。
6. **记录无法验证的声明**：只能在 `Unverified` 里登记两种情况：
   结果依赖真实服务端（如被动回复窗口时长），或依赖适配器配置（如 `enrich_quote`）。
   **声明与 `Encode` 直接矛盾不是 unverified，必须让套件失败。**
7. **重新生成矩阵**：`go run ./cmd/transport-matrix`，与代码一起提交；
   CI 会跑 `-check` 并 `git diff --exit-code`。
8. **同步 wire 形状**：平台字段/路由/签名变化时，fixture 与 mock 必须一起更新。
   只改适配器不改 fixture 会让套件失败，这是刻意的：新 wire 形状必须留下可回归的样本。

模板：

```go
func myPlatformAdapter() Adapter {
	return Adapter{
		Name: "myplatform",
		Mode: "ws",
		Note: "能力随模式变化的说明，或配置相关项。",
		New: func(env Env) (Handle, error) {
			endpoint := env.URL
			if endpoint == "" {
				endpoint = "ws://127.0.0.1:1/" // Matrix() 不拨号
			}
			a, err := myplatform.New(myplatform.Config{
				Account:  account("myplatform"),
				Endpoint: endpoint,
			})
			if err != nil {
				return nil, err
			}
			return a, nil
		},
		Decode: []Fixture{myPlatformMessageFixture},
		Unverified: []Unverified{
			{"passive_window", "平台文档定义的窗口，mock 无法验证过期"},
		},
	}
}
```

## 模式差异

| 平台 | 模式 | 差异 |
|---|---|---|
| Discord | gateway / interactions | 只有 gateway 声明 `Shardable`；两种模式都能收交互事件，`Buttons`/`Ephemeral` 一致 |
| WeChat | ws / webhook | 只有 ws 声明 `MediaUpload`/`Stream`；webhook 必须带入站回调的 `response_url` 才能发送，媒体不支持 |
| QQ | webhook / ws | 能力声明相同，差别只在入站传输；`CapReact` 仅频道消息有效（`ChannelReactions`） |
| Satori | ws / webhook | 能力声明相同；ws 靠 `CommitCursor` 提交 SN |
| OneBot | reverse / forward / http_post | 能力声明相同，矩阵用 reverse 代表；`QuoteEnrich` 跟随 `enrich_quote` 配置 |

## 已知缺口（套件暂不强制，已报告）

- **Telegram**：`Encode` 实现 `mute`/`kick`（`restrictChatMember`/`banChatMember`），
  但 `Capabilities().Actions` 没有声明 `CapMute`/`CapKick`。这属于保守声明：
  命令门控会拒绝这两个动作，但平台其实能完成。快照登记在 `knownUndeclared`。
- **WeChat webhook**：实现了 `MediaUploader`，但 `UploadMedia` 在非 ws 模式返回普通
  `error`（"media upload requires ws mode"），不是 `transport.ErrNotSupported`。
- **各适配器 `Encode` 的“不支持动作”分支**大多返回普通 `error`（如
  `"onebot: unsupported action edit"`），而不是 `transport.ErrNotSupported`。
  套件只在“已声明能力位”方向强制错误语义，避免把这类历史行为一次性判死；
  若要统一，应在全部适配器上一起改，并同步 `TestUndeclaredActionsSnapshot`。
