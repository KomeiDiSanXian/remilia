// Benchmark summary aggregation and noise-aware regression comparison (#643).
import { parseBenchmarkOutput } from './test-quality-lib.mjs'

export const BENCHMARK_SUMMARY_SCHEMA_VERSION = 2
export const BENCHMARK_COMPARISON_SCHEMA_VERSION = 1
export const BENCHMARK_ENVIRONMENT_FIELDS = ['goVersion', 'goos', 'goarch', 'cpu']
export const BENCHMARK_BASELINE_FIELDS = [...BENCHMARK_ENVIRONMENT_FIELDS, 'benchtime', 'count']

const CORE_METRICS = ['nsPerOp', 'bytesPerOp', 'allocsPerOp', 'mbPerSec']

export function benchmarkMetadataMismatches(
  baselineMetadata,
  currentMetadata,
  fields = BENCHMARK_ENVIRONMENT_FIELDS,
) {
  const mismatches = []
  for (const field of fields) {
    const baseValue = baselineMetadata?.[field]
    const curValue = currentMetadata?.[field]
    if (
      baseValue === null ||
      baseValue === undefined ||
      baseValue === '' ||
      curValue === null ||
      curValue === undefined ||
      curValue === ''
    ) {
      continue
    }
    if (String(baseValue) !== String(curValue)) {
      mismatches.push({ field, baseline: baseValue, current: curValue })
    }
  }
  return mismatches
}

function statsFor(values) {
  const finite = values.filter((value) => typeof value === 'number' && Number.isFinite(value))
  if (finite.length === 0) return null
  const sorted = [...finite].sort((a, b) => a - b)
  const middle = Math.floor(sorted.length / 2)
  const median = sorted.length % 2 === 1 ? sorted[middle] : (sorted[middle - 1] + sorted[middle]) / 2
  const sum = sorted.reduce((total, value) => total + value, 0)
  return {
    count: sorted.length,
    min: sorted[0],
    median,
    max: sorted[sorted.length - 1],
    mean: sum / sorted.length,
  }
}

export function seriesKey(entry) {
  const pkg = entry.package ?? ''
  const fullName =
    entry.fullName ??
    (entry.name && entry.suffix !== null && entry.suffix !== undefined
      ? `${entry.name}-${entry.suffix}`
      : entry.name ?? '')
  return `${pkg}::${fullName}`
}

function createSeries(entry) {
  const fullName =
    entry.fullName ??
    (entry.name && entry.suffix !== null && entry.suffix !== undefined
      ? `${entry.name}-${entry.suffix}`
      : entry.name ?? '')
  return {
    key: seriesKey(entry),
    package: entry.package ?? '',
    name: entry.name ?? fullName,
    fullName,
    suffix: entry.suffix ?? null,
    cpu: entry.cpu ?? '',
    samples: {},
    metrics: {},
  }
}

function addMetricSample(series, metric, value) {
  if (typeof value !== 'number' || !Number.isFinite(value)) return
  if (!series.samples[metric]) series.samples[metric] = []
  series.samples[metric].push(value)
}

