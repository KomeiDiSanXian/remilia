// 发布 tag 解析、framework tag 选择和 CHANGELOG 段落选择的纯函数。
//
// 这些规则同时被 release-notes.mjs、check-release-tags.mjs 与单元测试使用，
// 避免工作流 YAML、发布脚本和文档各写一份 regex。两条发布线：
//
//   framework:    v2.x.y[-beta.N|-rc.N]       只打 tag / GitHub Release，不构建二进制
//   distribution: remilia-v2.x.y[-beta.N|-rc.N] 构建二进制与镜像
//   nightly:      remilia-v2.x.y-nightly.YYYYMMDD
//
// v1 tag 已冻结；脚本只识别 v1 用于给出明确错误，不参与 v2 发布。

export const REPO_URL = 'https://github.com/KomeiDiSanXian/remilia'

export const FRAMEWORK_TAG_RE = /^v(2)\.(\d+)\.(\d+)(?:-(beta|rc)\.(\d+))?$/
export const DISTRIBUTION_TAG_RE = /^remilia-v(2)\.(\d+)\.(\d+)(?:-(beta|rc)\.(\d+))?$/
export const NIGHTLY_TAG_RE = /^remilia-v(2)\.(\d+)\.(\d+)-nightly\.(\d{8})$/
export const LEGACY_V1_TAG_RE = /^v1\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$/
export const NIGHTLY_DATE_RE = /^\d{8}$/

function classifyMatch(tag, kind, match) {
  const version = `${match[1]}.${match[2]}.${match[3]}`
  const prerelease = match[4] ? `${match[4]}.${match[5]}` : ''
  return {
    tag,
    kind,
    version,
    prerelease,
    fullVersion: prerelease ? `${version}-${prerelease}` : version,
    stable: prerelease === '',
    channel: match[4] || 'stable',
  }
}

// classifyTag 返回 tag 所属发布线；invalid 时 kind='invalid'。
export function classifyTag(tag) {
  const value = String(tag ?? '').trim()
  if (!value) return invalid(value, 'empty tag')

  let match = NIGHTLY_TAG_RE.exec(value)
  if (match) {
    const version = `${match[1]}.${match[2]}.${match[3]}`
    return {
      tag: value,
      kind: 'nightly',
      version,
      prerelease: `nightly.${match[4]}`,
      fullVersion: `${version}-nightly.${match[4]}`,
      stable: false,
      channel: 'nightly',
      nightlyDate: match[4],
    }
  }

  match = DISTRIBUTION_TAG_RE.exec(value)
  if (match) return classifyMatch(value, 'distribution', match)

  match = FRAMEWORK_TAG_RE.exec(value)
  if (match) return classifyMatch(value, 'framework', match)

  if (LEGACY_V1_TAG_RE.test(value)) {
    return {
      tag: value,
      kind: 'legacy-v1',
      version: value.slice(1),
      prerelease: '',
      fullVersion: value.slice(1),
      stable: false,
      channel: 'v1',
    }
  }
  return invalid(value, 'expected v2.x.y, remilia-v2.x.y or remilia-v2.x.y-nightly.YYYYMMDD')
}

function invalid(tag, reason) {
  return {
    tag,
    kind: 'invalid',
    version: '',
    prerelease: '',
    fullVersion: '',
    stable: false,
    channel: 'invalid',
    error: reason,
  }
}

function parseVersion(value) {
  const match = /^v?(\d+)\.(\d+)\.(\d+)(?:-(.+))?$/.exec(String(value ?? '').trim())
  if (!match) return null
  return {
    major: Number(match[1]),
    minor: Number(match[2]),
    patch: Number(match[3]),
    prerelease: match[4] ?? '',
  }
}

