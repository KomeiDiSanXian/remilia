# transport/conformance

适配器一致性套件与能力矩阵数据源（#240）。

平台适配器用 `transport.CapabilityReporter` 声明能力，用 `transport.Codec` 编解码，
用 `transport/management.go` 与 `transport/media.go` 的可选接口提供平台 API。三者之间没有任何机制保证一致：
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
| `TestActionPrerequisitesRejectMissingFields` | 每个动作缺少必要输入（message_id / target / group / emoji / 空正文）时必须失败，不能编码出残缺请求 |
| `TestUnsupportedActionsReturnTypedError` | 未声明且不支持的动作、以及未知动作必须能用 `errors.Is(err, transport.ErrNotSupported)` 识别 |
| `TestUndeclaredActionsSnapshot` | “`Encode` 能完成但未声明能力位”的动作集合必须与 `knownUndeclared` 快照一致，防止声明继续漂移 |
| `TestCapabilityPaths` | 每个布尔能力位都必须有可执行路径；按钮/embed/ephemeral/markdown/ARK/forward/stream/media 按平台解码结构化字段校验（回调 ID、forward 节点、stream seq/final 等） |
| `TestCapabilityLimitBoundaries` | 文本/媒体上限声明自洽且合法，恰好达到 `MaxTextBytes` 的正文不会被拒绝或丢弃，媒体上限存在时可编码媒体 |
| `TestCapabilityCoverage` | 新增能力位不能绕过套件：没有检查就必须在 `Adapter.Unverified` 里说明；被动窗口/ack 期限必须显式登记 |
| `TestShardContract` | 未声明 `Shardable` 不得报告已分片；声明 `Shardable` 的适配器未连接时不得报告已完成分片；`Shard()` 返回值始终自洽 |
| `TestPassiveAndAckDeadlineContract` | 声明被动窗口的适配器无 ticket 时必须返回 `ErrReplyWindowExpired`（或明确走主动推送），有 ticket 时可编码；声明 `AckDeadline` 必须实现幂等的 `InteractionAcker` |
| `TestDecodeFixtures` | 每个模式至少一条真实 wire 样本，字段级校验 Schema/Validate、OccurredAt、NativeID、DedupKey、会话、发送者/角色、Mention 能力与每个段（text/URL/Extra） |
| `TestDecodeEncodeReplyRoundTrip` | 入站样本解出的 receipt 能作为被动回复凭据编码一次发送 |
| `TestQQPassiveReplyEncodeIsIdempotent592` | QQ 被动回复同一 Effect 重复编码复用 `msg_seq` 与完整 payload，不同 Effect 递增序号（#592） |
| `TestQQGroupMemberPaginationCursorAndBounds595` | QQ 群成员分页特殊字符游标转义原样往返，非相邻游标循环在有界请求内返回 typed error（#595） |
| `TestTypedUnsupportedManagement` | 平台明确不支持的管理调用必须能用 `errors.Is(err, transport.ErrNotSupported)` 识别 |
| `TestMediaDownloadConformance` | 声明 `MediaDownload` 的适配器必须实现 `transport.MediaDownloader` 并通过本地 mock `MediaFixtures` 的字节/hash/MIME/filename/size 校验；成功与失败样本（超限、超时、取消、鉴权拒绝、解密失败）分别断言 typed error 与错误脱敏；未声明能力的适配器调用必须返回 typed `ErrNotSupported`，不能静默回退 |
| `TestWeChatModeDependence` | WeChat ws/webhook 的媒体上传、流式、被动回复差异按模式分别验证；webhook `UploadMedia` 返回 typed `ErrNotSupported`；两种模式 MediaDownload 均可用 |
| `TestWeChatCombinedMediaTextRejectedSingleReply` | WeChat 两种模式的 `Passive.MaxReplies=1` 与单帧语义：媒体+文本/按钮组合在编码阶段返回 typed `ErrNotSupported` 且无命令；纯文本/文本+按钮/纯媒体仍编码为单帧 |
| `TestDiscordInteractionRoundTrip` | interactions 模式解码交互后能编码 followup，且 `Ephemeral` 进入载荷 |
| `TestMatrixRows` | 矩阵覆盖 8 个平台、全部模式（含 onebot/forward、onebot/http_post、telegram/webhook）、两次生成结果一致 |

