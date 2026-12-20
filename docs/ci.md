# Server CI and merge queue

Every pull request and every merge group runs the same two checks in parallel. Neither required workflow uses a path filter. The queue checks the proposed combined change against the current branch, even when the PR already passed.

| Expected GitHub Actions check | Work |
| --- | --- |
| `quality / Quality and integrity` | Action and image pins, clean module verification, workflow and Go lint, module metadata, vet, all CLI builds, Helm checks and Go advisories for Linux amd64 and arm64 |
| `Runtime tests` | Full fixture suite with the race detector and test result caching disabled |

Only a new run for the same PR cancels an in-progress run. The test job disables the race detector's one-second sleep at process exit. Go still performs race detection. The two jobs have separate build caches. PRs, merge groups and tags only restore them. Successful main pushes and manual runs on main can save a new cache. Quality downloads and verifies the application modules into a clean directory before restoring caches, then uses that same directory for the rest of the checks. The release publisher uses a fresh checkout without a Go cache.

For local commands see [contributor checks](../CONTRIBUTING.md#test-your-changes). The release workflow runs both checks on the tag. It packages the checked chart in the publishing job without repeating its validation. See [release procedure](releases.md).

The [documentation workflow](../.github/workflows/pages.yml) runs only when site inputs change. Keep it optional in the queue. The [site build](../site/README.md) checks links and heading anchors across the published guides and both charts.

## Contributions and publishing

Install the [DCO App](https://github.com/apps/dco) for the repository and verify it reports on pull requests. Keep the [sign-off requirement](../CONTRIBUTING.md#dco-sign-off) separate from SSH release signatures. The two required merge-group checks above come from GitHub Actions. Do not require an additional check on the queue until it also reports for merge groups.

| Event | Result |
| --- | --- |
| PR or merge group | Read-only checks. Pages also builds on relevant PRs. |
| Main update | Pages deploys on documentation changes. The optional [development image](releases.md#development-image) refreshes on runtime changes. |
| Signed version tag | Verify the signer, source commit and chart versions. Rehearse the six builds without pushing. |
| Approved release dispatch on the tag | Recheck the SHA and signature, publish verified artifacts and attestations, then optionally notify Discord. |

## Enable the queue after publication

1. Leave `SERVER_MERGE_QUEUE` unset while direct pushes are possible. Confirm that [GitHub supports merge queues](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/configuring-pull-request-merges/managing-a-merge-queue) for this repository. Keep Actions read-only by default, disable PR approval by Actions and require full-length action pins. Require workflow approval for external contributors. Keep secrets out of PR checks and caches.
2. Run a PR and confirm the exact check names above. Allow squash merges only, using the PR title. Enable automatic deletion of merged branches. Protect `main` from deletion and force pushes, require linear history, PRs and resolved review threads. Require both observed checks from the GitHub Actions app. Leave strict up-to-date checks off because the queue tests the combined change.
3. Require the squash merge queue with no routine bypass. Start with one concurrent build, groups of one to five, no minimum wait, all entries green, and a 40-minute timeout. Increase concurrency only if waiting time justifies the extra builds. Enable auto-merge if desired.
4. Verify a failing group cannot land, a successful group reports both checks on its own SHA, and direct pushes are blocked. Then set the repository Actions variable `SERVER_MERGE_QUEUE=true`. Branch protection alone does not demonstrate queue enforcement.
5. A normal merge now skips the extra main push jobs. [Cache refresh](../.github/workflows/refresh.yml) runs the checks once for changes to cache inputs on protected main. A manual CI run on main refreshes the default-branch caches too. [GitHub cache access rules](https://docs.github.com/en/actions/reference/workflows-and-actions/dependency-caching) limit reuse of PR caches.

Before relaxing the ruleset or permitting direct pushes, unset the variable and run CI manually on main. Before making the repository public, review existing history and Actions logs. Enable GitHub private vulnerability reporting once public and restrict creation, updates and deletion of release tags to the release process.
