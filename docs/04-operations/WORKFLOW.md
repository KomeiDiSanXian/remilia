# 声明式工作流规则引擎（workflow，#440）

> **状态：当前**（适用：framework v2.10+ / distribution remilia-v2.10+；最后验证：2026-12-20）

`workflow` 是分发版内置的账号级声明式自动化插件（框架核心包 `workflow/`，插件实现
`builtin/workflow/`）。它把常见的平台事件、命令、定时器与连接器事件映射为**有界、
可审计、可 dry-run、可热替换**的规则，不需要编写或编译插件。

设计目标是“**有界声明式**”，不是嵌入式脚本语言：

- 只有版本化 schema 与显式白名单的触发器、条件、动作；
- 模板/表达式只能调用确定性纯函数，禁止反射、`call`、任意代码、文件系统与环境变量访问；
- 文档/规则/动作体积、动作数量、并发、超时、递归/循环、模板步数与输出均有上限；
- 秘密通过 `secret://<name>` 仅在 HTTP 头发送边界解析，不进入模板数据、审计、指标、日志或报告。

默认空配置不注册任何 matcher、命令或定时任务，不影响 `customcommands`、`autoresponder`
及其他插件的既有行为。

## 1. 配置与文档版本

规则文档位于 `plugins.workflow`；`version: 1` 是当前唯一支持的 schema 版本。版本缺失
（有规则/配置内容时）或不支持时校验失败；未知字段、未知类型与非法模板都会带路径失败：

```text
plugins.workflow.rules[0].trigger.type: unsupported trigger type "webhook"
plugins.workflow.rules[0].actions[0].text: invalid template: function "env" not defined
```

```yaml
plugins:
  workflow:
    version: 1
    dry_run: false            # true 时只规划、不产生副作用
    priority: 50              # 事件 matcher 优先级（相对其它插件 matcher，升序）
    dead_letter: true         # 动作失败写入有界死信诊断（内存 ≤64 条，默认开）
    limits:
      max_document_bytes: 65536
      max_rule_bytes: 16384
      max_action_bytes: 4096
      max_rules: 64
      max_conditions_per_rule: 16
      max_actions_per_rule: 16
      max_actions_per_event: 32
      max_concurrency: 4
      max_depth: 3
      rule_timeout: 5s
      max_template_bytes: 4096
      max_output_bytes: 8192
      max_expression_steps: 1000
      max_http_body_bytes: 65536
      max_rate_keys: 1024
      dedup_ttl: 24h
      dead_letter_limit: 64
    secrets:
      webhook_token: "${WORKFLOW_WEBHOOK_TOKEN}"
    exposed_commands:
      - name: help
        permissions: ["admin"]
        description: "显式暴露给 command 动作"
    machines:
      - name: onboarding
        initial: start
        states: [start, asked, done]
        transitions:
          - {from: start, to: asked, event: begin}
          - {from: asked, to: done}
    rules:
      - id: greet
        description: "群消息问候"
        priority: 100
        enabled: true
        trigger:
          type: event
          kinds: [group_message]
        condition_mode: all   # all（默认）| any
        conditions:
          - {type: text, op: contains, pattern: hello}
        actions:
          - {type: reply, text: "你好 {{ .user.display_name }}"}
```

校验入口：

- `remilia --check --config config.v2.yaml` 与插件启动共用 `ConfigSchema` +
  `plugin.Descriptor.ValidateConfig`：前者调用 `workflow.ValidateConfig` / `ParseConfig`，
  只做纯校验，不执行 Setup、不触碰 IO。
- `machines` 声明与 `fsm` 动作引用也在校验阶段检查（#586）：machine 必须有 `name`、
  `initial`、非空 `states`（合法且不重复的 state 名，≤64 个）；可选 `transitions` 列表
  （`from`/`to` 必须是已声明状态或 `from: "*"`，可选 `event` 非空安全字符串，≤256 条）。
  每个 `fsm` 动作的 `machine` 必须已在文档 `machines` 中声明（同名已由其它插件注册时仍
  声明元数据即可，Host 复用已有 Definition 不重复注册），静态 `state` 必须属于
  `machine.states`；声明了 `transitions` 时静态目标还必须从 `initial` 可达。错误带精确
  `rules[i].actions[j].machine|state` 路径并出现在 `--check`、插件 `ValidateConfig`、
  reload/写 API 校验与 dry-run `validation_errors` 中；错误文本按已有策略脱敏 secrets。
