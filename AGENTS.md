# Working on QuMine Server

QuMine Server runs one Minecraft server per container. The agent prepares the Java or native runtime, supervises the game, serves the management API and preserves the world. It must keep working without Kubernetes.

## Start with the behavior

Read the [quickstart](docs/quickstart.md) and the nearest tests. Check `git status --short` and leave unrelated edits alone. This checkout is its own Go module and must build from its root, without a sibling repository or a parent Go workspace.

## Where to work

| Change | Start here | Related code |
|---|---|---|
| Process startup, shutdown and readiness | `agent/run.go`, `agent/prepare.go`, `agent/supervise.go` | `cmd/qumine-agent/`, `jvm/`, `ping/`, `console/` |
| Geyser and BlueMap sidecars | `sidecar/` | `dist/`, `cmd/qumine-agent/` |
| Config, plugins and mods | `config/`, `setup/`, `addons/`, `modpack/` | `access/`, `props/`, `api/runtime/v1/` |
| Management and files | `httpapi/`, `datadir/` | `api/agent/v1/` and its wire fixtures |
| World archives and backup jobs | `archive/`, `world/`, `backup/` | `agent/`, `test/smoke/` |
| Images and publishing | `dist/`, `cmd/fetch-server/`, `catalog/` | `cmd/catalog/`, Dockerfile, `charts/server/` |

For content changes, start with [modpacks](modpack/), [Bedrock packs](bedrock/) and the [standalone chart](docs/helm.md). A check Job must work without a data claim. Keep tests for the first start, a cached restart and a restored world. Run the [Bedrock acceptance test](docs/bedrock-testing.md#public-acceptance-test) before you claim that public clients work on a provider.

## Invariants

- Preserve an existing world and operator-managed files on restart. Never assume an empty volume. Test a first and a second start against the same disposable directory.
- Keep the game behind the agent. Readiness requires a Java status ping or a valid Bedrock server card. Shutdown must preserve saves and finish or unwind in-flight backup work.
- Respect explicit EULA acceptance. A fixture or template check does not authorize starting a real Minecraft server.
- This repository owns the runtime and agent contracts. Agents and Operator are upgraded separately, so keep JSON readers compatible. Update fixtures deliberately and flag Operator's copy of the types for review.
- Use the catalog's digest for operator images. Check the [release targets](catalog/release.txt) against the [pinned installations](charts/server/versions.json) and the chart. `make chart` checks every target against the image tags. Test a changed pin with a fresh and a cached start, and a change to verification with a damaged cache.
- `dist/` is Go source. Keep it out of cleanup commands.

## Local work and data

Use a temporary data directory. Keep customer worlds, real server configs and private download URLs out of fixtures, and secrets out of diffs, logs and reports. Report sensitive findings [privately](SECURITY.md).

Development needs no deployment. The catalog build pushes images, so use a disposable local registry for it. Check the target before you run anything that uses a live cluster, publishes an image or creates a Git tag. A version tag starts a [rehearsal](docs/maintenance.md) that publishes nothing. Publishing needs a separate approval on the tag.

## Verify the change

Show a reproduction or other evidence for every fix. Temporary proof can stay out of the commit. Before you add or request a permanent test, read [which tests should stay](CONTRIBUTING.md#which-tests-should-stay), and name the regression and the gap in the existing checks. The tests must keep protecting world data, the order of saves, file boundaries, game formats and agent compatibility. Reuse a fixture or a running agent to check another outcome of the same operation.

Run the smallest relevant test while you work, starting with the affected packages.

```sh
go test ./agent ./config ./setup ./addons ./modpack/...
go test ./httpapi ./archive ./backup ./world
go test ./api/... ./catalog ./dist
```

Normal tests use temporary directories and fake server processes. Run `make fuzz FUZZTIME=30s` for parser changes, and `bash hack/check-release-test.sh` and `bash hack/release-registry-test.sh` after you change `hack/`. The [smoke tests](docs/development.md#tests) are separate and need local images.

These commands run the Go and chart checks from [CI](docs/ci.md). See the [required tools](CONTRIBUTING.md#set-up-a-checkout) and [what each target checks](CONTRIBUTING.md#running-checks).

```sh
go mod verify
make lint verify vet server-build chart
make test
```

## Release examples

Leave the QuMine release number out of install commands: without `--version`, Helm installs the latest stable chart. Keep the default image tied to the chart's `appVersion` and preserve explicit overrides. Production examples should pin the game version and runtime digest.

## Commits and documentation

Follow the [commit and title conventions](CONTRIBUTING.md#commits-and-pull-request-titles) and the [DCO guidance](CONTRIBUTING.md#dco-sign-off). Only add a contributor's `Signed-off-by` trailer with their explicit authorization for that contribution, and check that it matches the author. A verified SSH signature is not a DCO sign-off.

User guides live in `docs/`, including the Helm and mirror guides. The repository and chart READMEs link to the published versions. Edit the Markdown source and leave generated site output out of Git. After documentation changes, run the [site build and link checker](site/README.md) with Node.js 26.

## Finish

Update the [chart guide](docs/helm.md), [reference](docs/reference.md) and [Unreleased notes](CHANGELOG.md#unreleased) to match changed behavior, and run `git diff --check`. Report which checks ran and what is still unverified. Name the Minecraft version, distribution, loader and platform, and say which tests used fixtures or real images. For config changes, describe the next restart of an existing world.
