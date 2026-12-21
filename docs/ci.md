# Server CI and merge queue

Every pull request and every merge group runs the same two checks in parallel. Neither required workflow uses a path filter. The queue checks the proposed combined change against the current branch, even when the PR already passed.

| Expected GitHub Actions check | Work |
| --- | --- |
| `quality / Quality and integrity` | Action and image pins, clean module verification, workflow and Go lint, module metadata, vet, all CLI builds, Helm checks and Go advisories for Linux amd64 and arm64 |
| `Runtime tests` | Full fixture suite with the race detector and test result caching disabled |

For local commands see [contributor checks](../CONTRIBUTING.md#test-your-changes). Follow the [DCO instructions](../CONTRIBUTING.md#dco-sign-off) for each commit.

The [documentation workflow](../.github/workflows/pages.yml) runs when site inputs change. The [site build](../site/README.md) checks local links and heading anchors across the guides and both charts.

<a id="contributions-and-publishing"></a><a id="enable-the-queue-after-publication"></a>
See the [repository maintenance guide](maintenance.md#repository-checks) for repository settings.
