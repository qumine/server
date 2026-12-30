# Agent commands and startup

`qumine-agent` is the entrypoint of every runtime image. It installs the game, supervises it, serves the management API and runs backup and restore jobs. The same image works with Docker, the standalone chart and [QuMine Operator](https://operator.qumine.io/docs/).

> **EULA.** The agent writes `eula=true` only if its configuration has `eulaAccepted`, which comes from your Helm values or the MinecraftServer's `spec.eula.accepted`. Otherwise it refuses to start with `InvalidConfig`. Read the [Minecraft EULA](https://aka.ms/MinecraftEULA) first.

## Commands

| Command | Used for |
|---|---|
| `qumine-agent run` (image default) | Prepare `/data`, run the server and serve the API on `:8080` |
| `qumine-agent check` | [Check an upgrade](#check-an-upgrade), optionally with a read-only copy of the world |
| `qumine-agent job` | [Back up a stopped server or restore into an empty volume](jobs.md#job), as described in `/etc/qumine/job/request.json` |
| `qumine-agent serve --no-server` | Serve the API without the game, to manage the files of a stopped server |
| `qumine-agent geyser` | Run Geyser Standalone for [Bedrock cross-play](helm.md#bedrock-players-on-java) |
| `qumine-agent bluemap` | Draw a web map of a mounted Vanilla world for Operator, on Java 25 |
| `qumine-agent bedrock-check` | Read a Bedrock server card and optionally wait for a player count |
| `qumine-agent version` | Print the version |

## Mounted configuration

The chart turns your [Helm values](values.md) into two JSON files in a ConfigMap. Without Kubernetes, mount them yourself. The image runs as UID 10001 and needs a writable, executable `/tmp`.

| Path | Override | Contents |
| --- | --- | --- |
| `/etc/qumine/config/config.json` | `QUMINE_CONFIG` | `server` holds the EULA acceptance, software, game, JVM and content settings. `runtime` names the installation that belongs to it. Read once per start. |
| `/etc/qumine/access/access.json` | `QUMINE_ACCESS` | Operators and allowlist for Java, [Pumpkin](#pumpkin) or [Bedrock](#bedrock), or an empty object. If the variable is set, as Operator does, the file must exist. |
| `/etc/qumine/agent/token` | `QUMINE_AGENT_TOKEN_FILE` | Bearer token for the API. Without one, management requests fail. |
| `/data` | `QUMINE_DATA` | The world and the agent's state. Writable, kept between starts. |

This is the default configuration. The EULA is not accepted in it, so the agent refuses to start until you review the EULA and change that.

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

`server.software` can also name an exact build or loader. For an unlisted Java version, the chart sets `runtime.resolve` so the agent looks it up. A [lock](compatibility.md#keep-restarts-reproducible) provides exact versions and `runtime.installSHA256` instead. `access.json` looks like the [access example](values.md#content-and-access) without the outer `access` key. The Go types are the full [format reference](../api/runtime/v1/runtime.go).

To see the files of your release, run this in a private terminal. Change your Helm values, not the ConfigMap.

```sh
kubectl -n games get configmap survival-server -o jsonpath='{.data.config\.json}' | jq .
kubectl -n games get configmap survival-server -o jsonpath='{.data.access\.json}' | jq .
```

## `run`

**World policy.** `server.worldPolicy` is `Auto` by default. The other two policies check the volume before the agent changes it:

- `RequireExisting` needs a nonempty regular file at `world/level.dat` for Java and Pumpkin or `worlds/world/level.dat` for Bedrock.
- `RequireNew` refuses an existing world and cannot be combined with an archive bootstrap.

Both reject an unfinished restore and a world in the wrong folder. Neither can tell whether it is the *right* world. See [when to use each policy](helm.md#world-policy).

**Damaged worlds.** Before the agent installs anything, it looks for a Java world. `world/level.dat` or `world/level.dat_old` is a world the game can open. If neither is there but `world/` has other saved files, such as regions, players or data of a mod, the server doesn't start and reports `InvalidConfig`: the game would create a new world in the remains of the old one. Restore a backup or put `level.dat` back. For a new world, move the files away. In a restored or uploaded archive, a world with `level.dat` always comes first. `level.dat_old` counts only if no world there has more. If it isn't clear which world the server ran, or all of them are in folders that the server wouldn't use, the archive is refused and the message says what to change. Datapacks, `serverconfig/`, `paper-world.yml`, `resources.zip`, `icon.png` and `session.lock` don't count. A first start that ended before its world was saved can go on, which `.qumine/new-world.json` records.

v0.9.3 and earlier don't write that file. If such a release was stopped during its very first start, after the game had already written files but before it saved the world, the server doesn't start after the upgrade. Nobody has played in that world yet: move everything in `world/` away and start again. To be safe, first look into `world/playerdata/` and `world/players/`. If there are files, someone did play, so restore a backup instead.

**Failures.** The API then starts (`/healthz` 200, `/readyz` 503, status `Starting`) and the agent prepares the volume. If that fails, it exits 1 and writes `<Reason>: <message>` to the termination log. Operator can show the reason in the `Ready` condition. The reasons are `InvalidConfig`, `BootstrapFailed`, `PrepareFailed`, `ConfigFailed` ([managed configuration](#managed-configuration)), `ServerExited`, `AgentAPIFailed`, and those of [addons and packs](content.md#reasons).

**Files.** Links on the volume must be relative and stay inside `/data`, or the start can fail. Each game or plugin configuration file the agent edits can have up to 4 MiB, and each operator or allowlist file 16 MiB. The status report reads only 1 MiB of those lists.

These are the steps for Java. [Pumpkin](#pumpkin) and [Bedrock](bedrock.md) differ.

1. **Select the game.** The agent checks the EULA and looks the version up in the [bundled defaults](../charts/server/versions.json) or [upstream](compatibility.md). The server does not start if the version, build or loader is invalid, Java is incompatible or Operator's data contradicts itself. A custom image can name a fixed `runtime.json` in `QUMINE_RUNTIME_INFO`, but only if `QUMINE_RUNTIME` is empty. Clear it if you build on a QuMine image.
2. **Bootstrap** an empty volume, or resume an interrupted one.
   - `archive`: downloaded to the volume, verified and extracted like a restore. This happens once. `.qumine/bootstrap.json` prevents a second import, even if the archive had no world or someone deletes the world later.
   - `newWorld`: written to `server.properties` in step 4.
3. **Install.** The agent checks that the version can open the world, [prepares the game](images.md#downloads-and-caching) and applies the [modpack](content.md#the-modpack).
4. **`server.properties`** is updated. Characters outside printable ASCII become `\uXXXX`, so every Minecraft version reads the file the same way.
   - Always set:
     - `server-ip=`, `server-port=25565`, `online-mode=true`, `level-name=world`
     - `enable-rcon=false`, `enable-query=false`, `enable-jmx-monitoring=false`, and `management-server-enabled=false` from 1.21.9
     - `white-list` and `enforce-whitelist`, from the access file
     - `prevent-proxy-connections=false`. Behind Gateway the check would reject logins, because the server sees Gateway's address, or because a player used IPv6 for one connection and IPv4 for the other. `online-mode` already authenticates every player.
     - `accepts-transfers=true` from 1.20.5. Gateway holds players while the server starts and then transfers them back to it. A transferred login is authenticated like any other.
   - For Minecraft 1.8.1 to 1.11.2: `use-native-transport=false`, unless the Java is 8. Nobody could join on amd64 otherwise.
     - An image of your own that leaves out its `javaMajor` gets it too.
     - After an upgrade to 1.12 or later, the agent removes it.
     - A value in your `properties` comes first. Without it, the agent's `false` applies again. With `true`, players can't join on amd64.
     - In the file, a `false` from before stays, and so does what you change after the agent set it. A `true` from before becomes `false`, because the game writes that itself.
   - From your configuration: `motd`, `max-players`, `difficulty`, `gamemode`, `hardcore` and your properties. Properties that are always set are skipped with a warning.
   - If you remove a setting from the configuration, the game's default applies again. Only `allow-flight` goes back to what [the modpack asked for](content.md#settings-for-a-new-world) in this world, if it did. The agent tracks what it set in `.qumine/properties.json`. It keeps everything else in the file.
   - `level-seed`, `level-type`, `generator-settings` and `generate-structures` are written only while there is no world.
   - A server ZIP's [`level-type` and `allow-flight`](content.md#settings-for-a-new-world) are used for a new world unless the configuration sets them.
5. **Paper, Purpur, Leaf and Folia:** `proxies.proxy-protocol` in `config/paper-global.yml` follows `server.proxyProtocol`, which can be `V2` from Paper 1.18.2 build 360 and Purpur 1.18.2 build 1630. An earlier version or build refuses to start with it. **Close the game port to everyone but the gateways you trust:** whoever reaches it can claim any player's address in the header. Before 1.19 the setting is `settings.proxy-protocol` in `paper.yml`. If a newer version finds a `paper.yml`, such as after an upgrade or an import, the agent sets it there too and Paper migrates the file. Velocity forwarding (`proxies.velocity.enabled`, or `settings.velocity-support.enabled` in `paper.yml`) and BungeeCord forwarding (`settings.bungeecord` in `spigot.yml`) are forced off, because they trust identities from a proxy and would defeat `online-mode`. Other keys and comments stay.
6. **Addons** are downloaded over HTTPS, checked against their SHA-256 or SHA-512 and installed as `plugins/<name>.jar`, `mods/<name>.jar` or `world/datapacks/<name>.zip`. Downloads stay in `cache/qumine/addons/`, which backups leave out. If that path contains a symbolic link, the agent does not clean it.
   - The agent [checks mods](content.md#mod-addons) before it installs any.
   - It records what it installed in `.qumine/addons.json` and never overwrites another file. If the path holds a file you uploaded, a changed addon or a modpack's file, the start fails with `AddonConflict`. An identical file is adopted.
   - An addon you drop is removed, unless its file changed since. If the removal fails, the start fails with `AddonDownloadFailed` and the next start tries again.
7. **[Managed configuration](#managed-configuration)** of plugins and mods is written.
8. **`ops.json` and `whitelist.json`** are merged. Every listed entry is added, entries added in game stay, and entries the agent added are removed once you no longer list them (`.qumine/access.json` tracks them). A file it cannot read, for example after a typo, is renamed to `<name>.bak` with a warning and replaced.
   - An allowlist name without a UUID is looked up once with Mojang. If that fails, the name is left out and tried again while the server runs.
   - Bedrock players who join a Java server through a translator have names that start with `.`, and need a UUID.
   - Once all this has succeeded, the agent records the software in `.qumine/software.json`.
9. **Java** starts from the prepared copy in `/tmp/qumine-runtime`, with `/data` as the working directory.
   - The agent sets the [heap, CPU and garbage collector options](#jvm-sizing), the time zone, a plain console, logging and the paths of unpacked files. It adds your `-D` properties and skips blocked prefixes.
   - It always passes `-XX:+PerfDisableSharedMem`, `-XX:+ExitOnOutOfMemoryError` and `-XX:+DisableExplicitGC`.
   - The game gets `TZ` and `HOME=/tmp`. `QUMINE_*` variables are removed, and `GEYSER_*` variables stay for a translator.
   - From Java 11, garbage collections are logged to `/tmp/qumine-gc.log` for the [status API](status.md#resources). Java 17 and later log the maximum heap too. On Java 11 the agent estimates it from the memory limit and heap percentage, or reports the current heap capacity if there is no limit.

### Before Minecraft 1.7.6

The game keeps operators in `ops.txt` and the allowlist in `white-list.txt`, as names without UUIDs. The agent merges the access file into them on the same terms as the JSON files.

- **An operator has every permission.** An operator listed below level 4 gets none, and the agent logs it. `bypassesPlayerLimit` has no effect.
- **The server checks only the name.** The agent adds an operator once Mojang confirms that the name belongs to the listed UUID. It does not check again at later starts and does not check allowlist names. If a player changes their name, whoever takes the old name also takes their place on both lists, so remove the entry then.
- If the agent does not know the UUID of a player added in game, the status API counts that entry as invalid.
- An upgrade to 1.7.6 or later converts both files. The agent first removes the entries it added that you no longer list.

### Pumpkin

The agent merges its settings into `pumpkin.toml` at every start. Pumpkin rewrites that file itself, so comments are lost.

- **Properties** are dotted keys, such as `networking.java.view_distance` or `pvp.enabled`. `true`, `false` and plain numbers keep their type, and anything else is text. Separate the entries of `initial_enabled_packs`, `initial_disabled_packs` and the plugin permission lists with commas. A property you remove returns to Pumpkin's default (`.qumine/pumpkin.json` tracks them).
- **Wrong properties:** a value for a whole section fails the start with `ConfigFailed`. Pumpkin ignores a key it does not know, and replaces a value of the wrong type with its default and a line in the log. In version 0.3.0, some settings have no effect, such as `allow_flight`.
- **Always set:** the world name, both listeners, sign-in, encryption, player limits and accepted transfers. Query, the management server, telemetry, the update check and every forwarding mode are off. These properties are skipped with a warning. So is `world.chunk.type`, because Pumpkin would generate an existing world anew in another format.
- **Difficulty** is set with `/difficulty` once the server accepts players, except in a hardcore world, which is locked to Hard.
- **Access** works as described under [access changes](#access-changes), with the lists in `data/ops.json` and `data/whitelist.json`. An allowlist turned on in `pumpkin.toml` stays on until you configure one. A `/whitelist on` or `/whitelist off` in game lasts until the next start or access change. The status shows `access` only once you have set operators or an allowlist.
- **PROXY v2** needs 26.4 or later.
- **Bedrock** (`server.bedrock`) opens Pumpkin's listener on TCP and UDP 19132. Names get a leading `.` and underscores for spaces. A Bedrock player's UUID comes from their Xbox account, so an allowlist entry needs it. To find it, let the player try to join and add them by name in the console. The agent then reports the UUID. Keep `nethernet-key.der` with the world, because returning clients check it.

### Bedrock

Bedrock Dedicated Server knows players by Xbox ID (XUID), so its lists have their own `bedrock` section in the access file. The other lists are refused there, and this section elsewhere. The standalone chart has no setting for it.

```json
{
  "generation": 7,
  "bedrock": {
    "operators": [{"xuid": "2535400000000001", "name": "Good Player"}],
    "allowlist": {"enabled": true, "players": [{"name": "Another Player"}]}
  }
}
```

- **Who wins.** As on Java, a new `generation` applies the lists, and changes made in game stand until the next one. The agent removes only what it added. A server that never had a `bedrock` section keeps its files as they are.
- **Operators** need an XUID and a name. An operator you remove gets the default role again. Member and visitor roles in `permissions.json` stay.
- **Allowlist** entries can have a name only, spelled exactly, capitals included. The server adds the XUID when that player first joins, and the entry then follows the account through a rename. Operators are always on the allowlist, because Bedrock has no exception for them. `enabled` replaces the `allow-list` property.
- **Live changes** apply within seconds. The agent has the server read the files again, checks that the server did not overwrite them, and kicks players who are no longer on the allowlist. A change that fails is retried.
- **Refused joins** are not logged by the server, so nothing can report them.

The status API reports the server's lists as `bedrockAccess`, including changes made in game, and the XUIDs of players online in `roster.xuids`.

## Supervision

The agent is PID 1 and reaps orphaned processes. It sends console commands to the server's stdin. The server's output goes to the container log, and `/v1/logs` keeps the last 10,000 lines.

**Readiness.** The server is ready once it answers a status ping on `127.0.0.1:25565`, or on Bedrock a filled-in server card on TCP 19132. Three failed pings in a row clear readiness. If PROXY v2 is configured, the ping starts with a `LOCAL` header, except on legacy Paper builds through 1.17.1.

**Hung servers.** By default the agent never stops a server that no longer answers. With `qumine-agent run --unresponsive-timeout=5m` it sends `stop` once after five minutes of failed pings in a row, and at least three of them.

- Counting starts after the first successful ping. Any success, live backup or save pause starts it over. An unconfirmed `save-on` blocks the stop.
- The agent does not kill the process or start it again, so a hung game may still need you.
- After a clean stop of a server that accepted players the exit code is 0, so an on-failure restart policy can leave the server down. Set the policy in your container supervisor or Operator.

**Stopping.**

- On SIGTERM the agent cancels a running backup or save pause and tries to turn saving back on, then sends `stop` and exits with the server's exit code. The server saves the world when it stops, even with saving off.
- A second signal sends SIGTERM to the game and a third SIGKILL, even while the first still waits for a backup.
- New backups and save pauses get 409 from then on.
- A clean `/stop` in game and a stop after SIGTERM both exit 0.
- After a crash, the agent exits with the server's code and writes `ServerExited` with the last log lines. If the server stops with code 0 before it ever accepted players, as Forge and NeoForge do when a mod fails to load, the agent exits 1 and writes `ServerExited` too, unless someone sent it `stop`.
- If mods keep a server from starting, up to four lines follow the first and say which: `cause: fastquit only works on clients`, `cause: fastquit failed to load` if the log doesn't show why, or `cause: chipped requires athena, which is missing`. They have mod IDs alone, each one read from the installed mods. Then comes `last output:`, and after it the log lines: whatever looks like a cause there was written by a mod or a player. The agent recognizes the errors of Fabric, Quilt, Forge and NeoForge, and logs the causes too.
- If the API fails, the agent stops the server as on SIGTERM, exits 1 and writes `AgentAPIFailed`. `serve --no-server` also exits 1, without a termination message.
- A running backup is always cancelled, and its temporary file removed, before the agent exits.

## Managed configuration

Set keys in plugin and mod configuration files with [`configs` in the chart](helm.md#plugin-configuration-and-ports) or `spec.configs` on a MinecraftServer. Files must be regular files under `plugins/` or `config/` with the extension of their format. Symbolic links, `config/paper-global.yml` and files the agent installed are not allowed. A forbidden path, a file that does not parse or one over 4 MiB fails the start with `ConfigFailed`.

- Properties files take literal keys, YAML dotted paths and HOCON top-level keys.
- Other settings and comments stay. If a YAML or HOCON file repeats a key, the last one is changed, because that is the one that counts.
- In YAML and HOCON, only plain integers, decimals and lowercase `true` or `false` become typed values. `007` and `yes` stay strings.
- YAML files with several documents, and changes that would alter other keys through an anchor or alias, fail with `ConfigFailed` and leave the file alone. Write the shared value out in the file, then restart.
- A file that already has the configured values is never rewritten or refused.

## Access changes

On a Java server from the chart, changes to `access.allowlist.players` and `access.allowlist.enabled` apply while the server runs. Kubernetes needs a moment to update the file. The agent checks it every five seconds and retries what failed.

- **Who wins.** The chart applies your lists at every start and every change. With Operator, a new generation applies them, and changes made in game stand until the next one. Entries added in game stay. The agent removes only entries that you listed and later took off the list.
- **Worlds from another server.** With Operator, the agent records in `.qumine/access.json` which lists it applied and on which server. If the world comes from another server, for example through an import or a backup, your lists are applied and those the agent added there are removed. As with any imported world, entries added in game there stay, and the status shows them.
- **Backups of the same server** bring its in-game changes back, with one exception: an archive never turns off an allowlist that your settings turn on. Backups from before Server v0.9.1 don't name their server. They count as its own only if they were made with the lists you have now, and players you list by name alone are looked up again. Give them a UUID if a name may have changed hands.
- **Operators.** A live change needs a name and UUID that Mojang confirms. `op` always grants the server's `op-permission-level`. If an operator should have less, the agent grants nothing, or revokes what they have, until the next start writes the exact level.
- **At the next start:** changes to `enforce` and `bypassesPlayerLimit`.

The [status](status.md#access-differences) shows where the server's lists differ from yours.

## JVM sizing

At each start the agent reads the Java version and the container's memory and CPU limits (cgroup v2 or v1) and sets the JVM options from them.

**Maximum heap.** With `jvm.heapPercentage: auto`, the chart's default, the share of the memory limit grows with the limit, because the agent and the JVM's memory outside the heap weigh more on a small server. Between these limits it changes linearly.

| Container limit | Heap percentage | Maximum heap target |
| --- | ---: | ---: |
| 2 GiB or less | 65% | 1.30 GiB at 2 GiB |
| 3 GiB | 75% | 2.25 GiB |
| 4 GiB | 78% | 3.12 GiB |
| 6 GiB | 82% | 4.92 GiB |
| 8 GiB | 85% | 6.80 GiB |
| 12 GiB | 88% | 10.56 GiB |
| 16–32 GiB | 90% | 14.40–28.80 GiB |

Above 32 GiB the target is 28.8 GiB or 75% of the limit, whichever is larger. It stays at 28.8 GiB up to a limit of 38.4 GiB, which lets G1 keep compressed object references for longer. If your mods use a lot of memory outside the heap, set a lower fixed percentage and watch the [container and heap metrics](monitoring.md#reading-the-metrics).

**In the runtime JSON**, `auto` becomes `adaptiveHeap: true` with `heapPercentage: 75`. The number is used by older agents and if there is no readable memory limit. Without `adaptiveHeap`, the percentage is fixed. If you write the JSON yourself, always include an integer from 25 to 90.

**Initial heap.** The target is the smallest of the maximum heap, half the memory limit and 1 GiB. The agent does not use `AlwaysPreTouch`: a start is lighter, and some of the work moves to later ticks as the heap grows. Always set a memory limit in production. Without one, HotSpot chooses the initial heap, and the percentage refers to the memory of the node.

**Processors.** The agent rounds a CPU limit up to whole processors, caps it at the CPUs available and passes it as [`-XX:ActiveProcessorCount`](https://docs.oracle.com/en/java/javase/25/docs/specs/man/java.html). CPU requests do not count. Without a limit, HotSpot detects the processors itself.

**Garbage collector.** `jvm.garbageCollector` selects G1 or ZGC. Java 8 and 11 support only G1. Both use compact object headers from Java 25.

- **G1** (default) runs with [HotSpot's own settings](https://docs.oracle.com/en/java/javase/25/gctuning/garbage-first-garbage-collector-tuning.html) for regions, generations, pauses and workers.
- **ZGC** is the original collector on Java 17 and generational from Java 21, where 21 and 22 get `-XX:+ZGenerational`.

## Check an upgrade

`check` validates a new configuration without starting Minecraft, installing the game or writing to the world. Run it from a Server checkout with the new runtime JSON. Point `--data` at a read-only snapshot of the world. Inside a release image you can omit `--versions`.

```sh
go run ./cmd/qumine-agent check --config config.json --versions charts/server/versions.json --data ./world-snapshot
```

It prints JSON, or exits nonzero with the reason. With `--data` it also checks the world policy, the world's format and recorded version, the destinations of packs and addons, active Bedrock packs and free space. A Java world from before 1.9 has no data version, so the check compares the release line that last ran it, such as 1.7 with 1.6. An imported world without that record can hide a downgrade. Without `--data`, the report says `worldChecked: false`.

Read the report before you upgrade.

- **World:** compare `savedDataVersion` with `runtime.dataVersion`. If the new one is higher, the game may convert the save, so back up first. A known downgrade fails the check. `savedDataVersion` is missing if the world does not record one.
- **Modpack changes:** `modpackChanges` lists the paths the upgrade adds, replaces, removes or preserves, including your edits. `saveOriginal` means the old file is kept aside. Unchanged files are not listed. Without a snapshot, the plan assumes an empty volume. An override you deleted stays deleted when the server restarts with the same pack.
- **Downloads and space:** `modpack.downloadBytes` is the size of the indexed files selected for the server. `modpackChanges.downloadBytes` estimates which of them still have to be downloaded, and `stagingBytes` adds bundled files that are not cached and temporary overrides. The estimates leave out the pack archive, the game, addons, world growth and file system overhead.
- **Fabric:** `fabric.inspected` counts the mods whose metadata it could read. `fabric.incomplete` and `fabric.unchecked` name the gaps, such as files that are not downloaded yet. It can't tell which [mods marked as client-only](content.md#required-mods) the start will add. It warns about client-only mods, duplicate IDs and missing required mods, but these warnings do not fail the check. It does not look at nested JARs, mods you manage yourself or version ranges between mods.

**What it downloads.** The check reads the selected files of a server ZIP, the archives of Bedrock packs, and each addon, one at a time. Of a Modrinth pack it reads the index and requests one byte of each required file. Startup verifies the full checksums. With `--data`, an addon fails with `AddonConflict` if a different file at its destination is not the agent's own or was edited.

**What it cannot tell** is how mods behave or whether a player can log in. For a Fabric addon it reads which `fabricloader` and `minecraft` versions it [requires or excludes](https://wiki.fabricmc.net/documentation:fabric_mod_json_spec#versionrange). The loader decides the rest.

The chart and Operator run this check in a Job without the world volume, the server's token or a backup request. A local server ZIP is mounted read-only. With `--prepare-runtime`, the check also installs an unlisted version and reports its digest for a [lock](compatibility.md#keep-restarts-reproducible). That needs an accepted EULA and the matching image.
