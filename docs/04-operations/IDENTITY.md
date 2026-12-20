# 跨平台身份图（#234）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）

v2 默认按「账号 + 平台 UID」识别用户：同一个人的 QQ、Telegram、Discord 账号
是三个互不相关的数据主体。启用 **identity** 后，运行时可以显式地把这些平台
身份关联到一个平台中立的主体 `identity.User`，权限、警告（以及后续的冷却、
AI 记忆）可以按主体 ID 共享。

identity 是 **opt-in** 功能，默认关闭；关闭时 `/link` 不注册，所有行为与旧
版本一致。

> 设计原则：不按昵称、头像或 UnionID 自动关联；所有合并都必须由用户显式兑换
> 一次性关联码，或由管理员显式执行 `bind`。

## 1. 启用

```yaml
identity:
  enabled: true
  backend: redis          # memory | file | redis
  # dir: data/identity   # file 后端目录
  # addr: 127.0.0.1:6379 # redis 后端；空值回退 state/spool/lease
  # max_entries: 1000    # 仅 file：单租户 identity namespace 条目上限
```

配置键说明：

| 键 | 默认值 | 说明 |
| --- | --- | --- |
| `enabled` | `false` | 是否启用身份图；修改后需要重启 |
| `backend` | `memory` | `memory` / `file` / `redis` |
| `dir` | `data/identity` | 仅 `file`；所有租户共用目录，按 namespace 隔离 |
| `addr` | 回退 `state.addr`→`ha.spool.addr`→`ha.lease.addr` | 仅 `redis` |
| `max_entries` | `0` | 仅 `file`；单租户 identity namespace 的条目上限 |

约束：

- `ha.mode: node` 要求 `identity.backend: redis`：memory/file 只对单节点可见，
  会让不同节点解析出不同的身份图。
- `file` 后端与 `state.backend: file` 一样只支持单进程持有目录，HA 请使用
  Redis。
- Redis 凭据沿用 `ha.lease.username/password`，与 state/outbox 一致。

插件侧可选配置：

```yaml
plugins:
  identity:
    code_ttl: 10m
```

`/link` 的一次性关联码默认 10 分钟有效。

## 2. 数据模型与存储

```go
type User struct {
    ID        string    // usr_ + 24 位十六进制
    Tenant    string
    CreatedAt time.Time
    Links     []Link
}

type Link struct {
    Platform string
    Account  string
    UID      string
    LinkedAt time.Time
    LinkedBy string
}
```

存储键（租户级 `state.Store`）：

| 键 | 内容 |
| --- | --- |
| `user:<userID>` | 主体 JSON（租户、创建时间、全部 Link） |
| `link:<platform>/<account>/<uid>` | 反向索引，值为 `userID` |
| `code:<CODE>` | 一次性关联码，带 TTL |

- 文件后端的 namespace 形如 `tenant:<tenant>/identity`，Redis 后端额外带
  `identity:` 前缀；不同租户在物理上分开。
- `Link`、`Unlink`、`Bind` 都使用 `state.Store.CAS`；并发关联不会互相覆盖，
  同一个平台身份也只会指向一个主体。
- 一个平台身份（`platform/account/uid`）最多属于一个主体。重复关联到同一主体
  是幂等的；指向其他主体一律返回冲突。

`identity.Manager` 还向 permission/moderation 暴露一个 **租户级共享存储**
（namespace `tenant:<tenant>/shared/...`）。`usr_` 主体的授权、角色分配和警告
写在这里，因此同一租户的多个账号实例能看到同一份主体数据；平台 UID 的旧数据
仍留在账号本地存储。

permission 的共享主体写入以共享存储为权威（#686）：`Grant`/`Revoke`、
`AssignRole`/`RevokeRole` 及删除角色清理先读取共享 `user:<usr_...>` /
`roles:<usr_...>` 当前值，合并目标变更后通过 `state.Store.CAS`（删除用条件
删除）写回；CAS 冲突时重新读取重试（有界 64 次，持续冲突返回明确错误），只有
持久化成功后才更新本账号缓存。撤销不存在项不会删除 key，只有权威集合确实为空
才删除；共享读取/CAS/条件删除失败、Context 取消或记录损坏时返回错误并保留
共享原始字节与本地原缓存（损坏记录不会被静默覆盖）。共享 key 格式与旧版数组
JSON 保持不变，旧数据可直接读取。