- 模板驱动 `state`（如 `{{ .content }}`）允许用于已声明 machine；声明 `states` 即允许值
  集合，执行期在写 FSM 会话前校验渲染结果属于 `states`，并在声明 `transitions` 时校验
  当前状态到目标的迁移（同状态视为无操作允许，`from: "*"` 通配），非法时不创建/不修改
  会话。dry-run 只校验声明状态集合，不读写 FSM 会话。
- 配置层未知顶层键由 `ConfigSchema` 拒绝；规则文档内未知字段/类型由 `ValidateConfig`
  按 `plugins.workflow...` 路径报告（一次报告多条错误）。
- 硬上限不可通过配置突破：文档 ≤1 MiB、规则 ≤1000、单规则条件 ≤64、动作 ≤128、
  单事件动作 ≤256、并发 ≤64、规则超时 ≤30s、模板 ≤64 KiB、输出 ≤1 MiB、表达式步数 ≤100000。
- 规则按 `priority` 升序、再按 `id` 字典序执行（与 engine matcher 的 priority/order 语义一致），
  同 `id` 重复在校验阶段拒绝。

## 2. 触发器

| 类型 | 字段 | 语义 |
|---|---|---|
| `event` | `kinds`（必填，事件类型列表） | 匹配指定 `event.Kind` 的事件；支持 `group_message`、`private_message`、`notice`、`interaction`、`member_join` 等全部标准 kind |
| `command` | `name`、可选 `prefix`（默认 `/`）、可选 `kinds`（默认群/私聊/频道消息） | 按 `command.Parse` 解析正文并匹配命令名；仍走 engine 路由 |
| `timer` | `every` / `after` / `cron` 三选一；可选 `chat_id`（模板）、`chat_is_group` | 通过账号级 `scheduler` 注册定时任务；合成 `synthetic` 事件再进入 `engine.Process`，同样经过中间件与 dedup；显式 `chat_id: ""` 编译为空模板并渲染为空会话 ID，省略时也不指定会话 |
| `connector` | `name`（连接器名）、可选 `kinds` | 匹配 `connector` 入站事件（`event.ID` 以 `connector:<name>:` 开头），复用 `#439` 连接器事件链路 |

定时器规则在离线回放中由虚拟时钟 `Scheduler.RunDue` 确定性驱动；同一触发时刻生成相同
事件 ID/DedupKey，不依赖墙钟。

## 3. 条件

所有条件按声明顺序求值；`condition_mode: all` 遇 false 短路，`any` 遇 true 短路。
每个条件支持 `negate: true`。条件错误（模板缺失键、状态读失败等）按 false 处理并写入审计/计划错误。

| 类型 | 字段 | 说明 |
|---|---|---|
| `platform` | `values[]` | 事件平台在列表中 |
| `chat` | `ids[]`、`is_group`、`is_dm` | 可组合；至少指定一项 |
| `user` | `ids[]` | 发送者 ID 在列表中 |
| `role` | `values[]` | 群/频道角色（`unknown/member/admin/owner`） |
| `permission` | `any_of[]`、`all_of[]` | 通过 `engine.Authorizer` 判定；未注入 Authorizer 时 fail closed |
| `state` | `key`（模板）、`scope`（`chat` 默认/`account`）、`exists`、`equals`/`not_equals`（模板，互斥） | 版本化键 `v1/<scope>/<owner>/<key>`；账号存储本身由 `state.Scoped` 隔离 |
| `time` | `after`/`before`（`HH:MM` UTC） | 使用注入时钟；跨午夜窗口按 `after > before` 处理 |
| `rate` | `limit`、`window`（10ms–24h）、`rate_key`（`rule/chat/user/chat_user/account`） | 账号内固定窗口计数，按 `rate_key` + `window` 独立维护与过期（同一 key 的多个窗口互不覆盖）；注入时钟驱动，虚拟时钟下完全确定 |
| `text` | `op`（`equals/not_equals/contains/not_contains/prefix/suffix/regex`）、`pattern`、可选 `value` 模板（省略/null 时默认事件正文；显式 `value: ""` 编译为空模板并比较空字符串）、`case_sensitive` | `regex` 在配置校验阶段预编译 |
| `expression` | `expr` | 白名单表达式语言，见第 5 节 |

