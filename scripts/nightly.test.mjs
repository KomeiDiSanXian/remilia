// Nightly 汇总/报告/fuzz smoke/benchmark summary 的单元测试（#405）：
//   node --test scripts/nightly.test.mjs
import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { mkdtempSync, mkdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import test from 'node:test'
import { fileURLToPath } from 'node:url'

import {
  buildNightlySummary,
  normalizeJobStatuses,
  renderNightlySummary,
} from './nightly-lib.mjs'

const fuzzScript = fileURLToPath(new URL('./fuzz-smoke.mjs', import.meta.url))
const reportScript = fileURLToPath(new URL('./nightly-report.mjs', import.meta.url))
const benchmarkScript = fileURLToPath(new URL('./benchmark-summary.mjs', import.meta.url))

function runScript(script, args, options = {}) {
  return execFileSync(process.execPath, [script, ...args], {
    encoding: 'utf8',
    stdio: ['ignore', 'pipe', 'pipe'],
    ...options,
  })
}

test('normalizeJobStatuses records failures and overall status', () => {
  const allOk = normalizeJobStatuses({
    suite: 'success',
    fault: 'success',
    fuzz: 'success',
    benchmark: 'success',
  })
  assert.equal(allOk.overallStatus, 'success')
  assert.equal(allOk.failedJobs.length, 0)

  const partial = normalizeJobStatuses({
    suite: 'success',
    fault: 'failure',
    fuzz: 'no-targets',
    benchmark: 'cancelled',
  })
  assert.equal(partial.overallStatus, 'failure')
  assert.deepEqual(partial.failedJobs, ['fault', 'fuzz', 'benchmark'])
  assert.equal(partial.totals.passed, 1)
  assert.equal(partial.totals.notSuccessful, 3)
})

test('buildNightlySummary aggregates tests, coverage, fuzz and benchmark evidence', () => {
  const suiteResults = [
    JSON.stringify({
      Action: 'run',
      Package: 'github.com/KomeiDiSanXian/remilia/v2/engine',
      Test: 'TestEngineBasic',
    }),
    JSON.stringify({
      Action: 'pass',
      Package: 'github.com/KomeiDiSanXian/remilia/v2/engine',
      Test: 'TestEngineBasic',
    }),
  ].join('\n')
  const summary = buildNightlySummary({
    repository: 'KomeiDiSanXian/remilia',
    runId: '99',
    runUrl: 'https://github.com/KomeiDiSanXian/remilia/actions/runs/99',
    commit: 'abcdef0123456789',
    ref: 'refs/heads/master',
    event: 'schedule',
    date: '20261219',
    statuses: { suite: 'success', fault: 'success', fuzz: 'success', benchmark: 'failure' },
    coverageSummary: {
      coverage: {
        percent: 71.5,
        totalStatements: 100,
        coveredStatements: 71.5,
        mode: 'atomic',
        policy: { globalMinimumThreshold: null },
        areas: [],
      },
    },
    suiteResultsText: suiteResults,
    fuzzSummary: { status: 'no-targets', fuzztime: '20s', targetCount: 0, targets: [] },
    benchmarkSummary: {
      count: 2,
      benchmarks: [{ name: 'BenchmarkA' }, { name: 'BenchmarkB' }],
    },
    benchmarkComparison: {
      metadata: {
        baseline: { cpu: 'CPU-A', commit: 'baseline123456' },
        current: { cpu: 'CPU-B', commit: 'abcdef0123456789' },
      },
      counts: {
        total: 2,
        compared: 2,
        regressions: 0,
        improvements: 0,
        noise: 0,
        unchanged: 2,
        incomparable: 0,
        new: 0,
        removed: 0,
      },
      warnings: ['environment mismatch cpu: baseline=CPU-A current=CPU-B'],
    },
    pairedBenchmarkStatus: {
      order: 'abba',
      warmup: true,
      baselineCommit: 'baseline1234567890',
      currentCommit: 'abcdef0123456789',
      baseline: {
        ran: true,
        commit: 'baseline1234567890',
        expectedPasses: 2,
        completedPasses: 2,
        error: null,
      },
      current: {
        ran: true,
        commit: 'abcdef0123456789',
        expectedPasses: 2,
        completedPasses: 2,
        error: null,
      },
    },
    parityReport: {
      metadata: { cpu: 'Test CPU' },
      summary: {
        pairedCount: 1,
        flaggedCount: 1,
        slowerCount: 1,
        fasterCount: 0,
        reviewThresholdPercent: 25,
      },
      flagged: [
        {
          workload: 'permission',
          area: 'permission hot path',
          id: 'BenchmarkParityAuthorize/Grant/Exact',
          metric: 'nsPerOp',
          relativeMedian: 5,
          deltaPercent: 400,
          reviewStatus: 'v2-slower',
        },
      ],
    },
    generatedAt: '2026-12-19T00:00:00Z',
  })
  assert.equal(summary.failureFrequency.overallStatus, 'failure')
  assert.deepEqual(summary.failureFrequency.failedJobs, ['benchmark'])
  assert.equal(summary.tests.summary.passed, 1)
  assert.equal(summary.coverage.percent, 71.5)
  assert.equal(summary.coverage.policy.globalMinimumThreshold, null)
  assert.equal(summary.fuzz.status, 'no-targets')
  assert.equal(summary.benchmarks.count, 2)
  assert.equal(summary.parity.summary.flaggedCount, 1)
  assert.equal(summary.parity.flagged[0].reviewStatus, 'v2-slower')
  assert.equal(summary.benchmarks.paired.order, 'abba')
  assert.equal(summary.benchmarks.paired.warmup, true)
  assert.equal(summary.benchmarks.paired.current.completedPasses, 2)
  assert.equal(summary.benchmarks.comparison.metadata.baseline.cpu, 'CPU-A')
  assert.equal(summary.history.trendKey, '20261219-abcdef012345')
  const rendered = renderNightlySummary(summary)
  assert.match(rendered, /Nightly Tests summary/)
  assert.match(rendered, /benchmark/)
  assert.match(rendered, /advisory trend/)
  assert.match(rendered, /incomparable=0/)
  assert.match(rendered, /Benchmark protocol: order=abba, warmup=true, baseline=baseline1234 \(passes=2\/2\), current=abcdef012345 \(passes=2\/2\)\./)
  assert.match(rendered, /Benchmark environment: baseline CPU=CPU-A; current CPU=CPU-B/)
  assert.match(rendered, /Benchmark comparison warning: environment mismatch cpu/)
  assert.match(rendered, /Parity smoke: paired=1, flagged=1/)
  assert.match(rendered, /v2-slower: permission\/BenchmarkParityAuthorize\/Grant\/Exact/)
})

test('fuzz-smoke records no-targets instead of pretending fuzz passed', (t) => {
  const dir = mkdtempSync(join(tmpdir(), 'remilia-fuzz-smoke-'))
  t.after(() => rmSync(dir, { recursive: true, force: true }))
  writeFileSync(join(dir, 'plain_test.go'), 'package example\nfunc TestPlain(t *testing.T) {}\n')
  const out = join(dir, 'fuzz-smoke.json')
  const stdout = runScript(fuzzScript, [
    '--root',
    dir,
    '--out',
    out,
    '--fuzztime',
    '1s',
  ])
  assert.match(stdout, /status=no-targets/)
  const result = JSON.parse(readFileSync(out, 'utf8'))
  assert.equal(result.status, 'no-targets')
  assert.equal(result.targetCount, 0)
  assert.deepEqual(result.runs, [])
})

test('fuzz-smoke rejects invalid fuzztime', (t) => {
  const dir = mkdtempSync(join(tmpdir(), 'remilia-fuzz-time-'))
  t.after(() => rmSync(dir, { recursive: true, force: true }))
  assert.throws(
    () =>
      runScript(fuzzScript, [
        '--root',
        dir,
        '--out',
        join(dir, 'out.json'),
        '--fuzztime',
        'forever',
      ]),
    (error) => {
      assert.equal(error.status, 2)
      assert.match(String(error.stderr), /invalid --fuzztime/)
      return true
    },
  )
})

test('nightly-report aggregates downloaded artifacts and failed job statuses', (t) => {
  const dir = mkdtempSync(join(tmpdir(), 'remilia-nightly-report-'))
  t.after(() => rmSync(dir, { recursive: true, force: true }))
  mkdirSync(join(dir, 'artifacts'), { recursive: true })
  const suiteResults = join(dir, 'artifacts', 'suite-results.jsonl')
  writeFileSync(
    suiteResults,
    [
      JSON.stringify({
        Action: 'run',
        Package: 'github.com/KomeiDiSanXian/remilia/v2/engine',
        Test: 'TestEngineBasic',
      }),
      JSON.stringify({
        Action: 'pass',
        Package: 'github.com/KomeiDiSanXian/remilia/v2/engine',
        Test: 'TestEngineBasic',
      }),
    ].join('\n'),
  )
  const coverage = join(dir, 'artifacts', 'coverage-summary.json')
  writeFileSync(
    coverage,
    JSON.stringify({
      coverage: {
        percent: 70,
        totalStatements: 10,
        coveredStatements: 7,
        mode: 'atomic',
        policy: { globalMinimumThreshold: null },
        areas: [],
      },
    }),
  )
  const fuzz = join(dir, 'artifacts', 'fuzz-summary.json')
  writeFileSync(
    fuzz,
    JSON.stringify({ status: 'no-targets', fuzztime: '20s', targetCount: 0, targets: [] }),
  )
  const benchmark = join(dir, 'artifacts', 'benchmark-summary.json')
  writeFileSync(
    benchmark,
    JSON.stringify({ count: 1, benchmarks: [{ name: 'BenchmarkA' }] }),
  )
  const comparison = join(dir, 'artifacts', 'benchmark-comparison.json')
  writeFileSync(
    comparison,
    JSON.stringify({
      metadata: {
        baseline: { cpu: 'CPU-A' },
        current: { cpu: 'CPU-B' },
      },
      counts: {
        total: 1,
        compared: 1,
        regressions: 0,
        improvements: 0,
        noise: 0,
        unchanged: 0,
        incomparable: 1,
        new: 0,
        removed: 0,
      },
      warnings: ['environment mismatch cpu: baseline=CPU-A current=CPU-B'],
    }),
  )
  const pairedStatus = join(dir, 'artifacts', 'paired-benchmark-status.json')
  writeFileSync(
    pairedStatus,
    JSON.stringify({
      order: 'abba',
      warmup: true,
      baselineCommit: 'baseline1234567890',
      currentCommit: 'abcdef0123456789',
      baseline: {
        ran: true,
        commit: 'baseline1234567890',
        expectedPasses: 2,
        completedPasses: 2,
        error: null,
      },
      current: {
        ran: true,
        commit: 'abcdef0123456789',
        expectedPasses: 2,
        completedPasses: 2,
        error: null,
      },
    }),
  )
  const parity = join(dir, 'artifacts', 'parity', 'parity-report.json')
  mkdirSync(join(dir, 'artifacts', 'parity'), { recursive: true })
  writeFileSync(
    parity,
    JSON.stringify({
      metadata: { cpu: 'CPU-B' },
      summary: {
        pairedCount: 1,
        flaggedCount: 1,
        slowerCount: 1,
        fasterCount: 0,
        reviewThresholdPercent: 25,
      },
      flagged: [
        {
          workload: 'permission',
          area: 'permission hot path',
          id: 'BenchmarkParityAuthorize/Grant/Exact',
          metric: 'nsPerOp',
          relativeMedian: 5,
          deltaPercent: 400,
          reviewStatus: 'v2-slower',
        },
      ],
    }),
  )
  const out = join(dir, 'nightly-summary.json')
  const stdout = runScript(reportScript, [
    '--out',
    out,
    '--suite-status',
    'success',
    '--fault-status',
    'failure',
    '--fuzz-status',
    'success',
    '--benchmark-status',
    'success',
    '--suite-results',
    suiteResults,
    '--coverage-summary',
    coverage,
    '--fuzz-summary',
    fuzz,
    '--benchmark-summary',
    benchmark,
    '--benchmark-comparison',
    comparison,
    '--paired-status',
    pairedStatus,
    '--parity-report',
    parity,
    '--repository',
    'KomeiDiSanXian/remilia',
    '--run-id',
    '100',
    '--commit',
    'abcdef0123456789',
    '--event',
    'workflow_dispatch',
    '--date',
    '20261219',
  ])
  assert.match(stdout, /Nightly Tests summary/)
  assert.match(stdout, /fault/)
  assert.match(stdout, /incomparable=1/)
  assert.match(stdout, /Benchmark protocol: order=abba, warmup=true, baseline=baseline1234 \(passes=2\/2\), current=abcdef012345 \(passes=2\/2\)\./)
  assert.match(stdout, /Benchmark environment: baseline CPU=CPU-A; current CPU=CPU-B/)
  assert.match(stdout, /v2-slower: permission\/BenchmarkParityAuthorize\/Grant\/Exact/)
  const summary = JSON.parse(readFileSync(out, 'utf8'))
  assert.equal(summary.failureFrequency.overallStatus, 'failure')
  assert.deepEqual(summary.failureFrequency.failedJobs, ['fault'])
  assert.equal(summary.tests.summary.passed, 1)
  assert.equal(summary.coverage.percent, 70)
  assert.equal(summary.benchmarks.count, 1)
  assert.equal(summary.benchmarks.paired.order, 'abba')
  assert.equal(summary.benchmarks.comparison.counts.incomparable, 1)
  assert.equal(summary.parity.flagged[0].id, 'BenchmarkParityAuthorize/Grant/Exact')
  assert.equal(summary.jobs.fault, 'failure')
})

test('benchmark-summary --require-nonempty fails when no benchmark lines exist', (t) => {
  const dir = mkdtempSync(join(tmpdir(), 'remilia-bench-empty-'))
  t.after(() => rmSync(dir, { recursive: true, force: true }))
  const input = join(dir, 'benchmarks.txt')
  const out = join(dir, 'benchmark-summary.json')
  writeFileSync(input, 'PASS\n')
  assert.throws(
    () =>
      runScript(benchmarkScript, [
        '--input',
        input,
        '--out',
        out,
        '--require-nonempty',
      ]),
    (error) => {
      assert.equal(error.status, 1)
      assert.match(String(error.stderr), /no benchmark lines/)
      return true
    },
  )
})

test('benchmark-summary CLI converts raw go test -bench output to JSON', (t) => {
  const dir = mkdtempSync(join(tmpdir(), 'remilia-bench-summary-'))
  t.after(() => rmSync(dir, { recursive: true, force: true }))
  const input = join(dir, 'benchmarks.txt')
  const out = join(dir, 'benchmark-summary.json')
  writeFileSync(
    input,
    [
      'goos: linux',
      'BenchmarkParityRegister-8    1000    1234 ns/op    512 B/op    7 allocs/op',
      'PASS',
    ].join('\n'),
  )
  const stdout = runScript(benchmarkScript, ['--input', input, '--out', out])
  assert.match(stdout, /1 benchmark/)
  const summary = JSON.parse(readFileSync(out, 'utf8'))
  assert.equal(summary.schemaVersion, 2)
  assert.equal(summary.count, 1)
  assert.equal(summary.benchmarks[0].name, 'BenchmarkParityRegister')
  assert.equal(summary.benchmarks[0].nsPerOp, 1234)
  assert.equal(summary.seriesCount, 1)
})
