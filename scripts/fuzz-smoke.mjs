#!/usr/bin/env node
// Nightly fuzz smoke（#405）：发现仓库中的 Go 原生 Fuzz 目标并逐一执行短时 fuzz。
//
// 用法：
//   node scripts/fuzz-smoke.mjs --out nightly-artifacts/fuzz-smoke.json --fuzztime 20s
//
// 当前仓库可能还没有 Fuzz 目标（由 #403 补充）：此时记录 status=no-targets 并退出 0，
// 明确表示“尚未配置”，不会把没有运行 fuzz 描述为通过。seed corpus 由常规 go test 覆盖。
import { execFileSync, spawnSync } from 'node:child_process'
import { existsSync, mkdirSync, readdirSync, readFileSync, statSync, writeFileSync } from 'node:fs'
import { dirname, relative, resolve } from 'node:path'

import { discoverFuzzTargets } from './test-quality-lib.mjs'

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
      'Usage: node scripts/fuzz-smoke.mjs [options]',
      '  --out <path>        Machine-readable result JSON (required)',
      '  --fuzztime <dur>    Per-target fuzz duration (default: 20s)',
      '  --root <dir>        Repository root (default: cwd)',
      '  --help              Show this help',
    ].join('\n'),
  )
  process.exit(0)
}

function fail(message, code = 1) {
  console.error(`error: ${message}`)
  process.exit(code)
}

const root = resolve(process.cwd(), arg('root', '.'))
const out = arg('out')
const fuzztime = arg('fuzztime', '20s')
if (!out) fail('--out is required', 2)
if (!/^\d+(?:\.\d+)?(?:ns|us|µs|ms|s|m)$/.test(fuzztime)) {
  fail(`invalid --fuzztime "${fuzztime}" (expected Go duration such as 20s)`, 2)
}

function walk(dir, found = []) {
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    if (['.git', 'node_modules', 'vendor', 'site', 'data', 'logs'].includes(entry.name)) continue
    const full = resolve(dir, entry.name)
    if (entry.isDirectory()) walk(full, found)
    else if (entry.isFile() && entry.name.endsWith('_test.go')) found.push(full)
  }
  return found
}

function listTestFiles() {
  let files = []
  try {
    const tracked = execFileSync('git', ['ls-files', '*_test.go'], {
      cwd: root,
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'pipe'],
    })
      .split(/\r?\n/)
      .map((line) => line.trim())
      .filter(Boolean)
    files = tracked
  } catch {
    files = walk(root).map((full) => relative(root, full).replaceAll('\\', '/'))
  }
  const entries = []
  for (const path of files) {
    const full = resolve(root, path)
    if (!existsSync(full) || !statSync(full).isFile()) continue
    entries.push({ path, content: readFileSync(full, 'utf8') })
  }
  return entries
}

const targets = discoverFuzzTargets(listTestFiles())
const result = {
  schemaVersion: 1,
  generatedAt: new Date().toISOString(),
  fuzztime,
  status: targets.length === 0 ? 'no-targets' : 'completed',
  targetCount: targets.length,
  targets,
  runs: [],
}

if (targets.length === 0) {
  console.log(
    'fuzz-smoke: no native Fuzz* targets found; recorded as status=no-targets (not a pass).',
  )
} else {
  for (const target of targets) {
    const started = Date.now()
    const proc = spawnSync(
      'go',
      [
        'test',
        '-count=1',
        '-run',
        '^$',
        `-fuzz=^${target.name}$`,
        `-fuzztime=${fuzztime}`,
        target.packagePath,
      ],
      {
        cwd: root,
        encoding: 'utf8',
        env: process.env,
        maxBuffer: 50 * 1024 * 1024,
      },
    )
    const exitCode = proc.status ?? 1
    const run = {
      name: target.name,
      package: target.packagePath,
      exitCode,
      durationMs: Date.now() - started,
      output: `${proc.stdout ?? ''}${proc.stderr ?? ''}`.slice(-20000),
    }
    result.runs.push(run)
    if (exitCode !== 0) {
      result.status = 'failed'
      process.stderr.write(run.output)
      console.error(`error: fuzz target ${target.name} failed (exit ${exitCode})`)
    } else {
      console.log(`fuzz target ${target.name}: ok (${fuzztime})`)
    }
  }
}

const targetPath = resolve(process.cwd(), out)
mkdirSync(dirname(targetPath), { recursive: true })
writeFileSync(targetPath, `${JSON.stringify(result, null, 2)}\n`, 'utf8')
console.log(
  `fuzz-smoke: status=${result.status} targets=${result.targetCount} -> ${targetPath}`,
)
process.exit(result.status === 'failed' ? 1 : 0)
