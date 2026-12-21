# Contributing to QuMine Server

Run one Minecraft server per container. The agent prepares the selected Java or native runtime, supervises the game, serves the management API and preserves the world. Keep it usable without Kubernetes.

## Choose a starting point

For installation and gameplay help, [join the QuMine Discord](https://discord.gg/BaHJGws575) and post in **support** with the **Server** tag. Include your server software, game version and the step where you got stuck. Remove tokens, private URLs and player details first.

- [Report a bug](https://github.com/qumine/server/issues/new?template=bug.yml) with a minimal, reproducible example.
- [Suggest a feature](https://github.com/qumine/server/issues/new?template=feature.yml) by describing the task you want to accomplish.
- [Report a documentation problem](https://github.com/qumine/server/issues/new?template=documentation.yml) with the page, section and confusing step.
- [Report a security concern privately](SECURITY.md).

For API, storage format or deployment changes, an issue is a good place to discuss compatibility before coding. Small corrections can go straight into a pull request.

## Set up a checkout

Use Go 1.27.5 or later, Make, Helm 3.8+ and [golangci-lint v2.16.0](https://github.com/golangci/golangci-lint/releases/tag/v2.16.0). Docker is required for image builds. Run the commands from the repository root.

```sh
git clone https://github.com/qumine/server.git
cd server
git switch -c my-change
go mod download
```

See [runtime configuration](docs/runtime.md#run), [loader compatibility](docs/content.md#mods-and-modpacks) and [image smoke tests](docs/development.md#tests).

## Test your changes

[Server CI](docs/ci.md) runs the same quality and race checks for pull requests and merge groups. GitHub Actions also checks both Linux architectures against the Go advisory database.

### Which tests should stay?

Show how you verified the change. A reproduction command, a before-and-after observation or a temporary test can be enough for a narrow fix. Keep a permanent case when it catches a realistic failure the existing checks miss and the impact would justify fixing it promptly.

Keep regressions for startup, save and shutdown order, existing worlds, access decisions, loader compatibility, archive limits and the agent API. Use small fixtures for parsing. Launch a fake server only for behavior that depends on a running process.

Extend an existing case at the simplest layer that exposes the failure. Before removing a test, identify where each important outcome is still checked. Use a completion signal or a controlled clock for asynchronous work.

### Running checks

To check one behavior quickly, run a focused test.

```sh
go test -race ./agent -run TestStatusAcrossServerExit
```

For a change to game configuration or startup, start with these packages.

```sh
go test ./agent ./config ./setup ./addons ./modpack/...
```

Use temporary directories and fake server processes for normal tests. Run `make fuzz FUZZTIME=30s` for parser changes. The [smoke suite](docs/development.md#tests) is separate and requires suitable local images.

Format changed Go files with `gofmt` and run the checks relevant to your change. CI runs the full suite. To reproduce all the local checks, use the commands below.

```sh
go mod tidy -diff
go mod verify
make lint verify vet server-build chart
make test
```

`make test` uses the Go race detector and fixtures. `make chart` renders for Kubernetes 1.35, 1.36 and 1.37 and checks that Helm rejects 1.34. `make chart` checks the EULA gate and all [release image tags](catalog/release.txt), then parses the rendered runtime configuration with the agent's own reader. A real server image and external downloads are only needed for image or smoke tests.

## Local images

Use a temporary data directory. Keep customer worlds, real server configs and private download URLs out of fixtures. The catalog build pushes images. Use a disposable local registry for publishing tests.

```sh
make server-image RUNTIME=java25 SERVER_IMAGE=qumine/server:dev
```

The build creates `qumine/server:dev` without downloading Minecraft. See [the runtime table](docs/helm.md#software-and-versions) for other values of `RUNTIME`. To change an upstream build or loader, [refresh its pin](docs/maintenance.md#prepare-a-version). With kind, use `kind load docker-image qumine/server:dev`. With minikube, use `minikube image load qumine/server:dev`. Clusters that share your Docker image store can use the image directly.

Read the [Minecraft EULA](https://aka.ms/MinecraftEULA) first. Only run the install command if you accept it. Then [connect to the server](docs/quickstart.md#join-your-world).

```sh
helm upgrade --install survival charts/server \
  -n games --create-namespace \
  --set image.repository=qumine/server \
  --set image.tag=dev \
  --set eulaAccepted=true
```

## Commits and pull request titles

Use [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/) for **every commit in a pull request** and for the **PR title**. Start with a lowercase type, an optional scope in parentheses and a short description of the change. For example, a PR titled `fix(server): preserve world data during shutdown` might contain the following two commits.

- `fix(helm): wait for the final save`
- `docs(helm): explain the shutdown grace period`

Use `!` before the colon for a breaking change, such as `feat(api)!: remove the deprecated status field`. Explain the impact and migration in the PR.

Prefer small commits that each build, pass their relevant tests and can be reverted independently. Keep a fix with its regression test and include generated files with their source change. Split unrelated work into separate PRs.

Server uses squash merges only. The PR title becomes the default commit subject on `main`, so describe the overall result. Check the title again before merging, including on automated PRs.

### DCO sign-off

Read the [Developer Certificate of Origin](https://developercertificate.org/) (DCO). By signing off, you certify that you have the right to submit the contribution under the project's license. Sign off each commit you author, even when the PR will be squash-merged.

```sh
git commit -s -m "docs(helm): explain the shutdown grace period"
git log -1 --format=%B
```

Check that the `Signed-off-by` trailer matches your commit author name and email. Both appear in the public history. Lowercase `-s` adds the trailer using your Git committer identity. Uppercase `-S` creates a cryptographic signature. Use `git commit -sS` for both.

If you forgot the trailer on your own latest commit, use `git commit --amend --no-edit --signoff` before pushing. If the commit is already public, coordinate with collaborators before rewriting a shared branch. Never sign off for someone else.

## Open a pull request

Keep one behavior change per pull request. Link any related issue, explain the user-visible result and include your verification steps. Identify the Minecraft version, distribution, loader and platform. Say which tests used fixtures or real images. For config changes, describe the next restart of an existing world.

Update [the reference](docs/reference.md) and [chart guide](docs/helm.md) when applicable. Add a short entry under [Unreleased](CHANGELOG.md#unreleased) for user-facing changes. Keep examples free of private data.

CI runs race-enabled tests, formatting and packaging checks, dependency integrity checks and component-specific safeguards. Dependabot proposes dependency updates separately. [Release steps](docs/maintenance.md) are for maintainers.