`state` 条件的缺失/空值语义：

- `equals`/`not_equals` 是否生效取决于字段是否在配置中显式出现，而不是字符串是否非空；显式写 `equals: ""` / `not_equals: ""` 同样会编译并参与比较，省略字段才表示不比较。
- `equals` 要求 key 存在且值等于渲染后的模板结果；key 缺失时恒为 false，因此 `equals: ""` 只匹配“存在的空值”，不匹配缺失 key。
- `not_equals` 在 key 缺失或存在值不等于渲染结果时为 true；存在空值时 `not_equals: ""` 为 false，缺失 key 时 `not_equals: ""` 为 true。
- 同时配置 `exists` 与比较字段时按 AND 依次判断（先满足 `exists` 再比较）；同时显式出现 `equals` 与 `not_equals`（包括空字符串）仍在校验阶段拒绝。

`text` 条件的 `value` 语义（#690）：

- 是否使用自定义比较值取决于 `value` 字段是否显式出现（且非 null），而不是字符串是否非空；
  显式 `value: ""` 同样在配置校验阶段编译，求值时渲染为 `""` 与 `pattern` 比较，绝不回落事件正文。
- 省略 `value`（或写 `null`）时才使用默认事件正文；非字符串、非法模板或超过
  `max_template_bytes` 的值按 `rules[i].conditions[j].value` 路径在校验阶段拒绝。

## 4. 动作

动作在规则内按声明顺序执行。所有动作错误都**不向 engine 返回错误**（不阻塞其它 matcher、
不污染 spool/outbox/engine 状态），并按 `on_error` 决定：
`continue`（默认）继续下一动作；`stop` 停止当前规则剩余动作（后续规则仍可执行）。
失败动作记录审计、指标与有界死信诊断（`dead_letter: true`），错误文本先经脱敏器处理。

