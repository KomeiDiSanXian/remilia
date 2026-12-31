#!/usr/bin/env node
// Run the normalized Go benchmark workload twice on the same CI runner:
// baseline (old commit, detached worktree) then current HEAD (new version).
// Supports ab/ba/abba execution order and optional warmup so paired comparisons
// stay on one hardware environment and reduce ordering/thermal bias.
import { execFileSync } from 'node:child_process'
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

import { buildBenchmarkSummary } from './benchmark-lib.mjs'

const scriptDir = dirname(fileURLToPath(import.meta.url))
const defaultRepo = resolve(scriptDir, '..')
const argv = process.argv.slice(2)

function arg(name, fallback = '') {
  const inline = argv.find((item) => item.startsWith(`--${name}=`))
  if (inline) return inline.slice(name.length + 3)
  const index = argv.indexOf(`--${name}`)
  if (index >= 0 && index + 1 < argv.length && !argv[index + 1].startsWith('--')) {
    return argv[index + 1]
  }
  return fallback
}

function has(name) {
  return argv.includes(`--${name}`) || argv.some((item) => item.startsWith(`--${name}=`))
}

if (has('help') || has('h')) {
  console.log(
    [
      'Usage: node scripts/benchmark-paired.mjs --out-dir <dir> [options]',
      'Runs the normalized benchmark workload sequentially on the old baseline commit and current HEAD in one job.',
      '  --baseline-commit <sha>   old commit to check out in a temporary detached worktree (empty = current only)',
      '  --out-dir <dir>           output directory for benchmarks.txt/summary and baseline-* files',
      '  --benchtime <dur>         go test -benchtime value (default 300ms)',
      '  --count <n>               go test -count value (default 3)',
      '  --order <ab|ba|abba>      execution order (default ab; abba runs baseline,current,current,baseline)',
      '  --alternate               alias for --order abba',
      '  --warmup                  run a 1x warmup benchmark pass for each side before measured passes',
      '  --current-label <label>   summary metadata label for current HEAD (default nightly)',
      '  --baseline-label <label>  summary metadata label for baseline commit (default baseline)',
      '  --go-version <ver>        override go version metadata (default: go env GOVERSION)',
      '  --repo <dir>              repository root (default derived from script path)',
      '  --timeout-seconds <n>     per-side benchmark timeout (default 1200)',
    ].join('\n'),
  )
  process.exit(0)
}

function fail(message, code = 2) {
  console.error(`error: ${message}`)
  process.exit(code)
}

const outDirArg = arg('out-dir')
if (!outDirArg) fail('--out-dir is required')
const repo = resolve(process.cwd(), arg('repo', defaultRepo))
const baselineCommit = arg('baseline-commit').trim()
const benchtime = arg('benchtime', '300ms')
const countRaw = arg('count', '3')
const count = Number(countRaw)
if (!Number.isInteger(count) || count <= 0) fail(`invalid --count ${countRaw}`)
const currentLabel = arg('current-label', 'nightly')
const baselineLabel = arg('baseline-label', 'baseline')
const timeoutSeconds = Number(arg('timeout-seconds', '1200'))
if (!Number.isFinite(timeoutSeconds) || timeoutSeconds <= 0) {
  fail(`invalid --timeout-seconds ${arg('timeout-seconds')}`)
}
const orderName = (has('alternate') ? 'abba' : arg('order', 'ab')).toLowerCase()
const orders = {
  ab: ['baseline', 'current'],
  ba: ['current', 'baseline'],
  abba: ['baseline', 'current', 'current', 'baseline'],
}
if (!orders[orderName]) fail(`invalid --order ${orderName} (expected ab, ba or abba)`)
const order = orders[orderName]
const warmup = has('warmup')
const outDir = resolve(process.cwd(), outDirArg)
mkdirSync(outDir, { recursive: true })

function git(args, options = {}) {
  return execFileSync('git', args, {
    cwd: repo,
    encoding: 'utf8',
    stdio: ['ignore', 'pipe', 'pipe'],
    ...options,
  }).trim()
}

function goEnv(name) {
  try {
    return execFileSync('go', ['env', name], {
      cwd: repo,
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'pipe'],
    }).trim()
  } catch {
    return ''
  }
}

const goVersion = arg('go-version', '') || goEnv('GOVERSION')
const currentCommit = git(['rev-parse', 'HEAD'])

