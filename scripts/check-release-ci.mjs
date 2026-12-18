#!/usr/bin/env node
// 发布 preflight：校验被发布 tag 指向的提交已通过必需 CI 门禁（#405）。
//
// 用法：
//   node scripts/check-release-ci.mjs --repo owner/name --tag v2.0.0 --mode publish
//   node scripts/check-release-ci.mjs --repo owner/name --tag remilia-v2.0.0-rc.1 --mode dry-run --github-output
//
// publish 模式必须找到该提交在默认分支上的成功 push CI run，且所有必需 job 成功；
// dry-run 模式在缺少 run/API 不可用时只告警（保持 #245 合成 tag dry-run 行为），但会输出
// ci_verified=false，不把未验证说成已通过。
import { execFileSync } from 'node:child_process'
import { appendFileSync } from 'node:fs'

import { githubOutputLines } from './release-lib.mjs'
import {
  evaluateCiEvidence,
  RELEASE_CI_WORKFLOW,
  selectSuccessfulCiRun,
  verifyRequiredCiJobs,
} from './release-evidence-lib.mjs'

const argv = process.argv.slice(2)

function arg(name, fallback = '') {
  const inline = argv.find((item) => item.startsWith(`--${name}=`))
  if (inline) return inline.slice(name.length + 3)
  const index = argv.indexOf(`--${name}`)
  if (index >= 0 && index + 1 < argv.length && !argv[index + 1].startsWith('--')) {
    return argv[index + 1]
  }
  return fallback
}

function has(name) {
  return argv.includes(`--${name}`) || argv.some((item) => item.startsWith(`--${name}=`))
}

if (has('help') || has('h')) {
  console.log(
    [
      'Usage: node scripts/check-release-ci.mjs [options]',
      '  --repo <owner/name>       GitHub repository',
      '  --tag <tag>               Release tag (for logging)',
      '  --sha <sha>               Commit SHA override (default: git rev-parse HEAD)',
      '  --mode <publish|dry-run>  publish fails on missing/incomplete CI evidence (default: publish)',
      '  --default-branch <name>   Default branch (default: master)',
      '  --workflow <file>         CI workflow file (default: ci.yml)',
      '  --api-url <url>           GitHub API base URL (default: https://api.github.com)',
      '  --token <token>           GitHub token (default: GITHUB_TOKEN / GH_TOKEN)',
      '  --github-output           Append outputs to $GITHUB_OUTPUT',
      '  --help                    Show this help',
    ].join('\n'),
  )
  process.exit(0)
}

const fail = (message, code = 1) => {
  console.error(`error: ${message}`)
  process.exit(code)
}
const warn = (message) => console.error(`warning: ${message}`)

const mode = arg('mode', 'publish')
if (!['publish', 'dry-run'].includes(mode)) fail(`invalid --mode ${mode}`, 2)

const repo = arg('repo', process.env.GITHUB_REPOSITORY ?? '')
const tag = arg('tag', process.env.GITHUB_REF_NAME ?? '')
const defaultBranch = arg('default-branch', 'master')
const workflow = arg('workflow', RELEASE_CI_WORKFLOW)
const apiUrl = arg('api-url', process.env.GITHUB_API_URL || 'https://api.github.com').replace(
  /\/+$/,
  '',
)
const token = arg('token', process.env.GITHUB_TOKEN || process.env.GH_TOKEN || '')
const githubOutput = has('github-output')

function resolveSha() {
  const explicit = arg('sha')
  if (explicit) return explicit
  try {
    return execFileSync('git', ['rev-parse', 'HEAD'], {
      cwd: process.cwd(),
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'pipe'],
    }).trim()
  } catch (error) {
    fail(`cannot resolve HEAD commit: ${error.message}`, 2)
  }
}

const headers = {
  Accept: 'application/vnd.github+json',
  'User-Agent': 'remilia-release-ci-preflight',
}
if (token) headers.Authorization = `Bearer ${token}`

