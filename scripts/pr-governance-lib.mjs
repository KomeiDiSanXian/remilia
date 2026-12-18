// PR 治理检查的纯函数：校验 PR 描述是否满足验收与证据要求。
//
// 这些规则与 .github/PULL_REQUEST_TEMPLATE.md、docs/v2/acceptance.md 和 AGENTS.md 保持一致。
// 自动化只检查流程完整性，不能证明业务行为正确；人工审查与测试证据仍不可替代。

export const REQUIRED_SECTIONS = [
  'Description',
  'Related Issues',
  'Acceptance Criteria Verification',
  'Regression Tests',
  'Verification Evidence',
  'Compatibility',
  'Limitations',
  'Documentation',
]

export const EXEMPT_LABELS = ['auto-fix', 'dependencies']

export const COMPATIBILITY_FIELDS = [
  'Public API',
  'Config Schema',
  'Event / Effect',
  'State',
  'Plugin',
  'Platform Adapter',
  'Existing Data',
]

const CHECKBOX_RE = /^\s*[-*]\s*\[([ xX])\]\s*(.*?)\s*$/
const TEST_FILE_RE =
  /(?:^|\/)(?:tests?|__tests__)\/|(?:^|\/)[^/]*[._-]test\.[^/]+$/i

export function stripHtmlComments(markdown) {
  return String(markdown ?? '').replace(/<!--[\s\S]*?-->/g, '')
}

// parseSections 按二级标题拆分 PR 描述；忽略注释与代码块中的伪标题。
export function parseSections(markdown) {
  const lines = stripHtmlComments(markdown).split(/\r?\n/)
  const sections = new Map()
  let current = null
  let inFence = false
  for (const line of lines) {
    if (/^\s*```/.test(line)) inFence = !inFence
    const match = !inFence ? /^##\s+(.+?)\s*$/.exec(line) : null
    if (match) {
      const title = match[1].trim()
      const key = title.toLowerCase()
      current = { title, lines: [] }
      if (sections.has(key)) {
        current = sections.get(key)
      } else {
        sections.set(key, current)
      }
      continue
    }
    if (current) current.lines.push(line)
  }
  const result = new Map()
  for (const [key, value] of sections) {
    result.set(key, {
      title: value.title,
      content: value.lines.join('\n').trim(),
    })
  }
  return result
}

export function parseCheckboxes(content) {
  const items = []
  for (const line of String(content ?? '').split(/\r?\n/)) {
    const match = CHECKBOX_RE.exec(line)
    if (match) {
      items.push({ checked: match[1].toLowerCase() === 'x', text: match[2].trim() })
    }
  }
  return items
}

export function isPlaceholder(value) {
  const text = String(value ?? '').trim()
  if (!text) return true
  if (/^<[^>]*>$/.test(text)) return true
  return /^(?:todo|tbd|待补充|待定|\.\.\.)$/i.test(text)
}

function splitTableRow(line) {
  let text = line.trim()
  if (text.startsWith('|')) text = text.slice(1)
  if (text.endsWith('|')) text = text.slice(0, -1)
  return text.split('|').map((cell) => cell.trim())
}

function isSeparatorRow(cells) {
  return (
    cells.length > 0 &&
    cells.every((cell) => /^:?-{3,}:?$/.test(cell.replace(/\s+/g, '')))
  )
}

export function parseMarkdownTables(content) {
  const lines = String(content ?? '').split(/\r?\n/)
  const tables = []
  let index = 0
  while (index < lines.length) {
    if (!lines[index].trim().startsWith('|')) {
      index++
      continue
    }
    const block = []
    while (index < lines.length && lines[index].trim().startsWith('|')) {
      block.push(lines[index])
      index++
    }
    if (block.length < 2) continue
    const rows = block.map(splitTableRow)
    if (!isSeparatorRow(rows[1])) continue
    tables.push({
      header: rows[0],
      rows: rows.slice(2).filter((row) => !isSeparatorRow(row)),
    })
  }
  return tables
}

function columnIndex(header, name) {
  const needle = name.toLowerCase()
  return header.findIndex((cell) => cell.toLowerCase().includes(needle))
}

function normalizeCell(value) {
  return String(value ?? '')
    .replace(/[`*_~]/g, '')
    .trim()
}