export function buildBenchmarkSummary(text, options = {}) {
  const parsed = parseBenchmarkOutput(text)
  const generatedAt = options.generatedAt ?? new Date().toISOString()
  const warnings = [...parsed.warnings]
  const env = typeof process !== 'undefined' ? process.env : {}
  const metadata = {
    commit: options.commit !== undefined ? options.commit || null : env.GITHUB_SHA || null,
    goVersion: options.goVersion || env.GO_VERSION || null,
    goos: parsed.metadata.goos || options.goos || null,
    goarch: parsed.metadata.goarch || options.goarch || null,
    cpu: parsed.metadata.cpus[0] || options.cpu || null,
    cpus: parsed.metadata.cpus,
    benchtime: options.benchtime || null,
    count: options.count === undefined || options.count === null || options.count === '' ? null : Number(options.count),
    packages: parsed.metadata.packages,
    label: options.label || null,
  }
  for (const field of ['commit', 'goVersion', 'goos', 'goarch', 'cpu', 'benchtime', 'count']) {
    if (metadata[field] === null || metadata[field] === undefined || Number.isNaN(metadata[field])) {
      warnings.push(`missing benchmark metadata: ${field}`)
    }
  }
  if (metadata.count !== null && (!Number.isFinite(metadata.count) || metadata.count <= 0)) {
    warnings.push(`invalid benchmark metadata count: ${options.count}`)
    metadata.count = null
  }

  const byKey = new Map()
  for (const entry of parsed.benchmarks) {
    const key = seriesKey(entry)
    let series = byKey.get(key)
    if (!series) {
      series = createSeries(entry)
      byKey.set(key, series)
    }
    for (const metric of CORE_METRICS) {
      addMetricSample(series, metric, entry[metric])
    }
    for (const [unit, value] of Object.entries(entry.extras ?? {})) {
      addMetricSample(series, unit, value)
    }
  }
  const series = [...byKey.values()]
    .sort((a, b) => a.key.localeCompare(b.key))
    .map((item) => {
      const metrics = {}
      for (const metric of Object.keys(item.samples).sort()) {
        metrics[metric] = statsFor(item.samples[metric])
      }
      const { samples, ...rest } = item
      return { ...rest, samples, metrics }
    })

  return {
    schemaVersion: BENCHMARK_SUMMARY_SCHEMA_VERSION,
    generatedAt,
    source: options.source ?? 'benchmarks.txt',
    label: metadata.label,
    metadata,
    count: parsed.count,
    seriesCount: series.length,
    benchmarks: parsed.benchmarks,
    series,
    warnings,
  }
}

function seriesFromLegacyBenchmarks(benchmarks) {
  const byKey = new Map()
  for (const entry of benchmarks ?? []) {
    const key = seriesKey(entry)
    let item = byKey.get(key)
    if (!item) {
      item = { ...createSeries(entry), samples: {} }
      byKey.set(key, item)
    }
    for (const metric of CORE_METRICS) {
      addMetricSample(item, metric, entry[metric])
    }
    for (const [unit, value] of Object.entries(entry.extras ?? {})) {
      addMetricSample(item, unit, value)
    }
  }
  return [...byKey.values()].map((item) => {
    const metrics = {}
    for (const metric of Object.keys(item.samples).sort()) {
      metrics[metric] = statsFor(item.samples[metric])
    }
    const { samples, ...rest } = item
    return { ...rest, samples, metrics }
  })
}

export function normalizeBenchmarkSummary(summary) {
  if (!summary || typeof summary !== 'object') {
    return { metadata: {}, series: [], legacy: false, warnings: ['summary is not an object'], paired: null }
  }
  const legacy = !Array.isArray(summary.series)
  return {
    metadata: summary.metadata ?? {},
    series: legacy ? seriesFromLegacyBenchmarks(summary.benchmarks) : summary.series,
    legacy,
    warnings: Array.isArray(summary.warnings) ? summary.warnings : [],
    paired: summary.paired ?? null,
  }
}

function metricDirection(metric) {
  if (metric === 'mbPerSec') return -1 // lower is worse
  if (CORE_METRICS.includes(metric)) return 1 // higher is worse
  if (/(^|-)(ns|us|ms)$/.test(metric) || /ns\/|\/ns$|p50|p95|p99|latency|alloc/i.test(metric)) {
    return 1
  }
  return 0
}

// Time-based metrics depend on runner CPU/frequency; B/op and allocs/op are
// deterministic enough to remain comparable when the environment changes.
function isEnvironmentSensitiveMetric(metric) {
  if (metric === 'nsPerOp' || metric === 'mbPerSec') return true
  if (metric === 'bytesPerOp' || metric === 'allocsPerOp') return false
  return /(^|-)(ns|us|ms)$/.test(metric) || /ns\/|\/ns$|p50|p95|p99|latency/i.test(metric)
}

