// test-quality-lib / check-test-quality 的单元测试（#405）：
//   node --test scripts/test-quality.test.mjs
import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import test from 'node:test'
import { fileURLToPath } from 'node:url'

import {
  discoverFuzzTargets,
  findSkippedServiceTests,
  parseBenchmarkOutput,
  parseCoverageProfile,
  parseGoTestResults,
  summarizeCoverageAreas,
  validateQualityEvidence,
} from './test-quality-lib.mjs'

const scriptPath = fileURLToPath(new URL('./check-test-quality.mjs', import.meta.url))

const PROFILE = `mode: atomic
github.com/KomeiDiSanXian/remilia/v2/state/filestore/store.go:10.1,12.2 4 1
github.com/KomeiDiSanXian/remilia/v2/state/filestore/store.go:20.1,22.2 6 0
github.com/KomeiDiSanXian/remilia/v2/transport/onebot/codec.go:1.1,2.2 10 1
github.com/KomeiDiSanXian/remilia/v2/engine/engine.go:1.1,2.2 10 0
`

function event(action, extra = {}) {
  return JSON.stringify({ Time: '2026-12-19T00:00:00Z', Action: action, ...extra })
}

function testJsonl(entries) {
  const lines = []
  for (const entry of entries) {
    lines.push(event('run', { Package: entry.pkg, Test: entry.test }))
    for (const line of entry.output ?? []) {
      lines.push(
        event('output', { Package: entry.pkg, Test: entry.test, Output: `${line}\n` }),
      )
    }
    lines.push(event(entry.action, { Package: entry.pkg, Test: entry.test }))
  }
  return lines.join('\n')
}

test('parseCoverageProfile aggregates statements and strips module paths', () => {
  const profile = parseCoverageProfile(PROFILE)
  assert.equal(profile.mode, 'atomic')
  assert.equal(profile.totalStatements, 30)
  assert.equal(profile.coveredStatements, 14)
  assert.equal(profile.percent, 46.67)
  assert.equal(profile.files['state/filestore/store.go'].statements, 10)
  assert.equal(profile.files['state/filestore/store.go'].coveredStatements, 4)
})

test('parseCoverageProfile rejects missing mode or malformed lines', () => {
  assert.throws(() => parseCoverageProfile('a.go:1.1,2.2 1 1'), /mode/)
  assert.throws(
    () => parseCoverageProfile('mode: atomic\nnot a coverage line'),
    /invalid coverage profile line/,
  )
})

test('coverage areas report advisory high-risk breakdown without global threshold', () => {
  const validation = validateQualityEvidence({ profileText: PROFILE })
  assert.equal(validation.ok, true)
  assert.equal(validation.coverage.policy.globalMinimumThreshold, null)
  assert.equal(validation.coverage.policy.overallTrend, 'advisory')
  const areas = summarizeCoverageAreas(parseCoverageProfile(PROFILE))
  const state = areas.find((area) => area.id === 'state-persistence')
  assert.equal(state.statements, 10)
  assert.equal(state.percent, 40)
  assert.equal(state.advisory, true)
  const transport = areas.find((area) => area.id === 'platform-adapters')
  assert.equal(transport.percent, 100)
})

test('low overall coverage still passes when no service skip is required', () => {
  const validation = validateQualityEvidence({
    profileText: 'mode: atomic\nexample.com/x/a.go:1.1,1.2 100 0\n',
  })
  assert.equal(validation.ok, true)
  assert.equal(validation.coverage.percent, 0)
})

test('empty coverage profile fails the blocking evidence check', () => {
  const validation = validateQualityEvidence({ profileText: 'mode: atomic\n' })
  assert.equal(validation.ok, false)
  assert.match(validation.errors.join('\n'), /no executable statements/)
})

