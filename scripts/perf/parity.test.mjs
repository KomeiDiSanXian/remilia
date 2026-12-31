// v1/v2 parity harness tooling tests (#641).
//   node --test scripts/perf/parity.test.mjs
import assert from 'node:assert/strict'
import { execFileSync, spawnSync } from 'node:child_process'
import { existsSync, mkdirSync, mkdtempSync, readFileSync, readdirSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join, resolve } from 'node:path'
import test from 'node:test'
import { fileURLToPath } from 'node:url'

import {
  V1_FIXTURES,
  WORKLOAD_MATRIX,
  aggregateSideOutput,
  buildParityReport,
  cleanupStaleRuns,
  pairWorkloadBenchmarks,
  renderParityMarkdown,
  validateWorkloadMatrix,
} from './parity-lib.mjs'

const scriptDir = dirname(fileURLToPath(import.meta.url))
const repo = resolve(scriptDir, '..', '..')
const runParityScript = join(scriptDir, 'run-parity.mjs')

const benchOutput = (pkg, lines) =>
  ['goos: linux', 'goarch: amd64', `pkg: ${pkg}`, 'cpu: Test CPU', ...lines, 'PASS'].join('\n')

test('workload matrix validates paired workloads, explicit N/A rationale and fixtures', () => {
  const result = validateWorkloadMatrix(WORKLOAD_MATRIX)
  assert.deepEqual(result, { ok: true, errors: [] })
  const ids = new Set(WORKLOAD_MATRIX.map((item) => item.id))
  for (const id of ['engine', 'command', 'permission', 'fsm', 'state-kv', 'sqlite', 'onebot', 'qq']) {
    assert.ok(ids.has(id), `paired workload ${id} present`)
  }
  for (const id of ['state-memory', 'runtime-chat', 'fileoutbox', 'wal-spool']) {
    const item = WORKLOAD_MATRIX.find((entry) => entry.id === id)
    assert.ok(item, `explicit N/A workload ${id} present`)
    assert.equal(item.v1, null)
    assert.ok(item.na && item.na.length > 10, `${id} has rationale`)
  }
  for (const fixture of V1_FIXTURES) {
    assert.ok(existsSync(join(repo, 'scripts', 'perf', 'v1', fixture)), `fixture exists: ${fixture}`)
  }
  const invalid = validateWorkloadMatrix([
    { id: 'x', area: 'area', v1: { package: './a', pattern: 'X' }, v2: { package: './b', pattern: 'X' } },
    { id: 'x', area: 'area', v2: { package: './c', pattern: 'Y' }, na: '' },
  ])
  assert.equal(invalid.ok, false)
  assert.ok(invalid.errors.some((error) => error.includes('duplicate workload id')))
  assert.ok(invalid.errors.some((error) => error.includes('missing explicit rationale')))
})