function spreadPercent(stats) {
  if (!stats || stats.count < 2 || !stats.median) return 0
  return ((stats.max - stats.min) / Math.abs(stats.median)) * 100
}

function statsRangeOverlap(baselineStats, currentStats) {
  const values = [baselineStats?.min, baselineStats?.max, currentStats?.min, currentStats?.max]
  if (values.some((value) => typeof value !== 'number' || !Number.isFinite(value))) return null
  return !(currentStats.min > baselineStats.max || baselineStats.min > currentStats.max)
}

function round(value, digits = 4) {
  if (!Number.isFinite(value)) return value
  const scale = 10 ** digits
  return Math.round(value * scale) / scale
}

function compareMetric(metric, baselineStats, currentStats, tolerancePercent, options = {}) {
  const base = baselineStats.median
  const current = currentStats.median
  const direction = metricDirection(metric)
  const delta = current - base
  const deltaPercent = base === 0 ? (current === 0 ? 0 : null) : (delta / Math.abs(base)) * 100
  const baseSpread = spreadPercent(baselineStats)
  const currentSpread = spreadPercent(currentStats)
  const noiseBand = Math.max(tolerancePercent, baseSpread, currentSpread)
  const result = {
    metric,
    direction: direction > 0 ? 'higher-is-worse' : direction < 0 ? 'lower-is-worse' : 'informational',
    baselineMedian: base,
    currentMedian: current,
    baselineCount: baselineStats.count,
    currentCount: currentStats.count,
    baselineMin: baselineStats.min,
    baselineMax: baselineStats.max,
    currentMin: currentStats.min,
    currentMax: currentStats.max,
    baselineSpreadPercent: round(baseSpread, 2),
    currentSpreadPercent: round(currentSpread, 2),
    rangesOverlap: statsRangeOverlap(baselineStats, currentStats),
    deltaPercent: deltaPercent === null ? null : round(deltaPercent, 2),
    noiseBandPercent: round(noiseBand, 2),
    status: 'unchanged',
  }
  if (options.environmentMismatch && isEnvironmentSensitiveMetric(metric)) {
    result.status = 'incomparable'
    result.reason = 'environment mismatch'
    return result
  }
  if (deltaPercent === null) {
    result.status = direction === 0 ? 'unchanged' : 'regression'
    return result
  }
  if (direction === 0) {
    result.status = Math.abs(deltaPercent) <= tolerancePercent ? 'unchanged' : 'changed'
    return result
  }
  const absDelta = Math.abs(deltaPercent)
  if (absDelta <= tolerancePercent) {
    result.status = 'unchanged'
    return result
  }
  if (absDelta <= noiseBand && (baseSpread > tolerancePercent || currentSpread > tolerancePercent)) {
    result.status = 'noise'
    return result
  }
  const worse = deltaPercent * direction > 0
  result.status = worse ? 'regression' : 'improvement'
  return result
}

