// v1/v2 parity workload matrix, aggregation and reporting helpers (#641).
import { existsSync, readdirSync, readFileSync, rmSync, statSync } from 'node:fs'
import { join } from 'node:path'

import { parseBenchmarkOutput } from '../test-quality-lib.mjs'

// Relative median delta (%) above which a paired workload is listed for
// human review. This is advisory only, never a CI failure gate.
export const PARITY_REVIEW_THRESHOLD_PERCENT = 25

// v1 fixture files copied into the temporary detached worktree only.
export const V1_FIXTURES = [
  'core/engine/parity_bench_test.go.txt',
  'core/permission/parity_bench_test.go.txt',
  'core/fsm/parity_bench_test.go.txt',
  'command/parity_bench_test.go.txt',
  'infra/kv/parity_bench_test.go.txt',
  'infra/storage/parity_bench_test.go.txt',
  'platform/onebot/parity_bench_test.go.txt',
  'platform/qq/parity_bench_test.go.txt',
]

function side(pkg, pattern) {
  return { package: pkg, pattern }
}

// WORKLOAD_MATRIX is the documented v1/v2 same-functionality matrix. Entries
// with v1=null are explicit N/A (API/architecture differs) with rationale.
export const WORKLOAD_MATRIX = [
  {
    id: 'engine',
    area: 'command dispatch & matchers',
    v1: side('./core/engine', '^BenchmarkParity'),
    v2: side('./engine', '^BenchmarkParity'),
    note: 'same event/matcher/command subbenchmarks; v2 has Reply/EventCommand extras',
  },
  {
    id: 'command',
    area: 'command argument parsing',
    v1: side('./command', '^BenchmarkParityParse'),
    v2: side('./command', '^BenchmarkParityParse'),
    note: '5 identical input shapes',
  },
  {
    id: 'permission',
    area: 'permission hot path',
    v1: side('./core/permission', '^BenchmarkParityAuthorize'),
    v2: side('./builtin/permission', '^BenchmarkParityAuthorize'),
    note: 'role/grant/prefix/miss authorization branches',
  },
  {
    id: 'fsm',
    area: 'FSM state persistence',
    v1: side('./core/fsm', '^BenchmarkParityFSM'),
    v2: side('./fsm', '^BenchmarkParityFSM'),
    note: 'v2 persists via state.Store; v1 Transition vs v2 GetCacheMiss are side-specific',
  },
  {
    id: 'state-kv',
    area: 'persistent KV/state Put & Get',
    v1: side('./infra/kv', '^BenchmarkParityStore'),
    v2: side('./state/filestore', '^BenchmarkParityStore'),
    note: 'v1 LevelDB vs v2 filestore; matching Put/Get n=10/100/1000 names',
  },
  {
    id: 'sqlite',
    area: 'SQLite state persistence',
    v1: side('./infra/storage', '^BenchmarkParitySQLite'),
    v2: side('./state/sqlitestore', '^BenchmarkParityStore'),
    pairs: [
      { id: 'Create', v1: 'BenchmarkParitySQLite/Create', v2: 'BenchmarkParityStore/Put/10' },
      { id: 'First', v1: 'BenchmarkParitySQLite/First', v2: 'BenchmarkParityStore/Get/10' },
    ],
    note: 'v1 GORM Create/First mapped to v2 Put/Get at n=10 (operation semantics differ slightly)',
  },
  {
    id: 'onebot',
    area: 'OneBot inbound decode',
    v1: side('./platform/onebot', '^BenchmarkParityOneBotDecode'),
    v2: side('./transport/onebot', '^BenchmarkParityOneBotDecode'),
    note: 'private text, group @+text, group image+text fixtures',
  },
  {
    id: 'qq',
    area: 'QQ official inbound decode',
    v1: side('./platform/qq', '^BenchmarkParityQQDecode'),
    v2: side('./transport/qq', '^BenchmarkParityQQDecode'),
    note: 'group text/image-ref/ARK fixtures',
  },
  {
    id: 'state-memory',
    area: 'in-memory state store',
    v1: null,
    v2: side('./state', '^BenchmarkParityMemory'),
    na: 'v1 has no generic namespace state.Store interface; its KV backend is persistent LevelDB only',
  },
  {
    id: 'runtime-chat',
    area: 'runtime per-chat dispatch / end-to-end throughput',
    v1: null,
    v2: side('./runtime', '^BenchmarkChatRunner'),
    na: 'v1 has no Runtime/ChatRunner per-chat QoS queue or spool/dispatch pipeline; covered by v2 load harness instead',
  },
  {
    id: 'fileoutbox',
    area: 'durable file outbox enqueue',
    v1: null,
    v2: side('./effect/fileoutbox', '^BenchmarkParityEnqueue'),
    na: 'v1 has no durable fsync-before-return outbox; not comparable',
  },
  {
    id: 'wal-spool',
    area: 'durable WAL spool',
    v1: null,
    v2: side('./spool/wal', '^BenchmarkWAL'),
    na: 'v1 has no durable at-least-once spool/WAL equivalent',
  },
]