test('aggregate and pair preserve medians, min, package attribution and unmatched sides', () => {
  const v1 = aggregateSideOutput(
    benchOutput('github.com/KomeiDiSanXian/remilia/core/engine', [
      'BenchmarkParityEmpty-1    100    120 ns/op    16 B/op    1 allocs/op',
      'BenchmarkParityEmpty-1    100    100 ns/op    16 B/op    1 allocs/op',
      'BenchmarkParityEmpty-1    100    140 ns/op    16 B/op    1 allocs/op',
      'BenchmarkParityV1Only-1   100     50 ns/op',
    ]),
  )
  const v2 = aggregateSideOutput(
    benchOutput('github.com/KomeiDiSanXian/remilia/v2/engine', [
      'BenchmarkParityEmpty-1    100    110 ns/op    20 B/op    1 allocs/op',
      'BenchmarkParityEmpty-1    100    130 ns/op    20 B/op    1 allocs/op',
      'BenchmarkParityEmpty-1    100    120 ns/op    20 B/op    1 allocs/op',
      'BenchmarkParityV2Only-1   100     60 ns/op',
    ]),
  )
  assert.equal(v1.benchmarks.BenchmarkParityEmpty.nsPerOp.median, 120)
  assert.equal(v1.benchmarks.BenchmarkParityEmpty.nsPerOp.min, 100)
  assert.equal(v1.benchmarks.BenchmarkParityEmpty.nsPerOp.count, 3)
  assert.equal(v1.benchmarks.BenchmarkParityEmpty.allocsPerOp.median, 1)
  assert.equal(v1.metadata.packages.length, 1)
  const paired = pairWorkloadBenchmarks(
    { id: 'engine', area: 'engine' },
    v1,
    v2,
  )
  assert.equal(paired.pairs.length, 1)
  assert.equal(paired.pairs[0].id, 'BenchmarkParityEmpty')
  assert.equal(paired.pairs[0].relativeMedian, 1)
  assert.equal(paired.pairs[0].relativeMin, 1.1)
  assert.equal(paired.pairs[0].deltaPercent, 0)
  assert.equal(paired.v1Only.length, 1)
  assert.equal(paired.v2Only.length, 1)

  // Explicit pair aliases (SQLite Create/First -> Put/10/Get/10).
  const sqliteWorkload = WORKLOAD_MATRIX.find((item) => item.id === 'sqlite')
  const sqlitePairs = pairWorkloadBenchmarks(
    sqliteWorkload,
    aggregateSideOutput(
      benchOutput('github.com/.../infra/storage', [
        'BenchmarkParitySQLite/Create-1 100 500 ns/op',
        'BenchmarkParitySQLite/First-1 100 400 ns/op',
      ]),
    ),
    aggregateSideOutput(
      benchOutput('github.com/.../state/sqlitestore', [
        'BenchmarkParityStore/Put/10-1 100 250 ns/op',
        'BenchmarkParityStore/Get/10-1 100 200 ns/op',
      ]),
    ),
  )
  assert.equal(sqlitePairs.pairs.length, 2)
  assert.equal(sqlitePairs.pairs[0].id, 'Create')
  assert.equal(sqlitePairs.pairs[0].relativeMedian, 0.5)
  assert.equal(sqlitePairs.pairs[1].id, 'First')
  assert.equal(sqlitePairs.pairs[1].relativeMedian, 0.5)
})

test('buildParityReport and markdown include metadata, relative medians and explicit N/A', () => {
  const results = [
    {
      workload: WORKLOAD_MATRIX.find((item) => item.id === 'command'),
      v1: aggregateSideOutput(benchOutput('v1/command', ['BenchmarkParityParse/Simple-1 100 200 ns/op'])),
      v2: aggregateSideOutput(benchOutput('v2/command', ['BenchmarkParityParse/Simple-1 100 150 ns/op'])),
    },
    {
      workload: WORKLOAD_MATRIX.find((item) => item.id === 'runtime-chat'),
      v1: null,
      v2: aggregateSideOutput(benchOutput('v2/runtime', ['BenchmarkChatRunner/chats=1-1 100 900 ns/op'])),
    },
  ]
  const report = buildParityReport({
    generatedAt: '2026-12-19T00:00:00.000Z',
    metadata: {
      v1Ref: 'v1-archived',
      v1Commit: '430789eb4a1d01be0b460c0e17497b73fe4f8b5a',
      v2Commit: 'bbf7f3521234',
      goVersion: 'go1.27.5',
      goos: 'linux',
      goarch: 'amd64',
      cpu: 'Test CPU',
      benchtime: '100ms',
      count: 1,
      v1WorktreeRemoved: true,
      repoCleanBefore: true,
      repoCleanAfter: true,
    },
    results,
  })
  assert.equal(report.schemaVersion, 1)
  assert.equal(report.summary.pairedCount, 1)
  assert.equal(report.summary.naCount, 1)
  assert.equal(report.workloads[0].pairs[0].relativeMedian, 0.75)
  assert.equal(report.workloads[0].pairs[0].reviewStatus, 'v2-faster')
  assert.equal(report.flagged.length, 1)
  assert.equal(report.na[0].id, 'runtime-chat')
  assert.match(report.na[0].na, /v1 has no Runtime\/ChatRunner/)
  const markdown = renderParityMarkdown(report)
  assert.match(markdown, /v1 ref \/ commit/)
  assert.match(markdown, /0\.750/)
  assert.match(markdown, /显式 N\/A/)
  assert.match(markdown, /runtime-chat/)
  assert.match(markdown, /removed=true/)
  assert.match(markdown, /需人工复核的显著差异/)
})

