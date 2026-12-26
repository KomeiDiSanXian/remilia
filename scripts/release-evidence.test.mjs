// release CI preflight 与 release evidence 的单元测试（#405）：
//   node --test scripts/release-evidence.test.mjs
import assert from 'node:assert/strict'
import { execFile, execFileSync } from 'node:child_process'
import { createServer } from 'node:http'
import { mkdtempSync, readFileSync, rmSync, writeFileSync, mkdirSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import test from 'node:test'
import { fileURLToPath } from 'node:url'
import { promisify } from 'node:util'

import {
  BACKUP_RESTORE_COMPAT_PACKAGES,
  buildReleaseEvidence,
  evaluateCiEvidence,
  RELEASE_CHECKLIST,
  renderReleaseEvidenceSummary,
  REQUIRED_CI_JOBS,
  selectSuccessfulCiRun,
  validateBackupRestoreCompatCoverage,
  validateReleaseEvidence,
  verifyRequiredCiJobs,
} from './release-evidence-lib.mjs'

const execFileAsync = promisify(execFile)
const checkCiScript = fileURLToPath(new URL('./check-release-ci.mjs', import.meta.url))
const writeEvidenceScript = fileURLToPath(
  new URL('./write-release-evidence.mjs', import.meta.url),
)
const checkEvidenceScript = fileURLToPath(
  new URL('./check-release-evidence.mjs', import.meta.url),
)

const SHA = '0123456789abcdef0123456789abcdef01234567'

function successfulJobs() {
  return REQUIRED_CI_JOBS.map((job) => ({
    name: job.name,
    status: 'completed',
    conclusion: 'success',
  }))
}

test('selectSuccessfulCiRun requires matching sha, push event, default branch and success', () => {
  const runs = [
    {
      id: 1,
      head_sha: SHA,
      status: 'completed',
      conclusion: 'failure',
      event: 'push',
      head_branch: 'master',
      updated_at: '2026-12-18T01:00:00Z',
    },
    {
      id: 2,
      head_sha: SHA,
      status: 'completed',
      conclusion: 'success',
      event: 'pull_request',
      head_branch: 'master',
      updated_at: '2026-12-18T02:00:00Z',
    },
    {
      id: 3,
      head_sha: SHA,
      status: 'completed',
      conclusion: 'success',
      event: 'push',
      head_branch: 'feature/x',
      updated_at: '2026-12-18T03:00:00Z',
    },
    {
      id: 4,
      head_sha: SHA,
      status: 'completed',
      conclusion: 'success',
      event: 'push',
      head_branch: 'master',
      updated_at: '2026-12-18T04:00:00Z',
    },
    {
      id: 5,
      head_sha: SHA,
      status: 'completed',
      conclusion: 'success',
      event: 'push',
      head_branch: 'main',
      updated_at: '2026-12-18T05:00:00Z',
    },
  ]
  assert.equal(selectSuccessfulCiRun(runs, { sha: SHA }).id, 5)
  assert.equal(selectSuccessfulCiRun(runs, { sha: 'deadbeef' }), null)
})

test('verifyRequiredCiJobs detects missing and failed required jobs', () => {
  const all = verifyRequiredCiJobs(successfulJobs())
  assert.equal(all.ok, true)
  assert.equal(all.passed.length, REQUIRED_CI_JOBS.length)

  const missing = successfulJobs().filter((job) => job.name !== 'Test (Windows)')
  const missingResult = verifyRequiredCiJobs(missing)
  assert.equal(missingResult.ok, false)
  assert.deepEqual(
    missingResult.missing.map((job) => job.id),
    ['windows'],
  )

  const failed = successfulJobs().map((job) =>
    job.name === 'Test' ? { ...job, status: 'completed', conclusion: 'failure' } : job,
  )
  const failedResult = verifyRequiredCiJobs(failed)
  assert.equal(failedResult.ok, false)
  assert.equal(failedResult.failed[0].id, 'test')
})

test('evaluateCiEvidence reports verified run or a blocking reason', () => {
  const run = {
    id: 42,
    head_sha: SHA,
    status: 'completed',
    conclusion: 'success',
    event: 'push',
    head_branch: 'master',
    html_url: 'https://github.com/KomeiDiSanXian/remilia/actions/runs/42',
  }
  const verified = evaluateCiEvidence({
    runs: [run],
    jobs: successfulJobs(),
    sha: SHA,
  })
  assert.equal(verified.verified, true)
  assert.equal(verified.runId, '42')
  assert.match(verified.runUrl, /runs\/42$/)

  const missing = evaluateCiEvidence({
    runs: [run],
    jobs: successfulJobs().filter((job) => job.name !== 'Build'),
    sha: SHA,
  })
  assert.equal(missing.verified, false)
  assert.match(missing.reason, /missing: Build/)

  const none = evaluateCiEvidence({ runs: [], jobs: [], sha: SHA })
  assert.equal(none.verified, false)
  assert.match(none.reason, /no successful push CI run/)
})

test('release evidence manifest validation checks completeness, not test correctness', () => {
  const manifest = buildReleaseEvidence({
    tag: 'v2.0.0',
    kind: 'framework',
    commit: SHA,
    ciRunUrl: 'https://github.com/KomeiDiSanXian/remilia/actions/runs/42',
    ciRunId: '42',
    workflowRunUrl: 'https://github.com/KomeiDiSanXian/remilia/actions/runs/43',
    publish: true,
    generatedAt: '2026-12-19T00:00:00Z',
  })
  assert.equal(validateReleaseEvidence(manifest, { requireCi: true }).ok, true)
  assert.equal(manifest.checklist.length, RELEASE_CHECKLIST.length)
  assert.match(renderReleaseEvidenceSummary(manifest), /Release verification evidence/)

  const missingItem = {
    ...manifest,
    checklist: manifest.checklist.filter((item) => item.id !== 'rollback'),
  }
  assert.match(
    validateReleaseEvidence(missingItem).errors.join('\n'),
    /missing release checklist item: rollback/,
  )

  const skippedItem = {
    ...manifest,
    checklist: manifest.checklist.map((item) =>
      item.id === 'perf-regression' ? { ...item, status: 'skipped' } : item,
    ),
  }
  assert.match(
    validateReleaseEvidence(skippedItem).errors.join('\n'),
    /perf-regression has status skipped/,
  )

  const noCi = buildReleaseEvidence({
    tag: 'remilia-v2.0.0-rc.1',
    kind: 'distribution',
    commit: SHA,
    publish: true,
    generatedAt: '2026-12-19T00:00:00Z',
  })
  assert.equal(validateReleaseEvidence(noCi).ok, true)
  assert.match(
    validateReleaseEvidence(noCi, { requireCi: true }).errors.join('\n'),
    /ci\.verified must be true/,
  )
  assert.match(
    validateReleaseEvidence(manifest, { expectedTag: 'remilia-v2.0.1' }).errors.join('\n'),
    /does not match expected/,
  )
  const wrongKind = buildReleaseEvidence({
    tag: 'remilia-v2.0.0',
    kind: 'framework',
    commit: SHA,
    generatedAt: '2026-12-19T00:00:00Z',
  })
  assert.match(
    validateReleaseEvidence(wrongKind).errors.join('\n'),
    /not a framework tag/,
  )
})

test('backup/restore and version compatibility checklist item cannot lose required coverage (#744)', () => {
  const item = RELEASE_CHECKLIST.find((entry) => entry.id === 'backup-restore-compat')
  assert.ok(item, 'backup-restore-compat checklist item exists')
  assert.deepEqual(item.artifacts, [
    'backup-restore-compat-summary.json',
    'backup-restore-compat-cli-summary.json',
  ])
  for (const pkg of ['./backup/...', './state/migrate/...', './compat/...', './cmd/remilia']) {
    assert.ok(
      item.commands.some((command) => command.includes(pkg)),
      `backup-restore-compat commands include ${pkg}`,
    )
  }
  const commandText = item.commands.join('\n')
  for (const flag of ['-count=1', '-race', '-shuffle=on']) {
    assert.ok(commandText.includes(flag), `backup-restore-compat commands include ${flag}`)
  }
  const cliCommand = item.commands.find((command) =>
    /(?:^|\s)\.\/cmd\/remilia(?=$|\s)/.test(command),
  )
  assert.ok(cliCommand, 'focused cmd/remilia command exists')
  assert.match(cliCommand, /-race/)
  assert.match(cliCommand, /-shuffle=on/)
  assert.match(cliCommand, /-run '/)
  for (const token of [
    'TestRemiliaBackup',
    'TestBackup',
    'TestRemiliaStateMigrate',
    'TestStateMigrate',
    'TestStateReencrypt',
    'TestStorageInspectAndDoctorReportPluginScopeFindings',
  ]) {
    assert.ok(cliCommand.includes(token), `cmd/remilia focused pattern covers ${token}`)
  }

  assert.equal(validateBackupRestoreCompatCoverage(item.commands).ok, true)
  const partial = validateBackupRestoreCompatCoverage([
    'go test -count=1 -race -shuffle=on ./backup/... ./state/migrate/... ./compat/...',
    'go test -count=1 -race -shuffle=on -run X ./cmd/remilia-import/...',
  ])
  assert.equal(partial.ok, false)
  assert.deepEqual(partial.missingPackages, ['./cmd/remilia'])

  const manifestOptions = {
    tag: 'v2.0.0',
    kind: 'framework',
    commit: SHA,
    workflowRunUrl: 'https://github.com/KomeiDiSanXian/remilia/actions/runs/43',
    generatedAt: '2026-12-19T00:00:00Z',
  }
  const manifest = buildReleaseEvidence(manifestOptions)
  assert.equal(validateReleaseEvidence(manifest).ok, true)
  const repeated = buildReleaseEvidence(manifestOptions)
  assert.deepEqual(repeated.checklist, manifest.checklist)
  const evidenceItem = manifest.checklist.find((entry) => entry.id === 'backup-restore-compat')
  assert.ok(evidenceItem)
  for (const pkg of BACKUP_RESTORE_COMPAT_PACKAGES) {
    assert.ok(
      evidenceItem.commands.some((command) => command.includes(pkg)),
      `generated evidence manifest records ${pkg}`,
    )
  }

  for (const pkg of BACKUP_RESTORE_COMPAT_PACKAGES) {
    const broken = {
      ...manifest,
      checklist: manifest.checklist.map((entry) =>
        entry.id === 'backup-restore-compat'
          ? {
              ...entry,
              commands: entry.commands.map((command) => command.replaceAll(pkg, '')),
            }
          : entry,
      ),
    }
    assert.match(
      validateReleaseEvidence(broken).errors.join('\n'),
      new RegExp(`backup-restore-compat.*${pkg.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}`),
      `removing ${pkg} fails release evidence validation`,
    )
  }
})

test('write-release-evidence and check-release-evidence enforce artifacts and CI link', (t) => {
  const dir = mkdtempSync(join(tmpdir(), 'remilia-release-evidence-'))
  t.after(() => rmSync(dir, { recursive: true, force: true }))
  const artifactDir = join(dir, 'artifacts')
  mkdirSync(artifactDir, { recursive: true })
  for (const item of RELEASE_CHECKLIST) {
    for (const artifact of item.artifacts) {
      writeFileSync(join(artifactDir, artifact), '{}\n', 'utf8')
    }
  }
  const out = join(dir, 'evidence.json')
  const runWrite = (extra = []) =>
    execFileSync(
      process.execPath,
      [
        writeEvidenceScript,
        '--out',
        out,
        '--tag',
        'v2.0.0',
        '--kind',
        'framework',
        '--commit',
        SHA,
        '--artifact-dir',
        artifactDir,
        '--ci-run-url',
        'https://github.com/KomeiDiSanXian/remilia/actions/runs/42',
        '--ci-run-id',
        '42',
        '--workflow-run-url',
        'https://github.com/KomeiDiSanXian/remilia/actions/runs/43',
        ...extra,
      ],
      { cwd: dir, encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] },
    )

  const stdout = runWrite(['--publish'])
  assert.match(stdout, /Release verification evidence/)
  const manifest = JSON.parse(readFileSync(out, 'utf8'))
  assert.equal(manifest.ci.verified, true)
  assert.equal(manifest.release.publish, true)

  const checkStdout = execFileSync(
    process.execPath,
    [
      checkEvidenceScript,
      '--manifest',
      out,
      '--tag',
      'v2.0.0',
      '--kind',
      'framework',
      '--require-ci',
    ],
    { cwd: dir, encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] },
  )
  assert.match(checkStdout, /release evidence complete/)

  // 缺少某个 checklist artifact 时 writer 必须失败，不能写出虚假的 passed。
  rmSync(join(artifactDir, 'rollback-summary.json'))
  assert.throws(() => runWrite(['--publish']), (error) => {
    assert.match(String(error.stderr), /rollback: rollback-summary\.json/)
    return true
  })
})

