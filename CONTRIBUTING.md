# Contributing to QuMine Server

QuMine Server runs one Minecraft server per container. An agent prepares the game, supervises it, serves the management API and protects the world. It must keep working without Kubernetes.

## Choose a starting point

For help with an installation or the game, [join the QuMine Discord](https://discord.gg/BaHJGws575) and post in **support** with the **Server** tag. Name your server software, the game version and the step where you got stuck.

- [Report a bug](https://github.com/qumine/server/issues/new?template=bug.yml) with a small example that reproduces it.
- [Suggest a feature](https://github.com/qumine/server/issues/new?template=feature.yml) and describe what you want to get done.
- [Report a documentation problem](https://github.com/qumine/server/issues/new?template=documentation.yml) with the page, the section and the confusing step.
- [Report a security concern privately](SECURITY.md).

Remove tokens, private URLs and player details from everything you post.

Small corrections can go straight into a pull request. For changes to the API, a storage format or the deployment, an issue is a good place to discuss compatibility before you start.

## Set up a checkout

You need Go 1.27.5 or later, Make, Helm 3.8+ and [golangci-lint v2.16.0](https://github.com/golangci/golangci-lint/releases/tag/v2.16.0), and Docker to build images. Run all commands from the repository root.

```sh
git clone https://github.com/qumine/server.git
cd server
git switch -c my-change
go mod download
```

Use a temporary data directory. Keep real worlds, server configurations and private download URLs out of fixtures. To try your change in a cluster, [build and install from source](docs/quickstart.md#from-source), with `helm upgrade --install` for repeated runs. The [catalog build](docs/development.md#catalog) pushes images, so test it with a disposable local registry.

Good places to start reading are the [runtime configuration](docs/runtime.md#run), [loader compatibility](docs/content.md#mods-and-modpacks) and [development notes](docs/development.md).

## Test your changes

[CI](docs/ci.md) runs the same checks for pull requests and merge groups.

### Which tests should stay?

Show how you verified the change. For a narrow fix, a command that reproduces the problem, a before-and-after observation or a temporary test can be enough. Add a permanent test if it catches a realistic failure that the existing checks miss and that you would want to fix right away.

Keep regression tests for startup, the order of saving and shutdown, existing worlds, access decisions, loader compatibility, archive limits and the agent API. Use small fixtures for parsing. Start a fake server only for behavior that depends on a running process.

Extend an existing test at the simplest layer that shows the failure. Before you remove a test, find out where each important outcome is still checked. For asynchronous work, wait for a signal or control the clock.

### Running checks

Run a focused test while you work. For changes to game configuration or startup, start with these packages.

```sh
go test -race ./agent -run TestStatusAcrossServerExit
go test ./agent ./config ./setup ./addons ./modpack/...
```

Format changed Go files with `gofmt`. These commands run all local checks.

```sh
go mod verify
make lint verify vet server-build chart
make test
```

- `make test` uses fixtures, fake server processes and the race detector.
- `make chart` renders the chart for Kubernetes 1.35, 1.36 and 1.37 and checks that Helm rejects 1.34. It checks the EULA gate and every [release image tag](catalog/release.txt), and reads the rendered configuration with the agent's own parser.
- `make fuzz FUZZTIME=30s` is for parser changes.
- The [smoke tests](docs/development.md#tests) are separate. They need local images and start real servers.

In CI, `Lint` also checks both Linux architectures against the Go advisory database. To change an upstream build or loader, [refresh its pin](docs/maintenance.md#prepare-a-version).

## Commits and pull request titles

Use [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/) for **every commit in a pull request** and for the **PR title**: a lowercase type, an optional scope in parentheses and a short description. A PR titled `fix(server): preserve world data during shutdown` might contain these commits.

- `fix(helm): wait for the final save`
- `docs(helm): explain the shutdown grace period`

Mark a breaking change with `!` before the colon, such as `feat(api)!: remove the deprecated status field`, and explain the impact and migration in the PR.

Prefer small commits that build, pass their tests and can be reverted on their own. Keep a fix with its regression test and generated files with their source. Put unrelated work into separate PRs.

We only squash-merge. The PR title becomes the commit subject on `main`, so it should describe the overall result. Check it again before you merge, also on automated PRs.

### DCO sign-off

Sign off each commit you author, even though the PR is squash-merged. With it you certify, under the [Developer Certificate of Origin](https://developercertificate.org/) (DCO), that you have the right to submit the work under the project's license.

```sh
git commit -s -m "docs(helm): explain the shutdown grace period"
git log -1 --format=%B
```

The `Signed-off-by` line must match your commit's author name and email. Both are public. Lowercase `-s` adds that line from your Git identity. Uppercase `-S` creates a cryptographic signature instead, and `git commit -sS` does both.

If you forgot it on your latest commit, run `git commit --amend --no-edit --signoff` before you push. If the commit is already public, talk to your collaborators before you rewrite a shared branch. Never sign off for someone else.

## Open a pull request

Keep it to one change in behavior. Link the related issue, explain what users will notice and how you verified it. Name the Minecraft version, distribution, loader and platform, and say which tests used fixtures and which a real image. For configuration changes, describe what happens to an existing world at the next restart.

Update the [reference](docs/reference.md) and the [chart guide](docs/helm.md) if they are affected. Add a short entry under [Unreleased](CHANGELOG.md#unreleased) for changes users will notice.
