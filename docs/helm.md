# Install QuMine Server with Helm

Run one persistent Minecraft server with a StatefulSet and a Service. No QuMine CRDs, operator, gateway or Kubernetes credentials are needed inside the server Pod.

For a local Docker host, see [Start Paper with Docker Compose](compose.md).

## Install

This chart requires Kubernetes 1.35 or later. We test it on 1.35, 1.36 and 1.37.

The [quickstart](quickstart.md) uses the latest stable OCI chart, starts Paper and shows how to join it. The chart requires a storage provisioner or an existing claim. Review the [Minecraft EULA](https://aka.ms/MinecraftEULA) and set `eulaAccepted=true` only if you agree.

The runtime includes [game measurements](status.md#game-measurements) without a chart setting or extra container. Use the authenticated status API for player counts, available names, TPS and supported tick durations.

The [Wolfi runtime images](images.md#images) include Bash and BusyBox. For the quickstart server, open a shell with `kubectl -n games exec -it survival-server-0 -- sh` or copy a log with `kubectl -n games cp survival-server-0:/data/logs/latest.log ./latest.log`.

## Software and versions

Choose `software` and pass `version` as a string. Paper is the default. The chart chooses the shared `ghcr.io/qumine/server:<runtime>-v<appVersion>` image. The table shows the tested defaults. [Additional Java versions and builds](compatibility.md) can resolve from upstream, including releases published after the image was built.

| Server | Bundled defaults | Runtime |
|---|---|---|
| Vanilla | 1.3.2, 1.4.7, 1.5.2, 1.6.4, 1.7.10, 1.8, 1.8.8, 1.8.9, 1.9.4, 1.10.2, 1.11.2, 1.12.2, 1.13.2, 1.14.4, 1.15.2, 1.16.5, 1.17.1, 1.18.2, 1.19.4 | `java17` |
| Vanilla | 1.20.6, 1.21.11 | `java21` |
| Vanilla | 26.1.2, 26.2, 26.3, 26.4 | `java25` |
| Paper | 1.7.10, 1.8.8, 1.12.2, 1.16.5 | `java11` |
| Paper | 1.17.1 / 26.3 | `java17` / `java25` |
| Purpur | 1.21.11 / 26.3 | `java21` / `java25` |
| Leaf | 1.21.11 | `java21` |
| Folia | 26.3 | `java25` |
| Fabric | 1.16.5 / 1.21.1 / 26.4 | `java17` / `java21` / `java25` |
| Forge | 1.5.2, 1.6.4, 1.7.10, 1.8, 1.8.9, 1.12.2, 1.16.5 | `java8` |
| Forge | 1.20.1 / 1.21.1 / 26.3 | `java17` / `java21` / `java25` |
| NeoForge | 1.21.1 / 26.3 | `java21` / `java25` |
| Quilt | 1.21.1 / 26.3 | `java21` / `java25` |
| Bedrock | 1.26.71.1 (Linux amd64) | `native` |
| Pumpkin | 26.4, or [another stable release](compatibility.md) (Java Edition clients) | `native` |

See [release.txt](../catalog/release.txt) for upstream builds and mod loaders. For registry installs, use the catalog attached to the matching [release](https://github.com/qumine/server/releases). Prefer a current release for a public server. Older game versions can have unresolved security issues.

To start a separate Fabric world, review the [Minecraft EULA](https://aka.ms/MinecraftEULA) and run this only if you accept it.

```sh
helm install fabric-world \
  oci://ghcr.io/qumine/charts/qumine-server \
  -n games --create-namespace \
  --set software=Fabric --set-string version=26.4 \
  --set eulaAccepted=true --wait --timeout 12m
```

For bundled selections the first start downloads the pinned game and prepares its dependencies. The agent checks the complete installation against a SHA-256 digest on every boot. A matching cache in `/data/cache/qumine-runtime` skips downloads and installers. A changed pin, a damaged cache or a freshly restored world requires a new download. Backups omit the cache. Allow temporary space in `/tmp` for installation and extraction.

### Other Java versions

Use an exact release, for example `--set software=Vanilla --set-string version=1.20.4`. On a loader without a pack, `--set-string loaderVersion=0.18.2` selects an exact upstream version. For Paper, Folia or Leaf, use `--set-string build=NUMBER` to select a particular build. An unbundled Purpur build also requires `--set-string buildSHA256=HEX`. With the published images, Bedrock runs only the bundled version, on amd64.

On a standalone install, verified downloads are reused but unlisted selections can require network access to the version services at each start. Supply [`runtimeLock`](compatibility.md#keep-restarts-reproducible) to pin the complete installation. The agent refuses unknown game formats, invalid versions and incompatible worlds.

### Modrinth modpacks

Use [catalog pin](customize.md#pin-a-content-file) to generate values for a pack, server ZIP or JAR.

Set `modpack` in your values file to install one `.mrpack` without the operator. Choose the pack's exact Minecraft version and loader family. Leave `loaderVersion` unset to let the agent use the pack's exact loader, even when it differs from the release default. An explicit `loaderVersion` must agree with the pack. See the [tested Fabric example](compatibility.md#modrinth-packs).

Save this example as `world.yaml`. Replace the URL and digest with the actual file and checksum from the publisher. A SHA-256 digest also works.

```yaml
software: Fabric
version: "26.4"
modpack:
  url: https://cdn.modrinth.com/data/PROJECT/versions/VERSION/example.mrpack
  checksum: "sha512:<128 lowercase hex digits>"
  exclude:
    - mods/optional-*.jar
```

After accepting the [Minecraft EULA](https://aka.ms/MinecraftEULA), use the same command for an install and an update. Keep your other values in this file too.

```sh
helm upgrade --install modded oci://ghcr.io/qumine/charts/qumine-server \
  -n games --create-namespace -f world.yaml \
  --set eulaAccepted=true --wait --timeout 15m
```

- **Install.** The agent validates the archive and game selection before it starts Minecraft. Exclusions are [path patterns](content.md#the-modpack) relative to `/data`. The config is visible in a ConfigMap. Use URLs without private credentials.
- **Update.** Back up the world, change the URL and checksum, then repeat the command. For a changed configuration or image using individual addons, packs, custom builds or unlisted versions, Helm runs a pre-upgrade Job with the candidate config and no world volume. If it fails, inspect `kubectl -n games logs job/modded-check`. The running release keeps its configuration. The check needs Helm hooks and access to the selected image and pack sources. A plain YAML renderer can skip Helm hooks.
- **Remove.** Set `modpack: null` and repeat the command. The agent removes unchanged managed files. It keeps edited overrides and refuses to overwrite a conflicting mod. Removing mods can damage an existing world when the game saves it.

The Job checks compatibility and file availability. Its JSON logs include a fresh-install modpack plan and advisory Fabric warnings where metadata is available. Supply a snapshot to the local check to see which edits survive an upgrade. The server repeats validation at startup and checks the actual world, file conflicts, space and full hashes. A Helm rollback cannot undo changes to a saved world. You can [verify the backup locally](backups.md#verify-a-local-backup) before restoring it with the matching values. See [check an upgrade](runtime.md#check-an-upgrade) for an optional read-only volume check.

### Bring your own server ZIP

Use a self-contained Java **server pack** such as the Server Files download attached to a CurseForge release. Open the ZIP first. It must already contain JARs under `mods/`, either at the root or inside one enclosing folder. A single inner server ZIP with an optional text or Markdown README also works. Use the outer filename and checksum. A CurseForge client export or a pack that needs an installer to download the mods will fail the check. QuMine does not run the supplied launch scripts or contact CurseForge to resolve files. No API key is needed.

Choose the exact Minecraft version, loader family and `loaderVersion` from the pack author. If the ZIP contains a ServerPackCreator manifest, the agent checks these settings against it. Back up an existing world before changing mods. Check that the [pack destination directories](content.md#pack-destinations) are real directories. Calculate the checksum over the **entire ZIP**.

```sh
shasum -a 256 server.zip
```

For a file you already downloaded, put `server.zip` at the root of a separate claim in the release namespace. The server and the upgrade Job both need read access as UID 10001, potentially on different nodes. Use storage that allows concurrent readers. Only the server mounts the world claim.

```yaml
software: Forge
version: "1.20.1"
loaderVersion: "47.4.28"
modpack:
  format: ServerZip
  file: server.zip
  checksum: "sha256:<64 lowercase hex digits>"
packImport:
  existingClaim: modpack-inputs
```

For a ZIP hosted on your own HTTPS server, replace `file` with `url: https://example.org/server.zip` and omit `packImport`. Use a direct file URL without credentials. Both sources support the same `modpack.exclude` path patterns as Modrinth.

Use the [quickstart installation steps](quickstart.md#install-the-chart) with these values. The agent installs the [supported server directories](content.md#server-zip-files), prepares the loader and launches Minecraft. Check the pack author's memory and world-generation settings separately. Root files such as `server.properties` and JVM arguments are ignored.

To update, supply a new ZIP and checksum together. Keep the previous ZIP and a matching world backup. An unchanged restart reuses installed files. A missing mod may require the original ZIP after a restore. To remove the pack, clear both `modpack` and `packImport.existingClaim`.

### Bedrock and Pumpkin

Use a **new volume** for either native runtime. QuMine does not convert worlds between Java, Bedrock and Pumpkin. Leave Java addons and JVM options unset, and the chart's access lists on Bedrock. Use stopped-volume backups.

- **Bedrock** runs Microsoft's [dedicated server](https://www.minecraft.net/en-us/download/server/bedrock) on an amd64 node. It needs outbound Internet access for online services even on a cache hit. Use a load balancer that carries **TCP and UDP on port 19132** to one address. TCP-only port forwarding cannot carry the game traffic. Worlds live in `/data/worlds/world`. Access files include `allowlist.json` and `permissions.json`.
- **Pumpkin** runs the [Rust implementation](https://github.com/Pumpkin-MC/Pumpkin) for Java clients on TCP 25565, with its Bedrock listener off. Set operators and the allowlist under `access` and other settings by their dotted key under `properties`. See [how the agent applies them](runtime.md#pumpkin). It preserves other settings in `/data/pumpkin.toml` and the world's seed. Pumpkin is experimental.

For a dedicated Bedrock world, run this only if you accept the [Minecraft EULA](https://aka.ms/MinecraftEULA).

```sh
helm install bedrock-world \
  oci://ghcr.io/qumine/charts/qumine-server \
  -n games --create-namespace \
  --set software=Bedrock --set-string version=1.26.71.1 \
  --set service.type=LoadBalancer --set eulaAccepted=true --wait --timeout 12m
kubectl -n games get service bedrock-world-server
```

If the server sits behind NAT, set `properties` with `name: server-public-ip` and the reachable load balancer IP as the value. The standalone chart cannot discover an IP allocated after installation. A property, MOTD, difficulty or game mode you remove from the values is removed from `server.properties` at the next start, so the game's default applies again. The agent keeps the world seed, values you edited in the file since, and values set by agents up to 0.5.0 until they are configured again. It tracks its own values in `.qumine/properties.json`. Use `bedrockPacks` to activate resource and behavior packs. See [Bedrock setup and join checks](bedrock.md) before opening the server to players.

#### Start Pumpkin

Save the [picker](https://server.qumine.io/#software) output for Pumpkin 26.4 as `world.yaml`. Follow the [OCI install](quickstart.md#from-a-published-release) with a new claim. Use the [Java tunnel](quickstart.md#join-your-world) and a Java Edition 26.4 client. Confirm the world loads and you can reconnect. Leave Geyser disabled.

### Bedrock players on Java

For a new Java world use the [picker](https://server.qumine.io/#software) with cross-play selected or save this complete `world.yaml` and use the [install command](quickstart.md#from-a-published-release). On an existing compatible server keep its software and version and merge only the `geyser` fields. The default chart uses ClusterIP. Publish the two 19132 ports through [QuMine Gateway](https://gateway.qumine.io/docs/bedrock/#java-cross-play). For a direct mixed-protocol LoadBalancer reserve the public IP first. Set `service.type` to `LoadBalancer` and add `advertiseAddress` with that numeric IP under the existing `geyser` key.

```yaml
software: Vanilla
version: "26.3"
geyser:
  enabled: true
```

Geyser Standalone runs as a second container in the same Pod and connects to Java over loopback. The launcher checks the pinned JAR against SHA-256 in its own scratch directory. Each Pod needs another 100m CPU and 512 MiB of requested memory. Use a Java 21+ image. The installed Java protocol must match Geyser or use a compatible version translator.

By default, `geyser.authType: auto` uses Java account sign-in unless you supply a pinned Floodgate addon named `geysermc-floodgate` (Plugin) or `mr-bwrnnfkb` (Mod) on a compatible backend. Set `authType: floodgate` to require one of those addons. Only Floodgate authentication mounts this world's Floodgate directory read-only. Set `authType: online` to require Java sign-in even with the addon installed. Vanilla uses online authentication.

Leave both pins empty for the image's default release. To select a specific build, verify its SHA-256 against the publisher and supply both values. This example matches the current bundled pin.

```yaml
geyser:
  enabled: true
  authType: auto
  url: https://download.geysermc.org/v2/projects/geyser/versions/2.12.2/builds/1344/downloads/standalone
  checksum: sha256:2de725806af53124e9847458dd70ad9d5fea91b6767b365a7da2a89ee891bb13
```

Changing the effective pin or authentication restarts the Pod. The new sidecar verifies its download in fresh scratch space. The existing world stays on its claim. A container restart within the same Pod rechecks the cached JAR. If Geyser crashes or its download fails, the launcher retries inside the container after 5 seconds, then less often, up to once a minute. Java players stay online. Check `kubectl logs POD -c geyser` when Bedrock players cannot join, because Pod readiness only covers the Java server. Remove any Geyser plugin or mod before enabling the sidecar. For native Bedrock leave the sidecar disabled.

Join from Java first. From a Bedrock client add the public host on port 19132, sign in and check both players can see each other in the same world. If the card appears but the join stalls, check UDP and the advertised address.

### Download proxy

For bundled releases you can run the [QuMine runtime mirror](mirror.md). A shared values file can choose a different cache for each type.

```yaml
downloadProxy: ""
downloadMirrors:
  Paper: http://game-mirror.qumine-cache.svc:8090
  Fabric: https://cache.example.net/runtime
  Forge: ""
```

A software entry overrides `downloadProxy` for both the server and its upgrade check. The Geyser sidecar inherits `downloadProxy` independently. Use `downloadMirrors.Geyser` to override only the sidecar. Empty means direct. The private mirror only knows bundled pins. For a custom build, use an external cache that knows that build or choose direct downloads. A failed cache request never retries directly.

For a fleet, add `--set-string downloadProxy=https://cache.example.net/minecraft` to the install command. The agent fetches public runtime files through that base URL. Leave it empty for direct downloads. This setting excludes player lookups, customer addons, modpacks and backups.

A request for `https://piston-data.mojang.com/v1/objects/<hash>/server.jar` becomes `https://cache.example.net/minecraft/piston-data.mojang.com/v1/objects/<hash>/server.jar`. Configure your cache to allow the expected upstream hosts and return the file bytes directly. QuMine checks the same digests and rejects redirects and corrupt responses. Use a URL without embedded credentials, query parameters or fragments. See [download behavior](images.md#downloads-and-caching) for conventional `HTTPS_PROXY` support and for dependencies that Forge and NeoForge download separately.

[Installation diagnostics](status.md#installation-diagnostics) distinguish a warm start, a missing or mismatched cache entry and a download through the mirror.

## Configuration and data

For Java runtimes the chart defaults to G1 and `jvm.heapPercentage: auto`. The agent sizes the heap at each start from the container memory limit. The default `resources.limits.memory: 4Gi` gives Java a 1 GiB initial heap target and about 3.12 GiB maximum. The remaining memory covers native allocations, thread stacks and the agent. See [JVM sizing](runtime.md#jvm-sizing) for other limits.

To keep a fixed share, set `jvm.heapPercentage` to an integer from 25 to 90. If an upgrade reuses a number, set `jvm.heapPercentage: auto` to enable adaptive sizing. The next start uses the new settings with the existing world.

The default 500m CPU request affects scheduling. Set `resources.limits.cpu` if you need a hard CPU limit. For example, a limit of `1500m` lets Java size its thread pools for two processors if both are available. The kernel still enforces 1.5 CPUs. See [JVM sizing](runtime.md#jvm-sizing) for the collector settings.

- The chart writes the runtime and access JSON files. Use the values file for game settings, JVM settings, properties, addons and access. On Java, edits limited to `access.allowlist.players` and `access.allowlist.enabled` apply [live](runtime.md#access-changes) once Kubernetes projects the ConfigMap. Changing `access.allowlist.enforce`, operators or runtime settings restarts the Pod.
- Supply an existing Secret with key `token` via `agentTokenSecret` if management access is needed. Without it the agent refuses authenticated operations. Neither Service publishes the management port.
- Data lives on a 10 GiB ReadWriteOnce claim by default. Set `storage.existingClaim` for an existing world. The StatefulSet keeps its claim on uninstall. Reinstall with the same release name and namespace to reuse it. Back up the world before changing software.
- For automatic backups, lifecycle management or wake-on-join, let [QuMine Operator](https://operator.qumine.io/docs/) create the workload from a MinecraftServer resource. Never mount one world in two running workloads.

### World policy

Set `worldPolicy: RequireExisting` when reusing a claim or starting from a completed restore. If the expected `level.dat` is missing or empty, startup stops before the agent writes to the claim. Check the claim, mount and reported path. The agent leaves misplaced saves where it found them.

Use `worldPolicy: RequireNew` **only for first boot** on a fresh claim. Once the game saves the world, even an automatic Pod restart will fail with this setting. Change your values to `RequireExisting` and upgrade the release after the first successful start. The change rolls the Pod, so plan for a restart.

The default `Auto` keeps existing startup and restart behavior. The Helm check Job has no data claim. Only startup or [a check with a mounted snapshot](runtime.md#check-an-upgrade) can verify the save. Older agent images ignore the setting, so upgrade the agent before relying on it.

### New worlds

Merge these settings into a Java values file before the first start. Quote the seed to preserve every digit. Supply generator settings as a single string in the format expected by your Minecraft version.

```yaml
newWorld:
  seed: "-8237730193204172391"
  levelType: minecraft:flat
  generatorSettings: '{"biome":"minecraft:plains","layers":[{"block":"minecraft:bedrock","height":1},{"block":"minecraft:dirt","height":2},{"block":"minecraft:grass_block","height":1}]}'
  generateStructures: false
```

Bedrock and Pumpkin accept only `newWorld.seed`. Changing these values restarts the Pod. The agent skips generation settings when it finds an existing or restored world. Use a fresh claim to try another seed and keep the old claim for recovery.

### Plugin configuration and ports

For example, after adding a compatible Simple Voice Chat mod on Fabric, merge these values for a dedicated voice endpoint.

```yaml
configs:
  - path: config/voicechat/voicechat-server.properties
    format: Properties
    set:
      - {key: port, value: "24454"}
      - {key: bind_address, value: "*"}
service:
  extraPorts:
    - {name: voice, port: 24454, protocol: UDP}
```

On every Java start the agent creates missing files and reapplies the listed keys, preserving other settings and comments. Removing an entry stops management and leaves its last value on disk. Quote all values and keep secrets out of the ConfigMap. See [file formats and restrictions](runtime.md#managed-configuration).

Extra ports use the same number on the Pod and player Service. Configure the plugin listener separately. The default ClusterIP stays internal. A NodePort or LoadBalancer can expose **every listed port** externally. Check firewall rules and mixed TCP/UDP support before upgrading. Use a separate Service for different access rules. This example does not enable the [shared voice bridge](voice.md#shared-voice-bridge).

## Startup and shutdown

The startup probe checks `/readyz` every five seconds and allows 120 consecutive failures. That gives installation, world generation and the first successful game status response about ten minutes. For a large modpack or slow volume, allow more time and set Helm’s `--timeout` above the startup window, including time to schedule the Pod and pull images.

```yaml
startupProbe:
  periodSeconds: 5
  failureThreshold: 240
terminationGracePeriodSeconds: 300
```

This gives startup about 20 minutes and shutdown five minutes. The agent blocks new backups and allows up to one minute to unwind a live backup or save pause before sending `stop`. Leave room for the final world save or Kubernetes may kill the game mid-write. The chart keeps a minimum of 120 seconds. Increasing the grace period leaves the agent’s internal timeout unchanged.

[Live Java backups](backups.md#live-backup) have a 30-minute deadline before save cleanup. Set `liveBackupTimeoutSeconds` to a positive integer to change it. Use an updated agent image before overriding the default. The chart omits the flag at the default so older images still start with their previous behavior. Changing the value restarts the Pod and reuses the existing world.

To request a graceful stop after five minutes of failed game pings, set `unresponsiveTimeoutSeconds: 300` with an agent image that supports `--unresponsive-timeout`. The default is `0` (disabled). The timer starts only after first readiness. A successful ping, live backup or save pause resets the window. Choose a window longer than normal stalls. A hung game may never process `stop`. Kubernetes can restart the container once it exits. See [agent supervision](runtime.md#supervision).

Changing these settings rolls the Pod. The outgoing Pod uses its existing grace period. The replacement reuses the world and cached installation without migration. Check [available space](monitoring.md#low-space-alerts) before a large upgrade.

## Choosing a release

Helm selects the newest stable chart when you omit `--version`. The chart names the image built for that release, so a Pod restart keeps the same version. To repeat an installation, first set `CHART_VERSION=0.9.0` (replace with the verified release), then add `--version "$CHART_VERSION"` with the exact chart version. Review the [changelog](../CHANGELOG.md) before upgrading an existing installation.

Upgrade with your complete values file. `helm upgrade --reuse-values` also works from any earlier release, but it keeps the old chart's defaults, such as the fixed heap percentage of v0.1.0. To take the new defaults and keep your own changes, use `--reset-then-reuse-values` with Helm 3.14 or later.

The `latest` image alias follows the default Paper build. Use the chart's versioned images for saved worlds and other distributions. A different Minecraft version may change the world format.

## Registry access

The quickstart uses the OCI chart and image from the same release. Public packages need no login. For private packages, [sign Helm in to ghcr.io](https://helm.sh/docs/topics/registries/) and ensure your cluster can pull the image separately. A Helm login applies to your workstation only.

To use an existing pull Secret in the release namespace, add `--set 'imagePullSecrets[0].name=ghcr-pull'` to the install command. For custom images, set `image.repository` and `image.tag`. See [all values](values.md).
