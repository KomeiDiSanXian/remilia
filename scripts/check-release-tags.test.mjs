// check-release-tags 的回归测试（#355）：node --test scripts/check-release-tags.test.mjs
import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join, resolve } from 'node:path'
import test from 'node:test'
import { fileURLToPath } from 'node:url'

import { isFrameworkOwnedPath } from './release-lib.mjs'

const scriptPath = fileURLToPath(new URL('./check-release-tags.mjs', import.meta.url))
const repoRoot = resolve(dirname(fileURLToPath(import.meta.url)), '..')

function write(path, content) {
  mkdirSync(dirname(path), { recursive: true })
  writeFileSync(path, content, 'utf8')
}

function git(cwd, ...args) {
  return execFileSync('git', args, {
    cwd,
    encoding: 'utf8',
    stdio: ['ignore', 'pipe', 'pipe'],
  })
}

function makeRepo(t) {
  const dir = mkdtempSync(join(tmpdir(), 'remilia-release-tags-'))
  t.after(() => rmSync(dir, { recursive: true, force: true }))
  git(dir, 'init', '-q')
  git(dir, 'config', 'user.email', 'ci@example.invalid')
  git(dir, 'config', 'user.name', 'ci')
  write(join(dir, 'README.md'), '# temp\n')
  git(dir, 'add', '.')
  git(dir, 'commit', '-q', '-m', 'init')
  git(dir, 'tag', 'v2.0.0')
  git(dir, 'tag', 'remilia-v2.0.1')
  return dir
}

function runCheck(repo, ...extra) {
  try {
    const stdout = execFileSync(
      process.execPath,
      [
        scriptPath,
        '--repo',
        repo,
        '--tag',
        'remilia-v2.0.1',
        '--skip-changelog',
        ...extra,
      ],
      {
        cwd: repo,
        encoding: 'utf8',
        stdio: ['ignore', 'pipe', 'pipe'],
      },
    )
    return { status: 0, stdout, stderr: '' }
  } catch (error) {
    return {
      status: error.status ?? 1,
      stdout: String(error.stdout ?? ''),
      stderr: String(error.stderr ?? ''),
    }
  }
}

test('distribution preflight ignores docs/CHANGELOG/CI/Makefile-only commits', (t) => {
  const repo = makeRepo(t)
  write(join(repo, 'CHANGELOG.md'), '# Changelog\n\n- docs only\n')
  write(join(repo, 'docs/guide.md'), '# guide\n')
  write(join(repo, '.github/workflows/ci.yml'), 'name: CI\n')
  write(join(repo, 'Makefile'), 'print-version:\n\t@echo distribution=dev\n')
  git(repo, 'add', '.')
  git(repo, 'commit', '-q', '-m', 'docs/changelog/ci/makefile only')

  const result = runCheck(repo)
  assert.equal(result.status, 0, result.stderr)
  assert.match(result.stdout, /distribution 2\.0\.1/)
})

test('distribution preflight still rejects framework Go changes after the framework tag', (t) => {
  const repo = makeRepo(t)
  write(join(repo, 'runtime/example.go'), 'package runtime\n')
  git(repo, 'add', '.')
  git(repo, 'commit', '-q', '-m', 'framework change')

  const result = runCheck(repo)
  assert.equal(result.status, 4, result.stderr)
  assert.match(result.stderr, /distribution preflight failed/)
})

test('workflow dispatch publish checks out the requested tag while dry runs use the branch', () => {
  for (const file of ['release-distribution.yml', 'release-framework.yml']) {
    const yaml = readFileSync(join(repoRoot, '.github/workflows', file), 'utf8')
    assert.match(
      yaml,
      /ref:\s*\$\{\{\s*github\.event_name == 'push' && github\.ref_name \|\| \(inputs\.dry_run == true && github\.ref \|\| inputs\.tag\)\s*\}\}/,
      `${file} must validate/build the tag on publish dispatches and the branch on dry runs`,
    )
    assert.doesNotMatch(
      yaml,
      /github\.event_name == 'workflow_dispatch' && github\.ref \|\| github\.ref_name/,
      `${file} still has the old publish-dispatch branch-ref bug`,
    )
  }
})

test('isFrameworkOwnedPath classification matches the distribution preflight contract', () => {
  assert.equal(isFrameworkOwnedPath('runtime/chat_runner.go'), true)
  assert.equal(isFrameworkOwnedPath('go.mod'), true)
  assert.equal(isFrameworkOwnedPath('builtin/ping/ping.go'), false)
  assert.equal(isFrameworkOwnedPath('cmd/remilia/main.go'), false)
  assert.equal(isFrameworkOwnedPath('CHANGELOG.md'), false)
  assert.equal(isFrameworkOwnedPath('docs/README.md'), false)
  assert.equal(isFrameworkOwnedPath('.github/workflows/ci.yml'), false)
  assert.equal(isFrameworkOwnedPath('Makefile'), false)
  assert.equal(isFrameworkOwnedPath('Dockerfile'), false)
  assert.equal(isFrameworkOwnedPath('scripts/release-lib.mjs'), false)
})
