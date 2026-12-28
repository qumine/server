# Runtime compatibility

The [release manifest](../charts/server/versions.json) supplies tested defaults. Java servers can also run versions the release did not include. The agent resolves the actual distributor's metadata, checks the Java requirement and verifies the files. Selecting another game or loader version does not require building another image.

## Choose a version

In the [standalone chart](helm.md) use an exact `software` and a quoted `version`. For example, these values select an unlisted Fabric version.

```yaml
software: Fabric
version: "1.21.4"
loaderVersion: "0.16.10"
```

For the same server under [QuMine Operator](https://operator.qumine.io/docs/software/) put these fields in `spec.software` with `type: Fabric` instead of `software: Fabric`. An administrator must enable upstream resolution in the catalog. Existing catalogs with only `spec.images` retain their exact choices.

| Selection | Without a bundled default | Optional selector |
|---|---|---|
| Vanilla | The version must have a server download in Mojang's manifest. | Game version only |
| Fabric and Quilt | Use the server profile for the exact game. A pack supplies its required loader. Without a pack or explicit loader, select a stable loader. | `loaderVersion` |
| Forge | Use the requested game's installer. Without a pin use the recommended promotion, falling back to the latest one. | `loaderVersion` |
| NeoForge | Select a non-prerelease installer for that game. A specific prerelease can be requested explicitly. For 1.20.1 the loader is a `47.1.x`, as in Modrinth packs. | `loaderVersion` |
| Paper, Folia and Leaf | Select the newest stable build from the distributor. A release with only experimental builds requires an explicit selection. | `build` |
| Purpur | Supply an exact build and its trusted SHA-256. The project API's MD5 alone is insufficient. | `build` and `buildSHA256` |
| Pumpkin | Use the bundled pin, or the newest stable GitHub release for another game version, pinned by its `checksums.sha256`. | Game version only |
| Bedrock | Keep the platform-specific native pin. A Java runtime never substitutes for this executable. | A supported native version |

The target game needs a supported server layout and one of the shared Java images. A game without a server download, incompatible Java, unsupported installer packaging or missing checksum can still fail. QuMine supports the legacy Java release layouts starting at 1.3.1, Paper starting at 1.7.10, and Forge for 1.5.2, 1.6 and from 1.7.10. The chart chooses the JVM for numbered releases and the agent checks the actual requirement. Use the [release table](helm.md#software-and-versions) to see the tested defaults.

Minecraft 1.7.10 and older need Server v0.9.0 or later, and Operator v0.12.0 or later on a managed server. Players on 1.6 and earlier can join through [QuMine Gateway](https://gateway.qumine.io/docs/connections/#minecraft-13-to-16) from v0.6.0.

### Modrinth packs

The agent reads `minecraft` and the loader dependency in the [Modrinth manifest](https://support.modrinth.com/en/articles/8802351-modrinth-modpack-format-mrpack). Keep `loaderVersion` unset to follow the pack. The game version and loader family must match. If you explicitly requested a different loader version, fix that conflict before proceeding.

For example, [Essentially Optimized (Server) 1.0.0](https://modrinth.com/modpack/essentially-optimized-server/version/hCVCQKca) requests Fabric 0.18.2 for Minecraft 1.21.1. The release default is 0.20.1. Both selections use the shared Java 21 image. This pack will select 0.18.2 on a flexible installation. The following example uses the precise archive tested.

```yaml
software: Fabric
version: "1.21.1"
modpack:
  url: https://cdn.modrinth.com/data/sTicmJba/versions/hCVCQKca/Essentially%20Optimized%20%28S%29%201.21.1%201.0.0.mrpack
  checksum: sha512:43ba819d8caac026c1aa3bfc955d4fdac6b2074a728ec906eee41b7753e9b1b44e98d3d2d409b6d4df59eb122c17d4932f5b79b7748490aaa44998e87a8c18da
```

Run this only after reviewing the pack and accepting the [Minecraft EULA](https://aka.ms/MinecraftEULA). Save the example as `world.yaml`.

```sh
helm upgrade --install modded oci://ghcr.io/qumine/charts/qumine-server \
  --namespace games --create-namespace -f world.yaml \
  --set eulaAccepted=true --wait --timeout 15m
```

## Preview an upgrade

Install Go 1.27.5+ and run `catalog preview` in the Server checkout for the candidate release. Supply trusted runtime JSON, a JSON array, or an exported server ConfigMap or ConfigMapList in JSON or YAML. A runtime config is the `config.json` read by the agent. Helm values and MinecraftServer resources are higher-level inputs and must be rendered first.

```sh
kubectl -n games get configmap modded-server -o json > candidate.json
go run ./cmd/catalog preview candidate.json
go run ./cmd/catalog preview --catalog catalog.yaml --json candidate.json
```

The last command additionally requires a downloaded release catalog named `catalog.yaml`. Use `--versions` to point to another release manifest. Use `--catalog` to enforce the candidate administrator's image and Java runtime policy. As in the operator, a server whose software selection does not change may stay on an entry that the catalog deprecates or no longer lists. Without a catalog the command models flexible standalone selection. Export the active ConfigMap for each server you intend to check. Historical ConfigMaps may refer to superseded worlds. Keep exports private and use only trusted inputs because a preview makes network requests to the configured content sources.

| Result | Meaning |
|---|---|
| `compatible` | Selection, available metadata, pack and dependency checks passed. A compatible result cannot predict third-party code behavior. |
| `blocked` | An explicit incompatibility, unavailable release, policy restriction or failed integrity check requires a change. |
| `unverified` | A timeout or provider failure prevented a decision. Try again without changing the live selection. |

The command shares the network check for matching content and runtime selections while checking each world separately within one invocation. It exits nonzero when a selection is blocked or remains unverified. It never starts a game, invokes an installer, writes to a world or calls Kubernetes. When a new version's world format is unknown, it may need to download a verified Mojang server JAR to read `version.json`. A saved runtime's data version is only an estimate of the current world's format. Use [`qumine-agent check --data`](runtime.md#check-an-upgrade) against a read-only snapshot for the actual files.

## Keep restarts reproducible

- **Bundled default.** The agent verifies the complete installation against the release digest. A matching cache needs no game metadata requests.
- **Standalone upstream selection.** The agent remembers the selected build or loader in `.qumine/software.json`. It rechecks distributor metadata, verifies cached input files under `cache/qumine-inputs/` and prepares a private installation. Missing or corrupt inputs are fetched again. Metadata access is required and a third-party installer can make additional requests.
- **Checked installation.** The operator's candidate Job prepares an unbundled selection in a disposable container and records the exact version, build, world format and installation SHA-256. A matching private copy of `cache/qumine-runtime` works without repeating the installer or contacting version services. Recovery after a cache miss checks the newly prepared installation against that digest.

A standalone owner can also supply a trusted lock. Use the same runtime image and architecture as the target, with a rendered config that records actual EULA acceptance. For the Fabric example above, use Docker and jq to check the running release’s Java 21 image on the same architecture. This check does not mount the game volume. Keep your original values and run each step only after the preceding command succeeds.

```sh
CHART_VERSION=$(helm list -n games --filter '^modded$' -o json | jq -er '.[0].chart | sub("^qumine-server-"; "")')
IMAGE=$(kubectl -n games get pod modded-server-0 -o jsonpath='{.spec.containers[?(@.name=="server")].image}')
kubectl -n games get configmap modded-server -o jsonpath='{.data.config\.json}' > config.json
docker run --rm --read-only --cap-drop ALL --tmpfs /tmp:rw,exec,nosuid,size=2g \
  -v "$PWD/config.json:/etc/qumine/config/config.json:ro" \
  "$IMAGE" check --prepare-runtime > verified.json
jq '{runtimeLock: .}' verified.json > lock.json
helm upgrade modded oci://ghcr.io/qumine/charts/qumine-server --version "$CHART_VERSION" -n games -f world.yaml -f lock.json \
  --set eulaAccepted=true --wait --timeout 15m
```

Regenerate the lock deliberately when changing the image or selected software. A lock protects the installation. Keep the pack checksum and a matching world backup separately.

The optional [game download mirror](helm.md#download-proxy) handles verified game file transfers. Discovery uses the upstream metadata services. User-controlled mod and pack URLs never go through that mirror. The operator may prepare an unlisted game once in a check Job and again in the actual game Pod on the first boot. A shared mirror can absorb duplicate file transfers.