## 3. 关联流程

关联码只证明「签发者控制该平台账号」，不携带昵称/头像信息。

1. 在账号 A 与机器人的**私聊**发送：

   ```
   /link
   ```

   机器人在私聊中回复形如 `ABCD234567` 的关联码。关联码约 49 bit 熵、
   大小写不敏感、10 分钟内有效、只能成功兑换一次。群聊/频道中 `/link`
   会直接拒绝生成，不返回任何可兑换关联码（避免 bearer 码泄漏给所有成员）。

2. 在账号 B（另一个平台/账号）与机器人的**私聊**发送：

   ```
   /link redeem ABCD234567
   ```

   两个平台身份被写入同一个主体，回复中会显示 `usr_...` 主体 ID。
   群聊/频道中 `/link redeem` 同样会被拒绝，避免关联码出现在公开消息里。

3. 查看关联：

   ```
   /link list
   ```

4. 解除单个关联：

   ```
   /link unlink           # 解除当前账号（当前 UID）的关联
   /link unlink <账号>    # 解除自己在该账号上的关联
   ```

5. 删除自己的全部身份图关联：

   ```
   /link erase confirm
   ```

   必须带 `confirm`；不带时只显示隐私提示。

### 管理员命令

需要账号级 `admin` 权限。主体 ID 以 `usr_` 开头，用于与账号名区分：

```
/link list <userID>
/link bind <userA> <userB>          # 把 B 的全部身份并入 A，然后删除 B
/link unlink <userID> [账号]        # 解除主体的部分或全部关联
/link erase <userID> confirm
```

`bind` 是唯一允许合并两个已存在主体的操作，且必须由管理员显式执行。

## 4. 冲突规则

- 兑换关联码时，如果两个平台身份已经分别属于不同主体，返回 **关联冲突**，
  不会自动合并，也不会消耗关联码。管理员先 `bind`，用户再重试兑换即可。
- 同一个关联码不能被两个账号同时兑换：兑换前会用条件删除原子消耗。
- 不能把身份关联到它自己（`ErrSelfLink`）。
- 关联码错误、过期、已使用时的回复文本一致，避免被用来探测有效码。
- 不读取昵称、头像、UnionID 做匹配；`Link` 只来自用户显式操作。

## 5. 隐私、解除与擦除

- 每次成功的 `link`、`unlink`、`erase`、`bind` 都写入 `Context.Audit`：
  `identity.link|unlink|erase|bind`。审计记录包含主体 ID、平台/账号/UID 和操作者，
  不记录完整的关联码。
- `unlink` 只删除身份图中的一条关联：该账号重新回到「未关联」状态；其他关联
  仍然有效。平台本地的权限、警告、消息记录不做删除。被解除身份尚未使用的
  关联码会同时撤销。
- `erase` **只删除身份图数据**（主体记录与反向索引），并撤销该主体全部身份
  尚未使用的关联码（#379），因此擦除后遗留码无法重新关联被擦除的身份。按
  主体 ID 存储的权限、警告等记录不会被级联删除；删除后这些记录无法再通过
  任何平台身份解析到，需要彻底清除时由运维按存储后端清理（见下）。
- 关联码以随机字符生成，只有 10 分钟有效且只能使用一次；只能在私聊生成/
  兑换，日志与审计不输出完整关联码。
- 已关联数据的共享范围：同一租户。跨租户的相同 `platform/account/uid` 是不同
  主体，`Resolve` 会返回租户不匹配错误。

### 手工清理主体数据

identity 删除后，以下数据仍可能保留：

- permission：共享 namespace 中的 `user:<usr_...>`、`roles:<usr_...>`；
- moderation：共享 namespace 中的 `warn:<chat>:<usr_...>`；
- 账号本地存储中的原始 UID 数据（与 identity 无关）。

