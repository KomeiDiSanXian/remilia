// Benchmark summary metadata and regression comparison tests (#643).
//   node --test scripts/benchmark-compare.test.mjs
import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import test from 'node:test'
import { fileURLToPath } from 'node:url'

import {
  buildBenchmarkSummary,
  compareBenchmarkSummaries,
  normalizeBenchmarkSummary,
  renderComparisonMarkdown,
} from './benchmark-lib.mjs'

const summaryScript = fileURLToPath(new URL('./benchmark-summary.mjs', import.meta.url))
const compareScript = fileURLToPath(new URL('./benchmark-compare.mjs', import.meta.url))
const pairedScript = fileURLToPath(new URL('./benchmark-paired.mjs', import.meta.url))

function sampleOutput({ value = 1000, secondPackage = 2000, extra = '', cpu = 'Reference CPU' } = {}) {
  return [
    'goos: linux',
    'goarch: amd64',
    'pkg: github.com/KomeiDiSanXian/remilia/v2/state/filestore',
    `cpu: ${cpu}`,
    `BenchmarkParityStore/Put/10-1    100    ${value} ns/op    512 B/op    7 allocs/op`,
    'pkg: github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore',
    `cpu: ${cpu}`,
    `BenchmarkParityStore/Put/10-1    100    ${secondPackage} ns/op    256 B/op    3 allocs/op`,
    extra,
  ]
    .filter(Boolean)
    .join('\n')
}

function summarize(text, options = {}) {
  return buildBenchmarkSummary(text, {
    source: 'benchmarks.txt',
    commit: 'abc123',
    goVersion: 'go1.27.5',
    benchtime: '300ms',
    count: 3,
    label: 'test',
    generatedAt: '2026-12-19T00:00:00.000Z',
    ...options,
  })
}

test('summary keeps duplicate benchmark names distinct by package and includes metadata', () => {
  const text = [
    ...Array.from({ length: 3 }, (_, i) => sampleOutput({ value: 1000 + i * 10, secondPackage: 2000 + i * 10 })),
  ].join('\n')
  const summary = summarize(text, { extras: true })
  assert.equal(summary.schemaVersion, 2)
  assert.equal(summary.count, 6)
  assert.equal(summary.seriesCount, 2)
  assert.equal(summary.metadata.commit, 'abc123')
  assert.equal(summary.metadata.goVersion, 'go1.27.5')
  assert.equal(summary.metadata.goos, 'linux')
  assert.equal(summary.metadata.goarch, 'amd64')
  assert.equal(summary.metadata.cpu, 'Reference CPU')
  assert.equal(summary.metadata.benchtime, '300ms')
  assert.equal(summary.metadata.count, 3)
  assert.deepEqual(summary.warnings, [])
  const keys = summary.series.map((series) => series.key)
  assert.equal(new Set(keys).size, 2)
  assert.ok(keys.some((key) => key.startsWith('github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore::')))
  assert.ok(keys.some((key) => key.startsWith('github.com/KomeiDiSanXian/remilia/v2/state/filestore::')))
  const sqlite = summary.series.find((series) => series.package.endsWith('sqlitestore'))
  assert.equal(sqlite.metrics.nsPerOp.median, 2010)
  assert.equal(sqlite.metrics.nsPerOp.min, 2000)
  assert.equal(sqlite.metrics.nsPerOp.max, 2020)
  assert.equal(sqlite.metrics.bytesPerOp.median, 256)
  assert.equal(summary.benchmarks[0].package.endsWith('filestore'), true)
  assert.equal(summary.benchmarks[0].fullName, 'BenchmarkParityStore/Put/10-1')
  assert.equal(summary.benchmarks[0].suffix, 1)
})

test('summary reports missing metadata instead of silently omitting it', () => {
  const previousSha = process.env.GITHUB_SHA
  process.env.GITHUB_SHA = 'ci-env-sha'
  try {
    const summary = buildBenchmarkSummary('BenchmarkX-1 10 20 ns/op\n', {
      source: 'inline',
      commit: null,
      generatedAt: '2026-12-19T00:00:00.000Z',
    })
    assert.equal(summary.schemaVersion, 2)
    assert.equal(summary.metadata.commit, null)
    assert.equal(summary.metadata.benchtime, null)
    assert.ok(summary.warnings.some((warning) => warning.includes('missing benchmark metadata: commit')))
    assert.ok(summary.warnings.some((warning) => warning.includes('missing benchmark metadata: benchtime')))
  } finally {
    if (previousSha === undefined) delete process.env.GITHUB_SHA
    else process.env.GITHUB_SHA = previousSha
  }
})

