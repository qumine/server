# Install QuMine Server with Helm

The chart runs one Minecraft server with a StatefulSet and a Service. It needs no custom resources, Operator or Gateway, and the Pod gets no Kubernetes credentials.

## Install

Follow the [quickstart](quickstart.md) to install the latest chart and join a Paper server. You need Kubernetes 1.35 or later (we test 1.35, 1.36 and 1.37) and a storage provisioner or an existing claim. Set `eulaAccepted=true` only if you agree to the [Minecraft EULA](https://aka.ms/MinecraftEULA).

The [runtime images](images.md#images) include Bash and BusyBox. For the quickstart server, open a shell with `kubectl -n games exec -it survival-server-0 -- sh` or copy a log with `kubectl -n games cp survival-server-0:/data/logs/latest.log ./latest.log`.

## Software and versions

Set `software` and pass `version` as a string. Paper is the default. The table lists the versions tested with this release. Java servers can also run [other versions](#other-java-versions), including ones published after the image was built.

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

The chart picks the image `ghcr.io/qumine/server:<runtime>-v<appVersion>` for you. [release.txt](../catalog/release.txt) lists the upstream builds and mod loaders. For an installed release, read the catalog attached to that [release](https://github.com/qumine/server/releases). Older game versions can have unresolved security issues, so prefer a current one for a public server.

This starts a separate Fabric world. Run it only if you accept the [Minecraft EULA](https://aka.ms/MinecraftEULA).

```sh
helm install fabric-world \
  oci://ghcr.io/qumine/charts/qumine-server \
  -n games --create-namespace \
  --set software=Fabric --set-string version=26.4 \
  --set eulaAccepted=true --wait --timeout 12m
```

The first start downloads and prepares the game, which needs temporary space in `/tmp`. Later starts verify and reuse [the copy on the volume](images.md#downloads-and-caching).

### Other Java versions

Name an exact release, for example `--set software=Vanilla --set-string version=1.20.4`. The agent picks a stable build or loader unless you set one:

- `--set-string loaderVersion=0.18.2` for Fabric, Quilt, Forge or NeoForge without a pack
- `--set-string build=NUMBER` for Paper, Folia or Leaf
- `--set-string build=NUMBER` with `--set-string buildSHA256=HEX`, both required for a Purpur version outside the table

These versions can need the upstream version services at every start. [Lock the installation](compatibility.md#keep-restarts-reproducible) to avoid that. The agent refuses unknown game formats, invalid versions and worlds the version cannot open. With the published images, Bedrock runs only the bundled version, on amd64.

[Versions and upgrades](compatibility.md) explains how each version is chosen and how to preview an upgrade.

### Modrinth modpacks

Set `modpack` to install one `.mrpack`. Choose the pack's exact Minecraft version and loader family, and leave `loaderVersion` unset so the agent uses the loader the pack names. If you do set it, it must match the pack. [`catalog pin`](customize.md#pin-a-content-file) can write these values for you, and there is a [tested Fabric example](compatibility.md#modrinth-packs).

Save this as `world.yaml` with the publisher's URL and checksum. A SHA-256 digest also works.

```yaml
software: Fabric
version: "26.4"
modpack:
  url: https://cdn.modrinth.com/data/PROJECT/versions/VERSION/example.mrpack
  checksum: "sha512:<128 lowercase hex digits>"
  exclude:
    - mods/optional-*.jar
```

The same command installs and updates the pack once you accept the [Minecraft EULA](https://aka.ms/MinecraftEULA). Keep your other values in this file too.

```sh
helm upgrade --install modded oci://ghcr.io/qumine/charts/qumine-server \
  -n games --create-namespace -f world.yaml \
  --set eulaAccepted=true --wait --timeout 15m
```

- **Install.** The agent validates the pack before Minecraft starts. `exclude` takes [path patterns](content.md#the-modpack) relative to `/data`. The settings are visible in a ConfigMap, so don't use a URL that contains credentials.
- **Update.** Back up the world, change the URL and checksum together, then repeat the command.
- **Remove.** Set `modpack: null` and repeat the command. The agent removes the pack's files unless you changed them. Removing mods can damage an existing world when the game saves it.

#### The upgrade check

If the release uses addons, packs, custom builds or unlisted versions, Helm first checks a changed configuration or image in a Job without the world volume. If the check fails, the running release stays as it is. Read `kubectl -n games logs job/modded-check` to see why.

The Job needs access to the image and pack sources, and Helm hooks: a tool that only renders the chart can skip it. It cannot see your world. Startup checks the world, file conflicts, free space and full hashes again. To check those before the upgrade, and to see which of your edits survive it, [run the check against a snapshot](runtime.md#check-an-upgrade).

`helm rollback` does not undo changes to a saved world. [Verify your backup](backups.md#verify-a-local-backup) before you need it.

### Bring your own server ZIP

Use a Java **server pack** that already contains its mods, such as the Server Files download of a CurseForge release. Open the ZIP first: there must be JARs under `mods/`, either at the root or inside one folder. A ZIP that holds a single server ZIP and an optional text or Markdown README also works.

A CurseForge client export, or a pack whose installer downloads the mods, fails the check. QuMine does not run launch scripts from the pack or fetch files from CurseForge, so you need no API key.

Get the exact Minecraft version, loader family and `loaderVersion` from the pack author. Calculate the checksum over the **entire outer ZIP**.

```sh
shasum -a 256 server.zip
```

Put `server.zip` at the root of a separate claim in the release namespace. Both the server and the upgrade check read it as UID 10001, possibly on different nodes, so the storage must allow concurrent readers.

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

If you host the ZIP on your own HTTPS server, replace `file` with `url: https://example.org/server.zip` and omit `packImport`. Link to the file itself, without credentials. `exclude` works as it does for Modrinth packs.

[Install the chart](quickstart.md#install-the-chart) with these values. The agent installs the [supported directories](content.md#server-zip-files) and prepares the loader. A new world gets the pack's [world type and flight setting](content.md#settings-for-a-new-world). Other root files, the rest of `server.properties` and the pack's JVM arguments are ignored, so copy the author's memory settings yourself.

Back up an existing world before changing mods, and check that the [pack directories](content.md#pack-destinations) on its volume are real directories, not links. To update, supply the new ZIP and checksum together. Keep the previous ZIP with its world backup, because replacing a missing mod after a restore can require the original. To remove the pack, clear both `modpack` and `packImport.existingClaim`.

### Bedrock and Pumpkin

Both are native servers and need a **new volume**, because QuMine does not convert worlds between Java, Bedrock and Pumpkin. Leave Java addons and JVM options unset. Back them up [with the server stopped](backups.md#offline-backup).

**Bedrock** runs Microsoft's [dedicated server](https://www.minecraft.net/en-us/download/server/bedrock) on an amd64 node and always needs Internet access for its online services. It needs a load balancer that carries **TCP and UDP on port 19132** on one address. Leave `access` unset and [manage players on the server](bedrock.md#operators-and-the-allowlist). Run this only if you accept the [Minecraft EULA](https://aka.ms/MinecraftEULA).

```sh
helm install bedrock-world \
  oci://ghcr.io/qumine/charts/qumine-server \
  -n games --create-namespace \
  --set software=Bedrock --set-string version=1.26.71.1 \
  --set service.type=LoadBalancer --set eulaAccepted=true --wait --timeout 12m
kubectl -n games get service bedrock-world-server
```

Behind NAT, set the property `server-public-ip` to the load balancer's IP. The chart cannot read an address assigned after installation. Follow [Bedrock setup and join checks](bedrock.md) before you let players in.

If you remove a property, MOTD, difficulty or game mode from the values, the game's default applies again at the next start. The agent keeps the world seed, values you edited in `server.properties` since, and values set by agents up to 0.5.0 until you configure them again. It tracks its own values in `.qumine/properties.json`.

#### Start Pumpkin

[Pumpkin](https://github.com/Pumpkin-MC/Pumpkin) is an experimental server written in Rust, for Java Edition clients on TCP 25565.

Save the [picker](https://server.qumine.io/#software) output for Pumpkin 26.4 as `world.yaml` and [install it](quickstart.md#from-a-published-release) with a new claim. Join [through the tunnel](quickstart.md#join-your-world) with a Java Edition 26.4 client, then reconnect to confirm that the world was kept. Leave Geyser disabled. This chart also keeps Pumpkin's own Bedrock listener off.

Operators and the allowlist go under `access`, other settings under `properties` by their dotted key. The agent [keeps the rest of `pumpkin.toml`](runtime.md#pumpkin) and the world's seed.

### Bedrock players on Java

Geyser Standalone lets Bedrock players join a Java world. It runs as a second container in the Pod and requests another 100m CPU and 512 MiB of memory. You need a Java 21 or newer image and a game version that Geyser, or a version translator, supports.

For a new world, select cross-play in the [picker](https://server.qumine.io/#software) or save this as `world.yaml`, then [install it](quickstart.md#from-a-published-release). On an existing server, keep its software and version and add only the `geyser` key. Remove any Geyser plugin or mod first.

```yaml
software: Vanilla
version: "26.3"
geyser:
  enabled: true
```

Then make TCP and UDP 19132 reachable. By default the Service is internal to the cluster.

- **Through Gateway:** follow [Java cross-play](https://gateway.qumine.io/docs/bedrock/#java-cross-play).
- **Directly:** reserve a public IP, set `service.type: LoadBalancer` and put that numeric IP in `geyser.advertiseAddress`. The load balancer must carry TCP and UDP on one address.

**Sign-in.** With `geyser.authType: auto`, players sign in with a Java account unless you pin a Floodgate addon named `geysermc-floodgate` (Plugin) or `mr-bwrnnfkb` (Mod) on a compatible server. `floodgate` requires one of these addons. `online` requires Java sign-in even if one is installed. Vanilla always uses Java sign-in. Geyser gets read-only access to this world's Floodgate directory only when Floodgate is in use.

**Version.** Leave `url` and `checksum` empty for the bundled build. For another build, check its SHA-256 with the publisher and set both. This example is the current bundled build.

```yaml
geyser:
  enabled: true
  authType: auto
  url: https://download.geysermc.org/v2/projects/geyser/versions/2.12.2/builds/1344/downloads/standalone
  checksum: sha256:2de725806af53124e9847458dd70ad9d5fea91b6767b365a7da2a89ee891bb13
```

Changing the build or the sign-in restarts the Pod. The world stays on its claim. The launcher verifies the JAR at every container start.

**Check it.** Join from Java first. In Bedrock, add the public host on port 19132, sign in and check that both players see each other. If the server card appears but joining stalls, check UDP and the advertised address.

If Geyser crashes or its download fails, Java players stay online and the launcher retries after 5 seconds, then less often, up to once a minute. Pod readiness covers only the Java server, so read `kubectl logs POD -c geyser` when Bedrock players cannot join.

### Download cache

Several servers can share one copy of the public game files. Run a [QuMine Cache](https://github.com/qumine/cache) and give each server its address.

```yaml
downloadCache: http://downloads.qumine-cache.svc:8090
```

The agent asks the cache first, once for each file, and checks the file's checksum itself, wherever it comes from. **If the cache doesn't have a file, is down, slow or delivers something else, the agent downloads the file directly,** as it does without a cache. It gives up on a cache that doesn't answer within 20 seconds, pauses for 15 or needs more than 2 minutes for a file. After two such failures in a row it leaves the cache alone for this start, and also once it lost 2 minutes in all: waiting for answers, with failures and with files that come slower than 4 MiB a second. A site that didn't deliver to the cache is no failure of the cache, but the wait counts.

**The cache can forbid a download:** a file that its administrator [blocked](https://github.com/qumine/cache/blob/main/docs/requests.md#answers) isn't downloaded at all, and the server doesn't start without it. So only use a cache you trust. It can never make a server use a wrong file.

The cache covers game JARs, installers, Fabric and Quilt libraries, legacy logging files, Bedrock, Pumpkin, Geyser and BlueMap. Addons, modpacks, player lookups and backups don't use it. It is only asked for files of public distributors, and never for an address with a port, a query, a user name, an IP address or a usual internal name. If you restrict egress, allow the cache and keep the original sites.

`downloadProxy` and `downloadMirrors` below are strict instead and win. An empty entry in `downloadMirrors` still means direct downloads, without the cache.

### Download proxy

Servers can fetch game files through a cache instead of directly. Run the [QuMine mirror](mirror.md) for bundled releases, or your own cache for custom builds. Set one for all software with `downloadProxy`, or per software with `downloadMirrors`.

```yaml
downloadProxy: ""
downloadMirrors:
  Paper: http://game-mirror.qumine-cache.svc:8090
  Fabric: https://cache.example.net/runtime
  Forge: ""
```

A `downloadMirrors` entry overrides `downloadProxy` for the server and its upgrade check. Geyser follows `downloadProxy` unless you set `downloadMirrors.Geyser`. Empty means direct downloads. If the cache fails, the agent never falls back to a direct download.

The proxy covers public game files only. Player lookups, addons, modpacks and backups do not use it.

To run your own cache, map the original host and path under the base URL. With `https://cache.example.net/minecraft`, a request for `https://piston-data.mojang.com/v1/objects/<hash>/server.jar` becomes `https://cache.example.net/minecraft/piston-data.mojang.com/v1/objects/<hash>/server.jar`. Allow the upstream hosts you expect and return the file bytes. The agent checks the same digests and rejects redirects and corrupt responses. The base URL cannot contain credentials, a query or a fragment.

Forge and NeoForge installers download some libraries themselves. See [downloads](images.md#downloads-and-caching) for those and for `HTTPS_PROXY`, and [installation diagnostics](status.md#installation-diagnostics) to see whether a start used the mirror.

## Configuration and data

- **Settings.** The chart writes the configuration files, so change your values instead. Most changes restart the Pod. On Java, changes to `access.allowlist.players` and `access.allowlist.enabled` apply [without a restart](runtime.md#access-changes).
- **Management.** To use the agent API, set `agentTokenSecret` to an existing Secret with the key `token`. Without one the agent refuses authenticated requests. No Service publishes the management port. See [Console and status](operations.md#enable-the-management-api).
- **Storage.** By default, the world lives on a 10 GiB ReadWriteOnce claim. Set `storage.existingClaim` to use an [existing world](worlds.md#bring-an-existing-world). The claim stays when you uninstall. Reinstall with the same release name and namespace to use it again. Never mount one world in two running workloads.
- **Memory.** The default 4 GiB limit gives Java a maximum heap of about 3.12 GiB and an initial target of 1 GiB. The rest is for memory outside the heap and the agent. With `jvm.heapPercentage: auto`, the heap [follows the limit](runtime.md#jvm-sizing) at each start. Set an integer from 25 to 90 for a fixed share. If an upgrade carries over an old number, set `auto` to switch.
- **CPU.** The default 500m request only affects scheduling. Set `resources.limits.cpu` for a hard limit. With `1500m`, for example, Java sizes its threads for two processors if two are available, while the kernel still enforces 1.5 CPUs.

For automatic backups and wake-on-join, use [QuMine Operator](https://operator.qumine.io/docs/) instead of this chart.

### World policy

`worldPolicy` protects against starting with the wrong volume.

| Value | Behavior |
| --- | --- |
| `Auto` (default) | Opens an existing world or creates one. |
| `RequireExisting` | Stops before writing anything if the expected `level.dat` is missing or empty. Use it for a reused claim or a finished restore. If it fails, check the claim, the mount and the reported path. The agent does not move a misplaced save. |
| `RequireNew` | Refuses an existing world. Use it **only for the first boot** on a new claim. |

With `RequireNew`, even an automatic Pod restart fails once the game has saved the world. After the first successful start, change the value to `RequireExisting` and upgrade the release, which restarts the Pod.

Agents before 0.3.0 ignore this setting. The upgrade check Job has no data volume, so only a start or [a check with a snapshot](runtime.md#check-an-upgrade) can verify the world.

### New worlds

Add these settings to a Java values file before the first start. Quote the seed to keep every digit. `generatorSettings` is one string in the format your Minecraft version expects.

```yaml
newWorld:
  seed: "-8237730193204172391"
  levelType: minecraft:flat
  generatorSettings: '{"biome":"minecraft:plains","layers":[{"block":"minecraft:bedrock","height":1},{"block":"minecraft:dirt","height":2},{"block":"minecraft:grass_block","height":1}]}'
  generateStructures: false
```

Bedrock and Pumpkin accept only `newWorld.seed`. The agent ignores these settings for an existing or restored world, though changing them restarts the Pod. To try another seed, use a new claim and keep the old one.

### Plugin configuration and ports

`configs` sets keys in a plugin's or mod's own configuration files, and `service.extraPorts` opens ports for it. If you have installed a compatible Simple Voice Chat mod on Fabric, this example gives it a voice port of its own. It does not set up the [shared voice bridge](voice.md#shared-voice-bridge).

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

At every Java start the agent creates missing files, sets the listed keys and leaves other settings and comments alone. If you remove an entry, its last value stays in the file. Quote all values and keep secrets out: they are stored in a ConfigMap. See [formats and restrictions](runtime.md#managed-configuration).

Extra ports have the same number on the Pod and the Service. The plugin must listen on that port itself. The default ClusterIP keeps the ports inside the cluster. A NodePort or LoadBalancer can expose **every listed port**, so check your firewall rules and that the load balancer accepts mixed TCP and UDP. Use a separate Service if a port needs other access rules.

## Startup and shutdown

By default the server gets about ten minutes to install, generate the world and answer its first ping: 120 checks of `/readyz`, five seconds apart. Allow more for a large modpack or a slow volume, and set Helm's `--timeout` higher still, because it also covers scheduling and image pulls. This example allows about 20 minutes to start and five to stop.

```yaml
startupProbe:
  periodSeconds: 5
  failureThreshold: 240
terminationGracePeriodSeconds: 300
```

**Shutdown.** The agent takes up to one minute to end a running backup or save pause before it sends `stop`. Leave enough time after that for the final save, or Kubernetes may kill the game mid-write. The minimum is 120 seconds. A longer grace period does not extend the agent's one minute.

**Live backups** are cancelled after [30 minutes by default](backups.md#live-backup). Set `liveBackupTimeoutSeconds` to a positive integer to change that.

**Hung servers.** Set `unresponsiveTimeoutSeconds: 300` to ask the game to stop after five minutes of failed pings. The default `0` disables this. The timer starts only after the server was ready once. A successful ping, a live backup or a save pause resets it. Choose more than your server's normal stalls. A hung game may never process `stop`, but if it exits, Kubernetes can restart the container. See [supervision](runtime.md#supervision).

Changing either of the last two settings from its default needs an agent from 0.3.0 or later. Changing any of these settings restarts the Pod, which stops under its old grace period and keeps the world. Check [free space](monitoring.md#low-space-alerts) before a large upgrade.

## Choosing a release

Without `--version`, Helm installs the newest stable chart. The chart names the image of its own release, so a Pod restart keeps the same version. To repeat an installation, set `CHART_VERSION=0.10.0` (or the release you verified) and add `--version "$CHART_VERSION"`.

Read the [changelog](../CHANGELOG.md) and back up the world before an upgrade, then upgrade with your complete values file. `helm upgrade --reuse-values` also works from any earlier release but keeps the old chart's defaults, such as the fixed heap percentage of v0.1.0. With Helm 3.14 or later, `--reset-then-reuse-values` takes the new defaults and keeps your changes.

The `latest` image tag follows the default Paper build, so its Minecraft version, and with it the world format, can change. Use the chart's versioned images for saved worlds.

## Registry access

Public packages need no login. For private packages, [sign Helm in to ghcr.io](https://helm.sh/docs/topics/registries/). That login applies only to your computer, so the cluster needs its own access to the image. To use a pull Secret in the release namespace, add `--set 'imagePullSecrets[0].name=ghcr-pull'`.

For custom images, set `image.repository` and `image.tag`. See [all values](values.md#images-and-downloads).
