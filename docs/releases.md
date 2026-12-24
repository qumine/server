# Verify a QuMine Server release

Use the [stable release assets](https://github.com/qumine/server/releases) to verify the chart, catalog and runtime images before deployment. The catalog uses digest references for Operator. The [standalone chart](helm.md#choosing-a-release) selects the matching runtime by default.

## Verify delivery

Use Bash, shasum, a current authenticated GitHub CLI and a fresh directory. Replace the example version with the release you intend to use. Check [release immutability](https://docs.github.com/en/repositories/releasing-projects-on-github/verifying-the-integrity-of-a-release) first.

```sh
set -eu
repo=qumine/server
tag=v0.5.0
version=${tag#v}
gh release verify "$tag" -R "$repo"
gh release download "$tag" -R "$repo"
gh release verify-asset "$tag" checksums.txt -R "$repo"
shasum -a 256 -c checksums.txt
```

Then check [build provenance](https://docs.github.com/en/actions/how-tos/secure-your-work/use-artifact-attestations/use-artifact-attestations) for the files, the six runtime indexes and the Helm OCI manifest. Sign in to GHCR for OCI verification. The chart archive checksum and OCI manifest digest are different. For a known commit, also pass `--source-digest` with its full SHA.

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
if [ "$tag" = v0.2.0 ]; then
  digest=sha256:a1d04b8ce48c93b014ea0977c7bbcac09d719a6fe33eda3527b60d3d0fd27ebb
  gh attestation verify "$chart@$digest" -R "$repo" \
    --signer-workflow "$repo/.github/workflows/recover-v0.2.0.yml" \
    --source-ref refs/heads/main
  mkdir pulled
  helm pull "$chart" --version "$version" --destination pulled >pull.log 2>&1
  grep -Fx "Digest: $digest" pull.log
  cmp "qumine-server-$version.tgz" "pulled/qumine-server-$version.tgz"
else
  verify_server "$chart:$version"
fi
```

For v0.2.0, the [original run](https://github.com/qumine/server/actions/runs/50880428609) uploaded the Helm manifest but failed to tag it. Only the OCI manifest uses recovery provenance from `main`. To pin that check, pass the reviewed recovery run’s commit to `--source-digest`. The archive, catalog, checksums and runtime indexes retain the signed tag’s provenance at `da9b749fa7f817ec64624f143107859baef9ab40`.

Stop on a failed check. Keep the verified chart and image digests with your deployment record.

<a id="development-image"></a><a id="prepare-a-version"></a><a id="trust-release-signers"></a><a id="publish"></a><a id="discord-announcements"></a>
Maintainers can find the [release procedure](maintenance.md) in the repository.
