// 测试证据解析与校验纯函数（#405）：
//   - Go coverage profile 解析与高风险模块分区（整体覆盖率仅作趋势，不设全仓硬阈值）
//   - go test -json 解析、被跳过的 Redis/etcd 服务测试识别
//   - benchmark 输出与 Fuzz 目标发现辅助
//
// 自动化只校验证据是否完整（是否真的运行了测试、服务测试是否被跳过），
// 不判断测试断言是否正确；行为契约与测试有效性仍由 PR/Issue 证据和人工审查负责。

export const SERVICE_TEST_PACKAGES = [
  'runtime',
  'lease/redislease',
  'lease/etcdlease',
  'spool/redisstream',
  'chaos',
  'egress/redis',
  'effect/redisoutbox',
  'state/redisstore',
  'state/redissent',
  'state/redisdedup',
]

// 已知与外部服务无关的跳过原因（例如 chaos 的 kill -9 helper 子进程）。
export const NON_SERVICE_SKIP_PATTERNS = [/helper process/i]

export const SERVICE_SKIP_PATTERNS = [
  /REDIS_URL/i,
  /ETCD_ENDPOINTS/i,
  /redis unavailable/i,
  /etcd unavailable/i,
  /skipping redis/i,
  /skipping etcd/i,
]

export const COVERAGE_AREAS = [
  {
    id: 'state-persistence',
    label: 'State / Persistence',
    prefixes: ['state/'],
  },
  {
    id: 'spool-outbox',
    label: 'Spool / Outbox',
    prefixes: ['spool/', 'effect/'],
  },
  {
    id: 'lease-runtime-ha',
    label: 'Lease / Runtime / HA',
    prefixes: ['lease/', 'runtime/'],
  },
  {
    id: 'plugin-host-lifecycle',
    label: 'Plugin Host / Lifecycle',
    prefixes: ['plugin/'],
  },
  {
    id: 'platform-adapters',
    label: 'Platform Adapters',
    prefixes: ['transport/'],
  },
  {
    id: 'ai-mcp-kb',
    label: 'AI / MCP / KB',
    prefixes: ['ai/', 'builtin/ai/'],
  },
]

const MODULE_PREFIX = 'github.com/KomeiDiSanXian/remilia/v2/'

export function normalizeRepoPath(filePath) {
  let value = String(filePath ?? '').trim().replaceAll('\\', '/')
  if (value.startsWith('./')) value = value.slice(2)
  if (value.startsWith(MODULE_PREFIX)) value = value.slice(MODULE_PREFIX.length)
  return value
}

export function normalizePackageName(pkg) {
  return normalizeRepoPath(pkg)
}

export function parseCoverageProfile(text) {
  const rawLines = String(text ?? '').split(/\r?\n/)
  let mode = ''
  const lines = []
  for (const raw of rawLines) {
    const line = raw.trim()
    if (!line) continue
    if (line.startsWith('mode:')) {
      if (!mode) {
        mode = line.slice('mode:'.length).trim()
        continue
      }
    }
    lines.push(line)
  }
  if (!mode) throw new Error('coverage profile is missing the "mode:" header')

  const files = {}
  let totalStatements = 0
  let coveredStatements = 0
  let blocks = 0
  for (const line of lines) {
    const match =
      /^(.+):(\d+)\.(\d+),(\d+)\.(\d+)\s+(\d+)\s+(\d+)$/.exec(line)
    if (!match) throw new Error(`invalid coverage profile line: ${line}`)
    const file = normalizeRepoPath(match[1])
    const statements = Number(match[6])
    const count = Number(match[7])
    if (!Number.isSafeInteger(statements) || !Number.isSafeInteger(count)) {
      throw new Error(`invalid coverage counts: ${line}`)
    }
    if (!files[file]) {
      files[file] = { statements: 0, coveredStatements: 0, blocks: 0 }
    }
    files[file].statements += statements
    files[file].blocks += 1
    totalStatements += statements
    blocks += 1
    if (count > 0) {
      files[file].coveredStatements += statements
      coveredStatements += statements
    }
  }

  const percent =
    totalStatements > 0
      ? Number(((coveredStatements / totalStatements) * 100).toFixed(2))
      : 0
  return {
    mode,
    totalStatements,
    coveredStatements,
    blocks,
    percent,
    files,
  }
}

