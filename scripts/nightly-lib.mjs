// Nightly test workflow 的机器可读汇总纯函数（#405）。
// 记录每次运行的 job 状态、测试/覆盖/benchmark/fuzz 结果与失败频率基础数据，
// 由 artifacts 长期保留（默认 90 天）以支持历史趋势与失败频率聚合。
import { parseGoTestResults } from './test-quality-lib.mjs'

export const NIGHTLY_JOBS = ['suite', 'fault', 'fuzz', 'benchmark']
export const NIGHTLY_ARTIFACT_RETENTION_DAYS = 90

export function normalizeJobStatuses(statuses = {}) {
  const jobs = {}
  const failedJobs = []
  let passed = 0
  for (const job of NIGHTLY_JOBS) {
    const raw = String(statuses[job] ?? 'skipped')
    const status = ['success', 'failure', 'cancelled', 'skipped'].includes(raw)
      ? raw
      : 'unknown'
    jobs[job] = status
    if (status === 'success') passed += 1
    if (status !== 'success') failedJobs.push(job)
  }
  return {
    jobs,
    failedJobs,
    totals: {
      total: NIGHTLY_JOBS.length,
      passed,
      notSuccessful: failedJobs.length,
    },
    overallStatus: failedJobs.length === 0 ? 'success' : 'failure',
  }
}

export function buildNightlySummary({
  repository = '',
  runId = '',
  runUrl = '',
  commit = '',
  ref = '',
  event = '',
  date = '',
  statuses = {},
  coverageSummary = null,
  suiteResultsText = null,
  fuzzSummary = null,
  benchmarkSummary = null,
  benchmarkComparison = null,
  pairedBenchmarkStatus = null,
  parityReport = null,
  generatedAt = new Date().toISOString(),
} = {}) {
  const jobSummary = normalizeJobStatuses(statuses)
  let tests = null
  if (suiteResultsText) {
    const parsed = parseGoTestResults(suiteResultsText)
    tests = {
      summary: parsed.summary,
      failedTests: parsed.failedTests.map((entry) => ({
        package: entry.package,
        test: entry.test,
      })),
      skippedTests: parsed.skippedTests.length,
    }
  }
  const coverage = coverageSummary
    ? {
        percent: coverageSummary.coverage?.percent ?? null,
        totalStatements: coverageSummary.coverage?.totalStatements ?? null,
        coveredStatements: coverageSummary.coverage?.coveredStatements ?? null,
        mode: coverageSummary.coverage?.mode ?? null,
        policy: coverageSummary.coverage?.policy ?? null,
        areas: coverageSummary.coverage?.areas ?? [],
      }
    : null
  const fuzz = fuzzSummary
    ? {
        status: fuzzSummary.status ?? 'unknown',
        fuzztime: fuzzSummary.fuzztime ?? '',
        targetCount: fuzzSummary.targetCount ?? 0,
        targets: (fuzzSummary.targets ?? []).map((target) => target.name),
      }
    : null
  const benchmarks = benchmarkSummary
    ? {
        count: benchmarkSummary.count ?? 0,
        seriesCount: benchmarkSummary.seriesCount ?? null,
        metadata: benchmarkSummary.metadata ?? null,
        names: (benchmarkSummary.benchmarks ?? []).map((entry) => entry.name),
        paired: pairedBenchmarkStatus ?? null,
        comparison: benchmarkComparison
          ? {
              policy: benchmarkComparison.policy ?? null,
              counts: benchmarkComparison.counts ?? null,
              noBaseline: Boolean(benchmarkComparison.noBaseline),
              warnings: benchmarkComparison.warnings ?? [],
              metadata: benchmarkComparison.metadata ?? null,
            }
          : null,
      }
    : null
  const parity = parityReport
    ? {
        metadata: parityReport.metadata ?? null,
        summary: parityReport.summary ?? null,
        flagged: (parityReport.flagged ?? []).map((item) => ({
          workload: item.workload,
          area: item.area,
          id: item.id,
          metric: item.metric,
          relativeMedian: item.relativeMedian,
          deltaPercent: item.deltaPercent,
          reviewStatus: item.reviewStatus,
        })),
      }
    : null

  return {
    schemaVersion: 1,
    generatedAt,
    workflow: 'Nightly Tests',
    repository,
    run: {
      id: runId,
      url: runUrl,
      commit,
      ref,
      event,
      date,
    },
    jobs: jobSummary.jobs,
    failureFrequency: {
      overallStatus: jobSummary.overallStatus,
      failedJobs: jobSummary.failedJobs,
      totals: jobSummary.totals,
      failedJobCount: jobSummary.failedJobs.length,
    },
    tests,
    coverage,
    fuzz,
    benchmarks,
    parity,
    history: {
      artifactRetentionDays: NIGHTLY_ARTIFACT_RETENTION_DAYS,
      trendKey: date && commit ? `${date}-${commit.slice(0, 12)}` : date || commit,
    },
  }
}

