#!/usr/bin/env node
// Compare current benchmark summary against a stored baseline summary (#643).
// Default policy is advisory (exit 0) with noise-aware classification; pass
// --fail-on-regression to make significant regressions exit 1.
import { existsSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs'
import { dirname, resolve } from 'node:path'

import {
  compareBenchmarkSummaries,
  normalizeBenchmarkSummary,
  renderComparisonMarkdown,
} from './benchmark-lib.mjs'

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
      'Usage: node scripts/benchmark-compare.mjs --current <current-summary.json> [options]',
      '  --baseline <summary.json>       prior baseline summary (schema 1 or 2)',
      '  --out <comparison.json>        machine-readable comparison report',
      '  --markdown <comparison.md>     markdown summary for step summary',
      '  --tolerance-percent <n>        minimum relative delta before classification (default 10)',
      'Environment mismatch (goVersion/goos/goarch/cpu) marks time metrics incomparable; allocation metrics remain comparable.',
      '  --fail-on-regression           exit 1 when significant regressions exist (default advisory)',
      '  --allow-missing-baseline       first-run behavior: mark all current series new and exit 0',
      '  --generated-at <iso>           deterministic timestamp for tests',
    ].join('\n'),
  )
  process.exit(0)
}

function fail(message, code = 2) {
  console.error(`error: ${message}`)
  process.exit(code)
}

function readSummary(path, label) {
  const full = resolve(process.cwd(), path)
  let text
  try {
    text = readFileSync(full, 'utf8')
  } catch (error) {
    fail(`cannot read ${label} summary ${path}: ${error.message}`)
  }
  try {
    return JSON.parse(text)
  } catch (error) {
    fail(`invalid JSON in ${label} summary ${path}: ${error.message}`)
  }
}

const currentPath = arg('current')
if (!currentPath) fail('--current is required')
const baselinePath = arg('baseline')
if (!baselinePath) fail('--baseline is required (use --allow-missing-baseline for first run)')
const toleranceRaw = arg('tolerance-percent', '10')
const tolerancePercent = Number(toleranceRaw)
if (!Number.isFinite(tolerancePercent) || tolerancePercent < 0) {
  fail(`invalid --tolerance-percent: ${toleranceRaw}`)
}
const allowMissingBaseline = has('allow-missing-baseline')
const failOnRegression = has('fail-on-regression')
const out = arg('out')
const markdown = arg('markdown')
const generatedAt = arg('generated-at') || undefined

const current = readSummary(currentPath, 'current')
const currentNormalized = normalizeBenchmarkSummary(current)
if (currentNormalized.series.length === 0 && !has('allow-empty-current')) {
  fail(`current summary ${currentPath} contains no benchmark series`)
}

let baseline
let baselineMissing = false
const baselineFull = resolve(process.cwd(), baselinePath)
if (!existsSync(baselineFull)) {
  if (!allowMissingBaseline) {
    fail(`baseline summary not found: ${baselinePath} (pass --allow-missing-baseline on first run)`)
  }
  baselineMissing = true
  baseline = { schemaVersion: 2, metadata: {}, series: [], benchmarks: [] }
} else {
  baseline = readSummary(baselinePath, 'baseline')
}

const report = compareBenchmarkSummaries(baseline, current, {
  tolerancePercent,
  failOnRegression,
  generatedAt,
})
if (baselineMissing) {
  report.noBaseline = true
  report.warnings.unshift(
    `baseline summary missing at ${baselinePath.replaceAll('\\', '/')}; first run published without comparison`,
  )
}

if (out) {
  const target = resolve(process.cwd(), out)
  mkdirSync(dirname(target), { recursive: true })
  writeFileSync(target, `${JSON.stringify(report, null, 2)}\n`, 'utf8')
}
const rendered = renderComparisonMarkdown(report)
if (markdown) {
  const target = resolve(process.cwd(), markdown)
  mkdirSync(dirname(target), { recursive: true })
  writeFileSync(target, rendered, 'utf8')
}
process.stdout.write(rendered)
if (process.env.GITHUB_STEP_SUMMARY) {
  const { appendFileSync } = await import('node:fs')
  appendFileSync(process.env.GITHUB_STEP_SUMMARY, `\n${rendered}`)
}
if (failOnRegression && report.counts.regressions > 0) {
  console.error(`benchmark regression: ${report.counts.regressions} significant regression(s)`)
  process.exit(1)
}