| 类型 | 字段 | 说明与上下文 |
|---|---|---|
| `reply` | `text` 模板、`markdown` | 通过当前 `engine.Context.Emit` 向事件会话发送标准 `send` 效果，沿用事件/handler/ordinal 去重键 |
| `send` | `text` 模板、可选 `chat_id` 模板、`markdown` | 向事件会话或指定会话发送标准效果；`chat_id` 必须为非空模板字符串（显式 `chat_id: ""` 校验拒绝），省略时使用事件会话 |
| `command` | `command`（必须在 `exposed_commands` 显式暴露）、`args[]` 模板（保留原始字符串，含空串/前后空白） | 先检查暴露条目的附加权限（Authorizer，fail closed），再构造合成消息事件交给 `engine.Process`；目标命令的 matcher 权限仍由 Engine/Authorizer 正常检查，无法绕过；重复进入工作流由调用旁路与深度/循环护栏阻止。合成命令文本在全部位置参数前插入显式 `--` 并逐个双引号转义（仅转义 `\` 与 `"`，换行/制表/CR 原样保留在引号内），因此任意渲染参数（包括前导 `-`/`--`、字面 `--`、引号/反斜杠、空串与 Unicode）都作为精确的单个位置参数传递，绝不合成 flag；直接用户命令的 `command.Parse` flag 语义不变 |
| `fsm` | `machine`（必须在 `machines` 声明）、`state` 模板（静态值须为声明状态且按 transitions 可达；模板值执行期校验声明集合与迁移）、可选 `data` 模板 map | 通过 `fsm.Manager` 获取/创建（`Begin`）并保存会话状态；渲染状态非法或迁移不允许时在创建/修改会话前返回动作错误；`data` 每个键的值（含显式 `""`）都编译并渲染后写入会话，显式空串写入空字符串，不再被丢弃；`dry_run` 不触碰 FSM；声明的同名 machine 已由其它插件注册时复用已有 Definition |
| `ai` | `prompt` 模板、可选 `system` 模板、`model`、`max_tokens`、`permission`（默认 `ai.use`）、`reply`（默认 true） | 先按事件发送者执行 `engine.Authorizer`；通过 `Services["ai"]`/可选依赖 `ai` 调用 `workflow.AIService`（`builtin/ai` 实现 `Complete`，复用 Provider 与秘密脱敏）；请求携带账号/会话/规则作用域；离线模式不调用 |
| `http` | `url` 模板、`method`（默认 GET）、`headers`（值可为模板或 `secret://name` 引用）、`body` 模板、`timeout`、可选 `permission` | 只允许 `https` 或回环 `http`，拒绝 URL 内嵌凭据；响应体与请求体受 `max_http_body_bytes` 限制；优先使用注入的 `plugin.ServiceHTTPClient`（离线 cassette/拒绝守卫兼容，保留调用方重定向策略），未注入时默认客户端对每一跳重定向重新执行 `parseHTTPURL` 端点准入并只允许同源（scheme/host/有效端口一致，拒绝 HTTPS→HTTP 降级与跨源，最多 10 跳），拒绝前清除自定义/秘密头且不把目标 URL 写入错误；请求 context 带账号/会话作用域；错误不包含秘密或响应正文 |
| `state` | `op`（`set/delete/increment`）、`scope`（`chat` 默认/`account`）、`key` 模板、`set` 的 `value` 模板、`increment` 的 `delta`（默认 1）、可选 `ttl` | 使用版本化键与账号作用域 `state.Store`；键渲染后限制为 `[A-Za-z0-9_.:-]{1,256}`；`increment` 通过有界 CAS 重试循环原子读取并写回，带 `ttl` 时使用原子 `CASWithTTL` 刷新过期时间，冲突耗尽返回明确错误，目标值非整数时返回错误且不修改原值 |
| `egress` | `text` 模板、可选 `kind`（默认 `notice`）、`chat_id`/`user_id` 模板、可选 `permission` | 通过注入的 `Services["egress"]` 发布合成标准 `event.Event`（账号/平台/会话/发送者作用域）；未注入即为动作失败，不静默回退为消息发送；显式空 `chat_id`/`user_id` 编译为空模板并渲染为空值，不回落事件会话/发送者，`chat_id` 渲染为空时按动作错误处理 |

### 4.1 非阻塞与死信策略

- 动作失败、目标服务不可用、权限拒绝、动作/规则超时都不会向 `engine.Process` 返回错误；
  spool、outbox、effect 队列与其它插件保持健康。
- `dead_letter: true`（默认）时，失败动作写入**有界内存诊断环**（`DeadLetterLimit`，默认 64），
  包含时间、规则 ID、动作类型/下标、事件 ID、状态与**脱敏后的错误文本**；不写消息正文或秘密。
- 每个动作失败在审计中记录 `workflow.action`（`rule_id`/`action_type`/`action_index`/`status`，
  失败附带脱敏 `error`）；每条规则记录 `workflow.rule`（`rule_id`/`trigger`/`status`）。
- 持久可靠投递仍由标准 effect/outbox 与 handler DLQ 负责；工作流死信环只做诊断，不替代 outbox。

### 4.2 模板字段的显式空值与省略（#690）

- 配置校验阶段编译所有模板字段，文档编译阶段按字段是否显式出现（含 `""`）保留非 nil
  模板；显式空字符串渲染为 `""`，不再因 `raw == ""` 被静默丢弃为“未配置”。只有省略字段
  （或 `null`）才走默认/跳过分支。secret:// 引用头保持原有字面量解析，不在此列。