export function summarizeCoverageAreas(profile) {
  const areas = COVERAGE_AREAS.map((area) => ({
    id: area.id,
    label: area.label,
    statements: 0,
    coveredStatements: 0,
    files: 0,
  }))
  const byId = new Map(areas.map((area) => [area.id, area]))
  const areaPatterns = COVERAGE_AREAS.map((area) => ({
    id: area.id,
    prefixes: area.prefixes,
  }))

  for (const [file, stats] of Object.entries(profile.files ?? {})) {
    const path = normalizeRepoPath(file)
    const match = areaPatterns.find((area) =>
      area.prefixes.some((prefix) => path.startsWith(prefix)),
    )
    if (!match) continue
    const area = byId.get(match.id)
    area.statements += stats.statements
    area.coveredStatements += stats.coveredStatements
    area.files += 1
  }

  return areas.map((area) => ({
    ...area,
    percent:
      area.statements > 0
        ? Number(((area.coveredStatements / area.statements) * 100).toFixed(2))
        : null,
    advisory: true,
  }))
}

function parseJsonLine(line) {
  const trimmed = line.trim()
  if (!trimmed.startsWith('{')) return null
  try {
    return JSON.parse(trimmed)
  } catch {
    return null
  }
}

// parseGoTestResults 解析 go test -json 输出（字符串或行数组）。
export function parseGoTestResults(input) {
  const lines = Array.isArray(input)
    ? input.map((line) => String(line))
    : String(input ?? '').split(/\r?\n/)
  const tests = new Map()
  const packages = new Map()
  let unparsedLines = 0

  const ensurePackage = (pkg) => {
    const name = normalizePackageName(pkg)
    if (!packages.has(name)) {
      packages.set(name, {
        package: name,
        status: '',
        passed: 0,
        failed: 0,
        skipped: 0,
      })
    }
    return packages.get(name)
  }
  const ensureTest = (pkg, test) => {
    const name = normalizePackageName(pkg)
    const key = `${name}\0${test}`
    if (!tests.has(key)) {
      tests.set(key, {
        package: name,
        test,
        status: '',
        output: '',
      })
    }
    return tests.get(key)
  }

  for (const line of lines) {
    if (!line.trim()) continue
    const event = parseJsonLine(line)
    if (!event) {
      if (line.trim().startsWith('{')) unparsedLines += 1
      continue
    }
    const action = String(event.Action ?? '')
    if (!action) continue
    const pkg = event.Package ? normalizePackageName(event.Package) : ''
    const testName = event.Test ? String(event.Test) : ''

    if (action === 'output') {
      if (pkg && testName) {
        ensureTest(pkg, testName).output += String(event.Output ?? '')
      } else if (pkg) {
        ensurePackage(pkg)
      }
      continue
    }

    if (action === 'build-output' || action === 'build-fail') {
      // 构建错误由 go test 退出码处理，这里仅保留解析完整性。
      continue
    }

    if (!pkg) continue
    const pkgStat = ensurePackage(pkg)
    if (testName) {
      if (action === 'run') {
        ensureTest(pkg, testName)
      } else if (action === 'pass' || action === 'fail' || action === 'skip') {
        const entry = ensureTest(pkg, testName)
        if (!entry.status) {
          entry.status = action
          pkgStat[action === 'pass' ? 'passed' : action === 'fail' ? 'failed' : 'skipped'] += 1
        }
      }
      continue
    }
    if (action === 'pass' || action === 'fail' || action === 'skip') {
      pkgStat.status = action
    }
  }

  const testList = [...tests.values()].map((entry) => ({
    ...entry,
    skipReason: entry.status === 'skip' ? extractSkipReason(entry.output) : '',
  }))
  const counts = testList.reduce(
    (acc, entry) => {
      if (entry.status === 'pass') acc.passed += 1
      else if (entry.status === 'fail') acc.failed += 1
      else if (entry.status === 'skip') acc.skipped += 1
      if (entry.status) acc.total += 1
      return acc
    },
    { total: 0, passed: 0, failed: 0, skipped: 0 },
  )
  return {
    tests: testList,
    packages: Object.fromEntries([...packages.values()].map((pkg) => [pkg.package, pkg])),
    summary: counts,
    failedTests: testList.filter((entry) => entry.status === 'fail'),
    skippedTests: testList.filter((entry) => entry.status === 'skip'),
    unparsedLines,
  }
}