test('comparison classifies regression, improvement, noise, new and removed by package key', () => {
  const baseline = summarize(
    [
      'goos: linux',
      'goarch: amd64',
      'pkg: example/pkg-a',
      'cpu: CPU',
      'BenchmarkSame-1    100    1000 ns/op    100 B/op    2 allocs/op',
      'BenchmarkRegress-1 100    1000 ns/op    100 B/op    2 allocs/op',
      'BenchmarkImprove-1 100    1000 ns/op    100 B/op    2 allocs/op',
      'BenchmarkNoisy-1   100    1000 ns/op    100 B/op    2 allocs/op',
      'BenchmarkNoisy-1   100    1400 ns/op    100 B/op    2 allocs/op',
      'BenchmarkNoisy-1   100    1800 ns/op    100 B/op    2 allocs/op',
      'BenchmarkRemoved-1 100    1000 ns/op    100 B/op    2 allocs/op',
      'BenchmarkThroughput-1 100 500.00 MB/s',
      'pkg: example/pkg-b',
      'cpu: CPU',
      'BenchmarkSame-1    100    2000 ns/op    200 B/op    4 allocs/op',
    ].join('\n'),
  )
  const current = summarize(
    [
      'goos: linux',
      'goarch: amd64',
      'pkg: example/pkg-a',
      'cpu: CPU',
      'BenchmarkSame-1    100    1005 ns/op    100 B/op    2 allocs/op',
      'BenchmarkRegress-1 100    1300 ns/op    100 B/op    2 allocs/op',
      'BenchmarkImprove-1 100     700 ns/op    100 B/op    2 allocs/op',
      'BenchmarkNoisy-1   100    1150 ns/op    100 B/op    2 allocs/op',
      'BenchmarkNoisy-1   100    1250 ns/op    100 B/op    2 allocs/op',
      'BenchmarkNoisy-1   100    1350 ns/op    100 B/op    2 allocs/op',
      'BenchmarkNew-1     100    1000 ns/op    100 B/op    2 allocs/op',
      'BenchmarkThroughput-1 100 400.00 MB/s',
      'pkg: example/pkg-b',
      'cpu: CPU',
      'BenchmarkSame-1    100    2010 ns/op    200 B/op    4 allocs/op',
    ].join('\n'),
  )
  const report = compareBenchmarkSummaries(baseline, current, {
    tolerancePercent: 10,
    generatedAt: '2026-12-19T00:00:00.000Z',
  })
  assert.equal(report.schemaVersion, 1)
  assert.equal(report.policy.tolerancePercent, 10)
  const byKey = new Map(report.classifications.map((item) => [item.key, item]))
  const pkgA = (name) => `example/pkg-a::${name}-1`
  assert.equal(byKey.get(pkgA('BenchmarkSame')).status, 'unchanged')
  assert.equal(byKey.get(pkgA('BenchmarkRegress')).status, 'regression')
  assert.equal(byKey.get(pkgA('BenchmarkImprove')).status, 'improvement')
  assert.equal(byKey.get(pkgA('BenchmarkNoisy')).status, 'noise')
  assert.equal(byKey.get(pkgA('BenchmarkNew')).status, 'new')
  assert.equal(byKey.get(pkgA('BenchmarkRemoved')).status, 'removed')
  assert.equal(byKey.get(pkgA('BenchmarkThroughput')).status, 'regression')
  // Duplicate name in a second package is tracked separately and not flagged.
  assert.equal(byKey.get('example/pkg-b::BenchmarkSame-1').status, 'unchanged')
  assert.equal(report.counts.regressions, 2)
  assert.equal(report.counts.improvements, 1)
  assert.equal(report.counts.noise, 1)
  assert.equal(report.counts.new, 1)
  assert.equal(report.counts.removed, 1)
  assert.equal(report.counts.compared, 6)
  assert.equal(report.counts.unchanged, 2)
  const markdown = renderComparisonMarkdown(report)
  assert.match(markdown, /regression/)
  assert.match(markdown, /BenchmarkRegress-1/)
  assert.match(markdown, /example\/pkg-a/)
})

