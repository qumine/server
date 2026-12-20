#!/usr/bin/env bash
# Compare the published multi-platform indexes with the exact references
# recorded by the catalog builder. Never promote a tag by name alone.
set -euo pipefail

repo=ghcr.io/qumine/server
: "${VERSION:?Missing release version}"
: "${GITHUB_OUTPUT:?Missing workflow outputs}"
: >bin/images.txt
for runtime in java8 java11 java17 java21 java25 native; do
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
