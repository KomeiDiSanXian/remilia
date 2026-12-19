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
  .tmp-* / .index-* / .uploads-*  # 原子写入残留；GC 会清理
```

- 对象路径固定为 `<dir>/ab/cd/<64 位十六进制 sha256>`；相同字节只占一个条目。
- 索引与上传缓存都是 JSON，写入走“临时文件 + fsync + rename”，权限 `0600`；
  缓存目录权限 `0700`。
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
  encrypt_key: ""               # 可选：base64/hex，解码后 16/24/32 字节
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
| `encrypt_key` | 空 | AES-GCM 密钥；为空时明文保存 |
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
密钥时读取加密对象会返回错误，而不是输出密文。

`--check` 只做静态字段与凭据文件校验，不访问 endpoint；`media.object_store` 的未知键
会像其他配置段一样被严格 YAML 拒绝。对象存储凭据/endpoint 不会进入日志、错误文本、
metrics 或 doctor 报告。

## 3. 容量与淘汰

- **对象去重**：`Put` 先计算 sha256；相同字节只保留一个条目，重复写入只刷新
  元数据/访问时间。对象后端下同一 hash 对应 `<prefix>records/ab/cd/<sha256>`
  单个记录对象，跨节点幂等。
- **写前淘汰**：`max_bytes` 或 `max_entries` 超限时，按最近访问时间（LRU）
  淘汰最旧条目，再写入新对象；local 后端淘汰本地文件（若配置了 mirror 也删除镜像），
  object 后端删除共享记录对象并清理对应 access 索引。object 后端每次 `Put` 后按
  本节点投影触发检查，其他节点写入导致的全局超限由后台 GC 兜底淘汰。
- **单对象上限**：对象本身大于 `max_bytes` 时返回 `media.ErrTooLarge`。上传包装器
  仍允许直接上传这类对象，只是不进入内容缓存。
- **TTL**：对象从写入起算 `ttl`；过期后 `Get/Stat/Open` 立即按未命中处理，local 后端
  删除本地对象，object 后端用带 ETag 的条件删除清理记录（避免误删并发刷新）；
  GC 会补删过期条目。
- **GC**：`media.Cache.GC` 依次执行上传缓存过期清理、内容过期删除、容量淘汰与孤儿清理。
  `cmd/remilia` 在启动时立即执行一次，随后按 `gc_interval` 运行，进程退出时停止 ticker。
  local 后端清理分片目录中未索引对象/临时文件；object 后端清理孤儿 `access/`、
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
| OneBot | reverse / forward / http_post | 否 | 返回 typed `ErrNotSupported`；事件段里的 URL 需调用方显式用 `media.Fetcher` 下载 |
| Milky | ws | 否 | 返回 typed `ErrNotSupported` |
| Discord | gateway / interactions | 否 | 返回 typed `ErrNotSupported`；附件 CDN URL 需调用方显式下载 |
| QQ 官方 | webhook / ws | 否 | 返回 typed `ErrNotSupported` |
| Terminal | stdin | 否 | 返回 typed `ErrNotSupported` |

共享 HTTP 下载策略（`transport.HTTPMediaDownload`）由适配器注入自身 `HTTPClient`/TLS 信任配置：
只允许 `http`/`https`；最多 5 次重定向；拒绝 HTTPS→HTTP 降级；跨主机重定向剥离
`Authorization`/`Proxy-Authorization`/`Cookie` 与调用方自定义头；默认客户端与自定义
`*http.Transport` 的 TLS 最低版本为 1.2（默认客户端校验证书）；按 `MaxBytes` 提前检查
`Content-Length` 并有界读取；超时/取消/截断/5xx 分类为 typed error；错误文本不记录 URL、
密钥或响应正文。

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
- 读取时重新计算 sha256：缺失返回 typed `media.ErrNotFound`（miss），内容不匹配返回
  typed `media.ErrCorrupt` 并隔离删除该记录，之后访问按 miss 处理；损坏/截断 header
  同样归类为 `ErrCorrupt`。加密对象解密认证失败（密文损坏或节点 `encrypt_key`
  不一致）同样返回 typed `ErrCorrupt`，但不会自动隔离删除共享对象，避免错误密钥
  误删仍有效的数据；需先核对各节点密钥与对象存储完整性。
- 对象体积受 `max_bytes`（明文）限制；超限返回 `ErrTooLarge`。写入/读取/List 使用
  有界缓冲与单次响应上限，避免无界内存。
- 对象后端同样支持可选 `encrypt_key` AES-GCM；密文字节随记录对象存储，无密钥读取
  返回 `ErrNoKey`。日志/错误/metrics 不包含媒体字节。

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
  配置文件的 `media.backend: object` 使用上述共享记录布局。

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
  `encrypt_key` 一致（否则跨节点读取加密对象会返回 `ErrNoKey`）；凭据建议使用环境变量或
  只读 secret 文件挂载，轮换时滚动更新。
- 对象存储不可用时缓存读写退化为错误/未命中，平台发送/入站下载仍按原有回退路径执行
  （缓存是辅助能力）；`/healthz` 中 `media.healthy=false` 与 `/api/v1/media` 的
  `health=error` 仅表示缓存降级，不影响 `/readyz`。

## 7. 指标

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

admin 还提供：

- `GET /api/v1/media`（viewer）：返回 `enabled`、`backend`、`health`（`ok`/`error`/`disabled`）、
  `stats`（条目/字节/命中/未命中/错误/GC/上传/入站计数）与脱敏后的 `error`。
- `/healthz` 的 `media` 字段：启用媒体缓存时包含 `enabled`、`backend`、`healthy` 与脱敏
  `error`；对象后端健康探测有 2s 上限，失败不影响 `/healthz` 200（缓存辅助能力）。

## 8. 隐私与运维建议

- 缓存内容是原始媒体字节，可能包含用户图片/语音/文件。`media.dir` 应按敏感数据
  目录管理：限制权限、纳入磁盘配额与备份策略，必要时启用 `encrypt_key`；对象存储
  bucket/prefix 同样应启用访问控制、服务端加密与生命周期策略，凭据只赋予所需
  Get/Put/Delete/List/HeadBucket 权限。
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