function validateResultCell(value) {
  const normalized = normalizeCell(value)
  if (isPlaceholder(normalized)) return 'Result must be filled with Pass or N/A — <reason>.'
  if (/^fail(?:ed)?\b/i.test(normalized)) {
    return 'Result is marked Fail; a failing criterion cannot pass governance.'
  }
  if (/^(?:pending|blocked|not verified|unverified)\b/i.test(normalized)) {
    return 'Result is not verified; mark Pass only after verification or use N/A — <reason>.'
  }
  if (/^pass(?:ed)?\b/i.test(normalized)) return ''
  if (/^n\/a\b/i.test(normalized)) {
    const reason = normalized
      .replace(/^n\/a\b/i, '')
      .replace(/^[\s—–:-]+/, '')
      .trim()
    if (reason.length < 3 || isPlaceholder(reason)) {
      return 'N/A requires an explicit reason: N/A — <reason>.'
    }
    return ''
  }
  return 'Result must start with Pass or N/A — <reason>.'
}

function validateAcceptanceCriteria(section) {
  const errors = []
  const tables = parseMarkdownTables(section)
  const table = tables.find((candidate) => {
    const hasCriterion = candidate.header.some((cell) =>
      cell.toLowerCase().includes('criterion'),
    )
    const hasResult = candidate.header.some((cell) => cell.toLowerCase().includes('result'))
    return hasCriterion && hasResult
  })
  if (!table) {
    return [
      'Acceptance Criteria Verification must contain the mapping table with Criterion, Implementation, Verification and Result columns.',
    ]
  }
  const criterionIdx = columnIndex(table.header, 'criterion')
  const implementationIdx = columnIndex(table.header, 'implementation')
  const verificationIdx = columnIndex(table.header, 'verification')
  const resultIdx = columnIndex(table.header, 'result')
  if ([criterionIdx, implementationIdx, verificationIdx, resultIdx].some((i) => i < 0)) {
    return [
      'Acceptance mapping table header must include Criterion, Implementation, Verification and Result columns.',
    ]
  }
  if (table.rows.length === 0) {
    return ['Acceptance Criteria Verification must contain at least one AC row.']
  }
  table.rows.forEach((row, rowIndex) => {
    const cells = {
      Criterion: row[criterionIdx] ?? '',
      Implementation: row[implementationIdx] ?? '',
      Verification: row[verificationIdx] ?? '',
      Result: row[resultIdx] ?? '',
    }
    const missing = Object.entries(cells)
      .filter(([, value]) => isPlaceholder(value))
      .map(([name]) => name)
    if (missing.length > 0) {
      errors.push(
        `Acceptance row ${rowIndex + 1} is incomplete: missing ${missing.join(', ')}.`,
      )
    }
    if (!isPlaceholder(cells.Result)) {
      const resultError = validateResultCell(cells.Result)
      if (resultError) errors.push(`Acceptance row ${rowIndex + 1}: ${resultError}`)
    }
  })
  return errors
}

function hasMeaningfulText(content) {
  const text = String(content ?? '').trim()
  if (!text) return false
  const lines = text
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter(Boolean)
    .filter((line) => !CHECKBOX_RE.test(line))
  const joined = lines.join('\n').trim()
  return joined.length > 0 && !isPlaceholder(joined)
}

function validateDescription(content) {
  const errors = []
  const checkboxes = parseCheckboxes(content)
  if (!checkboxes.some((item) => item.checked)) {
    errors.push('Description must check at least one change type.')
  }
  if (!hasMeaningfulText(content)) {
    errors.push('Description must include a summary of the change and design rationale.')
  }
  return errors
}

function validateRelatedIssues(content) {
  if (!/#\d+/.test(content)) {
    return ['Related Issues must link at least one issue (e.g. "Fixes #123" or "Refs #123").']
  }
  return []
}

function validateCompatibility(content) {
  const errors = []
  const lines = String(content ?? '').split(/\r?\n/)
  let matched = 0
  for (const field of COMPATIBILITY_FIELDS) {
    const escaped = field.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
    const pattern = new RegExp(`^\\s*[-*]\\s*${escaped}\\s*:\\s*(.*)$`, 'i')
    const line = lines.find((candidate) => pattern.test(candidate))
    if (!line) continue
    matched++
    const value = pattern.exec(line)[1].trim()
    if (isPlaceholder(value)) {
      errors.push(`Compatibility field "${field}" is unanswered.`)
    }
  }
  if (matched === 0) {
    if (!hasMeaningfulText(content)) {
      errors.push('Compatibility must describe impact or state that there is no impact.')
    }
    return errors
  }
  for (const field of COMPATIBILITY_FIELDS) {
    const escaped = field.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
    const pattern = new RegExp(`^\\s*[-*]\\s*${escaped}\\s*:\\s*(.*)$`, 'i')
    if (!lines.some((candidate) => pattern.test(candidate))) {
      errors.push(`Compatibility is missing the "${field}" field.`)
    }
  }
  return errors
}

