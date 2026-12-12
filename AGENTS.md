# AGENTS.md

Remilia: Go 1.27 multi-platform bot runtime. `master` contains **v2 only** and the framework module is
`github.com/KomeiDiSanXian/remilia/v2` (Go major-version semantics). The repository has two release
lines:

- **Framework** — version `v2.x.y`, tag `v2.x.y`; covers public Go API, config schema, event/effect
  wire and state semantics.
- **Distribution** — version `remilia-v2.x.y`, tag `remilia-v2.x.y`; covers `cmd/remilia`, `builtin/`
  plugins and config/wiring. Its minor follows the framework minor; its patch is independent.

v1 is frozen on the `v1-archived` branch; do not add features to it.

## Layout

- `cmd/remilia` — distribution entrypoint; configuration lives in `config.example.yaml`.
- `cmd/remilia-dlq` — Redis outbox dead-letter list/requeue CLI.
- `cmd/remilia-import` — v1 data importer.
- `cmd/remilia-replay` — offline spool history replay / baseline diff CLI (#231).
- `identity/`, `event/`, `effect/`, `transport/`, `spool/`, `lease/`, `state/`, `runtime/` — runtime core.
- `engine/`, `command/`, `fsm/`, `scheduler/`, `middleware/`, `permission` — bot feature layer.
- `plugin/` — Manifest/Registry/Scope/Host; `builtin/` — distribution-shipped plugins.
  A builtin plugin change bumps the distribution line, not the framework minor.
- `tools/pluginlint` — plugin manifest/state lint.
- `control/` — read-only admin API + Prometheus metrics.
- `deploy/v2/` — systemd/compose examples; `docs/` — design notes and user guides.

## Build & test

- Build: `go build ./...`; run `go run ./cmd/remilia --config=config.v2.yaml`.
- Full tests: `make test` = `go test -count=1 -race -shuffle=on -p 4 -timeout 300s ./...`
  (`-p 4` is deliberate to avoid port/CPU contention). Single test:
  `go test ./engine -run TestName -v`.
- Redis/etcd integration tests are skipped unless `REDIS_URL` / `ETCD_ENDPOINTS` are set.
- Verify: `go vet ./...`, `golangci-lint run ./...`, and `go run ./tools/pluginlint ./builtin/... ./plugin`.
- CI fmt job runs `go fmt ./...` + `go fix ./...` and auto-opens an `auto/fmt-fix` PR.

## Versioning & release

- Three version lines:
  - **Framework**: `v2.x.y` (tag `v2.x.y`) — bump minor for new public API/semantics, patch for fixes.
  - **Distribution**: `remilia-v2.x.y` (tag `remilia-v2.x.y`) — minor follows the framework minor,
    patch is independent for binary/plugin/config changes.
  - **Plugin**: `plugin.Manifest.Version` — independent semver, no repository tag.
- Plugin-only changes bump `remilia-v2.x.PATCH`; they must not bump the framework minor.
- A distribution tag requires `git diff <framework-tag>..HEAD -- ':!builtin' ':!cmd'` to be empty;
  if framework code changed, cut the framework tag first.
- Pre-release: `v2.x.0-beta.N` / `v2.x.0-rc.N` and `remilia-v2.x.y-beta.N` / `-rc.N`. RCs do not
  update `latest` or the Docker `latest` tag.
- `--version`, `/health`, `/metrics` and startup logs expose both `distribution_version` and
  `framework_version`.
- `.goreleaser.yaml` builds `remilia`, `remilia-dlq`, `remilia-import` and `remilia-replay` from the root; the Docker
  image is `ghcr.io/komeidisanxian/remilia` (goreleaser `dockers_v2`). `release-framework.yml` only
  publishes framework release notes (no binaries/images); `release-distribution.yml` builds and
  publishes binaries/images.
- `CHANGELOG.md` uses one section per release; its heading carries both versions
  (`## remilia v2.x.y / framework v2.x.y`). The matching section is the GitHub Release body
  (`scripts/release-notes.mjs`).

## Milestones & labels

- Planning uses distribution milestones `remilia v2.x.0`; each description pins `Framework: v2.x.0`,
  the plugin set and the exit gate.
- Every issue gets `framework`, `distribution` or `plugin`; a feature issue may carry more than one.
- Acceptance gates and dependency ordering live in #243. Do not close a milestone with open bugs or
  unverified fixes: every closed bug needs a linked regression test.

## Conventions

- Commit messages, PR titles, and release notes are English. Code comments and user docs are Chinese.
- `CHANGELOG.md` gets a detailed Chinese entry per release; the matching section is also the GitHub
  Release body (`scripts/release-notes.mjs`).
- Release assets are attested with `actions/attest@v4`; `id-token: write` and `attestations: write`
  must stay granted in `release-distribution.yml`. Operators follow
  `docs/04-operations/RELEASE_RUNBOOK.md`.
- JSON goes through `internal/jsonx` (Go 1.27 `encoding/json/v2`). Do not import `encoding/json`:
  v1/v2 differ on `omitempty`, duplicate keys, nil slices/maps, `[N]byte`, durations, and case folding.
  `omitempty` on bool/number fields is `omitzero` here — deliberate v2 semantics.
- Native plugins are trusted/in-process; no mutable package-level state. Factories return fresh
  descriptors; per-account state goes through `state.Store` (scoped per account).
- `v2/config.yaml` and `config.v2.yaml` are gitignored; never point v2 data dirs at a v1 `data/`.
- Gitignored, don't commit: `config.yaml`, `config.v2.yaml`, `data/`, `logs/`, `profiles/`, `site/`,
  `MEMORY.md` (local-only agent notebook).
- Line endings are pinned to LF by `.gitattributes` (`*.bat`/`*.cmd` keep CRLF).

## Migration notes

- v1 → v2 is per-account; one account must never run on v1 and v2 simultaneously.
- v1 plugin compatibility is intentionally not provided; port to v2 `plugin.Factory`/`Descriptor`.
- `docs/notes/34–37` describe the pre-promotion layout (`v2/` subdirectory); user guides use root paths.
- Platform status: OneBot (reverse/forward/http_post), Telegram, Milky, Satori, Discord, QQ official (webhook/WS gateway), WeChat (webhook/long connection), Terminal.
  Transport capabilities/media declarations exist; cursor commit and full media upload are still tracked in #126.
