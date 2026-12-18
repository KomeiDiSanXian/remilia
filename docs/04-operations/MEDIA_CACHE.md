# 媒体缓存（#238）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）

v2 的媒体缓存把入站/出站媒体按内容哈希（sha256）保存一份，跨平台转发、重试和
重复发送时复用同一份字节，不再反复下载已经过期或不稳定的平台 URL。

默认关闭：只有配置 `media.dir` 才会启用，未配置时所有媒体路径保持原有行为。
缓存是**辅助能力**：读写失败不会改变平台发送结果，只会退化成重新上传/下载。

## 1. 目录布局

```text
<media.dir>/
  index.json                 # 对象索引：hash/size/mime/name/atime/created/expires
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

入站下载可使用 `media.Fetcher.Fetch(ctx, url, meta)`，或
`media.Resolver`（平台 `MediaResolver` + 下载缓存）。是否对某个适配器启用入站
缓存由调用方决定，默认入站行为不变。

## 5. 指标

admin `/metrics` 暴露（仅在启用媒体缓存时）：

| 指标 | 类型 | 说明 |
| --- | --- | --- |
| `remilia_v2_media_cache_bytes` | gauge | 索引对象总字节 |
| `remilia_v2_media_cache_entries` | gauge | 索引对象条数 |
| `remilia_v2_media_cache_hits_total` | counter | 缓存读命中 |
| `remilia_v2_media_cache_misses_total` | counter | 缓存读未命中 |
| `remilia_v2_media_cache_evictions_total` | counter | LRU 淘汰条数 |

## 6. 隐私与运维建议

- 缓存内容是原始媒体字节，可能包含用户图片/语音/文件。`media.dir` 应按敏感数据
  目录管理：限制权限、纳入磁盘配额与备份策略，必要时启用 `encrypt_key`。
- 缓存不替代审计/消息日志；TTL 到期后无法再从缓存恢复内容。
- 多节点部署时文件缓存是节点本地的；如需共享，可给 `media.Config.ObjectStore`
  注入对象存储 `Backend`，本地文件仍作为热缓存。
- 升级/回滚不会删除 `media.dir`；需要清空时先停进程再删除目录即可。不要手工编辑
  `index.json`/`uploads.json`，损坏后交给自动重建/隔离逻辑处理。
- 媒体缓存不参与 WAL/outbox 的正确性；effect/outbox 只持久化 hash/URL/路径引用。
  清空内容缓存后，仍在 `upload_ttl` 内的平台上传结果仍可直接使用；上传缓存也
  过期/清空时，有可用 URL 会在下一次转发时重新下载，只有 hash 时会返回
  `media.ErrNotFound`，需要上游重新提供 URL 或字节以重建缓存。
