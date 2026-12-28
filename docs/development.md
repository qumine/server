# Server development and tests

For signing, publishing and registry access, see [Releasing QuMine Server](maintenance.md).

## Image builds

Build a runtime locally with `make server-image RUNTIME=java25` or `make server-image RUNTIME=native`.

The Wolfi builder and Temurin images are pinned by digest, but Wolfi packages can change on a fresh build. To refresh them on a persistent builder, run `docker buildx build --load --no-cache-filter wolfi,jre-root --build-arg RUNTIME=java25 -t qumine/server:java25 .`. For the native image, use `--no-cache-filter wolfi,native-root`, `RUNTIME=native` and a native tag.

### Catalog

`cmd/catalog` checks game versions, pins them and builds the [release catalog](images.md#catalog) for Operator. `resolve` only checks upstream metadata:

```sh
go run ./cmd/catalog resolve vanilla:26.4 fabric:26.4@0.20.1
```

`lock` [pins a game version](maintenance.md#prepare-a-version) for the next release. `build` builds each runtime once, **pushes** it and checks that the registry serves its digest. Run it from the repository root with a registry you control:

```sh
xargs go run ./cmd/catalog build \
  --registry registry.example.com/qumine \
  --platform linux/amd64,linux/arm64 \
  --name default --out catalog.yaml < catalog/release.txt
```

- `--out` creates the file or merges into an existing one by software and game version. An existing catalog keeps its name, so another `--name` is an error.
- `--release-version X.Y.Z` produces tags such as `java25-vX.Y.Z`. Without it, the tag is `java25`.
- `--platform` can name several architectures. Bedrock always needs linux/amd64.
- `--upstream=false` restricts the catalog to its exact `spec.images`. By default, `spec.javaRuntimes` also lists one approved digest per Java version, so servers can select versions that are not in `release.txt`.

Every game you build needs an entry in the release manifest. Upgrade Operator and its CRDs before you apply a catalog with Bedrock or Pumpkin, then run `kubectl apply --server-side -f catalog.yaml` on that cluster.

## Tests

`make test` runs the fixture tests with the race detector. `make chart` checks every game against the image a release builds. Neither starts a game.

The smoke tests start real, disposable servers in Docker. Run them only if you accept the [Minecraft EULA](https://aka.ms/MinecraftEULA).

```sh
make server-image RUNTIME=java25
make server-image RUNTIME=native
ACCEPT_MINECRAFT_EULA=true SMOKE_START_ONLY=true \
  SMOKE_IMAGES='vanilla:26.4=qumine/server:java25,pumpkin:26.4=qumine/server:native' \
  go test -count=1 -tags smoke ./test/smoke -v -timeout 20m
```

`SMOKE_IMAGES` takes `software:game=image` pairs, separated by commas. Set `QUMINE_DOWNLOAD_PROXY` to test a mirror on the first start.

- **With `SMOKE_START_ONLY`**, the test starts the server, stops it, checks the world and starts it again with a download proxy that cannot be reached. Native servers always use this path. Bedrock also tests a linked pair of packs, the server card and a restore to a new volume.
- **Without it**, modern Java servers go through the status, console, access changes, a live backup where supported, an offline backup, a restore and a start from the restored volume. Fabric, Quilt, Forge and NeoForge first run the upgrade check without a volume, and install test mods and a Modrinth pack.

## Access reconciliation

These are the rules behind [access changes](runtime.md#access-changes).

**Retries.** The agent reads the access file every 5 seconds and applies the latest valid one until all its console commands succeeded, even if it returns to content applied before. After each failure the wait doubles, up to 5 minutes, to go easy on rate-limited player lookups.

**Generations.** Operator changes `generation` only when the operators or the allowlist change. A new generation is asserted: listed entries are present, operators have their listed level, `white-list` is as listed, and entries the agent added are gone once unlisted. Until the next one, changes made in game stand, even to listed entries and across restarts. Generation 0, from the standalone chart, is asserted at every change and every start.

**Servers.** Generations of two servers can be equal, and `.qumine/access.json` travels with the world. It therefore names the server, by an ID derived from the agent token. At each start, before any file is written, the agent keeps the recorded generation only if it can be this server's and the recorded lists are those of the access file. Otherwise the lists are asserted, and entries the agent added elsewhere are removed as unlisted. Server v0.9.0 and earlier recorded no server, so only the lists are compared.

**The allowlist's switch** also depends on where the volume comes from. Off in game stands on the server's own volume. After a restore from an archive (`.qumine/restored`), or with a record that names no server, an enabled allowlist is turned on again: a backup can be older than the last change in game. A volume restored from a storage snapshot has no such mark.

**A new agent token**, for example after a new key for Operator's tokens, looks like another server, so the lists are asserted once. If the host name is the same, the accounts found for names stay, and a later owner of a name inherits nothing.

`.qumine/access.json` records a generation once it is asserted in full. A change that cannot be exact on a running server is recorded only by the next start, which writes the files by UUID: a level other than `op-permission-level`, a changed `bypassesPlayerLimit` or a name that is not confirmed.

**At start**, a new generation is merged into the files. For one already asserted, `ops.json`, `whitelist.json` and `white-list` stay as the game left them, except for allowlist names resolved since.

**While running**, a new generation is compared with the files, not with what the agent sent last. The same generation sends nothing but a reload for names resolved since.

- **Allowlist:** `whitelist.json` is rewritten if a listed player is missing, then `whitelist reload` runs, and `whitelist on|off` if `server.properties` differs. A failed reload is retried on its own. A name whose lookup failed is left out and retried. A name no account has waits for the next change or start.
- **Levels:** `op` grants the `op-permission-level` the server started with. An operator listed below that level is deopped, or not opped, until the next start writes the exact level.
- **Names:** `op` and `deop` take a name, and names move between accounts. They run only once Mojang confirms the name for the listed UUID, and count once the server confirms the new role or answers that nothing changed. If the name belongs to someone else or nobody, or is a Floodgate name that starts with `.`, the change is logged and waits for the next start. A failed lookup (timeout, HTTP 429 or 5xx, no network) is retried.
- **Missed answers:** an `op` can take effect even if the agent dies first, so the UUID is recorded in `.qumine/access.json` before the command is sent. If it is no longer listed, it is deopped live and dropped at the next start. After a `deop` without an answer, or a level change that stopped halfway, the level counts as unknown and the next change sends what the listed level needs.
- **At the next start:** `enforce-whitelist` and `bypassesPlayerLimit`.

## Managed file writes

**Addons.** The agent checks each destination again right before it installs, under the volume's write lock, so it never overwrites a file that appeared or changed during the downloads. It records each install at once, so a failed start does not disown its files. All files are checked once more before the full list is recorded, and one that changed fails the start with `AddonConflict`. Dropped addons are checked and removed under the same lock.

**`configs`** are written after the addons, in order and under the same lock, so a file can be set before its plugin first writes it. A file is written only if its content changes. Missing files and folders are created. Beyond the [user guide](runtime.md#managed-configuration):

- **Paths** follow `runtimev1.ConfigPathAllowed`: under `plugins/` or `config/`, segments that start with a letter, digit, `_` or `-`, and the extension of the format. A path that leads through a symbolic link or to a file of an addon or the modpack's index fails too.
- **Properties:** every entry of a key is replaced in place with `java.util.Properties` escaping. A missing key is appended.
- **YAML:** missing maps on the dotted path are created and replace whatever is in the way. The top level must be a mapping. The file is written with two-space indentation.
- **HOCON:** the last top-level entry that sets the key (`key:` or `key =`, quoted or not) is replaced, including the further lines of its old value. A key that is missing, or was last set in another form such as `key {` or `key +=`, is appended, inside the root braces if there are any. An unclosed brace, bracket or string, a top level that is not an object, or content after the root braces fails.
- **Types** are strict, so that YAML 1.1 (SnakeYAML in Bukkit and Paper), YAML 1.2 and HOCON read the same value. Numbers are plain integers and decimals (`24454`, `-1`, `0.75`, not `+1`, `007`, `1e3`, `0x10` or `.5`). Booleans are `true` and `false`, not `yes`, `on` or `True`. The rest is a string.
- **Quotes:** YAML strings are double-quoted unless they start with a letter and are not a YAML 1.1 boolean or null (`y`, `n`, `yes`, `no`, `on`, `off`, `true`, `false`, `null`, in any case). HOCON strings are always quoted. A value with the same text and type keeps its style.

## Game instrumentation

The Java images include [a probe](../jvm/probe/) that works from Java 8. It uses checksum-pinned ASM on a class loader of its own and reports through a private pipe, without a remote listener, JMX or a plugin. If it does not recognize a method of the game, that reading is missing. On native servers the agent sends console commands once the server is ready. It takes the matching reply out of the output within a short window, and other messages stay visible.

For [shared voice](voice.md), the probe reads only the IDs in Simple Voice Chat's session indexes: player UUIDs for 2.6 and connection IDs for the experimental 2.7 adapter, which also checks for protocol 20. This depends on the plugin's internal classes, so test it again after each of its releases and look at `voice.probe` in the status API. `test/voice/check.sh` tests mixed IDs against an imitated 2.7 layout. It needs a JDK and the pinned `ASM_JAR`.

## Layout

| Path | Purpose |
|---|---|
| `cmd/qumine-agent` | Entrypoint |
| `cmd/fetch-server` | Prepare a Java installation and record its digest for `catalog lock` |
| `cmd/qumine-mirror` | Serve verified runtime downloads from the private cache |
| `cmd/catalog` | Image build and catalog tool |
| `cmd/verify-backup` | Rehearse a restore from a local archive |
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