test('check-release-ci CLI verifies publish gate, blocks missing CI, and keeps dry-run soft', async (t) => {
  const dir = mkdtempSync(join(tmpdir(), 'remilia-release-ci-'))
  t.after(() => rmSync(dir, { recursive: true, force: true }))

  let mode = 'success'
  const server = createServer((req, res) => {
    res.setHeader('Content-Type', 'application/json')
    if (req.url.includes('/actions/workflows/ci.yml/runs')) {
      if (mode === 'none') {
        res.end(JSON.stringify({ workflow_runs: [] }))
        return
      }
      res.end(
        JSON.stringify({
          workflow_runs: [
            {
              id: 42,
              head_sha: SHA,
              status: 'completed',
              conclusion: 'success',
              event: 'push',
              head_branch: 'master',
              html_url: 'https://github.com/KomeiDiSanXian/remilia/actions/runs/42',
            },
          ],
        }),
      )
      return
    }
    if (req.url.includes('/actions/runs/42/jobs')) {
      const jobs =
        mode === 'missing-job'
          ? successfulJobs().filter((job) => job.name !== 'Build')
          : successfulJobs()
      res.end(JSON.stringify({ jobs }))
      return
    }
    res.statusCode = 404
    res.end(JSON.stringify({ message: 'not found' }))
  })
  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve))
  t.after(() => server.close())
  const { port } = server.address()
  const apiUrl = `http://127.0.0.1:${port}`

  const run = (extra = [], env = {}) =>
    execFileAsync(
      process.execPath,
      [
        checkCiScript,
        '--repo',
        'KomeiDiSanXian/remilia',
        '--tag',
        'v2.0.0',
        '--sha',
        SHA,
        '--api-url',
        apiUrl,
        ...extra,
      ],
      { cwd: dir, encoding: 'utf8', env: { ...process.env, ...env } },
    )

  const githubOutput = join(dir, 'github-output.txt')
  const ok = await run(['--mode', 'publish', '--github-output'], {
    GITHUB_OUTPUT: githubOutput,
  })
  assert.match(ok.stdout, /CI gate verified/)
  assert.match(readFileSync(githubOutput, 'utf8'), /ci_verified=true/)

  mode = 'none'
  await assert.rejects(run(['--mode', 'publish']), (error) => {
    assert.equal(error.code, 1)
    assert.match(String(error.stderr), /release preflight failed/)
    assert.match(String(error.stderr), /no successful push CI run/)
    return true
  })

  const dryOutput = join(dir, 'dry-output.txt')
  const dry = await run(['--mode', 'dry-run', '--github-output'], {
    GITHUB_OUTPUT: dryOutput,
  })
  assert.match(dry.stdout, /CI gate not verified/)
  const dryLines = readFileSync(dryOutput, 'utf8')
  assert.match(dryLines, /ci_verified=false/)
  assert.match(dryLines, /ci_conclusion=unverified/)

  mode = 'missing-job'
  await assert.rejects(run(['--mode', 'publish']), (error) => {
    assert.equal(error.code, 1)
    assert.match(String(error.stderr), /missing: Build/)
    return true
  })
})
