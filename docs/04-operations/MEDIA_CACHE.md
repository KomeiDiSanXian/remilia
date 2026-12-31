# 媒体缓存（#238 / 入站媒体下载 #433）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）

v2 的媒体缓存把入站/出站媒体按内容哈希（sha256）保存一份，跨平台转发、重试和
重复发送时复用同一份字节，不再反复下载已经过期或不稳定的平台 URL。入站媒体下载/
解密通过可选的 `transport.MediaDownloader` 统一接入内容缓存（#433）。
支持本地文件（默认）或共享 S3 兼容对象存储（#432）；后端选择、布局、GC 与多节点
运维见下文。

默认关闭：只有配置 `media.dir`（local）或 `media.backend: object` 才会启用，未配置时
所有媒体路径保持原有行为。缓存是**辅助能力**：读写失败不会改变平台发送结果，只会
退化成重新上传/下载。

## 1. 目录布局

```text
<media.dir>/
  index.json                 # 对象索引：hash/size/mime/name/atime/created/expires/source_key 摘要
  uploads.json               # (platform, account, hash) -> media_id/URL 上传缓存
  ab/cd/abcd...              # 对象字节，路径为 sha256 的前 2/2 位分片
  index.json.corrupt-<时间戳>   # 索引损坏时的隔离备份
  .tmp-* / .index-* / .uploads-*  # 原子写入临时文件；提交期间持有目录读锁，崩溃残留由 GC 清理
```

- 对象路径固定为 `<dir>/ab/cd/<64 位十六进制 sha256>`；相同字节只占一个条目。
- 对象路径拼接只接受规范的小写 64 位十六进制 sha256：公开读写入口仍接受
  `sha256:` 前缀/大写并归一化，内部 `objectPath`、索引键校验与 `InspectFileKeys`
  拒绝非规范 hash、前缀、空白与 `../` 等路径分隔符（无效索引键计入 `errors`
  并跳过，不读取缓存目录外文件，#907）。
- 索引与上传缓存都是 JSON，写入走“临时文件 + fsync + rename”，权限 `0600`；
  缓存目录权限 `0700`。同一 `media.dir` 上的 FileStore 与 UploadCache 通过目录级
  读写锁协调临时文件提交与 GC 孤儿扫描：提交期间持有目录读锁，GC 清理临时残留
  持有目录写锁，不会删除正在提交的 `.tmp-*`/`.index-*`/`.uploads-*`；目录锁仅在
  同一进程内生效，`media.dir` 应按单进程/单节点本地缓存使用（#907）。
- `index.json` 只在结构变更（`Put`/元数据刷新、`Delete`、`GC`、惰性过期清理、
  索引修复）与 `Close` 时同步原子落盘；`Get`/`Stat`/`Open` 命中仅在内存更新
  `accessed`/`hits`，不在读路径重写或 fsync 索引，也不因索引写失败而失败。
  进程崩溃可能丢失最近未落盘的访问时间/命中计数，但对象字节、TTL、MIME/Name、
  来源键等已持久化结构/元数据保持原有语义（对象后端访问 sidecar 同样是非关键元数据）。
- 索引损坏时不会阻止启动：旧文件改名隔离，然后扫描分片目录重建索引；重建后
  的 MIME 通过内容嗅探推断，文件名元数据可能丢失。
- 索引中指向缺失文件的条目会被丢弃；分片目录里没有索引的文件由 GC 当作孤儿
  删除。

## 2. 配置

```yaml
media:
  backend: local                # local（默认）| object
  dir: data/v2/media            # local 必填；object 时本地目录可留空并忽略
  max_bytes: 268435456          # 总字节上限；0 使用默认 256MiB
  max_entries: 10000            # 条目上限；0 使用默认 10000
  ttl: 168h                     # 对象保留时间；0 使用默认 7 天
  upload_ttl: 24h               # 上传结果缓存 TTL；0 使用默认 24h
  gc_interval: 1h               # 后台 GC 周期；0 使用默认 1h
  encrypt_key: ""               # 可选：历史单密钥 AES-GCM（RMEDIAC1 格式）
  # encryption:                 # 可选：多 key 轮换（#583；新写入使用 active_key_id 的 RMEDIAC2）
  #   active_key_id: "2026-12"
  #   keys:
  #     - {id: "2026-11", key: "${MEDIA_ENCRYPT_OLD_KEY}"}
  #     - {id: "2026-12", key: "${MEDIA_ENCRYPT_NEW_KEY}"}
  # backend: object 时的共享对象存储（#432）：
  object_store:
    endpoint: "https://s3.example.com" # 必须 https；仅回环或 allow_insecure_http 允许 http
    bucket: "remilia-media"
    region: "us-east-1"                # 默认 us-east-1
    prefix: "remilia-media"            # bucket 内前缀；默认 remilia-media/
    access_key: "${MEDIA_S3_ACCESS_KEY}" # 支持 ${ENV} 展开；或 access_key_file（互斥）
    secret_key: "${MEDIA_S3_SECRET_KEY}" # 支持 ${ENV} 展开；或 secret_key_file（互斥）
    # session_token: "${MEDIA_S3_SESSION_TOKEN}" # 可选；或 session_token_file
    virtual_host: false                # 默认 path-style
    allow_insecure_http: false         # 显式允许非回环 http；回环 http 默认允许
    timeout: 30s
    max_retries: 3
    retry_backoff: 200ms
    max_backoff: 5s
```

