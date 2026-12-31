#!/usr/bin/env node
// 聚合 nightly job 结果并写入机器可读的 nightly-summary.json（#405）。
//
// 用法见 --help；即使部分 job 失败也会生成 summary（由 report job 的 if: always() 调用），
// 供 90 天 artifact 历史聚合失败频率与趋势。
import { appendFileSync, existsSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs'
import { dirname, resolve } from 'node:path'

import {
  buildNightlySummary,
  renderNightlySummary,
} from './nightly-lib.mjs'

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
      'Usage: node scripts/nightly-report.mjs --out <nightly-summary.json> [options]',
      '  --suite-status <result>      needs.suite.result (success/failure/cancelled/skipped)',
      '  --fault-status <result>      needs.fault.result',
      '  --fuzz-status <result>       needs.fuzz.result',
      '  --benchmark-status <result>  needs.benchmark.result',
      '  --suite-results <jsonl>      Downloaded suite go test -json results',
      '  --coverage-summary <json>    Downloaded coverage summary JSON',
      '  --fuzz-summary <json>        Downloaded fuzz smoke JSON',
      '  --benchmark-summary <json>   Downloaded benchmark summary JSON',
      '  --benchmark-comparison <json> Downloaded benchmark comparison JSON',
      '  --paired-status <json>       Downloaded paired benchmark status JSON',
      '  --parity-report <json>       Downloaded v1/v2 parity report JSON',
      '  --repository --run-id --run-url --commit --ref --event --date',
      '  --help',
    ].join('\n'),
  )
  process.exit(0)
}

function fail(message, code = 1) {
  console.error(`error: ${message}`)
  process.exit(code)
}

function readJsonOptional(path, label) {
  if (!path) return null
  const full = resolve(process.cwd(), path)
  if (!existsSync(full)) {
    console.error(`warning: ${label} not found at ${path}; continuing`)
    return null
  }
  try {
    return JSON.parse(readFileSync(full, 'utf8'))
  } catch (error) {
    console.error(`warning: cannot parse ${label} ${path}: ${error.message}`)
    return null
  }
}

function readTextOptional(path) {
  if (!path) return null
  const full = resolve(process.cwd(), path)
  if (!existsSync(full)) return null
  try {
    return readFileSync(full, 'utf8')
  } catch {
    return null
  }
}

const out = arg('out')
if (!out) fail('--out is required', 2)

const summary = buildNightlySummary({
  repository: arg('repository'),
  runId: arg('run-id'),
  runUrl: arg('run-url'),
  commit: arg('commit'),
  ref: arg('ref'),
  event: arg('event'),
  date: arg('date'),
  statuses: {
    suite: arg('suite-status', 'skipped'),
    fault: arg('fault-status', 'skipped'),
    fuzz: arg('fuzz-status', 'skipped'),
    benchmark: arg('benchmark-status', 'skipped'),
  },
  coverageSummary: readJsonOptional(arg('coverage-summary'), 'coverage summary'),
  suiteResultsText: readTextOptional(arg('suite-results')),
  fuzzSummary: readJsonOptional(arg('fuzz-summary'), 'fuzz summary'),
  benchmarkSummary: readJsonOptional(arg('benchmark-summary'), 'benchmark summary'),
  benchmarkComparison: readJsonOptional(arg('benchmark-comparison'), 'benchmark comparison'),
  pairedBenchmarkStatus: readJsonOptional(arg('paired-status'), 'paired benchmark status'),
  parityReport: readJsonOptional(arg('parity-report'), 'parity report'),
})

const target = resolve(process.cwd(), out)
mkdirSync(dirname(target), { recursive: true })
writeFileSync(target, `${JSON.stringify(summary, null, 2)}\n`, 'utf8')

const rendered = renderNightlySummary(summary)
process.stdout.write(rendered)
if (process.env.GITHUB_STEP_SUMMARY) {
  appendFileSync(process.env.GITHUB_STEP_SUMMARY, `\n${rendered}`)
}
console.log(`nightly summary written to ${target}`)
