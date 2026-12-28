# Runtime compatibility

Each release has [tested defaults](helm.md#software-and-versions). Java servers can also run other versions: the agent looks them up with the distributor, checks which Java they need and verifies the files. You don't have to build an image for them.

## Choose a version

In the [standalone chart](helm.md), set `software` and an exact, quoted `version`. This example is an unlisted Fabric version.

```yaml
software: Fabric
version: "1.21.4"
loaderVersion: "0.16.10"
```

With [QuMine Operator](https://operator.qumine.io/docs/software/), put these fields in `spec.software` and write `type: Fabric` instead of `software: Fabric`. An administrator must enable upstream resolution in the catalog. A catalog with only `spec.images` offers exactly those versions.

| Software | What the agent picks for an unlisted version | You can set |
|---|---|---|
| Vanilla | The server download in Mojang's manifest. | Game version only |
| Fabric and Quilt | The loader the pack requires, otherwise a stable one. | `loaderVersion` |
| Forge | The recommended installer for that game, otherwise the latest. | `loaderVersion` |
| NeoForge | An installer for that game that is not a prerelease. You can request a prerelease explicitly. For 1.20.1 the loader is a `47.1.x`, as in Modrinth packs. | `loaderVersion` |
| Paper, Folia and Leaf | The newest stable build. If there are only experimental builds, you must select one. | `build` |
| Purpur | Nothing. Supply an exact build and its SHA-256 from a source you trust, because Purpur's API only offers MD5. | `build` and `buildSHA256` |
| Pumpkin | The newest stable GitHub release for that game, pinned by its `checksums.sha256`. | Game version only |
| Bedrock | Nothing. Only the bundled version runs, on Linux amd64. | The bundled version only |

QuMine supports Vanilla from 1.3.1, Paper from 1.7.10, and Forge 1.5.2, 1.6 and from 1.7.10. A version can still fail if it has no server download, needs a Java version no image has, uses an unsupported installer or lacks a checksum.

Minecraft 1.7.10 and older need Server v0.9.0 or later, and Operator v0.12.0 or later on a managed server. Players on 1.6 and earlier can join through [QuMine Gateway](https://gateway.qumine.io/docs/connections/#minecraft-13-to-16) from v0.6.0.

### Modrinth packs

The agent reads the game and loader version from the [pack's manifest](https://support.modrinth.com/en/articles/8802351-modrinth-modpack-format-mrpack). Your game version and loader family must match it. Leave `loaderVersion` unset to follow the pack. If you set another version, the start fails until you fix the conflict.

We tested [Essentially Optimized (Server) 1.0.0](https://modrinth.com/modpack/essentially-optimized-server/version/hCVCQKca) for Minecraft 1.21.1. It asks for Fabric 0.18.2, so the agent installs that instead of the release default 0.20.1.

```yaml
software: Fabric
version: "1.21.1"
modpack:
  url: https://cdn.modrinth.com/data/sTicmJba/versions/hCVCQKca/Essentially%20Optimized%20%28S%29%201.21.1%201.0.0.mrpack
  checksum: sha512:43ba819d8caac026c1aa3bfc955d4fdac6b2074a728ec906eee41b7753e9b1b44e98d3d2d409b6d4df59eb122c17d4932f5b79b7748490aaa44998e87a8c18da
```

Save it as `world.yaml`. Run this only after you reviewed the pack and accepted the [Minecraft EULA](https://aka.ms/MinecraftEULA).

```sh
helm upgrade --install modded oci://ghcr.io/qumine/charts/qumine-server \
  --namespace games --create-namespace -f world.yaml \
  --set eulaAccepted=true --wait --timeout 15m
```

## Preview an upgrade

`catalog preview` checks a configuration against another QuMine release without touching the server. Install Go 1.27.5+ and check out the Server release you want to upgrade to. Export the active ConfigMap of each server you want to check. Older ConfigMaps may describe worlds that no longer exist.

```sh
kubectl -n games get configmap modded-server -o json > candidate.json
go run ./cmd/catalog preview candidate.json
go run ./cmd/catalog preview --catalog catalog.yaml --json candidate.json
```

The input can be the agent's `config.json`, a JSON array of them, or an exported ConfigMap or ConfigMapList in JSON or YAML. Render Helm values and MinecraftServer resources first. Only use exports you trust, because the preview contacts the content sources they name, and keep them private.

- `--catalog` applies an administrator's image and Java policy from a release catalog you downloaded, here `catalog.yaml`. As in Operator, a server whose software does not change may stay on an entry the catalog deprecated or dropped. Without this flag, the preview assumes a standalone server.
- `--versions` points to another release manifest.

| Result | Meaning |
|---|---|
| `compatible` | The selection, pack and dependency checks passed, as far as metadata was available. Third-party code can still misbehave. |
| `blocked` | Something is incompatible, unavailable, forbidden by policy or failed an integrity check. Change it first. |
| `unverified` | A timeout or provider failure prevented an answer. Leave the server as it is and try again. |

The command exits nonzero for `blocked` and `unverified`. It never starts a game, runs an installer, writes to a world or calls Kubernetes. For a version whose world format is unknown, it may download a verified server JAR from Mojang to read it.

The preview only estimates the world's format from the saved configuration. To check the actual files, use [`qumine-agent check --data`](runtime.md#check-an-upgrade) with a read-only snapshot.

## Keep restarts reproducible

What a restart needs from the network depends on how the version was chosen.

- **Bundled version.** The release contains a digest of the complete installation. If the cache on the volume matches, the game needs no download or version lookup.
- **Unlisted version on a standalone server.** The agent remembers the build or loader in `.qumine/software.json` and keeps verified downloads in `cache/qumine-inputs/`. At each start it asks the distributor for metadata again, fetches missing or damaged files and prepares the installation anew. Third-party installers can make requests of their own.
- **Locked version.** The lock records the exact version, build, world format and the installation's SHA-256. A matching cache starts without version services or an installer. After a cache miss, the new installation must match the lock. For an unlisted version, Operator creates this lock itself in a check Job.

To lock a standalone server, run its image once on the same architecture and add the result to your values. This example locks the Fabric server from above with Docker and jq. It does not mount the world. Run each step only after the previous one succeeded.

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

The check needs a configuration with an accepted EULA. Create a new lock whenever you change the image or the software. The lock covers the game installation only, so keep the pack's checksum and a matching world backup as well.

The [download proxy](helm.md#download-proxy) carries verified game files. Version lookups go to the upstream services, and mod and pack URLs never use it. Operator may prepare an unlisted version twice, in the check Job and again in the game Pod at the first boot. A shared cache can avoid the second download.
