// 发布前元数据门禁（#780）：不依赖 git tag，校验 version.json、CHANGELOG
// release notes 段落、GoReleaser 产物/镜像、scaffold SDK 版本与 runbook 清单一致。
import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'

import { selectSection } from './release-lib.mjs'

const STABLE_VERSION_RE = /^2\.\d+\.\d+$/
const ARTIFACTS = ['remilia', 'remilia-dlq', 'remilia-import', 'remilia-replay']

function readOptional(root, rel, errors) {
  try {
    return readFileSync(resolve(root, rel), 'utf8')
  } catch (error) {
    errors.push(`${rel}: cannot read file (${error.message})`)
    return null
  }
}

function topSection(yaml, key) {
  const lines = yaml.split(/\r?\n/)
  const start = lines.findIndex((line) => new RegExp(`^${key}:\\s*$`).test(line))
  if (start < 0) return ''
  let end = lines.length
  for (let i = start + 1; i < lines.length; i += 1) {
    if (/^[A-Za-z0-9_]+:/.test(lines[i])) {
      end = i
      break
    }
  }
  return lines.slice(start + 1, end).join('\n')
}

function listBlocks(section) {
  const blocks = new Map()
  let id = null
  let lines = []
  const flush = () => {
    if (id) blocks.set(id, lines.join('\n'))
    id = null
    lines = []
  }
  for (const line of section.split(/\r?\n/)) {
    const match = /^\s*-\s+id:\s*([^\s#]+)\s*$/.exec(line)
    if (match) {
      flush()
      id = match[1]
    }
    if (id) lines.push(line)
  }
  flush()
  return blocks
}

function validateVersion(root, errors) {
  const raw = readOptional(root, 'version.json', errors)
  if (raw === null) return null
  let version
  try {
    version = JSON.parse(raw)
  } catch (error) {
    errors.push(`version.json: invalid JSON (${error.message})`)
    return null
  }
  const framework = typeof version?.framework === 'string' ? version.framework : ''
  const distribution = typeof version?.distribution === 'string' ? version.distribution : ''
  if (!STABLE_VERSION_RE.test(framework)) {
    errors.push(`version.json: framework must be 2.x.y (got ${JSON.stringify(version?.framework)})`)
  }
  if (!STABLE_VERSION_RE.test(distribution)) {
    errors.push(
      `version.json: distribution must be 2.x.y (got ${JSON.stringify(version?.distribution)})`,
    )
  }
  if (STABLE_VERSION_RE.test(framework) && STABLE_VERSION_RE.test(distribution)) {
    const f = framework.split('.').map(Number)
    const d = distribution.split('.').map(Number)
    if (f[0] !== d[0] || f[1] !== d[1]) {
      errors.push(
        `version.json: distribution major.minor ${d[0]}.${d[1]} must match framework ${f[0]}.${f[1]}`,
      )
    }
  }
  return { framework, distribution }
}

function validateChangelog(root, version, errors) {
  if (!version || !STABLE_VERSION_RE.test(version.framework) || !STABLE_VERSION_RE.test(version.distribution)) {
    return
  }
  const markdown = readOptional(root, 'CHANGELOG.md', errors)
  if (markdown === null) return
  for (const tag of [`v${version.framework}`, `remilia-v${version.distribution}`]) {
    try {
      const { body } = selectSection(markdown, tag)
      if (!body.trim()) errors.push(`CHANGELOG.md: empty release section for ${tag}`)
    } catch (error) {
      errors.push(`CHANGELOG.md: ${tag}: ${error.message}`)
    }
  }
}

function validateGoreleaser(root, errors) {
  const yaml = readOptional(root, '.goreleaser.yaml', errors)
  if (yaml === null) return
  const buildsText = topSection(yaml, 'builds')
  if (!buildsText) {
    errors.push('.goreleaser.yaml: missing builds section')
  } else {
    const builds = listBlocks(buildsText)
    for (const id of ARTIFACTS) {
      const block = builds.get(id)
      if (!block) {
        errors.push(`.goreleaser.yaml: builds missing id ${id}`)
        continue
      }
      if (!new RegExp(`main:\\s*\\./cmd/${id}\\s*$`, 'm').test(block)) {
        errors.push(`.goreleaser.yaml: builds ${id} must use main ./cmd/${id}`)
      }
      if (!new RegExp(`binary:\\s*${id}\\s*$`, 'm').test(block)) {
        errors.push(`.goreleaser.yaml: builds ${id} must use binary ${id}`)
      }
    }
    for (const marker of ['.Env.FRAMEWORK_VERSION', '.Env.DISTRIBUTION_VERSION']) {
      if (!buildsText.includes(marker)) {
        errors.push(`.goreleaser.yaml: builds ldflags missing ${marker} injection`)
      }
    }
    const mainBuild = builds.get('remilia') ?? ''
    for (const flag of ['-X main.frameworkVersion', '-X main.distributionVersion']) {
      if (!mainBuild.includes(flag)) {
        errors.push(`.goreleaser.yaml: builds remilia ldflags missing ${flag}`)
      }
    }
  }

  const archivesText = topSection(yaml, 'archives')
  if (!archivesText) {
    errors.push('.goreleaser.yaml: missing archives section')
  } else {
    const archives = listBlocks(archivesText)
    for (const id of ARTIFACTS) {
      if (!archives.has(id)) errors.push(`.goreleaser.yaml: archives missing id ${id}`)
    }
  }

  const checksumText = topSection(yaml, 'checksum')
  if (!checksumText || !/name_template:\s*["']?checksums\.txt["']?\s*$/m.test(checksumText)) {
    errors.push('.goreleaser.yaml: checksum name_template must be checksums.txt')
  }

  const dockerText = topSection(yaml, 'dockers_v2')
  if (!dockerText || !dockerText.includes('ghcr.io/komeidisanxian/remilia')) {
    errors.push('.goreleaser.yaml: dockers_v2 must publish ghcr.io/komeidisanxian/remilia')
  }

  const releaseText = topSection(yaml, 'release')
  if (!releaseText || !/^\s*disable:\s*true\s*$/m.test(releaseText)) {
    errors.push('.goreleaser.yaml: release.disable must be true (GitHub Release driven by gh)')
  }
}

function validateScaffold(root, version, errors) {
  if (!version || !STABLE_VERSION_RE.test(version.framework)) return
  const source = readOptional(root, 'plugin/scaffold/scaffold.go', errors)
  if (source === null) return
  const match = /SDKModuleVersion\s*=\s*"([^"]+)"/.exec(source)
  if (!match) {
    errors.push('plugin/scaffold/scaffold.go: SDKModuleVersion constant not found')
    return
  }
  const want = `v${version.framework}`
  if (match[1] !== want) {
    errors.push(
      `plugin/scaffold/scaffold.go: SDKModuleVersion ${match[1]} must equal version.json framework ${want}`,
    )
  }
}

function validateRunbook(root, errors) {
  const markdown = readOptional(root, 'docs/04-operations/RELEASE_RUNBOOK.md', errors)
  if (markdown === null) return
  const distributionRow = markdown
    .split(/\r?\n/)
    .find((line) => line.startsWith('| Distribution |'))
  if (!distributionRow) {
    errors.push('RELEASE_RUNBOOK.md: missing Distribution row')
  } else {
    for (const id of ARTIFACTS) {
      if (!distributionRow.includes(id)) {
        errors.push(`RELEASE_RUNBOOK.md: runbook Distribution row missing artifact ${id}`)
      }
    }
  }
  if (!markdown.includes('remilia-<latest-stable-framework-tag>-nightly')) {
    errors.push('RELEASE_RUNBOOK.md: nightly formula must use remilia-<latest-stable-framework-tag>-nightly')
  }
  if (markdown.includes('remilia-v<latest-stable-framework-tag>')) {
    errors.push('RELEASE_RUNBOOK.md: nightly formula must not include double-v prefix')
  }
}

export function validateReleaseMetadata(root) {
  const errors = []
  const version = validateVersion(root, errors)
  validateChangelog(root, version, errors)
  validateGoreleaser(root, errors)
  validateScaffold(root, version, errors)
  validateRunbook(root, errors)
  return {
    ok: errors.length === 0,
    errors,
    framework: version?.framework ?? '',
    distribution: version?.distribution ?? '',
    artifacts: [...ARTIFACTS],
  }
}
