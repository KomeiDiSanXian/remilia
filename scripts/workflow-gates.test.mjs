// CI / nightly / release workflow 门禁流程完整性测试（#405）：
//   node --test scripts/workflow-gates.test.mjs
//
// 这些断言只检查流程接线与证据完整性，不判断 Go 测试断言是否正确。
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { dirname, resolve } from 'node:path'
import test from 'node:test'
import { fileURLToPath } from 'node:url'

import {
  BACKUP_RESTORE_COMPAT_PACKAGES,
  RELEASE_CHECKLIST,
  REQUIRED_CI_JOBS,
  validateBackupRestoreCompatCoverage,
} from './release-evidence-lib.mjs'

const root = resolve(dirname(fileURLToPath(import.meta.url)), '..')

function read(path) {
  return readFileSync(resolve(root, path), 'utf8')
}

function stepBlock(yaml, name) {
  const marker = `- name: ${name}`
  const start = yaml.indexOf(marker)
  assert.notEqual(start, -1, `step ${name} exists`)
  const rest = yaml.slice(start + marker.length)
  const next = rest.search(/\n\s+- name:/)
  return next === -1 ? rest : rest.slice(0, next)
}

function jobBlock(yaml, jobId) {
  const start = yaml.search(new RegExp(`^  ${jobId}:\\s*$`, 'm'))
  assert.notEqual(start, -1, `job ${jobId} exists`)
  const rest = yaml.slice(start + 1)
  const next = rest.search(/^  [A-Za-z0-9_-]+:\s*$/m)
  return next === -1 ? rest : rest.slice(0, next)
}

