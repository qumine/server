# Verify a QuMine Server release

Check the chart, catalog and runtime images of a [stable release](https://github.com/qumine/server/releases) before you deploy them. The [standalone chart](helm.md#choosing-a-release) uses the matching images by itself. QuMine Operator uses the image digests in the catalog.

## Verify delivery

You need Bash, shasum and a current GitHub CLI that is signed in. Start in an empty directory and set the release you want. This checks that the [release is immutable](https://docs.github.com/en/code-security/how-tos/secure-your-supply-chain/secure-your-dependencies/verify-release-integrity) and that the files match their checksums.

```sh
set -eu
repo=qumine/server
tag=v0.10.0
version=${tag#v}
gh release verify "$tag" -R "$repo"
gh release download "$tag" -R "$repo"
gh release verify-asset "$tag" checksums.txt -R "$repo"
shasum -a 256 -c checksums.txt
```

Then check the [build provenance](https://docs.github.com/en/actions/how-tos/secure-your-work/use-artifact-attestations/use-artifact-attestations) of the files, the six runtime images and the chart in the registry. Sign in to GHCR first. If you know the release's commit, also pass its full SHA with `--source-digest`.

```sh
verify_server() {
  gh attestation verify "$1" -R "$repo" \
    --signer-workflow "$repo/.github/workflows/release.yml" \
    --source-ref "refs/tags/$tag"
}
verify_server checksums.txt
verify_server catalog.yaml
verify_server images.txt
verify_server "qumine-server-$version.tgz"
while IFS=@ read -r image digest; do
  verify_server "oci://${image%:*}@$digest"
done < images.txt
chart=oci://ghcr.io/qumine/charts/qumine-server
verify_server "$chart:$version" # v0.2.0 needs the commands below instead
```

Stop if a check fails. Keep the verified chart and image digests with your deployment records. The chart archive's checksum and its digest in the registry are different values.

### The v0.2.0 chart

The [release run](https://github.com/qumine/server/actions/runs/50880428609) for v0.2.0 uploaded the chart but failed to tag it, so a recovery run on `main` did. For that release, you also need Helm. Replace the last command above with these. They check the recovery run and compare the chart in the registry with the release's archive.

```sh
digest=sha256:a1d04b8ce48c93b014ea0977c7bbcac09d719a6fe33eda3527b60d3d0fd27ebb
gh attestation verify "$chart@$digest" -R "$repo" \
  --signer-workflow "$repo/.github/workflows/recover-v0.2.0.yml" \
  --source-ref refs/heads/main
mkdir pulled
helm pull "$chart" --version "$version" --destination pulled >pull.log 2>&1
grep -Fx "Digest: $digest" pull.log
cmp "qumine-server-$version.tgz" "pulled/qumine-server-$version.tgz"
```

To pin this check to a commit, pass the recovery run's commit to `--source-digest`. Everything else in v0.2.0 comes from the signed tag at `da9b749fa7f817ec64624f143107859baef9ab40`.