async function fetchJson(path) {
  const response = await fetch(`${apiUrl}${path}`, { headers })
  if (!response.ok) {
    throw new Error(`GitHub API ${response.status} for ${path}: ${await response.text()}`)
  }
  return response.json()
}

async function main() {
  const sha = resolveSha()
  const outputs = {
    commit_sha: sha,
    ci_verified: 'false',
    ci_run_id: '',
    ci_run_url: '',
    ci_conclusion: '',
    ci_missing_jobs: '',
    ci_failed_jobs: '',
  }
  const finish = (code, message) => {
    if (message) {
      if (code === 0) console.log(message)
      else console.error(message)
    }
    if (githubOutput) {
      const path = process.env.GITHUB_OUTPUT
      if (!path) fail('GITHUB_OUTPUT is not set', 2)
      appendFileSync(path, `${githubOutputLines(outputs)}\n`)
    }
    process.exit(code)
  }

  let evidence
  try {
    if (!repo) fail('--repo or GITHUB_REPOSITORY is required', 2)
    const query = new URLSearchParams({
      head_sha: sha,
      status: 'completed',
      per_page: '100',
    })
    const runsResponse = await fetchJson(
      `/repos/${repo}/actions/workflows/${encodeURIComponent(workflow)}/runs?${query}`,
    )
    const runs = Array.isArray(runsResponse.workflow_runs) ? runsResponse.workflow_runs : []
    const run = selectSuccessfulCiRun(runs, { sha, defaultBranch })
    let jobs = []
    if (run?.id) {
      for (let page = 1; ; page++) {
        const jobsResponse = await fetchJson(
          `/repos/${repo}/actions/runs/${run.id}/jobs?per_page=100&page=${page}`,
        )
        const batch = Array.isArray(jobsResponse.jobs) ? jobsResponse.jobs : []
        jobs.push(...batch)
        if (
          batch.length < 100 ||
          (typeof jobsResponse.total_count === 'number' &&
            jobs.length >= jobsResponse.total_count)
        ) {
          break
        }
      }
    }
    evidence = evaluateCiEvidence({ runs: run ? [run] : [], jobs, sha, defaultBranch })
    if (!evidence.verified && run?.id) {
      const jobCheck = verifyRequiredCiJobs(jobs)
      evidence = {
        ...evidence,
        jobs: jobCheck,
      }
    }
  } catch (error) {
    if (mode === 'dry-run') {
      warn(`dry-run cannot verify CI gate: ${error.message}`)
      outputs.ci_conclusion = 'unverified'
      finish(0, `dry-run: CI gate not verified for ${tag || sha} (${error.message})`)
      return
    }
    fail(`cannot verify CI gate for ${tag || sha}: ${error.message}`, 1)
  }

  if (evidence.run) {
    outputs.ci_run_id = evidence.runId
    outputs.ci_run_url = evidence.runUrl
    outputs.ci_conclusion = String(evidence.run.conclusion ?? '')
  }
  outputs.ci_missing_jobs = evidence.jobs.missing.map((job) => job.name).join(', ')
  outputs.ci_failed_jobs = evidence.jobs.failed.map((job) => job.name).join(', ')

  if (evidence.verified) {
    outputs.ci_verified = 'true'
    finish(
      0,
      `CI gate verified for ${tag || sha}: run ${evidence.runId} (${evidence.runUrl})`,
    )
    return
  }

  if (mode === 'dry-run') {
    outputs.ci_conclusion = 'unverified'
    warn(`dry-run CI gate not verified for ${tag || sha}: ${evidence.reason}`)
    finish(0, `dry-run: CI gate not verified for ${tag || sha}`)
    return
  }
  finish(
    1,
    `release preflight failed: ${evidence.reason}. Required CI gates must pass on the tagged commit before publishing.`,
  )
}

main().catch((error) => fail(error.message, 2))
