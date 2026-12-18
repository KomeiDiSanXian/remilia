#!/usr/bin/env node
// Issue 关闭守卫：bug issue 被关闭时检查验收契约与回归测试证据；不合规自动 reopen。
//
// 在 GitHub Actions `issues: [closed]` 事件中运行：
//   node scripts/check-issue-closure.mjs --event "$GITHUB_EVENT_PATH"
//
// 本地验证：
//   node scripts/check-issue-closure.mjs --event event.json --dry-run
import { execFileSync } from 'node:child_process'
import { existsSync, readFileSync } from 'node:fs'
import { resolve } from 'node:path'

import { isTestFile } from './pr-governance-lib.mjs'
import { validateIssueClosure } from './issue-closure-lib.mjs'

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

function fail(message, code = 1) {
  console.error(`error: ${message}`)
  process.exit(code)
}

function readJson(path, label) {
  try {
    return JSON.parse(readFileSync(path, 'utf8'))
  } catch (error) {
    fail(`cannot read ${label} ${path}: ${error.message}`, 2)
  }
}

function emitAnnotation(level, message) {
  if (!process.env.GITHUB_ACTIONS) return
  const data = String(message)
    .replaceAll('%', '%25')
    .replaceAll('\r', '%0D')
    .replaceAll('\n', '%0A')
  console.log(`::${level} title=Issue closure guard::${data}`)
}

function loadRepositoryTestFiles(repoDir) {
  const paths = execFileSync('git', ['ls-files'], {
    cwd: repoDir,
    encoding: 'utf8',
    maxBuffer: 100 * 1024 * 1024,
  })
    .split(/\r?\n/)
    .map((path) => path.trim())
    .filter((path) => path && isTestFile(path))
  const files = []
  for (const path of paths) {
    const full = resolve(repoDir, path)
    if (!existsSync(full)) continue
    try {
      files.push({ path, content: readFileSync(full, 'utf8') })
    } catch {
      // 忽略不可读的测试文件；不会影响其它文件中的引用匹配。
    }
  }
  return files
}

function apiHeaders(token) {
  return {
    Accept: 'application/vnd.github+json',
    Authorization: `Bearer ${token}`,
    'Content-Type': 'application/json',
    'User-Agent': 'remilia-issue-closure-guard',
  }
}

async function reopenAndComment(repo, number, token, errors) {
  const headers = apiHeaders(token)
  const reopen = await fetch(`https://api.github.com/repos/${repo}/issues/${number}`, {
    method: 'PATCH',
    headers,
    body: JSON.stringify({ state: 'open' }),
  })
  if (!reopen.ok) {
    fail(
      `GitHub API ${reopen.status} while reopening #${number}: ${await reopen.text()}`,
      2,
    )
  }
  const comment = [
    '## Reopened: closed bug lacks acceptance evidence',
    '',
    'The issue closure guard reopened this bug issue because it does not satisfy the acceptance contract:',
    '',
    ...errors.map((error) => `- ${error}`),
    '',
    'Required before closing again: verify every acceptance criterion and check its box in the issue, ' +
      'link a regression test that reproduces the original failure (or keep an explicit `Exception: <reason>`), ' +
      'and update the issue/PR evidence. See #243 and `docs/v2/acceptance.md`.',
  ].join('\n')
  const response = await fetch(
    `https://api.github.com/repos/${repo}/issues/${number}/comments`,
    {
      method: 'POST',
      headers,
      body: JSON.stringify({ body: comment }),
    },
  )
  if (!response.ok) {
    fail(
      `GitHub API ${response.status} while commenting on #${number}: ${await response.text()}`,
      2,
    )
  }
}

if (has('help') || has('h')) {
  console.log(
    [
      'Usage: node scripts/check-issue-closure.mjs [options]',
      '  --event <path>          GitHub issues closed event JSON (required)',
      '  --repo <owner/name>     Repository (defaults to GITHUB_REPOSITORY)',
      '  --repo-dir <path>       Local checkout used to scan test files (default: cwd)',
      '  --test-files-file <p>   JSON array of {path, content} test files (local override)',
      '  --dry-run               Do not reopen/comment; only report validation errors',
    ].join('\n'),
  )
  process.exit(0)
}

const eventPath = arg('event')
if (!eventPath) fail('usage: node scripts/check-issue-closure.mjs --event <path>', 2)
const event = readJson(eventPath, 'event')
const issue = event?.issue
if (!issue) fail('event JSON does not contain issue', 2)
if (event.action && event.action !== 'closed') {
  console.log(`issue-closure: skipped event action "${event.action}"`)
  process.exit(0)
}
if (issue.state && String(issue.state).toLowerCase() !== 'closed') {
  console.log('issue-closure: skipped non-closed issue')
  process.exit(0)
}

const labels = (issue.labels ?? [])
  .map((label) => (typeof label === 'string' ? label : label?.name))
  .filter(Boolean)
const stateReason = issue.state_reason ?? issue.stateReason ?? event?.state_reason ?? 'completed'

const repoDir = resolve(arg('repo-dir', process.cwd()))
let testFiles
if (has('test-files-file')) {
  const loaded = readJson(arg('test-files-file'), 'test files file')
  if (!Array.isArray(loaded)) fail('test files file must contain a JSON array', 2)
  testFiles = loaded
} else {
  testFiles = loadRepositoryTestFiles(repoDir)
}

const result = validateIssueClosure({
  number: issue.number,
  body: issue.body ?? '',
  labels,
  stateReason,
  testFiles,
})
if (result.exempt) {
  console.log(`issue-closure: skipped #${issue.number} (${result.reason})`)
  process.exit(0)
}

if (result.ok) {
  const linked = result.linkedByRef
    ? 'issue reference in test files'
    : result.linkedByName
      ? 'named regression test'
      : 'explicit exception'
  console.log(`issue-closure: OK #${issue.number} (${linked})`)
  process.exit(0)
}

for (const error of result.errors) {
  console.error(`error: ${error}`)
  emitAnnotation('error', error)
}

if (has('dry-run')) {
  console.log(`issue-closure: dry-run failed validation for #${issue.number}`)
  process.exit(1)
}

const repo =
  arg('repo') ||
  process.env.GITHUB_REPOSITORY ||
  event?.repository?.full_name ||
  event?.repository?.name ||
  ''
const token = process.env.GITHUB_TOKEN || ''
if (!repo || !token) {
  fail('GITHUB_TOKEN and GITHUB_REPOSITORY (or --repo) are required to reopen/comment', 2)
}
await reopenAndComment(repo, issue.number, token, result.errors)
console.error(`issue-closure: reopened #${issue.number} because closure evidence is incomplete`)
process.exit(1)