test('comparison handles legacy schema, missing metadata warnings and tolerance boundary', () => {
  const legacy = {
    schemaVersion: 1,
    metadata: {},
    benchmarks: [
      { name: 'BenchmarkLegacy', suffix: 1, nsPerOp: 1000, bytesPerOp: 10, allocsPerOp: 1, mbPerSec: null },
    ],
  }
  const current = summarize(
    [
      'goos: linux',
      'goarch: amd64',
      'pkg: example/pkg',
      'cpu: CPU',
      'BenchmarkLegacy-1 100 1090 ns/op 10 B/op 1 allocs/op',
    ].join('\n'),
  )
  const normalized = normalizeBenchmarkSummary(legacy)
  assert.equal(normalized.legacy, true)
  assert.equal(normalized.series.length, 1)
  const within = compareBenchmarkSummaries(legacy, current, { tolerancePercent: 10 })
  assert.equal(within.counts.regressions, 0)
  assert.equal(within.classifications[0].status, 'unchanged')
  assert.match(within.warnings.join('\n'), /legacy schema/)
  const strict = compareBenchmarkSummaries(legacy, current, { tolerancePercent: 5 })
  assert.equal(strict.counts.regressions, 1)
  const changedEnv = summarize(
    [
      'goos: windows',
      'goarch: amd64',
      'pkg: example/pkg',
      'cpu: Different CPU',
      'BenchmarkLegacy-1 100 1000 ns/op 10 B/op 1 allocs/op',
    ].join('\n'),
  )
  const envReport = compareBenchmarkSummaries(current, changedEnv, { tolerancePercent: 10 })
  assert.match(envReport.warnings.join('\n'), /environment mismatch goos/)
  assert.equal(envReport.counts.incomparable, 1)
})

test('comparison marks time metrics incomparable on environment mismatch while keeping allocation metrics comparable', () => {
  const baseline = summarize(
    [
      'goos: linux',
      'goarch: amd64',
      'pkg: example/pkg-a',
      'cpu: CPU-A',
      'BenchmarkTimeOnly-1 100 1000 ns/op 100 B/op 2 allocs/op',
      'BenchmarkMemoryRegression-1 100 1000 ns/op 100 B/op 2 allocs/op',
      'BenchmarkExtraLatency-1 100 1000 ns/op 100 B/op 2 allocs/op 500 p99-batch-ns',
    ].join('\n'),
  )
  const current = summarize(
    [
      'goos: linux',
      'goarch: amd64',
      'pkg: example/pkg-a',
      'cpu: CPU-B',
      'BenchmarkTimeOnly-1 100 1800 ns/op 100 B/op 2 allocs/op',
      'BenchmarkMemoryRegression-1 100 1800 ns/op 250 B/op 2 allocs/op',
      'BenchmarkExtraLatency-1 100 1000 ns/op 100 B/op 2 allocs/op 900 p99-batch-ns',
    ].join('\n'),
  )
  const report = compareBenchmarkSummaries(baseline, current, { tolerancePercent: 10 })
  const byKey = new Map(report.classifications.map((item) => [item.key, item]))
  const timeOnly = byKey.get('example/pkg-a::BenchmarkTimeOnly-1')
  assert.equal(timeOnly.status, 'incomparable')
  const timeMetric = timeOnly.metrics.find((metric) => metric.metric === 'nsPerOp')
  assert.equal(timeMetric.status, 'incomparable')
  assert.equal(timeMetric.reason, 'environment mismatch')
  assert.equal(timeOnly.metrics.find((metric) => metric.metric === 'bytesPerOp').status, 'unchanged')
  const memory = byKey.get('example/pkg-a::BenchmarkMemoryRegression-1')
  assert.equal(memory.status, 'regression')
  assert.equal(memory.metrics.find((metric) => metric.metric === 'nsPerOp').status, 'incomparable')
  assert.equal(memory.metrics.find((metric) => metric.metric === 'bytesPerOp').status, 'regression')
  const latency = byKey.get('example/pkg-a::BenchmarkExtraLatency-1')
  assert.equal(latency.status, 'incomparable')
  assert.equal(latency.metrics.find((metric) => metric.metric === 'p99-batch-ns').status, 'incomparable')
  assert.equal(report.counts.regressions, 1)
  assert.equal(report.counts.incomparable, 2)
  assert.equal(report.counts.improvements, 0)
  assert.match(report.warnings.join('\n'), /environment mismatch cpu: baseline=CPU-A current=CPU-B/)
  assert.match(report.warnings.join('\n'), /marked incomparable/)
  assert.match(report.policy.environmentGuard, /incomparable/)
  const markdown = renderComparisonMarkdown(report)
  assert.match(markdown, /\| incomparable \| 2 \|/)
  assert.match(markdown, /environment mismatch cpu/)
  assert.match(markdown, /\| incomparable \| example\/pkg-a \| BenchmarkTimeOnly-1 \| nsPerOp \|/)
})

