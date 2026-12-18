#!/usr/bin/env node
// 在 release verification workflow 的 checklist 步骤全部成功后生成机器可读证据 manifest（#405）。
//
// 用法：
//   node scripts/write-release-evidence.mjs --out release-artifacts/release-evidence.json \
//     --tag v2.0.0 --kind framework --commit <sha> --artifact-dir release-artifacts \
//     --ci-run-url <url> --workflow-run-url <url> [--publish]
//
// 生成前会检查每个 checklist 项声明的 artifact 文件都存在，避免漏跑步骤却写出“passed”。
import { appendFileSync, existsSync, mkdirSync, writeFileSync } from 'node:fs'
import { dirname, resolve } from 'node:path'

import {
  buildReleaseEvidence,
  RELEASE_CHECKLIST,
  renderReleaseEvidenceSummary,
  validateReleaseEvidence,
} from './release-evidence-lib.mjs'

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

if (has('help') || has('h')) {
  console.log(
    [
      'Usage: node scripts/write-release-evidence.mjs [options]',
      '  --out <path>             Output manifest path (required)',
      '  --tag <tag>              Release tag (required)',
      '  --kind <kind>            framework or distribution (required)',
      '  --commit <sha>           Release commit SHA (required)',
      '  --artifact-dir <dir>     Directory containing checklist artifacts (required)',
      '  --ci-run-url <url>       Successful CI run URL',
      '  --ci-run-id <id>         Successful CI run id',
      '  --workflow-run-url <url> This verification workflow run URL',
      '  --publish                Require CI gate URL (publish mode)',
      '  --help                   Show this help',
    ].join('\n'),
  )
  process.exit(0)
}

function fail(message, code = 1) {
  console.error(`error: ${message}`)
  process.exit(code)
}

const out = arg('out')
const tag = arg('tag')
const kind = arg('kind')
const commit = arg('commit')
const artifactDir = resolve(process.cwd(), arg('artifact-dir', '.'))
const ciRunUrl = arg('ci-run-url')
const ciRunId = arg('ci-run-id')
const workflowRunUrl = arg('workflow-run-url')
const publish = argv.includes('--publish') || arg('publish') === 'true'

if (!out) fail('--out is required', 2)
if (!tag) fail('--tag is required', 2)
if (!kind) fail('--kind is required', 2)
if (!commit) fail('--commit is required', 2)

const missing = []
for (const item of RELEASE_CHECKLIST) {
  for (const artifact of item.artifacts) {
    if (!existsSync(resolve(artifactDir, artifact))) {
      missing.push(`${item.id}: ${artifact}`)
    }
  }
}
if (missing.length > 0) {
  fail(`release checklist artifacts are missing:\n- ${missing.join('\n- ')}`, 1)
}

const manifest = buildReleaseEvidence({
  tag,
  kind,
  commit,
  ciRunUrl,
  ciRunId,
  workflowRunUrl,
  publish,
})
const validation = validateReleaseEvidence(manifest, { requireCi: publish })
if (!validation.ok) {
  fail(`release evidence manifest is incomplete:\n- ${validation.errors.join('\n- ')}`, 1)
}

const target = resolve(process.cwd(), out)
mkdirSync(dirname(target), { recursive: true })
writeFileSync(target, `${JSON.stringify(manifest, null, 2)}\n`, 'utf8')

const summary = renderReleaseEvidenceSummary(manifest)
process.stdout.write(summary)
if (process.env.GITHUB_STEP_SUMMARY) {
  appendFileSync(process.env.GITHUB_STEP_SUMMARY, `\n${summary}`)
}
console.log(`release evidence written to ${target}`)