function extractSkipReason(output) {
  const lines = String(output ?? '')
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter(Boolean)
    .filter((line) => !/^=== (RUN|PAUSE|CONT)/.test(line))
    .filter((line) => !/^--- (PASS|FAIL|SKIP):/.test(line))
    .filter((line) => !/^PASS$/.test(line))
  return lines.length > 0 ? lines[lines.length - 1].replace(/^[^:]+:\d+:\s*/, '') : ''
}

export function isServiceSkippedTest(skippedTest) {
  const pkg = normalizePackageName(skippedTest?.package ?? '')
  const output = String(skippedTest?.output ?? '')
  const reason = String(skippedTest?.skipReason ?? '')
  const text = `${output}\n${reason}`
  if (SERVICE_SKIP_PATTERNS.some((pattern) => pattern.test(text))) return true
  if (!SERVICE_TEST_PACKAGES.includes(pkg)) return false
  if (NON_SERVICE_SKIP_PATTERNS.some((pattern) => pattern.test(text))) return false
  return true
}

export function findSkippedServiceTests(parsedResults) {
  return (parsedResults?.skippedTests ?? []).filter(isServiceSkippedTest)
}

export function validateQualityEvidence({
  profileText = null,
  resultsText = null,
  requireServices = false,
} = {}) {
  const errors = []
  let coverage = null
  let parsedResults = null
  let serviceSkips = []

  if (profileText !== null && profileText !== undefined) {
    try {
      const profile = parseCoverageProfile(profileText)
      if (profile.totalStatements <= 0) {
        errors.push('coverage profile contains no executable statements')
      }
      if (profile.mode && !['atomic', 'set', 'count'].includes(profile.mode)) {
        errors.push(`coverage profile has unsupported mode "${profile.mode}"`)
      }
      coverage = {
        mode: profile.mode,
        totalStatements: profile.totalStatements,
        coveredStatements: profile.coveredStatements,
        percent: profile.percent,
        areas: summarizeCoverageAreas(profile),
        policy: {
          globalMinimumThreshold: null,
          overallTrend: 'advisory',
          changedCode: 'codecov patch status / review evidence',
          criticalBehavior: 'manual PR/Issue evidence for high-risk modules',
        },
      }
    } catch (error) {
      errors.push(error.message)
    }
  }

  if (resultsText !== null && resultsText !== undefined) {
    parsedResults = parseGoTestResults(resultsText)
    if (parsedResults.summary.failed > 0) {
      errors.push(`test results contain ${parsedResults.summary.failed} failed test(s)`)
    }
    if (parsedResults.summary.total === 0) {
      errors.push('test results contain no executed tests')
    }
    if (parsedResults.unparsedLines > 0) {
      errors.push(`test results contain ${parsedResults.unparsedLines} unparsed JSON line(s)`)
    }
    serviceSkips = findSkippedServiceTests(parsedResults)
    if (requireServices && serviceSkips.length > 0) {
      const details = serviceSkips
        .map(
          (entry) =>
            `${entry.package} ${entry.test}` +
            (entry.skipReason ? ` (${entry.skipReason})` : ''),
        )
        .join('; ')
      errors.push(
        `Redis/etcd service tests were skipped while services are required: ${details}`,
      )
    }
    if (requireServices && parsedResults.summary.passed === 0) {
      errors.push('no passing tests were recorded while services are required')
    }
  }

  if (
    (profileText === null || profileText === undefined) &&
    (resultsText === null || resultsText === undefined)
  ) {
    errors.push('no coverage profile or test results were provided')
  }

  return {
    ok: errors.length === 0,
    errors,
    coverage,
    tests: parsedResults
      ? {
          summary: parsedResults.summary,
          skippedTests: parsedResults.skippedTests.map((entry) => ({
            package: entry.package,
            test: entry.test,
            reason: entry.skipReason,
          })),
          serviceSkippedTests: serviceSkips.map((entry) => ({
            package: entry.package,
            test: entry.test,
            reason: entry.skipReason,
          })),
          packages: parsedResults.packages,
        }
      : null,
    serviceRequirements: {
      required: Boolean(requireServices),
      skippedServiceTests: serviceSkips.length,
    },
  }
}

