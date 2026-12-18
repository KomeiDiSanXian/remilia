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
1. Test layers and coverage scope: mark applicable L1-L5; write "N/A — <reason>" for inapplicable layers.
2. Behavior matrix: mark applicable behaviors; write "N/A — <reason>" for inapplicable ones.
3. Test contract for each scenario: object, input, expected behavior, invariant, and which wrong
   implementation the test must catch.
4. Concrete tests/scenarios and commands. -->

### Test Layers and Coverage Scope

- L1 Unit:
- L2 Contract:
- L3 Integration:
- L4 System / fault / recovery:
- L5 Performance / stability:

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
- Manual verification:

## Additional Context

<!-- Logs, stack traces, performance data, related issues, design docs, environment
(Go version, OS, framework/distribution version). -->