| 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `backend` | `local` | `local` 本地分片目录；`object` 共享 S3 兼容对象存储 |
| `dir` | 空 | local 根目录；不要指向 v1 的 `data/`；object 模式下忽略旧本地文件 |
| `max_bytes` | 256 MiB | 对象字节总量上限（明文大小） |
| `max_entries` | 10000 | 对象条数上限 |
| `ttl` | 168h | 从写入时间起算的保留时间 |
| `upload_ttl` | 24h | 平台上传结果（media_id/URL）缓存时间 |
| `gc_interval` | 1h | `cmd/remilia` 后台 GC ticker 周期 |
| `encrypt_key` | 空 | 仅作预发布缓存显式迁移输入：历史单密钥 AES-GCM（密钥支持 `hex:`/`base64:`/`raw:` 前缀，无前缀按 hex → base64 → 原文确定性解析，解码后 16/24/32 字节；`RMEDIAC1`，映射 key id `legacy`）；新部署使用 `media.encryption`，迁移完成（`remilia media rekey`）后移除（#679/#907） |
| `encryption.active_key_id` / `keys` | 空 | 多 key 轮换（#583）：每把 key 有唯一 `id` 与密钥材料（支持密钥引用）；新写入使用 active key 的 `RMEDIAC2` 头，旧 key 保留读取历史对象；与 `encrypt_key` 同时配置时 `encrypt_key` 继续解密历史 `RMEDIAC1` 对象 |
| `object_store.endpoint` | 必需 | S3-compatible HTTP API 端点；默认强制 HTTPS，仅回环或显式 `allow_insecure_http` 允许 HTTP |
| `object_store.bucket` / `region` / `prefix` | 必需 / `us-east-1` / `remilia-media/` | bucket、SigV4 region 与 key 前缀 |
| `object_store.access_key` / `secret_key` | 必需 | 支持 `${ENV}` 展开；或 `*_file` 引用本地文件（与直接值互斥）；`session_token` 可选 |
| `object_store.virtual_host` | `false` | 默认 path-style；`true` 使用 `bucket.host` 虚拟主机 |
| `object_store.allow_insecure_http` | `false` | 显式允许非回环 HTTP；生产应保持 `false` |
| `object_store.timeout` | `30s` | 单次对象存储请求超时 |
| `object_store.max_retries` | `3` | 5xx/429/网络错误重试次数；`0` 表示不重试 |
| `object_store.retry_backoff` / `max_backoff` | `200ms` / `5s` | 指数退避初始值与上限 |

`encrypt_key` 建议使用环境变量展开，例如 `encrypt_key: "${MEDIA_ENCRYPT_KEY}"`；
密钥不会写入日志、metrics 或缓存索引。开启加密后仍可读取历史明文对象；没有
密钥时读取加密对象返回 `ErrNoKey`，旧 key 已从 keyring 移除时读取旧对象返回
typed `ErrUnknownKey`（包含 key id 与执行 `remilia media rekey` 的提示），同 id
错误密钥或密文损坏返回 `ErrWrongKey`。`media.encryption.keys[].key` 支持与
`secrets` 相同的 `secret:` 引用及 `${ENV}` 展开，配置校验/`--check`/doctor 错误
均不包含密钥材料。

`media.encrypt_key` 与 `media.encryption.keys[].key` 的密钥材料统一经
`media.DecodeKey` 解析，格式与 `secret/envelope.DecodeKey`（#604）一致：支持
大小写不敏感的显式前缀 `hex:`、`base64:`、`raw:`；无前缀时按确定性顺序
**hex → base64（标准/Raw/URL）→ 长度 16/24/32 的原文** 解析（#907）。因此
32 位十六进制文本按 16 字节 hex 解析，32 位 base64 字母表文本按 24 字节 base64
解析；需要字面 32 字节原文必须写 `raw:`，需要把纯 hex 文本按 base64 解析必须写
`base64:`。非法格式/长度返回不含密钥文本的错误。

`--check` 只做静态字段与凭据文件校验，不访问 endpoint；`media.object_store` 的未知键
会像其他配置段一样被严格 YAML 拒绝。对象存储凭据/endpoint 不会进入日志、错误文本、
metrics 或 doctor 报告。

## 3. 容量与淘汰

- **对象去重**：`Put` 先计算 sha256；相同字节只保留一个条目，重复写入只刷新
  元数据/访问时间。对象后端下同一 hash 对应 `<prefix>records/ab/cd/<sha256>`
  单个记录对象，跨节点幂等。
- **写前淘汰**：`max_bytes` 或 `max_entries` 超限时，按最近访问时间（LRU）
  淘汰最旧条目，再写入新对象；local 读命中立即更新内存 `accessed` 供进程内 LRU
  淘汰使用（随下一次结构变更/GC/Close 落盘），local 后端淘汰本地文件（若配置了
  mirror 也删除镜像），object 后端删除共享记录对象并清理对应 access 索引。
  object 后端每次 `Put` 后按本节点投影触发检查，其他节点写入导致的全局超限由
  后台 GC 兜底淘汰。
- **单对象上限**：对象本身大于 `max_bytes` 时返回 `media.ErrTooLarge`。上传包装器
  仍允许直接上传这类对象，只是不进入内容缓存。
- **TTL**：对象从写入起算 `ttl`；过期后 `Get/Stat/Open` 立即按未命中处理，local 后端
  删除本地对象，object 后端用带 ETag 的条件删除清理记录（避免误删并发刷新）；
  GC 会补删过期条目。
- **GC**：`media.Cache.GC` 依次执行上传缓存过期清理、内容过期删除、容量淘汰与孤儿清理。
  `cmd/remilia` 在启动时立即执行一次，随后按 `gc_interval` 运行，进程退出时停止 ticker。
  local 后端清理分片目录中未索引对象/临时文件；临时文件提交与 GC 清理通过目录
  读写锁互斥，不会删除并发上传缓存/内容写入正在提交的 `.tmp-*`/`.index-*`/`.uploads-*`
  文件（#907）；object 后端清理孤儿 `access/`、
  `lookup/` 索引并返回有界计数（单次 `List` 上限 100000 个对象/页数有界）。
  并发 GC 与读取/写入/上传缓存刷新通过单对象原子提交 + `If-Match` 条件删除保证
  不删除已被并发刷新/引用的对象；失败 GC 不破坏已提交状态，可安全重跑。

容量上限只统计对象字节；local 的 `index.json`、`uploads.json` 和原子写入临时文件不
计入 `max_bytes`；object 的元数据头、access/lookup/upload 索引对象不占内容额度。

## 4. 上传缓存与跨平台转发

