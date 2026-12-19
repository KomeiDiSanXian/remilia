# 自更新与回滚（updater）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）

本文对应 #242：把 v1 的 updater 插件移植到 v2。v2 通过 GoReleaser 产出
`remilia_<OS>_<arch>.tar.gz|zip`、`checksums.txt` 与 GitHub artifact attestation；
updater 在节点上自动完成 **检查 → 下载 → 校验 → 分阶段替换 → 重启 → 失败回滚**，
不再需要人工替换二进制。

> 自更新是**节点级**操作：替换的是整个 `remilia` 进程的二进制，会重启该节点上的
> 所有账号。命令入口按账号权限控制；多账号同时触发时由 `updater.lock` 互斥。

## 1. 命令

所有子命令都需要账号级 `admin` 权限，或自定义角色授予 `updater.manage`。
成功/失败都会写入结构化审计：

| 命令 | 说明 | 审计 action |
|---|---|---|
| `/update check` | 检查当前 channel 是否有更高版本 | `updater.check` |
| `/update status` | 查看版本、channel、校验策略、待确认更新、备份与最近记录 | — |
| `/update apply` | 下载并校验，写入 `<exe>.new` 与 `pending.json`，拉起重启器 | `updater.apply` |
| `/update rollback` | 用最近一次成功版本的备份替换当前二进制并重启 | `updater.rollback` |

聊天中没有 `--force`：同版本重装会被拒绝；降级只能通过配置
`plugins.updater.allow_downgrade: true` 显式开启。

## 2. 配置

```yaml
plugins:
  updater:
    repo: "KomeiDiSanXian/remilia"
    channel: stable            # stable | rc | beta
    api_base: "https://api.github.com"
    allow_prerelease: false    # true 时忽略 channel 的预发布限制
    allow_downgrade: false     # true 时允许 apply 安装更低版本
    checksum: true             # 必须通过 checksums.txt 的 sha256
    attestation_command: ""    # 如 "gh"；非空时必须通过 provenance 校验
    api_token: ""              # 可选 GitHub API Bearer token；支持 secret 引用，不写日志/审计
    data_dir: ""               # 默认 data/<tenant>/<platform>/<account>/updater
    restart_args: []           # 默认沿用当前进程 os.Args[1:]
    boot_grace: 60s            # 新进程启动确认宽限
```

| 键 | 默认 | 说明 |
|---|---|---|
| `repo` | `KomeiDiSanXian/remilia` | GitHub 仓库，必须是 `owner/repo` |
| `channel` | `stable` | 发布通道，见第 3 节 |
| `api_base` | `https://api.github.com` | GitHub API 根地址；只有回环地址允许 `http://`（本地镜像/测试） |
| `allow_prerelease` | `false` | 强制接受任意预发布版（覆盖 channel 限制） |
| `allow_downgrade` | `false` | 允许安装低于当前 distribution 版本的 Release |
| `checksum` | `true` | 要求 `checksums.txt` 中存在当前资产且 sha256 匹配 |
| `attestation_command` | 空 | 来源校验命令；执行 `<cmd> attestation verify <file> --repo <repo>` |
| `api_token` | 空 | 可选 GitHub API Bearer token（`Authorization: Bearer`）；支持 `secret:` 引用，不写入日志/错误/审计；轮换/变更需重启 |
| `data_dir` | 账号 data 目录 | `pending.json`、`update-failed`、重启器脚本/日志所在目录 |
| `restart_args` | 空 | 重启新进程的参数；空表示沿用当前参数。建议使用绝对配置路径 |
| `boot_grace` | `60s` | 新进程启动后等待多久再判定成功/失败 |

`attestation_command` 按空白切分（第一个 token 是可执行文件，其余是前缀参数）；
可执行文件路径含空格时请使用 PATH 中的命令或包装脚本。

配置校验会拒绝以下组合：- `channel` 不是 `stable|rc|beta`；
- `repo` 不是合法 `owner/repo`；
- `api_base` 使用非回环 `http://`；
- `checksum: false` 且 `attestation_command` 为空（至少保留一种来源校验）；
- `boot_grace` 为负；
- Windows 下 `restart_args` 包含双引号，或任意平台包含换行/NUL。

## 3. 通道与版本策略

Release tag 必须形如：

```text
remilia-v2.x.y
remilia-v2.x.y-rc.N
remilia-v2.x.y-beta.N
```

framework tag（`v2.x.y`）、`draft` Release、主版本低于 2 的 tag 都不参与选择。
GitHub 的 "latest release" 不能直接使用：它可能是 framework tag，因此 updater
分页列出 Release 后按 semver 选最高版本。

| channel | 接受 |
|---|---|
| `stable` | 只接受正式版 |
| `rc` | 正式版 + 首个预发布标识为 `rc` 的版本 |
| `beta` | 正式版 + 所有预发布版 |

