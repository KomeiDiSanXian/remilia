# remilia-import

把 v1 的权限/ACL 与插件数据迁移到 v2 的 `file`/`sqlite` state。工具只读取 v1 数据，
从不写入 v1 侧；permission/acl 采用非破坏性合并，legacy 数据幂等写入并默认保留 v2
冲突值，可以安全地重复执行。

```bash
go run ./cmd/remilia-import \
  -account=t/p/a \
  -db=/srv/v1/data/db/bot.db \
  -v1-kv-root=/srv/v1/data \
  -state-dir=/srv/v2/data/t/p/a/state \
  -dry-run
```

去掉 `-dry-run` 才会真正写入。迁移前请先停止 v1 bot，并备份 v1 `data/` 与 v2 state 目录。
v1 的 SQLite 默认位于 `<v1 data>/db/bot.db`（各插件的 LevelDB 位于 `<v1 data>/welcome` 等目录）。

## 参数

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `-account` | 必填 | 账号 `tenant/platform/account`；决定 v2 state 的作用域 |
| `-db` | `data/bot.db` | v1 permission/ACL 的 SQLite 数据库（v1 默认在 `<v1 data>/db/bot.db`） |
| `-state-dir` | `data/<tenant>/<platform>/<account>/state` | v2 state 目录 |
| `-state-backend` | `file` | `file` 或 `sqlite` |
| `-roles` | 空 | v2 自定义角色定义文件（JSON/YAML），用于接管 v1 自定义角色 |
| `-role-level` | 空 | 可重复的 `name=level`，覆盖/补充 `-roles` |
| `-v1-kv-root` | 空 | v1 插件数据根目录，工具会读取 `<root>/welcome`、`<root>/customcommands`、`<root>/autoresponder` |
| `-v1-welcome-kv` | 空 | 显式指定 v1 welcome 的 LevelDB 目录（优先于 `-v1-kv-root`） |
| `-v1-customcommands-kv` | 空 | 显式指定 v1 customcommands 的 LevelDB 目录（优先于 `-v1-kv-root`） |
| `-v1-autoresponder-kv` | 空 | 显式指定 v1 autoresponder 的 LevelDB 目录（优先于 `-v1-kv-root`） |
| `-types` | `all` | `all` 或逗号列表：`permission,acl,welcome,customcommands,autoresponder` |
| `-dry-run` | `false` | 只读打开现有 v2 state，逐项打印 `add`/`remove`/`skip`/`overwrite` 决策与汇总计数；不创建或修改任何 state 文件/目录 |
| `-force` | `false` | v2 已有不同值时以 v1 为准覆盖（仅影响 welcome/customcommands/autoresponder；dry-run 同样显示 `overwrite` 决策，permission/acl 不受影响） |

`-db` 指定的 v1 SQLite 必须以只读/immutable 方式存在且非空：路径不存在、0 字节文件、
或所选 `-types` 没有任何对应 v1 表时直接失败并给出可操作错误，导入器不会通过
`sql.Open` 创建新的空数据库，也不会创建 `-wal`/`-shm` 等新文件。仅迁移 KV 数据
（如 `-types welcome`）时不会打开或检查 `-db`。

`-v1-kv-root` 本身不存在或不是目录会直接报错；根目录存在、某个插件子目录缺失按“该插件从未
使用”处理。用 `-v1-*-kv` 显式指定但路径不存在同样直接报错，避免误以为迁移成功。

只迁移 KV 数据时不需要 v1 SQLite：`-types welcome` 不会打开/创建 `-db` 指定的文件，报告中的
`acl_mode` 显示为 `not-selected`。反过来，`-types permission` 不会读取任何 v1 LevelDB。

## 导入范围

### permission（SQLite）

| v1 | v2 |
| --- | --- |
| `user_roles.role_name` 为内置角色（`superadmin/admin/moderator/user/guest`） | 展开为 `permission/user:<id>` 的权限串 |
| `user_roles.role_name` 为自定义角色 | `permission/roles:<id>` 角色分配；需 `-roles`/`-role-level` 提供定义才生效 |
| `user_permissions(resource, action)` | `permission/user:<id>` 中的 `resource:action`（`{*,*}` 映射为 `*`；不合成 `resource:*`） |
| 自定义角色定义（`-roles`） | `permission/role:<name>` |