test('comparison reports paired protocol, sample ranges and raw regression evidence', () => {
  const makeSummary = (values) =>
    summarize(
      [
        'goos: linux',
        'goarch: amd64',
        'pkg: example/pkg-a',
        'cpu: CPU',
        ...values.map((value) => `BenchmarkReg-1 100 ${value} ns/op 100 B/op 2 allocs/op`),
      ].join('\n'),
    )
  const baseline = makeSummary([1000, 1005, 995])
  const current = makeSummary([1300, 1310, 1290])
  baseline.paired = { order: 'abba', warmup: true, passes: 2 }
  current.paired = { order: 'abba', warmup: true, passes: 2 }
  const report = compareBenchmarkSummaries(baseline, current, { tolerancePercent: 10 })
  const reg = report.classifications.find((item) => item.status === 'regression')
  assert.ok(reg)
  const metric = reg.metrics.find((entry) => entry.metric === 'nsPerOp')
  assert.equal(metric.status, 'regression')
  assert.equal(metric.baselineCount, 3)
  assert.equal(metric.currentCount, 3)
  assert.equal(metric.baselineMin, 995)
  assert.equal(metric.baselineMax, 1005)
  assert.equal(metric.currentMin, 1290)
  assert.equal(metric.currentMax, 1310)
  assert.equal(metric.rangesOverlap, false)
  assert.equal(metric.baselineSpreadPercent, 1)
  assert.deepEqual(metric.baselineSamples, [1000, 1005, 995])
  assert.deepEqual(metric.currentSamples, [1300, 1310, 1290])
  assert.equal(report.metadata.paired.baseline.order, 'abba')
  assert.equal(report.metadata.paired.current.warmup, true)
  const markdown = renderComparisonMarkdown(report)
  assert.match(markdown, /Paired protocol: order=abba\/abba, warmup=true\/true, passes=2\/2/)
  assert.match(markdown, /Raw samples for regression\/improvement evidence/)
  assert.match(markdown, /1000, 1005, 995/)
  assert.match(markdown, /1300, 1310, 1290/)
  assert.match(markdown, /1000 \(995–1005, n=3\)/)
  assert.match(markdown, /1300 \(1290–1310, n=3\)/)
  assert.match(markdown, /\| no \|/)

  const mismatched = makeSummary([1000, 1005, 995])
  mismatched.paired = { order: 'ab', warmup: false, passes: 1 }
  const mismatchReport = compareBenchmarkSummaries(baseline, mismatched, { tolerancePercent: 10 })
  assert.match(
    mismatchReport.warnings.join('\n'),
    /paired benchmark order mismatch: baseline=abba current=ab/,
  )
  assert.match(
    mismatchReport.warnings.join('\n'),
    /paired benchmark warmup mismatch: baseline=true current=false/,
  )
  assert.match(
    mismatchReport.warnings.join('\n'),
    /paired benchmark passes mismatch: baseline=2 current=1/,
  )
})