上传缓存默认键为 `(platform, account, sha256)`，值为平台 `media_id` 或 URL。
local 后端持久化在 `<media.dir>/uploads.json`；object 后端为共享对象
`<prefix>uploads/xx/<sha256(key)>.json`，多节点共享同一映射（last-write-wins，
TTL 到期由 GC/惰性读取清理，条件删除避免删除并发刷新）。

平台 `media_id` 还绑定内容之外的维度时（例如企业微信的上传类型
`image`/`voice`/`video`/`file` 与文件名），通过 `media.UploaderConfig.CacheMeta`
返回 `UploadCacheMeta{Scope, Kind, Name}`：缓存键追加 scope 摘要，条目保存
`kind`/`name` 元数据并在命中时校验；缺少元数据的旧缓存条目按未命中重新上传
（#594）。未设置 `CacheMeta` 的平台继续使用 `(platform, account, sha256)` 旧键，
行为与旧版兼容。

```go
uploader := cache.Uploader(adapter) // adapter 实现 transport.MediaUploader
id, err := uploader.Upload(ctx, "telegram", "bot-1", transport.Media{
    Hash: ref.Hash, // 跨平台转发：直接从缓存取字节
})
```

- 同一平台/账号发送同一张图片时，第二次命中上传缓存，不再调用适配器。
- 不同平台或账号各自缓存，互不复用平台媒体 ID。
- 转发时优先使用 `event.Segment.MediaHash` / `effect.Message.MediaHash`；
  `transport.Media.Hash` 让 `media.Uploader` 从 `Store` 读取字节，平台 URL 过期
  也不影响发送。
- **内容淘汰与上传缓存**：`media.Uploader.Upload` 在 hash 已知时先查上传缓存，
  再读取内容对象。因此内容对象被 `Delete`/GC/TTL/LRU 淘汰后，只要
  `(platform, account, sha256)` 的上传结果仍在 `upload_ttl` 内，发送会直接复用
  缓存的 `media_id`/URL，不要求内容还存在，也不会调用适配器或重新下载。
- 只有 URL、没有 hash 时，`media.Uploader` 先按 `SourceURL` 查索引；命中则直接
  复用，否则下载一次并写入缓存。
- 上传缓存 TTL 到期或未命中时才回退：内容仍在 `Store` 则重新上传并刷新缓存
  （失败不会写缓存）；内容已不在缓存但还有可用 URL 时下载并重建内容缓存；
  两者都缺失且没有 URL 时，仅凭 hash 的请求返回 `media.ErrNotFound`。
- 插件可以通过 `plugin.Context.Services[plugin.ServiceMedia]` 拿到 `*media.Cache`，
  用 `Store` 保存/读取字节，用 `Uploads` 或 `Cache.Uploader` 复用平台上传结果。
- `satori.Config.MediaCache` 与 `wechat.Config.MediaCache` 由
  `internal/app.BuildTransportWithMedia` 自动注入：Satori 的 `UploadMedia`、企业微信的
  `UploadMedia` 与长连接发送路径都会使用上传缓存；Satori 按
  `(platform, account, sha256)` 命中，企业微信额外按 `(kind, filename)` 隔离并校验
  元数据，相同图片 + 相同类型/文件名不会重复请求 `aibot_upload_media_init`，但相同
  字节以不同类型或文件名发送会重新上传并得到对应的 `media_id`。缓存为 nil 时
  行为与旧版完全一致。
- 其余直接编码媒体 URL/本地路径的适配器（OneBot、Telegram、Discord、QQ 官方）
  不经过 `transport.MediaUploader`，因此没有内建上传去重；这些路径在需要解析媒体时
  应优先使用 `event.Segment.MediaHash` / `effect.Message.MediaHash`，并由调用方用
  `media.Uploader` 包装上传（适配器内部的 `UploadMedia` 不会被自动替换）。

运行时在 `Emit` 前调用 `media.PrepareEffect`：媒体段的 `Extra["file_path"]`
会被写入缓存并补 `MediaHash`（保留 `file_path` 兼容旧适配器）；URL 已在缓存中
时补 hash。effect/outbox 只持久化 hash/URL/路径，**不会写入媒体字节**。

通用 URL 下载仍可使用 `media.Fetcher.Fetch(ctx, url, meta)`，或
`media.Resolver`（平台 `MediaResolver` + 下载缓存）。是否对某个适配器启用入站
缓存由调用方决定，默认入站行为不变。

> #628 起 `media.Fetcher`、`media.Resolver`、`media.Uploader` 的 URL 下载路径与
> `transport.HTTPMediaDownload` 统一委托同一加固实现（http/https、5 跳重定向上限、
> 拒绝 HTTPS→HTTP 降级、跨主机剥离敏感头、TLS≥1.2、Content-Length/截断/大小检查、
> typed error 与 URL/密钥脱敏），不再保留独立默认 HTTP 客户端。`(*media.Cache).DownloadInbound`
> 为同一 downloader 实例复用持久 `InboundDownloader`，保留跨调用并发去重语义。
> #907 起 `Fetcher.Fetch` 的 URL 解析错误不再包装携带完整原始 URL 的 `*url.Error`，
> 只返回固定脱敏分类（保留 `transport.ErrMediaInvalid`），查询串 token 与 userinfo
> 不会进入错误文本。

## 5. 入站媒体下载/解密（#433）

`transport/media.go` 定义可选接口：

```go
type MediaDownloader interface {
    DownloadInboundMedia(ctx context.Context, req transport.MediaDownloadRequest) (transport.MediaDownloadResult, error)
}
```

- 请求字段：`MediaID`（平台媒体 ID，如 Telegram `file_id`）、`URL`（事件携带的媒体地址）、
  `AESKey`（单条消息解密密钥，如企业微信 `aeskey`）、`Filename`/`MIME` 提示、
  `MaxBytes`/`Timeout` 上限与可选 `Headers`。调用方只能收紧上限，不能绕过适配器硬上限。
- 结果字段：`Hash`（解密后内容 sha256 小写 hex）、`MIME`、`Filename`、`Size`，以及
  有界缓冲的 `Data` 或可选流式 `Open`；`Reader(ctx)` 统一读取并在用完后关闭。