内置角色展开保持原有行为：`superadmin → superadmin,*`；`moderator → moderator,chat-admin,
message:delete,message:pin,user:mute,user:kick,command:use`。

未定义的自定义角色会逐条报告 `unmapped`，角色分配仍会写入 `roles:<id>`，待 v2 配置接管；
名称与 v2 内置角色/通配冲突的角色无法安全映射，只报告 `unmapped`，不会写入角色分配或裸权限串。
**任何 `unmapped` 角色（未定义自定义角色或保留名冲突角色）都会让正常导入和 `-dry-run`
以非零退出码失败**，并返回 `role report: unmapped=...` 错误，避免自动化误以为迁移成功。

### acl（SQLite）

| v1 | v2 |
| --- | --- |
| `acl_config_models.mode`：0/1/2 | `acl/mode`：`disabled`/`blacklist`/`whitelist` |
| `acl_entry_models.user_id`、`note` | `acl/user:<id>`，`note` 写入 `remark` |

未知模式直接报错，不会静默改变访问控制。v1 没有记录过 ACL 模式时，名单在 v1 中本来就不生效，
导入器不写 `acl/mode` 也不导入条目。

导入汇总里的 `acl_mode=` 始终是**实际生效的 v2 模式**（优先现有 `acl/mode`，首次导入且 v2
未设置时为将要写入的 v1 模式；未选择 acl 时为 `not-selected`，未记录且无现有值时显示 `unset`），
不再打印 v1 模式伪装成结果。如果现有 v2 `acl/mode` 与 v1 模式不一致（`blacklist`、`whitelist`、
`disabled` 之间任意不同），导入会在写入任何条目之前失败并返回 `acl mode mismatch: ...`；
需要在 v2 中先对齐 `acl/mode` 再重跑，拒绝把白名单条目合并成黑名单拒绝项（或反之）。

### welcome（LevelDB）

v1 在 `<v1 data>/welcome` 的 LevelDB 键 `state` 中保存
`map[groupID]*GroupConfig`（`__global__` 是全局默认配置的保留键）。

| v1 字段 | v2 state key | 说明 |
| --- | --- | --- |
| `__global__.welcome_message` | `welcome/global:welcome` | 全局欢迎模板 |
| `__global__.welcome_enabled` | `welcome/global:enabled` | 全局欢迎开关 |
| `__global__.farewell_message` | `welcome/global:farewell` | 全局告别模板 |
| `__global__.farewell_enabled` | `welcome/global:farewell_enabled` | 全局告别开关 |
| `<chatID>.welcome_message` | `welcome/chat:<chatID>:welcome` | 会话欢迎模板 |
| `<chatID>.welcome_enabled` | `welcome/chat:<chatID>:enabled` | 会话欢迎开关 |
| `<chatID>.farewell_message` | `welcome/chat:<chatID>:farewell` | 会话告别模板 |
| `<chatID>.farewell_enabled` | `welcome/chat:<chatID>:farewell_enabled` | 会话告别开关 |

只导入 v1 显式设置过的字段：`welcome_set`/`farewell_set` 为 true，或旧数据满足 v1 自身的兼容规则
（对应消息非空 / 开关已开启）。未显式设置的群条目计入 `skipped`，不会把 v1 的默认零值写成
v2 覆盖。`__global__` 只写 `global:*`，不会写成 `chat:__global__:*`。

空/含控制字符的群 ID 计入 `unmapped`。

### customcommands（LevelDB）

v1 在 `<v1 data>/customcommands` 的 LevelDB 键 `state` 中保存
`map[命令名]{name,response,author_id,created}`。

| v1 | v2 `customcommands/rule:<id>` |
| --- | --- |
| map 键（命令名，`/` 前缀与首尾空白会被去掉） | `name` |
| `response` | `response`（v1 的 `{user}`/`{group}`/`{time}`/`{date}` 语义不变） |
| `author_id` | `created_by` |
| `created` | `created_at` |
| — | `id` = `cc-legacy-<hash>`（按名称确定性生成） |
| — | `aliases`、`cooldown_seconds` 为空/0（v1 没有这两个概念） |

以下记录计入 `unmapped` 并在报告中给出原因：名称为空或包含 v2 不允许的字符、命中 v2 保留名
（`cmd`/`cc`/`custom`/`auto`/`ar`/`help`）、回复为空。归一化后同名的重复项（例如 `/greet` 与
`greet`）只保留排序后的第一条，其余计入 `skipped`。