Telegram、WeChat、Terminal 没有登记管理接口的 typed-unsupported：它们没有“平台明确不支持”的
管理接口调用（Terminal 没有管理接口；Telegram 的可选接口要么完整实现，要么失败原因是
平台业务错误；WeChat webhook 的 `UploadMedia` 现在返回 typed `ErrNotSupported`）。
入站媒体下载的 typed-unsupported 覆盖全部未声明 `MediaDownload` 的适配器，登记在
`TestMediaDownloadConformance`。

能力位与验证方式：

| 能力位 | 套件如何验证 |
|---|---|
| `MediaUpload` | `Encode` 发送图片段后按平台解码结构化字段/headers：onebot message[].data.file、telegram params.photo、discord params.content、milky data.resource_id、satori `<img>` 内容、qq media_url/image、wechat media_url 头；群聊与频道两种会话都要通过 |
| `MediaDownload` | 实现 `transport.MediaDownloader`，并在描述符 `MediaFixtures` 中登记本地 mock 成功样本与失败样本：wechat ws/webhook（URL+aeskey 解密/坏密钥 `ErrMediaDecrypt`）、telegram polling/webhook（getFile 下载）、satori ws/webhook（proxy 下载）、discord gateway/interactions（附件 URL）、onebot reverse/forward/http_post（事件 URL 与 http_post get_file 解析）、milky ws（temp_url 与 resource_id `get_resource_temp_url`）、qq webhook/ws（附件 URL + token 鉴权）；成功校验 hash/MIME/filename/size，失败校验 typed error 与敏感文本不出现在错误中；未声明能力的适配器调用必须返回 typed `ErrNotSupported` |
| `MultiMedia` | 一次编码两个媒体 URL，以及文本+URL+两个本地 `file_path` 混合场景：URL 必须全部进入 content，本地 `file_path` 必须全部保留在 `file_paths`；`TestMultiMediaCapabilityMatchesLocalFileEncoding543` 还校验能力位与本地多附件编码能力一致（声明为 false 但能保留全部本地文件同样失败） |
| `Buttons` / `Embeds` / `Ephemeral` | 按平台结构化校验：Discord message.buttons/embeds/ephemeral 与 followup 方法、Telegram inline_keyboard 的 callback_data/text、QQ keyboard button 的 id/render_data/action.data、Satori `<button id=...>` 标记、WeChat template_card.button_list 的 key/text |
| `Markdown` / `ARK` | QQ 解码校验 msg_type=2 与 markdown.content、msg_type=3 与 ark.template_id/kv |
| `Materials` | 实现 `transport.MaterialManager` |
| `ChannelReactions` | 频道消息的 `ActionReact` 能编码；普通群聊必须返回 `ErrNotSupported` |
| `Shardable` | `Shard()` 返回值自洽（`total >= 1`；报告分片时 `total >= 2`）；未连接不得报告 sharded |
| `Forward` | 声明即必须能编码；onebot 校验 send_*_forward_msg 的 node/content，milky 校验 forward 段 messages[].segments |
| `Stream` | 非 Final 与 Final 两个分片：msgtype=stream、同一 stream.id、finish 跟随 Final、seq/id 与 headers 一致、正文为快照 |
| `GroupFiles` / `GroupFolders` | 实现 `GroupFileManager` / `GroupFolderManager`（`GroupFolders` 还要求 `GroupFileMover`） |
| `GuildRoles` | 实现 `RoleManager` |
| `ProxyFetch` / `MetaAPI` / `InternalAPI` / `OCR` | 分别实现 `ProxyFetcher` / `MetaProvider` / `InternalCaller` / `OCRService` |
| `QuoteEnrich` | 依赖平台 `get_msg` 回查，只能在 `Unverified` 中说明后跳过（默认配置下为 false） |
| `Actions.CapTyping` | 没有对应的 `effect.Action`，由 `transport.TypingNotifier` 承担；声明即要求实现该接口 |
| `Passive` / `AckDeadline` | 套件校验无 ticket / 有 ticket 契约与 `InteractionAcker` 幂等；平台侧过期时间仍必须在 `Unverified` 里说明，并由适配器测试用注入时钟验证 |

## 新增适配器清单

新增平台或新增接入模式时，按顺序完成：