- 结果构造（#897）：`transport.NewOwnedMediaDownloadResult` 接受调用方转移所有权的
  字节，不复制 `data`（`nil` 规范化为非 nil 空切片，hash/MIME/size 与既有语义一致）；
  `transport.NewMediaDownloadResult` 保持防御性 `bytes.Clone` 不变。内置适配器均使用
  ownership 构造函数传递新分配/解密缓冲；`media.InboundDownloader` 在 `Open == nil` 且
  `Data != nil` 时直接复用 `result.Data`，不再经 `Reader`/`ReadAll` 复制第二份完整缓冲，
  同时保留 `Open` 优先、`Data == nil` 报错及 size/hash/大小上限校验。
- Typed error：`ErrNotSupported`（未声明能力/未实现路径）、`ErrMediaTooLarge`（超限）、
  `ErrMediaInvalid`（无效或过期媒体 ID/URL/4xx 拒绝）、`ErrMediaDecrypt`（解密失败）、
  `ErrMediaDownload`（网络、策略或截断响应）。错误文本不包含密钥、认证头、响应正文或原始 URL。
- 能力位：`Capabilities.MediaDownload` 为 true 表示适配器实现该接口；未声明的适配器调用
  `DownloadInboundMedia` 必须返回 typed `ErrNotSupported`，不能静默回退到普通 HTTP 下载。

### 5.1 各平台支持与限制

| 平台 | 模式 | MediaDownload | 实现与限制 |
| --- | --- | --- | --- |
| 企业微信 | ws / webhook | 是 | 入站 URL + `aeskey` AES-256-CBC 解密；空密钥按明文处理；硬上限 20 MiB、默认超时 120s；无效/过期 URL 返回 `ErrMediaInvalid`，坏密钥/坏密文返回 `ErrMediaDecrypt` |
| Telegram | polling / webhook | 是 | `MediaID`（`file_id`）先通过 `getFile` 解析文件 URL 再下载；硬上限 50 MiB、默认超时 60s；无 `MediaID` 时才使用请求 `URL`；bot token 在错误文本中脱敏，无效 `file_id` 返回 `ErrMediaInvalid` |
| Satori | ws / webhook | 是 | 通过 `GET /{version}/proxy/{url}` 代理路由下载（目标可来自请求 `URL`/`MediaID`）；Bearer token 由适配器配置决定，调用方不能覆盖 `Authorization`/`Cookie`；硬上限 30 MiB、默认超时 30s；错误脱敏 token |
| OneBot | reverse / forward / http_post | 是 | 事件 URL 直接按共享 HTTP 策略下载；仅有 `file`/`file_id` 时通过 API 解析（优先 `get_file`，按 MIME/文件名回退 `get_image`/`get_record`；支持 `base64` 返回，不读取服务端本地路径）；硬上限 50 MiB、默认超时 30s；API 鉴权/拒绝返回 `ErrMediaInvalid`、无活动连接返回 `ErrNotSupported`；access token 与响应正文不进入错误 |
| Milky | ws | 是 | `temp_url` 直接下载（不向 CDN 发送 access token）；`resource_id`/`MediaID` 经 `get_resource_temp_url` API 解析后再下载；硬上限 100 MiB、默认超时 60s；API 401/403 返回 `ErrMediaInvalid`，不支持 action 返回 `ErrNotSupported`；access token 与响应 message 不进入错误 |
| Discord | gateway / interactions | 是 | 使用事件附件/签名 CDN URL 直接下载（不向附件地址发送 bot token；忽略调用方 `Authorization`/`Cookie`）；硬上限 8 MiB、默认超时 30s；仅有媒体 ID 无 URL 返回 `ErrNotSupported`；错误脱敏 bot token/URL |
| QQ 官方 | webhook / ws | 是 | 附件 URL 下载携带 `Authorization: QQBot <access token>`（先取/复用 access token）；仅对可信官方/白名单主机发送 token（默认仅 QQ 官方 HTTPS 媒体域名，`qq.trusted_media_hosts` 可追加 host/host:port/`*.domain`；回环 HTTP 仅用于本地测试；见 #902），任意 `Segment.URL`（包括合并转发文本解析出的 URL）返回 `ErrMediaInvalid` 且不请求 token 端点；硬上限 200 MiB、默认超时 60s；token 或附件 401/403 返回 `ErrMediaInvalid`；仅有媒体 ID 无 URL 返回 `ErrNotSupported`；错误脱敏 token/AppSecret/URL |
| Terminal | stdin | 否 | 返回 typed `ErrNotSupported` |

共享 HTTP 下载策略（`transport.HTTPMediaDownload`）由适配器注入自身 `HTTPClient`/TLS 信任配置：
只允许 `http`/`https`；最多 5 次重定向；拒绝 HTTPS→HTTP 降级；跨主机重定向剥离
`Authorization`/`Proxy-Authorization`/`Cookie` 与调用方自定义头；默认客户端与自定义
`*http.Transport` 的 TLS 最低版本为 1.2（默认客户端校验证书）；按 `MaxBytes` 提前检查
`Content-Length` 并有界读取；超时/取消/截断/5xx 分类为 typed error；错误文本不记录 URL、
密钥或响应正文。

> #897 起 `HTTPMediaDownload` 对未设置 `Transport` 或使用 `http.DefaultTransport` 的客户端
> 复用包级一次性初始化的加固默认 Transport（TLS 最低 1.2，连接池跨下载复用），每次调用
> 仍复制 `*http.Client` 并叠加自己的 `CheckRedirect`/跨主机头剥离策略，不修改调用方客户端；
> 自定义 `*http.Transport` 仍逐次克隆以保证调用方配置不被修改且调用间隔离，不按任意
> Transport 指针做全局缓存。内置适配器使用 ownership 构造函数返回结果，入站缓存快路径
> 不再产生 `HTTPMediaDownload` 之后的第二份完整缓冲拷贝。

### 5.2 缓存集成与跨平台复用

