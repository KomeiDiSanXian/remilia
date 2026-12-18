## Description

<!-- Summarize the change and design rationale. Check all change types that apply. -->

- [ ] Bug fix
- [ ] New feature
- [ ] Breaking change
- [ ] Documentation update
- [ ] Refactoring
- [ ] Performance improvement

## Related Issues

<!-- Every PR must link at least one open issue that defines Scope, Acceptance Criteria and
Verification Plan. Use "Fixes #N" only when this PR completes all acceptance criteria of that
issue AND those criteria are checked in the issue; otherwise use "Refs #N" and keep the issue open.
Merging a PR does not automatically mean the issue is accepted. -->

## Acceptance Criteria Verification

<!-- Map every acceptance criterion from the linked issue to its implementation and verification.
Result must be "Pass" or "N/A — <reason>" for a mergeable PR (use "Fail" only while work is incomplete). Never mark an unverified criterion as Pass.
Do not omit unfinished criteria: if this PR is partial, keep the remaining criteria open in the issue.

Example:
| Criterion | Implementation | Verification | Result |
|---|---|---|---|
| AC-1 | `spool.Append` CAS path | `TestSpoolAppendCAS` | Pass |
| AC-2 | Windows shutdown path | Manual verification | N/A — platform not supported |
-->

| Criterion | Implementation | Verification | Result |
|---|---|---|---|
| AC-1 |  |  |  |

## Regression Tests

<!-- List added/updated tests, the historical failure they cover, and concurrency/error cases.
Bug fixes require a regression test that reproduces the original problem.
If no regression test is added, keep an explicit "Exception: <reason>" line here. -->

## Verification Evidence

<!-- Check only checks actually run for this revision; never check unexecuted checks.
High-risk module changes (state, spool/effect, lease/runtime, plugin, transport, AI) require the
`go test -race` item checked.
If no listed check applies, write "N/A — <reason>" under Additional evidence. -->

- [ ] `go test ./...`
- [ ] `go test -race` (where applicable)
- [ ] Integration tests (where applicable)
- [ ] Redis / etcd tests (where applicable)
- [ ] Chaos / fault injection (where applicable)
- [ ] `go vet ./...`
- [ ] `golangci-lint run ./...`
- [ ] `go run ./tools/pluginlint ./builtin/... ./plugin` (plugin changes)

Additional evidence:

## Compatibility

<!-- For each item write "No" or describe the impact. -->

- Public API:
- Config Schema:
- Event / Effect:
- State:
- Plugin:
- Platform Adapter:
- Existing Data:

## Limitations

<!-- List outstanding issues, known edge cases, deliberately deferred work and follow-up issues.
Write "None" if there are none. Never move unfinished acceptance criteria here to close the issue. -->

## Documentation

<!-- Check every document updated in this PR, or explain in Notes why none were updated. -->

- [ ] User Guide
- [ ] Design Notes
- [ ] Config Example
- [ ] CHANGELOG
- [ ] Migration Notes
- [ ] Operations Runbook

Notes:
