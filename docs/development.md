# Server development and tests

See [release maintenance](maintenance.md) for signing, publishing and registry access.

## Image builds

Build a runtime locally with `make server-image RUNTIME=java25` or `make server-image RUNTIME=native`.

BuildKit shares the Go compiler cache across builds on the same builder. The agent, release manifest, probe and JRE have separate layers. Changing the manifest alone leaves the agent build cached.

The Wolfi builder and Temurin images are pinned by digest. Wolfi package versions can change on a fresh build, so deploy by the final image digest for repeatability. To refresh packages on a persistent builder, run `docker buildx build --load --no-cache-filter wolfi,jre-root --build-arg RUNTIME=java25 -t qumine/server:java25 .`. For native builds use `--no-cache-filter wolfi,native-root`, `RUNTIME=native` and a native tag.

### Catalog

The release catalog maps each software and game version to a digest-pinned shared image, the Java world data version and a loader version where applicable. Bedrock and Pumpkin use `dataVersion: 0` and separate formats. Upgrade the operator and its CRDs before applying a catalog with native entries.

```sh
go run ./cmd/catalog resolve vanilla:26.4 fabric:26.4@0.20.1
```

`resolve` checks upstream metadata. [Refresh a pin](maintenance.md#prepare-a-version) with `catalog lock` when preparing a new game version. Both commands are separate from publishing.

The following example **pushes** to a registry. Run it from the repository root with a registry you control. A fresh output file creates a new catalog. Reusing an output file merges entries by software and game version.

```sh
xargs go run ./cmd/catalog build \
  --registry registry.example.com/qumine \
  --platform linux/amd64,linux/arm64 \
  --name default --out catalog.yaml < catalog/release.txt
```

`catalog build` validates the requested pins, builds each runtime once and checks that the registry serves its digest. `--release-version X.Y.Z` produces tags such as `java25-vX.Y.Z`. Without that flag the tag is simply `java25`. Use `--platform` for a multi-architecture registry. Bedrock requires linux/amd64 even when the native image supports both architectures. Apply the resulting file with `kubectl apply --server-side -f catalog.yaml` on the intended operator cluster.

The catalog CLI enables upstream resolution for the Java groups it publishes by default. The generated `spec.javaRuntimes` includes one approved digest per JVM. Set `catalog build --upstream=false` to restrict a catalog to the exact `spec.images` rows. A release build still requires locked defaults for every requested target. Additional versions selected by a server do not need entries in `release.txt`.

### Sample catalog

This example illustrates two entries sharing one digest. The digest and version numbers here are examples. Always use the generated catalog to deploy.

```yaml
apiVersion: qumine.io/v1alpha1
kind: MinecraftRuntimeCatalog
metadata:
  name: default
spec:
  images:
    - type: Vanilla
      version: "26.4"
      image: registry.example.com/qumine/server@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
      dataVersion: 5136
    - type: Fabric
      version: "26.4"
      image: registry.example.com/qumine/server@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
      dataVersion: 5136
      loaderVersion: "0.20.1"
```

## Tests

Use `make test` for race-enabled fixture tests and `make chart` to check every game selection against the image a release builds. Neither starts a game.

The Docker smoke suite starts real disposable servers. Review the [Minecraft EULA](https://aka.ms/MinecraftEULA) first. Run these commands only if you accept it.

```sh
make server-image RUNTIME=java25
make server-image RUNTIME=native
ACCEPT_MINECRAFT_EULA=true SMOKE_START_ONLY=true \
  SMOKE_IMAGES='vanilla:26.4=qumine/server:java25,pumpkin:26.4=qumine/server:native' \
  go test -count=1 -tags smoke ./test/smoke -v -timeout 20m
```

`SMOKE_IMAGES` accepts comma-separated `software:game=image` pairs. The short test starts the server, stops it, checks the world and restarts with an unreachable download proxy. Native servers always use this path. The Bedrock test also checks a linked pack pair, the server card from the Docker host and a fresh-volume restore. Set `QUMINE_DOWNLOAD_PROXY` to exercise a mirror on first boot.

Omit `SMOKE_START_ONLY` for the full modern Java test. The loader tests run the volume-free upgrade check before launching the server. It exercises game status, console, access changes, live backup where supported, offline backup, restore and a start from the restored volume. Fabric, Quilt, Forge and NeoForge also install test mods and a Modrinth pack. Use the short test for older releases whose console output differs.

## Access reconciliation

- **Access changes** are polled every 5 s. kubelet replaces the file through a symlink swap. A change is applied at the next poll. The latest valid file is applied again until all its console commands succeeded, also when it goes back to content applied before; after each failure the next attempt waits twice as long, from 5 s up to 5 minutes, so a rate-limited player lookup is not hammered.
  - **Who wins.** The lists are asserted when the access file's `generation` changes (the operator changes it only when the operators or the allowlist change): listed operators and players are made present at their listed level, `white-list` is set as listed, entries the runtime added are removed once unlisted, and entries added in game are kept. Between changes, in-game changes stand, also to listed entries: a `/deop`, `/whitelist remove` or `/whitelist off` survives restarts until the next access change. Generation 0 (an older operator) is asserted at every change and every start, as before. Once a generation is asserted in full (every listed operator at its listed level, the allowlist written and reloaded, `whitelist on|off` answered), `.qumine/access.json` records it with the lists; a live change that cannot be exact yet (a level other than `op-permission-level`, a `bypassesPlayerLimit` change, a name not confirmed) is recorded only by the next start, which writes the files by UUID.
  - **At start**, an asserted generation leaves `ops.json`, `whitelist.json` and `white-list` as the game left them; only allowlist names resolved since are added. A new generation merges the lists into the files.
  - **Live**, a new generation is compared with the files, not with what the runtime last sent: a listed operator missing from `ops.json` is opped again, one at another level is set again with the steps below, `whitelist.json` is rewritten when a listed player is missing, and `whitelist on|off` runs when `server.properties` differs. The same generation sends nothing, except a reload for names resolved since.
  - `whitelist.json` is rewritten, then `whitelist reload` and `whitelist on|off` run. A failed reload is retried on its own; the rewritten file counts as written. A listed name whose lookup failed is left out for now and the change is retried; a name no account has waits for the next change or start.
  - Operators change with `op` and `deop`. `op` grants the `op-permission-level` the server started with (an edit of `server.properties` takes effect at the next start), so a live change never grants more than the listed level: an operator listed below that level is deopped, or not opped, until the next start writes the exact level.
  - Both commands take a name, and names move between accounts. So a live `op` or `deop` runs only once Mojang's profile API confirms that the name belongs to the listed UUID, and it counts once the server answered it (`Made <name> a server operator`, or `Nothing changed`). When the name belongs to another account now, or to none, or is a Bedrock (Floodgate) name starting with `.`, the change waits for the next start, which writes `ops.json` by UUID, and the agent logs it. A failed lookup (a timeout, HTTP 429 or 5xx, no network) says nothing about the name, so the change is retried. An `op` may be applied even when its answer is missed or the agent dies first, so its UUID is recorded in `.qumine/access.json` before the command is sent (no record, no `op`) and counts as the runtime's until an answer settles it: unlisted, it is deopped live and dropped from `ops.json` at the next start. Likewise, after a `deop` whose answer was missed, or a level change whose `op` failed after its `deop`, the account's level is unknown: the next change sends what its listed level needs, also when that is the level recorded before.
  - `enforce-whitelist` and `bypassesPlayerLimit` changes apply at the next start.

## Managed file writes

The addon destination is checked again right before each install, which file-manager uploads and deletes wait for, so a file that appears or changes while addons download is not overwritten either. Each install is recorded at once, so a failed start leaves the runtime's files its own. Before the list is recorded, every file is checked again the same way, so one that changed during the sync fails the start with `AddonConflict` instead of being recorded as verified. A dropped addon's file is checked and removed under the same lock.

**Configs** (`configs`, from the MinecraftServer's `spec.configs`) set keys in plugin and mod configuration files, after the addons, so a file can be set before its plugin first writes it. Each file is set in order under the volume's write lock, which file-manager writes wait for, and written only when that changes it. A missing file is created with its folders; other keys, their order and comments are kept.
   - The path is checked again, as `runtimev1.ConfigPathAllowed` checks it (under `plugins/` or `config/`, segments that start with a letter, digit, `_` or `-`, the format's extension, not `config/paper-global.yml`). The start fails with `ConfigFailed`, naming the path, for a path not allowed, a symbolic link anywhere on the path, something other than a regular file, a file over 4 MiB, a file the runtime installed (an addon, or a file of the modpack's index), or a file that does not parse.
   - **Properties:** every entry of a key is replaced in place, with `java.util.Properties` escaping, a missing key is appended, and every other line is kept as it is. The value is written as given.
   - **YAML:** a key is a dotted path into nested maps, created as needed, replacing whatever is in the way. The top level must be a mapping. The file is written back with two-space indentation, comments kept.
   - **HOCON:** top-level keys only. The first top-level line that sets the key (`key:` or `key =`, quoted or not) is replaced, together with the lines of a value that continues over several lines; a missing key is appended, inside the root braces when the file has them. A file whose braces, brackets or strings don't close, whose top level is not an object, or with content after its root braces fails.
   - **Values in YAML and HOCON** are typed strictly, so that YAML 1.1 (SnakeYAML, which Bukkit and Paper use), YAML 1.2 and HOCON read the same value: a number only when it is a plain integer or decimal (`24454`, `-1`, `0.75`; not `+1`, `007`, `1e3`, `0x10` or `.5`), a boolean only when it is `true` or `false` (not `yes`, `on` or `True`), and a string otherwise. YAML writes a string plain only when it starts with a letter and is not a word YAML 1.1 reads as a boolean or null (`y`, `n`, `yes`, `no`, `on`, `off`, `true`, `false`, `null`, in any case), and double-quoted otherwise, so `"no"` and `"007"` stay strings for Bukkit. HOCON writes every string quoted, as JSON. A value the file already holds with the same text and type keeps its style.

## Game instrumentation

The image supplies [a Java 8-compatible probe](../jvm/probe/) with checksum-pinned ASM on an isolated class loader. It uses a private pipe to the supervisor, with no remote listener, JMX or game plugin. An unrecognized Java method leaves the affected reading absent. Native commands run only on ready processes. The supervisor consumes the matching reply within a short window, leaving ordinary game messages visible.

The JVM observer reads only the identifiers in the concurrent session indexes. SVC 2.6 uses player UUIDs. The experimental 2.7 adapter uses connection IDs and checks protocol 20 compatibility. This integration depends on internal class layouts. A changed layout can disable registration. Check `voice.probe` in the authenticated status API, and retest after SVC releases. `test/voice/check.sh` exercises mixed IDs with a synthetic 2.7 layout using a JDK and the pinned `ASM_JAR`.

## Contract notes

Where this runtime goes beyond or differs from `api/agent/v1` and `api/runtime/v1`:

- **Folia** cannot take consistent live backups (no `save-all`). Such a backup fails with a message rather than a 409, so a future Folia with `save-all` works unchanged.
- **`/readyz` without a server** (`serve --no-server`) answers 503 as specified. Probe `/healthz` for agent-only Pods.
- **Backup excludes** add `plugins/.paper-remapped/` (Paper rebuilds it at start), the loaders' `.cache/quilt_loader/remappedJars/`, `.cache/quilt_loader/transform-cache-server/`, `.fabric/remappedJars/`, `.fabric/processedMods/` and `.cache/jij/` (rebuilt at start too), `lost+found/` and `.qumine/tmp/` to the documented list.
- **Archive layout.** A single top-level folder that holds `level.dat` directly is moved to `world/` instead of being stripped, and a custom `level-name` is moved to `world` after a restore. Without both, imported worlds would be ignored, because the runtime enforces `level-name=world`.

## Layout

| Path | Purpose |
|---|---|
| `cmd/qumine-agent` | Entrypoint |
| `cmd/fetch-server` | Resolve, download and prepare artifacts, including the Java catalog lock step |
| `cmd/qumine-mirror` | Serve verified runtime downloads from the private cache |
| `cmd/catalog` | Image build and catalog tool |
| `agent` | Startup checks, supervision and API lifecycle |
| `cgroup`, `gclog` | Container resource limits and JVM heap readings |
| `voice`, `jvm/probe` | Voice bridge and in-process game telemetry |
| `sidecar` | Geyser and BlueMap beside a server: verified download, launch and restart |
| `monitoring` | Operational logs and the private metrics listener |
| `zipguard` | Bound ZIP directory parsing before importing content |
| `httpapi` | HTTP API (`api/agent/v1`) and token |
| `backup` | Live and offline backups, multipart upload, restore, `job` |
| `archive` | tar.zst creation, safe extraction |
| `setup` | eula, `server.properties`, Paper YAML, `configs` |
| `addons` | Addon sync, the mod loader check |
| `modpack` | The modpack syncer |
| `bedrock` | Bedrock archive verification, dependencies, private extraction and activation |
| `modpack/mrpack` | The `.mrpack` parser, without I/O |
| `access` | Ops and allowlist |
| `console` | Game process, console, reaping, ring buffer and followers |
| `ping` | Status ping |
| `world` | World inspection, NBT |
| `props` | `java.util.Properties` |
| `jvm` | Command line |
| `config` | Mounted config, access and image metadata |
| `datadir` | The data volume: layout, write lock, state files, atomic writes, which file-API writes it admits |
| `fetch` | Verified downloads |
| `dist` | Release pins, verified downloads, cache, JARs, loaders and native packages |
| `catalog` | Image builds and the catalog file |
| `fakes3` | Test-only fake S3 multipart endpoint |
| `test/smoke` | Docker smoke tests |
| `test/voice` | Voice bridge probe fixtures |
