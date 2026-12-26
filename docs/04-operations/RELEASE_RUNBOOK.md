# v2 发布 runbook（framework / distribution / nightly）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）

本文对应 #245 的发布流水线。两条发布线共用版本模型，但 tag、工作流和产物不同；
版本规则见 [41 — v2 版本模型](../notes/41-v2-versioning.md)，预发布数据边界与 v1 迁移兼容见
[v2 预发布兼容性策略](../v2/pre-release-compatibility.md)。

## 1. 发布线一览

| 发布线 | tag | 工作流 | 产物 | `latest` |
|---|---|---|---|---|
| Framework | `v2.x.y`、`v2.x.y-beta.N`、`v2.x.y-rc.N` | `release-framework.yml` | 仅 GitHub Release 说明；**不构建二进制/镜像** | 永不更新 |
| Distribution | `remilia-v2.x.y`、`remilia-v2.x.y-beta.N`、`remilia-v2.x.y-rc.N` | `release-distribution.yml` | `remilia`、`remilia-dlq`、`remilia-import`、`remilia-replay` 归档、checksums、GHCR 镜像、attestation | 仅 stable |
| Nightly snapshot | `remilia-v2.x.y-nightly.YYYYMMDD` | `nightly.yml` | 可下载 snapshot（artifact 名即版本名） | 无 Release |
| Nightly tests | 不发布版本（每天 01:00 UTC 对默认分支运行） | `nightly-tests.yml` | 全量/chaos/fuzz/benchmark 结果与 `nightly-summary.json` artifact（保留 90 天） | 无 Release |

Docker 镜像：`ghcr.io/komeidisanxian/remilia`。

## 2. Tag guard

两个发布工作流都先做显式正则校验，再检查 tag commit 是否为默认分支（主仓库为 `origin/master`）的祖先：

```text
framework:    ^v2\.[0-9]+\.[0-9]+(-(beta|rc)\.[0-9]+)?$
distribution: ^remilia-v2\.[0-9]+\.[0-9]+(-(beta|rc)\.[0-9]+)?$
nightly:      ^remilia-v2\.[0-9]+\.[0-9]+-nightly\.[0-9]{8}$
```

- `v1.*` 已冻结：`release-framework.yml` 只监听 `v2.*`，`release-distribution.yml` 的 guard 会拒绝任何 `v1` tag。
- 触发 tag 的提交必须已经在 `master` 上；维护分支上的 hotfix tag 不会发布。
- `release-distribution.yml` 的 `push` 监听 `remilia-v*`，但 guard 只接受 `remilia-v2.x.y`。
- 主仓库（`KomeiDiSanXian/remilia`）的 tag push 直接发布；`workflow_dispatch` 默认 `dry_run=true`，只有显式 `dry_run=false` 才发布。fork 运行会被强制为 dry-run。

### 2.1 Tagged commit CI 门禁与 release verification

两个发布工作流的 `validate` job（framework 同名 validate job）都会先运行 `scripts/check-release-ci.mjs`：

- 被发布 tag 指向的提交必须在默认分支（主仓库为 `origin/master`）存在成功的 `ci.yml` push run，且必需 job（fmt、vet、lint、conformance、test、windows、release-config、guardrails、makefile、docker-build、build）全部成功；publish 模式缺少成功 run 或任一必需 job 未成功都会直接失败，不会继续发布。
- `workflow_dispatch` 的 `dry_run=true`（包括尚不存在的合成 tag、fork 强制 dry-run）使用 dry-run 模式：无成功 CI run 或 API 不可用时只告警并输出 `ci_verified=false`，保留 #245 的 dry-run 试运行能力，但 summary 会明确标注未验证。
- 发布 job 通过 `needs: verify` 阻塞在 release verification 之后；`verify` 调用 `release-verify.yml` 执行第 8 节 checklist 并生成/校验 `release-evidence.json`，任一 checklist 步骤失败都不会进入发布/GoReleaser 发布动作。

## 3. 标准发布顺序

1. **先准备 CHANGELOG**。在 `CHANGELOG.md` 增加段落；首次发布可以继续用
   `## Unreleased（remilia v2.0.0 / framework v2.0.0）` 同时承载两条版本线。
   发布说明需链接预发布兼容性策略：beta/RC/nightly/dev 的 v2 数据格式在 2.0 前不保证兼容，
   仅 v1 数据迁移兼容路径保留。
   稳定版缺失对应段落时发布会在 validate 阶段失败；RC/beta 才会回退到 GitHub 自动生成的 notes。
   发布时工作流会把 tagged commit CI run、release verification workflow 与证据 artifact 链接追加到 CHANGELOG 派生的 Release notes（stable 的 notes 文件存在时）；建议在 CHANGELOG/Release issue 中同时链接高风险模块测试有效性证据（如 #406 记录）。
