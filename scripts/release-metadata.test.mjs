// release metadata 门禁回归测试（#780）：node --test scripts/release-metadata.test.mjs
import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join, resolve } from 'node:path'
import test from 'node:test'
import { fileURLToPath } from 'node:url'

import { validateReleaseMetadata } from './release-metadata-lib.mjs'

const repoRoot = resolve(dirname(fileURLToPath(import.meta.url)), '..')
const scriptPath = resolve(repoRoot, 'scripts/check-release-metadata.mjs')

const baseFixture = {
  'version.json': `${JSON.stringify({ framework: '2.0.0', distribution: '2.0.0' }, null, 2)}\n`,
  'CHANGELOG.md': [
    '# Changelog',
    '',
    '## Unreleased（remilia v2.0.0 / framework v2.0.0）',
    '',
    '- fixture entry',
    '',
  ].join('\n'),
  'plugin/scaffold/scaffold.go': [
    'package scaffold',
    '',
    'const SDKModuleVersion = "v2.0.0"',
    '',
  ].join('\n'),
  'docs/04-operations/RELEASE_RUNBOOK.md': [
    '| Distribution | `remilia-v2.x.y` | `release-distribution.yml` | `remilia`、`remilia-dlq`、`remilia-import`、`remilia-replay` archive checksums GHCR attestation | 更新 stable |',
    '',
    'nightly = remilia-<latest-stable-framework-tag>-nightly.<UTC YYYYMMDD>',
    '',
  ].join('\n'),
  '.goreleaser.yaml': [
    'builds:',
    '  - id: remilia',
    '    main: ./cmd/remilia',
    '    binary: remilia',
    '    ldflags:',
    '      - -X main.frameworkVersion={{ .Env.FRAMEWORK_VERSION }} -X main.distributionVersion={{ .Env.DISTRIBUTION_VERSION }}',
    '  - id: remilia-dlq',
    '    main: ./cmd/remilia-dlq',
    '    binary: remilia-dlq',
    '  - id: remilia-import',
    '    main: ./cmd/remilia-import',
    '    binary: remilia-import',
    '  - id: remilia-replay',
    '    main: ./cmd/remilia-replay',
    '    binary: remilia-replay',
    'archives:',
    '  - id: remilia',
    '  - id: remilia-dlq',
    '  - id: remilia-import',
    '  - id: remilia-replay',
    'checksum:',
    '  name_template: "checksums.txt"',
    'dockers_v2:',
    '  - id: remilia',
    '    images:',
    '      - "ghcr.io/komeidisanxian/remilia"',
    'release:',
    '  disable: true',
    '',
  ].join('\n'),
}

function makeFixture(overrides = {}) {
  const root = mkdtempSync(join(tmpdir(), 'remilia-release-metadata-'))
  const files = { ...baseFixture, ...overrides }
  for (const [rel, content] of Object.entries(files)) {
    if (content === null) continue
    const path = join(root, rel)
    mkdirSync(dirname(path), { recursive: true })
    writeFileSync(path, content)
  }
  return root
}

function expectErrors(overrides, patterns) {
  const root = makeFixture(overrides)
  try {
    const result = validateReleaseMetadata(root)
    assert.equal(result.ok, false, `expected metadata errors for ${Object.keys(overrides).join(',')}`)
    for (const pattern of patterns) {
      assert.ok(
        result.errors.some((error) => error.includes(pattern)),
        `expected error containing ${JSON.stringify(pattern)}, got ${JSON.stringify(result.errors)}`,
      )
    }
    return result
  } finally {
    rmSync(root, { recursive: true, force: true })
  }
}

test('current repository metadata passes library and CLI checks without git tags', () => {
  const result = validateReleaseMetadata(repoRoot)
  assert.equal(result.ok, true, `current repo metadata errors: ${JSON.stringify(result.errors)}`)
  assert.equal(result.framework, '2.0.0')
  assert.equal(result.distribution, '2.0.0')
  assert.deepEqual(result.artifacts, [
    'remilia',
    'remilia-dlq',
    'remilia-import',
    'remilia-replay',
  ])
  const output = execFileSync(process.execPath, [scriptPath], {
    cwd: repoRoot,
    encoding: 'utf8',
  })
  assert.match(output, /release metadata ok: framework=2\.0\.0 distribution=2\.0\.0/)
})

test('fixture passes and CLI supports --root with summary', () => {
  const root = makeFixture()
  try {
    const result = validateReleaseMetadata(root)
    assert.equal(result.ok, true, JSON.stringify(result.errors))
    const output = execFileSync(process.execPath, [scriptPath, '--root', root], {
      encoding: 'utf8',
    })
    assert.match(output, /release metadata ok:/)
  } finally {
    rmSync(root, { recursive: true, force: true })
  }
})

test('rejects invalid version formats and distribution/framework mismatch', () => {
  expectErrors(
    { 'version.json': JSON.stringify({ framework: '2.0.0', distribution: 'v2.0.0' }) },
    ['version.json: distribution must be 2.x.y'],
  )
  expectErrors(
    { 'version.json': JSON.stringify({ framework: '2.0.0', distribution: '2.1.0' }) },
    ['distribution major.minor 2.1 must match framework 2.0'],
  )
  expectErrors(
    { 'version.json': JSON.stringify({ framework: 'v2.0.0', distribution: '2.0.0' }) },
    ['version.json: framework must be 2.x.y'],
  )
})

