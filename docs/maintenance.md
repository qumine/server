# Releasing QuMine Server

A signed tag of the form `vMAJOR.MINOR.PATCH` starts a rehearsal that publishes nothing. To publish, a maintainer runs the [release workflow](../.github/workflows/release.yml) again on that tag and approves its commit. Pull requests cannot publish, and nothing is deployed to Kubernetes.

See also [development and smoke tests](development.md), the [Bedrock provider test](bedrock-testing.md) and [how users verify a release](releases.md).

## Development image

[Dev Release](../.github/workflows/dev-release.yml) can publish `ghcr.io/qumine/server:main` from every push to `main` that passes its checks, or from a manual run. It uses the Dockerfile's default runtime, Java 25. The image is for testing. It has no matching chart and never updates `latest`.

This is off by default. Set the repository variable `SERVER_MAIN_IMAGE=true` once the public repository has write access to its GHCR package.

## Prepare a version

1. Pick an unused version. Set `version` and `appVersion` in [Chart.yaml](../charts/server/Chart.yaml) to it, without the `v`. Keep `appVersion` in quotes.
2. Update the pinned images. Check for new Temurin digests for every supported Java version, including the build JDK, and confirm that the images support Linux amd64 and arm64. If you update the release tooling, review the pinned Docker frontend and BuildKit images too.
3. Move the [Unreleased](../CHANGELOG.md#unreleased) entries under a dated version heading and leave an empty Unreleased section at the top.
4. Run the [contributor checks](../CONTRIBUTING.md#test-your-changes). Look through the chart in `bin/` and confirm that its default image matches the release.
5. Try the [quickstart](quickstart.md) and the [chart guide](helm.md).
6. Test a [server ZIP](helm.md#bring-your-own-server-zip) with an archive you can throw away. The game Pod and the upgrade check must mount the input claim read-only, and the check must have no world volume. Use the pack fixtures to test an unchanged restart and a missing managed file.
7. Test a live backup on a disposable server and verify the archive. Before the rollout, every installation with live backups needs the right [upload origin](api.md#uploads) on its game Pods. For managed servers, confirm that Operator puts the backup's UID and origin into the agent Secret.
8. Merge into `main` and wait for CI before you create a tag.

### Game versions

The published games are tested defaults. Servers can select [other Java versions](compatibility.md) without a new image, so keep that behavior and the preview compatible with the matching Operator release. Review the generated `spec.javaRuntimes` against the catalog policy of your deployments. `--upstream=false` builds a restricted catalog.

[release.txt](../catalog/release.txt) has one line per game with its pinned build or loader, and [versions.json](../charts/server/versions.json) the matching installation. To add or change one, edit the line and refresh its entry from the repository root. This prepares a Fabric installation in a disposable Docker container, without starting Minecraft or pushing an image.

```sh
go run ./cmd/catalog lock fabric:26.4@0.20.1
make chart
```

The entry records the URLs, checksums, Java version, world data version and a digest of the installation. Review the diff and run the [first-start and restart tests](development.md#tests) for that game. To remove a game, delete both its line and its entry.

If you change how an installer writes files, the affected entries may need new digests. `xargs go run ./cmd/catalog lock < catalog/release.txt` rebuilds all of them. `xargs go run ./cmd/catalog resolve < catalog/release.txt` only checks upstream metadata. A release uses the reviewed file as it is.

Native servers and Purpur builds have their SHA-256 in [pinned.go](../dist/pinned.go). Check both Pumpkin architectures when you change one. Bedrock is amd64 only.

### Rehearse the images

To rehearse the full image build, use the [catalog builder](development.md#catalog) with a throwaway registry and a **new** output file. It pushes images. The [smoke tests](development.md#tests) need your acceptance of the EULA.

The [release notes](../hack/release-notes.py) group the squash titles since the last published stable version. Tags that were only rehearsed don't count. Mark a change that needs a migration as breaking, such as `fix(config)!:`. Review the notes in the rehearsal's summary.

## Trust release signers

The repository variable `RELEASE_SIGNERS` lists the SSH public keys that may sign releases, one per line in OpenSSH's allowed-signers format: `maintainer namespaces="git" ssh-ed25519 PUBLIC_KEY_BASE64`. Verify the fingerprints yourself. An empty list blocks release tags. Never put private keys in the repository. `bash hack/check-release-test.sh` tests the check locally.

## Publish

Publish one release at a time. Publishing jobs run one after another, but GitHub keeps only one waiting and can replace it when another tag arrives.

You can rehearse the build without a tag by running the workflow on `main` without an approval. Once the release is approved, create the signed tag from the reviewed checkout and push only that tag.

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

The tag push builds all six runtimes without uploading them. Wait for it to pass and compare its full commit SHA with your reviewed checkout. Then approve the publication. This takes write access, and the workflow does not ask for a second person.

```sh
gh workflow run release.yml -R qumine/server --ref "v$version" \
  -f approved_commit="$(git rev-parse HEAD)"
```

The workflow then:

1. Repeats the [required checks](ci.md#required-checks), and checks the signature, the approved commit, both chart versions and that the tag is in the history of `main`.
2. Checks that the six image tags `<runtime>-v<appVersion>` are unused, then builds and pushes them for Linux amd64 and arm64 with an SBOM for each platform.
3. Creates a draft release with `catalog.yaml`, the chart, `images.txt` and `checksums.txt`, and attests the provenance of the files and images. `images.txt` pairs each image tag with its digest.
4. Pushes the chart, downloads it again and compares it byte for byte. Only then does it publish the release and update the `latest` tags.

GitHub Actions needs permission to publish both GHCR packages. If the packages already exist, check that they are linked to this repository.

## Verify delivery

Follow the [public verification steps](releases.md#verify-delivery) and test registry access from a computer that is not signed in.

**If the run stopped before the draft existed**, it cannot continue. An image tag that exists, or a registry check without a clear answer, stops the next build. Look at GHCR first, and use a new version if any image was published.

**If it stopped after the draft was uploaded**, look at the draft and the registry, then run **Release** again on the same tag with the same approved commit. It verifies the attested checksums, compares the six images with the draft and continues without rebuilding. It reuses a chart that is already in the registry only if it matches exactly.

Stop and investigate an incomplete draft, digests that differ or a release that is already public. Never change a published tag or digest. Use a new version instead.

## Discord announcements

After a release is published, the **Announce** job posts the first three points of its notes and a link to the rest. Rehearsals and drafts are never announced.

Set the repository secret `DISCORD_RELEASE_WEBHOOK` to the channel's webhook URL, without a query string or a `/github` suffix. Without it, nothing is posted. The optional variable `DISCORD_RELEASES_ROLE_ID` is the numeric ID of the role to mention. No other role can be mentioned.

To test it, run **Release** from **Actions** on `main` with `test_announcement`. This posts a card marked as a test, mentions nobody and skips all other jobs. Check the delivery step for the result.

A failed announcement does not affect the release. Look at Discord before you retry, so you don't post twice.

## Repository checks

- Keep the [DCO App](https://github.com/apps/dco) active on pull requests.
- Require all four [checks](ci.md#required-checks) on merge groups. Verify that direct pushes are blocked and failed groups cannot merge.
- Restrict changes to release tags, keep private vulnerability reporting enabled and review package permissions before you publish.
