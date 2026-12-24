# Working on QuMine Server

Run one Minecraft server per container. The agent prepares the selected Java or native runtime, supervises the game, serves the management API and preserves the world. Keep it usable without Kubernetes.

## Start with the behavior

Read the [quickstart](docs/quickstart.md) and the nearest tests. Check `git status --short` and keep unrelated edits intact. This checkout is its own Go module. Build from its root without requiring a sibling repository or a parent Go workspace.

## Where to work

| Change | Start here | Important neighboring code |
|---|---|---|
| Process startup, shutdown and readiness | `agent/run.go`, `agent/prepare.go`, `agent/supervise.go` | `cmd/qumine-agent/`, `jvm/`, `ping/`, `console/` |
| Geyser and BlueMap sidecars | `sidecar/` | `dist/`, `cmd/qumine-agent/` |
| Config, plugins and mods | `config/`, `setup/`, `addons/`, `modpack/` | `access/`, `props/`, `api/runtime/v1/` |
| Management and files | `httpapi/`, `datadir/` | `api/agent/v1/` and its wire fixtures |
| World archives and backup jobs | `archive/`, `world/`, `backup/` | `agent/`, `test/smoke/` |
| Images and publishing | `dist/`, `cmd/fetch-server/`, `catalog/` | `cmd/catalog/`, Dockerfile, `charts/server/` |

For content changes, start with [modpacks](modpack/), [Bedrock packs](bedrock/) and the [standalone chart](docs/helm.md). A check Job must work without a data claim. Keep the first start, cached restart and restored world paths covered. Follow the [Bedrock acceptance test](docs/bedrock-testing.md#public-acceptance-test) before claiming public client support for a provider.

## Invariants

- Preserve an existing world and operator-managed files on restart. Test first boot and a second start against the same disposable directory. Never assume an empty volume.
- Keep the game behind the agent. Readiness requires a Java status ping or a valid Bedrock server card. Shutdown must preserve saves and finish or unwind in-flight backup work.
- Respect explicit EULA acceptance. A fixture or template check does not authorize starting a real Minecraft server.
- This repository owns the runtime and agent contracts. Treat JSON changes as an upgrade across independently deployed versions. Keep readers compatible, update fixtures deliberately and flag the operator snapshot for review.
- Use the catalog's digest for operator images. Check the [release targets](catalog/release.txt) against the [pinned installations](charts/server/versions.json) and the chart. `make chart` checks all targets against the shared runtime tags. A changed pin needs a fresh and a cached startup. Test a damaged cache when changing verification. The `dist/` directory is Go source, so keep it out of cleanup commands.

## Local work and data

Use a temporary data directory. Keep customer worlds, real server configs and private download URLs out of fixtures. The catalog build pushes images. Use a disposable local registry for publishing tests. Keep secrets out of diffs, logs and reports. Use the [private reporting guidance](SECURITY.md) for sensitive findings.

Regular development has no deployment step. Check the target before running a command that uses a live cluster, publishes an image or creates a Git tag. A version tag triggers a [read-only rehearsal](docs/maintenance.md). Publication requires a separate approval on the tag.

## Verify the change

Run the smallest relevant test while iterating. Report a reproduction or other evidence for every fix. Follow the [test selection guidance](CONTRIBUTING.md#which-tests-should-stay) before adding or requesting a permanent test. Name the regression and the gap in existing checks. Temporary proof can stay out of the commit.

Protect existing world data, save ordering, file boundaries, game formats and agent compatibility. Reuse a fixture or a running agent when checking another outcome of the same operation.

Start with the affected packages.

```sh
go test ./agent ./config ./setup ./addons ./modpack/...
go test ./httpapi ./archive ./backup ./world
go test ./api/... ./catalog ./dist
```

Use temporary directories and fake server processes for normal tests. Run `make fuzz FUZZTIME=30s` for parser changes. The [smoke suite](docs/development.md#tests) is separate and requires suitable local images.

CI runs the full suite. To reproduce it locally use Go 1.27.5 or later, Make, Helm 3.8+ and [golangci-lint v2.16.0](https://github.com/golangci/golangci-lint/releases/tag/v2.16.0).

```sh
go mod tidy -diff
go mod verify
make lint verify vet server-build chart
make test
```

`make test` uses the Go race detector and fixtures. `make chart` renders for Kubernetes 1.35, 1.36 and 1.37 and checks that Helm rejects 1.34. `make chart` checks the EULA gate and all [release image tags](catalog/release.txt), then parses the rendered runtime configuration with the agent's own reader. A real server image and external downloads are only needed for image or smoke tests.

## Release examples

Keep install commands independent of the QuMine release number. Omit `--version` for the latest stable OCI chart. Keep the default image tied to the chart's `appVersion` and preserve explicit overrides. Production examples should keep world versions and runtime digests reproducible.

## Commits and documentation

Follow the [commit and title conventions](CONTRIBUTING.md#commits-and-pull-request-titles) and [DCO guidance](CONTRIBUTING.md#dco-sign-off). Use Conventional Commits for each PR commit and the squash title. Prefer small changes that are independently testable and revertible. Keep a regression test with its fix.

Only add a contributor’s `Signed-off-by` trailer with their explicit authorization for that contribution. Check that each trailer matches its author. A verified SSH signature does not supply DCO sign-off.

Keep user guides in `docs/`, including the Helm and mirror guides. Link to the published guides from the repository and chart READMEs. Edit the source Markdown and leave generated Pages output out of Git. For documentation changes run the [site build and link checker](site/README.md) using Node.js 26.

## Finish

Keep the [chart guide](docs/helm.md), [reference](docs/reference.md) and [Unreleased notes](CHANGELOG.md#unreleased) consistent with changed behavior. Check `git diff --check`. Identify the Minecraft version, distribution, loader and platform. Say which tests used fixtures or real images. For config changes, describe the next restart of an existing world. Report checks that actually ran and anything still unverified.
