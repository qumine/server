#!/usr/bin/env bash
# Compare the published multi-platform indexes with the exact references
# recorded by the catalog builder. Never promote a tag by name alone.
set -euo pipefail

repo=ghcr.io/qumine/server
: "${VERSION:?Missing release version}"
runtimes=(java8 java11 java17 java21 java25 native)

# Without a draft there is no trusted digest list for a partial build.
if [[ ${1:-} == --check-unused ]]; then
  token=$(curl --retry 3 -fsS -u "$GITHUB_ACTOR:$GH_TOKEN" \
    'https://ghcr.io/token?service=ghcr.io&scope=repository:qumine/server:pull' |
    jq -er '.token | select(type == "string" and length > 0)')
  echo "::add-mask::$token"
  response=$(mktemp)
  trap 'rm -f "$response"' EXIT
  for runtime in "${runtimes[@]}"; do
    tag="$runtime-v$VERSION"
    : > "$response"
    status=$(curl --retry 3 -sS -H "Authorization: Bearer $token" \
      -H 'Accept: application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json' \
      "https://ghcr.io/v2/qumine/server/manifests/$tag" -o "$response" -w '%{http_code}')
    if [[ "$status" != 404 ]] || ! jq -es 'length == 1 and [.[0].errors[].code] == ["MANIFEST_UNKNOWN"]' "$response" >/dev/null; then
      echo "Cannot confirm $repo:$tag is unused (HTTP $status). Inspect the registry before retrying." >&2
      exit 1
    fi
  done
  exit 0
fi

: "${GITHUB_OUTPUT:?Missing workflow outputs}"
: >bin/images.txt
for runtime in "${runtimes[@]}"; do
  tag="$repo:$runtime-v$VERSION"
  digest=$(docker buildx imagetools inspect "$tag" --format '{{json .Manifest}}' |
    jq -er '
      [.manifests[].platform | select(.os=="linux") | .architecture] as $arch |
      select(($arch | index("amd64")) != null and ($arch | index("arm64")) != null) |
      .digest | select(test("^sha256:[0-9a-f]{64}$"))')
  printf '%s@%s\n' "$tag" "$digest" >>bin/images.txt
  echo "$runtime=$digest" >>"$GITHUB_OUTPUT"
done

# Every catalog image, including the upstream Java runtime map, must
# refer to one of the published indexes. Require all six to be present.
LC_ALL=C sort -u -t@ -k2 bin/images.txt | cut -d@ -f2 | sed "s|^|$repo@|" >bin/expected-refs
awk 'NF > 1 && $(NF-1) == "image:" {print $NF}' bin/catalog.yaml | LC_ALL=C sort -u >bin/catalog-refs
test "$(wc -l <bin/expected-refs)" -eq 6
diff -u bin/expected-refs bin/catalog-refs

# Ask the packaged chart which image a fresh installation uses.
default=$(helm template release "bin/qumine-server-$VERSION.tgz" --kube-version 1.35.0 \
  --set eulaAccepted=true --show-only templates/statefulset.yaml | awk -F'"' '/^ +image: "/ {print $2}')
digest=$(awk -F@ -v tag="$default" '$1 == tag {print $2}' bin/images.txt)
[[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]]
echo "default_runtime=$digest" >>"$GITHUB_OUTPUT"
