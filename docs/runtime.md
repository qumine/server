# Agent commands and startup

QuMine runs one persistent Minecraft server per container. `qumine-agent` installs the chosen game, supervises the process, serves the management API and runs one-shot backup and restore jobs. The same image can run under Docker, the standalone chart or [QuMine Operator](https://operator.qumine.io/docs/).

> **EULA.** The runtime writes `eula=true` only when its configuration says the [Minecraft EULA](https://aka.ms/MinecraftEULA) was accepted (`eulaAccepted`, from Helm values or the MinecraftServer's `spec.eula.accepted`). Otherwise it refuses to start with `InvalidConfig`.

## Commands

| Command | Used for |
|---|---|
| `qumine-agent check` | Inspect a target configuration and optionally a read-only world before an upgrade |
| `qumine-agent geyser` | Run Geyser Standalone for Bedrock cross-play |
| `qumine-agent bluemap` | Draw a web map of a mounted Vanilla world for Operator, on Java 25 |
| `qumine-agent bedrock-check` | Read a NetherNet server card and optionally wait for a player count |
| `qumine-agent run` (image default) | Prepare `/data`, run and supervise the server, serve the API on `:8080`. |
| `qumine-agent serve --no-server` | The API only, for file management on a stopped server's volume. |
| `qumine-agent job` | [Back up a stopped directory or restore into an empty one](jobs.md#job) using `/etc/qumine/job/request.json`. |
| `qumine-agent version` | The version. |

## Mounted configuration

The [Helm values](values.md) become two JSON documents in the release ConfigMap. The agent also works without Kubernetes. Mount these paths in the [runtime image](images.md) with UID 10001 and a writable, executable /tmp.

| Path | Override | Contents |
| --- | --- | --- |
| /etc/qumine/config/config.json | QUMINE_CONFIG | Fixed for this start. The runtime object identifies the resolved software. The server object contains eulaAccepted, software, game, JVM and content settings. |
| /etc/qumine/access/access.json | QUMINE_ACCESS | Operators and allowlist for Java, [Pumpkin](#pumpkin) or [Bedrock](#bedrock), or an empty object |
| /etc/qumine/agent/token | QUMINE_AGENT_TOKEN_FILE | Private bearer token. Without one, management requests fail. |
| /data | QUMINE_DATA | Writable world and agent state, retained between starts |

The requested `server.software` contains `type` and `version`, plus any exact build or loader selectors. The top-level `runtime` describes the matching installation. For example, the default selection without an image override produces the following shape. This example leaves EULA acceptance off, so the agent will refuse to start. Only change it after reviewing and accepting the EULA.

```json
{
  "runtime": {"type": "Paper", "version": "26.3", "dataVersion": 5023},
  "server": {
    "eulaAccepted": false,
    "software": {"type": "Paper", "version": "26.3"},
    "game": {"maxPlayers": 20, "motd": "A QuMine server"},
    "jvm": {"garbageCollector": "G1", "heapPercentage": 75, "adaptiveHeap": true},
    "timeZone": "UTC",
    "proxyProtocol": "None",
    "properties": [],
    "addons": []
  }
}
```

Use the [access example](values.md#content-and-access) as the shape of `access.json`, without the outer `access` key. For unlisted Java releases Helm sets `runtime.resolve` for upstream lookup. A [trusted lock](compatibility.md#keep-restarts-reproducible) supplies concrete pins and `runtime.installSHA256` instead. Do not edit the release ConfigMap directly.

To inspect the [wire format](../api/runtime/v1/runtime.go) for your own release, run the following in a private terminal.

```sh
kubectl -n games get configmap survival-server -o jsonpath='{.data.config\.json}' | jq .
kubectl -n games get configmap survival-server -o jsonpath='{.data.access\.json}' | jq .
```

## `run`

Keep the rendered Java and Bedrock `server.properties`, Pumpkin TOML, Paper, Spigot, Leaf and managed configuration files at or below 4 MiB each. Startup and live access merges allow up to 16 MiB per operator or allowlist file. The status report reads up to 1 MiB of each game file and up to 16 MiB of the agent's own `.qumine/access.json`. Volume reads must resolve to regular files inside the data directory.

Optional `server.worldPolicy` defaults to `Auto`. Before starting the API or preparing the volume, `RequireExisting` requires a nonempty regular `world/level.dat` for Java or Pumpkin, or `worlds/world/level.dat` for Bedrock. Complete a restore before using this mode. `RequireNew` refuses an existing save and cannot be combined with an archive bootstrap. [Change the policy after first boot](helm.md#world-policy). Both strict modes reject unfinished restores and check for misplaced saves at the volume root and in immediate subdirectories of the root and `worlds/`. These checks do not verify world identity or replace compatibility checks.

After these checks the API starts (`/healthz` 200, `/readyz` 503, status `Starting`), then the agent prepares the data directory. A failure exits 1 and writes `<Reason>: <message>` to the termination log. Reasons include `InvalidConfig`, `BootstrapFailed`, `AddonDownloadFailed`, `AddonChecksumMismatch`, `AddonConflict`, `AddonIncompatible`, the `Modpack…` reasons ([pack errors](content.md#reasons)), `ConfigFailed` ([managed configuration](#managed-configuration)), `PrepareFailed`, `ServerExited` and `AgentAPIFailed`. The operator can map them onto the `Ready` condition. Use relative links inside `/data`. Absolute symlinks or links that escape the data directory can prevent startup.

The sequence below describes Java. See [Pumpkin](#pumpkin) and [native settings](helm.md#bedrock-and-pumpkin) for the others.

1. **Config and game selection.** The agent checks EULA acceptance and reads the [bundled defaults](../charts/server/versions.json). For Java, [upstream resolution](compatibility.md) can supply other versions and exact pack loaders. An invalid pin, incompatible JVM or conflicting operator metadata prevents startup. A custom image can still supply a fixed `runtime.json` through `QUMINE_RUNTIME_INFO`, but only while `QUMINE_RUNTIME` is empty. Clear it in an image built from a QuMine image.
2. **Bootstrap** runs on an empty volume or resumes after interrupted extraction.
   - `archive`: downloaded into the data volume, verified, then extracted with the restore code. Applied once: a marker in `.qumine/bootstrap.json` stops a re-import when the archive had no world or the world is deleted later.
   - `newWorld`: applied through `server.properties` during property setup.
3. **Install.** The agent checks world compatibility and [prepares the game](images.md#downloads-and-caching). It stages and applies the [Java modpack](content.md#the-modpack) before writing game settings. Bedrock validates and activates [its own packs](bedrock.md). The software marker in `.qumine/software.json` is updated only after preparation succeeds.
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
6. **Addons** are downloaded over https and verified with sha256 or sha512. They are cached by checksum under `cache/qumine/addons/`, which backups leave out and the runtime does not clean behind a symbolic link, and installed to `plugins/<name>.jar`, `mods/<name>.jar` or `world/datapacks/<name>.zip`.
   - Mods are checked before any is installed, see [`Mod` addons](content.md#mod-addons).
   - A path the modpack installed (recorded in `.qumine/modpack.json`) is not the addons' own: an addon there fails the start with `AddonConflict`.
   - The runtime records what it installed in `.qumine/addons.json`.
   - A dropped addon is uninstalled, unless someone changed the file since. A removal that fails (a read-only `plugins/`, or a file that cannot be read, which is not a changed one) fails the start with `AddonDownloadFailed` and the file stays recorded, so the next start retries it.
   - A file uploaded under an addon's name, or an installed addon's file changed since, is never overwritten: the start fails with `AddonConflict`. A byte-identical file is adopted.
7. **Managed plugin configuration** from Operator or a custom runtime config is merged after addons. See [managed configuration](#managed-configuration).
8. **`ops.json` and `whitelist.json`** are merged, not overwritten. Every listed entry is present, entries added in game are kept, and entries the runtime added are removed once they are no longer listed (tracked in `.qumine/access.json`). A file that cannot be read, such as a hand edit with a syntax error, is moved to `<name>.bak` with a warning and replaced.
   - Allowlist names without a UUID are resolved once with Mojang and the result is kept. A name whose lookup fails is left out, and once the server runs it is retried like a live access change.
   - On a Java server with a Bedrock translator, players with a `.name` identity need a UUID.
9. **JVM.** The agent chooses [heap, CPU and garbage collector settings](runtime.md#jvm-sizing) at startup.
    - It passes `-XX:+PerfDisableSharedMem`, `-XX:+ExitOnOutOfMemoryError` and `-XX:+DisableExplicitGC`. On Java 11 and later it logs collections to `/tmp/qumine-gc.log` for the [HTTP API](api.md#http-api). The log rotates inside the container. Java 17 and later also log the maximum heap capacity. On Java 11 the agent estimates it from the container memory limit and the heap percentage. Without a limit it reports the current heap capacity instead.
    - It adds the spec's `-D` properties and skips blocked prefixes.
    - Agent-owned options set the time zone, plain console mode, logging configuration and the absolute path to any unpacked game bundle.
    - The agent launches the prepared JAR or loader argument file from `/tmp/qumine-runtime` with `/data` as the working directory. The game gets `TZ` and `HOME=/tmp`. The agent strips `QUMINE_*` from the game environment and preserves `GEYSER_*` for a configured translator.

### Before Minecraft 1.7.6

The game keeps operators in `ops.txt` and the allowlist in `white-list.txt`, as names without UUIDs. The agent merges the access file into them on the same terms as the JSON files.

- **An operator has every permission.** An operator listed below level 4 gets none, and the agent logs it. `bypassesPlayerLimit` has no effect.
- **A name is all the server checks.** The agent writes an operator only once Mojang confirms that the name still belongs to the listed UUID. It does not repeat that check at later starts, and does not check allowlist names. If a player changes their name, whoever takes the old one also takes its place on both lists. Remove the entry then.
- The status API counts a player added in game as invalid when it does not know their UUID.
- An upgrade to 1.7.6 or later converts both files. The agent first removes the entries it added that are no longer listed.

### Pumpkin

The agent merges its settings into `pumpkin.toml` at every start. Pumpkin rewrites that file itself, so comments are lost.

- **Properties** are dotted keys, such as `networking.java.view_distance` or `pvp.enabled`. `true`, `false` and plain numbers are typed, and anything else is text. Separate the entries of `initial_enabled_packs`, `initial_disabled_packs` and the plugin permission lists with commas. A property you remove returns to Pumpkin's default. The agent records them in `.qumine/pumpkin.json`. A value over a whole section fails the start with `ConfigFailed`. Pumpkin itself ignores a key it does not know, and replaces a value of the wrong type with its default and a line in the log. Version 0.3.0 also has settings without effect, such as `allow_flight`.
- **Always enforced:** the world name, both listeners, sign-in, encryption, player limits and accepted transfers. Query, the management server, telemetry, the update check and every forwarding mode are off. Reserved properties are skipped with a warning. `world.chunk.type` is reserved because Pumpkin would generate an existing world anew in another format.
- **Difficulty** is set with `/difficulty` once the server accepts players, except in a hardcore world, which is locked to Hard.
- **Access** works as described under [access changes](#access-changes), with the lists in `data/ops.json` and `data/whitelist.json`. Pumpkin forgets `/whitelist on` and `/whitelist off` at the next start, so the agent writes its own changes to `white_list`, and a switch made in game lasts until the next start or access change. An allowlist turned on in the file stays on while `access` has none. The status leaves `access` out until operators or an allowlist were set once.
- **PROXY v2** needs 26.4 or later.
- **Bedrock** (`server.bedrock`) opens Pumpkin's listener on TCP and UDP 19132. Names get a leading `.` and underscores for spaces. A Bedrock player's UUID comes from their Xbox account, so an allowlist entry needs it. A player who tried to join can be added by name in the console, and the agent reports the UUID. Keep `nethernet-key.der` with the world: returning clients check it.

### Bedrock

Bedrock Dedicated Server knows players by Xbox ID (XUID), so its lists have their own `bedrock` section in the access file. The other lists are refused there, and this section elsewhere.

```json
{
  "generation": 7,
  "bedrock": {
    "operators": [{"xuid": "2535400000000001", "name": "Good Player"}],
    "allowlist": {"enabled": true, "players": [{"name": "Another Player"}]}
  }
}
```

- **Who wins.** As on Java, a new `generation` asserts the lists, and in-game changes stand until the next one. The agent removes only what it added. Without the `bedrock` section, a server that never had one keeps its files as they are.
- **Operators** need an XUID and a name. An operator taken off the list gets the default role again. Member and visitor roles in `permissions.json` stay.
- **Allowlist** entries can have a name only. The spelling must match exactly, capitals included. The server adds the XUID when that player first joins, and the entry then follows the account through a rename. Operators are always on the allowlist, because Bedrock has no exception for them. `enabled` replaces the `allow-list` property.
- **Live changes** apply within seconds. The agent has the server read the files again, checks that the server didn't overwrite them, and kicks players online who are no longer on the allowlist. A change that fails is retried.
- **Refused joins** are not logged by the server, so nothing can report them.

The authenticated status reports the server's lists as `bedrockAccess`, in-game changes included, and the XUIDs of players online in `roster.xuids`.

## Supervision

- The agent is PID 1 and reaps orphans. Console commands go to the server's stdin. stdout and stderr pass through to the container log and fill a 10 000-line ring buffer for `/v1/logs`.
- **Readiness** requires a valid Java status ping on `127.0.0.1:25565` or a populated Bedrock server card from `GET /v1/join` on TCP 19132. An empty card during startup is not ready. The Java check sends a PROXY v2 `LOCAL` header when configured. Legacy Paper pins through 1.17.1 use plain TCP. Three consecutive ping failures clear readiness.
- **Optional graceful stop.** Set `qumine-agent run --unresponsive-timeout=5m` to request a stop after five minutes of continuous ping failures. The default is zero (disabled). After the first success, timing starts at the first failed ping. A failed ping must reach both the timeout and the three-failure threshold. Any success clears the streak. The full timeout must also pass without a live backup or save pause, and an unconfirmed save-on blocks the request.
  - The agent sends the usual `stop` command once. It sets no kill deadline and never relaunches the game. A hung process may need intervention. A clean stop exits 0, so an on-failure policy can leave the server down. Configure restart policy in the container supervisor or Operator.
- **Stop.** On SIGTERM the agent first cancels a running backup or save pause, which turns saving back on in case the server does not stop (the stop itself saves the world even with saving off). It then sends `stop`, waits, and exits with the server's exit code.
  - A clean in-game `/stop` and a stop after SIGTERM both exit 0.
  - A second signal sends SIGTERM to the game process, a third SIGKILL, also while the first stop still waits for a backup.
  - Once stopping, new backups and save pauses get 409.
  - A crash exits with the server's code and writes `ServerExited` with the last log lines.
  - If the agent API stops on its own, the server cannot be managed: it is stopped like at SIGTERM and the agent exits 1, writing `AgentAPIFailed` with the error. `serve --no-server` exits 1 too, without a termination message.
  - However the server exits, a running backup is cancelled and its spool file removed before the agent exits.

## Managed configuration

Use [`configs` in standalone Helm](helm.md#plugin-configuration-and-ports). For a managed server use `spec.configs`. Files must be regular files under `plugins/` or `config/` with the matching extension. Exclude symlinks, agent-owned files and `config/paper-global.yml`. Invalid paths, parse errors and files over 4 MiB cause `ConfigFailed`.

Properties use literal keys, YAML uses dotted paths and HOCON uses top-level keys. Changes preserve unrelated settings and comments. When a YAML or HOCON file repeats a key, the last entry is changed because that is the one that counts. In YAML and HOCON only plain integers, decimals and lowercase true or false become typed values. Values such as 007 and yes stay strings.

Two kinds of YAML edit fail with `ConfigFailed` and leave the file as it is. One is a change to a file with more than one document. The other is a change that would alter other keys through an anchor or alias. Write the shared value out in the file, then restart. A file that already has the configured values is never rewritten or refused.

## Access changes

The standalone Java chart updates allowlist players and `enabled` without restarting the Pod. Allow time for Kubernetes to project the ConfigMap. The agent checks the access file for changes every five seconds and retries failed updates. The standalone default generation of zero reasserts configured access on startup. With Operator, a new generation reasserts the lists. In-game changes otherwise persist between starts. Entries added in game remain unless explicitly managed.

Live operator changes require a verified name and UUID. If a live grant would exceed the requested level, the agent withholds or revokes it until restart, when it can write exact levels by UUID. Changes to `enforce` and `bypassesPlayerLimit` also take effect on restart. Check [status](status.md) for differences.

## JVM sizing

Java 8 and 11 images require G1. At each launch the agent reads the Java major version from the prepared `runtime.json` and the container's hard limits from cgroup v2 or v1. Changes take effect on the next start.

**Maximum heap.** With the chart default `jvm.heapPercentage: auto`, the agent sets `-XX:MaxRAMPercentage` from the hard memory limit at launch. Small servers leave a larger share for the agent and JVM memory outside the heap. Between the limits below, the percentage changes linearly.

| Container limit | Heap percentage | Maximum heap target |
| --- | ---: | ---: |
| 2 GiB or less | 65% | 1.30 GiB at 2 GiB |
| 3 GiB | 75% | 2.25 GiB |
| 4 GiB | 78% | 3.12 GiB |
| 6 GiB | 82% | 4.92 GiB |
| 8 GiB | 85% | 6.80 GiB |
| 12 GiB | 88% | 10.56 GiB |
| 16–32 GiB | 90% | 14.40–28.80 GiB |

Above 32 GiB the target is the larger of 28.8 GiB and 75% of the limit. The target stays at 28.8 GiB up to a 38.4 GiB limit, so G1 keeps compressed object references longer than it would at a constant 90%. For workloads with heavy native allocations, set a lower fixed percentage and check [container and heap metrics](monitoring.md#reading-the-metrics).

**Runtime JSON.** The chart translates `auto` to `server.jvm.adaptiveHeap: true` with a required numeric `heapPercentage` of 75. Older agents ignore the new field. They and agents without a readable limit use the numeric percentage. Without `adaptiveHeap`, the numeric percentage stays fixed, including an explicit 75. Direct JSON writers should always supply an integer from 25 to 90 for `heapPercentage`.

**Initial heap.** With a known memory limit, the initial heap targets the smallest of the maximum heap, half the container limit and 1 GiB. HotSpot can round to region boundaries. Skipping `AlwaysPreTouch` avoids touching every heap page at startup. Some allocation work can move to later ticks as the heap grows.

**Processors.** The agent rounds a finite CPU quota up to whole processors and caps it at the CPUs available to the process. It passes this count as [`-XX:ActiveProcessorCount`](https://docs.oracle.com/en/java/javase/25/docs/specs/man/java.html) for thread pool sizing. CPU requests do not cap the JVM. Without a readable quota, HotSpot detects the processor count itself. Without a readable memory limit, HotSpot chooses the initial heap. Set a memory limit in production so the heap percentage applies to the intended budget.

**Garbage collection.** The agent honors the configured collector. Both collectors use compact object headers on Java 25 and later.

- **G1** is the default. QuMine selects it with `-XX:+UseG1GC` and leaves region size, generation sizing, pause targets and GC worker counts to [HotSpot](https://docs.oracle.com/en/java/javase/25/gctuning/garbage-first-garbage-collector-tuning.html).
- **ZGC** sizes its own workers. Java 17 uses the original collector. Java 21 and 22 receive `-XX:+ZGenerational`, and Java 23 and later use generational ZGC by default.

## Check an upgrade

Run this from a Server checkout with the candidate runtime JSON. The optional `--data` argument should point at a read-only snapshot of the old world. Inside a release image the agent uses the embedded manifest by default.

```sh
go run ./cmd/qumine-agent check --config config.json --versions charts/server/versions.json --data ./world-snapshot
```

A successful check prints JSON with the selected runtime, pack information when applicable and `worldChecked`. A failure exits nonzero with the reason. The check does not start Minecraft, install the game or write into the world. Without `--data`, the agent validates the policy value and reports `worldChecked: false`. Supply a data directory to check the world policy, world format, known Java data version, the oldest version a Bedrock world allows, the version that last ran a Pumpkin world, modpack and individual addon destinations, available space and existing Bedrock pack activations. Legacy worlds without a recorded Java data version cannot establish a downgrade on their own.

Read the report before upgrading.

- Compare `savedDataVersion` with `runtime.dataVersion`. The saved value is absent without a known Java world version. A higher target can upgrade the save. Back up first. A known downgrade fails the check.
- `modpackChanges` lists relative paths to add, replace, remove or preserve, including edits left behind when dropping a pack. `saveOriginal` marks replacements that first move the old file aside. Unchanged files are omitted. Without a snapshot the plan assumes an empty volume. On a cached restart a deleted override stays deleted.
- `modpack.downloadBytes` is the full indexed file total. `modpackChanges.downloadBytes` estimates distinct remote files still needed after checking installed files and cache hashes. `stagingBytes` includes those files, uncached bundled files and temporary override extraction. These estimates exclude the archive itself, runtime, separate addons, world growth and filesystem overhead such as copies when hard links are unavailable.
- For Fabric, `fabric.inspected` counts readable top-level mod manifests from bundled JARs, matching installed or cached files and separately downloaded addons. `fabric.incomplete` and `fabric.unchecked` identify gaps such as remote index entries and unreadable metadata. The check uses temporary space for one embedded JAR at a time. Warnings flag client-only mods, duplicate IDs and required IDs missing from the inspected server mods. They do not fail the check. Nested JARs, unmanaged mods and dependency version ranges between mods are outside this scan.

A Helm or operator check verifies the candidate pack without mounting the world. A local server ZIP uses a separate read-only import mount. For a Modrinth pack it checks the index, loader, game, paths and addon conflicts. It requests the first byte from each distinct required server file, trying alternate sources if needed. Startup verifies the full file digests before replacing mods. For a server ZIP, the check reads the selected entries and checks for path and addon conflicts. The Bedrock check reads the selected manifests and archive contents. A check cannot predict mod code behavior or a successful player login.

On a standalone installation the game Pod prepares the world. The operator can first check an additional selection with a volume-free Job. The Job has no world claim, server token or object-store request. `check --prepare-runtime` additionally prepares an upstream release with its installer and reports the installation digest. It requires EULA acceptance in the config and the corresponding shared image. See [candidate checks and locks](compatibility.md#keep-restarts-reproducible).

Upgrade checks also download each individually managed addon to temporary storage and validate its checksum and mod loader. Only one such file needs space at a time. With `--data`, a conflicting plugin, mod or datapack returns `AddonConflict`. Identical files and unchanged runtime-managed files pass without modifying the snapshot. For Fabric, the check reads direct `fabricloader` and `minecraft` requirements and exclusions from [fabric.mod.json](https://wiki.fabricmc.net/documentation:fabric_mod_json_spec#versionrange). It handles numeric releases, comparisons, wildcards and alternative ranges. The loader still decides prerelease syntax, overrides, nested dependencies and interactions among mods. A preflight cannot guarantee that third-party code starts successfully.
