# Server CI and merge queue

| Workflow | Runs for | Jobs |
| --- | --- | --- |
| [Pull Request](../.github/workflows/pull-request.yml) | Pull requests and merge groups | `Lint`, `Test`, `Build`, `Docs` |
| [Dev Release](../.github/workflows/dev-release.yml) | Pushes to `main` and manual runs | `Checks`, `Publish`, `Publish Docs`, `Test Servers` |
| [Release](../.github/workflows/release.yml) | Version tags and their manual approval | `Checks`, `Rehearse`, `Publish`, `Announce` |

`Checks` repeats the four pull request jobs before anything is published. `Test Servers` starts real Minecraft servers and runs only on request.

## Required checks

All four checks run on every pull request, whatever files it changes. The merge queue runs them again on the combined result with the current branch.

| Check | What it covers |
| --- | --- |
| `Lint` | Pinned actions and images, verified modules, workflow and Go lint, vet, and Go security advisories for Linux amd64 and arm64 |
| `Test` | The full test suite with the race detector, without cached results |
| `Build` | All command-line tools, the Helm charts and the release scripts |
| `Docs` | The [documentation site](../site/README.md) with its internal links and heading anchors |

[Run the checks locally](../CONTRIBUTING.md#test-your-changes) before you push, and [sign off](../CONTRIBUTING.md#dco-sign-off) each commit. Maintainers can look up the [repository settings](maintenance.md#repository-checks).