// compareVersions 按 semver 比较；stable 高于同版本 prerelease。
export function compareVersions(a, b) {
  const left = parseVersion(a)
  const right = parseVersion(b)
  if (!left || !right) return 0
  for (const key of ['major', 'minor', 'patch']) {
    if (left[key] !== right[key]) return left[key] - right[key]
  }
  if (!left.prerelease && !right.prerelease) return 0
  if (!left.prerelease) return 1
  if (!right.prerelease) return -1
  return comparePrerelease(left.prerelease, right.prerelease)
}

function comparePrerelease(a, b) {
  const left = a.split('.')
  const right = b.split('.')
  for (let i = 0; i < Math.max(left.length, right.length); i++) {
    if (left[i] === undefined) return -1
    if (right[i] === undefined) return 1
    if (left[i] === right[i]) continue
    const leftNumber = /^\d+$/.test(left[i])
    const rightNumber = /^\d+$/.test(right[i])
    if (leftNumber && rightNumber) return Number(left[i]) - Number(right[i])
    if (leftNumber) return -1
    if (rightNumber) return 1
    return left[i] < right[i] ? -1 : 1
  }
  return 0
}

export function frameworkCandidates(tags) {
  return tags.map(classifyTag).filter((info) => info.kind === 'framework')
}

// selectLatestFrameworkTag 返回最新的 framework tag（可按 stable/minor 过滤）。
export function selectLatestFrameworkTag(tags, { stableOnly = false, majorMinor = '' } = {}) {
  return (
    frameworkCandidates(tags)
      .filter((info) => !stableOnly || info.stable)
      .filter(
        (info) =>
          !majorMinor || info.version.split('.').slice(0, 2).join('.') === majorMinor,
      )
      .sort((a, b) => compareVersions(b.fullVersion, a.fullVersion))[0] ?? null
  )
}

// resolveFrameworkTag 为 distribution 版本选择要对比的 framework tag。
//
// 规则：
//   1. 精确 tag（v2.x.y 或 v2.x.y-rc.N）存在时优先；
//   2. 否则用同 major.minor 的最新 stable framework tag（允许 distribution patch 独立）；
//   3. 完全没有 framework tag 时，仅 pre-release 允许缺失（allowMissing=true）；
//      同一 minor 的 framework tag 缺失时始终报错——必须先切 framework tag。
export function resolveFrameworkTag(tags, distributionVersion, { allowMissing = false } = {}) {
  const version = String(distributionVersion ?? '').trim()
  const candidates = frameworkCandidates(tags)
  const exact = candidates.find((info) => info.fullVersion === version)
  if (exact) {
    return {
      frameworkTag: exact.tag,
      frameworkVersion: `v${exact.fullVersion}`,
      exact: true,
      stable: exact.stable,
    }
  }

  const parsed = parseVersion(version)
  if (!parsed) throw new Error(`invalid distribution version: ${version}`)
  const majorMinor = `${parsed.major}.${parsed.minor}`
  const sameMinor = candidates
    .filter(
      (info) =>
        info.stable && info.version.split('.').slice(0, 2).join('.') === majorMinor,
    )
    .sort((a, b) => compareVersions(b.fullVersion, a.fullVersion))[0]

  if (sameMinor) {
    return {
      frameworkTag: sameMinor.tag,
      frameworkVersion: `v${sameMinor.fullVersion}`,
      exact: false,
      stable: sameMinor.stable,
    }
  }

  if (candidates.length === 0 && allowMissing) return null
  throw new Error(
    `framework tag v${version} (or another stable v${majorMinor}.x) is missing; ` +
      'cut the framework tag first, then retag the distribution release',
  )
}

// nightlyVersion 构造 remilia-v2.x.y-nightly.YYYYMMDD；base 必须是 stable framework 版本。
export function nightlyVersion(baseVersion, date) {
  const raw = String(baseVersion ?? '').trim()
  const framework = classifyTag(raw.startsWith('v') ? raw : `v${raw}`)
  if (framework.kind !== 'framework' || !framework.stable) {
    throw new Error(`nightly base must be a stable framework version, got ${baseVersion}`)
  }
  if (!NIGHTLY_DATE_RE.test(String(date ?? ''))) {
    throw new Error(`nightly date must be YYYYMMDD, got ${date}`)
  }
  const tag = `remilia-v${framework.version}-nightly.${date}`
  const nightly = classifyTag(tag)
  if (nightly.kind !== 'nightly') {
    throw new Error(`derived nightly tag is invalid: ${tag}`)
  }
  return {
    tag,
    version: `${framework.version}-nightly.${date}`,
    frameworkTag: framework.tag,
    frameworkVersion: `v${framework.version}`,
    date: String(date),
  }
}