2. **提交并推送 `master`**。发布 tag 必须指向已合并的提交，且该提交的 `ci.yml` push run 已成功通过全部必需 job（发布 preflight 会校验）。
3. **切 framework tag**：

   ```bash
   git tag -a v2.0.0 -m "framework v2.0.0"
   git push origin v2.0.0
   ```

   `release-framework.yml` 依次执行 `validate` → `verify` → `framework` 发布；只创建/更新 GitHub Release 说明，始终 `--latest=false`，不会构建二进制，也不会覆盖 distribution 的 `latest`。

4. **切 distribution tag**。必须与 framework tag 处于同一提交，或之后只改过 `builtin/`、`cmd/`：

   ```bash
   git tag -a remilia-v2.0.0 -m "remilia v2.0.0"
   git push origin remilia-v2.0.0
   ```

   工作流会先跑 framework preflight；失败时必须先切新的 framework tag，再移动/重切 distribution tag。

5. **本地预检**（可选，但推荐在推 tag 前执行）：

   ```bash
   node scripts/check-release-metadata.mjs
   make release-metadata-check
   node scripts/check-release-tags.mjs --tag remilia-v2.0.0
   make release-check TAG=remilia-v2.0.0
   node scripts/check-release-ci.mjs --repo KomeiDiSanXian/remilia --tag remilia-v2.0.0 --mode dry-run
   ```

   `check-release-metadata.mjs`（`make release-metadata-check`）不依赖 git tag，可在 PR/合并前校验 `version.json`、CHANGELOG 的 framework/distribution release notes 段落、`.goreleaser.yaml` 四产物/镜像/ldflags、scaffold SDK 版本与 runbook 产物清单；CI `Release config` job 同样执行。

6. **观察工作流**：distribution 为 `validate` → `verify` → `goreleaser` → attestation → `gh release create`；framework 为 `validate` → `verify` → `framework`。
   发布完成后核验版本注入（见第 6 节），并确认 Release notes/summary 中已记录 tagged commit CI run 与 verification workflow/证据 artifact 链接。

## 4. Distribution preflight

规则：

- 优先使用精确 framework tag `v<distribution-version>`（例如 `remilia-v2.0.1` → `v2.0.1`）。
- 精确 tag 不存在时，使用同一 `major.minor` 的最新 stable framework tag
  （distribution patch 可以独立于 framework patch）。
- preflight 只把 framework-owned 路径（Go framework 包、`go.mod`/`go.sum` 等）视为
  阻塞变更；distribution/文档/CI 变更（`builtin/`、`cmd/`、`docs/`、`site/`、`deploy/`、
  `.github/`、`scripts/`、`CHANGELOG.md`、`README.md`、`Makefile`、`Dockerfile`、
  `.dockerignore`、`mkdocs.yml`、`requirements-docs.txt`、`config.example.yaml` 等）
  不阻塞 distribution tag。校验命令退出码 0（失败时输出阻塞的 framework 文件及退出码 4）：

  ```bash
  node scripts/check-release-tags.mjs --tag <distribution-tag>
  ```

- 完全没有 framework tag 时：stable distribution **失败**；RC/beta 允许跳过 diff 并给出警告
  （用于 framework 首个 tag 之前的预览）。
- 同一 minor 的 framework tag 不存在（例如 distribution `2.1.0` 但只有 `v2.0.0`）时，
  即使是 RC 也失败：先切 `v2.1.0`（或 `v2.1.0-rc.N`）。

失败时不要直接重跑；先确认 framework 代码是否需要新 tag：

```bash
# 1. 切 framework tag
git tag -a v2.1.0 -m "framework v2.1.0"
git push origin v2.1.0
# 2. 删除尚未发布成功的 distribution tag，重新切
git tag -d remilia-v2.1.0
git push origin :refs/tags/remilia-v2.1.0
git tag -a remilia-v2.1.0 -m "remilia v2.1.0"
git push origin remilia-v2.1.0
```

只有在 distribution release **尚未创建**时才允许移动/删除远端 tag；已发布的 tag 不可变，
请改用新的 patch 版本。

## 5. GoReleaser 与版本注入

GoReleaser OSS 不接受 `remilia-v*` 这种非 semver tag，`monorepo.tag_prefix` 又是 Pro 功能。
因此 distribution 工作流：

1. 在 runner 的 HEAD 创建临时 semver tag `v0.0.0-remilia-dist`，设置
   `GORELEASER_CURRENT_TAG` 只用于解析 git 状态；