test('rejects missing or empty CHANGELOG release sections for both tags', () => {
  expectErrors(
    { 'CHANGELOG.md': '# Changelog\n\n## remilia v9.9.9 / framework v9.9.9\n\n- wrong\n' },
    ['CHANGELOG.md: v2.0.0:', 'CHANGELOG.md: remilia-v2.0.0:'],
  )
  expectErrors(
    {
      'CHANGELOG.md':
        '# Changelog\n\n## remilia v2.0.0 / framework v2.0.0\n\n## remilia v2.0.1 / framework v2.0.0\n\n- later\n',
    },
    ['CHANGELOG.md: v2.0.0', 'CHANGELOG.md: remilia-v2.0.0', '空的'],
  )
})

test('rejects GoReleaser missing build/archive artifact or wrong main/binary', () => {
  expectErrors(
    { '.goreleaser.yaml': baseFixture['.goreleaser.yaml'].replace(
      /  - id: remilia-replay\n    main: \.\/cmd\/remilia-replay\n    binary: remilia-replay\n/,
      '',
    ) },
    ['builds missing id remilia-replay'],
  )
  expectErrors(
    { '.goreleaser.yaml': baseFixture['.goreleaser.yaml'].replace(
      '  - id: remilia-import\n  - id: remilia-replay\nchecksum:',
      '  - id: remilia-import\nchecksum:',
    ) },
    ['archives missing id remilia-replay'],
  )
  expectErrors(
    { '.goreleaser.yaml': baseFixture['.goreleaser.yaml'].replace(
      'main: ./cmd/remilia-import',
      'main: ./cmd/other',
    ) },
    ['builds remilia-import must use main ./cmd/remilia-import'],
  )
})

test('rejects GoReleaser image/checksum/release.disable/ldflags drift', () => {
  expectErrors(
    { '.goreleaser.yaml': baseFixture['.goreleaser.yaml'].replace(
      'ghcr.io/komeidisanxian/remilia',
      'ghcr.io/example/remilia',
    ) },
    ['dockers_v2 must publish ghcr.io/komeidisanxian/remilia'],
  )
  expectErrors(
    { '.goreleaser.yaml': baseFixture['.goreleaser.yaml'].replace('checksums.txt', 'sums.txt') },
    ['checksum name_template must be checksums.txt'],
  )
  expectErrors(
    {
      '.goreleaser.yaml': baseFixture['.goreleaser.yaml'].replace(
        '  disable: true',
        '  disable: false',
      ),
    },
    ['release.disable must be true'],
  )
  expectErrors(
    { '.goreleaser.yaml': baseFixture['.goreleaser.yaml'].replaceAll('.Env.FRAMEWORK_VERSION', '.Env.OLD') },
    ['.Env.FRAMEWORK_VERSION'],
  )
  expectErrors(
    { '.goreleaser.yaml': baseFixture['.goreleaser.yaml'].replace('-X main.frameworkVersion', '-X main.other') },
    ['-X main.frameworkVersion'],
  )
})

test('rejects scaffold SDK version drift and missing constant', () => {
  expectErrors(
    { 'plugin/scaffold/scaffold.go': 'package scaffold\n\nconst SDKModuleVersion = "v2.0.1"\n' },
    ['SDKModuleVersion v2.0.1 must equal version.json framework v2.0.0'],
  )
  expectErrors(
    { 'plugin/scaffold/scaffold.go': 'package scaffold\n' },
    ['SDKModuleVersion constant not found'],
  )
})

test('rejects runbook missing artifacts or double-v nightly formula', () => {
  expectErrors(
    {
      'docs/04-operations/RELEASE_RUNBOOK.md': baseFixture[
        'docs/04-operations/RELEASE_RUNBOOK.md'
      ].replace('`remilia-replay`', ''),
    },
    ['runbook Distribution row missing artifact remilia-replay'],
  )
  expectErrors(
    {
      'docs/04-operations/RELEASE_RUNBOOK.md':
        '| Distribution | `remilia` `remilia-dlq` `remilia-import` `remilia-replay` | x |\n' +
        'nightly = remilia-v<latest-stable-framework-tag>-nightly.<UTC YYYYMMDD>\n',
    },
    ['nightly formula must use', 'double-v'],
  )
})

test('aggregates multiple metadata errors and CLI exits non-zero', () => {
  const root = makeFixture({
    'version.json': JSON.stringify({ framework: '2.0.0', distribution: '2.1.0' }),
    'plugin/scaffold/scaffold.go': 'package scaffold\n\nconst SDKModuleVersion = "v2.0.2"\n',
    '.goreleaser.yaml': baseFixture['.goreleaser.yaml'].replace(
      'ghcr.io/komeidisanxian/remilia',
      'ghcr.io/example/remilia',
    ),
  })
  try {
    const result = validateReleaseMetadata(root)
    assert.equal(result.ok, false)
    assert.ok(result.errors.length >= 3, `expected >=3 errors, got ${JSON.stringify(result.errors)}`)
    assert.ok(result.errors.some((error) => error.includes('major.minor')))
    assert.ok(result.errors.some((error) => error.includes('SDKModuleVersion')))
    assert.ok(result.errors.some((error) => error.includes('ghcr.io/komeidisanxian/remilia')))
    assert.throws(
      () =>
        execFileSync(process.execPath, [scriptPath, '--root', root], {
          encoding: 'utf8',
          stdio: ['ignore', 'pipe', 'pipe'],
        }),
      (error) => error.status === 1 && /release metadata check failed/.test(String(error.stderr)),
    )
  } finally {
    rmSync(root, { recursive: true, force: true })
  }
})
