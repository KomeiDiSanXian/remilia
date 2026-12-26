// 发布前 CI 门禁与 release verification checklist 证据的纯函数（#405）。
//
// 自动化只验证流程/证据完整性：
//   - 被发布 tag 指向的提交必须存在成功的 CI push run，且必需 job 全部成功；
//   - release verification workflow 必须为 README/checklist 中的每一项生成证据文件，
//     并生成可机器读取的 manifest。
// 脚本不读取测试源码、不用正则判断测试断言是否正确；测试有效性由 PR/Issue 证据与审查负责。
import { classifyTag } from './release-lib.mjs'

export const RELEASE_CI_WORKFLOW = 'ci.yml'

// 与 .github/workflows/ci.yml 的 job name 保持一致；workflow 变更时必须同步更新并跑脚本测试。
export const REQUIRED_CI_JOBS = [
  { id: 'fmt', name: 'go fmt & fix' },
  { id: 'vet', name: 'go vet' },
  { id: 'lint', name: 'golangci-lint' },
  { id: 'conformance', name: 'Adapter conformance' },
  { id: 'test', name: 'Test' },
  { id: 'windows', name: 'Test (Windows)' },
  { id: 'release-config', name: 'Release config' },
  { id: 'guardrails', name: 'Governance scripts' },
  { id: 'makefile', name: 'Makefile build checks' },
  { id: 'docker-build', name: 'Local docker build' },
  { id: 'build', name: 'Build' },
]

// 备份/恢复与版本兼容是 Release 必查项（#744）：迁移、兼容 golden 与 CLI 专项测试
// 必须显式出现在 checklist 命令中，不能只依赖全量测试套件覆盖。
export const BACKUP_RESTORE_COMPAT_PACKAGES = [
  './backup/...',
  './state/migrate/...',
  './compat/...',
  './cmd/remilia',
]

export const BACKUP_RESTORE_COMPAT_REQUIRED_FLAGS = [
  '-count=1',
  '-race',
  '-shuffle=on',
  '-run',
]

export const BACKUP_RESTORE_COMPAT_CLI_TEST_PATTERN =
  '^(TestRemiliaBackup|TestBackup|TestRemiliaStateMigrate|TestStateMigrate|TestStateReencrypt|TestConnectorNamespaceMigrates|TestStorageInspectAndDoctorReportPluginScopeFindings|TestCheckRejectsPreReleaseConfigAliases|TestDoctorRejectsPreReleaseConfigAliases|TestStartupAndReloadRejectPreReleaseConfigAliases|TestCheckRejectsNonZeroExternalPluginStateSchema|TestCheckAcceptsResolvableReservedTenants|TestCheckAndDoctorRejectReservedNodeClusterTenants)'

export function validateBackupRestoreCompatCoverage(
  commands,
  {
    packages = BACKUP_RESTORE_COMPAT_PACKAGES,
    flags = BACKUP_RESTORE_COMPAT_REQUIRED_FLAGS,
  } = {},
) {
  const list = Array.isArray(commands) ? commands.map((command) => String(command)) : []
  const missingPackages = packages.filter((pkg) => {
    const escaped = pkg.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
    const pattern = new RegExp(`(?:^|\\s)${escaped}(?=$|\\s)`)
    return !list.some((command) => pattern.test(command))
  })
  const missingFlags = flags.filter(
    (flag) => !list.some((command) => command.includes(flag)),
  )
  return {
    ok: missingPackages.length === 0 && missingFlags.length === 0,
    missingPackages,
    missingFlags,
  }
}

