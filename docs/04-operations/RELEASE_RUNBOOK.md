# v2 发布 runbook（framework / distribution / nightly）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）

本文对应 #245 的发布流水线。两条发布线共用版本模型，但 tag、工作流和产物不同；
版本规则见 [41 — v2 版本模型](../notes/41-v2-versioning.md)。

## 1. 发布线一览

| 发布线 | tag | 工作流 | 产物 | `latest` |
|---|---|---|---|---|
| Framework | `v2.x.y`、`v2.x.y-beta.N`、`v2.x.y-rc.N` | `release-framework.yml` | 仅 GitHub Release 说明；**不构建二进制/镜像** | 永不更新 |
| Distribution | `remilia-v2.x.y`、`remilia-v2.x.y-beta.N`、`remilia-v2.x.y-rc.N` | `release-distribution.yml` | `remilia`、`remilia-dlq`、`remilia-import` 归档、checksums、GHCR 镜像、attestation | 仅 stable |
| Nightly | `remilia-v2.x.y-nightly.YYYYMMDD` | `nightly.yml` | 可下载 snapshot（artifact 名即版本名） | 无 Release |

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

## 3. 标准发布顺序

1. **先准备 CHANGELOG**。在 `CHANGELOG.md` 增加段落；首次发布可以继续用
   `## Unreleased（remilia v2.0.0 / framework v2.0.0）` 同时承载两条版本线。
   稳定版缺失对应段落时发布会在 validate 阶段失败；RC/beta 才会回退到 GitHub 自动生成的 notes。
2. **提交并推送 `master`**。发布 tag 必须指向已合并的提交。
3. **切 framework tag**：

   ```bash
   git tag -a v2.0.0 -m "framework v2.0.0"
   git push origin v2.0.0
   ```

   `release-framework.yml` 只创建/更新 GitHub Release 说明，始终 `--latest=false`，
   不会构建二进制，也不会覆盖 distribution 的 `latest`。

4. **切 distribution tag**。必须与 framework tag 处于同一提交，或之后只改过 `builtin/`、`cmd/`：

   ```bash
   git tag -a remilia-v2.0.0 -m "remilia v2.0.0"
   git push origin remilia-v2.0.0
   ```

   工作流会先跑 framework preflight；失败时必须先切新的 framework tag，再移动/重切 distribution tag。

5. **本地预检**（可选，但推荐在推 tag 前执行）：

   ```bash
   node scripts/check-release-tags.mjs --tag remilia-v2.0.0
   make release-check TAG=remilia-v2.0.0
   ```

6. **观察工作流**：`validate` → `goreleaser` → attestation → `gh release create`。
   发布完成后核验版本注入（见第 6 节）。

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
nightly = remilia-v<latest-stable-framework-tag>-nightly.<UTC YYYYMMDD>
```

- base 取最新的 stable `v2.x.y` tag；还没有 stable framework tag 时才读取 `version.json.framework` 兜底。
- 绝不从 `v1.*` tag 或 `git describe` 推导，也不会生成 `v1.*` 版本。
- snapshot 不构建镜像、不创建 GitHub Release；artifact 名就是版本名，例如
  `remilia-v2.0.0-nightly.20261213`，内含 `dist/nightly-version.txt`。

## 8. Dry run

Distribution：

1. Actions → **Release (distribution)** → Run workflow；
2. 输入 distribution tag（可以是尚未创建的 `remilia-v2.0.0-rc.1`），保持 `dry_run=true`；
3. 工作流从触发分支（默认分支）checkout，校验 tag 正则、版本、CHANGELOG 与
   framework 预检；dry run 不要求 tag 已存在，也跳过 tag 祖先检查；
4. 执行 GoReleaser 构建（`--skip=publish,docker,announce`），跳过 release、Docker 与
   attestation，上传 `<tag>-dry-run` artifact；
5. 把 run URL 记录到发布 issue/PR。验收 #245 需要一条这样的记录。

Framework dry run：Actions → **Release (framework)**，输入 tag，保持 `dry_run=true`；
只校验 tag 与 CHANGELOG，不创建/更新 Release。尚未创建的 tag 同样允许试运行。

Fork 运行会被自动强制为 dry-run，可用来演练同一套 guard 和预检逻辑。

## 9. 相关

- [v2 版本模型](../notes/41-v2-versioning.md)
- [v2 运维与故障排查](../02-user-guides/V2_TROUBLESHOOTING.md)
- [发布工作流：framework](https://github.com/KomeiDiSanXian/remilia/blob/master/.github/workflows/release-framework.yml)
- [发布工作流：distribution](https://github.com/KomeiDiSanXian/remilia/blob/master/.github/workflows/release-distribution.yml)