- 必填模板（`reply`/`send`/`egress` 的 `text`、`ai.prompt`、`http.url`、`fsm.state`、
  `state.key`、`text.pattern`/`expr` 等）为空字符串时仍在配置校验阶段按精确字段路径拒绝。
- 可选模板的保留语义：
  - `fsm.data` 键存在即编译该值（含 `""`），执行时渲染并写入会话空字符串；省略键/整个 `data` 不写入。
  - `text.value` 显式 `""` 比较渲染后的空字符串，不回落事件正文；省略/`null` 才使用默认事件正文。
  - `egress.chat_id`/`user_id` 显式 `""` 渲染为空，不回落事件会话/发送者；`send.chat_id` 仍要求非空。
  - `ai.system`、`http.body`、`http.headers` 值、`state.value`（`delete`/`increment`，执行期不读取）
    与 `timer.chat_id` 的显式 `""` 均编译为空模板并渲染为空；`state` 的 `set` 仍要求非空
    `value` 模板（显式 `""` 按 `rules[i].actions[j].value` 拒绝）。
  - `command.args` 中的空字符串继续保留为精确空参数（#611）。

## 5. 模板与表达式

模板语法为 Go `text/template` 的安全子集，数据只含纯 map/切片/标量：

```text
.event.{id,dedup_key,native_id,kind,tenant,platform,account,occurred_at,received_at,chat,sender,content}
.content / .kind / .platform / .chat / .user / .sender / .account / .account_key
.rule.id / .now / .now_unix / .command / .args
```

- 允许函数（模板与表达式共用）：
  `upper`、`lower`、`trim`、`trimPrefix`、`trimSuffix`、`replace`、`split`、`join`、
  `contains`、`hasPrefix`、`hasSuffix`、`in`、`len`、`default`、`coalesce`、
  `add`、`sub`、`mul`、`div`、`mod`、`min`、`max`、`atoi`、`string`、`toJSON`、`sha256`。
- 函数语义：`default fallback value`（或 `default("fallback", value)`）在 `value` 为真值时返回 `value`，
  否则返回 `fallback`；`coalesce` 返回第一个真值参数。
- 模板允许安全内建：`and/or/not/eq/ne/lt/le/gt/ge/len/index/slice/print/printf/println/html/js/urlquery`；
  禁止 `call`、`template`、`define`、`block` 与任何未注册函数（`env`、`exec`、`readFile` 等不可用）。
- 表达式语法（`condition.type: expression`）：点路径（`.content`、`.user.id`）、字符串/数字/布尔、
  函数调用 `contains(lower(.content), "x")`、比较/算术、`and/or/not`、`in`、三元不需要（用条件组合）；
  结果按真值判断。
- 限制：
  - 模板源码 ≤ `max_template_bytes`；
  - 输出 ≤ `max_output_bytes`（模板写入与函数返回值均检查）；
  - 求值步数 ≤ `max_expression_steps`（每次函数调用/表达式节点计数）；
  - 求值受规则 context 取消与 `rule_timeout` 截止时间约束；
  - 模板不存在字符串拼接/编译执行路径，数据中无 time/函数对象、无配置秘密。
- 配置校验阶段编译所有模板/正则/表达式：语法错误、未知函数、`call`/`template` 等立即按路径失败。
- 秘密不进入模板数据：`secrets` 只在 HTTP 头 `secret://name` 解析时读取；含秘密引用的头值
  禁止同时写 `{{ ... }}`，避免事件输入动态拼出秘密引用名。

## 6. 执行限制与安全护栏

- **规则超时**：`rule_timeout`（默认 5s，最大 30s）按注入时钟计时；超时取消该规则 context、
  停止动作 goroutine，记录 `failures`/`timeouts` 指标与 `workflow.rule` 状态 `timeout`，
  并停止该事件后续规则。
- **每事件动作预算**：`max_actions_per_event` 跨同一事件的所有规则共享；耗尽后记录
  `limits{kind=actions_per_event}` 并停止执行后续动作/规则。
