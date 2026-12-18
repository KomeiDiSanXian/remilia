// release-lib 的单元测试：node --test scripts/release-lib.test.mjs
import assert from 'node:assert/strict'
import test from 'node:test'

import {
  classifyTag,
  compareVersions,
  nightlyVersion,
  resolveFrameworkTag,
  selectLatestFrameworkTag,
  selectSection,
} from './release-lib.mjs'

test('classifyTag separates framework, distribution and nightly tags', () => {
  assert.deepEqual(
    pick(classifyTag('v2.0.0')),
    {
      kind: 'framework',
      version: '2.0.0',
      prerelease: '',
      stable: true,
      channel: 'stable',
    },
  )
  assert.deepEqual(
    pick(classifyTag('v2.3.0-rc.1')),
    {
      kind: 'framework',
      version: '2.3.0',
      prerelease: 'rc.1',
      stable: false,
      channel: 'rc',
    },
  )
  assert.deepEqual(
    pick(classifyTag('remilia-v2.0.1')),
    {
      kind: 'distribution',
      version: '2.0.1',
      prerelease: '',
      stable: true,
      channel: 'stable',
    },
  )
  assert.deepEqual(
    pick(classifyTag('remilia-v2.3.0-beta.2')),
    {
      kind: 'distribution',
      version: '2.3.0',
      prerelease: 'beta.2',
      stable: false,
      channel: 'beta',
    },
  )
  assert.deepEqual(
    pick(classifyTag('remilia-v2.4.0-nightly.20261213')),
    {
      kind: 'nightly',
      version: '2.4.0',
      prerelease: 'nightly.20261213',
      stable: false,
      channel: 'nightly',
    },
  )
})

test('classifyTag rejects v1 and malformed tags', () => {
  assert.equal(classifyTag('v1.83.1').kind, 'legacy-v1')
  assert.equal(classifyTag('remilia-v1.83.1').kind, 'invalid')
  assert.equal(classifyTag('v2.0').kind, 'invalid')
  assert.equal(classifyTag('v2.0.0-rc1').kind, 'invalid')
  assert.equal(classifyTag('remilia-v2.0.0-rc1').kind, 'invalid')
  assert.equal(classifyTag('v3.0.0').kind, 'invalid')
})

test('compareVersions orders stable after prerelease', () => {
  assert.ok(compareVersions('2.0.0', '2.0.0-rc.1') > 0)
  assert.ok(compareVersions('2.0.0-rc.2', '2.0.0-rc.1') > 0)
  assert.ok(compareVersions('2.0.1', '2.0.0') > 0)
  assert.equal(compareVersions('2.0.0', '2.0.0'), 0)
})

test('selectLatestFrameworkTag ignores v1/distribution tags', () => {
  const tags = ['v1.83.1', 'v2.0.0', 'v2.1.0-rc.1', 'remilia-v2.2.0']
  assert.equal(selectLatestFrameworkTag(tags).tag, 'v2.1.0-rc.1')
  assert.equal(selectLatestFrameworkTag(tags, { stableOnly: true }).tag, 'v2.0.0')
  assert.equal(selectLatestFrameworkTag(tags, { majorMinor: '2.1' }).tag, 'v2.1.0-rc.1')
})

test('resolveFrameworkTag prefers exact tag, then same minor stable', () => {
  assert.deepEqual(resolveFrameworkTag(['v1.83.1', 'v2.0.0', 'v2.0.1'], '2.0.1'), {
    frameworkTag: 'v2.0.1',
    frameworkVersion: 'v2.0.1',
    exact: true,
    stable: true,
  })
  assert.deepEqual(resolveFrameworkTag(['v2.0.0', 'v2.0.1-rc.1'], '2.0.1'), {
    frameworkTag: 'v2.0.0',
    frameworkVersion: 'v2.0.0',
    exact: false,
    stable: true,
  })
  assert.deepEqual(resolveFrameworkTag(['v2.1.0-rc.1'], '2.1.0-rc.1'), {
    frameworkTag: 'v2.1.0-rc.1',
    frameworkVersion: 'v2.1.0-rc.1',
    exact: true,
    stable: false,
  })
})