test('benchmark-summary and benchmark-compare CLIs handle metadata, missing/corrupt baseline and fail-on-regression', (t) => {
  const dir = mkdtempSync(join(tmpdir(), 'remilia-bench-compare-'))
  t.after(() => rmSync(dir, { recursive: true, force: true }))
  const input = join(dir, 'bench.txt')
  const summary = join(dir, 'summary.json')
  const comparison = join(dir, 'comparison.json')
  const markdown = join(dir, 'comparison.md')
  writeFileSync(input, `${sampleOutput({ value: 1000, secondPackage: 2000 })}\n`, 'utf8')
  execFileSync(
    process.execPath,
    [
      summaryScript,
      '--input',
      input,
      '--out',
      summary,
      '--commit',
      'deadbeef',
      '--go-version',
      'go1.27.5',
      '--benchtime',
      '300ms',
      '--count',
      '3',
      '--label',
      'nightly',
    ],
    { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] },
  )
  const built = JSON.parse(readFileSync(summary, 'utf8'))
  assert.equal(built.schemaVersion, 2)
  assert.equal(built.metadata.commit, 'deadbeef')
  assert.equal(built.metadata.goVersion, 'go1.27.5')
  assert.equal(built.metadata.benchtime, '300ms')
  assert.equal(built.metadata.count, 3)
  assert.equal(built.seriesCount, 2)
  for (const series of built.series) {
    assert.ok(series.package.startsWith('github.com/KomeiDiSanXian/remilia/v2/state/'))
    assert.ok(series.metrics.nsPerOp.median > 0)
  }

  // First run with missing baseline is allowed explicitly and marks series new.
  execFileSync(
    process.execPath,
    [
      compareScript,
      '--baseline',
      join(dir, 'missing.json'),
      '--current',
      summary,
      '--out',
      comparison,
      '--markdown',
      markdown,
      '--allow-missing-baseline',
      '--generated-at',
      '2026-12-19T00:00:00.000Z',
    ],
    { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] },
  )
  const firstRun = JSON.parse(readFileSync(comparison, 'utf8'))
  assert.equal(firstRun.noBaseline, true)
  assert.equal(firstRun.counts.new, 2)
  assert.match(firstRun.warnings[0], /baseline summary missing/)
  assert.match(readFileSync(markdown, 'utf8'), /Benchmark regression comparison/)

  // Missing baseline without the explicit flag fails clearly.
  let missingError = null
  try {
    execFileSync(
      process.execPath,
      [compareScript, '--baseline', join(dir, 'missing.json'), '--current', summary],
      { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] },
    )
  } catch (error) {
    missingError = error
  }
  assert.notEqual(missingError, null)
  assert.equal(missingError.status, 2)
  assert.match(String(missingError.stderr), /baseline summary not found/)

  // Corrupt baseline JSON fails clearly.
  const corrupt = join(dir, 'corrupt.json')
  writeFileSync(corrupt, '{not-json', 'utf8')
  let corruptError = null
  try {
    execFileSync(
      process.execPath,
      [compareScript, '--baseline', corrupt, '--current', summary, '--allow-missing-baseline'],
      { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] },
    )
  } catch (error) {
    corruptError = error
  }
  assert.notEqual(corruptError, null)
  assert.equal(corruptError.status, 2)
  assert.match(String(corruptError.stderr), /invalid JSON in baseline summary/)

  // Significant regression fails only with --fail-on-regression.
  const slowInput = join(dir, 'slow.txt')
  const slowSummary = join(dir, 'slow-summary.json')
  writeFileSync(slowInput, `${sampleOutput({ value: 1500, secondPackage: 2000 })}\n`, 'utf8')
  execFileSync(
    process.execPath,
    [
      summaryScript,
      '--input',
      slowInput,
      '--out',
      slowSummary,
      '--commit',
      'feedface',
      '--go-version',
      'go1.27.5',
      '--benchtime',
      '300ms',
      '--count',
      '1',
    ],
    { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] },
  )
  const advisory = execFileSync(
    process.execPath,
    [
      compareScript,
      '--baseline',
      summary,
      '--current',
      slowSummary,
      '--out',
      comparison,
      '--tolerance-percent',
      '10',
    ],
    { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] },
  )
  assert.match(advisory, /regression/)
  assert.equal(JSON.parse(readFileSync(comparison, 'utf8')).counts.regressions, 1)
  let regressionError = null
  try {
    execFileSync(
      process.execPath,
      [
        compareScript,
        '--baseline',
        summary,
        '--current',
        slowSummary,
        '--tolerance-percent',
        '10',
        '--fail-on-regression',
      ],
      { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] },
    )
  } catch (error) {
    regressionError = error
  }
  assert.notEqual(regressionError, null)
  assert.equal(regressionError.status, 1)
  assert.match(String(regressionError.stderr), /1 significant regression/)

  // A different runner CPU must not fail --fail-on-regression: time metrics are incomparable.
  const otherCpuInput = join(dir, 'other-cpu.txt')
  const otherCpuSummary = join(dir, 'other-cpu-summary.json')
  writeFileSync(
    otherCpuInput,
    `${sampleOutput({ value: 2000, secondPackage: 4000, cpu: 'Different CPU' })}\n`,
    'utf8',
  )
  execFileSync(
    process.execPath,
    [
      summaryScript,
      '--input',
      otherCpuInput,
      '--out',
      otherCpuSummary,
      '--commit',
      'deadbeef',
      '--go-version',
      'go1.27.5',
      '--benchtime',
      '300ms',
      '--count',
      '3',
    ],
    { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] },
  )
  execFileSync(
    process.execPath,
    [
      compareScript,
      '--baseline',
      summary,
      '--current',
      otherCpuSummary,
      '--out',
      comparison,
      '--tolerance-percent',
      '10',
      '--fail-on-regression',
    ],
    { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] },
  )
  const otherCpu = JSON.parse(readFileSync(comparison, 'utf8'))
  assert.equal(otherCpu.counts.regressions, 0)
  assert.equal(otherCpu.counts.incomparable, 2)
  assert.match(otherCpu.warnings.join('\n'), /environment mismatch cpu/)
})