### autoresponder（LevelDB）

v1 在 `<v1 data>/autoresponder` 的 LevelDB 键 `state` 中保存
`{rules:[{id,keyword,response,mode,created_at,author_id,cooldown}],next_id}`。

| v1 | v2 `autoresponder/rule:<id>` |
| --- | --- |
| `keyword` | `pattern` |
| `response` | `reply` |
| `mode`：0/1/2/3 | `mode`：`exact`/`contains`/`prefix`/`regex` |
| `created_at` | `created_at` |
| `author_id` | `created_by` |
| `cooldown` | `cooldown_seconds` |
| — | `enabled` 恒为 true（v1 没有停用状态） |
| `id`、`next_id` | 不导入；`id` 为 `auto-legacy-<hash>`（按模式+关键词确定性生成） |

以下记录计入 `unmapped`：关键词为空、未知模式、非法正则、回复为空、负冷却。模式与关键词完全相同
的重复规则只保留第一条，其余计入 `skipped`。

### 不会导入的数据（显式报告 unmapped）

| v1 数据 | 原因 / 处理 |
| --- | --- |
| scheduler / job 任务定义 | v1 在配置与插件代码里注册任务，不写 SQLite/LevelDB。请把 v1 配置中的任务定义（名称、间隔或 cron、动作）复制到 v2 并重新注册；v2 的 `/job` 只能列出/运行/取消已注册任务，不能从配置导入 |
| antispam / stats / subscription / verifycode / moderation / keywordfilter 等其他 LevelDB 插件 | 本工具未实现映射；这些目录不会被读取，也没有静默写入 v2 |
| v1 数字 ID（autoresponder）、`next_id` | v2 使用确定性 ID；数字 ID 不保留 |

## 报告

每个类型输出一行汇总，并逐条列出 `unmapped`/`skipped`/`conflict` 原因：

```text
account=t/p/a types=permission,acl,welcome,customcommands,autoresponder users=1 acl_mode=blacklist acl_users=1 acl_unmapped=0
role report: custom=0 mapped=0 unmapped=0
type=welcome total=2 mapped=2 unmapped=0 skipped=0
  source: /srv/v1/data/welcome
type=customcommands total=1 mapped=1 unmapped=0 skipped=0
type=autoresponder total=1 mapped=1 unmapped=0 skipped=0
type=job total=1 mapped=0 unmapped=1 skipped=0
  unmapped: v1 的定时任务/后台作业在配置与插件代码中注册……
imported permissions=1 role_users=0 acl_users=1 acl_mode=blacklist welcome=2 customcommands=1 autoresponder=1 state=/srv/v2/data/t/p/a/state
```

`-dry-run` 除了打印 legacy 计划写入的 `namespace/key/value`（`plan:` 行），还会只读读取
现有 v2 state 并逐项打印差异决策，最后打印 `dry-run: no state written`：

```text
type=welcome total=2 mapped=2 unmapped=0 skipped=0
  source: /srv/v1/data/welcome
  plan: namespace=welcome key=global:welcome value="全局欢迎 {user}"
  plan: namespace=welcome key=chat:g1:enabled value="true"
decision: add namespace=permission key=user:u1 item=new:grant reason=missing-in-v2
decision: skip namespace=permission key=user:u1 item=command:weather:run reason=already-in-v2
decision: skip namespace=permission key=user:u1 item=admin reason=revoked-in-v2-not-resurrected
decision: skip namespace=permission key=user:u1 item=trusted reason=preserved-v2-only
decision: add namespace=acl key=user:u2 item=u2 reason=missing-in-v2
decision: skip namespace=acl key=mode item=blacklist reason=existing-v2-mode-preserved
decision: skip namespace=welcome key=global:welcome item=__global__ reason=conflict-keep-v2
decisions: add=2 remove=0 skip=4 overwrite=0 preserved=1
dry-run: no state written
```

