---
name: Bug Report
about: Report a defect with impact, scope, acceptance criteria and a verification plan
title: ""
labels: bug
assignees: ""
---

## Problem

<!-- Describe the observed problem and the conditions that trigger it. -->

## Impact

<!-- State affected modules/features/users and whether this affects data integrity,
message delivery, security/permissions or existing compatibility. Write "None" where not applicable. -->

- Affected modules:
- Affected functionality/users:
- Data integrity:
- Message delivery:
- Security/permissions:
- Compatibility:

## Reproduction

<!-- Provide conditions and steps. If the problem is not deterministic, describe what was
observed and how often it occurs. Include concurrency, restart, HA or load conditions when relevant. -->

## Expected Behavior

<!-- Describe the observable correct behavior. Do not only write "should work normally". -->

## Scope

- In scope:
- Out of scope:
- Dependencies:

## Acceptance Criteria

<!-- Write observable, verifiable, bounded and traceable criteria for this specific issue.
Do not paste a generic checklist. Examples:
- [ ] Concurrent Append for the same receipt produces a single valid record.
- [ ] A process crash recovers unfinished records according to the documented semantics.
- [ ] A regression test reproduces the original failure.
Mark inapplicable items explicitly instead of omitting them silently. -->

- [ ]

## Verification Plan

<!-- Required (see docs/v2/testing.md):
1. Test categories and coverage scope: mark applicable test categories (unit, component contract,
   integration, system and fault, performance and long-term stability); write "N/A — <reason>"
   for inapplicable categories.
2. Behavior matrix: mark applicable behaviors; write "N/A — <reason>" for inapplicable ones.
3. Test contract for each scenario: object, input, expected behavior, invariant, and which wrong
   implementation the test must catch.
4. Concrete tests/scenarios and commands. -->

### Test Categories and Coverage Scope

- Unit tests (functions, components, state transitions, boundaries):
- Component contract tests (backend parity, adapter conformance, plugin lifecycle, outbox semantics):
- Integration tests (multi-component flows):
- System and fault tests (crash, disconnect, partition, lease expiry, reload failure, multi-instance race):
- Performance and long-term stability tests (throughput, latency, memory, goroutine leaks, backlog recovery):

### Behavior Matrix

- Normal:
- Error:
- Edge:
- Concurrency:
- Cancellation:
- Recovery:
- Idempotency:

### Concrete Verification

- Unit tests:
- Contract tests:
- Integration tests:
- Race tests:
- Restart / recovery tests:
- Chaos / fault injection:
- Coverage / service-test skip note (report skipped Redis/etcd tests honestly):
- Manual verification:

## Additional Context

<!-- Logs, stack traces, performance data, related issues, design docs, environment
(Go version, OS, framework/distribution version). -->