2. 真实版本通过环境变量注入 `.goreleaser.yaml`：
   - `DISTRIBUTION_VERSION`（`2.0.1` / `2.0.1-rc.1`）
   - `DISTRIBUTION_MAJOR` / `DISTRIBUTION_MINOR`（stable 的 `v2` / `v2.0` tag）
   - `FRAMEWORK_VERSION`（`v2.0.0`）
   - `RELEASE_CHANNEL`（`stable` / `beta` / `rc`）
3. `.goreleaser.yaml` 设置 `release.disable: true`；GitHub Release 由 `gh` 在真实的
   `remilia-v*` tag 上创建并上传 `dist/` 产物。

镜像 tag：

| 通道 | 镜像 tag |
|---|---|
| distribution stable | `<version>`、`latest`、`v2`、`v2.0` |
| distribution beta/rc | `<version>` only |
| nightly | 不构建镜像（`dockers_v2.disable: "{{ .IsSnapshot }}"`） |

`latest` / `v2` / `v2.X` 和 GitHub Release 的 latest 都只由 stable distribution 更新；
framework release 始终以 `--latest=false` 创建，distribution RC 同样以 `--latest=false` 创建。

## 6. 版本核验

发布产物和运行中的进程都应同时暴露两条版本线：

```bash
./remilia --version
# remilia distribution_version=2.0.0 framework_version=v2.0.0 commit=... built=...

curl -s http://127.0.0.1:8090/healthz
# {"status":"ok",...,"distribution_version":"2.0.0","framework_version":"v2.0.0",...}

curl -s http://127.0.0.1:8090/metrics | grep remilia_v2_build_info
# remilia_v2_build_info{commit="...",distribution_version="2.0.0",framework_version="v2.0.0",node="...",version="2.0.0"} 1
```

启动日志同样输出 `distribution_version=` 与 `framework_version=`。
本地 `make build` 通过 `git describe --match` 注入 distribution tag 和最新 `v2.*` tag；
没有 distribution tag 时使用 `git describe --always` 的提交哈希，没有 framework tag 时回落到 `dev`。

## 7. Nightly

`nightly.yml` 每天 00:00 UTC 运行，也可以手动触发。版本显式计算：

```text
nightly = remilia-<latest-stable-framework-tag>-nightly.<UTC YYYYMMDD>
```

- base 取最新的 stable `v2.x.y` tag；还没有 stable framework tag 时才读取 `version.json.framework` 兜底。
- 绝不从 `v1.*` tag 或 `git describe` 推导，也不会生成 `v1.*` 版本。
- snapshot 不构建镜像、不创建 GitHub Release；artifact 名就是版本名，例如
  `remilia-v2.0.0-nightly.20261227`，内含 `dist/nightly-version.txt`。

### 7.1 夜间测试（nightly-tests.yml）

`nightly-tests.yml` 与 snapshot 构建分离，每天 01:00 UTC 及手动触发运行：

- `suite`：Redis/etcd services 下全量 `-race -shuffle=on -p 4` 测试与覆盖率证据，`--require-services` 保证服务测试未被跳过。
- `fault`：`./chaos/...` 重复 5 次、#333 runtime trace 重复 50 次、#343 Redis outbox 公平调度重复 100 次。
- `fuzz`：seed corpus 与 `scripts/fuzz-smoke.mjs` 短时 fuzz；当前没有 Fuzz 目标时记录 `status=no-targets`（表示未配置，不表示通过）。
- `benchmark`：执行 `go test -run '^$' -bench . -benchmem -count=1 ./...`，保留原始 `benchmarks.txt` 与 `benchmark-summary.json`。
- `report`：即使部分 job 失败也生成 `nightly-summary.json`（各 job 状态、测试/覆盖/fuzz/benchmark 摘要与失败频率基础数据）。

所有 nightly artifact（suite/fault/fuzz/benchmark/summary）保留 90 天；排查失败频率与性能趋势时从同一天或连续几天的 Actions run 下载 `nightly-summary` 与原始 artifact 做对比。nightly 失败应在 Release/Milestone 证据中记录失败场景、关联 Issue 与恢复结果，不能以 snapshot 构建成功替代夜间测试结论。

## 8. Release verification checklist 与证据

发布工作流在发布前调用 `release-verify.yml`（Redis/etcd services 已配置）执行以下 checklist；每一步成功后才生成 `release-evidence.json`：