export function validateWorkloadMatrix(matrix = WORKLOAD_MATRIX) {
  const errors = []
  if (!Array.isArray(matrix) || matrix.length === 0) {
    return { ok: false, errors: ['workload matrix is empty'] }
  }
  const ids = new Set()
  for (const workload of matrix) {
    if (!workload?.id) {
      errors.push('workload missing id')
      continue
    }
    if (ids.has(workload.id)) errors.push(`duplicate workload id: ${workload.id}`)
    ids.add(workload.id)
    if (!workload.area) errors.push(`workload ${workload.id} missing area`)
    const hasV1 = Boolean(workload.v1)
    const hasV2 = Boolean(workload.v2)
    if (!hasV1 && !hasV2) errors.push(`workload ${workload.id} has neither v1 nor v2 definition`)
    for (const [label, def] of [
      ['v1', workload.v1],
      ['v2', workload.v2],
    ]) {
      if (!def) continue
      if (!def.package || !def.pattern) {
        errors.push(`workload ${workload.id} ${label} missing package or pattern`)
      }
    }
    if (hasV1 !== hasV2 && !String(workload.na ?? '').trim()) {
      errors.push(`workload ${workload.id} N/A side missing explicit rationale`)
    }
  }
  return { ok: errors.length === 0, errors }
}

function median(values) {
  const sorted = [...values].sort((a, b) => a - b)
  if (sorted.length === 0) return null
  const mid = Math.floor(sorted.length / 2)
  return sorted.length % 2 === 1 ? sorted[mid] : (sorted[mid - 1] + sorted[mid]) / 2
}

export function aggregateSideOutput(text) {
  const parsed = parseBenchmarkOutput(text)
  const parsedMeta = parsed.metadata
  const byName = new Map()
  for (const entry of parsed.benchmarks) {
    // Strip the trailing -<cpu> suffix already removed into entry.name.
    const name = entry.name
    let item = byName.get(name)
    if (!item) {
      item = { name, package: entry.package, ns: [], bytes: [], allocs: [], mb: [] }
      byName.set(name, item)
    }
    if (typeof entry.nsPerOp === 'number') item.ns.push(entry.nsPerOp)
    if (typeof entry.bytesPerOp === 'number') item.bytes.push(entry.bytesPerOp)
    if (typeof entry.allocsPerOp === 'number') item.allocs.push(entry.allocsPerOp)
    if (typeof entry.mbPerSec === 'number') item.mb.push(entry.mbPerSec)
  }
  const benchmarks = {}
  for (const [name, item] of byName) {
    const summarize = (values) => {
      if (values.length === 0) return null
      return {
        count: values.length,
        median: median(values),
        min: Math.min(...values),
        max: Math.max(...values),
      }
    }
    benchmarks[name] = {
      name,
      package: item.package,
      nsPerOp: summarize(item.ns),
      bytesPerOp: summarize(item.bytes),
      allocsPerOp: summarize(item.allocs),
      mbPerSec: summarize(item.mb),
      iterations: parsed.count,
    }
  }
  return {
    benchmarks,
    metadata: parsedMeta,
    warnings: parsed.warnings,
    count: parsed.count,
  }
}

