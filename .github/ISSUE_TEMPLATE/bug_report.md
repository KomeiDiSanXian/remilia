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

<!-- Keep the applicable verification types and name the concrete tests/scenarios.
- Unit tests:
- Integration tests:
- Race tests:
- Restart / recovery tests:
- Chaos / fault injection:
- Manual verification: -->

## Additional Context

<!-- Logs, stack traces, performance data, related issues, design docs, environment
(Go version, OS, framework/distribution version). -->