export function compareBenchmarkSummaries(baselineSummary, currentSummary, options = {}) {
  const tolerancePercent = Number.isFinite(Number(options.tolerancePercent))
    ? Math.max(0, Number(options.tolerancePercent))
    : 10
  const baseline = normalizeBenchmarkSummary(baselineSummary)
  const current = normalizeBenchmarkSummary(currentSummary)
  const baseMap = new Map(baseline.series.map((item) => [item.key, item]))
  const currentMap = new Map(current.series.map((item) => [item.key, item]))
  // Legacy schema-1 summaries lack package attribution; match them by unique
  // full benchmark name so existing artifacts remain comparable where possible.
  for (const [key, item] of [...baseMap.entries()]) {
    if (item.package || currentMap.has(key)) continue
    const candidates = [...currentMap.values()].filter((entry) => entry.fullName === item.fullName)
    if (candidates.length === 1) {
      baseMap.delete(key)
      baseMap.set(candidates[0].key, item)
    }
  }
  for (const [key, item] of [...currentMap.entries()]) {
    if (item.package || baseMap.has(key)) continue
    const candidates = [...baseMap.values()].filter((entry) => entry.fullName === item.fullName)
    if (candidates.length === 1) {
      currentMap.delete(key)
      currentMap.set(candidates[0].key, item)
    }
  }
  const environmentMismatches = benchmarkMetadataMismatches(baseline.metadata, current.metadata)
  const environmentMismatch = environmentMismatches.length > 0
  const keys = [...new Set([...baseMap.keys(), ...currentMap.keys()])].sort()
  const classifications = []
  const counts = {
    total: keys.length,
    compared: 0,
    regressions: 0,
    improvements: 0,
    noise: 0,
    unchanged: 0,
    incomparable: 0,
    new: 0,
    removed: 0,
  }
  for (const key of keys) {
    const baseSeries = baseMap.get(key)
    const currentSeries = currentMap.get(key)
    if (!baseSeries) {
      counts.new += 1
      classifications.push({
        key,
        package: currentSeries.package,
        name: currentSeries.name,
        fullName: currentSeries.fullName,
        status: 'new',
        metrics: [],
      })
      continue
    }
    if (!currentSeries) {
      counts.removed += 1
      classifications.push({
        key,
        package: baseSeries.package,
        name: baseSeries.name,
        fullName: baseSeries.fullName,
        status: 'removed',
        metrics: [],
      })
      continue
    }
    counts.compared += 1
    const metricNames = [...new Set([...Object.keys(baseSeries.metrics), ...Object.keys(currentSeries.metrics)])].sort()
    const metrics = []
    for (const metric of metricNames) {
      const baseStats = baseSeries.metrics[metric]
      const curStats = currentSeries.metrics[metric]
      if (!baseStats || !curStats) continue
      const metricResult = compareMetric(metric, baseStats, curStats, tolerancePercent, {
        environmentMismatch,
      })
      if (['regression', 'improvement', 'noise'].includes(metricResult.status)) {
        const baseSamples = baseSeries.samples?.[metric]
        const curSamples = currentSeries.samples?.[metric]
        if (Array.isArray(baseSamples)) metricResult.baselineSamples = [...baseSamples]
        if (Array.isArray(curSamples)) metricResult.currentSamples = [...curSamples]
      }
      metrics.push(metricResult)
    }
    let status = 'unchanged'
    if (metrics.some((metric) => metric.status === 'regression')) status = 'regression'
    else if (metrics.some((metric) => metric.status === 'improvement')) status = 'improvement'
    else if (metrics.some((metric) => metric.status === 'noise')) status = 'noise'
    else if (metrics.some((metric) => metric.status === 'incomparable')) status = 'incomparable'
    if (status === 'regression') counts.regressions += 1
    else if (status === 'improvement') counts.improvements += 1
    else if (status === 'noise') counts.noise += 1
    else if (status === 'incomparable') counts.incomparable += 1
    else counts.unchanged += 1
    classifications.push({
      key,
      package: currentSeries.package,
      name: currentSeries.name,
      fullName: currentSeries.fullName,
      suffix: currentSeries.suffix,
      status,
      metrics,
      baseline: baseSeries.metrics,
      current: currentSeries.metrics,
    })
  }
  const warnings = []
  if (baseline.legacy) warnings.push('baseline summary uses legacy schema without package metadata')
  if (current.legacy) warnings.push('current summary uses legacy schema without package metadata')
  for (const mismatch of environmentMismatches) {
    warnings.push(
      `environment mismatch ${mismatch.field}: baseline=${mismatch.baseline} current=${mismatch.current}`,
    )
  }
  if (environmentMismatch) {
    warnings.push(
      'time-based metrics marked incomparable and excluded from regression/improvement counts because benchmark environment metadata differs',
    )
  }
  const baselinePaired = baseline.paired ?? null
  const currentPaired = current.paired ?? null
  const paired =
    baselinePaired || currentPaired
      ? {
          baseline: baselinePaired,
          current: currentPaired,
        }
      : null
  if (paired) {
    if (!baselinePaired || !currentPaired) {
      warnings.push('paired benchmark metadata is present on only one side')
    } else {
      if (baselinePaired.order !== currentPaired.order) {
        warnings.push(
          `paired benchmark order mismatch: baseline=${baselinePaired.order ?? 'n/a'} current=${currentPaired.order ?? 'n/a'}`,
        )
      }
      if (Boolean(baselinePaired.warmup) !== Boolean(currentPaired.warmup)) {
        warnings.push(
          `paired benchmark warmup mismatch: baseline=${Boolean(baselinePaired.warmup)} current=${Boolean(currentPaired.warmup)}`,
        )
      }
      if (baselinePaired.passes !== currentPaired.passes) {
        warnings.push(
          `paired benchmark passes mismatch: baseline=${baselinePaired.passes ?? 'n/a'} current=${currentPaired.passes ?? 'n/a'}`,
        )
      }
    }
  }
  return {
    schemaVersion: BENCHMARK_COMPARISON_SCHEMA_VERSION,
    generatedAt: options.generatedAt ?? new Date().toISOString(),
    policy: {
      mode: options.failOnRegression ? 'fail-on-regression' : 'advisory',
      tolerancePercent,
      noiseAware: true,
      noiseRule:
        'A metric delta is noise when |delta| exceeds tolerance but is within the max of tolerance and the baseline/current min-max spread relative to the median (requires >=2 samples).',
      directions: 'ns/op, B/op, allocs/op and latency-like extras: higher is worse; MB/s: lower is worse; other extras informational.',
      environmentGuard:
        'When goVersion/goos/goarch/cpu differ, time-based metrics (ns/op, MB/s, latency extras) are marked incomparable and excluded from regression/improvement counts; allocation metrics remain comparable.',
    },
    metadata: {
      baseline: baseline.metadata,
      current: current.metadata,
      paired,
    },
    counts,
    classifications,
    warnings,
  }
}

