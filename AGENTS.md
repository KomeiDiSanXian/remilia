# AGENTS.md

Remilia: Go 1.27 multi-platform bot runtime. `master` contains **v2 only** and the module is
`github.com/KomeiDiSanXian/remilia/v2` (Go major-version semantics, tags `v2.x.y`).
v1 is frozen on the `v1-archived` branch; do not add features to it.

## Layout

- `cmd/remilia` — node/all-in-one entrypoint; configuration lives in `config.example.yaml`.
- `cmd/remilia-dlq` — Redis outbox dead-letter list/requeue CLI.
- `identity/`, `event/`, `effect/`, `transport/`, `spool/`, `lease/`, `state/`, `runtime/` — runtime core.
- `engine/`, `command/`, `fsm/`, `scheduler/`, `middleware/`, `permission` — bot feature layer.
- `plugin/` — Manifest/Registry/Scope/Host; `builtin/` — framework-shipped plugins.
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
- Release: `.goreleaser.yaml` builds `remilia` + `remilia-dlq` from the root; tags are `v2.x.y`.
  The Docker image is `ghcr.io/komeidisanxian/remilia` (goreleaser `dockers_v2`).

## Conventions

- Commit messages, PR titles, and release notes are English. Code comments and user docs are Chinese.
- `CHANGELOG.md` gets a detailed Chinese entry per release; the `vX.Y.Z` section is also the GitHub
  Release body (`scripts/release-notes.mjs`).
- Release assets are attested with `actions/attest@v4`; `id-token: write` and `attestations: write`
  must stay granted in `release.yml`.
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
- Platform status: OneBot (reverse/forward/http_post), Telegram, Milky, Satori, Discord, QQ official (webhook), WeChat (webhook), Terminal.
  Transport capabilities/media declarations exist; cursor commit and full media upload are still tracked in #126.