function runBenchmark(cwd, runBenchtime = benchtime, runCount = count) {
  const args = [
    'test',
    '-run',
    '^$',
    '-bench',
    '.',
    '-benchmem',
    `-count=${runCount}`,
    `-benchtime=${runBenchtime}`,
    '-cpu=1',
    '-p',
    '1',
    '-timeout',
    '900s',
    './...',
  ]
  return execFileSync('go', args, {
    cwd,
    encoding: 'utf8',
    stdio: ['ignore', 'pipe', 'pipe'],
    maxBuffer: 64 * 1024 * 1024,
    timeout: timeoutSeconds * 1000,
  })
}

function writeSummary(text, fileName, { commit, label, passes }) {
  const summary = buildBenchmarkSummary(text, {
    source: fileName,
    commit,
    goVersion,
    benchtime,
    count: count * passes,
    label,
  })
  if (!summary.count) {
    throw new Error(`no benchmark lines found in ${fileName}`)
  }
  summary.paired = { order: orderName, warmup, passes }
  summary.note =
    'Paired same-runner benchmark run (old baseline commit and current HEAD in one CI job); single-run values remain advisory.'
  writeFileSync(join(outDir, fileName), `${JSON.stringify(summary, null, 2)}\n`, 'utf8')
  return summary
}

const status = {
  schemaVersion: 1,
  generatedAt: new Date().toISOString(),
  order: orderName,
  orderSequence: order,
  warmup,
  benchtime,
  count,
  baselineCommit: baselineCommit || null,
  currentCommit,
  baseline: {
    requestedCommit: baselineCommit || null,
    ran: false,
    commit: null,
    expectedPasses: order.filter((side) => side === 'baseline').length,
    completedPasses: 0,
    warmup: { ran: false, durationMs: 0, error: null },
    runs: [],
    durationMs: 0,
    error: null,
  },
  current: {
    ran: false,
    commit: currentCommit,
    expectedPasses: order.filter((side) => side === 'current').length,
    completedPasses: 0,
    warmup: { ran: false, durationMs: 0, error: null },
    runs: [],
    durationMs: 0,
    error: null,
  },
}

function runWithTiming(cwd, runBenchtime, runCount) {
  const started = Date.now()
  try {
    const stdout = runBenchmark(cwd, runBenchtime, runCount)
    return { ok: true, stdout, durationMs: Date.now() - started }
  } catch (error) {
    return {
      ok: false,
      stdout: error.stdout ? String(error.stdout) : '',
      stderr: error.stderr ? String(error.stderr) : '',
      error: String(error.message),
      durationMs: Date.now() - started,
    }
  }
}

let baselineDir = null
let tempParent = null
let worktreeAdded = false
if (baselineCommit) {
  tempParent = mkdtempSync(join(tmpdir(), 'remilia-paired-bench-'))
  baselineDir = join(tempParent, 'baseline')
  try {
    git(['worktree', 'add', '--detach', baselineDir, baselineCommit])
    worktreeAdded = true
  } catch (error) {
    status.baseline.error = `cannot check out baseline commit ${baselineCommit}: ${String(error.stderr || error.message)}`
    console.error(`warning: paired baseline benchmark failed: ${status.baseline.error}`)
    baselineDir = null
  }
} else {
  console.log('warning: no baseline commit provided; running current benchmark only')
}

const outputs = { baseline: [], current: [] }
let baselineFailed = Boolean(baselineCommit && status.baseline.error)
let currentFailed = false
let warmupBaselineDone = false
let warmupCurrentDone = false

function runSideWarmup(side) {
  const state = status[side]
  if (side === 'baseline' && (!baselineDir || baselineFailed)) return
  if (side === 'current' && currentFailed) return
  if ((side === 'baseline' && warmupBaselineDone) || (side === 'current' && warmupCurrentDone)) return
  if (side === 'baseline') warmupBaselineDone = true
  else warmupCurrentDone = true
  const cwd = side === 'baseline' ? baselineDir : repo
  const result = runWithTiming(cwd, '1x', 1)
  state.warmup = {
    ran: result.ok,
    durationMs: result.durationMs,
    error: result.ok ? null : result.error,
  }
  if (result.ok) {
    const fileName = side === 'baseline' ? 'baseline-benchmarks-warmup.txt' : 'benchmarks-warmup.txt'
    writeFileSync(join(outDir, fileName), result.stdout, 'utf8')
    return
  }
  console.error(`warning: ${side} benchmark warmup failed: ${result.error}`)
  if (side === 'baseline') {
    baselineFailed = true
    state.error = state.error ?? `warmup failed: ${result.error}`
  } else {
    currentFailed = true
    state.error = state.error ?? `warmup failed: ${result.error}`
  }
}