| Checklist 项 | 执行内容 | 证据 artifact |
|---|---|---|
| `full-race-suite` | 全量 `-race -shuffle=on -p 4` + coverage + `--require-services` | `full-race-summary.json` |
| `platform-builds` | `go build ./...` 与 linux/amd64、linux/arm64、linux/arm、windows/amd64、darwin/amd64、darwin/arm64 四个发布二进制交叉构建 | `platform-builds.txt` |
| `state-backend-contract` | `./state/...` 契约测试（Memory/File/SQLite/Redis） | `state-summary.json` |
| `transport-conformance` | `./transport/conformance/...` 与 capability matrix 漂移检查 | `conformance-summary.json` |
| `recovery-migration` | `./cmd/remilia-import/...`、`./cmd/remilia-replay/...`、`./spool/wal/...`、`./chaos/...` | `recovery-migration-summary.json` |
| `backup-restore-compat` | `./backup/...`、`./state/migrate/...`、`./compat/...` 与 `./cmd/remilia` 的 backup/restore/migrate/plugin-scope 专项测试（`-race -shuffle=on`） | `backup-restore-compat-summary.json`、`backup-restore-compat-cli-summary.json` |
| `critical-e2e` | `./internal/app/...`、`./runtime/...`、`./engine/...`、`./control/...` | `critical-e2e-summary.json` |
| `high-risk` | State/Spool/Effect/Lease/Runtime/Plugin/Transport/AI/Identity/Interaction 高风险包 | `high-risk-summary.json` |
| `perf-regression` | 全仓 benchmark 基线捕获与机器可读摘要 | `benchmarks.txt`、`benchmark-summary.json` |
| `rollback` | updater 发布/回滚与 importer 回滚测试 | `rollback-summary.json` |

证据与自动化边界：

- `release-evidence.json` 记录 tag、kind、commit、CI run URL、verification workflow URL、每个 checklist 项的 status/commands/artifacts，并以 `release-evidence-<tag>` artifact 上传保留 90 天；`scripts/write-release-evidence.mjs` 生成前检查每个 checklist 项声明的 artifact 文件是否存在，`scripts/check-release-evidence.mjs` 校验必需项、命令/artifact 记录与 publish 模式的 CI 证据链接。发布 job 把 CI run、verification workflow 与 artifact 链接追加到 Release notes（以及步骤 summary）。
- 自动化只检查流程/证据完整性（必需 CI job、checklist 项、artifact 文件、命令记录、服务测试是否跳过），不解析测试源码、不用正则判断测试断言是否正确；测试行为正确性、高风险模块测试有效性证据（#406，目录与周期见 [变异与故障注入验证规范](../v2/mutation-validation.md)）与失败/回滚判断仍需代码审查与人工验收。每次 Release 前复核该目录中本版本涉及的高风险模块证据并在 Release/Milestone 记录链接。
- 性能回归采用趋势而不是单次绝对值硬阈值：release 捕获并保留 benchmark 基线 artifact，结合 nightly 历史趋势/同机对比评审；如确认回归，记录关联 Issue 与处理/回滚决定，不能仅凭单次机器抖动阻塞发布。
- 回滚验证覆盖 updater 的 `last_good` 备份/回滚与 importer 写入回滚测试；已发布 tag 不可变，发布后需要回滚时按版本模型切新 patch 或使用 `/update rollback`（见 [UPDATER.md](./UPDATER.md)），RC/beta 不更新 `latest`。发布证据在回滚/重发时更新记录。

## 9. Dry run

Distribution：

1. Actions → **Release (distribution)** → Run workflow；
2. 输入 distribution tag（可以是尚未创建的 `remilia-v2.0.0-rc.1`），保持 `dry_run=true`；
3. 工作流从触发分支（默认分支）checkout，校验 tag 正则、版本、CHANGELOG 与
   framework 预检；dry run 不要求 tag 已存在，也跳过 tag 祖先检查；CI 门禁使用 dry-run 软校验（未找到成功 run 时告警并记录 `ci_verified=false`，不阻塞合成 tag 演练）；
4. 执行 release verification（`verify`）与 `release-evidence.json` 证据生成（不发布），随后 GoReleaser 构建（`--skip=publish,docker,announce`），跳过 release、Docker 与
   attestation，上传 `<tag>-dry-run` artifact；
5. 把 run URL 记录到发布 issue/PR。验收 #245 需要一条这样的记录。

Framework dry run：Actions → **Release (framework)**，输入 tag，保持 `dry_run=true`；
校验 tag、CHANGELOG、CI 门禁软检查并运行 release verification，不创建/更新 Release。尚未创建的 tag 同样允许试运行。

Fork 运行会被自动强制为 dry-run，可用来演练同一套 guard 和预检逻辑。

## 10. 相关

- [v2 版本模型](../notes/41-v2-versioning.md)
- [v2 运维与故障排查](../02-user-guides/V2_TROUBLESHOOTING.md)
- [发布工作流：framework](https://github.com/KomeiDiSanXian/remilia/blob/master/.github/workflows/release-framework.yml)
- [发布工作流：distribution](https://github.com/KomeiDiSanXian/remilia/blob/master/.github/workflows/release-distribution.yml)