- **并发上限**：`max_concurrency` 通过可动态调容量的信号量限制同时在途的规则执行；
  达到上限时等待并记录 `limits{kind=concurrency}`。
- **递归/循环护栏**：`max_depth` 限制嵌套调用深度；规则已在活动调用栈中或命令动作合成的
  旁路事件再次进入工作流时不会重复触发；触发护栏记录 `limits{kind=recursion|loop}`。
- **幂等/双重执行防护**：workflow matcher 通过 `middleware.Dedup`（隔离/账号 state，
  namespace `workflow-dedup`）去重，并在规则执行前用内存原子 claim 再次去重；同一事件
  `DedupKey` 并发或重复投递只执行一次。`dedup_ttl` 控制持久去重窗口（默认 24h）。
- **作用域隔离**：状态键带版本与 chat/account 作用域；AI/HTTP/egress 请求 context 携带
  `workflow.Scope`（账号/会话/用户/事件/规则 ID），请求/事件本身携带账号/会话字段。

## 7. 审计、指标与命令

- 审计（`Context.Audit` / auditlog 插件）：
  - `workflow.rule`：`{rule_id, trigger, status}`，失败时附脱敏 `error`；
  - `workflow.action`：`{rule_id, action_type, action_index, status}`，失败时附脱敏 `error`；
  - `workflow.limit`：`{rule_id, kind, status:"limit"}`。
  - 审计 `Content` 为空，不记录渲染后的消息、Prompt、HTTP 响应或秘密。
- Prometheus 插件指标（通过 `plugin.Context.Metrics` 注册，命名空间
  `remilia_v2_plugin_workflow_`）：
  - `runs_total{rule}`、`failures_total{rule}`、`limits_total{kind}`、`actions_total{action}`、
    `dead_letters_total`。
- 管理命令（仅在配置了规则时注册，需 admin）：

```text
/workflow status   # 规则数、dry-run/离线状态、死信/计划/执行计数
/workflow report   # 输出最近 dry-run/离线计划报告 JSON（已脱敏，截断 3500 字节）
```

## 8. Hot reload 与生命周期

- 插件实现 `Descriptor.Reload`（原地重载）与公开方法 `Plugin.ApplyConfig(raw)`：
  1. 先完整执行 `ParseConfig`（含路径校验与模板/表达式/正则编译）；失败直接返回错误，
     旧规则与旧定时器不变，并把脱敏后的校验错误保留到 `LastValidationErrors()`/dry-run 报告；
  2. 同步定时器：先移除 `workflow/` 前缀任务，再按新文档注册；注册失败恢复旧定时器并返回错误；使用 durable scheduler 时同名重新注册会清除旧的 canceled/removed 终态并按当前定义重新激活，重载/停用启用/优雅重启后定时器继续触发；
  3. 原子替换执行器文档指针（并发事件读取不可变快照，执行模式与规则均绑定到该快照，不会看到半套规则或切换模式），同步并发上限、
     限流配置并清空 dry-run 预览/计划/事件规则去重 claim；
  4. 新配置引入 matcher/命令/指标时在 Host 的内联重载注册代次内注册；Host 回滚会移除失败尝试。
- `plugin.Host.ReloadPlugin` 在内联 Reload 前会重新执行 ConfigSchema + `ValidateConfig`；
  校验失败时保留旧实例与旧规则。重复重载同一文档不重复注册 matcher/命令/定时器。
- 配置监听器/写 API（`cmd/remilia`）在应用前执行 `ValidatePluginConfigs`（含工作流深层
  校验），发现 `plugins.workflow` 变化时调用 `AccountManager.ReloadPluginConfig`，向每个
  账号 Host 原子重放新规则；失败时拒绝整份配置并回滚已成功账号，旧规则继续工作。