if (warmup) {
  runSideWarmup('baseline')
  runSideWarmup('current')
}

for (let index = 0; index < order.length; index += 1) {
  if (currentFailed) break
  const side = order[index]
  if (side === 'baseline' && (!baselineDir || baselineFailed)) continue
  const state = status[side]
  const cwd = side === 'baseline' ? baselineDir : repo
  const result = runWithTiming(cwd, benchtime, count)
  state.durationMs += result.durationMs
  state.runs.push({
    sequence: index,
    ok: result.ok,
    durationMs: result.durationMs,
    error: result.ok ? null : result.error,
  })
  if (result.ok) {
    outputs[side].push(result.stdout)
    state.completedPasses += 1
    continue
  }
  if (result.stderr) console.error(result.stderr)
  state.error = state.error ?? result.error
  if (side === 'baseline') {
    baselineFailed = true
    if (result.stdout) writeFileSync(join(outDir, 'baseline-benchmarks.txt'), result.stdout, 'utf8')
    console.error(`warning: paired baseline benchmark failed: ${result.error}`)
  } else {
    currentFailed = true
    if (result.stdout) writeFileSync(join(outDir, 'benchmarks.txt'), result.stdout, 'utf8')
    console.error(`warning: paired current benchmark failed: ${result.error}`)
  }
}

if (!baselineFailed && baselineDir && outputs.baseline.length === status.baseline.expectedPasses) {
  try {
    const text = outputs.baseline.join('\n')
    writeFileSync(join(outDir, 'baseline-benchmarks.txt'), text, 'utf8')
    writeSummary(text, 'baseline-benchmark-summary.json', {
      commit: baselineCommit,
      label: baselineLabel,
      passes: status.baseline.expectedPasses,
    })
    status.baseline.ran = true
    status.baseline.commit = baselineCommit
    console.log(`paired benchmark baseline: ran ${baselineCommit} (${status.baseline.expectedPasses} pass(es), order=${orderName})`)
  } catch (error) {
    rmSync(join(outDir, 'baseline-benchmark-summary.json'), { force: true })
    status.baseline.error = status.baseline.error ?? String(error.message)
    console.error(`warning: paired baseline benchmark failed: ${error.message}`)
  }
} else if (baselineCommit) {
  rmSync(join(outDir, 'baseline-benchmark-summary.json'), { force: true })
  if (!status.baseline.error) status.baseline.error = 'incomplete baseline benchmark passes'
  console.error(`warning: paired baseline benchmark failed: ${status.baseline.error}`)
} else {
  rmSync(join(outDir, 'baseline-benchmark-summary.json'), { force: true })
}

if (!currentFailed && outputs.current.length === status.current.expectedPasses) {
  try {
    const text = outputs.current.join('\n')
    writeFileSync(join(outDir, 'benchmarks.txt'), text, 'utf8')
    writeSummary(text, 'benchmark-summary.json', {
      commit: currentCommit,
      label: currentLabel,
      passes: status.current.expectedPasses,
    })
    status.current.ran = true
    console.log(`paired benchmark current: ran ${currentCommit} (${status.current.expectedPasses} pass(es), order=${orderName})`)
  } catch (error) {
    currentFailed = true
    status.current.error = status.current.error ?? String(error.message)
    console.error(`warning: paired current benchmark failed: ${error.message}`)
  }
} else {
  currentFailed = true
  if (!status.current.error) status.current.error = 'incomplete current benchmark passes'
  console.error(`warning: paired current benchmark failed: ${status.current.error}`)
}

if (worktreeAdded && baselineDir) {
  try {
    git(['worktree', 'remove', '--force', baselineDir])
  } catch {
    try {
      git(['worktree', 'prune'])
    } catch {
      // best effort cleanup
    }
  }
}
if (tempParent) rmSync(tempParent, { recursive: true, force: true })

writeFileSync(join(outDir, 'paired-benchmark-status.json'), `${JSON.stringify(status, null, 2)}\n`, 'utf8')

if (currentFailed) {
  process.exit(1)
}
