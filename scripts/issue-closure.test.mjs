// Issue 关闭守卫的单元测试：node --test scripts/issue-closure.test.mjs
import assert from 'node:assert/strict'
import test from 'node:test'

import {
  isBugIssue,
  issueClosureExemption,
  validateIssueClosure,
} from './issue-closure-lib.mjs'

const VALID_BODY = `## Scope

- In scope: fix the spool race
- Out of scope: unrelated refactors
- Dependencies: none

## Acceptance Criteria

- [x] Concurrent append produces one record
- [x] Native test reproduces the anomaly

## Verification Plan

- Run \`go test ./spool -run TestSpoolAppendCAS\`
`

const VALID_TEST_FILES = [
  {
    path: 'spool/append_test.go',
    content: `// Regression test for #123\nfunc TestSpoolAppendCAS(t *testing.T) {}\n`,
  },
]

function validate(overrides = {}) {
  return validateIssueClosure({
    number: 123,
    body: VALID_BODY,
    labels: ['bug'],
    stateReason: 'completed',
    testFiles: VALID_TEST_FILES,
    ...overrides,
  })
}

test('accepts a closed bug with contract, checked criteria and linked issue reference', () => {
  const result = validate()
  assert.equal(result.ok, true)
  assert.equal(result.linkedByRef, true)
})

test('accepts a named regression test from the issue body', () => {
  const result = validate({
    body: `${VALID_BODY}\nRegression test: TestConcurrentAppend.\n`,
    testFiles: [{ path: 'spool/append_test.go', content: 'func TestConcurrentAppend(t *testing.T) {}' }],
  })
  assert.equal(result.ok, true)
  assert.equal(result.linkedByName, true)
})

test('accepts an explicit exception reason in the issue body', () => {
  const result = validate({
    body: `${VALID_BODY}\nException: platform scheduler cannot be reproduced deterministically in CI.\n`,
    testFiles: [{ path: 'spool/append_test.go', content: 'func TestOther(t *testing.T) {}' }],
  })
  assert.equal(result.ok, true)
})

test('requires unchecked acceptance criteria to be verified before closure', () => {
  const result = validate({
    body: VALID_BODY.replace('- [x] Native test reproduces the anomaly', '- [ ] Native test reproduces the anomaly'),
  })
  assert.equal(result.ok, false)
  assert.ok(result.errors.some((error) => error.includes('unchecked acceptance criteria')))
})

test('rejects a closed bug without a linked regression test or explicit exception', () => {
  const result = validate({
    testFiles: [{ path: 'spool/append_test.go', content: 'func TestOther(t *testing.T) {} // #1234' }],
  })
  assert.equal(result.ok, false)
  assert.ok(result.errors.some((error) => error.includes('No linked regression test')))
})

test('rejects a closed bug missing Scope or Verification Plan', () => {
  const missingScope = validate({ body: VALID_BODY.replace('## Scope', '## Context') })
  assert.equal(missingScope.ok, false)
  assert.ok(missingScope.errors.some((error) => error.includes('## Scope')))

  const missingPlan = validate({
    body: VALID_BODY.replace('## Verification Plan', '## Notes'),
  })
  assert.equal(missingPlan.ok, false)
  assert.ok(missingPlan.errors.some((error) => error.includes('## Verification Plan')))
})

test('exempts non-bug issues and non-completed closures', () => {
  assert.equal(isBugIssue(['bug', 'v2']), true)
  assert.equal(isBugIssue([{ name: 'Bug' }]), true)
  assert.equal(isBugIssue(['enhancement']), false)
  assert.equal(issueClosureExemption({ labels: ['enhancement'] }), 'not a bug issue')
  assert.equal(
    issueClosureExemption({ labels: ['bug'], stateReason: 'not_planned' }),
    'state reason "not_planned"',
  )
  const result = validate({ labels: ['enhancement'], body: '' })
  assert.equal(result.ok, true)
  assert.equal(result.exempt, true)
})