文件后端可直接删除 `identity.dir` 下对应租户的 namespace 文件；Redis 后端按
`identity:` / `state:` 前缀与 namespace 清理。执行前先备份，并确认没有其他
租户共用同一份数据。

## 6. 与权限/警告的集成

identity 启用后，账号插件 Host 会注入 `Context.Services["identity"]`
（`identity.Manager`，同时实现 `identity.Resolver`）：

- **permission**：先把发送者和命令目标解析为主体 ID，再读写授权/角色；
  配置里的 `owners/admins/trusted` 仍按平台 UID 生效，并在启动时把已关联的
  配置账号映射到主体。`usr_` 主体的授权与角色分配写租户共享存储，其他账号
  实例在下一次权限判定时同步；写入使用权威读改写 + CAS 重试（见第 2 节），
  不会用陈旧本地缓存覆盖其他账号的授权。角色定义来源与优先级显式区分为
  **config > shared > local**（#687）：`plugins.permission.roles` 声明的角色
  永远优先，`ListRoles`/`RoleLevel`/`lookupRole`/`Authorize` 等刷新入口不会用
  共享旧记录覆盖它，也不会在共享记录缺失/损坏/读取失败时删除它；冲突的共享
  `role:<name>` 记录被忽略（启动/刷新只读，不写回覆盖）。仅存在于共享存储的
  自定义角色仍按 #598 语义立即传播降级/删除，共享删除只移除 shared 来源角色；
  账号本地持久化角色为 local 来源，启用 identity 且共享存在有效定义时由 shared
  覆盖。运行时 `/perm role define` 写共享并在重启后被 config 重新覆盖；显式
  `/perm role delete` 删除运行时/共享副本，但重启或配置重新加载后 config 定义
  会再次生效。`/perm code redeem` 将角色分配给解析后的主体。未关联或 identity
  关闭时完全保持旧的原始 UID 行为。
- **moderation**：`/warn` 与 `/warnings` 按主体 ID 记录、仍按 chat 隔离；
  同一主体在其他账号的实例也能读到该警告。启用 identity 之前写入的原始 UID
  警告会与本账号 UID 的查询结果合并展示（按记录 ID 去重）。
- 后续的冷却、AI 记忆等模块可以只依赖 `identity.Resolver`：
  `ResolveUser(ctx, account, platformUID) (userID, ok)`，未解析时回退到原始 UID。

### 关闭 identity

关闭 `identity.enabled` 后重启：

- `/link` 不再注册，权限/警告重新按原始 UID 处理；
- 已写入共享存储的 `usr_` 主体数据不会被删除，但运行时不再解析到它们；
- 如果希望保留已共享的角色/警告，请在关闭前评估：关闭后这些主体键数据
  不可达，需要重新按平台 UID 授权。

## 7. 回滚与备份

- 身份图与账号状态分离，回滚到未启用 identity 的版本不会删除已有文件/Redis
  数据，重新启用即可继续使用。
- 备份：文件后端备份 `identity.dir`；Redis 后端备份 `identity:` 前缀与
  `state:` 中 `tenant:<tenant>/identity`、`tenant:<tenant>/shared` namespace。
- 关联变更频率低，建议按现有 state 备份策略执行，不需要单独的高频快照。

## 8. 已知限制

- `identity` 只解决「主体解析」，不负责跨账号会话/消息路由。
- 共享角色定义按来源刷新：config 角色只在重启/配置加载时应用，不会因共享
  记录冲突被覆盖；shared-only 角色在授权判定热路径刷新，授权判定同时读取
  主体数据，未关联用户没有额外开销。
- `/link unlink <账号>` 按账号名匹配；如果同一主体在多个平台有同名账号，会
  同时解除这些关联，请先用 `/link list` 确认。
- 关联码是 bearer 凭据：即使插件拒绝在群聊生成/兑换，也请不要把私聊里
  拿到的关联码转发到公开群或转交给他人；拿到有效码的人仍可在有效期内兑换
  一次（#379 已限制为仅私聊流程，并支持 Erase/Unlink 撤销未使用关联码）。