- `allow_prerelease: true` 会绕过上表，接受任意预发布版。
- GitHub 标记为 `prerelease` 但 tag 没有预发布后缀的 Release，在 `stable` 下仍会被拒绝。
- 当前 distribution 版本高于目标时默认拒绝；`allow_downgrade: true` 才允许。
- 目标与当前相同会拒绝（避免无意义的替换与重启）。
- 本地构建的 distribution 版本为 `dev`，无法比较时视为“可安装”，由 operator 自行确认。

## 4. 信任模型

updater 的默认信任链是 **HTTPS + checksums.txt + 可选 attestation**：

1. **HTTPS**：API 与资产下载要求初始 URL 以及**每一次重定向跳**都是 HTTPS；
   `https → http → https` 这类明文中间跳会在发出下一跳请求前被拒绝，`https → https`
   正常跟随。只有显式把 `api_base` 配成回环 `http://127.0.0.1:...`（本地镜像/测试）
   才关闭该检查。
2. **checksums.txt（基线）**：Release 必须包含 `checksums.txt`，且其中必须有当前
   平台资产名；下载后必须匹配 sha256。缺失 checksums、缺少条目或哈希不匹配都会
   在替换前中止。checksums 能发现传输损坏、错误平台/错误资产，但它与归档来自同一
   发布通道，不能单独证明发布者身份。
3. **attestation（来源）**：设置 `attestation_command: "gh"` 后，还会执行
   `gh attestation verify <archive> --repo KomeiDiSanXian/remilia`。命令不存在、退出
   非零或没有 attestation 都会拒绝。GitHub Actions 的 `actions/attest@v4` 证明归档
   由该仓库的发布工作流构建；它仍然信任 GitHub 与仓库维护者。
4. **校验时机**：全部校验在写入 `<exe>.new` 之前完成；校验失败不会触碰正在运行的
   二进制、不会写 pending 标记。

`checksum: false` 只允许与 `attestation_command` 同时使用；两者都关闭的配置会在
插件 Setup 阶段失败。**不建议关闭 checksum**：attestation 证明来源，checksums 证明
你下载到的字节与发布资产一致。

## 5. 更新流程与文件

一次成功的 `/update apply`：

1. 获取 channel 下最高 Release，拒绝降级/同版本；
2. 下载 `checksums.txt` 与当前平台归档到 `data_dir/update-*`；
3. 校验 sha256 / attestation，解压出 `remilia`（Windows 为 `remilia.exe`）；
4. 复制到 `<exe>.new`，写入 `pending.json`：
   ```json
   {"from":"2.0.0","to":"2.1.0","backup":".../remilia.bak-2.0.0",
    "new":".../remilia.new","pid":1234,"started_at":"...","attempts":1}
   ```
5. 生成平台重启器脚本并以分离进程启动（Unix `sh`，Windows `cmd /c`），随后请求
   进程优雅退出；
6. 重启器等旧 PID 退出后执行两步改名：
   `exe → exe.bak-<from>`，`exe.new → exe`，再用相同工作目录/参数启动新进程；
7. 重启器等待 `boot_grace`：
   - 子进程仍存活：退出，等待新进程的 updater 在 Setup 中确认并删除 `updater.lock`；
   - 子进程已退出：把当前 exe 改名为 `.failed`，恢复 `.bak`，写 `update-failed`，
     再启动旧二进制；
8. 新进程的 updater 在 Setup 中读取 `pending.json`：
   - 运行版本等于 `to`：确认成功，清理标记，写 `last_good` 与成功 history；
   - 版本不同且（标记已超过 `boot_grace`，或 `new` 已消失表示替换已完成）：
     恢复 `.bak` 到 exe，记录失败 history；
   - 版本不同但仍在宽限内且 `new` 仍在：留给重启器，不做处理；
9. 历史备份最多保留 3 个；`last_good` 对应的备份优先用于回滚。

任何阶段失败都会保持当前二进制可用：校验失败/下载失败/解压失败/暂存失败不会
改写 exe；重启器启动失败会删除 `.new` 与 pending；启动失败由重启器恢复备份。

## 6. 回滚

```text
/update rollback
```

- 优先选择 `state` 中 `updater/last_good` 对应的 `<exe>.bak-<version>`；
  没有匹配时选择最高 semver 的备份（排除当前版本）。
- 回滚与更新共用同一 pending/重启器协议：旧备份作为 `new`，当前二进制保存为
  `<exe>.bak-<current>`；因此回滚后仍可再次 `/update apply` 升级。
- 回滚成功后 `last_good` 更新为回滚目标，history 记录 `rollback`。
- 没有备份时返回“没有可用的回滚备份”，不修改任何文件。

## 7. 离线安装

无法访问 GitHub 时，`/update check` 会返回可操作的网络/离线提示；按以下步骤手动安装：