export const RELEASE_CHECKLIST = [
  {
    id: 'full-race-suite',
    title: 'Full tests with race, shuffle and coverage',
    artifacts: ['full-race-summary.json'],
    commands: [
      'node scripts/run-go-test.mjs --results release-artifacts/full-race-results.jsonl -count=1 -race -shuffle=on -p 4 -coverprofile=release-artifacts/coverage.out -covermode=atomic -timeout 300s ./...',
      'node scripts/check-test-quality.mjs --profile release-artifacts/coverage.out --results release-artifacts/full-race-results.jsonl --require-services --label release-full-race --summary release-artifacts/full-race-summary.json',
    ],
  },
  {
    id: 'platform-builds',
    title: 'Supported platform builds (linux/amd64, linux/arm64, linux/arm, windows/amd64, darwin/amd64, darwin/arm64)',
    artifacts: ['platform-builds.txt'],
    commands: [
      'go build ./...',
      'GOOS/GOARCH cross-build matrix for cmd/remilia, cmd/remilia-dlq, cmd/remilia-import, cmd/remilia-replay',
    ],
  },
  {
    id: 'state-backend-contract',
    title: 'State backend contract tests (Memory / File / SQLite / Redis)',
    artifacts: ['state-summary.json'],
    commands: [
      'node scripts/run-go-test.mjs --results release-artifacts/state-results.jsonl -count=1 -race -shuffle=on -timeout 300s ./state/...',
      'node scripts/check-test-quality.mjs --results release-artifacts/state-results.jsonl --require-services --label release-state-contract --summary release-artifacts/state-summary.json',
    ],
  },
  {
    id: 'transport-conformance',
    title: 'Transport conformance and capability matrix',
    artifacts: ['conformance-summary.json'],
    commands: [
      'node scripts/run-go-test.mjs --results release-artifacts/conformance-results.jsonl -count=1 -race -shuffle=on -timeout 120s ./transport/conformance/...',
      'node scripts/check-test-quality.mjs --results release-artifacts/conformance-results.jsonl --require-services --label release-transport-conformance --summary release-artifacts/conformance-summary.json',
      'go run ./cmd/transport-matrix -check',
    ],
  },
  {
    id: 'recovery-migration',
    title: 'Persistence recovery and data migration tests',
    artifacts: ['recovery-migration-summary.json'],
    commands: [
      'node scripts/run-go-test.mjs --results release-artifacts/recovery-results.jsonl -count=1 -race -shuffle=on -timeout 600s ./cmd/remilia-import/... ./cmd/remilia-replay/... ./spool/wal/... ./chaos/...',
      'node scripts/check-test-quality.mjs --results release-artifacts/recovery-results.jsonl --require-services --label release-recovery-migration --summary release-artifacts/recovery-migration-summary.json',
    ],
  },
  {
    id: 'backup-restore-compat',
    title: 'Backup/restore and version compatibility tests (backup, state migrate, compat, cmd/remilia focused)',
    artifacts: [
      'backup-restore-compat-summary.json',
      'backup-restore-compat-cli-summary.json',
    ],
    commands: [
      'node scripts/run-go-test.mjs --results release-artifacts/backup-restore-compat-results.jsonl -count=1 -race -shuffle=on -timeout 600s ./backup/... ./state/migrate/... ./compat/...',
      `node scripts/run-go-test.mjs --results release-artifacts/backup-restore-compat-cli-results.jsonl -count=1 -race -shuffle=on -timeout 300s -run '${BACKUP_RESTORE_COMPAT_CLI_TEST_PATTERN}' ./cmd/remilia`,
      'node scripts/check-test-quality.mjs --results release-artifacts/backup-restore-compat-results.jsonl --require-services --label release-backup-restore-compat --summary release-artifacts/backup-restore-compat-summary.json',
      'node scripts/check-test-quality.mjs --results release-artifacts/backup-restore-compat-cli-results.jsonl --require-services --label release-backup-restore-compat-cli --summary release-artifacts/backup-restore-compat-cli-summary.json',
    ],
  },
  {
    id: 'critical-e2e',
    title: 'Critical path end-to-end tests',
    artifacts: ['critical-e2e-summary.json'],
    commands: [
      'node scripts/run-go-test.mjs --results release-artifacts/e2e-results.jsonl -count=1 -race -shuffle=on -timeout 600s ./internal/app/... ./runtime/... ./engine/... ./control/...',
      'node scripts/check-test-quality.mjs --results release-artifacts/e2e-results.jsonl --require-services --label release-critical-e2e --summary release-artifacts/critical-e2e-summary.json',
    ],
  },
  {
    id: 'high-risk',
    title: 'High-risk module focused tests',
    artifacts: ['high-risk-summary.json'],
    commands: [
      'node scripts/run-go-test.mjs --results release-artifacts/high-risk-results.jsonl -count=1 -race -shuffle=on -timeout 600s ./state/... ./spool/... ./effect/... ./lease/... ./runtime/... ./plugin/... ./transport/... ./ai/... ./identity/... ./interaction/...',
      'node scripts/check-test-quality.mjs --results release-artifacts/high-risk-results.jsonl --require-services --label release-high-risk --summary release-artifacts/high-risk-summary.json',
    ],
  },
  {
    id: 'perf-regression',
    title: 'Performance benchmark baseline capture and trend comparison',
    artifacts: [
      'benchmarks.txt',
      'benchmark-summary.json',
      'benchmark-comparison.json',
      'benchmark-comparison.md',
      'load-smoke.json',
    ],
    commands: [
      "go test -run '^$' -bench . -benchmem -count=3 -benchtime=300ms -cpu=1 -p 1 -timeout 900s ./... | tee release-artifacts/benchmarks.txt",
      'go run ./cmd/remilia-bench --suite smoke --out release-artifacts/load-smoke.json',
      'node scripts/benchmark-summary.mjs --input release-artifacts/benchmarks.txt --out release-artifacts/benchmark-summary.json --require-nonempty --commit "$(git rev-parse HEAD)" --go-version "$(go env GOVERSION)" --benchtime 300ms --count 3 --label release',
      'node scripts/benchmark-compare.mjs --baseline benchmark-baseline/benchmark-summary.json --current release-artifacts/benchmark-summary.json --out release-artifacts/benchmark-comparison.json --markdown release-artifacts/benchmark-comparison.md --tolerance-percent 10 --allow-missing-baseline',
    ],
  },
  {
    id: 'rollback',
    title: 'Release rollback verification (updater and importer rollback paths)',
    artifacts: ['rollback-summary.json'],
    commands: [
      'node scripts/run-go-test.mjs --results release-artifacts/rollback-results.jsonl -count=1 -race -shuffle=on -timeout 300s ./builtin/updater/... ./cmd/remilia-import/...',
      'node scripts/check-test-quality.mjs --results release-artifacts/rollback-results.jsonl --require-services --label release-rollback --summary release-artifacts/rollback-summary.json',
    ],
  },
]