const STATUS_ORDER = new Map([
  ['regression', 0],
  ['improvement', 1],
  ['noise', 2],
  ['incomparable', 3],
  ['new', 4],
  ['removed', 5],
])

function formatMetricSummary(median, min, max, count) {
  const range = Number.isFinite(min) && Number.isFinite(max) ? `${min}–${max}` : '?'
  return `${median} (${range}, n=${count ?? '?'})`
}

export function renderComparisonMarkdown(report) {
  const lines = [
    '### Benchmark regression comparison',
    '',
    `- Mode: **${report.policy?.mode ?? 'advisory'}** (tolerance ${report.policy?.tolerancePercent ?? 10}%, noise-aware)`,
    `- Baseline commit: ${report.metadata?.baseline?.commit ?? 'unknown'}; current commit: ${report.metadata?.current?.commit ?? 'unknown'}`,
    `- Baseline Go/OS: ${report.metadata?.baseline?.goVersion ?? '?'} ${report.metadata?.baseline?.goos ?? '?'}/${report.metadata?.baseline?.goarch ?? '?'}; current: ${report.metadata?.current?.goVersion ?? '?'} ${report.metadata?.current?.goos ?? '?'}/${report.metadata?.current?.goarch ?? '?'}`,
    `- Baseline CPU: ${report.metadata?.baseline?.cpu ?? '?'}; current: ${report.metadata?.current?.cpu ?? '?'}`,
  ]
  const pairedInfo = report.metadata?.paired
  if (pairedInfo?.baseline || pairedInfo?.current) {
    const basePaired = pairedInfo?.baseline ?? {}
    const curPaired = pairedInfo?.current ?? {}
    lines.push(
      `- Paired protocol: order=${basePaired.order ?? '?'}/${curPaired.order ?? '?'}, warmup=${basePaired.warmup ?? '?'}/${curPaired.warmup ?? '?'}, passes=${basePaired.passes ?? '?'}/${curPaired.passes ?? '?'}`,
    )
  }
  lines.push(
    '',
    '| Class | Count |',
    '|---|---:|',
    `| compared | ${report.counts.compared} |`,
    `| regression | ${report.counts.regressions} |`,
    `| improvement | ${report.counts.improvements} |`,
    `| noise | ${report.counts.noise} |`,
    `| unchanged | ${report.counts.unchanged} |`,
    `| incomparable | ${report.counts.incomparable ?? 0} |`,
    `| new | ${report.counts.new} |`,
    `| removed | ${report.counts.removed} |`,
  )
  if (report.warnings?.length) {
    lines.push('', 'Warnings:', ...report.warnings.map((warning) => `- ${warning}`))
  }
  const notable = (report.classifications ?? [])
    .filter((item) => item.status !== 'unchanged')
    .sort((a, b) => {
      const orderDiff =
        (STATUS_ORDER.get(a.status) ?? 99) - (STATUS_ORDER.get(b.status) ?? 99)
      return (
        orderDiff ||
        (a.package ?? '').localeCompare(b.package ?? '') ||
        (a.fullName ?? '').localeCompare(b.fullName ?? '') ||
        (a.name ?? '').localeCompare(b.name ?? '')
      )
    })
  if (notable.length > 0) {
    lines.push(
      '',
      '| Status | Package | Benchmark | Metric | Baseline median (min–max, n) | Current median (min–max, n) | Delta % | Noise band % | Ranges overlap |',
    )
    lines.push('|---|---|---|---|---:|---:|---:|---:|---|')
    for (const item of notable) {
      if (item.status === 'new' || item.status === 'removed') {
        lines.push(
          `| ${item.status} | ${item.package || '(none)'} | ${item.fullName} | - | - | - | - | - | - |`,
        )
        continue
      }
      for (const metric of item.metrics ?? []) {
        if (metric.status === 'unchanged') continue
        lines.push(
          `| ${metric.status} | ${item.package || '(none)'} | ${item.fullName} | ${metric.metric} | ${formatMetricSummary(metric.baselineMedian, metric.baselineMin, metric.baselineMax, metric.baselineCount)} | ${formatMetricSummary(metric.currentMedian, metric.currentMin, metric.currentMax, metric.currentCount)} | ${metric.deltaPercent} | ${metric.noiseBandPercent} | ${metric.rangesOverlap === null || metric.rangesOverlap === undefined ? '-' : metric.rangesOverlap ? 'yes' : 'no'} |`,
        )
      }
    }
  }
  const evidence = []
  for (const item of report.classifications ?? []) {
    for (const metric of item.metrics ?? []) {
      if (metric.status !== 'regression' && metric.status !== 'improvement') continue
      if (!metric.baselineSamples && !metric.currentSamples) continue
      evidence.push({ item, metric })
    }
  }
  if (evidence.length > 0) {
    lines.push(
      '',
      '#### Raw samples for regression/improvement evidence',
      '',
      '| Status | Package | Benchmark | Metric | Baseline samples | Current samples |',
      '|---|---|---|---|---|---|',
    )
    for (const { item, metric } of evidence) {
      const baseSamples = (metric.baselineSamples ?? []).join(', ') || '-'
      const curSamples = (metric.currentSamples ?? []).join(', ') || '-'
      lines.push(
        `| ${metric.status} | ${item.package || '(none)'} | ${item.fullName} | ${metric.metric} | ${baseSamples} | ${curSamples} |`,
      )
    }
  }
  lines.push(
    '',
    'Single-run values are advisory; regressions are flagged for human review and machine-readable in the comparison JSON. Incomparable time metrics are excluded from regression/improvement counts when the benchmark environment differs.',
  )
  return `${lines.join('\n')}\n`
}