test('service test skips fail when Redis/etcd services are required', () => {
  const results = testJsonl([
    {
      pkg: 'github.com/KomeiDiSanXian/remilia/v2/state/redisstore',
      test: 'TestStateConformance',
      action: 'skip',
      output: ['    redis_test.go:38: REDIS_URL not set; skipping Redis state integration test'],
    },
    {
      pkg: 'github.com/KomeiDiSanXian/remilia/v2/engine',
      test: 'TestEngineBasic',
      action: 'pass',
    },
  ])
  const parsed = parseGoTestResults(results)
  const skipped = findSkippedServiceTests(parsed)
  assert.equal(skipped.length, 1)
  assert.match(skipped[0].skipReason, /REDIS_URL not set/)

  const validation = validateQualityEvidence({
    resultsText: results,
    requireServices: true,
  })
  assert.equal(validation.ok, false)
  assert.match(validation.errors.join('\n'), /service tests were skipped/)
  assert.equal(validation.tests.summary.passed, 1)
  assert.equal(validation.tests.summary.skipped, 1)

  const optional = validateQualityEvidence({ resultsText: results })
  assert.equal(optional.ok, true)
  assert.equal(optional.tests.serviceSkippedTests.length, 1)
})

test('known non-service skips and non-service packages do not trip service gate', () => {
  const results = testJsonl([
    {
      pkg: 'github.com/KomeiDiSanXian/remilia/v2/chaos',
      test: 'TestKill9Helper',
      action: 'skip',
      output: ['    kill_linux_test.go:22: helper process'],
    },
    {
      pkg: 'github.com/KomeiDiSanXian/remilia/v2/transport/conformance',
      test: 'TestDecodeFixtures',
      action: 'skip',
      output: ['    conformance_test.go:694: 适配器没有被动回复凭证'],
    },
    {
      pkg: 'github.com/KomeiDiSanXian/remilia/v2/engine',
      test: 'TestEngineBasic',
      action: 'pass',
    },
  ])
  const validation = validateQualityEvidence({
    resultsText: results,
    requireServices: true,
  })
  assert.equal(validation.ok, true, validation.errors.join('\n'))
  assert.equal(validation.tests.summary.skipped, 2)
  assert.equal(validation.tests.serviceSkippedTests.length, 0)
})

test('empty test results are rejected as incomplete evidence', () => {
  const validation = validateQualityEvidence({ resultsText: '' })
  assert.equal(validation.ok, false)
  assert.match(validation.errors.join('\n'), /no executed tests/)
})

test('failed tests in results are rejected even if coverage profile exists', () => {
  const results = testJsonl([
    {
      pkg: 'github.com/KomeiDiSanXian/remilia/v2/state',
      test: 'TestStateCAS',
      action: 'fail',
      output: ['    cas_test.go:10: expected value mismatch'],
    },
  ])
  const validation = validateQualityEvidence({
    profileText: PROFILE,
    resultsText: results,
  })
  assert.equal(validation.ok, false)
  assert.match(validation.errors.join('\n'), /1 failed test/)
})

test('check-test-quality CLI writes summary and fails on skipped service tests', (t) => {
  const dir = mkdtempSync(join(tmpdir(), 'remilia-quality-'))
  t.after(() => rmSync(dir, { recursive: true, force: true }))
  const profilePath = join(dir, 'coverage.out')
  const resultsPath = join(dir, 'results.jsonl')
  const summaryPath = join(dir, 'summary.json')
  writeFileSync(profilePath, PROFILE, 'utf8')
  writeFileSync(
    resultsPath,
    testJsonl([
      {
        pkg: 'github.com/KomeiDiSanXian/remilia/v2/lease/etcdlease',
        test: 'TestLease',
        action: 'skip',
        output: ['    etcd_test.go:21: ETCD_ENDPOINTS not set'],
      },
      {
        pkg: 'github.com/KomeiDiSanXian/remilia/v2/engine',
        test: 'TestEngineBasic',
        action: 'pass',
      },
    ]),
    'utf8',
  )

  let failure = null
  try {
    execFileSync(
      process.execPath,
      [
        scriptPath,
        '--profile',
        profilePath,
        '--results',
        resultsPath,
        '--require-services',
        '--label',
        'cli-check',
        '--summary',
        summaryPath,
      ],
      { cwd: dir, encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] },
    )
  } catch (error) {
    failure = error
  }
  assert.notEqual(failure, null, 'skipped etcd test must fail --require-services')
  assert.match(String(failure.stderr), /Redis\/etcd service tests were skipped/)
  assert.equal(failure.status, 1)

  const passResultsPath = join(dir, 'pass-results.jsonl')
  writeFileSync(
    passResultsPath,
    testJsonl([
      {
        pkg: 'github.com/KomeiDiSanXian/remilia/v2/state/redisstore',
        test: 'TestStateConformance',
        action: 'pass',
      },
    ]),
    'utf8',
  )
  const stdout = execFileSync(
    process.execPath,
    [
      scriptPath,
      '--profile',
      profilePath,
      '--results',
      passResultsPath,
      '--require-services',
      '--label',
      'cli-pass',
      '--summary',
      summaryPath,
    ],
    { cwd: dir, encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] },
  )
  assert.match(stdout, /advisory trend only, no global hard threshold/)
  const summary = JSON.parse(readFileSync(summaryPath, 'utf8'))
  assert.equal(summary.label, 'cli-pass')
  assert.equal(summary.serviceRequirements.skippedServiceTests, 0)
  assert.equal(summary.coverage.percent, 46.67)
})

