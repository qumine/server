#!/usr/bin/env bash
# Resume run 50880428609 after the chart upload failed to create its tag.
set -euo pipefail

commit=da9b749fa7f817ec64624f143107859baef9ab40
draft=repos/qumine/server/releases/491730508
chart=ghcr.io/qumine/charts/qumine-server
archive=qumine-server-0.2.0.tgz
server=ghcr.io/qumine/server

check_draft() {
  test "$(gh api repos/qumine/server/git/ref/tags/v0.2.0 --jq .object.sha)" = 6f53676341092463f32c4918246cc92e49aea221
  gh api "$draft" > draft.json
  jq -e '.draft and (.prerelease == false) and .tag_name == "v0.2.0" and
    ([.assets[].name] | sort) == ["catalog.yaml","checksums.txt","images.txt","qumine-server-0.2.0.tgz"]' draft.json
}

verify_original() {
  gh attestation verify "$1" -R qumine/server \
    --signer-workflow qumine/server/.github/workflows/release.yml \
    --source-ref refs/tags/v0.2.0 --source-digest "$commit"
}

restore_chart() {
  local token status
  local manifests=https://ghcr.io/v2/qumine/charts/qumine-server/manifests
  local media=application/vnd.oci.image.manifest.v1+json
  token=$(curl -fsS -u "$GITHUB_ACTOR:$GH_TOKEN" \
    'https://ghcr.io/token?service=ghcr.io&scope=repository:qumine/charts/qumine-server:pull,push' | jq -er .token)
  echo "::add-mask::$token"
  local -a registry=(curl -sS -H "Authorization: Bearer $token" -H "Accept: $media")
  "${registry[@]}" -f "$manifests/$CHART_DIGEST" -o manifest.json
  echo "${CHART_DIGEST#sha256:}  manifest.json" | sha256sum -c -
  jq -e --arg digest "sha256:$(sha256sum "bin/$archive" | cut -d' ' -f1)" \
    '[.layers[].digest] == [$digest]' manifest.json

  status=$("${registry[@]}" "$manifests/0.2.0" -o current.json -w '%{http_code}')
  case "$status" in
    200) cmp manifest.json current.json ;;
    404)
      jq -e '.errors[0].code == "MANIFEST_UNKNOWN"' current.json
      "${registry[@]}" -f -X PUT -H "Content-Type: $media" -H 'If-None-Match: *' \
        --data-binary @manifest.json "$manifests/0.2.0"
      ;;
    *) echo "Unexpected registry status $status" >&2; exit 1 ;;
  esac
  printf '%s' "$GH_TOKEN" | helm registry login ghcr.io -u "$GITHUB_ACTOR" --password-stdin
  helm pull "oci://$chart" --version 0.2.0 2>&1 | tee pull.log
  test "$(awk '$1 == "Digest:" {print $2}' pull.log)" = "$CHART_DIGEST"
  cmp "bin/$archive" "$archive"
}

latest_digest() {
  docker buildx imagetools inspect "$server:latest" --format '{{.Manifest.Digest}}'
}

case "$1" in
  restore)
    git worktree add --detach "$RUNNER_TEMP/source" "$commit"
    (cd "$RUNNER_TEMP/source" && GITHUB_REF_TYPE=tag GITHUB_REF_NAME=v0.2.0 \
      GITHUB_REF=refs/tags/v0.2.0 APPROVED_COMMIT="$commit" bash hack/check-release.sh --publish)
    check_draft
    mkdir bin
    for file in checksums.txt catalog.yaml images.txt "$archive"; do
      id=$(jq -er --arg file "$file" '.assets[] | select(.name == $file) | .id' draft.json)
      gh api -H 'Accept: application/octet-stream' "repos/qumine/server/releases/assets/$id" > "bin/$file"
    done
    (
      cd bin
      echo 'c8eba93c12d4cf42dbbcedd0a962f8ff524d329235a67b7bc3cd0ab4a9e7b6b7  checksums.txt' | sha256sum -c -
      sha256sum -c checksums.txt
    )
    for file in bin/*; do verify_original "$file"; done
    mv bin/images.txt original.txt
    VERSION=0.2.0 bash hack/verify-release-images.sh
    cmp original.txt bin/images.txt
    while IFS=@ read -r image digest; do
      verify_original "oci://${image%:*}@$digest"
    done < original.txt
    jq -S '.assets | map({id,name,digest,state}) | sort_by(.id)' draft.json > verified.json
    restore_chart
    ;;
  publish)
    check_draft
    jq -S '.assets | map({id,name,digest,state}) | sort_by(.id)' draft.json | cmp verified.json -
    test "$(helm show chart "oci://$chart" | awk '$1 == "version:" {print $2}')" = 0.2.0
    test "$(gh api repos/qumine/server/releases/latest --jq .tag_name)" = v0.1.0
    [[ "$IMAGE_DIGEST" =~ ^sha256:[0-9a-f]{64}$ ]]
    current=$(latest_digest)
    if [[ "$current" != "$IMAGE_DIGEST" ]]; then
      test "$current" = sha256:e72fe7ec7bf89aea94462501e33841206834b6a01780e2e0a9be53c24762a549
      docker buildx imagetools create --tag "$server:latest" "$server@$IMAGE_DIGEST"
      test "$(latest_digest)" = "$IMAGE_DIGEST"
    fi
    gh api -X PATCH "$draft" -F draft=false -f make_latest=true |
      jq -e '.id == 491730508 and .tag_name == "v0.2.0" and .draft == false'
    ;;
  *) exit 1 ;;
esac
