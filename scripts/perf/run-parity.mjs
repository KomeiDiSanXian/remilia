#!/usr/bin/env node
// Hermetic v1/v2 parity benchmark harness (#641).
//
// Creates a temporary detached git worktree from the v1 ref (default
// v1-archived), copies the parity benchmark fixtures into that temp worktree
// only, runs paired benchmarks sequentially with fixed metadata, writes
// parity-report.json + parity-summary.md, and always removes the worktree.
import { execFileSync } from 'node:child_process'
import { cpus, hostname, release, tmpdir } from 'node:os'
import {
  copyFileSync,
  existsSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  rmSync,
  writeFileSync,
} from 'node:fs'
import { dirname, join, relative, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

import {
  V1_FIXTURES,
  WORKLOAD_MATRIX,
  aggregateSideOutput,
  buildParityReport,
  cleanupStaleRuns,
  renderParityMarkdown,
  validateWorkloadMatrix,
} from './parity-lib.mjs'

const scriptDir = dirname(fileURLToPath(import.meta.url))
const defaultRepo = resolve(scriptDir, '..', '..')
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
      'Usage: node scripts/perf/run-parity.mjs [options]',
      '  --v1-ref <ref>        v1 git ref used for the temporary detached worktree (default v1-archived)',
      '  --out-dir <dir>       output directory for parity-report.json/md + raw logs (default perf-out, gitignored)',
      '  --benchtime <dur>     go test -benchtime value (default 300ms; use 1x for smoke)',
      '  --count <n>           go test -count value (default 3)',
      '  --subset <a,b>        comma-separated workload ids (see --list-workloads)',
      '  --tmp-root <dir>      parent directory for temporary worktree/run marker (default os tmpdir)',
      '  --list-workloads      print the workload matrix (paired + explicit N/A) and exit',
      '  --keep-temp           retain temporary worktree for debugging (not for CI)',
      '  --repo <dir>          repository root (default derived from script path)',
    ].join('\n'),
  )
  process.exit(0)
}

if (has('list-workloads')) {
  console.log(JSON.stringify(WORKLOAD_MATRIX, null, 2))
  process.exit(0)
}

const repo = resolve(arg('repo', defaultRepo))
const v1Ref = arg('v1-ref', 'v1-archived')
const outDirArg = arg('out-dir', 'perf-out')
const benchtime = arg('benchtime', '300ms')
const countRaw = arg('count', '3')
const count = Number(countRaw)
const subsetRaw = arg('subset', '')
const tmpRoot = arg('tmp-root', tmpdir())
const keepTemp = has('keep-temp')

if (!Number.isInteger(count) || count <= 0) {
  console.error(`error: invalid --count ${countRaw}`)
  process.exit(2)
}
const matrixCheck = validateWorkloadMatrix(WORKLOAD_MATRIX)
if (!matrixCheck.ok) {
  console.error(`error: invalid workload matrix: ${matrixCheck.errors.join('; ')}`)
  process.exit(2)
}
const subset = subsetRaw
  .split(',')
  .map((item) => item.trim())
  .filter(Boolean)
const knownIds = new Set(WORKLOAD_MATRIX.map((item) => item.id))
const unknown = subset.filter((id) => !knownIds.has(id))
if (unknown.length > 0) {
  console.error(`error: unknown workload id(s): ${unknown.join(', ')}`)
  process.exit(2)
}
const selected = subset.length > 0 ? WORKLOAD_MATRIX.filter((item) => subset.includes(item.id)) : WORKLOAD_MATRIX

function run(command, args, options = {}) {
  return execFileSync(command, args, {
    encoding: 'utf8',
    stdio: ['ignore', 'pipe', 'pipe'],
    maxBuffer: 64 * 1024 * 1024,
    ...options,
  })
}

function tryRun(command, args, options = {}) {
  try {
    return { ok: true, stdout: run(command, args, options), stderr: '' }
  } catch (error) {
    return {
      ok: false,
      stdout: String(error.stdout ?? ''),
      stderr: String(error.stderr ?? error.message ?? ''),
      status: error.status ?? 1,
    }
  }
}

function git(args, options = {}) {
  return run('git', args, { cwd: repo, ...options }).trim()
}

function repoStatus() {
  return git(['status', '--porcelain'])
}

const repoStatusBefore = repoStatus()
const repoCleanBefore = repoStatusBefore === ''
const outDir = resolve(process.cwd(), outDirArg)

const v1CommitCheck = tryRun('git', ['rev-parse', '--verify', `${v1Ref}^{commit}`], { cwd: repo })
if (!v1CommitCheck.ok) {
  console.error(
    `error: v1 ref "${v1Ref}" not found (create/fetch the archived branch or pass --v1-ref): ${v1CommitCheck.stderr.trim()}`,
  )
  process.exit(2)
}
const v1Commit = v1CommitCheck.stdout.trim()
const v2Commit = git(['rev-parse', 'HEAD'])
const v2Dirty = repoCleanBefore ? false : true

let goVersion = ''
let goos = ''
let goarch = ''
try {
  goVersion = run('go', ['env', 'GOVERSION']).trim()
  goos = run('go', ['env', 'GOOS']).trim()
  goarch = run('go', ['env', 'GOARCH']).trim()
} catch (error) {
  console.error(`error: Go toolchain not available: ${error.message}`)
  process.exit(2)
}

if (outDir.startsWith(repo) && !outDir.startsWith(join(repo, 'perf-out'))) {
  console.error(
    `warning: output dir ${outDir} is inside the repo but not the gitignored perf-out/ directory; repo status may change`,
  )
}
mkdirSync(outDir, { recursive: true })
mkdirSync(join(outDir, 'raw'), { recursive: true })
mkdirSync(tmpRoot, { recursive: true })

