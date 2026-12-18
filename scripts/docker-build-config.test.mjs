// #384：本地 make docker-build 的产物路径必须落在 Dockerfile 的 COPY 约定内，
// 且不被根 .dockerignore 排除。真实镜像构建由 CI 的 docker-build job 验证。
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { dirname, resolve } from 'node:path'
import test from 'node:test'
import { fileURLToPath } from 'node:url'

const root = resolve(dirname(fileURLToPath(import.meta.url)), '..')

test('make docker-build output matches Dockerfile COPY path and .dockerignore', () => {
  const makefile = readFileSync(resolve(root, 'Makefile'), 'utf8')
  const dockerfile = readFileSync(resolve(root, 'Dockerfile'), 'utf8')
  const dockerignore = readFileSync(resolve(root, '.dockerignore'), 'utf8')

  const dockerTarget = makefile.split(/^docker-build:\s*$/m)[1]?.split(/^\S/m)[0] ?? ''
  const dockerBinary = makefile.split(/^docker-binary:\s*$/m)[1]?.split(/^\S/m)[0] ?? ''
  assert.match(
    dockerTarget,
    /\$\(MAKE\).*docker-binary.*GOOS=linux GOARCH=amd64 CGO_ENABLED=0/,
    'docker-build must invoke docker-binary with linux/amd64 build environment',
  )
  assert.match(
    dockerBinary,
    /-o build\/linux\/amd64\/remilia \.\/cmd\/remilia/,
    'docker-binary must build build/linux/amd64/remilia',
  )
  assert.match(
    dockerTarget,
    /docker build -f Dockerfile --build-arg TARGETPLATFORM=linux\/amd64 -t remilia:dev build/,
    'docker-build must pass build/ as the context root',
  )
  assert.match(
    dockerfile,
    /COPY \$TARGETPLATFORM\/remilia \/app\/remilia/,
    'Dockerfile must keep the dockers_v2 COPY layout',
  )

  // 构建上下文根是 build/，其中的相对路径是 linux/amd64/remilia；
  // 根 .dockerignore 不应匹配该路径（构建上下文使用 build/ 时也不读取根文件）。
  const relativeInContext = 'linux/amd64/remilia'
  const patterns = dockerignore
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter((line) => line && !line.startsWith('#'))
  for (const pattern of patterns) {
    if (pattern.endsWith('/')) {
      assert.equal(
        relativeInContext.startsWith(pattern),
        false,
        `.dockerignore pattern ${pattern} must not exclude ${relativeInContext}`,
      )
    }
  }
})