适配器只负责下载/解密；需要落缓存时使用 `media.InboundDownloader`（或便捷入口
`media.DownloadInbound` / `(*media.Cache).DownloadInbound`）：

```go
inbound, err := media.NewInboundDownloader(cache.Store, adapter) // adapter 实现 transport.MediaDownloader
ref, err := inbound.Download(ctx, media.InboundRequest{
    Platform: ev.Platform,
    Account:  ev.Account,
    URL:      seg.URL, // 或 MediaID
    AESKey:   aesKey,  // 事件段 Extra["aeskey"]（如适用）
    MIME:     seg.MIME,
    Filename: seg.Name,
    // Hash: seg.MediaHash, // 已知内容引用时直接命中缓存/校验内容
})
// ref.Hash / ref.Size / ref.MIME / ref.Name 是稳定元数据；媒体字节通过 Store.Get/Open 读取。
```

- **缓存命中**：先按调用方已知的 `Hash` 查 `Store.Stat`，再按来源键查 `Store.LookupKey`。
  来源键是 `(platform, account, mediaID 或 URL, AESKey 指纹)` 的 sha256 摘要，索引中不保存
  明文媒体 ID、URL 或密钥；相同来源在进程重启后仍可命中，避免重复下载。
- **预期 Hash 校验**：来源键命中但返回 ref 的 `Hash` 与调用方提供的 `InboundRequest.Hash`
  （归一化后）不一致时，不能作为缓存命中返回，也不计入 `inbound_cache_hits_total`；该请求按
  未命中重新下载并由适配器/内容校验确认预期 Hash（仍不匹配则返回 typed `media.ErrHashMismatch`
  且不写入错误内容）。同一来源的并发请求共享一次下载：leader 的错误会传播给 follower；若
  leader 成功但结果不满足 follower 的预期 Hash，follower 返回 `media.ErrHashMismatch` 而不会
  拿到不匹配的 ref。无预期 Hash 或 Hash 匹配的缓存命中行为保持不变。
- **跨平台复用**：内容寻址缓存按 sha256 全局去重。跨平台/跨账号转发时优先传递内容引用
  （`event.Segment.MediaHash` / `effect.Message.MediaHash` / `transport.Media.Hash`），
  `InboundRequest.Hash` 命中缓存或 `media.Uploader` 会直接从 `Store` 取字节，不再触发下载；
  若只有不同平台的未知内容 URL/媒体 ID，则首次仍需各下载一次以确认内容哈希（已知限制）。
- **并发去重**：同一 `InboundDownloader` 实例内相同来源键的并发下载合并为一次适配器调用，
  其余调用等待结果；不同来源可并行下载。Store 的原子写入与 sha256 去重保证幂等。
- **完整性**：写入前重新计算 sha256 并校验适配器返回的 `Hash`/`Size`（不一致分别返回
  `media.ErrHashMismatch` / `media.ErrIncomplete`）；超限、截断、取消、适配器失败或
  `Store.Put` 失败都不会留下缓存条目或半成品。`Store.Put` 自身走临时文件 + fsync + rename，
  写失败不会污染索引。
- **不出现在持久化事件流**：成功结果只向调用方返回 `Ref` 元数据；媒体字节只进入内容缓存，
  不进入 event/effect/spool/outbox/WAL/state。入站包装器不会把原始 URL 写入索引 `source_url`；
  通用 `media.Fetcher` 仍按既有语义记录 `source_url`，但下载失败/拒绝时的错误文本会对 URL 与
  查询密钥脱敏（#628）。

## 6. 对象存储后端（#432）

`media.backend: object` 启用共享 S3-compatible 后端（`media.S3Backend` 实现
`media.Backend` 与扩展 `media.ObjectBackend` 的 `Put/Get/Delete/List/Stat/Health`）。
不依赖云厂商 SDK，只使用标准库 SigV4 + S3 HTTP API（path-style 默认，支持
`virtual_host`、`session_token`）。

### 6.1 Key 布局与内容寻址

```text
<prefix>/
  records/ab/cd/<sha256>        # 单对象记录：header(len+JSON元数据) + 原始/加密字节
  uploads/xx/<sha256(key)>.json # (platform,account,hash) -> media_id/URL 上传映射
  access/<sha256>.json          # 访问时间/命中计数（非关键 sidecar）
  lookup/url/<sha256(url)>.json # 来源 URL -> hash 索引
  lookup/source/<sha256(key)>.json # 入站来源键 -> hash 索引
```

- 元数据（MIME/Name/Created/Accessed/Expires/SourceURL/SourceKey）与内容字节在同一个
  S3 PUT 中原子提交；只有完整对象可见，**partial upload 不会成为可见条目**。
- 查找索引每个 key 保存一个 hash 指针，新的 `Put` 会覆盖为较新的 hash。共享 URL/来源键的
  旧元数据清理与 `Delete` 只做条件更新：仅当索引仍指向被删除/改写的 hash 时才处理；
  若仍有其他存活且匹配该 URL/来源键的对象，则按（`Created` 最新、其次 `Accessed` 最新、
  hash 字典序最小）确定性改指向替代项，否则使用 ETag `If-Match` 条件删除（412 重试）。
  因此删除或改写一个 hash 不会误删仍指向其他存活 hash 的共享索引；GC 清理孤儿索引时
  同样校验目标存活/匹配并重指向，仅在不存在匹配存活对象时删除；瞬时后端错误不当作孤儿。
  同一 hash 与并发 Put/Delete 交错后若目标重新存活，条件删除后会复核并恢复索引，避免
  留下悬空指针或误删存活索引（#572）。
