# QuMine Server reference

[Quickstart](quickstart.md) · [Helm](helm.md) · [Storage and backups](worlds.md) · [Troubleshooting](troubleshooting.md)

QuMine runs one persistent Minecraft server per container. `qumine-agent` installs the chosen game, supervises the process, serves the management API and runs one-shot backup and restore jobs. The same image can run under Docker, the standalone chart or QuMine Operator.

> **EULA.** The runtime writes `eula=true` only when its configuration says the [Minecraft EULA](https://aka.ms/MinecraftEULA) was accepted (`eulaAccepted`, from the MinecraftServer's `spec.eula.accepted`). Otherwise it refuses to start with `InvalidConfig`.

- [Commands](#commands)
- [run](#run)
- [JVM sizing](#jvm-sizing)
- [Check an upgrade](#check-an-upgrade)
- [Mods and modpacks](#mods-and-modpacks)
- [Bedrock packs and connectivity](bedrock.md)
- [Installation diagnostics](#installation-diagnostics)
- [Game measurements](#game-measurements)
- [Shared voice bridge](#shared-voice-bridge)
- [HTTP API](#http-api)
- [job](#job)
- [Images](#images)
- [Tests](#tests)
- [Contract notes](#contract-notes)
- [Layout](#layout)

## Commands

| Command | Used for |
|---|---|
| `qumine-agent check` | Inspect a target configuration and optionally a read-only world before an upgrade |
| `qumine-agent geyser` | Run Geyser Standalone for Bedrock cross-play |
| `qumine-agent bedrock-check` | Read a NetherNet server card and optionally wait for a player count |
| `qumine-agent run` (image default) | Prepare `/data`, run and supervise the server, serve the API on `:8080`. |
| `qumine-agent serve --no-server` | The API only, for file management on a stopped server's volume. |
| `qumine-agent job` | One `JobRequest` (`/etc/qumine/job/request.json`): back up a stopped data directory or restore an archive into an empty one. The `JobResult` goes to `/dev/termination-log` (at most 4096 bytes) and stdout; a Job that cannot write it exits non-zero. |
| `qumine-agent version` | The version. |

Paths come from the contract's variables (`QUMINE_CONFIG`, `QUMINE_ACCESS`, `QUMINE_DATA`, `QUMINE_AGENT_TOKEN_FILE`) with the contract's defaults. For tests, `QUMINE_JOB_REQUEST`, `QUMINE_TERMINATION_LOG` and `QUMINE_RUNTIME_INFO` override the job request, the termination log and the image metadata.

## `run`

Keep the rendered Java and Bedrock `server.properties`, Pumpkin TOML, Paper, Spigot, Leaf and managed configuration files at or below 4 MiB each. Startup and live access merges allow up to 16 MiB per operator or allowlist file. The status report still reads up to 1 MiB per file. Volume reads must resolve to regular files inside the data directory.

The API starts first (`/healthz` 200, `/readyz` 503, status `Starting`), then the agent prepares the data directory. A failure exits 1 and writes `<Reason>: <message>` to the termination log. The reasons are `InvalidConfig`, `BootstrapFailed`, `AddonDownloadFailed`, `AddonChecksumMismatch`, `AddonConflict`, `AddonIncompatible`, the `Modpack…` reasons ([below](#reasons)), `ConfigFailed` (step 8), `PrepareFailed`, `ServerExited` and `AgentAPIFailed`. The operator can map them onto the `Ready` condition. Preparation writes go through `os.Root`, so a symlink out of `/data` fails the start instead of being written through. So does an absolute symlink, even one into `/data`: link with relative paths.

1. **Config and game selection.** The agent checks EULA acceptance and reads the [bundled defaults](../charts/server/versions.json). For Java, [upstream resolution](compatibility.md) can supply other versions and exact pack loaders. An invalid pin, incompatible JVM or conflicting operator metadata prevents startup. Existing custom images can still supply a fixed `runtime.json` through `QUMINE_RUNTIME_INFO`.
2. **Bootstrap** runs on an empty volume or resumes after interrupted extraction.
   - `archive`: downloaded into the data volume, verified, then extracted with the restore code. Applied once: a marker in `.qumine/bootstrap.json` stops a re-import when the archive had no world or the world is deleted later.
   - `newWorld`: applied through `server.properties` (step 4).
3. **Install.** The agent checks world compatibility and [prepares the game](#downloads-and-caching). It stages and applies the [Java modpack](#the-modpack) before writing game settings. Bedrock validates and activates [its own packs](bedrock.md). The software marker in `.qumine/software.json` is updated only after preparation succeeds.
4. **`server.properties`** is rewritten with `java.util.Properties` escaping. Everything outside printable ASCII becomes `\uXXXX`, so the file reads the same whether Minecraft loads it as UTF-8 or ISO-8859-1.
   - **Always enforced:**
     - `server-ip=`, `server-port=25565`, `online-mode=true`
     - `enable-rcon=false`, `enable-query=false`, `enable-jmx-monitoring=false`, `level-name=world`
     - `management-server-enabled=false` on 1.21.9 and later
     - `white-list` and `enforce-whitelist` from the access file
     - `prevent-proxy-connections=false`: without PROXY v2 the server sees the gateway's address and would reject every login, and even with it, players whose session check and game connection use different addresses (IPv6 and IPv4) would be locked out. `online-mode` already authenticates every player.
     - `accepts-transfers=true` on 1.20.5 and later: the gateway holds players who join while the server starts and then transfers them back to it. A transferred login is authenticated like any other.
   - **From the spec:** `motd`, `max-players`, `difficulty`, `gamemode`, `hardcore` and `spec.properties`. Reserved keys in `spec.properties` are skipped with a warning.
   - A key set from the spec last time and no longer set is removed, so the game's default applies again. The agent tracks these keys in `.qumine/properties.json`.
   - Keys set through the file manager are kept unless the spec or the runtime manages them.
   - `level-seed`, `level-type`, `generator-settings` and `generate-structures` are written only while no world exists.
5. **Paper, Purpur, Leaf and Folia configuration.** `proxies.proxy-protocol` in `config/paper-global.yml` follows `server.proxyProtocol`. The file is merged, so its other keys and comments survive. With only a legacy `paper.yml` (pre-1.19 imports), the setting goes there, so Paper's migration carries it over.
   - Velocity forwarding (`proxies.velocity.enabled`) and BungeeCord forwarding (`spigot.yml` `settings.bungeecord`) are forced off. Both trust identities forwarded by a proxy, which would defeat `online-mode`, and the gateway is not such a proxy.
   - Vanilla, Fabric, Quilt, Forge and NeoForge get none of this. The operator sends `None` for them.
6. **Addons** are downloaded over https and verified with sha256 or sha512. They are cached by checksum under `cache/qumine/addons/`, which backups leave out, and installed to `plugins/<name>.jar`, `mods/<name>.jar` or `world/datapacks/<name>.zip`.
   - Mods are checked before any is installed, see [`Mod` addons](#mod-addons).
   - A path the modpack installed (recorded in `.qumine/modpack.json`) is not the addons' own: an addon there fails the start with `AddonConflict`.
   - The runtime records what it installed in `.qumine/addons.json`.
   - A dropped addon is uninstalled, unless someone changed the file since. A removal that fails (a read-only `plugins/`, or a file that cannot be read, which is not a changed one) fails the start with `AddonDownloadFailed` and the file stays recorded, so the next start retries it.
   - A file uploaded under an addon's name, or an installed addon's file changed since, is never overwritten: the start fails with `AddonConflict`. A byte-identical file is adopted.
   - The destination is checked again right before each install, which file-manager uploads and deletes wait for, so a file that appears or changes while addons download is not overwritten either. Each install is recorded at once, so a failed start leaves the runtime's files its own. Before the list is recorded, every file is checked again the same way, so one that changed during the sync fails the start with `AddonConflict` instead of being recorded as verified. A dropped addon's file is checked and removed under the same lock.
7. **Configs** (`configs`, from the MinecraftServer's `spec.configs`) set keys in plugin and mod configuration files, after the addons, so a file can be set before its plugin first writes it. Each file is set in order under the volume's write lock, which file-manager writes wait for, and written only when that changes it. A missing file is created with its folders; other keys, their order and comments are kept.
   - The path is checked again, as `runtimev1.ConfigPathAllowed` checks it (under `plugins/` or `config/`, segments that start with a letter, digit, `_` or `-`, the format's extension, not `config/paper-global.yml`). The start fails with `ConfigFailed`, naming the path, for a path not allowed, a symbolic link anywhere on the path, something other than a regular file, a file over 4 MiB, a file the runtime installed (an addon, or a file of the modpack's index), or a file that does not parse.
   - **Properties:** every entry of a key is replaced in place, with `java.util.Properties` escaping, a missing key is appended, and every other line is kept as it is. The value is written as given.
   - **YAML:** a key is a dotted path into nested maps, created as needed, replacing whatever is in the way. The top level must be a mapping. The file is written back with two-space indentation, comments kept.
   - **HOCON:** top-level keys only. The first top-level line that sets the key (`key:` or `key =`, quoted or not) is replaced, together with the lines of a value that continues over several lines; a missing key is appended, inside the root braces when the file has them. A file whose braces, brackets or strings don't close, whose top level is not an object, or with content after its root braces fails.
   - **Values in YAML and HOCON** are typed strictly, so that YAML 1.1 (SnakeYAML, which Bukkit and Paper use), YAML 1.2 and HOCON read the same value: a number only when it is a plain integer or decimal (`24454`, `-1`, `0.75`; not `+1`, `007`, `1e3`, `0x10` or `.5`), a boolean only when it is `true` or `false` (not `yes`, `on` or `True`), and a string otherwise. YAML writes a string plain only when it starts with a letter and is not a word YAML 1.1 reads as a boolean or null (`y`, `n`, `yes`, `no`, `on`, `off`, `true`, `false`, `null`, in any case), and double-quoted otherwise, so `"no"` and `"007"` stay strings for Bukkit. HOCON writes every string quoted, as JSON. A value the file already holds with the same text and type keeps its style.
8. **`ops.json` and `whitelist.json`** are merged, not overwritten. Every listed entry is present, entries added in game are kept, and entries the runtime added are removed once they are no longer listed (tracked in `.qumine/access.json`). A file that cannot be read, such as a hand edit with a syntax error, is moved to `<name>.bak` with a warning and replaced.
   - Allowlist names without a UUID are resolved once with Mojang and the result is kept. A name whose lookup fails is left out, and once the server runs it is retried like a live access change.
   - On a Java server with a Bedrock translator, players with a `.name` identity need a UUID.
9. **JVM.** The agent chooses [heap, CPU and garbage collector settings](#jvm-sizing) at startup.
    - It passes `-XX:+PerfDisableSharedMem`, `-XX:+ExitOnOutOfMemoryError` and `-XX:+DisableExplicitGC`. On Java 11 and later it logs collections and the maximum heap capacity to `/tmp/qumine-gc.log` for the [HTTP API](#http-api). The log rotates inside the container.
    - It adds the spec's `-D` properties and skips blocked prefixes.
    - Agent-owned options set the time zone, plain console mode, logging configuration and the absolute path to any unpacked game bundle.
    - The agent launches the prepared JAR or loader argument file from `/tmp/qumine-runtime` with `/data` as the working directory. The game gets `TZ` and `HOME=/tmp`. The agent strips `QUMINE_*` from the game environment and preserves `GEYSER_*` for a configured translator.

**Supervision.**
- The agent is PID 1 and reaps orphans. Console commands go to the server's stdin. stdout and stderr pass through to the container log and fill a 10 000-line ring buffer for `/v1/logs`.
- **Readiness** requires a valid Java status ping on `127.0.0.1:25565` or a populated Bedrock server card from `GET /v1/join` on TCP 19132. An empty card during startup is not ready. The Java check sends a PROXY v2 `LOCAL` header when configured. Legacy Paper pins through 1.17.1 use plain TCP. Three consecutive ping failures clear readiness.
- **Stop.** On SIGTERM the agent first cancels a running backup or save pause, which turns saving back on in case the server does not stop (the stop itself saves the world even with saving off). It then sends `stop`, waits, and exits with the server's exit code.
  - A clean in-game `/stop` and a stop after SIGTERM both exit 0.
  - A second signal sends SIGTERM to the game process, a third SIGKILL, also while the first stop still waits for a backup.
  - Once stopping, new backups and save pauses get 409.
  - A crash exits with the server's code and writes `ServerExited` with the last log lines.
  - If the agent API stops on its own, the server cannot be managed: it is stopped like at SIGTERM and the agent exits 1, writing `AgentAPIFailed` with the error. `serve --no-server` exits 1 too, without a termination message.
  - However the server exits, a running backup is cancelled and its spool file removed before the agent exits.
- **Access changes** are polled every 5 s. kubelet replaces the file through a symlink swap. A change is applied at the next poll. The latest valid file is applied again until all its console commands succeeded, also when it goes back to content applied before; after each failure the next attempt waits twice as long, from 5 s up to 5 minutes, so a rate-limited player lookup is not hammered.
  - **Who wins.** The lists are asserted when the access file's `generation` changes (the operator changes it only when the operators or the allowlist change): listed operators and players are made present at their listed level, `white-list` is set as listed, entries the runtime added are removed once unlisted, and entries added in game are kept. Between changes, in-game changes stand, also to listed entries: a `/deop`, `/whitelist remove` or `/whitelist off` survives restarts until the next access change. Generation 0 (an older operator) is asserted at every change and every start, as before. Once a generation is asserted in full (every listed operator at its listed level, the allowlist written and reloaded, `whitelist on|off` answered), `.qumine/access.json` records it with the lists; a live change that cannot be exact yet (a level other than `op-permission-level`, a `bypassesPlayerLimit` change, a name not confirmed) is recorded only by the next start, which writes the files by UUID.
  - **At start**, an asserted generation leaves `ops.json`, `whitelist.json` and `white-list` as the game left them; only allowlist names resolved since are added. A new generation merges the lists into the files.
  - **Live**, a new generation is compared with the files, not with what the runtime last sent: a listed operator missing from `ops.json` is opped again, one at another level is set again with the steps below, `whitelist.json` is rewritten when a listed player is missing, and `whitelist on|off` runs when `server.properties` differs. The same generation sends nothing, except a reload for names resolved since.
  - `whitelist.json` is rewritten, then `whitelist reload` and `whitelist on|off` run. A failed reload is retried on its own; the rewritten file counts as written. A listed name whose lookup failed is left out for now and the change is retried; a name no account has waits for the next change or start.
  - Operators change with `op` and `deop`. `op` grants the `op-permission-level` the server started with (an edit of `server.properties` takes effect at the next start), so a live change never grants more than the listed level: an operator listed below that level is deopped, or not opped, until the next start writes the exact level.
  - Both commands take a name, and names move between accounts. So a live `op` or `deop` runs only once Mojang's profile API confirms that the name belongs to the listed UUID, and it counts once the server answered it (`Made <name> a server operator`, or `Nothing changed`). When the name belongs to another account now, or to none, or is a Bedrock (Floodgate) name starting with `.`, the change waits for the next start, which writes `ops.json` by UUID, and the agent logs it. A failed lookup (a timeout, HTTP 429 or 5xx, no network) says nothing about the name, so the change is retried. An `op` may be applied even when its answer is missed or the agent dies first, so its UUID is recorded in `.qumine/access.json` before the command is sent (no record, no `op`) and counts as the runtime's until an answer settles it: unlisted, it is deopped live and dropped from `ops.json` at the next start. Likewise, after a `deop` whose answer was missed, or a level change whose `op` failed after its `deop`, the account's level is unknown: the next change sends what its listed level needs, also when that is the level recorded before.
  - `enforce-whitelist` and `bypassesPlayerLimit` changes apply at the next start.
  - **The report** (`access` in `GET /v1/status`) compares `ops.json`, `whitelist.json` and `white-list` with the lists of the generation last asserted in full, by UUID (written lowercase with dashes): operators added or at another level or bypass, operators removed, players added, players removed, and `white-list` when it differs. Allowlist names count by the UUID they resolved to; a name not resolved is never reported removed. Additions are capped at 32 per list (the rest counted in `moreAdded`); removals are not capped. Entries with a bad UUID or name, or a level outside 1 to 4, are left out and counted in `invalid`. A list file that is missing, over 1 MiB or not valid JSON gives `error` and no lists, never "everything removed"; the report never moves a file aside. It is read from the files and the state, cached by their size and modification time, and never waits for a live change under way.

## JVM sizing

Java 8 and 11 images require G1. At each launch the agent reads the Java major version from the prepared `runtime.json` and the container's hard limits from cgroup v2 or v1. Changes take effect on the next start.

**Heap.** `jvm.heapPercentage` sets `-XX:MaxRAMPercentage` (25–90, default 75). With a known memory limit, the initial heap targets the smallest of the configured maximum, half the container limit and 1 GiB. HotSpot can round to region boundaries. Skipping `AlwaysPreTouch` avoids touching every heap page at startup. Some allocation work can move to later ticks as the heap grows.

**Processors.** The agent rounds a finite CPU quota up to whole processors and caps it at the CPUs available to the process. It passes this count as [`-XX:ActiveProcessorCount`](https://docs.oracle.com/en/java/javase/25/docs/specs/man/java.html) for thread pool sizing. CPU requests do not cap the JVM. Without a readable quota, HotSpot detects the processor count itself. Without a readable memory limit, HotSpot chooses the initial heap. Set a memory limit in production so the heap percentage applies to the intended budget.

**Garbage collection.** The agent honors the configured collector. Both collectors use compact object headers on Java 25 and later.

- **G1** is the default. QuMine selects it with `-XX:+UseG1GC` and leaves region size, generation sizing, pause targets and GC worker counts to [HotSpot](https://docs.oracle.com/en/java/javase/25/gctuning/garbage-first-garbage-collector-tuning.html).
- **ZGC** sizes its own workers. Java 17 uses the original collector. Java 21 and 22 receive `-XX:+ZGenerational`, and Java 23 and later use generational ZGC by default.

## Check an upgrade

Run this from a Server checkout with the candidate runtime JSON. The optional `--data` argument should point at a read-only snapshot of the old world. Inside a release image the agent uses the embedded manifest by default.

```sh
go run ./cmd/qumine-agent check --config config.json --versions charts/server/versions.json --data ./world-snapshot
```

A successful check prints JSON with the selected runtime, pack information when applicable and `worldChecked`. A failure exits nonzero with the reason. The check does not start Minecraft, install the game or write into the world. Supply a data directory to check the world format, known Java data version, mod destinations, available space and existing Bedrock pack activations. Legacy worlds without a recorded Java data version cannot establish a downgrade on their own.

A Helm or operator check verifies the candidate pack without mounting the world. A local server ZIP uses a separate read-only import mount. For a Modrinth pack it checks the index, loader, game, paths and addon conflicts. It requests the first byte from each distinct required server file, trying alternate sources if needed. Startup verifies the full file digests before replacing mods. For a server ZIP, the check reads the selected entries and checks for path and addon conflicts. The Bedrock check reads the selected manifests and archive contents. A check cannot predict mod code behavior or a successful player login.

On a standalone installation the game Pod prepares the world. The operator can first check an additional selection with a volume-free Job. The Job has no world claim, server token or object-store request. `check --prepare-runtime` additionally prepares an upstream release with its installer and reports the installation digest. It requires EULA acceptance in the config and the corresponding shared image. See [candidate checks and locks](compatibility.md#keep-restarts-reproducible).

Upgrade checks also download each individually managed addon to temporary storage and validate its checksum and mod loader. Only one such file needs space at a time. For Fabric, the check reads direct `fabricloader` and `minecraft` requirements and exclusions from [fabric.mod.json](https://wiki.fabricmc.net/documentation:fabric_mod_json_spec#versionrange). It handles numeric releases, comparisons, wildcards and alternative ranges. The loader still decides prerelease syntax, overrides, nested dependencies and interactions among mods. A preflight cannot guarantee that third-party code starts successfully.

## Mods and modpacks

### Loaders

The catalog supplies a default `loaderVersion` for Fabric, Quilt, Forge and NeoForge. A flexible catalog lets the pack or an explicit request select a different exact version. The operator reports the actual loader in `status.runtime.loaderVersion`. Run [`catalog preview`](compatibility.md#preview-an-upgrade) before replacing images.

- Fabric and Quilt use their respective locked profiles, the verified Mojang JAR and pinned libraries.
- Forge through 1.16 uses the classic installer and an executable JAR on Java 8. Newer Forge and NeoForge releases use an argument file. For the Forge bootstrap launcher, the agent verifies its library list and prepares absolute paths.
- A Vanilla world can move to a supported Java loader. A world saved by Fabric, Quilt, Forge or NeoForge keeps its loader. Changing loaders can lose data. The operator checks the recorded world type and Java data version.

### `Mod` addons

Install individual mods as `addons` of kind `Mod`, or `spec.addons` on a MinecraftServer. Names are lower case and map to `mods/<name>.jar`. The runtime rejects obviously incompatible JARs before adding them. For example, a Quilt-only mod cannot run on Fabric, a NeoForge-only mod cannot run on Forge, and a Forge-only mod cannot run on Quilt. Quilt also recognizes Fabric metadata. Library JARs and multi-loader mods can pass this screening. The loader still resolves the actual game and mod dependencies at startup.

A server takes at most 128 individual addons. A larger set of mods belongs in a modpack.

### Pack destinations

Both pack formats require real directories for managed files, overrides, their saved originals and the pack cache. A relative symlink in a parent directory could otherwise redirect a write or removal into a saved world. The agent checks new and previously managed paths before applying changes, including on restart and removal. A conflict stops startup with `ModpackConflict`. Back up the stopped volume and inspect the reported path before replacing a link with a real directory. A check without the world volume can validate only the archive and configuration.

### Server ZIP files

The standalone chart and agent accept a [self-contained server ZIP](helm.md#bring-your-own-server-zip) for Fabric, Quilt, Forge or NeoForge. Set `server.software.loaderVersion` explicitly. When present, a ServerPackCreator manifest must agree with the selected game, loader family and exact version. Other server ZIPs may carry no version metadata. The check cannot confirm that every mod works with the selected versions.

For a managed server, upgrade the Operator and its MinecraftServer and MinecraftServerClass CRDs to versions supporting `ServerZip`. Use `spec.software.loaderVersion` and `spec.modpack`. For a local file, the class administrator selects a dedicated PVC with `spec.packImportClaim`. The game Pod and content check both need read access to that claim in the server namespace. Keep world data and credentials off it. The standalone chart uses `packImport.existingClaim` instead.

For a standalone container, mount the directory holding the pack read-only at `/imports` or set `QUMINE_PACK_IMPORTS` to its mount point. This example shows the `server.modpack` object in the runtime JSON.

```json
{
  "format": "ServerZip",
  "file": "server.zip",
  "checksum": "sha256:<64 lowercase hex digits>",
  "exclude": ["mods/optional-*.jar"]
}
```

Supply exactly one filename without directory components or an HTTPS `url`. The agent verifies a private copy against the SHA-256 or SHA-512 checksum. It accepts one ZIP inside an outer archive containing only that ZIP and optional top-level `.txt` or `.md` files. It removes a single enclosing directory before applying exclusions. A server ZIP must supply at least one nonempty mod JAR after exclusions.

- JARs under `mods/` become managed files. QuMine computes SHA-512 for each, refuses to overwrite conflicting mods and repairs missing files from the cache or the pinned ZIP.
- Other files under `mods/`, `config/`, `defaultconfigs/`, `kubejs/`, `scripts/`, `global_packs/`, `openloader/`, `patchouli_books/`, `resources/`, `crafttweaker/`, `structures/`, `resourcepacks/`, `datapacks/`, `local/`, `world/datapacks/` and `world/serverconfig/` use the override rules below. Edits survive upgrades. Install only trusted packs because mods can execute bundled scripts.
- Other paths are ignored, including root launchers, runtime libraries, agent state and saved terrain. The agent rejects unsafe paths, symlinks, duplicate destinations and client manifests. It checks the selected entries before installing files. Server ZIPs allow up to 8 GiB of selected uncompressed content and up to 255 bytes per installed filename or directory component. A wrapped pack can temporarily need 4 GiB in `/tmp` for both ZIPs.

### The modpack

For Modrinth, omit `format` or set it to `Modrinth`. Use [`modpack` in standalone Helm](helm.md#modrinth-modpacks) or `spec.modpack` on a MinecraftServer. Supply one HTTPS `.mrpack` URL, its `sha256:` or `sha512:` checksum and optional `exclude` patterns. Patterns use Go `path.Match` against paths relative to the data directory. A directory match also excludes its children. The checksum pins the index, which supplies a SHA-512 digest per file.

1. **Verify the selection.** The agent checks a new archive in private temporary storage. The index must name the exact game and one exact loader pin, including any build suffix. Supported keys are `fabric-loader`, `quilt-loader`, `forge` and `neoforge`. A mismatch stops the start with `ModpackIncompatible`. The agent rechecks older installation records that omit the loader pin.
2. **Reuse a matching install.** If the checksum, exclusions, software and loader pin match, the agent checks recorded file sizes and timestamps and hashes changed files. It repairs missing indexed files from the cache or their original URLs. It preserves edits to overrides. A changed mod blocks startup.
3. **Choose server files.** Skip client-only, excluded and [reserved paths](../modpack/mrpack/mrpack.go), including agent state and world data outside `world/datapacks` and `world/serverconfig`. If an addon owns a selected path, remove the addon or exclude that path from the pack.
4. **Prepare before replacing.** Check available storage with a 5% reserve. Stage overrides, then fetch distinct missing file contents into `cache/qumine/modpack/`, up to four concurrently. Try mirrors in order and verify SHA-512 before replacing installed mods. A required download that fails leaves the previous pack marker intact.
5. **Apply and record.** The runtime links or copies files from the cache. It adopts identical files and replaces its unchanged files. An unrelated mod at a conflicting path fails with `ModpackConflict`. `server-overrides/` wins over `overrides/`. Edited overrides survive an update. The runtime keeps replaced originals in `.qumine/modpack-replaced/`.
6. **Remove and finish.** Removing the selection or excluding a file removes managed content only while unchanged. The runtime journals applied files in `.qumine/modpack.json` and records the pack digest last. An interrupted installation resumes on the next start. The journal does not roll back a saved world.

The Operator holds incompatible content back. A configured `BeforeUpdate` backup protects changes to the software, build, loader, addons and pack selection. Use versioned recovery with a saved manifest to recover those versions together. A world-only restore uses the current selection.

Example for QuMine Operator

```yaml
apiVersion: qumine.io/v1alpha1
kind: MinecraftServer
metadata:
  name: modded
spec:
  eula: {accepted: true}          # https://aka.ms/MinecraftEULA
  software: {type: Fabric, version: "1.21.1"}   # the catalog entry pins the loader version
  resources: {memory: 6Gi, cpu: "2"}
  storage: {size: 20Gi}
  modpack:
    # The .mrpack's URL and SHA-512, from Modrinth's API (files[].url and
    # files[].hashes.sha512 of the version), or: curl -sL "$URL" | sha512sum
    url: https://cdn.modrinth.com/data/<project>/versions/<version>/<pack>.mrpack
    checksum: sha512:<128 hex digits>
    exclude:
    - mods/journeymap-*.jar       # a client-side mod the pack marks as needed on servers
    - config/xaero                # and everything under it
  addons:                         # mods beside the pack, at paths the pack does not install
  - name: spark
    kind: Mod
    url: https://cdn.modrinth.com/data/<project>/versions/<version>/spark-fabric.jar
    checksum: sha512:<128 hex digits>
```

To update the pack, change `url` and `checksum`; to remove it, delete `modpack`. Packs from other hosts work the same, such as a packwiz export served from your own HTTPS server.

### Limits

| Limit | Value |
|---|---|
| Modrinth archive | 1 GiB |
| Server ZIP | 2 GiB each for the supplied archive and optional inner ZIP |
| Its zip directory | 150 000 entries, 32 MiB |
| The index (`modrinth.index.json`) | 8 MiB |
| Indexed files or bundled mod JARs | 5000 |
| One file | 1 GiB, and its declared `fileSize` |
| Download URLs of one file | 1 to 8, https, 2048 characters each, no credentials |
| Override entries | 100 000 |
| A path | 512 bytes, 32 segments, clean and relative |
| All new bytes | the volume's free space less 5% |
| `exclude` | 64 patterns of 128 characters |
| `spec.addons` | 128 entries |

These are the runtime's own, the same for every server; the volume size is the real ceiling.

### Reasons

A start that fails on a mod or the modpack ends with one of these reasons, which the operator carries into `Ready=False`:

| Reason | When |
|---|---|
| `AddonIncompatible` | A `Mod` addon is not a jar, or was built only for the other loader. |
| `ModpackDownloadFailed` | The pack, or one of its files from every URL, cannot be fetched. |
| `ModpackChecksumMismatch` | The pack or one of its files does not match its checksum. |
| `ModpackInvalid` | A bad index, an unsafe path, a symbolic link, a file without a SHA-512, a limit exceeded, or not enough space. |
| `ModpackIncompatible` | The game, loader family or exact loader version differs from the selected pin. |
| `BedrockPackFailed` | A Bedrock pack failed download, verification, dependency checks or world activation. |
| `ModpackConflict` | A pack path holds a file the runtime did not install or one changed since, or is installed by an addon. |
| `AddonConflict` | An addon's path is installed by the modpack (besides the usual cases). |

## Installation diagnostics

Read `GET /v1/status` on the authenticated agent, or the operator's stats endpoint. The optional `installation` object covers this boot. Older agents and file-only sessions may omit it. The agent also logs a summary at first readiness.

| Field | Interpretation |
|---|---|
| `phase`, `phaseStartedAt` | `CheckingContent`, `Resolving`, `CheckingCache`, `Downloading`, `Installing`, `ApplyingContent`, `Starting` or `Ready`. A cache hit skips downloading. These describe startup and stay at `Ready` after first readiness. Use `state` for current health. |
| `cache` | `empty` means no cached installation, `partial` means only some upstream inputs were reusable, `mismatch` means a different pin or damaged cache, and `verified` means the private copy matched the release digest. Absent until examined. |
| `source`, `artifact` | `cache`, `direct` or `mirror`. During a transfer the artifact is its expected digest. A failure reports the source, pin and cause. |
| `downloads`, `downloadBytes` | Completed, verified game artifacts fetched by QuMine. A warm launch should show zero for both. These counters omit image pulls, player authentication, packs, addons and separate requests made by third-party installers. |
| `mirrorHits`, `mirrorMisses` | Only transfers where the configured proxy explicitly returned `X-Cache: HIT` or `X-Cache: MISS`. A missing indication is unknown. The volume cache is separate. |
| `checkCacheMillis`, `downloadMillis`, `installMillis`, `contentMillis`, `startupMillis` | Elapsed time in completed phases. Content includes validation, bootstrap, configuration and addon work. Startup runs from launching the game to its first successful readiness ping. |

A slow `Starting` after a fast cache hit points to the game, world or mods. A failed mirror download calls for checking the reported pinned artifact, response status and proxy logs. The agent does not silently switch to a different source.

## Game measurements

When a game is running, the authenticated status endpoint can include `ticks` and `roster` independently of CPU and memory. Missing data means unavailable. A reading expires after 15 seconds. Display it only while the server is running.

| Runtime | Tick source | Player source |
|---|---|---|
| Vanilla, Paper, Purpur, Leaf, Fabric, Quilt, Forge, NeoForge | The bundled Java agent times the outer server tick | Player-name accessor, with a status sample as fallback |
| Folia | The global region scheduler's tick, which cannot describe individual player regions | Server player-name accessor or status sample |
| Pumpkin | The executable's `tps` reply | Java status ping and any available sample |
| Bedrock Dedicated Server | Difference between successive `time query gametime` replies divided by elapsed seconds | NetherNet card and recognized connection events |

The Java probe counts completed ticks over windows of about five seconds using the JVM's monotonic clock. TPS is completed ticks divided by elapsed seconds. MSPT is mean elapsed time inside those ticks, excluding the wait for the next tick. Catch-up work can briefly exceed 20 TPS. A deliberately changed tick rate affects the numbers. Bedrock omits MSPT. The agent never substitutes the interval between ticks for the time spent processing one.

The image supplies [a Java 8-compatible probe](../jvm/probe/) with checksum-pinned ASM on an isolated class loader. It uses a private pipe to the supervisor, with no remote listener, JMX or game plugin. An unrecognized Java method leaves the affected reading absent. Native commands run only on ready processes. The supervisor consumes the matching reply within a short window, leaving ordinary game messages visible.

`players.online` and `players.max` remain the status counts. `roster.complete` distinguishes a complete list from a partial status sample. Names are bounded to 256 command-safe entries. Treat them as untrusted display data. Older clients can ignore both additions and older images still provide counts.

## Shared voice bridge

`QUMINE_VOICE_RELAY=true` enables the optional Java observer and private TCP/UDP bridge on 24455 for compatible Simple Voice Chat installations. Bind the plugin to `127.0.0.1` on port 24454. Set `voice_host` to the public Gateway voice address. Keep both bridge ports private and allow access only from trusted gateway replicas. Direct installations should leave the flag unset.

The JVM observer reads only the identifiers in the concurrent session indexes. SVC 2.6 uses player UUIDs. The experimental 2.7 adapter uses connection IDs and checks protocol 20 compatibility. This integration depends on internal class layouts. A changed layout can disable registration. Check `voice.probe` in the authenticated status API, and retest after SVC releases. `test/voice/check.sh` exercises mixed IDs with a synthetic 2.7 layout using a JDK and the pinned `ASM_JAR`.

## HTTP API

Authenticated responses use `Cache-Control: no-store`. File and log streams allow up to two minutes per blocked network read or write. Transfers that keep making progress can run longer. A log follower can wait indefinitely between messages. The agent logs command submission without the command text and omits launch arguments. The game and installed plugins control their own output.

- **Auth.** Bearer token from `$QUMINE_AGENT_TOKEN_FILE`, trimmed, compared in constant time as SHA-256 digests. The file is re-read every 5 s, so a rotated Secret is picked up. An empty token never authenticates.
- **Status.** Players come from the local status ping. `dataUsedBytes` counts allocated blocks and is cached for 5 minutes. Like everything the agent reports, the rest is for display only:
  - `resources`, while the server process runs: the container's cgroup v2, read every 10 s. `cpuUsageMicros` is the cumulative CPU counter (`cpu.stat` `usage_usec`) and `cpuMillis` the average between the last two readings, 0 until there are two; `cpuLimitMillis` comes from `cpu.max`. `memoryBytes` is the working set (`memory.current` less `inactive_file`, as `kubectl top` counts it) and `memoryLimitBytes` is `memory.max`; a limit is absent when there is none. `session` is random per agent process, so a reader knows a new counter after a container restart. `resources` is absent without cgroup v2 (a cgroup v1 node) and after a failed read, and logged once.
  - `resources.heap` is absent on Java 8 and native runtimes. On supported JVMs it reports the Java heap in use after the last garbage collection, and the maximum heap, from the GC log above. The agent follows the log across the JVM's rotations and ignores an earlier run's. It is absent until the first collection and for a log format the agent does not recognize (G1 and generational ZGC on Java 21 and 25 are tested).
  - `access`, once the server was started (its files are prepared), also after it exited: see the report under [Access changes](#run).
  - The operator's proxy serves `state`, `players`, `ticks`, `roster`, `dataUsedBytes`, `startedAt`, `installation` and `resources` at `GET /v1/namespaces/{ns}/servers/{name}/stats` (`get minecraftservers/stats`); not `access`, which the operator publishes in `status.access` itself.
- **Console.** One line of at most 1024 characters, without control characters or a leading `/`. 409 when no server runs.
- **Logs.** `?tail=N` (default 200, max 5000) and `?follow=true`.
- **Files.**
  - Paths are resolved with `os.Root`. `.`, `..`, empty segments, backslashes and absolute paths get 400 before `ServeMux` could clean them, also in a rename's `to`, and symlinks cannot leave `/data`.
  - Directories list as `[]FileInfo` (`name`, `size`, `modTime`, `dir`, `symlink`, `managed`). `managed` is `addon` for an addon file the runtime installed and `modpack` for a file of the modpack's index (overrides are not marked), from `.qumine/addons.json` and `.qumine/modpack.json`: editing such a file can fail a later start (`AddonConflict`, `ModpackConflict`). A state file that cannot be read costs its marks, not the listing.
  - Files are served with Range support; FIFOs and other special files get 409, without blocking on the open. A file of at most 32 MiB (`MaxHashedFile`) gets an `ETag`: the SHA-256 of its content as 64 lowercase hex digits, quoted, against which `If-None-Match` and `If-Range` work. Larger files have no version.
  - `PUT` writes atomically through a temporary file and creates parents, and answers 204 with the `ETag` of what it wrote (up to 32 MiB). A volume or quota that is full (`ENOSPC`, `EDQUOT`) answers 413 with the error, which the operator's proxy passes on.
  - **Conditional writes.** `PUT ?ifMatch=<64 hex digits>` writes only while a regular file of at most 32 MiB with that version is at the path, and `PUT ?ifNoneMatch=*` only while nothing (no file, folder or symbolic link) is; otherwise it answers 412 and writes nothing. The check and the rename into place happen under the volume's write lock, so no other write of the file API comes between them. Both parameters at once, an `ifMatch` that is not 64 lowercase hex digits, or an `ifNoneMatch` other than `*` get 400. The operator's proxy passes the query and the `ETag` through, so an editor saves with the version it loaded and gets 412 when someone changed the file since.
  - `DELETE` takes `?recursive=true` for directories.
  - `POST ?op=mkdir` creates a folder and its parents; 409 when anything is at the path. `POST ?op=rename&to=<path>` renames or moves a file or folder, creating the destination's parents; a symbolic link is renamed, not what it points to. It never replaces anything: 409 when something is at `to` (checked under the write lock) and for a folder moved into itself, 404 when the source is missing. Both answer 204. Another op, none, or the data directory itself as the path get 400.
  - **Folder downloads.** `GET ?archive=zip` streams a folder, or one file, as a zip (`application/zip`, no `Content-Length`). Entry names are relative to the path, and folders have entries of their own. The walk never follows symbolic links, which are left out, and leaves out special files, the temporary files of unfinished `PUT`s and, for the data directory itself, `.qumine/`. Files already compressed (`.jar`, `.zip`, `.gz`, `.mca`, `.mcr`, `.png`, `.jpg`, `.ogg`, `.zst`, `.xz`) are stored, the rest deflated at the fastest level. One archive runs at a time per agent; another gets 409. A client that goes away stops the walk, and an error once the stream started can only cut it, leaving a truncated zip. Saves are not paused, so a running server's world can be inconsistent in the archive. `archive` other than `zip` gets 400.
  - From the start until the bootstrap is done, `PUT`, `DELETE` and `POST` get 409: a failed bootstrap clears the data directory, which would drop what they wrote. Without a bootstrap archive that is the moment the agent checks for an interrupted restore. They also get 409 while `.qumine/restoring` marks an unfinished restore, under `serve --no-server` too: the next start clears its partial data. Reads, health and status answer throughout.
  - After the bootstrap, `PUT`, `DELETE` and `POST` wait while the agent writes `eula.txt`, `server.properties`, Paper's YAML, the files of `configs`, `ops.json` and `whitelist.json` before the start, and while it rewrites `whitelist.json` for a live access change, so neither side overwrites the other's change half-way.
  - `.qumine/` holds the agent's state and is read-only: `PUT`, `DELETE` and `POST` at or under it, and a rename to it, get 403, also through symlinks. A planted `.qumine/restoring` would otherwise make the next start clear the volume. `run` and `serve` refuse to start when `.qumine` exists but is not a real directory, a symlink included, since the guard would then protect the wrong place.
- **Backups** (`POST /v1/backups`, async, idempotent per ID) run in this order:
  1. `save-off`, then `save-all flush`, waiting for `Saved the game`.
  2. Archive the data directory as tar.zst.
  3. Upload it to the pre-signed part URLs in parts of `partSize`.
  4. `save-on`, also after a failure or when the answer to `save-off` never came, unless the server answered that saving was already off, which was someone's choice (not a backup's). `save-on` is repeated for up to a minute until the server confirms it, each attempt waiting up to 10 s for the answer; if it never does, the backup fails, and a stop logs that `save-on` was not confirmed before it stops the server.
- **Backup details.**
  - An answer counts only when the line's message, right after the log prefix's `]: ` (and Paper's `System chat: `), starts with it, so player chat cannot fake one.
  - Live backup PUTs require a trusted origin. Upgrade Operator first so it can project the backup UID and exact storage origin into the read-only agent Secret (`backup-origin`). The agent waits for a matching UID before pausing saves. Standalone deployments use `QUMINE_BACKUP_ORIGIN`. Set it to the exact trusted origin of the presigned part URLs, for example `https://bucket.store.internal:9000`. The standalone chart exposes `backupOrigin`. Include the bucket hostname for virtual-hosted S3. Omit paths, credentials, query strings and trailing slashes. Live requests without a configured origin are rejected before saves pause. A stopped-server Job can use its trusted mounted request for public HTTPS on port 443. A private endpoint or nonstandard port requires the same explicit origin on the Job. Use plain HTTP only for isolated test networks. Keep Pod egress restricted to the intended store. A standalone origin setting takes precedence over the projected pin. Older Operator versions do not project a pin. Use a compatible Operator before enabling live uploads.
  - The agent never uploads more than `maxBytes` or `len(partURLs) × partSize`.
  - Each part is buffered so it has a `Content-Length` and can be retried: up to 16 MiB in memory, larger parts (the operator uses 64 MiB) in a spool file in `/data/.qumine/tmp`, because the agent shares its memory limit with the JVM. Parts are 5 MiB to 512 MiB (`MinPartSize` and `MaxPartSize` in agent/v1), so the spool file never takes more than 512 MiB of the data volume.
  - Each attempt to upload a part must finish, body and response, within 2 minutes plus 4 s per MiB, so a stalled store cannot keep saving off. A part gets 4 attempts. Redirects are not followed: a 3xx fails the part, since a 302 would turn the PUT into a GET whose 200 stores nothing.
  - The archive root is the data directory. It leaves out `logs/`, `cache/`, `libraries/`, `versions/`, `crash-reports/`, `lost+found/`, `.qumine/tmp/`, `plugins/.paper-remapped/` (Paper's remapped plugin jars, 34 MB on a fresh 1.21.11 server), the mod loaders' caches (Fabric's `.fabric/remappedJars/` and `.fabric/processedMods/`, Quilt's `.cache/quilt_loader/remappedJars/` and `.cache/quilt_loader/transform-cache-server/`, NeoForge's `.cache/jij/`) and `*.lock`. `cache/` holds the addon and modpack caches, so neither is backed up; `.qumine/` is, with `addons.json`, `modpack.json` and `modpack-replaced/`. Symlinks are stored as links, and FIFOs and devices are skipped without blocking.
  - Part URLs may be http or https.
- **Save pauses** (`POST /v1/saves/pause` with `{id, maxSeconds}`, then `POST /v1/saves/resume` with `{id}`) let the operator cut a CSI snapshot of a running server.
  - A pause runs `save-off`, then `save-all flush`, with the same answers as a live backup, and answers `{alreadyOff}` once the world is saved. Folia's missing `save-all` fails it, and saving is turned back on.
  - It takes the one slot backups use, so a backup and a pause, or two pauses, get 409 for each other. The same ID again waits for that pause and keeps its deadline; for a pause that failed, it gets the same error until a resume.
  - Saving is turned back on, `save-on` until confirmed as after a backup, at the resume, after `maxSeconds` (1 to 600) on the agent's own, at a stop, or right after a failed pause; the slot is free once it is. Saving that was off before the pause stays off.
  - A resume answers `{expired}`: false only when the pause had flushed the world and still held saving off when its first resume arrived; true once the deadline, a stop or a failed pause ended it, and for an ID the agent does not know (after a restart, say), which touches nothing. A repeated resume gets the same answer.

### Servers requiring offline backups

Bedrock and Pumpkin use stopped-volume backups. The agent disables the Java save and pause operations for those servers. Backup jobs capture the native world and settings. After restore the first start rebuilds the omitted runtime cache.

Folia has `save-off` and `save-on` but **no `save-all`** (`save-all` and `minecraft:save-all` both answer "Unknown or incomplete command"). A running Folia server's world therefore cannot be flushed for a consistent archive. The agent sees the unknown-command answer at once, turns saving back on and fails the backup with a message that says so; it uploads nothing. Back up Folia servers from the stopped volume (backup Job); the operator has to choose that path for Folia (see Contract notes).

## `job`

Backups and restores require `.qumine` and `.qumine/tmp` to be real directories when present. A restore marker must be a regular file. If validation fails, inspect the volume before retrying.

- **Backup:** archives the stopped data directory into the request's upload. The format and limits are those of live backups. A data directory that holds `.qumine/restoring`, an unfinished restore, fails the backup, live ones too, before saving is turned off: its archive would later restore partial data as complete.
- **Restore:** refuses a data directory that holds anything but `lost+found` and `.qumine`, before the download and again under the lock the extraction holds. It then works in this order:
  1. Downloads into `/data/.qumine/tmp`, not `/tmp`, which is small, and verifies the checksum before anything is extracted.
  2. Detects zip, tar.gz, tar.zst or tar from the content and extracts with `MaxBytes` applied to the download and to the bytes actually written. A zstd frame may declare a window of at most 32 MiB, which the decoder allocates at once: `zstd` levels up to 19 use 8 MiB and `--ultra -20` 32 MiB; an archive made with `--long`, `--ultra -21` or `-22` is refused.
  3. Leaves the directory empty again on failure. `.qumine/restoring` marks the extraction until the world was inspected and flushed to disk (`syncfs`), so after a killed restore or bootstrap, or a node crash, the next one clears the partial data and starts over. The sentinel's removal is on disk before the restore reports success.
  4. Moves a world with a custom `level-name` to `world` (the enforced level name), including Bukkit's `_nether` and `_the_end` folders. When one of those destinations exists too, or the world is in a subfolder (`level-name=worlds/survival`, also spelled `./worlds/survival`), the restore fails, since the server would start another world. Without a `level-name` (no `server.properties`, or none in it) and without a `world` folder, as in an export of a server folder, the only top-level folder with a `level.dat` (Bukkit's `_nether` and `_the_end` folders aside) is the world; when there are several, the restore fails and names them.
  5. Reports `Data.DataVersion` of `world/level.dat`, the world the server runs whatever `level-name` said, and the detected software, in this order: the mod loaders' own files (NeoForge, Forge, Fabric); `.qumine/software.json` when it names a loader; the jars in `mods/` (at most 32 read, from their zip directory), when they all point at the same loader (`fabric.mod.json` or `META-INF/neoforge.mods.toml`); Paper (Paper, Purpur, Folia, Spigot, Bukkit); else Vanilla when a world exists. The operator refuses to restore a world onto software that cannot open it, such as a Fabric world onto a NeoForge server.
- Backups, restores and bootstrap archives allow up to 1,048,576 entries and 64 MiB of combined names and link targets. ZIP central directories have a separate 64 MiB limit. Tar payloads count toward the restore size limit even when an entry is skipped. Loader detection checks JAR directories up to 150,000 entries and 32 MiB. An oversized mod JAR fails the addon check and is ignored when inferring the loader from a restored world.
- **Rejected entries:** absolute paths, drive letters, `..`, NUL, entries written through a symlink, symlinks pointing out of the data directory (also through other links), hard links to anything but a regular file of the archive, devices and FIFOs.
- **Skipped entries:** `__MACOSX/`, a top-level `lost+found/`, and `.qumine/tmp/` and `.qumine/restoring`, the restore's own download and sentinel. The rest of `.qumine/` is restored: it records what the runtime installed and granted.
- **An archive of a world folder**, with `level.dat` at its root and no `server.properties`, is extracted into `world/`.
- **A single top-level directory** is handled like this:
  - It is the data directory itself when it contains `server.properties` or a world (`<dir>/<world>/level.dat`), so it is stripped.
  - It is a world folder when it contains `level.dat` directly, so it becomes `world/`. A folder named `world` stays as it is.

### Regenerating terrain during a restore

Set `restore.resetDimension` to `nether` or `end` in a job request. The agent verifies and extracts the archive into an empty directory, normalizes the level name, then removes only that dimension’s `region`, `entities` and `poi` directories. The saved archive and other dimensions remain intact. Metadata and mod-specific data remain. Minecraft generates terrain on the next visit.

The job expects a single recognized Java layout under `world/DIM-1`, `world/DIM1`, the matching split Bukkit level, or `world/dimensions/minecraft/the_nether` or `the_end`. Missing terrain, linked path components, ambiguous layouts and native worlds fail the job. Require a successful result with a matching `restore.resetDimension` before using the extracted data. Omitting the option preserves the original behavior.

## Images

The [release list](../catalog/release.txt) identifies games and upstream builds. The [manifest](../charts/server/versions.json) records which runtime each game uses. One release publishes `java8`, `java11`, `java17`, `java21`, `java25` and `native` images. See the [version table](helm.md#software-and-versions).

Build a runtime locally with `make server-image RUNTIME=java25` or `make server-image RUNTIME=native`. The installer requires writable, executable temporary storage at `/tmp` and a persistent volume at `/data`. Neither image needs a writable root filesystem. The native image contains no JVM. The game is selected by `server.software.type` and `server.software.version` in the runtime config.

The server runs as UID and GID 10001 on a minimal Wolfi filesystem assembled with [Chainguard's Wolfi base](https://images.chainguard.dev/directory/image/wolfi-base/overview). The package manager stays in the build stage. All six runtime images include Bash and use BusyBox for `/bin/sh`, `tar` and common shell commands. Run `busybox --list` to see the available commands. Check scripts that depend on GNU-specific flags.

`kubectl cp` uses the server user's permissions. With a read-only root filesystem, copy uploads to a writable mount such as `/data`.

Java images include the Temurin JRE, fonts and measurement probe. Java 17 and newer omit alternate class archives for heaps without compressed pointers. Those heaps can take longer to start.

BuildKit shares the Go compiler cache across builds on the same builder. The agent, release manifest, probe and JRE have separate layers. Changing the manifest alone leaves the agent build cached.

The Wolfi builder and Temurin images are pinned by digest. Wolfi package versions can change on a fresh build, so deploy by the final image digest for repeatability. To refresh packages on a persistent builder, run `docker buildx build --load --no-cache-filter wolfi,jre-root --build-arg RUNTIME=java25 -t qumine/server:java25 .`. For native builds use `--no-cache-filter wolfi,native-root`, `RUNTIME=native` and a native tag.

### Downloads and caching

1. The agent reads the image's `/opt/qumine/versions.json`. For a bundled or separately checked selection it knows the complete installation digest before reading the cache. For an unlisted standalone release it [verifies the source files](compatibility.md#keep-restarts-reproducible) and rebuilds private launch files instead.
2. The agent copies `/data/cache/qumine-runtime` to private temporary storage, hashes the copy and checks the SHA-256 against the release. A cache hit skips all game downloads and installer runs. The agent uses the verified copy for this boot.
3. On a miss, the agent downloads verified sources. On Java it applies patches or runs the appropriate loader installer, then checks the entire prepared installation, including the launch files and libraries. Native servers use the platform-specific [binary or ZIP digest](../dist/pinned.go). A successful installation atomically replaces the cache. A verification failure stops startup.
4. The current locked game occupies one installation cache slot per volume. Switching pins replaces it on the next successful install. Cache files are excluded from world backups. An empty or restored volume needs access to the game sources again.

For a private fleet, deploy the [manifest-backed mirror](mirror.md) once. The standalone chart accepts `downloadMirrors` keyed by exact server type and passes the effective URL into both the check and run containers. Use one writable cache volume per mirror, separate from world volumes.

An optional [download proxy](helm.md#download-proxy) uses `QUMINE_DOWNLOAD_PROXY` as a URL prefix for QuMine's verified downloads. It covers game JARs, installers, Fabric and Quilt libraries, legacy logging files, Bedrock and Pumpkin. The proxy must return file bytes. A failure never causes QuMine to bypass the mirror and fetch the file directly. Forge and NeoForge installers can contact their own dependency repositories on a cold start.

For a conventional forward proxy, supply `HTTPS_PROXY=http://proxy.example.net:3128` to the container. The agent uses Go's environment proxy support and passes the host and port to the Java installers. Those installers support an HTTP proxy without credentials and hostname patterns in `NO_PROXY`. A CONNECT tunnel alone cannot cache the encrypted content. Use the cache URL above for byte reuse. Player authentication, addons, modpacks and backups use separate connections. Bedrock needs online services even with a cached installation.

For legacy releases QuMine applies [Mojang's logging guidance](https://www.minecraft.net/en-us/article/important-message--security-vulnerability-java-edition). Minecraft 1.8 through 1.16 use a checksum-verified XML file. The 1.17 line and 1.18 use `log4j2.formatMsgNoLookups`. Java 8 uses G1 without unified GC logging. Minecraft 1.8 worlds predate the Java `DataVersion` field. Their catalog numbers only order releases. Treat imported worlds without version metadata carefully.

### Catalog

The release catalog maps each software and game version to a digest-pinned shared image, the Java world data version and a loader version where applicable. Bedrock and Pumpkin use `dataVersion: 0` and separate formats. Upgrade the operator and its CRDs before applying a catalog with native entries.

```sh
go run ./cmd/catalog resolve vanilla:26.4 fabric:26.4@0.20.1
```

`resolve` checks upstream metadata. [Refresh a pin](releases.md#prepare-a-version) with `catalog lock` when preparing a new game version. Both commands are separate from publishing.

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
| `internal/zipguard` | Bound ZIP directory parsing before importing content |
| `httpapi` | HTTP API (`api/agent/v1`) and token |
| `backup` | Live and offline backups, multipart upload, restore, `job` |
| `archive` | tar.zst creation, safe extraction |
| `setup` | eula, `server.properties`, Paper YAML, `configs` |
| `addons` | Addon sync, the mod loader check |
| `modpack` | The modpack syncer |
| `bedrock` | Bedrock archive verification, dependencies, private extraction and activation |
| `modpack/mrpack` | The `.mrpack` parser, without I/O (hosting uses it too) |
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