- 停用/卸载/关闭（`Host.DisablePlugin`、`Teardown`/`Close`）：
  - 关闭 lifecycle context，取消规则超时/动作与在途定时任务；
  - 移除 `workflow/` 定时任务与 matcher 分组（Host 同时清理注册代次与 scheduler 前缀）；
  - 等待 handler 计数与执行器规则 goroutine（`Wait`）退出，不留下孤儿订阅/handler/goroutine。
- `max_concurrency` 与规则文档在重载后的新事件立即生效；事件 matcher 的优先级/中间件
  链属于首次注册的 matcher，修改顶层 `priority`/`dedup_ttl` 需要重启或 Host 重新 Setup。

## 9. Dry-run、离线回放与报告

- `dry_run: true` 或插件服务 `plugin.ServiceOffline`（`remilia-replay` 离线账号自动注入）
  会强制进入无副作用预览模式：
  - `reply`/`send` 不调用 emitter；`http` 不发起请求；`ai` 不调用服务；`command` 不嵌套
    Engine.Process；`fsm` 不读写会话；`egress` 不发布；
  - `state` 写入进入隔离 `PreviewStore`（读取回落到基础 store，写入只写 overlay 并记录差异），
    结束后不提交到真实 state；
    - 预览层维护追加式变更日志：每次成功写入（含重复写入相同值，记录 `Before == After`）追加一条
      `StateDiff`，删除当前不存在的键不记录；`Mark()`/`DiffsFrom(mark)` 是稳定游标，后续规则或
      写入不会改写更早计划。
    - 每个 `PlanRecord.state_diffs` 按该规则动作顺序包含其全部变更事件；`PreviewStore.Diffs()`
      仍返回按 key 首次变更顺序的聚合视图（首次 `Before` 与最终 `After`/`Op`），`Reset`/重载会
      清空 overlay、变更日志与聚合差异；报告输出仍应用秘密脱敏与长度截断；
  - `rate` 使用隔离限流状态；秘密不解析到请求、报告只包含头名与布尔标记。
  - `state increment` 在预览层复用同一 CAS 重试语义，只写 overlay 并报告逐次预期值，不写入基础 store。
  - `ResetReport` 同时清空计划、校验错误、预览层（含 middleware dedup 的 dry-run claim）、限流状态与执行器事件规则去重 claim，因此同一事件/规则可在 reset 后重新预览并与首次运行一致；同一次预览运行内重复事件仍按 `dedup_ttl` 抑制，`Install`/热重载也清理这些运行期 claim。
- 报告 schema `remilia.workflow.report/v1` 包含规则数、逐事件/规则 `PlanRecord`
  （匹配规则、条件结果、计划动作状态/摘要、状态差异 `state_diffs`、脱敏错误），
  以及 `Stats` 计数。`workflow.ValidateReport(raw, prefix)` 可在不加载插件时返回带路径的
  `validation_errors` 报告；插件最近一次失败重载的校验错误也会出现在 `DryRunReport()`。
- `remilia-replay` 报告新增可选 `workflow` 字段（`internal/replay.Report.Workflow`），
  在离线回放时收集事件与虚拟时钟定时器产生的计划；未配置 workflow 规则时省略该字段，
  保持旧报告字节兼容。确定性回放（`-deterministic`）下计划时间使用虚拟时钟，跨时区/重复
  运行报告字节一致。

## 10. 兼容性

- 新增公共包 `workflow/`、内置插件 `builtin/workflow`、`plugin.Descriptor.ValidateConfig`
  可选钩子与 `internal/replay.Report.Workflow` 附加字段；不修改 Event/Effect wire、命令解析、
  既有插件配置或 engine 契约。
- 未配置 `plugins.workflow` 时不注册 matcher/命令/定时器，不写入状态；既有
  `customcommands`、`autoresponder` 与其它插件行为保持不变。
- 配置示例见 `config.example.yaml` 的 `plugins.workflow` 注释段；迁移/回归测试与变异验证
  证据见 `docs/v2/mutation-validation.md`（#440 行）与测试：
  `go test -count=1 -race ./workflow ./builtin/workflow ./internal/replay ./plugin ./cmd/remilia`。
