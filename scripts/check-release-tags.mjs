#!/usr/bin/env node
// 本地与 CI 共用的发布 tag 校验入口（#245）。
//
// 用法：
//   node scripts/check-release-tags.mjs --tag v2.0.0
//   node scripts/check-release-tags.mjs --tag remilia-v2.0.1
//   node scripts/check-release-tags.mjs --tag remilia-v2.0.0-rc.1
//   node scripts/check-release-tags.mjs --nightly --framework-tag v2.0.0 --date 20261213
//   node scripts/check-release-tags.mjs --tag remilia-v2.0.1 --github-output
//
// distribution tag 会做三件事：
//   1. 解析对应的 framework tag（精确 tag → 同 minor 最新 stable tag）；
//   2. 校验 `git diff <framework-tag>..HEAD -- ':!builtin' ':!cmd'` 为空；
//   3. 校验 CHANGELOG.md 有对应段落（stable 必须，pre-release 仅告警）。
//
// 所有规则都在 release-lib.mjs 中实现，并由此脚本的单元测试覆盖。
import { execFileSync } from 'node:child_process'
import { appendFileSync, readFileSync } from 'node:fs'
import { dirname, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

import {
  classifyTag,
  githubOutputLines,
  isFrameworkOwnedPath,
  nightlyVersion,
  resolveFrameworkTag,
  selectLatestFrameworkTag,
  selectSection,
} from './release-lib.mjs'

const root = resolve(dirname(fileURLToPath(import.meta.url)), '..')
const argv = process.argv.slice(2)

function arg(name, fallback = '') {
  const inline = argv.find((item) => item.startsWith(`--${name}=`))
  if (inline) return inline.slice(name.length + 3)
  const index = argv.indexOf(`--${name}`)
  if (index >= 0 && index + 1 < argv.length && !argv[index + 1].startsWith('--')) {
    return argv[index + 1]
  }
  return fallback
}

function has(name) {
  return argv.includes(`--${name}`) || argv.some((item) => item.startsWith(`--${name}=`))
}

const repo = resolve(process.cwd(), arg('repo', root))
const githubOutput = has('github-output')
const skipDiff = has('skip-diff')
const skipChangelog = has('skip-changelog')
const outputs = {}

function set(key, value) {
  outputs[key] = String(value ?? '')
}

function flush() {
  if (!githubOutput) return
  const path = process.env.GITHUB_OUTPUT
  if (!path) fail('GITHUB_OUTPUT is not set', 2)
  appendFileSync(path, `${githubOutputLines(outputs)}\n`)
}

function fail(message, code = 1) {
  console.error(`error: ${message}`)
  process.exit(code)
}

function warn(message) {
  console.error(`warning: ${message}`)
}

function git(args) {
  return execFileSync('git', args, {
    cwd: repo,
    encoding: 'utf8',
    stdio: ['ignore', 'pipe', 'pipe'],
  }).trim()
}

function listTags() {
  try {
    return git(['tag', '--list']).split(/\r?\n/).filter(Boolean)
  } catch (error) {
    warn(`cannot list git tags: ${error.message}`)
    return []
  }
}

function tagExists(tag) {
  try {
    git(['rev-parse', '--verify', `refs/tags/${tag}`])
    return true
  } catch {
    return false
  }
}

function readVersionFile() {
  const path = arg('version-json', resolve(repo, 'version.json'))
  try {
    return JSON.parse(readFileSync(path, 'utf8'))
  } catch (error) {
    return { error: `${path}: ${error.message}` }
  }
}

function checkChangelog(tag, info) {
  if (skipChangelog) {
    set('notes_found', 'skipped')
    return
  }
  const path = arg('changelog', resolve(repo, 'CHANGELOG.md'))
  let markdown
  try {
    markdown = readFileSync(path, 'utf8')
  } catch (error) {
    fail(`cannot read ${path}: ${error.message}`, 2)
  }
  try {
    selectSection(markdown, tag)
    set('notes_found', 'true')
  } catch (error) {
    if (info.stable) fail(error.message, error.code ?? 3)
    warn(`${error.message}; pre-release will fall back to generated release notes`)
    set('notes_found', 'false')
  }
}

// nightly 模式：显式计算版本，绝不从 v1 tag 推导。
if (has('nightly')) {
  const date = arg('date', new Date().toISOString().slice(0, 10).replaceAll('-', ''))
  let base = arg('framework-tag')
  if (!base) {
    const latest = selectLatestFrameworkTag(listTags(), { stableOnly: true })
    if (latest) base = latest.tag
  }
  if (!base) {
    const file = readVersionFile()
    if (file.error) fail(`cannot resolve nightly base: ${file.error}`, 2)
    if (!file.framework) fail('version.json: framework is required', 2)
    base = String(file.framework).startsWith('v') ? String(file.framework) : `v${file.framework}`
  }

  let nightly
  try {
    nightly = nightlyVersion(base, date)
  } catch (error) {
    fail(error.message, 2)
  }
  set('kind', 'nightly')
  set('tag', nightly.tag)
  set('nightly_version', nightly.tag)
  set('goreleaser_version', nightly.version)
  set('distribution_version', nightly.version)
  set('framework_tag', nightly.frameworkTag)
  set('framework_version', nightly.frameworkVersion)
  set('stable', 'false')
  set('prerelease', `nightly.${nightly.date}`)
  set('channel', 'nightly')
  console.log(`nightly ${nightly.tag} (framework ${nightly.frameworkVersion})`)
  flush()
  process.exit(0)
}

const tag = arg('tag', process.env.GITHUB_REF_NAME ?? '').trim()
if (!tag) {
  fail(
    'usage: node scripts/check-release-tags.mjs --tag <tag> | --nightly --framework-tag <v2.x.y>',
    2,
  )
}

const info = classifyTag(tag)
if (info.kind === 'invalid') fail(`invalid tag ${tag}: ${info.error}`, 2)
if (info.kind === 'legacy-v1') {
  fail(`v1 tag ${tag} is frozen; use v2.0.0+ for the current release lines`, 2)
}
if (info.kind === 'nightly') {
  set('kind', 'nightly')
  set('tag', info.tag)
  set('nightly_version', info.tag)
  set('goreleaser_version', info.fullVersion)
  set('distribution_version', info.fullVersion)
  set('framework_tag', `v${info.version}`)
  set('framework_version', `v${info.version}`)
  set('stable', 'false')
  set('prerelease', info.prerelease)
  set('channel', 'nightly')
  console.log(`nightly ${info.tag} (framework v${info.version})`)
  flush()
  process.exit(0)
}

set('tag', info.tag)
set('kind', info.kind)
set('stable', info.stable)
set('prerelease', info.prerelease)
set('channel', info.channel)

if (info.kind === 'framework') {
  set('framework_tag', info.tag)
  set('framework_version', `v${info.fullVersion}`)
  set('distribution_version', '')
  checkChangelog(tag, info)
  console.log(`framework ${tag} (stable=${info.stable})`)
  flush()
  process.exit(0)
}

// distribution：解析 framework tag + preflight diff。
set('distribution_version', info.fullVersion)

if (!tagExists(tag)) {
  warn(`tag ${tag} is not present locally; workflow_dispatch dry runs may use a synthetic tag`)
}

const allowMissing = !info.stable
let framework = null
try {
  const explicit = arg('framework-tag')
  if (explicit) {
    const frameworkInfo = classifyTag(explicit)
    if (frameworkInfo.kind !== 'framework') {
      fail(`--framework-tag must be a framework tag, got ${explicit}`, 2)
    }
    framework = {
      frameworkTag: frameworkInfo.tag,
      frameworkVersion: `v${frameworkInfo.fullVersion}`,
      exact: frameworkInfo.fullVersion === info.fullVersion,
      stable: frameworkInfo.stable,
    }
  } else {
    framework = resolveFrameworkTag(listTags(), info.fullVersion, { allowMissing })
  }
} catch (error) {
  fail(error.message, 4)
}

if (framework) {
  set('framework_tag', framework.frameworkTag)
  set('framework_version', framework.frameworkVersion)
  if (!framework.exact) {
    warn(
      `exact framework tag v${info.fullVersion} not found; ` +
        `using ${framework.frameworkTag} for the preflight diff`,
    )
  }
  if (!skipDiff) {
    if (!tagExists(framework.frameworkTag)) {
      fail(`framework tag ${framework.frameworkTag} does not exist locally`, 4)
    }
    const changed = git(['diff', '--name-only', `${framework.frameworkTag}..HEAD`])
      .split(/\r?\n/)
      .map((line) => line.trim())
      .filter(Boolean)
    const frameworkChanged = changed.filter(isFrameworkOwnedPath)
    if (frameworkChanged.length > 0) {
      let stat = ''
      try {
        stat = git([
          'diff',
          '--stat',
          `${framework.frameworkTag}..HEAD`,
          '--',
          ...frameworkChanged,
        ])
      } catch {
        // 差异统计只是诊断信息，失败时保留空字符串。
      }
      fail(
        `distribution preflight failed: framework code differs from ${framework.frameworkTag}.\n` +
          'Cut the framework tag first, then retag the distribution release.\n' +
          stat,
        4,
      )
    }
  }
} else {
  warn(`no framework tag exists; skipping preflight for pre-release ${tag}`)
  set('framework_tag', `v${info.version}`)
  set('framework_version', `v${info.version}-unreleased`)
}

checkChangelog(tag, info)

console.log(
  `${tag}: distribution ${info.fullVersion}, framework ${outputs.framework_version}, ` +
    `stable=${info.stable}, notes=${outputs.notes_found}`,
)
flush()