- 本地文件后端读取时同样校验明文 sha256（`Open` 以流式哈希校验后返回文件句柄，
  `Get`/`Open` 解密后校验）：本地对象缺失时尝试从 `media.Config.ObjectStore` 镜像
  原子恢复；本地对象 hash 不匹配时隔离（删除）损坏本地文件并尝试从镜像恢复，
  无镜像或镜像确认缺失时返回 typed `ErrCorrupt` 并移除索引条目；密文认证失败
  （错误密钥/损坏密文）仍返回 typed `ErrNoKey`/`ErrUnknownKey`/`ErrWrongKey`，
  不自动隔离本地对象。读取路径**从不调用**对象后端 `Delete`：只有本地缺失且后端
  明确返回 `ErrNotFound` 才清理本地索引元数据；后端瞬时错误（超时/5xx/网络等）
  保留索引条目与镜像并返回包装错误，重试可直接从镜像恢复。配置镜像时，打开本地
  索引会保留本地文件缺失的条目以便恢复；纯本地缓存仍按原行为丢弃缺失文件条目。
- 读取时重新计算 sha256：缺失返回 typed `media.ErrNotFound`（miss），内容不匹配返回
  typed `media.ErrCorrupt` 并隔离删除该记录，之后访问按 miss 处理；损坏/截断 header
  同样归类为 `ErrCorrupt`。加密对象解密认证失败（密文损坏或 keyring 中同 id 密钥
  材料不一致）返回 `ErrCorrupt`（同时可识别 `ErrWrongKey`），但不会自动隔离删除
  共享对象，避免错误密钥误删仍有效的数据；密文头 key id 不在 keyring 时返回 typed
  `ErrUnknownKey`（含 key id 与保留旧 key / rekey 提示），同样不删除对象。
- 对象体积受 `max_bytes`（明文）限制；超限返回 `ErrTooLarge`。写入/读取/List 使用
  有界缓冲与单次响应上限，避免无界内存。
- 对象后端同样支持可选 `encrypt_key`（RMEDIAC1）与 `encryption` keyring（RMEDIAC2）；
  密文字节随记录对象存储，无密钥读取返回 `ErrNoKey`，移除旧 key 后返回
  `ErrUnknownKey`。日志/错误/metrics 不包含媒体字节或密钥材料。

### 6.2 多节点、GC 与迁移语义

- 内容缓存与上传缓存都在对象存储中共享：同一 hash 在所有节点映射到同一对象，
  节点 A 上传后的 `(platform, account, hash)` 映射可被节点 B 直接复用；重启后仍可回放。
- 并发 `Put` 相同 hash 幂等：单记录 PUT 覆盖为完整有效记录；不会产生重复条目。
- 后台 GC 与 `Put`/上传缓存刷新并发时，所有记录/上传删除携带 HEAD 得到的 ETag 并走
  `If-Match` 条件删除；对象被并发刷新导致 412 时跳过，不删除新对象。S3-compatible
  服务需支持条件 `If-Match` 删除（AWS S3 / MinIO 等）；不支持的服务会退化为普通
  删除语义，需在更严格维护窗口运行 GC。
- `media.backend` 切换不会自动迁移本地 `media.dir` 中的旧文件：从 local 切到 object
  后旧本地缓存不再读取，对象存储从空开始（warm-up；需要时可通过现有 `Store.Put`
  重新写入/由平台重新下载），切回 local 时原目录仍可继续使用。effect/outbox/spool/
  state 始终只保存 hash/URL/路径引用，不写媒体字节。
- 程序化 API 仍可给 `media.Config.ObjectStore` 注入 `media.Backend` 作为 local 镜像
  （兼容原有行为，含 `encrypt_key` 密文镜像；`media.S3Backend` 可直接充当该镜像）；
  配置文件的 `media.backend: object` 使用上述共享记录布局。`S3Backend` 作为镜像时
  同时接受 `RMEDIAC1`/`RMEDIAC2` 密文与 `RMEDIAP1` 转义明文（#906）：转义明文按
  剥离一层前缀后的内容校验 sha256，大小上限额外允许 8 字节转义开销；历史未转义的
  魔数前缀明文镜像保持按原样存取。

### 6.3 安全与错误模型

- 默认强制 HTTPS；只有回环地址（`localhost`/`127.0.0.0/8`/`::1`）或显式
  `allow_insecure_http: true` 允许 HTTP。endpoint 不允许内嵌 userinfo、query 或 fragment。
- 凭据通过 `${ENV}` 展开或 `*_file` 文件引用提供；`--check` 只校验字段与凭据文件可读，
  不发起网络请求；doctor 离线只校验配置，`--online` 才执行只读 `HEAD bucket` 连通性/
  凭据检查。
- Typed error：`ErrBackendUnavailable`（5xx/网络重试耗尽）、`ErrBackendAuth`（401/403）、
  `ErrBackendTimeout`（超时/deadline）、`ErrBackendProtocol`（畸形响应/拒绝重定向）、
  `ErrCorrupt`、`ErrTooLarge`、`ErrNotFound`。错误文本只包含操作/状态/分类，不包含
  endpoint、bucket 路径、access/secret key、签名、Authorization 或响应正文；HTTP 客户端
  不跟随重定向，防止凭据泄露或 HTTPS→HTTP 降级。
- 5xx/429/网络错误按指数退避重试（默认 3 次，200ms 起、5s 上限，支持注入 sleep 测试）；
  4xx（401/403/404/412 等）不重试。请求带 per-request timeout 并响应 context 取消。
- `S3Backend.Close`/`Cache.Close` 幂等，不启动后台 goroutine，不持有文件句柄；
  重复构造/关闭不泄漏 goroutine 或连接（Close 关闭空闲连接）。

### 6.4 迁移与运维建议

- 清理对象存储前缀前先停节点或确认没有其它节点引用同一前缀；不要手工编辑记录。
- 多节点部署使用共享 bucket + 唯一 `prefix`（例如环境/集群名），并保证所有节点
  `encrypt_key`/`media.encryption` keyring 一致（否则跨节点读取加密对象会返回
  `ErrNoKey`/`ErrUnknownKey`/`ErrWrongKey`）；凭据与密钥建议使用环境变量或只读 secret
  文件挂载，轮换按第 7.2 节先保留旧 key 再执行 `remilia media rekey`。
- 对象存储不可用时缓存读写退化为错误/未命中，平台发送/入站下载仍按原有回退路径执行
  （缓存是辅助能力）；`/healthz` 中 `media.healthy=false` 与 `/api/v1/media` 的
  `health=error` 仅表示缓存降级，不影响 `/readyz`。