test('parity report flags large relative deltas for human review without failing the run', () => {
  const workload = WORKLOAD_MATRIX.find((item) => item.id === 'permission')
  const results = [
    {
      workload,
      v1: aggregateSideOutput(
        benchOutput('v1/permission', [
          'BenchmarkParityAuthorize/Grant/Exact-1 100 20 ns/op',
          'BenchmarkParityAuthorize/Within-1 100 100 ns/op',
        ]),
      ),
      v2: aggregateSideOutput(
        benchOutput('v2/permission', [
          'BenchmarkParityAuthorize/Grant/Exact-1 100 100 ns/op',
          'BenchmarkParityAuthorize/Within-1 100 110 ns/op',
        ]),
      ),
    },
  ]
  const report = buildParityReport({
    generatedAt: '2026-12-31T00:00:00.000Z',
    metadata: { cpu: 'Test CPU', benchtime: '100ms', count: 1 },
    results,
  })
  assert.equal(report.summary.reviewThresholdPercent, 25)
  assert.equal(report.summary.slowerCount, 1)
  assert.equal(report.summary.fasterCount, 0)
  assert.equal(report.summary.flaggedCount, 1)
  assert.equal(report.flagged.length, 1)
  assert.equal(report.flagged[0].workload, 'permission')
  assert.equal(report.flagged[0].id, 'BenchmarkParityAuthorize/Grant/Exact')
  assert.equal(report.flagged[0].reviewStatus, 'v2-slower')
  assert.equal(report.flagged[0].relativeMedian, 5)
  const pairs = new Map(report.workloads[0].pairs.map((pair) => [pair.id, pair]))
  assert.equal(pairs.get('BenchmarkParityAuthorize/Grant/Exact').reviewStatus, 'v2-slower')
  assert.equal(pairs.get('BenchmarkParityAuthorize/Within').reviewStatus, 'within-threshold')
  const markdown = renderParityMarkdown(report)
  assert.match(markdown, /需人工复核的显著差异/)
  assert.match(markdown, /BenchmarkParityAuthorize\/Grant\/Exact/)
  assert.match(markdown, /v2 慢于 v1/)
  assert.match(markdown, /±25%/)
})

test('cleanupStaleRuns removes dead runs but preserves active parallel runs', () => {
  const root = mkdtempSync(join(tmpdir(), 'parity-cleanup-test-'))
  try {
    const active = join(root, 'remilia-parity-active')
    const stale = join(root, 'remilia-parity-stale')
    const corrupt = join(root, 'remilia-parity-corrupt')
    const unrelated = join(root, 'other')
    for (const dir of [active, stale, corrupt, unrelated]) mkdirSync(join(dir, 'v1'), { recursive: true })
    writeFileSync(join(active, 'run.json'), JSON.stringify({ pid: 111 }), 'utf8')
    writeFileSync(join(stale, 'run.json'), JSON.stringify({ pid: 222 }), 'utf8')
    writeFileSync(join(corrupt, 'run.json'), '{bad-json', 'utf8')
    const removedWorktrees = []
    const removed = cleanupStaleRuns({
      tmpRoot: root,
      isPidAlive: (pid) => pid === 111,
      removeWorktree: (v1Dir) => removedWorktrees.push(v1Dir),
    })
    assert.deepEqual(removed.sort(), ['remilia-parity-corrupt', 'remilia-parity-stale'])
    assert.equal(existsSync(active), true)
    assert.equal(existsSync(stale), false)
    assert.equal(existsSync(corrupt), false)
    assert.equal(existsSync(unrelated), true)
    assert.equal(removedWorktrees.length, 2)
  } finally {
    rmSync(root, { recursive: true, force: true })
  }
})