function relative(base, current) {
  if (!base || !current || base <= 0) return null
  return current / base
}

function comparePair(id, v1Item, v2Item, note = '', thresholdPercent = PARITY_REVIEW_THRESHOLD_PERCENT) {
  const metric = v1Item?.nsPerOp && v2Item?.nsPerOp ? 'nsPerOp' : 'mbPerSec'
  const baseStats = v1Item?.[metric] ?? null
  const currentStats = v2Item?.[metric] ?? null
  const deltaPercent =
    baseStats?.median && currentStats?.median
      ? ((currentStats.median - baseStats.median) / baseStats.median) * 100
      : null
  let reviewStatus = 'not-applicable'
  if (deltaPercent !== null && Number.isFinite(deltaPercent)) {
    if (deltaPercent >= thresholdPercent) reviewStatus = 'v2-slower'
    else if (deltaPercent <= -thresholdPercent) reviewStatus = 'v2-faster'
    else reviewStatus = 'within-threshold'
  }
  return {
    id,
    metric,
    v1Name: v1Item?.name ?? null,
    v2Name: v2Item?.name ?? null,
    v1: v1Item ?? null,
    v2: v2Item ?? null,
    relativeMedian: relative(baseStats?.median, currentStats?.median),
    relativeMin: relative(baseStats?.min, currentStats?.min),
    deltaPercent,
    reviewStatus,
    note,
  }
}

export function pairWorkloadBenchmarks(workload, v1Aggregate, v2Aggregate, options = {}) {
  const thresholdPercent = Number.isFinite(Number(options.reviewThresholdPercent))
    ? Number(options.reviewThresholdPercent)
    : PARITY_REVIEW_THRESHOLD_PERCENT
  const v1Bench = v1Aggregate?.benchmarks ?? {}
  const v2Bench = v2Aggregate?.benchmarks ?? {}
  if (Array.isArray(workload.pairs)) {
    const rows = workload.pairs.map((pair) =>
      comparePair(
        pair.id,
        v1Bench[pair.v1],
        v2Bench[pair.v2],
        `${pair.v1} ↔ ${pair.v2}`,
        thresholdPercent,
      ),
    )
    return { pairs: rows, v1Only: [], v2Only: [] }
  }
  const v1Names = Object.keys(v1Bench).sort()
  const v2Names = Object.keys(v2Bench).sort()
  const v2Set = new Set(v2Names)
  const v1Set = new Set(v1Names)
  const pairs = v1Names
    .filter((name) => v2Set.has(name))
    .map((name) => comparePair(name, v1Bench[name], v2Bench[name], '', thresholdPercent))
  const v1Only = v1Names.filter((name) => !v2Set.has(name)).map((name) => v1Bench[name])
  const v2Only = v2Names.filter((name) => !v1Set.has(name)).map((name) => v2Bench[name])
  return { pairs, v1Only, v2Only }
}