1. 从 Release 页面下载当前平台归档与 `checksums.txt`；
2. 校验：
   ```bash
   sha256sum --ignore-missing -c checksums.txt
   # 或
   gh attestation verify remilia_Linux_x86_64.tar.gz --repo KomeiDiSanXian/remilia
   ```
3. 停止服务（systemd / 服务管理器 / 前台进程）；
4. 解压并把 `remilia`（Windows `remilia.exe`）替换到原路径；保留 `config.v2.yaml`
   与 `data/`，不要指向 v1 的 `data/`；
5. 启动并确认 `remilia --version` 同时输出 distribution/framework 两条版本线；
6. 需要回退时把旧二进制换回，或把替换前的文件保存为
   `<exe>.bak-<version>` 后使用 `/update rollback`。

离线镜像可通过 `api_base: "http://127.0.0.1:8080"` 指向本地 GitHub API 兼容服务；
非回环地址必须使用 HTTPS。

## 8. drain 与容器

- **drain（#236）**：updater 支持 `Context.Services["draining"]`（`bool` 或
  `func() bool`）或 `drain_check`。为 true 时 `/update apply` 与 `/update rollback`
  都会拒绝，避免账号/节点在迁移、租约交接期间重启。`cmd/remilia` 已注入该服务：
  任一账号处于 `draining` 时返回 true。drain 步骤见 `docs/04-operations/DRAIN.md`。
- **容器**：容器内替换二进制会在重建容器后丢失，且镜像才是部署单元。请使用
  `docker pull` / `docker compose pull` 更新镜像；不要在容器内使用 `/update apply`。
- **离线回放**：`remilia-replay` 注入 `offline=true`，所有 `/update` 子命令都会被
  拒绝，避免回放历史事件时访问网络或修改二进制。
- **Windows 服务**：重启器以分离 `cmd` 进程运行。若使用 NSSM/SCM 包装，建议由服务
  管理器负责重启，并确认服务账户对 exe 同目录有写权限。`restart_args` 建议使用绝对
  配置路径；脚本会保持当前工作目录。
- **多实例**：`tasklist` 的 Windows 存活检查按镜像名匹配；同一 exe 名多实例运行时
  可能误判。自更新要求一个节点只运行一个实例。

## 9. 状态与文件

| 位置 | 内容 |
|---|---|
| `<data_dir>/pending.json` | 待确认更新；由旧进程写入、新进程消费 |
| `<data_dir>/update-failed` | 重启器启动失败标记；下次 Setup 写入失败 history 并删除 |
| `<data_dir>/restart-*.sh / restart-*.cmd` | 重启器脚本；执行后自删，失败残留可人工删除 |
| `<data_dir>/restarter.log` | 重启器 stdout/stderr |
| `<exe>.new` | 已校验、待替换的新二进制 |
| `<exe>.bak-<version>` | 旧版本备份（最多 3 个） |
| `<exe>.failed` | 启动失败的新二进制；Go 回滚路径会删除，重启器路径可能保留到下次替换 |
| `<exe>.updater.lock` | 更新互斥锁（记录 PID/时间；PID 退出后视为陈旧） |
| state `updater/last_good` | 最近一次成功运行的版本 |
| state `updater/history` | 有界更新历史（最多 20 条） |
| state `updater/last_check` | 最近一次检查的版本/时间/channel |

## 10. 故障排查

- **`/update status` 显示待确认更新一直存在**：检查 `pending.json` 的 `started_at`、
  `to` 与当前版本。若进程在宽限内尚未重启，等待重启器；若已超过宽限，重启进程会让
  Setup 自动恢复备份。确认不再需要回滚后可删除 `pending.json` 与 `updater.lock`。
- **`updater.lock` 阻止更新**：锁记录 PID；PID 已退出时下一次 apply/Setup 会自动清理。
  确认无更新进程后也可手动删除。
- **`update-failed`**：表示重启器判定新进程在 `boot_grace` 内退出并已恢复旧二进制；
  下次启动会写入失败 history。若旧进程仍未启动，手动启动 exe。
- **attestation 失败**：确认 `gh` 已安装、已登录/有 token、`--repo` 可访问；没有
  attestation 的 Release 会被拒绝，这是预期行为。
- **GitHub API 限流**：匿名 API 每小时 60 次；稍后重试或配置代理/镜像。
- **更新后数据文件被占用**：自更新要求旧进程完全退出。Windows 上重启器会等待 PID
  退出并短暂宽限；如果仍失败，检查是否有其他实例或服务管理器在同时启动进程。

## 11. 测试与审计

- 更新/回滚/检查都会写 `auditlog`；`/update status` 只读，不写审计。
- 单元测试覆盖 channel 选择、分页、降级策略、checksum/attestation 拒绝、暂存失败
  清理、pending 确认/宽限/回滚、权限与审计、drain/offline 保护；测试不访问真实
  GitHub、不启动真实进程。