test('resolveFrameworkTag fails on missing minor and stale v1 only', () => {
  assert.throws(
    () => resolveFrameworkTag(['v2.0.0'], '2.1.0'),
    /framework tag v2\.1\.0.*is missing/,
  )
  assert.throws(
    () => resolveFrameworkTag(['v1.83.1'], '2.0.0'),
    /framework tag v2\.0\.0.*is missing/,
  )
  assert.equal(resolveFrameworkTag(['v1.83.1'], '2.0.0-rc.1', { allowMissing: true }), null)
})

test('nightlyVersion is explicit and never v1', () => {
  assert.deepEqual(nightlyVersion('v2.0.0', '20261213'), {
    tag: 'remilia-v2.0.0-nightly.20261213',
    version: '2.0.0-nightly.20261213',
    frameworkTag: 'v2.0.0',
    frameworkVersion: 'v2.0.0',
    date: '20261213',
  })
  assert.equal(nightlyVersion('2.3.0', '20260101').tag, 'remilia-v2.3.0-nightly.20260101')
  assert.throws(() => nightlyVersion('v1.83.1', '20261213'), /stable framework/)
  assert.throws(() => nightlyVersion('v2.0.0-rc.1', '20261213'), /stable framework/)
  assert.throws(() => nightlyVersion('v2.0.0', '2026-12-13'), /YYYYMMDD/)
})

const changelog = `# Changelog

## Unreleased（remilia v2.0.1 / framework v2.0.0）

### 新增

- pending release body

## remilia v2.0.0 / framework v2.0.0 (2026-12-01)

- previous release body

## V1.83.1 (2026-11-19)

- v1 body
`

test('selectSection picks distribution section from combined heading', () => {
  const notes = selectSection(changelog, 'remilia-v2.0.1')
  assert.equal(notes.body, '### 新增\n\n- pending release body')
  assert.equal(notes.previousTag, 'remilia-v2.0.0')
  assert.match(notes.notes, /compare\/remilia-v2\.0\.0\.\.\.remilia-v2\.0\.1/)
})

test('selectSection picks framework section from combined heading', () => {
  const notes = selectSection(changelog, 'v2.0.0')
  assert.equal(notes.body, '- previous release body')
  assert.equal(notes.previousTag, '')
})

// #355：framework release notes 必须选择版本完全匹配的原始段落，
// 不能被文件顺序在前的后续 distribution patch 段落抢走。
test('selectSection prefers exact framework/distribution match over backfilled patch', () => {
  const markdown = `# Changelog

## remilia v2.0.2 / framework v2.0.0 (2026-12-10)

- backfilled patch body

## remilia v2.0.0 / framework v2.0.0 (2026-12-01)

- original framework body
`
  assert.equal(selectSection(markdown, 'v2.0.0').body, '- original framework body')
  assert.equal(selectSection(markdown, 'remilia-v2.0.2').body, '- backfilled patch body')
})

test('selectSection falls back to a matching framework token when no exact section exists', () => {
  const markdown = `# Changelog

## remilia v2.0.2 / framework v2.0.0 (2026-12-10)

- backfilled patch body
`
  assert.equal(selectSection(markdown, 'v2.0.0').body, '- backfilled patch body')
})

test('selectSection does not match another version prefix', () => {
  assert.throws(() => selectSection(changelog, 'remilia-v2.0.10'), /no section/)
  assert.throws(() => selectSection(changelog, 'remilia-v2.0.0-rc.1'), /no section/)
})

test('selectSection fails on a missing stable section', () => {
  assert.throws(() => selectSection(changelog, 'remilia-v2.9.0'), /no section/)
  assert.throws(() => selectSection(changelog, 'v2.9.0'), /no section/)
})

test('selectSection rejects nightly and v1 tags', () => {
  assert.throws(() => selectSection(changelog, 'remilia-v2.0.0-nightly.20261213'), /nightly/)
  assert.throws(() => selectSection(changelog, 'v1.83.1'), /v1 tag/)
})

function pick(info) {
  return {
    kind: info.kind,
    version: info.version,
    prerelease: info.prerelease,
    stable: info.stable,
    channel: info.channel,
  }
}
