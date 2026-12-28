# Reading agent status

[Query the agent](operations.md#read-status) with `GET /v1/status`. Treat these readings as display data. A missing measurement means it was unavailable. Use `state` for the current lifecycle stage and `startedAt` for the start time.

## Resources

| Field | Meaning |
| --- | --- |
| `dataUsedBytes` | Allocated bytes under the data directory, counting hard links once. Leaves out directories the agent has no permission to read, such as `lost+found`, and logs the first one. Cached for five minutes. A failed refresh retains the last successful result. Zero until available. See [filesystem space](monitoring.md#low-space-alerts). |
| `resources.session` | Changes with the agent process. Reset counter comparisons when it changes. |
| `resources.cpuUsageMicros`, `cpuMillis` | Cumulative CPU time and average millicores between samples. The average starts at zero. |
| `resources.memoryBytes` | Working set, calculated as memory.current minus inactive_file |
| `resources.cpuLimitMillis`, `memoryLimitBytes` | Container limits, omitted when unlimited |
| `resources.heap` | Java heap used after the last collection and maximum heap. Absent on Java 8, native runtimes, before the first collection or with an unknown log format. |

The agent samples cgroup v2 every ten seconds while the game runs. A failed read or a cgroup v1 host leaves `resources` absent.

## Access differences

Once the access files are prepared, `access` compares operators, allowlist entries and whitelist status with the [last applied generation](runtime.md#access-changes). It compares by UUID and includes changes in permission level or player-limit bypass. Unresolved player names never count as removed.

Additions are capped at 32 per list with any remainder in `moreAdded`. Removals have no cap. Invalid entries count toward `invalid`. A missing, malformed or oversized list (over 1 MiB) gives `error` and no lists. Inspect the file before taking action.

On Bedrock Dedicated Server, `bedrockAccess` replaces `access`. It lists the operators and the allowlist the server has, by XUID and name. Entries left out are counted in `more`. See [how the lists are managed](runtime.md#bedrock).

With Operator, request `GET /v1/namespaces/{ns}/servers/{name}/stats` with permission to get `minecraftservers/stats`. It exposes state, players, ticks, roster, data usage, start time, installation and resources. Access differences appear separately in `status.access`, and Bedrock lists in `status.bedrockAccess`.

## Installation diagnostics

Read `GET /v1/status` on the authenticated agent, or the operator's stats endpoint. The optional `installation` object covers this boot. File-only sessions omit it. The agent also logs a summary at first readiness.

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

`players.online` and `players.max` remain the status counts. `roster.complete` distinguishes a complete list from a partial status sample. On Bedrock Dedicated Server, `roster.xuids` maps names to Xbox IDs. Names are bounded to 256 command-safe entries. Treat them as untrusted display data.
