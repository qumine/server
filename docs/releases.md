# Verify a QuMine Server release

Use the [stable release assets](https://github.com/qumine/server/releases) to verify the chart, catalog and runtime images before deployment. The catalog uses digest references for Operator. The [standalone chart](helm.md#choosing-a-release) selects the matching runtime by default.

## Verify delivery

Use Bash, shasum, a current authenticated GitHub CLI and a fresh directory. Replace the example version with the release you intend to use. Check [release immutability](https://docs.github.com/en/repositories/releasing-projects-on-github/verifying-the-integrity-of-a-release) first.

```sh
set -eu
repo=qumine/server
tag=v0.2.0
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
verify_server "oci://ghcr.io/qumine/charts/qumine-server:$version"
```

Stop on a failed check. Keep the verified chart and image digests with your deployment record.

<a id="development-image"></a><a id="prepare-a-version"></a><a id="trust-release-signers"></a><a id="publish"></a><a id="discord-announcements"></a>
Maintainers can find the [release procedure](maintenance.md) in the repository.
