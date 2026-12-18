// PR 治理检查的单元测试：node --test scripts/pr-governance.test.mjs
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'

import {
  COMPATIBILITY_FIELDS,
  REQUIRED_SECTIONS,
  exemptionFor,
  hasTestFileChange,
  isBugFix,
  parseSections,
  validatePullRequest,
} from './pr-governance-lib.mjs'

const VALID_BODY = `## Description

Fix the append race in the spool writer.

- [x] Bug fix
- [ ] New feature
- [ ] Breaking change
- [ ] Documentation update
- [ ] Refactoring
- [ ] Performance improvement

## Related Issues

Fixes #123

## Acceptance Criteria Verification

| Criterion | Implementation | Verification | Result |
|---|---|---|---|
| AC-1 | \`spool.Append\` CAS path | \`TestSpoolAppendCAS\` | Pass |
| AC-2 | Windows shutdown path | Manual verification | N/A — platform not supported |

## Regression Tests

Added \`TestSpoolAppendCAS\`, which reproduces the original race.

## Verification Evidence

- [x] \`go test ./...\`
- [x] \`go test -race\`
- [ ] \`go vet ./...\`

Additional evidence: CI run 123

## Compatibility

${COMPATIBILITY_FIELDS.map((field) => `- ${field}: No`).join('\n')}

## Limitations

None

## Documentation

- [x] CHANGELOG

Notes: none
`

const VALID_FILES = ['spool/append.go', 'spool/append_test.go']

function validate(overrides = {}) {
  return validatePullRequest({
    body: VALID_BODY,
    files: VALID_FILES,
    labels: [],
    author: 'developer',
    ...overrides,
  })
}

test('accepts a complete PR body with regression test files', () => {
  const result = validate()
  assert.equal(result.ok, true)
  assert.deepEqual(result.errors, [])
})

test('rejects missing required sections and unlinked issues', () => {
  const result = validate({
    body: `## Description\n\nSummary.\n\n- [x] Bug fix\n`,
  })
  assert.equal(result.ok, false)
  for (const heading of REQUIRED_SECTIONS.slice(1)) {
    assert.ok(
      result.errors.some((error) => error.includes(`## ${heading}`)),
      `expected missing section error for ${heading}`,
    )
  }
})

test('requires a linked issue in Related Issues', () => {
  const body = VALID_BODY.replace('Fixes #123', 'No issue linked')
  const result = validate({ body })
  assert.equal(result.ok, false)
  assert.ok(result.errors.some((error) => error.includes('link at least one issue')))
})

test('requires valid acceptance results and complete rows', () => {
  const cases = [
    {
      replacement: '| AC-1 | impl | test |  |',
      pattern: /incomplete: missing Result/,
    },
    {
      replacement: '| AC-1 | impl | test | Pending |',
      pattern: /not verified/,
    },
    {
      replacement: '| AC-1 | impl | test | Fail |',
      pattern: /marked Fail/,
    },
    {
      replacement: '| AC-1 | impl | test | N/A |',
      pattern: /N\/A requires an explicit reason/,
    },
    {
      replacement: '| AC-1 | impl | test | Done |',
      pattern: /must start with Pass or N\/A/,
    },
  ]
  for (const { replacement, pattern } of cases) {
    const body = VALID_BODY.replace(
      '| AC-1 | `spool.Append` CAS path | `TestSpoolAppendCAS` | Pass |',
      replacement,
    )
    const result = validate({ body })
    assert.equal(result.ok, false, replacement)
    assert.ok(
      result.errors.some((error) => pattern.test(error)),
      `expected ${pattern} for ${replacement}, got ${result.errors.join('; ')}`,
    )
  }
})

test('accepts N/A with an explicit reason', () => {
  const body = VALID_BODY.replace(
    '| AC-2 | Windows shutdown path | Manual verification | N/A — platform not supported |',
    '| AC-2 | Windows shutdown path | Manual verification | N/A - unsupported backend |',
  )
  assert.equal(validate({ body }).ok, true)
})

test('requires a regression test or explicit exception for bug fixes', () => {
  const withoutTest = validate({ files: ['spool/append.go'] })
  assert.equal(withoutTest.ok, false)
  assert.ok(withoutTest.errors.some((error) => error.includes('Exception: <reason>')))

  const withException = validate({
    files: ['spool/append.go'],
    body: VALID_BODY.replace(
      'Added `TestSpoolAppendCAS`, which reproduces the original race.',
      'Exception: the race requires a platform-specific scheduler and is covered by manual verification.',
    ),
  })
  assert.equal(withException.ok, true)

  const placeholderException = validate({
    files: ['spool/append.go'],
    body: VALID_BODY.replace(
      'Added `TestSpoolAppendCAS`, which reproduces the original race.',
      'Exception: <reason>',
    ),
  })
  assert.equal(placeholderException.ok, false)
})

