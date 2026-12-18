#!/usr/bin/env node
// 校验并汇总一次测试运行的证据（#405）：
//   node scripts/check-test-quality.mjs --profile coverage.out --results test-results.jsonl --require-services --summary coverage-summary.json
//   node scripts/check-test-quality.mjs --results state-results.jsonl --require-services --summary state-summary.json
//
// 阻塞规则：
//   - coverage profile 必须存在且包含可执行语句；
//   - 提供测试结果时不能含失败测试或无法解析的 JSON 行；
//   - --require-services 时，Redis/etcd 服务测试不得被跳过（防止未执行测试被当成覆盖率成功）。
// 不设定全仓库统一的覆盖率百分比硬阈值；高风险模块行为覆盖由 PR/Issue 证据负责。
import { appendFileSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs'
import { dirname, resolve } from 'node:path'

import { validateQualityEvidence } from './test-quality-lib.mjs'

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
      'Usage: node scripts/check-test-quality.mjs [options]',
      '  --profile <path>       Go coverage profile (coverage.out)',
      '  --results <path>       go test -json output (JSONL)',
      '  --require-services     Fail when Redis/etcd service tests were skipped',
      '  --label <name>         Label stored in the summary JSON',
      '  --summary <path>       Write machine-readable summary JSON',
      '  --help                 Show this help',
    ].join('\n'),
  )
  process.exit(0)
}

function readOptional(path, label) {
  if (!path) return null
  try {
    return readFileSync(resolve(process.cwd(), path), 'utf8')
  } catch (error) {
    console.error(`error: cannot read ${label} ${path}: ${error.message}`)
    process.exit(2)
  }
}

const profilePath = arg('profile')
const resultsPath = arg('results')
const requireServices = has('require-services')
const label = arg('label', 'test-quality')
const summaryPath = arg('summary')

const validation = validateQualityEvidence({
  profileText: readOptional(profilePath, 'coverage profile'),
  resultsText: readOptional(resultsPath, 'test results'),
  requireServices,
})

if (!validation.ok) {
  for (const error of validation.errors) console.error(`error: ${error}`)
  console.error(
    'test-quality: evidence is incomplete. See docs/v2/testing.md ' +
      '(coverage policy and service-backed test skip rules).',
  )
  process.exit(1)
}

const summary = {
  schemaVersion: 1,
  label,
  generatedAt: new Date().toISOString(),
  coverage: validation.coverage,
  tests: validation.tests
    ? {
        summary: validation.tests.summary,
        serviceSkippedTests: validation.tests.serviceSkippedTests,
        skippedTests: validation.tests.skippedTests,
      }
    : null,
  serviceRequirements: validation.serviceRequirements,
  notes: [
    'Overall coverage is an advisory trend; no repository-wide hard percentage threshold is enforced.',
    'Changed-code coverage is reviewed through Codecov patch status / PR evidence.',
    'Critical behavior coverage for high-risk modules requires explicit PR/Issue test evidence.',
  ],
}

if (summaryPath) {
  const target = resolve(process.cwd(), summaryPath)
  mkdirSync(dirname(target), { recursive: true })
  writeFileSync(target, `${JSON.stringify(summary, null, 2)}\n`, 'utf8')
}

const lines = [`### Test quality evidence: ${label}`]
if (summary.coverage) {
  lines.push(
    `- Coverage: ${summary.coverage.coveredStatements}/${summary.coverage.totalStatements} statements (${summary.coverage.percent}%, mode=${summary.coverage.mode}); advisory trend only, no global hard threshold.`,
  )
  lines.push('')
  lines.push('| High-risk area | Line coverage (advisory) | Statements |')
  lines.push('|---|---:|---:|')
  for (const area of summary.coverage.areas) {
    lines.push(
      `| ${area.label} | ${area.percent === null ? 'n/a' : `${area.percent}%`} | ${area.coveredStatements}/${area.statements} |`,
    )
  }
  lines.push('')
  lines.push(
    'High-risk critical behavior coverage is verified by PR/Issue contract evidence, not inferred from line coverage.',
  )
}
if (summary.tests) {
  const counts = summary.tests.summary
  lines.push('')
  lines.push(
    `- Tests: ${counts.passed} passed, ${counts.failed} failed, ${counts.skipped} skipped.`,
  )
  lines.push(
    `- Redis/etcd service tests skipped: ${summary.serviceRequirements.skippedServiceTests} (services required: ${summary.serviceRequirements.required}).`,
  )
}

const text = `${lines.join('\n')}\n`
process.stdout.write(text)
if (process.env.GITHUB_STEP_SUMMARY) {
  appendFileSync(process.env.GITHUB_STEP_SUMMARY, `\n${text}`)
}