test('run-parity CLI fails clearly for missing v1 ref without worktree/temp mutations', () => {
  const dir = mkdtempSync(join(tmpdir(), 'parity-missing-ref-'))
  try {
    const out = join(dir, 'out')
    const tmp = join(dir, 'tmp')
    const before = execFileSync('git', ['status', '--porcelain'], { cwd: repo, encoding: 'utf8' })
    const result = spawnSync(
      process.execPath,
      [runParityScript, '--v1-ref', 'does-not-exist-641', '--out-dir', out, '--tmp-root', tmp],
      { cwd: repo, encoding: 'utf8' },
    )
    assert.notEqual(result.status, 0)
    assert.match(result.stderr, /v1 ref "does-not-exist-641" not found/)
    assert.equal(existsSync(out), false)
    assert.equal(existsSync(tmp), false)
    const after = execFileSync('git', ['status', '--porcelain'], { cwd: repo, encoding: 'utf8' })
    assert.equal(after, before)
  } finally {
    rmSync(dir, { recursive: true, force: true })
  }
})

function parityIntegrationAvailable() {
  try {
    execFileSync('go', ['version'], { stdio: 'ignore' })
    execFileSync('git', ['rev-parse', '--verify', 'v1-archived^{commit}'], { cwd: repo, stdio: 'ignore' })
    return true
  } catch {
    return false
  }
}

test(
  'run-parity CLI smoke creates/cleans temporary worktree, emits JSON/markdown and leaves repo unchanged',
  { skip: !parityIntegrationAvailable() && 'requires Go and local v1-archived ref' },
  (t) => {
    const dir = mkdtempSync(join(tmpdir(), 'parity-smoke-'))
    t.after(() => rmSync(dir, { recursive: true, force: true }))
    const out = join(dir, 'out')
    const tmp = join(dir, 'tmp')
    const before = execFileSync('git', ['status', '--porcelain'], { cwd: repo, encoding: 'utf8' })
    const result = spawnSync(
      process.execPath,
      [
        runParityScript,
        '--subset',
        'command',
        '--benchtime',
        '1x',
        '--count',
        '1',
        '--out-dir',
        out,
        '--tmp-root',
        tmp,
      ],
      { cwd: repo, encoding: 'utf8', timeout: 600000 },
    )
    assert.equal(result.status, 0, `stdout=${result.stdout}\nstderr=${result.stderr}`)
    const report = JSON.parse(readFileSync(join(out, 'parity-report.json'), 'utf8'))
    assert.equal(report.schemaVersion, 1)
    assert.match(report.metadata.v1Commit, /^[0-9a-f]{40}$/)
    assert.match(report.metadata.v2Commit, /^[0-9a-f]{40}$/)
    assert.ok(report.metadata.goVersion.startsWith('go'))
    assert.equal(report.metadata.goos.length > 0, true)
    assert.equal(report.metadata.v1WorktreeRemoved, true)
    assert.equal(report.metadata.repoStatusUnchanged, true)
    const command = report.workloads.find((item) => item.id === 'command')
    assert.equal(command.status, 'paired')
    assert.ok(command.pairs.length >= 5)
    assert.ok(command.pairs.every((pair) => pair.v1 && pair.v2 && pair.relativeMedian > 0))
    assert.ok(existsSync(join(out, 'parity-summary.md')))
    assert.ok(existsSync(join(out, 'raw', 'command-v1.txt')))
    assert.ok(existsSync(join(out, 'raw', 'command-v2.txt')))
    // Temp run directory and worktree must be gone; active unrelated tmp files unaffected.
    assert.equal(existsSync(tmp) ? readdirSync(tmp).filter((name) => name.startsWith('remilia-parity-')).length : 0, 0)
    const after = execFileSync('git', ['status', '--porcelain'], { cwd: repo, encoding: 'utf8' })
    assert.equal(after, before)
  },
)