export function parseBenchmarkOutput(text) {
  const benchmarks = []
  const warnings = []
  let currentPackage = null
  let currentCPU = null
  let currentGoos = null
  let currentGoarch = null
  const packages = new Set()
  const cpus = new Set()
  for (const rawLine of String(text ?? '').split(/\r?\n/)) {
    const line = rawLine.trim()
    if (!line) continue
    if (line.startsWith('goos:')) {
      currentGoos = line.slice('goos:'.length).trim()
      continue
    }
    if (line.startsWith('goarch:')) {
      currentGoarch = line.slice('goarch:'.length).trim()
      continue
    }
    if (line.startsWith('pkg:')) {
      currentPackage = line.slice('pkg:'.length).trim()
      if (currentPackage) packages.add(currentPackage)
      continue
    }
    if (line.startsWith('cpu:')) {
      const model = line.slice('cpu:'.length).trim()
      if (model) {
        currentCPU = model
        cpus.add(model)
      }
      continue
    }
    if (!line.startsWith('Benchmark')) continue
    const fields = line.split(/\s+/)
    const rawName = fields[0]
    if (!/^Benchmark/.test(rawName)) continue
    if (fields.length < 3) {
      warnings.push(`malformed benchmark line: ${line}`)
      continue
    }
    const match = /^(Benchmark.*?)-(\d+)$/.exec(rawName)
    const entry = {
      name: match ? match[1] : rawName,
      fullName: rawName,
      suffix: match ? Number(match[2]) : null,
      package: currentPackage,
      cpu: currentCPU,
      goos: currentGoos,
      goarch: currentGoarch,
      iterations: null,
      nsPerOp: null,
      bytesPerOp: null,
      allocsPerOp: null,
      mbPerSec: null,
      extras: {},
    }
    let index = 1
    if (/^\d+$/.test(fields[index] ?? '')) {
      entry.iterations = Number(fields[index])
      index += 1
    }
    const startIndex = index
    for (let index = startIndex; index < fields.length - 1; index++) {
      const value = Number(fields[index])
      const unit = fields[index + 1]
      if (!Number.isFinite(value)) continue
      if (!/^[A-Za-z][A-Za-z0-9/_-]*$/.test(unit)) continue
      if (unit === 'ns/op') entry.nsPerOp = value
      else if (unit === 'B/op') entry.bytesPerOp = value
      else if (unit === 'allocs/op') entry.allocsPerOp = value
      else if (unit === 'MB/s') entry.mbPerSec = value
      else entry.extras[unit] = value
    }
    if (entry.iterations === null || (entry.nsPerOp === null && entry.mbPerSec === null)) {
      warnings.push(`benchmark line missing required metrics: ${line}`)
      continue
    }
    benchmarks.push(entry)
  }
  return {
    count: benchmarks.length,
    benchmarks,
    metadata: {
      goos: currentGoos,
      goarch: currentGoarch,
      cpus: [...cpus].sort(),
      packages: [...packages].sort(),
    },
    warnings,
  }
}

export function discoverFuzzTargets(testFiles) {
  const targets = []
  for (const file of testFiles ?? []) {
    const path = normalizeRepoPath(file.path)
    const content = String(file.content ?? '')
    const pattern = /^func\s+(Fuzz\w+)\s*\([^)]*\*\s*testing\.F\s*\)/gm
    for (const match of content.matchAll(pattern)) {
      const directory = path.includes('/') ? path.slice(0, path.lastIndexOf('/')) : '.'
      targets.push({
        name: match[1],
        file: path,
        packagePath: directory === '.' ? '.' : `./${directory}`,
      })
    }
  }
  return targets.sort((a, b) => a.name.localeCompare(b.name))
}