test('parseBenchmarkOutput extracts workload metrics, package and extras', () => {
  const parsed = parseBenchmarkOutput(
    [
      'goos: linux',
      'goarch: amd64',
      'pkg: github.com/KomeiDiSanXian/remilia/v2/state/filestore',
      'cpu: Test CPU Model',
      'BenchmarkParityRegister-8         1000000              1234 ns/op             512 B/op         7 allocs/op',
      'BenchmarkThroughput-4           1       1000     1000.00 MB/s',
      'BenchmarkWALCommitDrain/backlog=100-8    20    4528842 ns/op    14865200 p99-ns    81.00 pending',
      'pkg: github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore',
      'cpu: Test CPU Model',
      'BenchmarkParityStore/Put/10-8    1000    65000 ns/op',
    ].join('\n'),
  )
  assert.equal(parsed.count, 4)
  assert.equal(parsed.benchmarks[0].name, 'BenchmarkParityRegister')
  assert.equal(parsed.benchmarks[0].fullName, 'BenchmarkParityRegister-8')
  assert.equal(parsed.benchmarks[0].package, 'github.com/KomeiDiSanXian/remilia/v2/state/filestore')
  assert.equal(parsed.benchmarks[0].cpu, 'Test CPU Model')
  assert.equal(parsed.benchmarks[0].suffix, 8)
  assert.equal(parsed.benchmarks[0].iterations, 1000000)
  assert.equal(parsed.benchmarks[0].nsPerOp, 1234)
  assert.equal(parsed.benchmarks[0].bytesPerOp, 512)
  assert.equal(parsed.benchmarks[0].allocsPerOp, 7)
  assert.equal(parsed.benchmarks[1].mbPerSec, 1000)
  assert.equal(parsed.benchmarks[2].extras['p99-ns'], 14865200)
  assert.equal(parsed.benchmarks[2].extras.pending, 81)
  assert.equal(parsed.benchmarks[2].extras['ns/op'], undefined)
  assert.equal(parsed.benchmarks[3].package, 'github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore')
  assert.deepEqual(parsed.metadata.packages, [
    'github.com/KomeiDiSanXian/remilia/v2/state/filestore',
    'github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore',
  ])
  assert.deepEqual(parsed.metadata.cpus, ['Test CPU Model'])
  assert.equal(parsed.metadata.goos, 'linux')
  assert.equal(parsed.metadata.goarch, 'amd64')
  assert.deepEqual(parsed.warnings, [])
})

test('parseBenchmarkOutput reports malformed lines without crashing', () => {
  const parsed = parseBenchmarkOutput(
    ['BenchmarkEmpty', 'BenchmarkNoMetrics-8 100 PASS', 'BenchmarkGood-8 10 20 ns/op'].join('\n'),
  )
  assert.equal(parsed.count, 1)
  assert.equal(parsed.warnings.length, 2)
  assert.match(parsed.warnings[0], /malformed benchmark line/)
  assert.match(parsed.warnings[1], /missing required metrics/)
})

test('discoverFuzzTargets finds native fuzz functions and package paths', () => {
  const targets = discoverFuzzTargets([
    {
      path: 'event/wire_fuzz_test.go',
      content: 'func FuzzDecodeEvent(f *testing.F) {}\n',
    },
    {
      path: 'root_fuzz_test.go',
      content: 'func FuzzRoot(f *testing.F) {}\nfunc TestNormal(t *testing.T) {}\n',
    },
    { path: 'engine/plain_test.go', content: 'func TestOnly(t *testing.T) {}\n' },
  ])
  assert.deepEqual(
    targets.map((target) => [target.name, target.packagePath]),
    [
      ['FuzzDecodeEvent', './event'],
      ['FuzzRoot', '.'],
    ],
  )
})
