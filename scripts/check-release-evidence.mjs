#!/usr/bin/env node
// 发布前检查 release evidence manifest 的流程完整性（#405）。
//
// 用法：
//   node scripts/check-release-evidence.mjs --manifest release-artifacts/release-evidence.json --tag v2.0.0 --kind framework --require-ci
//
// 只校验 schema、必需 checklist 项、artifact/command 记录与 CI 证据链接是否存在；
// 不解析测试源码，也不判断断言或测试实现是否正确。
import { appendFileSync, readFileSync } from 'node:fs'
import { resolve } from 'node:path'

import {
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
      'Usage: node scripts/check-release-evidence.mjs [options]',
      '  --manifest <path>   Release evidence manifest JSON (required)',
      '  --tag <tag>         Expected release tag',
      '  --kind <kind>       Expected framework/distribution kind',
      '  --require-ci        Require verified CI run URL before publishing',
      '  --help              Show this help',
    ].join('\n'),
  )
  process.exit(0)
}

function fail(message, code = 1) {
  console.error(`error: ${message}`)
  process.exit(code)
}

const manifestPath = arg('manifest')
if (!manifestPath) fail('--manifest is required', 2)

let manifest
try {
  manifest = JSON.parse(readFileSync(resolve(process.cwd(), manifestPath), 'utf8'))
} catch (error) {
  fail(`cannot read release evidence manifest ${manifestPath}: ${error.message}`, 2)
}

const validation = validateReleaseEvidence(manifest, {
  requireCi: has('require-ci'),
  expectedTag: arg('tag'),
  expectedKind: arg('kind'),
})
if (!validation.ok) {
  for (const error of validation.errors) console.error(`error: ${error}`)
  fail('release evidence manifest is incomplete; publishing is blocked', 1)
}

const summary = renderReleaseEvidenceSummary(manifest)
process.stdout.write(summary)
if (process.env.GITHUB_STEP_SUMMARY) {
  appendFileSync(process.env.GITHUB_STEP_SUMMARY, `\n${summary}`)
}
console.log(
  `release evidence complete for ${manifest.release.tag} (${manifest.checklist.length} checklist item(s))`,
)