test('CI PR gate keeps full race suite, services, hard fmt failure and coverage evidence', () => {
  const ci = read('.github/workflows/ci.yml')
  const fmt = jobBlock(ci, 'fmt')
  assert.match(fmt, /Fail formatting drift on pull requests/)
  assert.match(fmt, /github\.event_name == 'pull_request'/)
  assert.match(fmt, /exit 1/)
  assert.match(fmt, /create-pull-request@v8/)
  assert.match(fmt, /github\.event_name == 'push'/)

  const testJob = jobBlock(ci, 'test')
  assert.match(testJob, /image: redis:7/)
  assert.match(testJob, /quay\.io\/coreos\/etcd:v3\.5\.20/)
  assert.match(testJob, /REDIS_URL: redis:\/\/127\.0\.0\.1:6379\/0/)
  assert.match(testJob, /ETCD_ENDPOINTS: 127\.0\.0\.1:2379/)
  assert.match(testJob, /run-go-test\.mjs/)
  assert.match(testJob, /-race/)
  assert.match(testJob, /-shuffle=on/)
  assert.match(testJob, /-p 4/)
  assert.match(testJob, /check-test-quality\.mjs/)
  assert.match(testJob, /--require-services/)
  assert.match(testJob, /fail_ci_if_error: true/)
  assert.match(testJob, /pluginlint/)
  assert.match(testJob, /Repeat deterministic timing tests \(#402\)/)
  assert.match(testJob, /-count=20 -race -shuffle=on -timeout 300s \.\/scheduler/)
  assert.match(testJob, /-count=20 -race -shuffle=on -timeout 300s \.\/lease\/etcdlease/)
  const conformance = jobBlock(ci, 'conformance')
  assert.match(conformance, /go test -count=1 -race -shuffle=on -timeout 120s \.\/transport\/conformance\/\.\.\./)

  const windows = jobBlock(ci, 'windows')
  assert.match(windows, /run-go-test\.mjs/)
  assert.match(windows, /-race/)
  assert.match(windows, /-shuffle=on/)
  assert.match(windows, /-p 4/)
  assert.match(windows, /pluginlint/)
  assert.match(windows, /transport\/conformance/)
  assert.match(windows, /windows-test\.log/)
  assert.match(windows, /if: failure\(\)/)
  assert.match(windows, /upload-artifact@v7/)

  const build = jobBlock(ci, 'build')
  assert.doesNotMatch(build, /if:\s*github\.event_name == 'push'/)
  assert.match(build, /GOOS=windows GOARCH=amd64 go build/)
  assert.match(ci, /scripts\/workflow-gates\.test\.mjs/)

  const releaseConfig = jobBlock(ci, 'release-config')
  assert.match(releaseConfig, /scripts\/release-metadata\.test\.mjs/)
  assert.match(releaseConfig, /node scripts\/check-release-metadata\.mjs/)

  const guardrails = jobBlock(ci, 'guardrails')
  assert.match(guardrails, /pr-governance\.test\.mjs/)
  assert.match(guardrails, /issue-closure\.test\.mjs/)
})

test('REQUIRED_CI_JOBS matches ci.yml job ids and names', () => {
  const ci = read('.github/workflows/ci.yml')
  for (const job of REQUIRED_CI_JOBS) {
    const block = jobBlock(ci, job.id)
    assert.match(
      block,
      new RegExp(`^    name: ${job.name.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}$`, 'm'),
      `ci.yml job ${job.id} keeps expected name ${job.name}`,
    )
  }
})

test('nightly test workflow is separate from snapshot and wires services, chaos, fuzz, benchmarks and history artifacts', () => {
  const snapshot = read('.github/workflows/nightly.yml')
  assert.match(snapshot, /^name: Nightly Snapshot$/m)
  const nightly = read('.github/workflows/nightly-tests.yml')
  assert.match(nightly, /^name: Nightly Tests$/m)
  assert.match(nightly, /cron:/)
  assert.match(nightly, /workflow_dispatch:/)

  for (const jobId of ['suite', 'fault', 'fuzz', 'benchmark', 'report']) {
    assert.ok(jobBlock(nightly, jobId).length > 0, `nightly job ${jobId} exists`)
  }
  const suite = jobBlock(nightly, 'suite')
  assert.match(suite, /image: redis:7/)
  assert.match(suite, /quay\.io\/coreos\/etcd:v3\.5\.20/)
  assert.match(suite, /run-go-test\.mjs/)
  assert.match(suite, /-race/)
  assert.match(suite, /-shuffle=on/)
  assert.match(suite, /--require-services/)
  assert.match(suite, /retention-days: 90/)

  const fault = jobBlock(nightly, 'fault')
  assert.match(fault, /-count=5/)
  assert.match(fault, /\.\/chaos\/\.\.\./)
  assert.match(fault, /-count=50/)
  assert.match(fault, /-count=100/)
  assert.match(fault, /retention-days: 90/)

  const fuzz = jobBlock(nightly, 'fuzz')
  assert.match(fuzz, /fuzz-smoke\.mjs/)
  assert.match(fuzz, /\^Fuzz/)

  const benchmark = jobBlock(nightly, 'benchmark')
  const paired = read('scripts/benchmark-paired.mjs')
  assert.match(paired, /'-bench'/)
  assert.match(paired, /-count=\$\{runCount\}/)
  assert.match(paired, /-benchtime=\$\{runBenchtime\}/)
  assert.match(paired, /'-cpu=1'/)
  assert.match(paired, /'-p',\s*'1'/)
  assert.match(paired, /'\.\/\.\.\.'/)
  assert.match(benchmark, /fetch-depth: 0/)
  assert.match(benchmark, /remilia-bench --suite smoke/)
  assert.match(benchmark, /benchmark-paired\.mjs/)
  assert.match(benchmark, /--baseline-commit/)
  assert.match(benchmark, /--current-label nightly --benchtime 300ms --count 3/)
  assert.match(benchmark, /--order "\$\{\{ inputs\.benchmark_order \|\| 'ab' \}\}"/)
  assert.match(benchmark, /--warmup/)
  assert.match(benchmark, /benchmark-compare\.mjs/)
  assert.match(benchmark, /--baseline nightly-artifacts\/baseline-benchmark-summary\.json/)
  assert.match(benchmark, /--allow-missing-baseline/)
  assert.match(benchmark, /nightly-benchmark-baseline/)
  assert.match(benchmark, /--limit 30/)
  assert.match(benchmark, /run-parity\.mjs/)
  assert.match(benchmark, /--subset command,permission/)
  assert.match(benchmark, /retention-days: 90/)
  assert.match(jobBlock(nightly, 'report'), /--benchmark-comparison nightly-artifacts\/benchmark-comparison\.json/)
  assert.match(jobBlock(nightly, 'report'), /--paired-status nightly-artifacts\/paired-benchmark-status\.json/)
  assert.match(jobBlock(nightly, 'report'), /--parity-report nightly-artifacts\/parity\/parity-report\.json/)

  const report = jobBlock(nightly, 'report')
  assert.match(report, /if: always\(\)/)
  assert.match(report, /needs: \[suite, fault, fuzz, benchmark\]/)
  assert.match(report, /nightly-report\.mjs/)
  assert.match(report, /nightly-summary\.json/)
  assert.match(report, /retention-days: 90/)
})

test('release workflows gate publishing on CI evidence and release verification checklist', () => {
  for (const file of ['release-framework.yml', 'release-distribution.yml']) {
    const yaml = read(`.github/workflows/${file}`)
    assert.match(yaml, /check-release-ci\.mjs --repo|check-release-ci\.mjs \\/)
    assert.match(yaml, /--mode "\$mode"/)
    assert.match(yaml, /uses: \.\/\.github\/workflows\/release-verify\.yml/)
    assert.match(yaml, /kind: (framework|distribution)/)
    assert.match(yaml, /ci_run_url: \$\{\{ needs\.validate\.outputs\.ci_run_url \}\}/)
    assert.match(yaml, /publish: \$\{\{ needs\.validate\.outputs\.publish == 'true' \}\}/)
    assert.match(yaml, /Append release verification evidence links/)
    assert.match(yaml, /Evidence artifact: \\`release-evidence-\$\{TAG\}\\`/)
  }

  const framework = read('.github/workflows/release-framework.yml')
  assert.match(jobBlock(framework, 'verify'), /needs: validate/)
  const publishFramework = jobBlock(framework, 'framework')
  assert.match(publishFramework, /needs: \[validate, verify\]/)
  assert.match(publishFramework, /--latest=false/)
  assert.match(publishFramework, /--generate-notes/)

  const distribution = read('.github/workflows/release-distribution.yml')
  assert.match(distribution, /id-token: write/)
  assert.match(distribution, /attestations: write/)
  assert.match(jobBlock(distribution, 'verify'), /needs: validate/)
  assert.match(jobBlock(distribution, 'goreleaser'), /needs: \[validate, verify\]/)
  assert.match(distribution, /--prerelease --latest=false/)
  assert.match(distribution, /--latest=false/)
  assert.match(distribution, /-dry-run/)
  assert.match(distribution, /--skip=publish,docker,announce/)
})

test('release verification workflow executes every required checklist item and uploads evidence', () => {
  const verify = read('.github/workflows/release-verify.yml')
  assert.match(verify, /workflow_call:/)
  assert.match(verify, /image: redis:7/)
  assert.match(verify, /quay\.io\/coreos\/etcd:v3\.5\.20/)
  for (const item of RELEASE_CHECKLIST) {
    for (const artifact of item.artifacts) {
      assert.ok(
        verify.includes(artifact),
        `release-verify.yml produces evidence artifact for ${item.id}: ${artifact}`,
      )
    }
  }
  assert.match(verify, /write-release-evidence\.mjs/)
  assert.match(verify, /check-release-evidence\.mjs/)
  assert.match(verify, /--require-ci/)
  assert.match(verify, /name: release-evidence-\$\{\{ inputs\.tag \}\}/)
  assert.match(verify, /retention-days: 90/)
  assert.match(verify, /transport-matrix/)
  assert.match(verify, /benchmark-paired\.mjs/)
  assert.match(verify, /--baseline-commit/)
  assert.match(verify, /--current-label release --benchtime 300ms --count 3/)
  assert.match(verify, /--order abba --warmup/)
  assert.match(verify, /benchmark-compare\.mjs/)
  assert.match(verify, /--baseline release-artifacts\/baseline-benchmark-summary\.json/)
  assert.match(verify, /remilia-bench --suite smoke/)
  assert.match(verify, /release-benchmark-baseline-\$\{\{ inputs\.tag \}\}/)
  assert.match(verify, /run-parity\.mjs/)
  assert.match(verify, /cmd\/remilia-import/)
})

test('release verification workflow runs backup/restore and version compatibility gate (#744)', () => {
  const verify = read('.github/workflows/release-verify.yml')
  const step = stepBlock(
    verify,
    'Release checklist - backup/restore and version compatibility',
  )
  const item = RELEASE_CHECKLIST.find((entry) => entry.id === 'backup-restore-compat')
  assert.ok(item, 'backup-restore-compat checklist item exists')
  for (const pkg of BACKUP_RESTORE_COMPAT_PACKAGES) {
    assert.ok(
      item.commands.some((command) => command.includes(pkg)),
      `release evidence checklist includes ${pkg}`,
    )
    assert.ok(
      step.includes(pkg),
      `release-verify backup/restore step executes ${pkg}`,
    )
  }
  for (const flag of ['-count=1', '-race', '-shuffle=on', '-run']) {
    assert.ok(step.includes(flag), `release-verify backup/restore step uses ${flag}`)
  }
  assert.match(step, /run-go-test\.mjs/)
  assert.match(step, /check-test-quality\.mjs/)
  assert.match(step, /--require-services/)
  assert.match(step, /-run '\^\(TestRemiliaBackup\|TestBackup\|/)
  assert.match(step, /TestStateMigrate/)
  assert.match(step, /TestStorageInspectAndDoctorReportPluginScopeFindings/)
  for (const artifact of item.artifacts) {
    assert.ok(step.includes(artifact), `release-verify backup/restore step records ${artifact}`)
  }

  assert.equal(validateBackupRestoreCompatCoverage([step]).ok, true)
  for (const pkg of BACKUP_RESTORE_COMPAT_PACKAGES) {
    const broken = validateBackupRestoreCompatCoverage([step.replaceAll(pkg, '')])
    assert.equal(broken.ok, false)
    assert.ok(broken.missingPackages.includes(pkg), `removing ${pkg} fails workflow gate`)
  }
})

test('coverage policy config keeps project advisory and avoids repo-wide fixed threshold', () => {
  const codecov = read('codecov.yml')
  assert.match(codecov, /project:/)
  assert.match(codecov, /informational: true/)
  assert.match(codecov, /patch:/)
  assert.match(codecov, /informational: false/)
  assert.doesNotMatch(codecov, /target:\s*(?:80|90)/)
  const makefile = read('Makefile')
  assert.match(makefile, /^coverage:/m)
  assert.match(makefile, /check-test-quality\.mjs/)
  assert.match(makefile, /^fuzz-smoke:/m)
})