1. **登记描述符**：在 `conformance.go` 的 `Adapters()` 加一行 `Adapter`。
   - 每个能力声明不同的模式各占一行（例如 Discord gateway/interactions、WeChat ws/webhook）。
   - `New` 只做构造：不监听端口、不拨号、不读环境变量；不可达端点写 `127.0.0.1:1`。
   - 能力依赖 mock 端点的模式用 `Env.URL` 注入地址，`Matrix()` 会以零值调用。
2. **补入站样本**：每个模式至少一条 `Fixture`，payload 用真实 wire 形状，
   字段级断言 `OccurredAt`/`NativeID`/`DedupKey`、`Kind`、`ChatID`/`IsGroup`/`ParentID`、
   `Sender`/角色、`Caps`（MentionAware/DirectedAtBot/Mentions）与每个消息段
   （类型、文本、URL、Extra 键值）。
3. **补能力路径**：声明的每个布尔能力位都必须在 `capabilityChecks` 里有检查；
   `TestCapabilityCoverage` 会拦住漏掉的能力位。声明 `MediaDownload` 时还必须在描述符登记
   `MediaFixtures` 本地样本；未声明能力时 `DownloadInboundMedia` 必须返回 typed `ErrNotSupported`。
4. **补 typed unsupported**：平台明确不支持的 `GroupManager`/`AutoModerator`/
   `GroupInfoProvider`/`RoleManager`/`MaterialManager` 等调用，登记到
   `TestTypedUnsupportedManagement`；需要 404/501 的用 `httptest` mock。入站媒体下载的
   typed unsupported 由 `TestMediaDownloadConformance` 统一覆盖。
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
| Discord | gateway / interactions | 只有 gateway 声明 `Shardable`；两种模式都能收交互事件，`Buttons`/`Ephemeral` 一致；`ActionSend` 支持文本+URL+多个本地附件混合，本地文件作为同一条 multipart 消息的附件按顺序全部发送（单条最多 10 个，超限返回 typed `ErrNotSupported`，缺失/空路径在发请求前失败）；两种模式都支持 `MediaDownload`（附件 URL 直接下载，不向第三方发送 bot token） |
| WeChat | ws / webhook | 只有 ws 声明 `MediaUpload`/`Stream`；webhook 必须带入站回调的 `response_url` 才能发送，媒体上传不支持且 `UploadMedia` 返回 typed `ErrNotSupported`；两种模式都声明 `MediaDownload`（入站 URL + aeskey 解密）；被动回复每 ticket 至多一帧，媒体与文本/按钮组合在发送前返回 typed `ErrNotSupported`（#542） |
| QQ | webhook / ws | 能力声明相同，差别只在入站传输；`CapReact` 仅频道消息有效（`ChannelReactions`）；两种模式都支持 `MediaDownload`（附件 URL + `QQBot` access token 鉴权，错误脱敏 token/app secret）；仅给 `MediaID` 无 URL 时返回 typed `ErrNotSupported` |
| Satori | ws / webhook | 能力声明相同；ws 靠 `CommitCursor` 提交 SN；两种模式都通过 proxy 路由实现 `MediaDownload` |
| OneBot | reverse / forward / http_post | 三种模式各占一行；能力声明相同，`QuoteEnrich` 跟随 `enrich_quote` 配置；三种模式都支持 `MediaDownload`（事件 URL 直接下载；无 URL 时经 `get_file` / 按类型 `get_image`/`get_record` 解析，支持 base64；无活动连接时返回 typed `ErrNotSupported`） |
| Milky | ws | 固定 WS 事件 + HTTP API；支持 `MediaDownload`（temp_url 直接下载；resource_id 经 `get_resource_temp_url` 解析，错误脱敏 token） |
| Telegram | polling / webhook | 两种模式各占一行；能力声明相同，`Mute`/`Kick` 仍为保守未声明；两种模式都支持 getFile 下载（`MediaDownload`） |

## 已知保守声明

- **Telegram**：`Encode` 实现 `mute`/`kick`（`restrictChatMember`/`banChatMember`），
  但 `Capabilities().Actions` 没有声明 `CapMute`/`CapKick`。这属于保守声明：
  命令门控会拒绝这两个动作，但平台其实能完成。快照登记在 `knownUndeclared`。
- 各适配器 `Encode` 的不支持动作分支已统一返回 `transport.ErrNotSupported`，
  由 `TestUnsupportedActionsReturnTypedError` 锁定。
