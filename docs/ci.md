# Server CI and merge queue

Three workflows cover every change:

| Workflow | Runs for | Jobs |
| --- | --- | --- |
| [Pull Request](../.github/workflows/pull-request.yml) | Pull requests and merge groups | `Lint`, `Test`, `Build`, `Docs` |
| [Dev Release](../.github/workflows/dev-release.yml) | Pushes to `main` and manual runs | `Checks`, `Publish`, `Publish Docs`, `Test Servers` |
| [Release](../.github/workflows/release.yml) | Version tags and their manual approval | `Checks`, `Rehearse`, `Publish`, `Announce` |

`Checks` repeats the four pull request jobs before anything is published. `Test Servers` starts real Minecraft servers and runs only on request.

## Required checks

Every pull request and every merge group runs the same four checks in parallel. None uses a path filter. The queue checks the proposed combined change against the current branch, even when the PR already passed.

| Check | Work |
| --- | --- |
| `Lint` | Action and image pins, clean module verification, workflow and Go lint, module metadata, vet and Go advisories for Linux amd64 and arm64 |
| `Test` | Full fixture suite with the race detector and test result caching disabled |
| `Build` | All CLI builds, Helm checks and release scripts |
| `Docs` | [Documentation site](../site/README.md), with local links and heading anchors across the guides and both charts |

For local commands see [contributor checks](../CONTRIBUTING.md#test-your-changes). Follow the [DCO instructions](../CONTRIBUTING.md#dco-sign-off) for each commit.

<a id="contributions-and-publishing"></a><a id="enable-the-queue-after-publication"></a>
See the [repository maintenance guide](maintenance.md#repository-checks) for repository settings.
