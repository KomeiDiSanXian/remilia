// 关闭 bug issue 时的证据校验纯函数。
//
// 规则与 docs/v2/acceptance.md / AGENTS.md 一致：关闭的 bug 必须有当前仓库内的
// 回归测试（引用该 issue 编号或 issue 中命名的 Test 函数），所有验收项已勾选，且
// issue 契约完整；例外必须在 issue 正文保留显式 `Exception: <reason>`。

import { parseSections } from './pr-governance-lib.mjs'

export function isBugIssue(labels = []) {
  return labels.some((label) =>
    String(typeof label === 'string' ? label : label?.name ?? '')
      .trim()
      .toLowerCase() === 'bug',
  )
}

export function issueClosureExemption({ labels = [], stateReason = '' } = {}) {
  if (!isBugIssue(labels)) return 'not a bug issue'
  const reason = String(stateReason ?? '').trim().toLowerCase()
  if (reason && reason !== 'completed') return `state reason "${stateReason}"`
  return ''
}

export function validateIssueClosure({
  number,
  body = '',
  labels = [],
  stateReason = 'completed',
  testFiles = [],
} = {}) {
  const exemption = issueClosureExemption({ labels, stateReason })
  if (exemption) {
    return { ok: true, exempt: true, reason: exemption, errors: [], linkedByRef: false, linkedByName: false }
  }

  const errors = []
  const issueNumber = Number(number)
  const sections = parseSections(body)
  if (!sections.has('scope')) errors.push('Closed bug issue must define ## Scope.')
  if (!sections.has('verification plan')) {
    errors.push('Closed bug issue must define ## Verification Plan.')
  }

  const acceptance =
    sections.get('acceptance criteria')?.content ?? sections.get('acceptance')?.content
  if (acceptance === undefined) {
    errors.push('Closed bug issue must define ## Acceptance Criteria.')
  } else {
    const unchecked = (acceptance.match(/^\s*[-*]\s*\[ \]/gm) ?? []).length
    if (unchecked > 0) {
      errors.push(
        `Closed bug issue has ${unchecked} unchecked acceptance criteria; verify and check every item before closure.`,
      )
    }
  }

  const files = (testFiles ?? []).map((file) =>
    typeof file === 'string'
      ? { path: '', content: file }
      : { path: file?.path ?? file?.filename ?? '', content: String(file?.content ?? '') },
  )
  const corpus = files.map((file) => file.content).join('\n')
  const issueRef = new RegExp(`#${issueNumber}(?!\\d)`)
  const linkedByRef = files.some((file) => issueRef.test(file.content))
  const namedTests = [
    ...new Set(
      [...String(body).matchAll(/\b(Test[A-Z][A-Za-z0-9_]+)\b/g)].map((match) => match[1]),
    ),
  ]
  const linkedByName = namedTests.some((name) => {
    const escaped = name.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
    return new RegExp(`\\b${escaped}\\b`).test(corpus)
  })

  const exception = /^\s*(?:[-*]\s*)?(?:\*\*|__)?Exception(?:\*\*|__)?\s*:\s*(.+)$/im.exec(
    String(body),
  )
  const exceptionReason = exception ? exception[1].trim() : ''
  const hasException =
    Boolean(exception) &&
    exceptionReason.length >= 5 &&
    !/^<.*>$/.test(exceptionReason) &&
    !/^(?:todo|tbd)$/i.test(exceptionReason)

  if (!linkedByRef && !linkedByName && !hasException) {
    errors.push(
      `No linked regression test found for closed bug #${issueNumber}: add a test file referencing #${issueNumber} or a named Test function from this issue, or record an explicit "Exception: <reason>" in the issue body.`,
    )
  }

  return {
    ok: errors.length === 0,
    exempt: false,
    reason: '',
    errors,
    linkedByRef,
    linkedByName,
    namedTests,
  }
}