export function allowedDefaultBranches(defaultBranch = 'master') {
  return [...new Set([defaultBranch, 'master', 'main'].filter(Boolean))]
}

export function selectSuccessfulCiRun(runs, { sha, defaultBranch = 'master' } = {}) {
  const branches = new Set(allowedDefaultBranches(defaultBranch))
  const candidates = (Array.isArray(runs) ? runs : []).filter(
    (run) =>
      String(run?.head_sha ?? '') === String(sha ?? '') &&
      String(run?.status ?? '') === 'completed' &&
      String(run?.conclusion ?? '') === 'success' &&
      String(run?.event ?? '') === 'push' &&
      branches.has(String(run?.head_branch ?? '')),
  )
  candidates.sort((a, b) => {
    const left = String(a.updated_at ?? a.created_at ?? '')
    const right = String(b.updated_at ?? b.created_at ?? '')
    return right.localeCompare(left)
  })
  return candidates[0] ?? null
}

export function verifyRequiredCiJobs(jobs, expected = REQUIRED_CI_JOBS) {
  const byName = new Map()
  for (const job of Array.isArray(jobs) ? jobs : []) {
    if (job?.name) byName.set(String(job.name), job)
  }
  const missing = []
  const failed = []
  const passed = []
  for (const expectedJob of expected) {
    const job = byName.get(expectedJob.name)
    if (!job) {
      missing.push(expectedJob)
      continue
    }
    const status = String(job.status ?? '')
    const conclusion = String(job.conclusion ?? '')
    if (status !== 'completed' || conclusion !== 'success') {
      failed.push({
        ...expectedJob,
        status,
        conclusion,
      })
      continue
    }
    passed.push(expectedJob)
  }
  return {
    ok: missing.length === 0 && failed.length === 0,
    missing,
    failed,
    passed,
  }
}

export function evaluateCiEvidence({
  runs,
  jobs = [],
  sha,
  defaultBranch = 'master',
} = {}) {
  const run = selectSuccessfulCiRun(runs, { sha, defaultBranch })
  if (!run) {
    return {
      verified: false,
      reason: `no successful push CI run for commit ${sha} on ${allowedDefaultBranches(defaultBranch).join('/')}`,
      run: null,
      runId: '',
      runUrl: '',
      jobs: { ok: false, missing: [], failed: [], passed: [] },
    }
  }
  const jobCheck = verifyRequiredCiJobs(jobs)
  const runUrl = run.html_url || (run.id ? `https://github.com/actions/runs/${run.id}` : '')
  if (!jobCheck.ok) {
    const missingNames = jobCheck.missing.map((job) => job.name).join(', ')
    const failedNames = jobCheck.failed
      .map((job) => `${job.name} (${job.conclusion || job.status || 'unknown'})`)
      .join(', ')
    return {
      verified: false,
      reason:
        `CI run ${run.id ?? '(unknown)'} did not pass all required jobs` +
        (missingNames ? `; missing: ${missingNames}` : '') +
        (failedNames ? `; failed: ${failedNames}` : ''),
      run,
      runId: String(run.id ?? ''),
      runUrl,
      jobs: jobCheck,
    }
  }
  return {
    verified: true,
    reason: '',
    run,
    runId: String(run.id ?? ''),
    runUrl,
    jobs: jobCheck,
  }
}

