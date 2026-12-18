# 媒体缓存（#238 / 入站媒体下载 #433）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）

v2 的媒体缓存把入站/出站媒体按内容哈希（sha256）保存一份，跨平台转发、重试和
重复发送时复用同一份字节，不再反复下载已经过期或不稳定的平台 URL。入站媒体下载/
解密通过可选的 `transport.MediaDownloader` 统一接入内容缓存（#433）。

默认关闭：只有配置 `media.dir` 才会启用，未配置时所有媒体路径保持原有行为。
缓存是**辅助能力**：读写失败不会改变平台发送结果，只会退化成重新上传/下载。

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
  dir: data/v2/media            # 必填；为空表示关闭
  max_bytes: 268435456          # 总字节上限；0 使用默认 256MiB
  max_entries: 10000            # 条目上限；0 使用默认 10000
  ttl: 168h                     # 对象保留时间；0 使用默认 7 天
  upload_ttl: 24h               # 上传结果缓存 TTL；0 使用默认 24h
  gc_interval: 1h               # 后台 GC 周期；0 使用默认 1h
  encrypt_key: ""               # 可选：base64/hex，解码后 16/24/32 字节
```

| 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `dir` | 空（关闭） | 缓存根目录；不要指向 v1 的 `data/` |
| `max_bytes` | 256 MiB | 索引对象字节总量上限 |
| `max_entries` | 10000 | 索引对象条数上限 |
| `ttl` | 168h | 从写入时间起算的保留时间 |
| `upload_ttl` | 24h | 平台上传结果（media_id/URL）缓存时间 |
| `gc_interval` | 1h | `cmd/remilia` 后台 GC ticker 周期 |
| `encrypt_key` | 空 | AES-GCM 密钥；为空时明文保存 |

`encrypt_key` 建议使用环境变量展开，例如 `encrypt_key: "${MEDIA_ENCRYPT_KEY}"`；
密钥不会写入日志、metrics 或缓存索引。开启加密后仍可读取历史明文对象；没有
密钥时读取加密对象会返回错误，而不是输出密文。

## 3. 容量与淘汰

- **对象去重**：`Put` 先计算 sha256；相同字节只保留一个条目，重复写入只刷新
  元数据/访问时间。
- **写前淘汰**：`max_bytes` 或 `max_entries` 超限时，按最近访问时间（LRU）
  淘汰最旧条目，再写入新对象；被淘汰对象的本地文件和对象存储镜像都会删除。
- **单对象上限**：对象本身大于 `max_bytes` 时返回 `media.ErrTooLarge`。上传包装器
  仍允许直接上传这类对象，只是不进入内容缓存。
- **TTL**：对象从写入起算 `ttl`；过期后 `Get/Stat/Open` 立即按未命中处理，后台
  GC 会删除磁盘文件。
- **GC**：`media.Cache.GC` 依次执行过期删除、超限淘汰、孤儿文件清理。`cmd/remilia`
  在启动时立即执行一次，随后按 `gc_interval` 运行，进程退出时停止 ticker。

容量上限只统计索引中的对象；`index.json`、`uploads.json` 和原子写入临时文件不
计入 `max_bytes`。

## 4. 上传缓存与跨平台转发

上传缓存键为 `(platform, account, sha256)`，值为平台 `media_id` 或 URL：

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
  `UploadMedia` 与长连接发送路径都会按 `(platform, account, sha256)` 命中上传缓存，
  相同图片不会重复请求 `upload.create` / `aibot_upload_media_init`。缓存为 nil 时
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
  不进入 event/effect/spool/outbox/WAL/state。入站包装器不会把原始 URL 写入索引 `source_url`
  （通用 `media.Fetcher` 的既有行为保持不变）。

## 6. 指标

admin `/metrics` 暴露（仅在启用媒体缓存时；所有指标 label 只有 `node`，避免按媒体 ID/URL
产生高基数）：

| 指标 | 类型 | 说明 |
| --- | --- | --- |
| `remilia_v2_media_cache_bytes` | gauge | 索引对象总字节 |
| `remilia_v2_media_cache_entries` | gauge | 索引对象条数 |
| `remilia_v2_media_cache_hits_total` | counter | 缓存读命中 |
| `remilia_v2_media_cache_misses_total` | counter | 缓存读未命中 |
| `remilia_v2_media_cache_evictions_total` | counter | LRU 淘汰条数 |
| `remilia_v2_media_inbound_downloads_total` | counter | 入站下载/解密调用总数（含缓存命中） |
| `remilia_v2_media_inbound_download_success_total` | counter | 入站下载/解密成功次数（含缓存命中） |
| `remilia_v2_media_inbound_download_failures_total` | counter | 入站下载/解密失败次数 |
| `remilia_v2_media_inbound_cache_hits_total` | counter | 未触发适配器下载的缓存命中次数 |
| `remilia_v2_media_inbound_download_bytes_total` | counter | 实际从适配器下载成功的字节数（缓存命中不计） |

## 7. 隐私与运维建议

- 缓存内容是原始媒体字节，可能包含用户图片/语音/文件。`media.dir` 应按敏感数据
  目录管理：限制权限、纳入磁盘配额与备份策略，必要时启用 `encrypt_key`。
- 入站下载的 `AESKey`、平台 token、认证头不会写入缓存索引、日志或错误文本；来源键只保存
  摘要。错误与 metrics 不包含媒体 ID、URL、文件名或内容，排查时请结合调用方上下文。
- 缓存不替代审计/消息日志；TTL 到期后无法再从缓存恢复内容。
- 多节点部署时文件缓存是节点本地的；如需共享，可给 `media.Config.ObjectStore`
  注入对象存储 `Backend`，本地文件仍作为热缓存。
- 升级/回滚不会删除 `media.dir`；需要清空时先停进程再删除目录即可。不要手工编辑
  `index.json`/`uploads.json`，损坏后交给自动重建/隔离逻辑处理。
- 媒体缓存不参与 WAL/outbox 的正确性；effect/outbox 只持久化 hash/URL/路径引用。
  清空内容缓存后，仍在 `upload_ttl` 内的平台上传结果仍可直接使用；上传缓存也
  过期/清空时，有可用 URL 会在下一次转发时重新下载，只有 hash 时会返回
  `media.ErrNotFound`，需要上游重新提供 URL 或字节以重建缓存。
