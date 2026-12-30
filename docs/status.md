# Reading agent status

[Ask the agent](operations.md#read-status) with `GET /v1/status`. `state` is the current stage and `startedAt` the start time. If a reading is missing, it was not available. The values are meant for display.

## Resources

| Field | Meaning |
| --- | --- |
| `dataUsedBytes` | Bytes used under the data directory, refreshed every five minutes and zero until the first scan. Hard links count once, and folders the agent cannot read, such as `lost+found`, are left out. See [free space](monitoring.md#low-space-alerts). |
| `resources.session` | Changes when the agent restarts. Counters start over then. |
| `resources.cpuUsageMicros`, `cpuMillis` | Total CPU time, and average millicores since the last sample, starting at zero |
| `resources.memoryBytes` | Working set: `memory.current` minus `inactive_file` |
| `resources.cpuLimitMillis`, `memoryLimitBytes` | Container limits, omitted when unlimited |
| `resources.heap` | Java heap in use after the last garbage collection, and the maximum. Missing on Java 8, on native servers, before the first collection and if the log format is unknown. |

The agent reads `resources` every ten seconds while the game runs. It is missing if that fails or the host uses cgroup v1.

## Access differences

`access` shows how the server's operators, allowlist and whitelist switch differ from the lists the agent [last applied](runtime.md#access-changes), for example after a change in game. Players are compared by UUID. A different permission level or player-limit bypass counts too. A name the agent could not look up never counts as removed.

It lists every removed entry but at most 32 added ones per list, with the rest counted in `moreAdded`. `invalid` counts entries it could not read. If a list is missing, broken or over 1 MiB, you get `error` instead of lists, so look at the file first.

Bedrock Dedicated Server has `bedrockAccess` instead: the operators and allowlist the server has, by XUID and name, with entries left out counted in `more`. See [how these lists are managed](runtime.md#bedrock).

With Operator, get most of this page from `GET /v1/namespaces/{ns}/servers/{name}/stats`, which needs permission to get `minecraftservers/stats`: state, players, ticks, roster, data usage, start time, installation and resources. Access differences are in the resource's `status.access` and `status.bedrockAccess`.

## Installation diagnostics

`installation` describes this start of the server. It is missing if the agent runs without a game. The agent also logs a summary once the server is first ready.

| Field | Meaning |
|---|---|
| `phase`, `phaseStartedAt` | `CheckingContent`, `Resolving`, `CheckingCache`, `Downloading`, `Installing`, `ApplyingContent`, `Starting` or `Ready`. A cached start skips `Downloading`. The phase stays `Ready` from then on, so use `state` for the current health. |
| `cache` | `empty`: nothing cached. `partial`: only some downloads could be reused. `mismatch`: another version or a damaged cache. `verified`: the cached installation matched its digest. Missing until checked. |
| `source`, `artifact` | Where the files come from (`cache`, `direct` or `mirror`), and the expected digest of the current download. A failure names the source, the digest and the cause. |
| `downloads`, `downloadBytes` | Verified game files the agent downloaded. Both are zero for a cached start. They leave out image pulls, player authentication, packs, addons and what installers download themselves. |
| `mirrorHits`, `mirrorMisses` | Downloads where the proxy answered `X-Cache: HIT` or `X-Cache: MISS`. Without that header, a download counts as neither. |
| `mirrorFallbacks` | Files that came from their own site after the [download cache](helm.md#download-cache) was asked and didn't deliver them. |
| `checkCacheMillis`, `downloadMillis`, `installMillis`, `contentMillis`, `startupMillis` | Time spent in finished phases. `contentMillis` covers validation, bootstrap, configuration and addons, and `startupMillis` the time from launching the game to its first successful ping. |

If `Starting` is slow after a cached start, the time goes to the game, the world or its mods. If a mirror download fails, look up the reported digest and response status in the proxy's logs. With `downloadProxy`, the agent does not switch to another source. With `downloadCache`, it downloads directly.

## Questions before the world opens

Forge before Minecraft 1.14 can ask in the console before it opens a world, for example whether blocks of a mod that is gone may be removed. Mods for it can ask too. The server then waits for an answer without end, and `question` is there while `state` is `Starting`:

| Field | Meaning |
|---|---|
| `message` | What the game wrote, up to 3 KiB. Treat it as untrusted text. |
| `moreLines` | How many lines at the end were cut or left out. The log has them. Missing if there are none. |
| `askedAt` | When the game asked |

The agent never answers. [Send a command](operations.md#send-a-command) to do so: `fml confirm` goes on, `fml cancel` ends the start without a change, and so does stopping the server.

The agent recognizes the question by its exact wording in the log, so take the field as a hint. It is gone at the next line of the game's main thread, and never comes back after the server was ready once. If a mod prints the same text without waiting, the field stays until that next line, which can take a while on a slow start.

## Game measurements

`ticks` and `roster` are there while the game runs, if it can be measured. A reading expires after 15 seconds.

| Runtime | Tick source | Player source |
|---|---|---|
| Vanilla, Paper, Purpur, Leaf, Fabric, Quilt, Forge, NeoForge | A probe in the game times each server tick | The server's player list, or the sample in its status ping |
| Folia | The tick of the global region, which says nothing about the regions players are in | The server's player list, or the sample in its status ping |
| Pumpkin | The reply to its `tps` command | The sample in its status ping |
| Bedrock Dedicated Server | Game time between two `time query gametime` replies | The server card and logged connections |

TPS is the number of finished ticks per second and MSPT the mean time a tick took, without the wait for the next one. On Java, both cover about five seconds. TPS can exceed 20 for a moment while the server catches up. Bedrock has no MSPT.

`players.online` and `players.max` are the counts from the ping. `roster` has the names, up to 256, and `roster.complete` tells you whether that is everyone or only a sample. On Bedrock Dedicated Server, `roster.xuids` maps names to Xbox IDs. Treat player names as untrusted text.