export function buildParityReport({
  metadata,
  results,
  generatedAt = new Date().toISOString(),
  reviewThresholdPercent = PARITY_REVIEW_THRESHOLD_PERCENT,
} = {}) {
  const workloads = []
  const na = []
  for (const result of results ?? []) {
    const workload = result.workload
    const base = {
      id: workload.id,
      area: workload.area,
      note: workload.note ?? '',
    }
    if (!workload.v1 || !workload.v2) {
      const entry = {
        ...base,
        status: 'na',
        na: workload.na ?? '',
        v1: workload.v1 ?? null,
        v2: workload.v2 ?? null,
        v1Benchmarks: result.v1?.benchmarks ?? null,
        v2Benchmarks: result.v2?.benchmarks ?? null,
      }
      na.push(entry)
      workloads.push(entry)
      continue
    }
    if (result.error) {
      workloads.push({ ...base, status: 'error', error: result.error })
      continue
    }
    const paired = pairWorkloadBenchmarks(workload, result.v1, result.v2, {
      reviewThresholdPercent,
    })
    workloads.push({
      ...base,
      status: 'paired',
      v1: workload.v1,
      v2: workload.v2,
      pairs: paired.pairs,
      v1Only: paired.v1Only,
      v2Only: paired.v2Only,
      raw: result.raw ?? null,
    })
  }
  const flagged = []
  for (const workload of workloads) {
    for (const pair of workload.pairs ?? []) {
      if (pair.reviewStatus !== 'v2-slower' && pair.reviewStatus !== 'v2-faster') continue
      flagged.push({
        workload: workload.id,
        area: workload.area,
        id: pair.id,
        metric: pair.metric,
        v1Median: pair.v1?.[pair.metric]?.median ?? null,
        v2Median: pair.v2?.[pair.metric]?.median ?? null,
        relativeMedian: pair.relativeMedian,
        deltaPercent: pair.deltaPercent,
        reviewStatus: pair.reviewStatus,
      })
    }
  }
  return {
    schemaVersion: 1,
    generatedAt,
    metadata: metadata ?? {},
    workloads,
    na,
    flagged,
    summary: {
      workloadCount: workloads.length,
      pairedCount: workloads.filter((item) => item.status === 'paired').length,
      naCount: na.length,
      pairCount: workloads.reduce((total, item) => total + (item.pairs?.length ?? 0), 0),
      reviewThresholdPercent,
      flaggedCount: flagged.length,
      slowerCount: flagged.filter((item) => item.reviewStatus === 'v2-slower').length,
      fasterCount: flagged.filter((item) => item.reviewStatus === 'v2-faster').length,
    },
  }
}

function fmt(value, digits = 2) {
  if (value === null || value === undefined || !Number.isFinite(Number(value))) return 'n/a'
  return Number(value).toFixed(digits)
}