export function buildReleaseEvidence({
  tag,
  kind,
  commit,
  ciRunUrl = '',
  ciRunId = '',
  workflowRunUrl = '',
  publish = false,
  generatedAt = new Date().toISOString(),
  checklist = RELEASE_CHECKLIST,
} = {}) {
  return {
    schemaVersion: 1,
    generatedAt,
    release: {
      tag,
      kind,
      commit,
      publish: Boolean(publish),
      changelog: 'CHANGELOG.md',
      releaseNotesTag: tag,
    },
    ci: {
      workflow: RELEASE_CI_WORKFLOW,
      verified: Boolean(ciRunUrl),
      runId: ciRunId || '',
      runUrl: ciRunUrl || '',
    },
    workflowRunUrl: workflowRunUrl || '',
    checklist: checklist.map((item) => ({
      id: item.id,
      title: item.title,
      status: 'passed',
      artifacts: [...item.artifacts],
      commands: [...item.commands],
    })),
  }
}

export function validateReleaseEvidence(
  manifest,
  { requireCi = false, expectedTag = '', expectedKind = '' } = {},
) {
  const errors = []
  if (!manifest || typeof manifest !== 'object') {
    return { ok: false, errors: ['manifest must be a JSON object'] }
  }
  if (manifest.schemaVersion !== 1) {
    errors.push(`unsupported schemaVersion: ${manifest.schemaVersion}`)
  }
  const release = manifest.release ?? {}
  if (!release.tag) errors.push('release.tag is required')
  if (!['framework', 'distribution'].includes(release.kind)) {
    errors.push(`release.kind must be framework or distribution, got ${release.kind}`)
  }
  if (!release.commit) errors.push('release.commit is required')
  if (!release.changelog) errors.push('release.changelog is required')
  if (expectedTag && release.tag !== expectedTag) {
    errors.push(`release.tag ${release.tag} does not match expected ${expectedTag}`)
  }
  if (expectedKind && release.kind !== expectedKind) {
    errors.push(`release.kind ${release.kind} does not match expected ${expectedKind}`)
  }
  if (release.tag) {
    const info = classifyTag(release.tag)
    if (release.kind === 'framework' && info.kind !== 'framework') {
      errors.push(`release.tag ${release.tag} is not a framework tag`)
    }
    if (release.kind === 'distribution' && info.kind !== 'distribution') {
      errors.push(`release.tag ${release.tag} is not a distribution tag`)
    }
  }

  const ci = manifest.ci ?? {}
  if (requireCi) {
    if (!ci.verified) errors.push('ci.verified must be true before publishing')
    if (!ci.runUrl) errors.push('ci.runUrl is required before publishing')
  }

  if (!Array.isArray(manifest.checklist)) {
    errors.push('checklist must be an array')
  } else {
    const byId = new Map()
    for (const item of manifest.checklist) {
      if (item?.id) byId.set(String(item.id), item)
    }
    for (const required of RELEASE_CHECKLIST) {
      const item = byId.get(required.id)
      if (!item) {
        errors.push(`missing release checklist item: ${required.id}`)
        continue
      }
      if (item.status !== 'passed') {
        errors.push(`release checklist item ${required.id} has status ${item.status}, expected passed`)
      }
      if (!Array.isArray(item.artifacts) || item.artifacts.length === 0) {
        errors.push(`release checklist item ${required.id} must record artifacts`)
      }
      if (!Array.isArray(item.commands) || item.commands.length === 0) {
        errors.push(`release checklist item ${required.id} must record commands`)
      } else if (required.id === 'backup-restore-compat') {
        const coverage = validateBackupRestoreCompatCoverage(item.commands)
        if (!coverage.ok) {
          errors.push(
            `release checklist item ${required.id} is missing backup/restore and compatibility coverage: ${[
              ...coverage.missingPackages,
              ...coverage.missingFlags,
            ].join(', ')}`,
          )
        }
      }
    }
  }
  return { ok: errors.length === 0, errors }
}

export function renderReleaseEvidenceSummary(manifest) {
  const lines = [
    `### Release verification evidence (${manifest.release?.tag ?? 'unknown'})`,
    '',
    `- Kind: \`${manifest.release?.kind ?? ''}\``,
    `- Commit: \`${manifest.release?.commit ?? ''}\``,
    `- Publish mode: \`${Boolean(manifest.release?.publish)}\``,
    `- CI run: ${manifest.ci?.runUrl ? manifest.ci.runUrl : 'not verified (dry-run)'}`,
    `- Verification workflow: ${manifest.workflowRunUrl || 'n/a'}`,
    '',
    '| Checklist item | Status | Artifacts |',
    '|---|---|---|',
  ]
  for (const item of manifest.checklist ?? []) {
    lines.push(
      `| ${item.title} | ${item.status} | ${(item.artifacts ?? []).map((artifact) => `\`${artifact}\``).join(', ')} |`,
    )
  }
  return `${lines.join('\n')}\n`
}