function validateDocumentation(content) {
  const checked = parseCheckboxes(content).some((item) => item.checked)
  const remaining = String(content ?? '')
    .split(/\r?\n/)
    .filter((line) => !CHECKBOX_RE.test(line))
    .map((line) => line.trim())
    .filter(Boolean)
    .filter((line) => !/^Notes:\s*$/i.test(line))
    .join('\n')
    .trim()
  if (!checked && isPlaceholder(remaining)) {
    return ['Documentation must check updated docs or explain in Notes why none were updated.']
  }
  return []
}

function validateVerificationEvidence(content) {
  const checked = parseCheckboxes(content).some((item) => item.checked)
  const remaining = String(content ?? '')
    .split(/\r?\n/)
    .filter((line) => !CHECKBOX_RE.test(line))
    .map((line) => line.trim())
    .filter(Boolean)
    .filter((line) => !/^Additional evidence:\s*$/i.test(line))
    .join('\n')
    .trim()
  if (!checked && isPlaceholder(remaining)) {
    return [
      'Verification Evidence must check at least one executed check or state N/A — <reason> with evidence.',
    ]
  }
  return []
}

export function isBugFix({ sections, labels = [] }) {
  const normalized = labels.map((label) => String(label).trim().toLowerCase())
  if (normalized.includes('bug')) return true
  const description = sections.get('description')?.content ?? ''
  return parseCheckboxes(description).some(
    (item) => item.checked && /^bug fix\b/i.test(item.text),
  )
}

export function hasTestFileChange(files = []) {
  return files
    .map((file) => (typeof file === 'string' ? file : file?.filename))
    .filter(Boolean)
    .map((name) => String(name).replaceAll('\\', '/'))
    .some((name) => TEST_FILE_RE.test(name))
}

function validateRegressionTests(content, { bugFix, files }) {
  const errors = []
  if (!hasMeaningfulText(content)) {
    errors.push(
      'Regression Tests must describe added/updated tests or state N/A — <reason>.',
    )
  }
  if (!bugFix || hasTestFileChange(files)) return errors

  const exception = /^\s*(?:[-*]\s*)?(?:\*\*|__)?Exception(?:\*\*|__)?\s*:\s*(.+)$/im.exec(
    content,
  )
  const reason = exception ? exception[1].trim() : ''
  if (!exception || reason.length < 5 || isPlaceholder(reason)) {
    errors.push(
      'Bug fix PRs require a regression test file change, or an explicit "Exception: <reason>" line under Regression Tests.',
    )
  }
  return errors
}

export function exemptionFor({ labels = [], author = '' } = {}) {
  const normalized = labels
    .map((label) => String(label).trim().toLowerCase())
    .filter(Boolean)
  const exemptLabel = normalized.find((label) => EXEMPT_LABELS.includes(label))
  if (exemptLabel) return `label "${exemptLabel}"`
  if (/\[bot\]$/i.test(String(author ?? '').trim())) return `bot author "${author}"`
  return ''
}

export function validatePullRequest({
  body = '',
  labels = [],
  files = [],
  author = '',
} = {}) {
  const exemption = exemptionFor({ labels, author })
  if (exemption) {
    return { ok: true, exempt: true, exemption, errors: [], warnings: [] }
  }

  const errors = []
  const warnings = []
  const sections = parseSections(body)
  for (const heading of REQUIRED_SECTIONS) {
    if (!sections.has(heading.toLowerCase())) {
      errors.push(`Missing required section: ## ${heading}`)
    }
  }

  const content = (heading) => sections.get(heading.toLowerCase())?.content
  if (content('Description') !== undefined) {
    errors.push(...validateDescription(content('Description')))
  }
  if (content('Related Issues') !== undefined) {
    errors.push(...validateRelatedIssues(content('Related Issues')))
  }
  if (content('Acceptance Criteria Verification') !== undefined) {
    errors.push(...validateAcceptanceCriteria(content('Acceptance Criteria Verification')))
  }
  if (content('Regression Tests') !== undefined) {
    const bugFix = isBugFix({ sections, labels })
    errors.push(
      ...validateRegressionTests(content('Regression Tests'), { bugFix, files }),
    )
  }
  if (content('Verification Evidence') !== undefined) {
    errors.push(...validateVerificationEvidence(content('Verification Evidence')))
  }
  if (content('Compatibility') !== undefined) {
    errors.push(...validateCompatibility(content('Compatibility')))
  }
  if (content('Limitations') !== undefined) {
    if (!hasMeaningfulText(content('Limitations'))) {
      errors.push('Limitations must list remaining work or state "None".')
    }
  }
  if (content('Documentation') !== undefined) {
    errors.push(...validateDocumentation(content('Documentation')))
  }

  return { ok: errors.length === 0, exempt: false, exemption: '', errors, warnings }
}
