#!/usr/bin/env node
// Bounded per-target Go fuzzing entrypoint used by `make fuzz-nightly` and the
// nightly fuzz workflow. Every target gets an explicit fuzz duration and test
// timeout so a single hang or crash cannot stall the whole run. Failing inputs
// are minimized by `go test` into the package's testdata/fuzz directory; logs
// are copied to FUZZ_LOG_DIR when configured for artifact upload.
import { spawnSync } from 'node:child_process';
import { mkdirSync, writeFileSync } from 'node:fs';
import path from 'node:path';

function argValue(argv, name) {
  const prefix = `--${name}=`;
  const match = argv.find((arg) => arg.startsWith(prefix));
  return match ? match.slice(prefix.length) : '';
}

function argList(argv, name) {
  const values = [];
  for (let i = 0; i < argv.length; i++) {
    const arg = argv[i];
    if (arg === `--${name}`) {
      while (i + 1 < argv.length && !argv[i + 1].startsWith('--')) {
        values.push(argv[++i]);
      }
    } else if (arg.startsWith(`--${name}=`)) {
      values.push(...arg.slice(name.length + 3).split(/\s+/).filter(Boolean));
    }
  }
  return values;
}

const argv = process.argv.slice(2);
const goBin = process.env.GO || 'go';
const fuzzTime = argValue(argv, 'fuzz-time') || process.env.FUZZ_TIME || '15s';
const fuzzTimeout = argValue(argv, 'fuzz-timeout') || process.env.FUZZ_TIMEOUT || '180s';
const logDir = argValue(argv, 'log-dir') || process.env.FUZZ_LOG_DIR || '';
const defaultPkgs = [
  './event',
  './effect',
  './internal/jsonx',
  './internal/app',
  './command',
  './transport/onebot',
  './transport/telegram',
  './transport/discord',
  './transport/qq',
  './transport/satori',
  './transport/milky',
  './transport/wechat',
  './transport/webhook',
  './transport/terminal',
  './ai',
  './plugin',
  './plugin/trust',
  './plugin/wasm',
  './tools/pluginlint',
  './spool/wal',
  './effect/fileoutbox',
];
const cliPkgs = argList(argv, 'pkgs');
const envPkgs = (process.env.FUZZ_PKGS || '').split(/\s+/).filter(Boolean);
const pkgs = cliPkgs.length > 0 ? cliPkgs : envPkgs.length > 0 ? envPkgs : defaultPkgs;

function parseDurationSeconds(raw) {
  const match = /^(\d+(?:\.\d+)?)(ms|s|m|h)?$/.exec(raw);
  if (!match) return 180;
  const value = Number(match[1]);
  switch (match[2]) {
    case 'ms':
      return value / 1000;
    case 'm':
      return value * 60;
    case 'h':
      return value * 3600;
    default:
      return value;
  }
}

function log(message) {
  process.stdout.write(`${message}\n`);
}

function run(cmd, args, options = {}) {
  return spawnSync(cmd, args, {
    encoding: 'utf8',
    env: process.env,
    maxBuffer: 32 * 1024 * 1024,
    ...options,
  });
}

if (logDir) {
  mkdirSync(logDir, { recursive: true });
}

let status = 0;
for (const pkg of pkgs) {
  const listed = run(goBin, ['test', '-list', '^Fuzz', pkg]);
  if (listed.status !== 0) {
    log(`fuzz: failed to list targets for ${pkg}:\n${listed.stdout}${listed.stderr}`);
    status = 1;
    continue;
  }
  const targets = listed.stdout
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter((line) => line.startsWith('Fuzz'));
  if (targets.length === 0) {
    log(`fuzz: no targets found in ${pkg}`);
    status = 1;
    continue;
  }
  for (const target of targets) {
    log(`== fuzz ${pkg} ${target} (${fuzzTime})`);
    const args = [
      'test',
      '-run=^$',
      `-fuzz=^${target}$`,
      `-fuzztime=${fuzzTime}`,
      `-timeout=${fuzzTimeout}`,
      pkg,
    ];
    // Add a hard child-process deadline above the Go test timeout so a wedged
    // worker cannot keep the nightly job alive indefinitely.
    const deadlineMs = Math.ceil((parseDurationSeconds(fuzzTimeout) + 30) * 1000);
    const result = run(goBin, args, { timeout: deadlineMs });
    const output = `${result.stdout || ''}${result.stderr || ''}`;
    if (output) process.stdout.write(output.endsWith('\n') ? output : `${output}\n`);
    let failed = false;
    if (result.error) {
      log(`fuzz: ${target} process error: ${result.error.message}`);
      failed = true;
    }
    if (result.status !== 0) {
      log(`fuzz: FAILED ${pkg} ${target} (exit ${result.status ?? 'signal'})`);
      failed = true;
    }
    if (logDir) {
      const safePkg = pkg.replace(/[^A-Za-z0-9_.-]/g, '_');
      writeFileSync(
        path.join(logDir, `${safePkg}_${target}.log`),
        `$ ${goBin} ${args.join(' ')}\n${output}\n`,
        'utf8',
      );
    }
    if (failed) status = 1;
  }
}

process.exit(status);