决策标签固定为 `add`/`remove`/`skip`/`overwrite`：`add` 表示该 v1 条目会新增；`skip` 表示值
相同、v2 已有、曾导入后在 v2 撤销/删除（不复活）、保留 v2-only 数据或冲突保留 v2；`overwrite`
仅在 `-dry-run -force` 遇到 legacy 冲突时表示将以 v1 覆盖 v2；permission/role/ACL 合并从不删除
v2 数据，所以汇总里的 `remove=` 恒为 0。`preserved=` 统计因保留 v2-only 数据而跳过的条目
（同时计入 `skip`）。`-dry-run` 对 `file` 和 `sqlite` 后端都只读加载现有 state：不会创建
`-state-dir`、目录、锁文件、`state.db`/`-wal`/`-shm` 或修改任何现有文件；已有 state 损坏或不可读
时直接报错且不写入。

`mapped` 是成功映射的记录数；`welcome`/`customcommands`/`autoresponder` 的最终计数是实际写入的
记录数（同一条 welcome 记录可能对应多个 state key）。

存在无法映射的 v1 数据时，工具会先完成可映射部分并打印全部说明，最后以非零退出码失败：

```text
remilia-import: v1 数据中有 3 条无法映射（customcommands=1 autoresponder=2）；可映射部分已处理，
未映射项见上方报告；请修正或手工迁移后重试（参考 cmd/remilia-import/README.md）
```

角色报告中的 `unmapped` 角色（未定义自定义角色或保留名冲突角色）同样会让正常导入和
`-dry-run` 以非零退出码失败，错误信息包含 `role report: unmapped=...`。

损坏的 LevelDB 快照（`state` 键不是合法 JSON）同样计入 `unmapped` 并给出路径与键名，不会静默跳过。
`job` 是恒定的“无法从数据导入”说明，不计入失败。

## 重复执行与 `-force`

- **permission / role / ACL 是合并且非破坏性的（#269）**：只补充 v2 中尚不存在的 v1 授权、
  角色定义/分配与 ACL 条目；v2 已有数据（包括 v2 新增的授权/角色/ACL 条目和调整过的角色定义、
  `acl/mode`）全部保留；v2 中撤销的 v1 授权或删除的 v1 条目不会在重跑时复活。导入器在
  `permission-import` namespace 记录历史导入清单（不参与插件加载），用来区分“首次缺失”与
  “曾在 v2 撤销/删除”。各状态条目互不删除，`remove=0`。
- **ACL 模式一致性（#347）**：现有 v2 `acl/mode` 与 v1 模式不同时导入直接失败（`acl mode mismatch`），
  不合并任何条目；汇总与 `-dry-run` 中的 `acl_mode=` 始终显示实际生效的 v2 模式。
- **welcome / customcommands / autoresponder 幂等且默认保留 v2 冲突**：写入的值是确定性的
  （JSON 由 `internal/jsonx` 稳定序列化，welcome 直接写原始字符串/布尔）；同一份 v1 数据重复
  执行结果相同。默认（不带 `-force`）遇到 v2 已存在**不同**值时保留 v2 值，逐条打印
  `conflict: <namespace>/<key>`，并在该类型末尾提示冲突数量；`-dry-run` 对应
  `decision: skip ... reason=conflict-keep-v2`。这不是静默丢弃：v1 数据仍然保留在原库中，
  报告会指出具体 key。
- 需要以 v1 为准覆盖 legacy 冲突时重跑并加 `-force`；`-dry-run -force` 会显示
  `decision: overwrite ... reason=overwrite-with-force`。`-force` 只影响
  welcome/customcommands/autoresponder，不会删除 v2-only 数据，也不改变 permission/role/ACL 的
  合并语义。
- 导入器不会删除 v2 中不相关的 state key；只覆盖/新增本次映射到且未冲突的 key。
- 同一个 v1 群/规则的部分 key 冲突、部分 key 成功写入时，该记录仍计入实际导入数；冲突 key 的
  说明会单独列出。

## v1 LevelDB 只读说明

- `welcome`/`customcommands`/`autoresponder` 都用 `leveldb.OpenFile(path, &opt.Options{ReadOnly: true})`
  打开，读取键 `state` 后立即关闭；只读打开不会写入、压缩或修改 v1 数据文件。
- goleveldb 仍会短暂持有目录锁，因此迁移期间必须先停止 v1 bot。
- `-v1-kv-root` 应指向 v1 的 `data/` 根目录（其下就是各插件的 LevelDB 目录）；不要把
  `-state-dir` 指到 v1 的 `data/` 下，二者必须分离。