export function renderNightlySummary(summary) {
  const lines = [
    '### Nightly Tests summary',
    '',
    `- Run: ${summary.run?.url || 'n/a'} (commit \`${summary.run?.commit || ''}\`)`,
    `- Overall: **${summary.failureFrequency?.overallStatus ?? 'unknown'}**`,
    '',
    '| Job | Status |',
    '|---|---|',
  ]
  for (const job of NIGHTLY_JOBS) {
    lines.push(`| ${job} | ${summary.jobs?.[job] ?? 'unknown'} |`)
  }
  if (summary.failureFrequency?.failedJobs?.length > 0) {
    lines.push('')
    lines.push(`Failed/not-successful jobs: ${summary.failureFrequency.failedJobs.join(', ')}`)
  }
  if (summary.tests) {
    lines.push('')
    lines.push(
      `- Suite tests: ${summary.tests.summary.passed} passed, ${summary.tests.summary.failed} failed, ${summary.tests.summary.skipped} skipped.`,
    )
  }
  if (summary.coverage) {
    lines.push(
      `- Coverage: ${summary.coverage.coveredStatements}/${summary.coverage.totalStatements} statements (${summary.coverage.percent}%, advisory trend).`,
    )
  }
  if (summary.fuzz) {
    lines.push(
      `- Fuzz smoke: ${summary.fuzz.status} (${summary.fuzz.targetCount} target(s), fuzztime=${summary.fuzz.fuzztime}).`,
    )
  }
  if (summary.benchmarks) {
    lines.push(`- Benchmarks: ${summary.benchmarks.count} recorded.`)
    const pairedRun = summary.benchmarks.paired
    if (pairedRun) {
      const base = pairedRun.baseline ?? {}
      const cur = pairedRun.current ?? {}
      const shortSha = (sha) => (sha ? String(sha).slice(0, 12) : 'n/a')
      lines.push(
        `- Benchmark protocol: order=${pairedRun.order ?? '?'}, warmup=${Boolean(pairedRun.warmup)}, baseline=${shortSha(pairedRun.baselineCommit ?? base.commit)} (passes=${base.completedPasses ?? '?'}/${base.expectedPasses ?? '?'}${base.error ? `, error=${base.error}` : ''}), current=${shortSha(pairedRun.currentCommit ?? cur.commit)} (passes=${cur.completedPasses ?? '?'}/${cur.expectedPasses ?? '?'}${cur.error ? `, error=${cur.error}` : ''}).`,
      )
    }
    const compMeta = summary.benchmarks.comparison?.metadata
    if (compMeta?.baseline?.cpu || compMeta?.current?.cpu) {
      lines.push(
        `- Benchmark environment: baseline CPU=${compMeta?.baseline?.cpu ?? '?'}; current CPU=${compMeta?.current?.cpu ?? '?'}`,
      )
    }
    if (summary.benchmarks.comparison?.counts) {
      const counts = summary.benchmarks.comparison.counts
      lines.push(
        `- Benchmark comparison: regressions=${counts.regressions ?? 0}, improvements=${counts.improvements ?? 0}, noise=${counts.noise ?? 0}, incomparable=${counts.incomparable ?? 0}, new=${counts.new ?? 0}, removed=${counts.removed ?? 0}.`,
      )
    }
    for (const warning of summary.benchmarks.comparison?.warnings ?? []) {
      lines.push(`- Benchmark comparison warning: ${warning}`)
    }
  }
  if (summary.parity) {
    const paritySummary = summary.parity.summary ?? {}
    lines.push(
      `- Parity smoke: paired=${paritySummary.pairedCount ?? 0}, flagged=${paritySummary.flaggedCount ?? 0} (slower=${paritySummary.slowerCount ?? 0}, faster=${paritySummary.fasterCount ?? 0}, threshold=±${paritySummary.reviewThresholdPercent ?? 0}%).`,
    )
    for (const item of summary.parity.flagged ?? []) {
      lines.push(
        `  - ${item.reviewStatus}: ${item.workload}/${item.id} v2/v1=${item.relativeMedian ?? 'n/a'} (${item.deltaPercent ?? 'n/a'}%)`,
      )
    }
  }
  lines.push('')
  lines.push(
    'Artifacts retain raw test JSONL, coverage summary, benchmark output and fuzz results for historical trend/failure-frequency analysis.',
  )
  return `${lines.join('\n')}\n`
}