export function parseChangelog(markdown) {
  const lines = String(markdown ?? '').split(/\r?\n/)
  const headings = []
  lines.forEach((line, index) => {
    const match = /^##\s+(.+?)\s*$/.exec(line)
    if (match) headings.push({ title: match[1], index })
  })
  return { lines, headings }
}

function escapeRe(value) {
  return String(value).replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
}

// versionPattern 结束处禁止再接版本字符，避免 v2.0.1 命中 v2.0.10 或 v2.0.1-rc.1。
function versionPattern(version) {
  return `${escapeRe(version)}(?![0-9A-Za-z.-])`
}

function headingMatches(title, info) {
  if (info.kind !== 'framework' && info.kind !== 'distribution') return false

  const version = versionPattern(info.fullVersion)
  if (info.kind === 'distribution') {
    return new RegExp(`(?:^|\\b)remilia[-\\s]+v?${version}`, 'i').test(title)
  }
  return (
    new RegExp(`(?:^|\\b)framework[-\\s]+v?${version}`, 'i').test(title) ||
    new RegExp(`^v?${version}`, 'i').test(title)
  )
}

// headingVersions 提取组合标题中的 distribution / framework 版本 token。
function headingVersions(title) {
  const version = '(\\d+\\.\\d+\\.\\d+(?:-(?:beta|rc)\\.\\d+)?)(?![0-9A-Za-z.-])'
  const distribution = new RegExp(`(?:^|\\b)remilia[-\\s]+v?${version}`, 'i').exec(title)
  const framework =
    new RegExp(`(?:^|\\b)framework[-\\s]+v?${version}`, 'i').exec(title) ||
    new RegExp(`^v?${version}`, 'i').exec(title.trim())
  return {
    distribution: distribution?.[1] ?? '',
    framework: framework?.[1] ?? '',
  }
}

// matchScore 对匹配到的标题排序：#355 中 framework tag 必须优先选择
// distribution 版本与 framework 版本一致的原始段落，不能被后续
// remilia-v2.0.x / framework v2.0.0 的补丁段落抢走。
function matchScore(title, info) {
  const tokens = headingVersions(title)
  if (info.kind === 'distribution') {
    return tokens.distribution === info.fullVersion ? 2 : 1
  }
  if (info.kind === 'framework') {
    if (tokens.distribution === info.fullVersion) return 3
    if (!tokens.distribution) return 2
    return 1
  }
  return 1
}

