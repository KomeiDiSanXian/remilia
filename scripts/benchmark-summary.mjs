#!/usr/bin/env node
// 把 `go test -bench` 文本输出汇总成机器可读 JSON（#405/#404 趋势基础）。
//
// 用法：
//   node scripts/benchmark-summary.mjs --input benchmarks.txt --out benchmark-summary.json
import { mkdirSync, readFileSync, writeFileSync } from 'node:fs'
import { dirname, resolve } from 'node:path'

import { parseBenchmarkOutput } from './test-quality-lib.mjs'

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
      'Usage: node scripts/benchmark-summary.mjs --input <benchmarks.txt> --out <summary.json> [--require-nonempty]',
      'Parses Go benchmark lines into a machine-readable summary with workload metadata.',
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

const parsed = parseBenchmarkOutput(text)
const summary = {
  schemaVersion: 1,
  generatedAt: new Date().toISOString(),
  source: input.replaceAll('\\', '/'),
  count: parsed.count,
  benchmarks: parsed.benchmarks,
  note:
    'Raw Go benchmark output is retained alongside this summary for trend comparison; ' +
    'single-run absolute values are not a correctness gate.',
}

const target = resolve(process.cwd(), out)
mkdirSync(dirname(target), { recursive: true })
writeFileSync(target, `${JSON.stringify(summary, null, 2)}\n`, 'utf8')
console.log(`benchmark summary: ${summary.count} benchmark(s) written to ${target}`)
if (summary.count === 0) {
  if (requireNonempty) {
    fail('no benchmark lines were found in input (--require-nonempty)')
  }
  console.log('warning: no benchmark lines were found in input')
}