function pairedBenchmarkIntegrationAvailable() {
  try {
    execFileSync('git', ['--version'], { stdio: 'ignore' })
    execFileSync('go', ['version'], { stdio: 'ignore' })
    return true
  } catch {
    return false
  }
}

test('benchmark-paired runs baseline and current benchmarks sequentially on the same environment', (t) => {
  if (!pairedBenchmarkIntegrationAvailable()) {
    t.skip('requires git and Go')
    return
  }
  const dir = mkdtempSync(join(tmpdir(), 'remilia-bench-paired-'))
  t.after(() => rmSync(dir, { recursive: true, force: true }))
  const repoDir = join(dir, 'repo')
  const outDir = join(dir, 'out')
  mkdirSync(repoDir, { recursive: true })
  const gitRun = (args) =>
    execFileSync('git', args, {
      cwd: repoDir,
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'pipe'],
    }).trim()
  gitRun(['init', '-q'])
  gitRun(['config', 'user.email', 'paired@example.test'])
  gitRun(['config', 'user.name', 'Paired Test'])
  writeFileSync(
    join(repoDir, 'go.mod'),
    'module example.com/pairedtest\n\ngo 1.27\n',
    'utf8',
  )
  writeFileSync(
    join(repoDir, 'bench_test.go'),
    [
      'package pairedtest',
      '',
      'import "testing"',
      '',
      'func BenchmarkPaired(b *testing.B) {',
      '\tfor i := 0; i < b.N; i++ {',
      '\t}',
      '}',
      '',
    ].join('\n'),
    'utf8',
  )
  gitRun(['add', '.'])
  gitRun(['commit', '-q', '-m', 'baseline'])
  const baselineCommit = gitRun(['rev-parse', 'HEAD'])
  writeFileSync(
    join(repoDir, 'bench_test.go'),
    [
      'package pairedtest',
      '',
      'import "testing"',
      '',
      '// New version marker.',
      'func BenchmarkPaired(b *testing.B) {',
      '\tfor i := 0; i < b.N; i++ {',
      '\t}',
      '}',
      '',
    ].join('\n'),
    'utf8',
  )
  gitRun(['add', '.'])
  gitRun(['commit', '-q', '-m', 'current'])
  const currentCommit = gitRun(['rev-parse', 'HEAD'])
  const statusBefore = gitRun(['status', '--porcelain'])

  const stdout = execFileSync(
    process.execPath,
    [
      pairedScript,
      '--repo',
      repoDir,
      '--out-dir',
      outDir,
      '--baseline-commit',
      baselineCommit,
      '--benchtime',
      '1ms',
      '--count',
      '1',
      '--current-label',
      'nightly',
    ],
    { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] },
  )
  assert.match(stdout, /paired benchmark baseline: ran/)
  assert.match(stdout, /paired benchmark current: ran/)
  const baseline = JSON.parse(readFileSync(join(outDir, 'baseline-benchmark-summary.json'), 'utf8'))
  const current = JSON.parse(readFileSync(join(outDir, 'benchmark-summary.json'), 'utf8'))
  const status = JSON.parse(readFileSync(join(outDir, 'paired-benchmark-status.json'), 'utf8'))
  assert.equal(baseline.metadata.commit, baselineCommit)
  assert.equal(baseline.metadata.label, 'baseline')
  assert.equal(current.metadata.commit, currentCommit)
  assert.equal(current.metadata.label, 'nightly')
  assert.equal(baseline.metadata.cpu, current.metadata.cpu)
  assert.equal(baseline.seriesCount, 1)
  assert.equal(current.seriesCount, 1)
  assert.equal(status.baseline.ran, true)
  assert.equal(status.current.ran, true)
  assert.equal(status.order, 'ab')
  assert.equal(status.warmup, false)
  assert.equal(baseline.paired.passes, 1)
  assert.equal(current.paired.passes, 1)
  assert.ok(readFileSync(join(outDir, 'baseline-benchmarks.txt'), 'utf8').includes('BenchmarkPaired'))
  assert.ok(readFileSync(join(outDir, 'benchmarks.txt'), 'utf8').includes('BenchmarkPaired'))
  assert.equal(gitRun(['status', '--porcelain']), statusBefore)
  const worktrees = gitRun(['worktree', 'list', '--porcelain'])
  assert.equal((worktrees.match(/^worktree /gm) || []).length, 1)

  // Optional ABBA + warmup mode combines two passes per side and records sequence.
  const abbaOut = join(dir, 'out-abba')
  execFileSync(
    process.execPath,
    [
      pairedScript,
      '--repo',
      repoDir,
      '--out-dir',
      abbaOut,
      '--baseline-commit',
      baselineCommit,
      '--order',
      'abba',
      '--warmup',
      '--benchtime',
      '1ms',
      '--count',
      '1',
    ],
    { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] },
  )
  const abbaBaseline = JSON.parse(readFileSync(join(abbaOut, 'baseline-benchmark-summary.json'), 'utf8'))
  const abbaCurrent = JSON.parse(readFileSync(join(abbaOut, 'benchmark-summary.json'), 'utf8'))
  const abbaStatus = JSON.parse(readFileSync(join(abbaOut, 'paired-benchmark-status.json'), 'utf8'))
  assert.equal(abbaStatus.order, 'abba')
  assert.deepEqual(abbaStatus.orderSequence, ['baseline', 'current', 'current', 'baseline'])
  assert.equal(abbaStatus.warmup, true)
  assert.equal(abbaStatus.baseline.expectedPasses, 2)
  assert.equal(abbaStatus.baseline.completedPasses, 2)
  assert.equal(abbaStatus.current.expectedPasses, 2)
  assert.equal(abbaStatus.current.completedPasses, 2)
  assert.equal(abbaStatus.baseline.warmup.ran, true)
  assert.equal(abbaStatus.current.warmup.ran, true)
  assert.equal(abbaStatus.baseline.runs.length, 2)
  assert.equal(abbaStatus.current.runs.length, 2)
  assert.equal(abbaBaseline.metadata.count, 2)
  assert.equal(abbaCurrent.metadata.count, 2)
  assert.equal(abbaBaseline.paired.passes, 2)
  assert.equal(abbaCurrent.paired.passes, 2)
  assert.equal(abbaBaseline.series[0].metrics.nsPerOp.count, 2)
  assert.equal(abbaCurrent.series[0].metrics.nsPerOp.count, 2)
  assert.ok(readFileSync(join(abbaOut, 'baseline-benchmarks-warmup.txt'), 'utf8').includes('BenchmarkPaired'))
  assert.ok(readFileSync(join(abbaOut, 'benchmarks-warmup.txt'), 'utf8').includes('BenchmarkPaired'))
  assert.equal(gitRun(['status', '--porcelain']), statusBefore)
  const abbaWorktrees = gitRun(['worktree', 'list', '--porcelain'])
  assert.equal((abbaWorktrees.match(/^worktree /gm) || []).length, 1)

  const skippedOut = join(dir, 'out-skipped')
  execFileSync(
    process.execPath,
    [
      pairedScript,
      '--repo',
      repoDir,
      '--out-dir',
      skippedOut,
      '--baseline-commit',
      '',
      '--benchtime',
      '1ms',
      '--count',
      '1',
    ],
    { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] },
  )
  const skippedStatus = JSON.parse(readFileSync(join(skippedOut, 'paired-benchmark-status.json'), 'utf8'))
  assert.equal(skippedStatus.baseline.ran, false)
  assert.equal(skippedStatus.current.ran, true)
  assert.match(
    execFileSync(process.execPath, [pairedScript, '--help'], { encoding: 'utf8' }),
    /--baseline-commit/,
  )
  let badOrder = null
  try {
    execFileSync(
      process.execPath,
      [pairedScript, '--out-dir', join(dir, 'bad'), '--order', 'abc'],
      { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] },
    )
  } catch (error) {
    badOrder = error
  }
  assert.notEqual(badOrder, null)
  assert.equal(badOrder.status, 2)
  assert.match(String(badOrder.stderr), /invalid --order/)
})