// Best-effort cleanup of previously interrupted parity temp runs.
cleanupStaleRuns({
  tmpRoot,
  isPidAlive: (pid) => {
    try {
      process.kill(pid, 0)
      return true
    } catch {
      return false
    }
  },
  removeWorktree: (v1Dir) => {
    tryRun('git', ['worktree', 'remove', '--force', v1Dir], { cwd: repo })
  },
})

const tempDir = mkdtempSync(join(tmpRoot, 'remilia-parity-'))
const v1Dir = join(tempDir, 'v1')
writeFileSync(join(tempDir, 'run.json'), `${JSON.stringify({ pid: process.pid, v1Ref, v1Dir })}\n`, 'utf8')

let cleaned = false
function cleanup() {
  if (cleaned || keepTemp) return
  cleaned = true
  try {
    const removed = tryRun('git', ['worktree', 'remove', '--force', v1Dir], { cwd: repo })
    if (!removed.ok) {
      tryRun('git', ['worktree', 'prune'], { cwd: repo })
    }
  } finally {
    rmSync(tempDir, { recursive: true, force: true })
  }
}

for (const signal of ['SIGINT', 'SIGTERM']) {
  process.on(signal, () => {
    cleanup()
    process.exit(signal === 'SIGINT' ? 130 : 143)
  })
}

let v1WorktreeRemoved = false
try {
  const add = tryRun('git', ['worktree', 'add', '--detach', v1Dir, v1Ref], { cwd: repo })
  if (!add.ok) {
    throw new Error(`git worktree add failed for ${v1Ref}: ${add.stderr.trim()}`)
  }
  for (const fixture of V1_FIXTURES) {
    const source = join(repo, 'scripts', 'perf', 'v1', fixture)
    const target = join(v1Dir, fixture.replace(/\.txt$/, ''))
    mkdirSync(dirname(target), { recursive: true })
    copyFileSync(source, target)
  }

  const results = []
  const raw = {}
  for (const workload of selected) {
    const entry = { workload, v1: null, v2: null, raw: null, error: null }
    const runSide = (side, label, cwd, isV1) => {
      const args = ['test']
      if (isV1) args.push('-tags', 'v1parity')
      args.push(
        side.package,
        '-run',
        '^$',
        '-bench',
        side.pattern,
        '-benchmem',
        '-benchtime',
        benchtime,
        '-count',
        String(count),
        '-cpu',
        '1',
        '-timeout',
        '600s',
      )
      const started = Date.now()
      const result = tryRun('go', args, { cwd, env: { ...process.env, GOFLAGS: '' } })
      const rawFile = join('raw', `${workload.id}-${label}.txt`)
      const combined = `${result.stdout ?? ''}${result.stderr ? `\n[stderr]\n${result.stderr}` : ''}`
      writeFileSync(join(outDir, rawFile), combined, 'utf8')
      raw[label] = rawFile.replaceAll('\\', '/')
      if (!result.ok) {
        const message = `${workload.id} ${label} go test failed (exit ${result.status}): ${String(result.stderr ?? '').trim().slice(0, 500)}`
        entry.error = entry.error ? `${entry.error}; ${message}` : message
        return null
      }
      const aggregate = aggregateSideOutput(result.stdout)
      if (aggregate.count === 0) {
        const message = `${workload.id} ${label} produced no benchmark lines (pattern ${side.pattern})`
        entry.error = entry.error ? `${entry.error}; ${message}` : message
        return null
      }
      return { ...aggregate, elapsedMs: Date.now() - started, rawFile }
    }
    if (workload.v1) entry.v1 = runSide(workload.v1, 'v1', v1Dir, true)
    if (workload.v2) entry.v2 = runSide(workload.v2, 'v2', repo, false)
    entry.raw = { ...raw }
    results.push(entry)
  }

  cleanup()
  v1WorktreeRemoved = !existsSync(v1Dir) && !existsSync(tempDir)
  const repoStatusAfter = repoStatus()
  const metadata = {
    v1Ref,
    v1Commit,
    v2Commit,
    v2Dirty,
    goVersion,
    goos,
    goarch,
    cpu: cpus()[0]?.model ?? '',
    cpuCount: cpus().length,
    hostname: hostname(),
    os: `${process.platform} ${release()}`,
    date: new Date().toISOString(),
    benchtime,
    count,
    v1WorktreeRemoved,
    repoCleanBefore,
    repoCleanAfter: repoStatusAfter === '',
    repoStatusUnchanged: repoStatusBefore === repoStatusAfter,
    source: 'scripts/perf/run-parity.mjs',
  }
  const report = buildParityReport({ metadata, results })
  const jsonPath = join(outDir, 'parity-report.json')
  const mdPath = join(outDir, 'parity-summary.md')
  writeFileSync(jsonPath, `${JSON.stringify(report, null, 2)}\n`, 'utf8')
  const markdown = renderParityMarkdown(report)
  writeFileSync(mdPath, markdown, 'utf8')
  process.stdout.write(markdown)
  console.log(`wrote ${relative(process.cwd(), jsonPath) || jsonPath} and ${relative(process.cwd(), mdPath) || mdPath}`)
  const errors = results.filter((item) => item.error)
  if (errors.length > 0) {
    for (const item of errors) console.error(`error: ${item.error}`)
    process.exitCode = 1
  }
} catch (error) {
  cleanup()
  console.error(`error: ${error.message}`)
  process.exitCode = 1
}