test('bug label triggers regression-test requirement even without the checkbox', () => {
  const body = VALID_BODY.replace('- [x] Bug fix', '- [ ] Bug fix')
  const parsed = parseSections(body)
  assert.equal(isBugFix({ sections: parsed, labels: [] }), false)
  assert.equal(isBugFix({ sections: parsed, labels: ['bug'] }), true)
  const result = validate({ body, labels: ['bug'], files: ['spool/append.go'] })
  assert.equal(result.ok, false)
  assert.ok(result.errors.some((error) => error.includes('Exception: <reason>')))
})

test('requires verification evidence, compatibility and documentation answers', () => {
  const evidence = validate({
    body: VALID_BODY.replace('- [x] `go test ./...`', '- [ ] `go test ./...`')
      .replace('- [x] `go test -race`', '- [ ] `go test -race`')
      .replace('Additional evidence: CI run 123', 'Additional evidence:'),
  })
  assert.equal(evidence.ok, false)
  assert.ok(evidence.errors.some((error) => error.includes('Verification Evidence')))

  const compatibility = validate({
    body: VALID_BODY.replace('- State: No', '- State:'),
  })
  assert.equal(compatibility.ok, false)
  assert.ok(compatibility.errors.some((error) => error.includes('"State" is unanswered')))

  const documentation = validate({
    body: VALID_BODY.replace('- [x] CHANGELOG', '- [ ] CHANGELOG').replace(
      'Notes: none',
      'Notes:',
    ),
  })
  assert.equal(documentation.ok, false)
  assert.ok(documentation.errors.some((error) => error.includes('Documentation')))
})

test('exempts bot PRs and dependency/auto-fix labels', () => {
  assert.equal(exemptionFor({ labels: ['bug'], author: 'dependabot[bot]' }), 'bot author "dependabot[bot]"')
  assert.equal(exemptionFor({ labels: ['auto-fix'] }), 'label "auto-fix"')
  assert.equal(exemptionFor({ labels: ['dependencies'] }), 'label "dependencies"')
  assert.equal(exemptionFor({ labels: ['bug'], author: 'developer' }), '')
  const result = validate({ body: 'empty', labels: ['auto-fix'] })
  assert.equal(result.ok, true)
  assert.equal(result.exempt, true)
})

test('detects test file paths across supported styles', () => {
  assert.equal(hasTestFileChange(['spool/append.go', 'spool/append_test.go']), true)
  assert.equal(hasTestFileChange(['scripts/release-lib.test.mjs']), true)
  assert.equal(hasTestFileChange(['tests/test_handler.py']), true)
  assert.equal(hasTestFileChange(['spool/append.go']), false)
  assert.equal(hasTestFileChange(['docs/test-guide.md']), false)
})

test('parses sections while ignoring comments and fenced headings', () => {
  const sections = parseSections(
    [
      '## Description',
      '<!-- ## Related Issues -->',
      'Summary',
      '```md',
      '## Limitations',
      '```',
      '## Related Issues',
      'Refs #42',
    ].join('\n'),
  )
  assert.equal(sections.get('description').content, 'Summary\n```md\n## Limitations\n```')
  assert.equal(sections.get('related issues').content, 'Refs #42')
  assert.equal(sections.has('limitations'), false)
})

test('repository PR template stays aligned with required headings', () => {
  const template = readFileSync(
    new URL('../.github/PULL_REQUEST_TEMPLATE.md', import.meta.url),
    'utf8',
  )
  const sections = parseSections(template)
  for (const heading of REQUIRED_SECTIONS) {
    assert.ok(sections.has(heading.toLowerCase()), `PR template missing ## ${heading}`)
  }
  const bugTemplate = readFileSync(
    new URL('../.github/ISSUE_TEMPLATE/bug_report.md', import.meta.url),
    'utf8',
  )
  for (const heading of [
    'Problem',
    'Impact',
    'Reproduction',
    'Expected Behavior',
    'Scope',
    'Acceptance Criteria',
    'Verification Plan',
  ]) {
    assert.match(bugTemplate, new RegExp(`^##\\s+${heading}\\s*$`, 'm'))
  }
  const featureTemplate = readFileSync(
    new URL('../.github/ISSUE_TEMPLATE/feature_request.md', import.meta.url),
    'utf8',
  )
  for (const heading of [
    'Problem / Motivation',
    'Proposed Behavior',
    'Scope',
    'Acceptance Criteria',
    'Compatibility',
    'Dependencies',
    'Verification Plan',
  ]) {
    assert.match(featureTemplate, new RegExp(`^##\\s+${heading.replace('/', '\\/')}\\s*$`, 'm'))
  }
})
