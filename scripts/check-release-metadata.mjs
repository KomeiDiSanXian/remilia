#!/usr/bin/env node
// 发布前元数据门禁（#780）：不依赖 git tag，可在 PR/合并前运行。
//
// 用法：node scripts/check-release-metadata.mjs [--root <repo>]
import { dirname, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

import { validateReleaseMetadata } from './release-metadata-lib.mjs'

const argv = process.argv.slice(2)
if (argv.includes('--help') || argv.includes('-h')) {
  console.log('usage: node scripts/check-release-metadata.mjs [--root <repo>]')
  process.exit(0)
}

function arg(name, fallback = '') {
  const inline = argv.find((item) => item.startsWith(`--${name}=`))
  if (inline) return inline.slice(name.length + 3)
  const index = argv.indexOf(`--${name}`)
  if (index >= 0 && index + 1 < argv.length && !argv[index + 1].startsWith('--')) {
    return argv[index + 1]
  }
  return fallback
}

const defaultRoot = resolve(dirname(fileURLToPath(import.meta.url)), '..')
const root = resolve(process.cwd(), arg('root', defaultRoot))
const result = validateReleaseMetadata(root)
if (!result.ok) {
  console.error(`release metadata check failed (${result.errors.length} issue(s)):`)
  for (const error of result.errors) console.error(`- ${error}`)
  process.exit(1)
}
console.log(
  `release metadata ok: framework=${result.framework} distribution=${result.distribution} artifacts=${result.artifacts.join(',')}`,
)
