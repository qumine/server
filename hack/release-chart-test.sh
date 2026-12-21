#!/usr/bin/env bash
# A push can fail after writing the manifest. Never overwrite a conflicting tag.
set -euo pipefail
script=$PWD/hack/release-chart.sh
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
cd "$dir"
export VERSION=1.2.3 GH_TOKEN=fixture GITHUB_ACTOR=test GITHUB_OUTPUT=$dir/output
export file=qumine-server-$VERSION.tgz
mkdir bin
echo chart > "bin/$file"
printf '{"layers":[{"digest":"sha256:%s"}]}' "$(sha256sum "bin/$file" | cut -d' ' -f1)" > manifest
export digest="sha256:$(sha256sum manifest | cut -d' ' -f1)"

cat > bin/curl <<'EOF'
#!/usr/bin/env bash
if [[ "$*" == *ghcr.io/token* ]]; then echo '{"token":"fixture"}'; exit; fi
while [[ $1 != -o ]]; do shift; done
if [[ -f pushed ]]; then
  cp manifest "$2"
  echo 200
else
  echo '{"errors":[{"code":"MANIFEST_UNKNOWN"}]}' > "$2"
  echo 404
fi
EOF
cat > bin/helm <<'EOF'
#!/usr/bin/env bash
case "$1" in
  registry) cat >/dev/null ;;
  show) echo "version: $VERSION" ;;
  push) echo push >> pushed; exit 1 ;;
  pull)
    if [[ ! -f pulled ]]; then touch pulled; exit 1; fi
    cp "bin/$file" "$6/"
    echo "Digest: $digest" ;;
  *) exit 1 ;;
esac
EOF
printf '#!/bin/sh\nexit 0\n' > bin/sleep
chmod +x bin/{helm,curl,sleep}
export PATH="$dir/bin:$PATH"
bash "$script"
grep -Fx "digest=$digest" output
test "$(CHART_DIGEST=$digest bash "$script" stable)" = "$VERSION"
if digest="sha256:$(printf '%064d' 0)" bash "$script"; then
  echo "Accepted conflicting pull digest" >&2
  exit 1
fi
echo '{"layers":[{"digest":"different"}]}' > manifest
if bash "$script"; then
  echo "Accepted conflicting chart archive" >&2
  exit 1
fi
test "$(cat pushed)" = push
