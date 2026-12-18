#!/usr/bin/env node
// PR 治理检查入口：校验 PR 描述与验收证据是否符合 docs/v2/acceptance.md。
//
// 用法：
//   node scripts/check-pr-governance.mjs --event "$GITHUB_EVENT_PATH"
//   node scripts/check-pr-governance.mjs --body-file pr.md --files a.go,b_test.go
//   node scripts/check-pr-governance.mjs --body-file pr.md --files-file files.json --labels bug
//
// CI 中从 pull_request 事件读取描述/标签/作者，并经 GitHub API 获取变更文件列表。
// 只有标签 auto-fix / dependencies 的 PR 与机器人作者的 PR 自动豁免。
import { readFileSync } from 'node:fs'

import {
  exemptionFor,
  extractIssueReferences,
  validatePullRequest,
} from './pr-governance-lib.mjs'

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

function splitList(value) {
  return String(value ?? '')
    .split(',')
    .map((item) => item.trim())
    .filter(Boolean)
}

function readJson(path, label) {
  try {
    return JSON.parse(readFileSync(path, 'utf8'))
  } catch (error) {
    fail(`cannot read ${label} ${path}: ${error.message}`, 2)
  }
}

function apiHeaders(token) {
  const headers = {
    Accept: 'application/vnd.github+json',
    'User-Agent': 'remilia-pr-governance',
  }
  if (token) headers.Authorization = `Bearer ${token}`
  return headers
}

async function fetchPullRequestFiles(repo, number, token) {
  if (!repo) fail('GITHUB_REPOSITORY (or --repo / event.repository.full_name) is required to fetch files', 2)
  const files = []
  for (let page = 1; ; page++) {
    const url = `https://api.github.com/repos/${repo}/pulls/${number}/files?per_page=100&page=${page}`
    const response = await fetch(url, { headers: apiHeaders(token) })
    if (!response.ok) {
      fail(
        `GitHub API ${response.status} while fetching PR #${number} files: ${await response.text()}`,
        2,
      )
    }
    const batch = await response.json()
    if (!Array.isArray(batch)) fail('unexpected GitHub API response for PR files', 2)
    files.push(...batch.map((item) => item.filename).filter(Boolean))
    if (batch.length < 100) break
  }
  return files
}

async function fetchIssue(repo, number, token) {
  if (!repo) fail('GITHUB_REPOSITORY (or --repo) is required to fetch linked issues', 2)
  const url = `https://api.github.com/repos/${repo}/issues/${number}`
  const response = await fetch(url, { headers: apiHeaders(token) })
  if (response.status === 404) fail(`linked issue #${number} was not found in ${repo}`, 2)
  if (!response.ok) {
    fail(
      `GitHub API ${response.status} while fetching issue #${number}: ${await response.text()}`,
      2,
    )
  }
  const data = await response.json()
  if (data.pull_request) fail(`#${number} is a pull request, not an issue`, 2)
  return {
    number: data.number,
    state: String(data.state ?? '').toLowerCase(),
    labels: (data.labels ?? [])
      .map((label) => (typeof label === 'string' ? label : label?.name))
      .filter(Boolean),
    body: data.body ?? '',
    title: data.title ?? '',
  }
}

function emitAnnotation(level, message) {
  if (!process.env.GITHUB_ACTIONS) return
  const data = String(message)
    .replaceAll('%', '%25')
    .replaceAll('\r', '%0D')
    .replaceAll('\n', '%0A')
  console.log(`::${level} title=PR governance::${data}`)
}

if (has('help') || has('h')) {
  console.log(
    [
      'Usage: node scripts/check-pr-governance.mjs [options]',
      '  --event <path>       GitHub pull_request event JSON',
      '  --body-file <path>   Override PR body from a local markdown file',
      '  --files <list>       Comma-separated changed file names (local override)',
      '  --files-file <path>  JSON array of changed files ({filename} objects also accepted)',
      '  --labels <list>      Comma-separated label override',
      '  --author <login>     PR author login override',
      '  --issues-file <path> JSON array of linked issue objects (local override)',
      '  --repo <owner/name>  Repository for API fetches (defaults to GITHUB_REPOSITORY)',
      '  --force              Ignore draft skip from the event payload',
    ].join('\n'),
  )
  process.exit(0)
}

const eventPath = arg('event')
const event = eventPath ? readJson(eventPath, 'event') : null
const pull = event?.pull_request ?? null
if (event && !pull) fail('event JSON does not contain pull_request', 2)

if (pull?.draft && !has('force')) {
  console.log('pr-governance: skipped draft PR')
  process.exit(0)
}

const body = arg('body-file')
  ? readFileSync(arg('body-file'), 'utf8')
  : arg('body') || pull?.body || ''

const labels = has('labels')
  ? splitList(arg('labels'))
  : (pull?.labels ?? [])
      .map((label) => (typeof label === 'string' ? label : label?.name))
      .filter(Boolean)

const author = arg('author') || pull?.user?.login || pull?.author || ''

const repo =
  arg('repo') ||
  process.env.GITHUB_REPOSITORY ||
  event?.repository?.full_name ||
  event?.repository?.name ||
  ''

let files = []
if (has('files-file')) {
  const loaded = readJson(arg('files-file'), 'files file')
  if (!Array.isArray(loaded)) fail('files file must contain a JSON array', 2)
  files = loaded.map((item) => (typeof item === 'string' ? item : item?.filename)).filter(Boolean)
} else if (has('files')) {
  files = splitList(arg('files'))
} else if (pull?.number) {
  files = await fetchPullRequestFiles(repo, pull.number, process.env.GITHUB_TOKEN || '')
}

let issues = []
if (has('issues-file')) {
  const loaded = readJson(arg('issues-file'), 'issues file')
  if (!Array.isArray(loaded)) fail('issues file must contain a JSON array', 2)
  issues = loaded
} else {
  const references = extractIssueReferences(body)
  if (references.length > 0) {
    issues = await Promise.all(
      references.map((reference) =>
        fetchIssue(repo, reference.number, process.env.GITHUB_TOKEN || ''),
      ),
    )
  }
}

const result = validatePullRequest({ body, labels, files, author, issues })
if (result.exempt) {
  console.log(`pr-governance: skipped (${result.exemption || exemptionFor({ labels, author })})`)
  process.exit(0)
}

for (const warning of result.warnings) {
  console.error(`warning: ${warning}`)
}
if (!result.ok) {
  for (const error of result.errors) {
    console.error(`error: ${error}`)
    emitAnnotation('error', error)
  }
  console.error(
    'pr-governance: PR description does not satisfy the acceptance contract. ' +
      'Fill .github/PULL_REQUEST_TEMPLATE.md; see docs/v2/acceptance.md.',
  )
  process.exit(1)
}

console.log(`pr-governance: OK (${files.length} changed file(s) checked)`)
