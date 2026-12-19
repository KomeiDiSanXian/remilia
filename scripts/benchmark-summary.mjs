#!/usr/bin/env node
// 把 `go test -bench` 的输出汇总成机器可读 JSON（#405/#643）。
//
// 用法：
//   node scripts/benchmark-summary.mjs --input benchmarks.txt --out benchmark-summary.json
//        [--commit <sha>] [--go-version <ver>] [--benchtime 300ms] [--count 3]
//        [--label nightly] [--require-nonempty]
import { mkdirSync, readFileSync, writeFileSync } from 'node:fs'
import { dirname, resolve } from 'node:path'

import { buildBenchmarkSummary } from './benchmark-lib.mjs'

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
      'Usage: node scripts/benchmark-summary.mjs --input <benchmarks.txt> --out <summary.json> [options]',
      'Parses Go benchmark output into a schema-2 machine-readable summary with package attribution, metadata, per-row samples and per-series medians.',
      'Options: --commit --go-version --benchtime --count --label --require-nonempty.',
      '--require-nonempty exits 1 when no benchmark lines are found (use in nightly/release gates).',
    ].join('\n'),
  )
  process.exit(0)
}

function fail(message, code = 1) {
  console.error(`error: ${message}`)
  process.exit(code)
}

const input = arg('input')
const out = arg('out')
const requireNonempty = has('require-nonempty')
if (!input) fail('--input is required', 2)
if (!out) fail('--out is required', 2)

let text
try {
  text = readFileSync(resolve(process.cwd(), input), 'utf8')
} catch (error) {
  fail(`cannot read benchmark output ${input}: ${error.message}`, 2)
}

const summary = buildBenchmarkSummary(text, {
  source: input.replaceAll('\\', '/'),
  commit: arg('commit'),
  goVersion: arg('go-version'),
  goos: arg('goos'),
  goarch: arg('goarch'),
  cpu: arg('cpu-model'),
  benchtime: arg('benchtime'),
  count: arg('count'),
  label: arg('label'),
})
summary.note =
  'Raw Go benchmark output is recorded per row; series carry per-package medians/min/max for noise-aware trend comparison. ' +
  'Single-run absolute values are advisory, not a correctness gate.'

const target = resolve(process.cwd(), out)
mkdirSync(dirname(target), { recursive: true })
writeFileSync(target, `${JSON.stringify(summary, null, 2)}\n`, 'utf8')
console.log(
  `benchmark summary: ${summary.count} benchmark(s), ${summary.seriesCount} series written to ${target}`,
)
if (summary.warnings.length > 0) {
  for (const warning of summary.warnings) console.log(`warning: ${warning}`)
}
if (summary.count === 0) {
  if (requireNonempty) {
    fail('no benchmark lines were found in input (--require-nonempty)')
  }
  console.log('warning: no benchmark lines were found in input')
}