## 7. 静态加密格式、密钥轮换与 rekey（#583）

### 7.1 加密格式与读取顺序

- **明文对象**：普通明文对象按原始字节保存与读取（兼容开启加密前的历史缓存）。
  若未启用加密时内容以 `RMEDIAC1`/`RMEDIAC2` 或明文转义前缀 `RMEDIAP1` 开头，
  写入时保存为 `RMEDIAP1|原始字节`（仅剥离一层，因此任意字节包括 `RMEDIAP1`
  本身都可无损往返），读取时先剥离转义前缀再校验 sha256，与密文格式无歧义；
  该转义对 local 文件与共享对象记录的内容字节一致生效（#906）。
- **历史 `RMEDIAC1`**：`encrypt_key` 单密钥写入的 `magic("RMEDIAC1")|nonce|ciphertext`（AES-GCM），
  继续可读；`encrypt_key` 映射为 key id `legacy`。配置 keyring 时可用 `encrypt_key` 保留旧
  legacy 密钥，或提供 id 为 `legacy` 的 keyring key 解密历史对象。
- **`RMEDIAC2`**：`magic("RMEDIAC2")|uint16 keyIDLen|keyID|nonce|ciphertext`，头部作为 AAD；
  新写入使用 `media.encryption.active_key_id` 对应密钥，读取按头部 key id 从 keyring 选择密钥。
- **历史魔数明文兼容（#906）**：修复前未加密写入且以 `RMEDIAC1`/`RMEDIAC2` 开头的
  明文对象仍可读：解码时若原始字节自身的 sha256 等于内容寻址 hash，则按历史明文
  返回（真实密文的原始字节 hash 不会等于明文 hash，不改变 `ErrNoKey` 等语义）；
  `remilia media rekey` 会将其按明文迁移为 active key 密文。`KeyReport`/doctor 仅
  读取对象头前缀，对此类极少数历史对象可能仍按魔数计入 legacy/keyed，完成 rekey
  后恢复一致。
- **格式/迁移影响**：未以保留前缀开头的历史明文、`RMEDIAC1` 与 `RMEDIAC2` 密文字节
  格式不变；新写入的魔数前缀明文使用新转义格式 `RMEDIAP1`。回退到不支持该转义的
  旧版本会把 `RMEDIAP1` 当作原始内容返回，因此升级/回滚须在同一版本线内进行或
  先迁移/清空受影响缓存（预发布数据不保证跨版本兼容）。
- **错误语义**：完全没有可用密钥配置时读取加密对象返回 `ErrNoKey`；key id 已从 keyring 移除
  返回 `ErrUnknownKey`（错误文本包含 key id、不含密钥材料，并提示保留旧 key 或运行 rekey）；
  同 key id 错误材料/密文损坏返回 `ErrWrongKey`（对象后端同时归类为 `ErrCorrupt` 且不隔离
  删除共享对象）；配置校验/`--check` 拒绝缺失/重复/非法 key id 与非法密钥长度。

### 7.2 配置与轮换步骤（运行手册）

1. 在 `media.encryption.keys` 同时保留旧 key `k1` 与新 key `k2`，设置 `active_key_id: k2`；
   若历史对象由 `media.encrypt_key` 写入，轮换期间保留 `media.encrypt_key`（或迁移完成前保留
   对应 legacy 密钥）。重启进程后旧对象仍可读、新写入自动使用 `k2`（配置变更需重启）。
2. 先 dry-run 查看计数（不写入任何对象）：
   ```bash
   remilia media rekey --config config.v2.yaml --dry-run --json --offline
   ```
3. 执行迁移（建议停写或使用 `--lease-protected`/`--account`；对象存储多节点需确保各节点已
   更新到含 `k1`+`k2` 的配置）：
   ```bash
   remilia media rekey --config config.v2.yaml --offline
   ```
   - local 后端：逐个对象读取并校验明文 hash → 以 active key 重新加密 → 临时文件 + fsync +
     rename 原子替换；索引、TTL、MIME/Name/Source 元数据与 `uploads.json` 保持不变。
   - object 后端：逐个记录读取 → 解密并校验 hash → 保留原记录 header/元数据/TTL 重新编码 →
     带 `If-Match` 条件 PUT（并发更新时重试，不覆盖新写入）；上传映射与 access/lookup 索引不变。
   - `DryRun` 报告 `migrated` 为“将迁移”数量；错误/取消后停止并保留已迁移对象，重跑只会处理
     剩余旧 key/明文对象（幂等）。旧 key 缺失或密钥错误时 typed error 返回且不改写对象。
   - 报告字段：`backend`、`active_key_id`、`scanned`、`migrated`、`already_active`、
     `legacy_migrated`、`plaintext_migrated`、`old_key_objects`、`failed`；所有错误输出经配置
     秘密脱敏，不含密钥材料。
4. 确认 dry-run/doctor 报告 `old_key_objects=0` 后，从 `media.encryption.keys` 移除旧 key（以及
   已不再需要的 `encrypt_key`）并重启；仅保留 active key 时旧 key 对象会返回 `ErrUnknownKey`。
5. 回滚/中断：迁移在单对象级别原子提交，失败或取消不会产生截断/半写对象；未迁移对象仍可用
   保留的旧 key 读取。对象存储多节点部署应在所有节点更新后执行 rekey，并验证
   `remilia doctor --online` 的 `old_key_objects=0`。

`media.encrypt_key` 仅作为预发布缓存显式迁移工具（#679）：仅配置它时继续写 `RMEDIAC1` 供 `remilia media rekey` 迁移；新部署应直接配置 `media.encryption`；配置 `media.encryption` 后新写入
使用 `RMEDIAC2`。覆盖 `--backend local|object` 可显式选择后端（需对应配置可用）；`--account`
用于 `--lease-protected` 模式选择持有租约的账号；内容缓存是节点级共享存储，账号仅用于租约保护。

### 7.3 doctor 与 metrics 可见性

