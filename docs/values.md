# Helm values

[Download values.yaml](../charts/server/values.yaml) or use the [software picker](https://server.qumine.io/#software). Search for a dotted key such as `storage.existingClaim`. In a YAML file nest child keys under their parent. Merge maps and provide complete replacement lists. Keep credentials out of values and ConfigMaps.

## Game selection

| Key | Type | Default | Purpose and choices |
| --- | --- | --- | --- |
| `eulaAccepted` | boolean | `false` | Required. Set true only if you accept the [Minecraft EULA](https://aka.ms/MinecraftEULA). |
| `software` | string | `"Paper"` | Vanilla, Paper, Purpur, Leaf, Folia, Fabric, Quilt, Forge, NeoForge, Bedrock or Pumpkin |
| `version` | string | `"26.3"` | Exact [Minecraft version](helm.md#software-and-versions), quoted |
| `loaderVersion` | string | `""` | Exact Fabric, Quilt, Forge or NeoForge loader. Required for a server ZIP. |
| `build` | string | `""` | Exact Paper, Purpur, Folia or Leaf build |
| `buildSHA256` | string | `""` | 64 lowercase hex digits for an unbundled Purpur build |
| `runtimeLock` | map or null | `null` | [Verified Java check report](compatibility.md#keep-restarts-reproducible). Keep the entire object including runtime.type, version, dataVersion, selected build or loader and top-level installSHA256. |
| `worldPolicy` | string | `"Auto"` | [World policy](helm.md#world-policy). Use RequireExisting for a saved world or RequireNew for first boot only. |
| `newWorld` | map or null | `null` | [First start](helm.md#new-worlds) only. String seed on all servers. Java also accepts string levelType and generatorSettings and boolean generateStructures. |
| `game.maxPlayers` | integer | `20` | Positive player limit |
| `game.motd` | string | `"A QuMine server"` | Multiplayer description, up to two lines |
| `timeZone` | string | `"UTC"` | Time zone such as Europe/Zurich |

Optional game fields include `difficulty` (Peaceful, Easy, Normal, Hard), `gameMode` (Survival, Creative, Adventure, Spectator) and boolean `hardcore`. Bedrock excludes Spectator and hardcore. Pumpkin applies the difficulty once it runs.

## Content and access

| Key | Type | Default | Purpose and choices |
| --- | --- | --- | --- |
| `properties` | list | `[]` | String name/value pairs for [server.properties](runtime.md#run). Reserved keys are managed by the agent. On Pumpkin they are dotted keys of [pumpkin.toml](runtime.md#pumpkin). |
| `access` | map | `{}` | Operators and allowlist on Java and Pumpkin. See [restart behavior](runtime.md#access-changes). |
| `configs` | list | `[]` | Java [managed files](runtime.md#managed-configuration). Each needs path, format (Properties, YAML or HOCON) and a set list of string key/value pairs. |
| `addons` | list | `[]` | Up to 128 [Java addons](customize.md#add-a-plugin). Each needs name (1–64 letters, digits, dots, hyphens or underscores, starting with a letter or digit), kind (Plugin, Mod or Datapack), HTTPS url and sha256: or sha512: checksum. |
| `modpack` | map or null | `null` | [Modrinth](helm.md#modrinth-modpacks) by default or [ServerZip](helm.md#bring-your-own-server-zip). Set format, checksum, url or local file, and optional exclude patterns. |
| `packImport.existingClaim` | string | `""` | Separate read-only claim mounted at /imports for a local ServerZip file |
| `bedrockPacks` | list | `[]` | Up to 16 ordered [Bedrock archives](bedrock.md#add-resource-and-behavior-packs), each with HTTPS url and checksum |

Merge this example into a Paper values file. Replace both identities with verified player details before use. Omit operators if nobody needs privileges. Use lowercase, dashed UUIDs and names of at most 16 characters. Operator levels are 1–4. A Java allowlist entry can omit uuid for a name lookup. Translated identities need their UUID.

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
| `image.tag` | string | `""` | Empty selects the runtime family and chart appVersion. Override only with a compatible image. |
| `image.pullPolicy` | string | `"IfNotPresent"` | IfNotPresent, Always or Never |
| `imagePullSecrets` | list | `[]` | Existing [registry Secrets](helm.md#registry-access), e.g. [{name: ghcr-pull}] |
| `downloadProxy` | string | `""` | HTTP(S) base URL for verified game downloads. Empty selects direct downloads. |
| `downloadMirrors` | map | `{}` | [Per-software overrides](helm.md#download-proxy) keyed by exact software name or `Geyser`. Empty URL bypasses the proxy. |

## Storage and compute

| Key | Type | Default | Purpose and choices |
| --- | --- | --- | --- |
| `storage.size` | string | `"10Gi"` | Capacity for a new ReadWriteOnce claim. Changing this field alone cannot resize an existing claim. |
| `storage.storageClassName` | string | `""` | Empty uses the cluster default |
| `storage.existingClaim` | string | `""` | [Mount an existing claim](worlds.md#bring-an-existing-world) in this namespace instead of provisioning one |
| `resources.requests.cpu` | string | `"500m"` | Scheduling request. Optional resources.limits.cpu sets a hard limit. |
| `resources.requests.memory` | string | `"2Gi"` | Memory request |
| `resources.limits.memory` | string | `"4Gi"` | Container memory budget, including native and agent allocations |
| `jvm.garbageCollector` | string | `"G1"` | G1 or ZGC. Java 8 and 11 require G1. |
| `jvm.heapPercentage` | string or integer | `"auto"` | Adapt to the container memory limit or set a fixed integer percentage from 25 to 90. See [JVM sizing](runtime.md#jvm-sizing). |
| `startupProbe.periodSeconds` | integer | `5` | Seconds between [startup checks](helm.md#startup-and-shutdown), at least 1 |
| `startupProbe.failureThreshold` | integer | `120` | Consecutive failed startup checks before restart, at least 1 |
| `unresponsiveTimeoutSeconds` | integer | `0` | Seconds of failed game pings after first readiness before requesting a graceful stop. Zero disables it. |
| `terminationGracePeriodSeconds` | integer | `120` | Pod shutdown budget in seconds, at least 120 |
| `podAnnotations` | map | `{}` | String annotations on the server Pod. checksum/config is reserved. |

For Java only, optional `jvm.systemProperties` takes a list of string name/value pairs for JVM system properties. Leave the JVM defaults untouched on native runtimes.

## Networking and management

| Key | Type | Default | Purpose and choices |
| --- | --- | --- | --- |
| `service.type` | string | `"ClusterIP"` | ClusterIP or LoadBalancer. NodePort is available for Java without Geyser. |
| `service.extraPorts` | list | `[]` | [Java plugin ports](helm.md#plugin-configuration-and-ports). Each needs a unique Kubernetes port name (up to 15 characters), integer port (1024–65535) and protocol (TCP or UDP). The game and Service ports, 19132, 8080, 24455 and the active metrics port are reserved. |
| `service.port` | integer or null | `null` | TCP 25565 by default. Native Bedrock requires TCP and UDP 19132. With Geyser keep Java separate from 19132. |
| `service.annotations` | map | `{}` | Provider-specific string annotations on the game Service |
| `geyser.enabled` | boolean | `false` | [Java cross-play](helm.md#bedrock-players-on-java) on a compatible Java 21+ image |
| `geyser.authType` | string | `"auto"` | Detect Floodgate, require its addon with `floodgate`, or use Java sign-in with `online`. |
| `geyser.url` | string | `""` | Exact Geyser Standalone release URL. Empty with no checksum uses the bundled pin. |
| `geyser.checksum` | string | `""` | Required with the URL. Use `sha256:` and 64 lowercase hex digits. |
| `geyser.advertiseAddress` | string | `""` | Numeric public IP for direct LoadBalancer cross-play. Leave empty behind Gateway. |
| `agentTokenSecret` | string | `""` | Existing [management Secret](operations.md#enable-the-management-api) with key token |
| `liveBackupTimeoutSeconds` | integer | `1800` | [Live backup](backups.md#live-backup) deadline in seconds before save cleanup, from 1 to 2147483647. |
| `backupOrigin` | string | `""` | [Live upload origin](backups.md#live-backup), e.g. https://bucket.example.org without a trailing slash. Empty disables standalone live uploads. |
| `metrics.port` | integer | `9090` | Private [metrics](monitoring.md) listener. Choose a free port 1024–65535 excluding 8080, 19132 and 25565, or 0 to disable. |
| `logging.format` | string | `"json"` | json or text |
| `logging.level` | string | `"info"` | debug, info, warn or error |
