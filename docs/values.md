# Helm values

Every chart setting, by its dotted key: `storage.existingClaim` is `existingClaim` nested under `storage` in your YAML file. Helm merges maps but replaces lists, so write lists in full. Keep credentials out of your values.

You can [download values.yaml](../charts/server/values.yaml) or start with the [software picker](https://server.qumine.io/#software).

## Game selection

| Key | Type | Default | Purpose and choices |
| --- | --- | --- | --- |
| `eulaAccepted` | boolean | `false` | Required. Set true only if you accept the [Minecraft EULA](https://aka.ms/MinecraftEULA). |
| `software` | string | `"Paper"` | Vanilla, Paper, Purpur, Leaf, Folia, Fabric, Quilt, Forge, NeoForge, Bedrock or Pumpkin |
| `version` | string | `"26.3"` | Exact [Minecraft version](helm.md#software-and-versions), quoted |
| `loaderVersion` | string | `""` | Exact Fabric, Quilt, Forge or NeoForge loader. Required for a server ZIP. |
| `build` | string | `""` | Exact Paper, Purpur, Folia or Leaf build |
| `buildSHA256` | string | `""` | 64 lowercase hex digits for an unbundled Purpur build |
| `runtimeLock` | map or null | `null` | [Lock for a Java installation](compatibility.md#keep-restarts-reproducible). Paste the whole report of the check, including `runtime` and `installSHA256`. |
| `worldPolicy` | string | `"Auto"` | [World policy](helm.md#world-policy): Auto, RequireExisting for a saved world or RequireNew for the first boot only |
| `confirmQuestion` | string | `""` | Accepts what [Forge asked before it opened the world](content.md#questions-before-the-world-opens), by the 32-digit ID that the server reported. Good for one start. |
| `newWorld` | map or null | `null` | [First start](helm.md#new-worlds) only. String `seed` on every server. Java also takes the strings `levelType` and `generatorSettings` and the boolean `generateStructures`. |
| `game.maxPlayers` | integer | `20` | Positive player limit |
| `game.motd` | string | `"A QuMine server"` | Multiplayer description, up to two lines |
| `timeZone` | string | `"UTC"` | Time zone such as Europe/Zurich |

`game` also takes `difficulty` (Peaceful, Easy, Normal, Hard), `gameMode` (Survival, Creative, Adventure, Spectator) and the boolean `hardcore`. Bedrock has no Spectator or hardcore.

## Content and access

| Key | Type | Default | Purpose and choices |
| --- | --- | --- | --- |
| `properties` | list | `[]` | String name/value pairs for [server.properties](runtime.md#run), or dotted keys of [pumpkin.toml](runtime.md#pumpkin) on Pumpkin. The agent skips the keys it manages itself. |
| `access` | map | `{}` | Operators and allowlist on Java and Pumpkin. See [restart behavior](runtime.md#access-changes). |
| `configs` | list | `[]` | Java [managed files](runtime.md#managed-configuration). Each needs `path`, `format` (Properties, YAML or HOCON) and `set`, a list of string key/value pairs. |
| `addons` | list | `[]` | Up to 128 [Java addons](customize.md#add-a-plugin). Each needs `name` (1–64 letters, digits, dots, hyphens or underscores, starting with a letter or digit), `kind` (Plugin, Mod or Datapack), an HTTPS `url` and a `sha256:` or `sha512:` `checksum`. |
| `modpack` | map or null | `null` | [Modrinth](helm.md#modrinth-modpacks) by default or [ServerZip](helm.md#bring-your-own-server-zip). Set `format`, `checksum`, `url` or a local `file`, and optional `exclude` patterns. |
| `packImport.existingClaim` | string | `""` | Separate claim with a local ServerZip file, mounted read-only at `/imports` |
| `bedrockPacks` | list | `[]` | Up to 16 ordered [Bedrock archives](bedrock.md#add-resource-and-behavior-packs), each with an HTTPS `url` and a `checksum` |

This example is for a Paper server. Replace both entries with names and UUIDs you have verified, and omit `operators` if nobody needs them. UUIDs are lowercase with dashes, names have at most 16 characters and operator levels are 1–4. On Java, an allowlist entry can omit `uuid`, and the agent looks the name up. Bedrock players who join through a translator need their UUID.

```yaml
game:
  difficulty: Normal
  gameMode: Survival
properties:
  - {name: view-distance, value: "8"}
access:
  operators:
    - name: ExamplePlayer
      uuid: "00000000-0000-4000-8000-000000000001"
      level: 2
      bypassesPlayerLimit: false
  allowlist:
    enabled: true
    enforce: true
    players:
      - {name: ExamplePlayer, uuid: "00000000-0000-4000-8000-000000000001"}
```

## Images and downloads

| Key | Type | Default | Purpose and choices |
| --- | --- | --- | --- |
| `image.repository` | string | `"ghcr.io/qumine/server"` | Runtime image repository |
| `image.tag` | string | `""` | Empty selects the right image of the chart's release. Override only with a compatible image. |
| `image.pullPolicy` | string | `"IfNotPresent"` | IfNotPresent, Always or Never |
| `imagePullSecrets` | list | `[]` | Existing [registry Secrets](helm.md#registry-access), e.g. `[{name: ghcr-pull}]` |
| `downloadProxy` | string | `""` | HTTP(S) base URL of a [download cache](helm.md#download-proxy). Empty means direct downloads. |
| `downloadMirrors` | map | `{}` | Overrides by exact software name or `Geyser`. An empty URL means direct downloads. |

## Storage and compute

| Key | Type | Default | Purpose and choices |
| --- | --- | --- | --- |
| `storage.size` | string | `"10Gi"` | Size of a new ReadWriteOnce claim. Changing it does not resize an existing one. |
| `storage.storageClassName` | string | `""` | Empty uses the cluster default |
| `storage.existingClaim` | string | `""` | [Mount an existing claim](worlds.md#bring-an-existing-world) in this namespace instead of creating one |
| `resources.requests.cpu` | string | `"500m"` | Scheduling request. `resources.limits.cpu` is optional and sets a hard limit. |
| `resources.requests.memory` | string | `"2Gi"` | Memory request |
| `resources.limits.memory` | string | `"4Gi"` | Container limit, which includes memory outside the Java heap and the agent |
| `jvm.garbageCollector` | string | `"G1"` | G1 or ZGC. Java 8 and 11 require G1. |
| `jvm.heapPercentage` | string or integer | `"auto"` | `auto` [follows the memory limit](runtime.md#jvm-sizing). An integer from 25 to 90 is a fixed percentage. |
| `startupProbe.periodSeconds` | integer | `5` | Seconds between [startup checks](helm.md#startup-and-shutdown), at least 1 |
| `startupProbe.failureThreshold` | integer | `120` | Consecutive failed startup checks before restart, at least 1 |
| `unresponsiveTimeoutSeconds` | integer | `0` | Seconds of failed pings, after the server was ready once, before the agent asks it to [stop](helm.md#startup-and-shutdown). Zero disables this. |
| `terminationGracePeriodSeconds` | integer | `120` | Seconds the Pod gets to shut down, at least 120 |
| `podAnnotations` | map | `{}` | String annotations on the server Pod. `checksum/config` is reserved. |

On Java, `jvm.systemProperties` takes a list of string name/value pairs. Leave all `jvm` settings alone on Bedrock and Pumpkin.

## Networking and management

| Key | Type | Default | Purpose and choices |
| --- | --- | --- | --- |
| `service.type` | string | `"ClusterIP"` | ClusterIP or LoadBalancer. NodePort is available for Java without Geyser. |
| `service.extraPorts` | list | `[]` | [Java plugin ports](helm.md#plugin-configuration-and-ports). Each needs a unique `name` (up to 15 characters), a `port` (1024–65535) and a `protocol` (TCP or UDP). The game and Service ports, 19132, 8080, 24455 and the metrics port are reserved. |
| `service.port` | integer or null | `null` | TCP 25565 by default. Bedrock requires 19132 for TCP and UDP. With Geyser, Java must not use 19132. |
| `service.annotations` | map | `{}` | Provider-specific string annotations on the game Service |
| `geyser.enabled` | boolean | `false` | [Let Bedrock players join](helm.md#bedrock-players-on-java) a Java server on a Java 21+ image |
| `geyser.authType` | string | `"auto"` | `auto` detects a Floodgate addon, `floodgate` requires one and `online` always uses Java sign-in. |
| `geyser.url` | string | `""` | URL of an exact Geyser Standalone build. Leave it and the checksum empty for the bundled build. |
| `geyser.checksum` | string | `""` | Required with the URL: `sha256:` and 64 lowercase hex digits |
| `geyser.advertiseAddress` | string | `""` | Numeric public IP when Bedrock players connect directly to a LoadBalancer. Leave it empty behind Gateway. |
| `agentTokenSecret` | string | `""` | Existing [management Secret](operations.md#enable-the-management-api) with the key `token` |
| `liveBackupTimeoutSeconds` | integer | `1800` | Deadline of a [live backup](backups.md#live-backup) in seconds, from 1 to 2147483647, before the agent turns saving back on |
| `backupOrigin` | string | `""` | [Upload origin](backups.md#live-backup), e.g. `https://bucket.example.org` without a trailing slash. Live backups are disabled while it is empty. |
| `metrics.port` | integer | `9090` | Private [metrics](monitoring.md) port: a free one from 1024 to 65535 except 8080, 19132 and 25565, or 0 to disable |
| `logging.format` | string | `"json"` | json or text |
| `logging.level` | string | `"info"` | debug, info, warn or error |