// isFrameworkOwnedPath 判断 distribution preflight 必须校验的 framework 代码路径。
// docs、CHANGELOG、CI、Makefile、部署示例等 distribution/文档变更不阻塞 distribution tag。
export function isFrameworkOwnedPath(file) {
  const path = String(file ?? '').replaceAll('\\', '/').replace(/^\.\//, '')
  if (!path) return false
  const nonFrameworkDirs = [
    'builtin/',
    'cmd/',
    'docs/',
    'site/',
    'deploy/',
    '.github/',
    'scripts/',
    '.serena/',
  ]
  if (nonFrameworkDirs.some((prefix) => path.startsWith(prefix))) return false
  const nonFrameworkRoot = new Set([
    '.dockerignore',
    '.gitattributes',
    '.gitignore',
    '.golangci.yml',
    'CHANGELOG.md',
    'Dockerfile',
    'LICENSE',
    'Makefile',
    'README.md',
    'codecov.yml',
    'config.example.yaml',
    'mkdocs.yml',
    'plugin.lock',
    'requirements-docs.txt',
    'version.json',
  ])
  return !nonFrameworkRoot.has(path)
}

function previousTag(headings, info) {
  for (const { title } of headings) {
    if (info.kind === 'distribution') {
      const match = /remilia[-\s]+v?(2\.\d+\.\d+(?:-(?:beta|rc)\.\d+)?)(?![0-9A-Za-z.-])/i.exec(
        title,
      )
      if (match && match[1] !== info.fullVersion) return `remilia-v${match[1]}`
      continue
    }
    const match =
      /framework[-\s]+v?(2\.\d+\.\d+(?:-(?:beta|rc)\.\d+)?)(?![0-9A-Za-z.-])/i.exec(title) ||
      /^v?(2\.\d+\.\d+(?:-(?:beta|rc)\.\d+)?)(?![0-9A-Za-z.-])/i.exec(title.trim())
    if (match && match[1] !== info.fullVersion) return `v${match[1]}`
  }
  return ''
}

// selectSection 按 tag 类型选择 CHANGELOG 段落并返回发布正文。
//
// 标题约定（见 CHANGELOG.md）：
//   ## remilia v2.0.1 / framework v2.0.1 (2026-12-13)
//   ## Unreleased（remilia v2.0.0 / framework v2.0.0）   ← 首次发布允许
// 同一标题可同时包含两条版本线；选择时按 tag 类型匹配对应 token。
export function selectSection(markdown, tag, { repoUrl = REPO_URL } = {}) {
  const info = classifyTag(tag)
  if (info.kind === 'invalid') {
    throw sectionError(info.error ?? `invalid tag: ${tag}`, 2)
  }
  if (info.kind === 'nightly') {
    throw sectionError('nightly builds do not have a CHANGELOG section', 2)
  }
  if (info.kind === 'legacy-v1') {
    throw sectionError(`v1 tag ${tag} is frozen; v2 release notes only cover v2 tags`, 2)
  }

  const { lines, headings } = parseChangelog(markdown)
  const matches = headings
    .map((heading, position) => ({
      heading,
      position,
      score: headingMatches(heading.title, info) ? matchScore(heading.title, info) : 0,
    }))
    .filter((item) => item.score > 0)
  if (matches.length === 0) {
    throw sectionError(
      `CHANGELOG.md has no section for ${tag}; expected "## ${info.tag} ..." or a matching ` +
        `remilia/framework heading`,
      3,
    )
  }

  const released = (item) => !/^unreleased\b/i.test(item.heading.title)
  const bestScore = Math.max(...matches.map((item) => item.score))
  const best = matches.filter((item) => item.score === bestScore)
  const exact = best.filter(({ heading }) =>
    heading.title.toLowerCase().startsWith(info.tag.toLowerCase()),
  )
  // 优先匹配度最高的已发布标题，其次同名标题，再到 Unreleased 段落。
  const chosen =
    exact.find(released) ?? exact[0] ?? best.find(released) ?? best[0]

  const start = chosen.heading.index
  const end =
    chosen.position + 1 < headings.length ? headings[chosen.position + 1].index : lines.length
  const body = lines.slice(start + 1, end).join('\n').trim()
  if (!body) throw sectionError(`${tag} 的段落是空的`, 4)

  const previous = previousTag(headings.slice(chosen.position + 1), info)
  const notes = [body]
  if (previous) {
    notes.push(`**Full Changelog**: ${repoUrl}/compare/${previous}...${info.tag}`)
  }
  return { info, body, previousTag: previous, notes: notes.join('\n\n') }
}

function sectionError(message, code) {
  const error = new Error(message)
  error.code = code
  return error
}

// githubOutputLines 把对象渲染成 $GITHUB_OUTPUT 行；空值也保留，便于工作流判断。
export function githubOutputLines(values) {
  return Object.entries(values)
    .map(([key, value]) => `${key}=${String(value ?? '')}`)
    .join('\n')
}
