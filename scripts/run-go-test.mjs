#!/usr/bin/env node
// 运行 `go test -json`，把原始 JSONL 写入结果文件并输出紧凑的人类可读摘要（#405）。
//
// 用法：
//   node scripts/run-go-test.mjs --results test-results.jsonl -count=1 -race -shuffle=on -p 4 -timeout 300s ./...
//
// 退出码与 go test 一致；失败测试和构建失败的输出会打印到日志，便于 CI 排障。
import { spawn } from 'node:child_process'
import { createWriteStream, mkdirSync } from 'node:fs'
import { dirname, resolve } from 'node:path'
import { createInterface } from 'node:readline'

const argv = process.argv.slice(2)

if (argv.includes('--help') || argv.includes('-h')) {
  console.log(
    [
      'Usage: node scripts/run-go-test.mjs --results <jsonl> [go test args...]',
      'Runs `go test -json <go test args...>`; writes raw JSONL to --results.',
    ].join('\n'),
  )
  process.exit(0)
}

let resultsPath = ''
const goArgs = []
for (let index = 0; index < argv.length; index++) {
  const item = argv[index]
  if (item === '--results') {
    resultsPath = argv[index + 1] ?? ''
    index += 1
  } else if (item.startsWith('--results=')) {
    resultsPath = item.slice('--results='.length)
  } else {
    goArgs.push(item)
  }
}

if (!resultsPath) {
  console.error('error: --results <path> is required')
  process.exit(2)
}

const absoluteResults = resolve(process.cwd(), resultsPath)
mkdirSync(dirname(absoluteResults), { recursive: true })
const resultsStream = createWriteStream(absoluteResults, { encoding: 'utf8' })

const testArgs = goArgs.includes('-json') ? goArgs : ['-json', ...goArgs]
const child = spawn('go', ['test', ...testArgs], {
  stdio: ['inherit', 'pipe', 'pipe'],
  env: process.env,
})

const packages = new Map()
const testOutput = new Map()
const testResults = new Map()

function ensurePackage(pkg) {
  if (!packages.has(pkg)) {
    packages.set(pkg, { status: '', elapsed: 0, failedTests: 0, output: [] })
  }
  return packages.get(pkg)
}

function handleEvent(event) {
  const action = String(event.Action ?? '')
  const pkg = String(event.Package ?? '')
  const testName = String(event.Test ?? '')

  if (action === 'build-output' || action === 'build-fail') {
    const output = String(event.Output ?? '')
    if (action === 'build-fail') process.stderr.write(output)
    else process.stdout.write(output)
    return
  }

  if (!pkg) return
  const pkgState = ensurePackage(pkg)

  if (action === 'output') {
    const output = String(event.Output ?? '')
    if (testName) {
      const key = `${pkg}\0${testName}`
      const buffer = testOutput.get(key) ?? []
      if (buffer.length < 500) buffer.push(output)
      testOutput.set(key, buffer)
    } else if (pkgState.output.length < 200) {
      pkgState.output.push(output)
    }
    return
  }

  if (!testName) {
    if (action === 'pass' || action === 'fail' || action === 'skip') {
      pkgState.status = action
      pkgState.elapsed = Number(event.Elapsed ?? 0)
      if (action === 'fail' && pkgState.failedTests === 0 && pkgState.output.length > 0) {
        process.stdout.write(pkgState.output.join(''))
      }
      const statusLabel =
        action === 'pass' ? 'ok  ' : action === 'fail' ? 'FAIL' : 'skip'
      const elapsed = pkgState.elapsed ? `\t${pkgState.elapsed.toFixed(3)}s` : ''
      process.stdout.write(`${statusLabel}\t${pkg}${elapsed}\n`)
    }
    return
  }

  if (action === 'pass' || action === 'fail' || action === 'skip') {
    const key = `${pkg}\0${testName}`
    if (!testResults.has(key)) {
      testResults.set(key, action)
      if (action === 'fail') {
        pkgState.failedTests += 1
        const buffer = testOutput.get(key)
        if (buffer && buffer.length > 0) process.stdout.write(buffer.join(''))
        process.stdout.write(`--- FAIL: ${testName}\n`)
      }
    }
  }
}

const stdoutReader = createInterface({ input: child.stdout, crlfDelay: Infinity })
stdoutReader.on('line', (line) => {
  resultsStream.write(`${line}\n`)
  if (!line.trim().startsWith('{')) {
    if (line.trim()) process.stderr.write(`${line}\n`)
    return
  }
  try {
    handleEvent(JSON.parse(line))
  } catch {
    process.stderr.write(`${line}\n`)
  }
})

let stderrText = ''
child.stderr.on('data', (chunk) => {
  const text = chunk.toString()
  stderrText += text
  process.stderr.write(text)
})

let spawnError = null
child.on('error', (error) => {
  spawnError = error
  process.stderr.write(`error: failed to start go test: ${error.message}\n`)
})

let finished = false
function finalize(exitCode) {
  if (finished) return
  finished = true
  if (spawnError) {
    resultsStream.end(() => {
      process.exitCode = 1
    })
    return
  }
  let passed = 0
  let failed = 0
  let skipped = 0
  for (const result of testResults.values()) {
    if (result === 'pass') passed += 1
    else if (result === 'fail') failed += 1
    else if (result === 'skip') skipped += 1
  }
  process.stdout.write(
    `test summary: ${passed} passed, ${failed} failed, ${skipped} skipped ` +
      `(exit ${exitCode}, results: ${absoluteResults})\n`,
  )
  if (stderrText && !stderrText.endsWith('\n')) process.stderr.write('\n')
  resultsStream.end(() => {
    process.exitCode = exitCode
  })
}

child.on('close', (code, signal) => {
  if (signal) {
    process.stderr.write(`error: go test terminated by signal ${signal}\n`)
    finalize(1)
    return
  }
  finalize(code ?? 1)
})
