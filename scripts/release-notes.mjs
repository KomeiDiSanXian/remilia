// 从 CHANGELOG.md 抽取指定版本的段落，作为 GitHub Release 正文。
//
// 发布工作流在打标签时调用它：
//   framework tag    v2.x.y        → 匹配 "framework v2.x.y" 或 "v2.x.y ..." 标题
//   distribution tag remilia-v2.x.y → 匹配 "remilia v2.x.y" 标题
// 同一标题可以同时写两条版本线（`## remilia v2.0.1 / framework v2.0.1`）；
// 首次发布仍使用 `## Unreleased（remilia v2.0.0 / framework v2.0.0）` 也可以。
//
// 找不到段落时以非 0 退出；稳定版必须补齐 CHANGELOG，RC/beta 工作流会回退到
// 自动生成的 release notes。
//
// 用法：node scripts/release-notes.mjs v2.0.0
//       node scripts/release-notes.mjs remilia-v2.0.1 --changelog=/tmp/CHANGELOG.md
import { readFileSync } from 'node:fs'
import { dirname, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

import { REPO_URL, classifyTag, selectSection } from './release-lib.mjs'

const argv = process.argv.slice(2)
const changelogArg = argv.find((arg) => arg.startsWith('--changelog='))
const tag = (argv.find((arg) => !arg.startsWith('--')) ?? process.env.GITHUB_REF_NAME ?? '').trim()
if (!tag) {
  console.error('usage: node scripts/release-notes.mjs <tag> [--changelog=<path>]')
  process.exit(2)
}

const info = classifyTag(tag)
if (info.kind === 'invalid') {
  console.error(`invalid tag ${tag}: ${info.error}`)
  process.exit(2)
}
if (info.kind === 'nightly') {
  console.error('nightly builds do not have a CHANGELOG section')
  process.exit(2)
}
if (info.kind === 'legacy-v1') {
  console.error(`v1 tag ${tag} is frozen; v2 release notes only cover v2 tags`)
  process.exit(2)
}

const root = resolve(dirname(fileURLToPath(import.meta.url)), '..')
const changelogPath = changelogArg
  ? resolve(process.cwd(), changelogArg.slice('--changelog='.length))
  : resolve(root, 'CHANGELOG.md')

let markdown
try {
  markdown = readFileSync(changelogPath, 'utf8')
} catch (error) {
  console.error(`cannot read ${changelogPath}: ${error.message}`)
  process.exit(2)
}

try {
  const { notes } = selectSection(markdown, tag, {
    repoUrl: process.env.RELEASE_REPO_URL || REPO_URL,
  })
  console.log(notes)
} catch (error) {
  console.error(error.message)
  if (info.stable) {
    console.error(`stable ${info.kind} release ${tag} requires a CHANGELOG.md section`)
  } else {
    console.error(`pre-release ${tag} may fall back to generated release notes`)
  }
  process.exit(error.code ?? 3)
}
