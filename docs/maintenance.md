# Releasing QuMine Server

See [development and smoke tests](development.md), [Bedrock provider qualification](bedrock-testing.md) and the [public verification guide](releases.md).

The [release workflow](../.github/workflows/release.yml) checks signed stable tags of the form `vMAJOR.MINOR.PATCH`. A tag push checks the release without publishing. Pull requests cannot publish. Publication requires a separate manual run on the tag with its approved commit SHA. It does not deploy to Kubernetes.

## Development image

The [main image workflow](../.github/workflows/main-image.yml) is opt-in. Set `SERVER_MAIN_IMAGE=true` only after confirming the public repository has write access to its GHCR package. Runtime changes on main or a manual run there build one development image, `ghcr.io/qumine/server:main`, using the Dockerfile default runtime (Java 25). It is for testing, has no matching stable chart and never updates `latest`. Stable releases cover all six runtimes.

## Prepare a version

Check for Temurin digest updates within each supported Java major before tagging, including the build JDK. Confirm the selected image indexes support both Linux amd64 and arm64. Review the pinned Docker frontend, BuildKit and QEMU images when upgrading release tooling.

Before rollout, confirm that every installation using live backups pins the correct object-store origin on its game Pods. For managed installations confirm the Operator projects the backup-specific pin into the agent Secret. Run a backup on a disposable server and verify the resulting archive. See [backup configuration](api.md#http-api).

1. Pick an unused version. Set `version` and `appVersion` in [Chart.yaml](../charts/server/Chart.yaml) to the same version without the leading `v`. Keep `appVersion` quoted.
2. Smoke-test the [quickstart](quickstart.md) and [chart guide](helm.md). Move the relevant [Unreleased](../CHANGELOG.md#unreleased) entries under a dated version heading. Leave a new Unreleased section at the top.
3. Run the [contributor checks](../CONTRIBUTING.md#test-your-changes). Review the chart in `bin/` and confirm that the default image matches the release.
4. Check [server ZIP imports](helm.md#bring-your-own-server-zip) using a disposable archive. Verify the chart mounts the input claim read-only in both the game Pod and the pre-upgrade Job. The Job must have no world volume. Check an unchanged restart and a missing managed file with the pack fixtures.
5. Merge the changes into `main`. Check the commit and passing CI before creating a tag.

The published game list is a set of tested defaults. Keep the [Java resolution and preview contract](compatibility.md) compatible with the paired operator. Review the generated `spec.javaRuntimes` under the deployment's catalog policy. Use `--upstream=false` for a restricted catalog. A new upstream selection does not require another published image.

Keep the default chart selection in [release.txt](../catalog/release.txt). Use one line per game and pin upstream builds and loaders. When adding or changing a pin, refresh that entry in [versions.json](../charts/server/versions.json) from the repository root. For example, the following command prepares one Fabric installation in a disposable Docker container. It never starts Minecraft or pushes an image.

```sh
go run ./cmd/catalog lock fabric:26.4@0.20.1
make chart
```

The lock records the resolved URLs, checksums, Java version, world data version and a digest of the prepared installation. Review the diff and run [cold and warm smoke tests](development.md#tests) for the changed target. For a removal, delete both its target and its manifest entry. Changing how the installer writes files may require regenerating affected pins. Use `xargs go run ./cmd/catalog lock < catalog/release.txt` to rebuild the complete set. Normal publishing consumes the reviewed manifest as-is.

Native binaries and Purpur builds have explicit SHA-256 pins in [pinned.go](../dist/pinned.go). Check both Pumpkin architectures when updating a pin. Bedrock requires amd64. To check upstream metadata without preparing games, run `xargs go run ./cmd/catalog resolve < catalog/release.txt`.

For a full image rehearsal use a throwaway registry, a **new** catalog output path and the [catalog builder](development.md#catalog). It pushes images. Use the [image tests](development.md#tests) only with explicit EULA acceptance.

The [release notes generator](../hack/release-notes.py) groups squash titles since the previous published stable version in this branch’s history. Tags used only for rehearsals do not cut off the changelog. Use a breaking-change marker such as `fix(config)!:` when migration is needed. Review the generated notes in the rehearsal summary.

## Trust release signers

Set the `RELEASE_SIGNERS` repository Actions variable to the approved SSH public keys, one OpenSSH allowed-signers line per signer. Use the form `maintainer namespaces="git" ssh-ed25519 PUBLIC_KEY_BASE64` and verify fingerprints independently. An empty list blocks release tags. Keep private keys out of the repository. Run `bash hack/check-release-test.sh` to exercise the checks locally.

## Publish

Publish one release at a time. The shared publishing job serializes updates to both latest aliases. GitHub keeps one pending publisher and can replace it if another tag arrives.

After release approval, read the version from the reviewed checkout, create a signed tag and push that tag alone.

```sh
version=$(awk '$1 == "version:" {print $2}' charts/server/Chart.yaml)
(
  set -eu
  signers=$(mktemp)
  trap 'rm -f "$signers"' EXIT
  gh variable get RELEASE_SIGNERS -R qumine/server > "$signers"
  git -c gpg.format=ssh tag -s "v$version" -m "QuMine Server $version"
  git -c gpg.ssh.allowedSignersFile="$signers" verify-tag "v$version"
  git push origin "refs/tags/v$version"
)
```

Run the workflow without an approval input on main for a build-only rehearsal. A tag push also builds all six runtimes without uploading them. Wait for the read-only tag checks to pass. Compare the full commit SHA with the reviewed checkout before approving publication. A maintainer with write access can then dispatch the workflow on that tag.

```sh
gh workflow run release.yml -R qumine/server --ref "v$version" \
  -f approved_commit="$(git rev-parse HEAD)"
```

The workflow reruns [both CI checks](ci.md) on the tag, verifies the signature and approved commit, checks that the tag is on the history of `main` and compares it with both chart versions. The stable publish job runs only on the public repository. It requests write access to contents and packages and uses GitHub OIDC to create provenance attestations. The dispatch is an explicit approval by a maintainer with write access. It does not enforce a second approver. GitHub Actions needs permission to publish both GHCR packages. Check the repository link and package access if those names already exist.

The workflow runs the catalog builder for Linux amd64 and arm64 with BuildKit SBOMs enabled for each platform. Each image tag includes the QuMine version. The six tags use `<runtime>-v<appVersion>` for `java8`, `java11`, `java17`, `java21`, `java25` and `native`. Entries using the same runtime share an image digest. The GitHub release contains `catalog.yaml`, the chart, `images.txt` and `checksums.txt`. The image list pairs each versioned tag with its verified multi-platform registry digest. The operator consumes the digest references in the catalog. The release stays in draft until the workflow pushes the Helm package to GitHub Container Registry, pulls it back and verifies that the downloaded archive matches the original byte for byte.

## Verify delivery

Run the [public verification steps](releases.md#verify-delivery) and test registry access from a clean client.

Before the first image push, the workflow checks that all six versioned runtime tags are unused. If an upload stops before draft creation, the workflow cannot resume a partial image build. An existing tag or an inconclusive registry check stops the build. Inspect GHCR before retrying and use a new version if any images were published.

If publication stops after the draft upload, inspect the draft and registry, then rerun **Release** on the same signed tag with the same approved commit. The workflow verifies the attested checksums, compares the six live indexes with the draft and resumes attestations without rebuilding the images or chart. It retries temporary Helm failures and reuses an existing chart only after checking its manifest and downloading the exact archive.

Stop and investigate incomplete drafts, digest conflicts or a release that is already public. For changed contents, use a new version and leave previous tags and digests intact. The [v0.2.0 verification steps](releases.md) explain that release’s separate chart provenance.

## Discord announcements

[Discord release announcement](../.github/workflows/discord.yml) runs after
the approved publication succeeds. It checks that GitHub lists the exact
tag as published and stable, then sends the first three changelog bullets and
a link to all notes. Rehearsals and drafts never announce a release.

With no webhook configured, published releases skip delivery. Set the repository Actions secret `DISCORD_RELEASE_WEBHOOK` to the channel's
Discord webhook URL without a query string or a `/github` suffix. The optional
Actions variable `DISCORD_RELEASES_ROLE_ID` is the numeric ID of the opt-in
role. Only that role can be mentioned, subject to Discord permissions.

For one silent test, run **Discord release announcement** from **Actions**
on `main`. The card is labeled as a test and never mentions the role. It
does not create a tag or release. Check the delivery step for confirmation.
A failed announcement does not invalidate a published release. Check Discord
before retrying a failed delivery to avoid duplicates.

## Repository checks

Keep the [DCO App](https://github.com/apps/dco) active on pull requests. Require both [CI checks](ci.md) on merge groups. Before enabling SERVER_MERGE_QUEUE, verify that direct pushes are blocked and failed groups cannot merge. Leave it unset when permitting direct pushes. Use the [cache refresh workflow](../.github/workflows/refresh.yml) for protected main. Restrict release tag changes, keep private vulnerability reporting enabled and review package permissions before publication.