export function renderParityMarkdown(report) {
  const meta = report.metadata ?? {}
  const lines = [
    '# v1/v2 同功能性能对照（parity harness）',
    '',
    `> **状态：当前**（自动生成于 ${report.generatedAt}；#641）`,
    '',
    '## 元数据',
    '',
    '| 字段 | 值 |',
    '|---|---|',
    `| v1 ref / commit | \`${meta.v1Ref ?? 'n/a'}\` / \`${(meta.v1Commit ?? 'n/a').slice(0, 12)}\` |`,
    `| v2 commit | \`${(meta.v2Commit ?? 'n/a').slice(0, 12)}\`${meta.v2Dirty ? ' (dirty)' : ''} |`,
    `| Go | ${meta.goVersion ?? 'n/a'} |`,
    `| GOOS/GOARCH | ${meta.goos ?? '?'}/${meta.goarch ?? '?'} |`,
    `| CPU / host | ${meta.cpu ?? 'n/a'} / ${meta.hostname ?? 'n/a'} |`,
    `| benchtime / count | ${meta.benchtime ?? 'n/a'} / ${meta.count ?? 'n/a'} |`,
    `| v1 worktree | temporary detached worktree, removed=${meta.v1WorktreeRemoved} |`,
    `| repo status clean before/after | ${meta.repoCleanBefore}/${meta.repoCleanAfter} |`,
    '',
    '## 配对结果',
    '',
    '| 领域 | 基准 | v1 中位数 | v2 中位数 | v2/v1 中位数 | v2/v1 最小值 | v1 allocs | v2 allocs | 说明 |',
    '|---|---|---:|---:|---:|---:|---:|---:|---|',
  ]
  const paired = report.workloads.filter((item) => item.status === 'paired')
  for (const workload of paired) {
    for (const pair of workload.pairs ?? []) {
      const v1 = pair.v1
      const v2 = pair.v2
      const v1Value = pair.metric === 'mbPerSec' ? v1?.mbPerSec?.median : v1?.nsPerOp?.median
      const v2Value = pair.metric === 'mbPerSec' ? v2?.mbPerSec?.median : v2?.nsPerOp?.median
      lines.push(
        `| ${workload.area} | ${pair.id} | ${fmt(v1Value)} ${pair.metric} | ${fmt(v2Value)} ${pair.metric} | ${fmt(pair.relativeMedian, 3)} | ${fmt(pair.relativeMin, 3)} | ${fmt(v1?.allocsPerOp?.median)} | ${fmt(v2?.allocsPerOp?.median)} | ${pair.note ?? ''} |`,
      )
    }
    for (const extra of workload.v1Only ?? []) {
      lines.push(
        `| ${workload.area} | ${extra.name} | ${fmt(extra.nsPerOp?.median)} ns/op | - | - | - | ${fmt(extra.allocsPerOp?.median)} | - | v1-only（API/子基准差异） |`,
      )
    }
    for (const extra of workload.v2Only ?? []) {
      lines.push(
        `| ${workload.area} | ${extra.name} | - | ${fmt(extra.nsPerOp?.median)} ns/op | - | - | - | ${fmt(extra.allocsPerOp?.median)} | v2-only（API/子基准差异） |`,
      )
    }
  }
  const threshold = report.summary?.reviewThresholdPercent ?? PARITY_REVIEW_THRESHOLD_PERCENT
  const flagged = report.flagged ?? []
  lines.push(
    '',
    '## 需人工复核的显著差异',
    '',
    `> 相对中位数变化达到 ±${threshold}% 的配对项（仅提示复核，不作 CI 硬门禁）。`,
    '',
  )
  if (flagged.length === 0) {
    lines.push('- 无')
  } else {
    lines.push('| 领域 | 基准 | v2/v1 中位数 | 变化 | 判定 |', '|---|---|---:|---:|---|')
    for (const item of flagged) {
      const verdict = item.reviewStatus === 'v2-slower' ? 'v2 慢于 v1' : 'v2 快于 v1'
      lines.push(
        `| ${item.area} | ${item.id} | ${fmt(item.relativeMedian, 3)} | ${fmt(item.deltaPercent, 1)}% | ${verdict} |`,
      )
    }
  }
  const errors = report.workloads.filter((item) => item.status === 'error')
  if (errors.length > 0) {
    lines.push('', '## 错误', '')
    for (const item of errors) lines.push(`- ${item.id}: ${item.error}`)
  }
  lines.push('', '## 显式 N/A 项', '')
  if (report.na.length === 0) {
    lines.push('- 无')
  } else {
    for (const item of report.na) {
      lines.push(`- **${item.area}**（${item.id}）：N/A — ${item.na}`)
    }
  }
  lines.push(
    '',
    '> 该报告只记录相对中位数/最小值与元数据，不设机器相关的绝对 ns 阈值；共享 runner 的噪声由重复样本及人工/Milestone 审查判断。超过相对阈值 ±' +
      `${threshold}% 的项仅作复核提示，不改变退出码。`,
    '',
  )
  return `${lines.join('\n')}\n`
}

// cleanupStaleRuns removes temp parity directories whose recorded PID is not
// alive (interrupted runs). Active parallel runs are left untouched.
export function cleanupStaleRuns({ tmpRoot, isPidAlive = () => false, removeWorktree = () => {} } = {}) {
  const removed = []
  if (!tmpRoot || !existsSync(tmpRoot)) return removed
  for (const name of readdirSync(tmpRoot)) {
    if (!name.startsWith('remilia-parity-')) continue
    const dir = join(tmpRoot, name)
    try {
      if (!statSync(dir).isDirectory()) continue
    } catch {
      continue
    }
    const marker = join(dir, 'run.json')
    let pid = null
    if (existsSync(marker)) {
      try {
        pid = JSON.parse(readFileSync(marker, 'utf8')).pid ?? null
      } catch {
        pid = null
      }
    }
    if (pid !== null && isPidAlive(pid)) continue
    try {
      removeWorktree(join(dir, 'v1'), dir)
    } catch {
      // best effort; directory removal below still runs
    }
    try {
      rmSync(dir, { recursive: true, force: true })
      removed.push(name)
    } catch {
      // ignore permission errors; caller reports remaining if needed
    }
  }
  return removed
}

export function parseCPUModel(cpus = []) {
  return cpus?.[0]?.model ?? ''
}

export function repoStatusClean(commandRunner, repo) {
  const output = commandRunner('git', ['status', '--porcelain'], { cwd: repo }).trim()
  return output === ''
}