- `remilia doctor`（以及 admin doctor）在配置了媒体加密时扫描 key 分布：local 离线扫描，
  object 后端离线标记 pending、`--online` 扫描；`media-backend` 检查 details 提供
  `active_key_id`/`key_ids`/`key_scanned`/`plaintext_objects`/`legacy_format_objects`/
  `old_key_objects`/`unknown_key_objects`。存在旧 key/未知 key 对象时检查失败并提示运行
  `remilia media rekey`；报告不包含密钥材料。local 离线扫描只打开规范 64 位小写
  hex 索引键对应对象；非规范/路径穿越键计入 `errors` 并跳过（#907）。
- `/metrics` 新增 `remilia_v2_media_old_key_objects`（gauge）：当前媒体缓存中非 active key
  加密对象数量（含历史 `RMEDIAC1`）；仅在配置媒体加密时上报。

## 8. 指标

admin `/metrics` 暴露（仅在启用媒体缓存时；所有指标 label 只有 `node`，避免按媒体 ID/URL
产生高基数）：

| 指标 | 类型 | 说明 |
| --- | --- | --- |
| `remilia_v2_media_cache_bytes` | gauge | 内容对象总字节（object 后端为记录对象明文字节） |
| `remilia_v2_media_cache_entries` | gauge | 内容对象条数 |
| `remilia_v2_media_cache_hits_total` | counter | 缓存读命中 |
| `remilia_v2_media_cache_misses_total` | counter | 缓存读未命中 |
| `remilia_v2_media_cache_evictions_total` | counter | LRU 淘汰条数 |
| `remilia_v2_media_backend_errors_total` | counter | 媒体后端操作错误数 |
| `remilia_v2_media_gc_runs_total` | counter | GC 运行次数 |
| `remilia_v2_media_gc_removed_total` | counter | GC 删除对象总数（含过期/超限/孤儿/过期上传映射） |
| `remilia_v2_media_gc_bytes_total` | counter | GC 回收的内容字节 |
| `remilia_v2_media_gc_expired_total` | counter | TTL 过期删除数 |
| `remilia_v2_media_gc_evicted_total` | counter | 容量超限淘汰数 |
| `remilia_v2_media_gc_orphans_total` | counter | 孤儿索引/文件清理数 |
| `remilia_v2_media_upload_hits_total` | counter | 上传缓存命中 |
| `remilia_v2_media_upload_misses_total` | counter | 上传缓存未命中 |
| `remilia_v2_media_upload_errors_total` | counter | 上传缓存读写错误 |
| `remilia_v2_media_inbound_downloads_total` | counter | 入站下载/解密调用总数（含缓存命中） |
| `remilia_v2_media_inbound_download_success_total` | counter | 入站下载/解密成功次数（含缓存命中） |
| `remilia_v2_media_inbound_download_failures_total` | counter | 入站下载/解密失败次数 |
| `remilia_v2_media_inbound_cache_hits_total` | counter | 未触发适配器下载的缓存命中次数 |
| `remilia_v2_media_inbound_download_bytes_total` | counter | 实际从适配器下载成功的字节数（缓存命中不计） |
| `remilia_v2_media_old_key_objects` | gauge | 非 active key 加密的媒体对象数（含历史 `RMEDIAC1`；仅配置媒体加密时暴露） |

admin 还提供：

- `GET /api/v1/media`（viewer）：返回 `enabled`、`backend`、`health`（`ok`/`error`/`disabled`）、
  `stats`（条目/字节/命中/未命中/错误/GC/上传/入站计数）与脱敏后的 `error`。
- `/healthz` 的 `media` 字段：启用媒体缓存时包含 `enabled`、`backend`、`healthy` 与脱敏
  `error`；对象后端健康探测有 2s 上限，失败不影响 `/healthz` 200（缓存辅助能力）。

## 9. 隐私与运维建议

- 缓存内容是原始媒体字节，可能包含用户图片/语音/文件。`media.dir` 应按敏感数据
  目录管理：限制权限、纳入磁盘配额与备份策略，必要时启用 `encrypt_key` 或
  `media.encryption` keyring；轮换使用 `remilia media rekey` 并用 doctor/metrics 确认
  `old_key_objects=0` 后再移除旧 key；对象存储 bucket/prefix 同样应启用访问控制、
  服务端加密与生命周期策略，凭据只赋予所需 Get/Put/Delete/List/HeadBucket 权限。
- 入站下载的 `AESKey`、平台 token、认证头不会写入缓存索引、日志或错误文本；来源键只保存
  摘要。错误与 metrics 不包含媒体 ID、URL、文件名或内容，排查时请结合调用方上下文。
- 对象存储 endpoint/凭据/签名不会写入日志、错误文本、metrics、doctor 报告或 `/api/v1/media`；
  endpoint 按敏感配置处理（错误中仅保留操作/状态码/错误分类）。
- 缓存不替代审计/消息日志；TTL 到期后无法再从缓存恢复内容。
- 多节点部署使用 `media.backend: object` 共享内容与上传缓存；local 后端的
  `media.dir` 是节点本地的，跨节点需要各自缓存或切换对象后端（`media.Config.ObjectStore`
  仍可作为 local 路径的程序化镜像）。
- 升级/回滚不会删除 `media.dir`；需要清空时先停进程再删除本地目录或对象前缀即可。
  不要手工编辑 `index.json`/`uploads.json` 或对象记录，损坏后交给自动重建/隔离/GC 逻辑处理。
- 媒体缓存不参与 WAL/outbox 的正确性；effect/outbox 只持久化 hash/URL/路径引用。
  清空内容缓存后，仍在 `upload_ttl` 内的平台上传结果仍可直接使用；上传缓存也
  过期/清空时，有可用 URL 会在下一次转发时重新下载，只有 hash 时会返回
  `media.ErrNotFound`，需要上游重新提供 URL 或字节以重建缓存。
- 对象后端为有界内存流：`Store.Get`/`Open` 在内存中校验 sha256，单对象受
  `max_bytes` 限制；不支持本地文件式随机访问。
